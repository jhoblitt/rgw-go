package driver_test

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// stalledKind is what a stalled completion writes, and over what.
type stalledKind struct {
	name     string
	instance string // of the version it makes
	flags    uint32 // the bucket's
	over     bool   // the key's own head holds an object before it
	other    bool   // the key has the version base
}

var stalledKinds = []stalledKind{
	{name: "a named version", instance: "v1", flags: meta.BucketVersioned},
	{name: "an unversioned object"},
	{name: "an unversioned object over another", over: true},
	{name: "the null version", flags: meta.BucketVersioned | meta.BucketVersionsSuspended, other: true},
	{name: "the null version over another", flags: meta.BucketVersioned | meta.BucketVersionsSuspended, other: true, over: true},
}

// stalledWorld is an upload of k ready to be completed as kind.
func stalledWorld(ctx context.Context, rel denc.Release, kind stalledKind) *unlinkedWorld {
	GinkgoHelper()
	w := &unlinkedWorld{partWorld: newPartWorld(ctx, rel, nil), rel: rel}
	set := func(flags uint32) {
		if flags != 0 {
			w.rec.Info.Flags |= flags
			Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
		}
	}
	if kind.other {
		set(meta.BucketVersioned)
		w.putOver(ctx, "base")
	}
	set(kind.flags)
	// One small part an upload, as these specs build a world for every op.
	begin := func() {
		w.up = w.create(ctx)
		w.mOID = metaOID(w.rec, "k", w.up.ID)
		w.parts = []op.CompletePart{{Number: 1, ETag: w.put(ctx, w.up, 1, 100)}}
		settle(w.s)
	}
	if kind.over { // with tails of its own
		begin()
		Expect(w.complete(ctx, w.up, w.parts...)).To(Succeed())
	}
	begin()
	return w
}

// completion is the upload as a completion that makes the version instance
// has it.
func (w *unlinkedWorld) completion(kind stalledKind, instance string) *op.Upload {
	u := *w.up
	if kind.instance != "" {
		u.Key.Instance = instance
	}
	return &u
}

// beforeOp runs fn before each op ac's gateway sends, with its number from 1.
func beforeOp(ac *aroundCluster, fn func(n int64, steps []radosclient.Step)) *atomic.Int64 {
	n := &atomic.Int64{}
	ac.setBeforeRead(func(o *radosclient.ReadOp) { fn(n.Add(1), o.Steps()) })
	ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) { fn(n.Add(1), o.Steps()); return send() })
	return n
}

// opName names an op by the classes' methods it calls, or its steps.
func opName(steps []radosclient.Step) string {
	names := make([]string, len(steps))
	for i, st := range steps {
		names[i] = strings.TrimSuffix(strings.TrimPrefix(fmt.Sprintf("%T", st), "*radosclient."), "Step")
		if x, ok := st.(*radosclient.ExecStep); ok {
			names[i] = x.Method
		}
	}
	return strings.Join(slices.Compact(names), " ")
}

// writesHead reports whether a completion's op with steps is the head write of
// kind that lands: one over an object follows a refused exclusive create.
func (w *unlinkedWorld) writesHead(kind stalledKind, steps []radosclient.Step) bool {
	manifest, exclusive := false, false
	for _, st := range steps {
		switch x := st.(type) {
		case *radosclient.CreateStep:
			exclusive = x.Exclusive
		case *radosclient.SetXattrStep:
			manifest = manifest || x.Name == meta.AttrManifest
		}
	}
	return manifest && exclusive == (w.head(kind.instance) == nil)
}

// looksBack reports whether a completion's op with steps is a look at its lock
// once a head names its upload, and not one before it writes over an object.
func (w *unlinkedWorld) looksBack(kind stalledKind, steps []radosclient.Step) bool {
	h := w.head(kind.instance)
	return callsMethod(steps, "assert_locked") && h != nil && bytes.Contains(h.Xattrs[meta.AttrManifest], []byte(w.up.ID))
}

// lost is what is wrong with the version instance of k: it is not there, or
// names an object that is gone.
func (w *unlinkedWorld) lost(ctx context.Context, instance string) string {
	st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: instance})
	switch {
	case err != nil:
		return err.Error()
	case !st.Exists:
		return "absent"
	case st.Manifest == nil:
		return ""
	}
	stripes, err := st.Manifest.Stripes()
	if err != nil {
		return err.Error()
	}
	objs := w.c.Objects(testDataPool, "")
	for i := range stripes {
		if _, ok := objs[stripes[i].OID()]; !ok {
			return "names " + stripes[i].OID() + ", which is gone"
		}
	}
	return ""
}

// faults is what is wrong with the key once the garbage collector has run: a
// version listed that cannot be read, or a completion answered 200 whose
// version is not listed. acked are the versions answered 200.
func (w *unlinkedWorld) faults(ctx context.Context, kind stalledKind, acked ...string) []string {
	GinkgoHelper()
	var out []string
	w.later(3 * time.Hour)
	w.collect(ctx)
	listed := map[string]bool{}
	for range 2 { // the first repairs what it finds pending
		clear(listed)
		res, err := w.s.ListObjects(ctx, w.rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
		Expect(err).NotTo(HaveOccurred())
		settle(w.s)
		for i := range res.Entries {
			if e := &res.Entries[i]; !e.DeleteMarker {
				listed[e.Key.Instance] = true
			}
		}
	}
	for instance := range listed {
		inst := instance
		if inst == "" && kind.flags != 0 {
			inst = meta.NullInstance
		}
		if why := w.lost(ctx, inst); why != "" {
			out = append(out, fmt.Sprintf("listed %q: %s", instance, why))
		}
	}
	for _, instance := range acked {
		if !listed[instance] {
			out = append(out, fmt.Sprintf("answered 200 for %q, which is not listed", instance))
		}
		if why := w.lost(ctx, cmp.Or(instance, map[bool]string{true: meta.NullInstance}[kind.flags != 0])); why != "" {
			out = append(out, fmt.Sprintf("answered 200 for %q: %s", instance, why))
		}
	}
	// Once the upload is gone, what no version names has leaked.
	if w.c.Object(extraPoolName, "", w.mOID) == nil {
		left := w.c.Objects(testDataPool, "")
		delete(left, w.headOID(""))
		// A null version whose link never landed is not listed and keeps its
		// data, which the next null write or delete frees.
		if kind.flags != 0 && kind.instance == "" && w.lost(ctx, meta.NullInstance) == "" {
			listed[""] = true
		}
		for instance := range listed {
			delete(left, w.headOID(instance))
			if w.lost(ctx, cmp.Or(instance, map[bool]string{true: meta.NullInstance}[kind.flags != 0])) == "" {
				for _, oid := range w.names(ctx, kind, instance) {
					delete(left, oid)
				}
			}
		}
		for oid := range left {
			out = append(out, "leaked "+oid)
		}
	}
	return out
}

// names is the objects the version instance's manifest names, if any.
func (w *unlinkedWorld) names(ctx context.Context, kind stalledKind, instance string) []string {
	if instance == "" && kind.flags != 0 {
		instance = meta.NullInstance
	}
	st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: instance})
	Expect(err).NotTo(HaveOccurred())
	if st.Manifest == nil {
		return nil
	}
	stripes, err := st.Manifest.Stripes()
	Expect(err).NotTo(HaveOccurred())
	oids := make([]string, len(stripes))
	for i := range stripes {
		oids[i] = stripes[i].OID()
	}
	return oids
}

// stripesOf is the objects the head o's manifest names.
func (w *unlinkedWorld) stripesOf(o *fakerados.Object) []string {
	GinkgoHelper()
	m := meta.DecodeManifest(denc.NewDecoder(o.Xattrs[meta.AttrManifest]))
	stripes, err := m.Stripes()
	Expect(err).NotTo(HaveOccurred())
	oids := make([]string, len(stripes))
	for i := range stripes {
		oids[i] = stripes[i].OID()
	}
	return oids
}

const lapsed = 11 * time.Minute // past rgw_mp_lock_max_time

var _ = Describe("a completion that stalled past its lock", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, kind := range stalledKinds {
			Describe(fmt.Sprintf("on %v, of %s,", rel, kind.name), func() {
				// stall runs a completion that stops before its k-th op while
				// during runs, and returns whether it had a k-th op, which, and
				// what it answered.
				stall := func(ctx context.Context, w *unlinkedWorld, k int64, during func()) (fired bool, at string, res *op.PutResult, err error) {
					s, ac := w.gateway(ctx)
					beforeOp(ac, func(n int64, steps []radosclient.Step) {
						if n != k {
							return
						}
						fired, at = true, opName(steps)
						driver.WaitQuotaRefreshesForTest(s)
						w.later(lapsed)
						during()
					})
					res, err = s.Complete(ctx, w.completion(kind, "v1"), w.parts)
					settle(s)
					driver.WaitQuotaRefreshesForTest(s)
					return fired, at, res, err
				}
				It("loses no object it answered 200 for to an abort", func(ctx SpecContext) {
					var bad []string
					for k := int64(1); ; k++ {
						w := stalledWorld(ctx, rel, kind)
						var aborted error
						fired, at, res, err := stall(ctx, w, k, func() { aborted = w.s.Abort(ctx, w.up); settle(w.s) })
						if !fired {
							Expect(k).To(BeNumerically(">", 10))
							break
						}
						var acked []string
						if err == nil {
							acked = append(acked, res.Version)
						}
						for _, f := range w.faults(ctx, kind, acked...) {
							bad = append(bad, fmt.Sprintf("before op %d (%s), the abort answered %v and the completion %v: %s", k, at, aborted, err, f))
						}
					}
					Expect(bad).To(BeEmpty())
				})
				It("loses no object a second completion answered 200 for", func(ctx SpecContext) {
					var bad []string
					for k := int64(1); ; k++ {
						w := stalledWorld(ctx, rel, kind)
						var acked []string
						var second error
						fired, at, res, err := stall(ctx, w, k, func() {
							var r *op.PutResult
							if r, second = w.s.Complete(ctx, w.completion(kind, "v2"), w.parts); second == nil {
								acked = append(acked, r.Version)
							}
							settle(w.s)
						})
						if !fired {
							break
						}
						if err == nil {
							acked = append(acked, res.Version)
						}
						for _, f := range w.faults(ctx, kind, acked...) {
							bad = append(bad, fmt.Sprintf("before op %d (%s), the second answered %v and the first %v: %s", k, at, second, err, f))
						}
					}
					Expect(bad).To(BeEmpty())
				})
				if kind.instance == "" {
					It("leaves a head an abort kept for the next write to free", func(ctx SpecContext) {
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						beforeOp(ac, func(_ int64, steps []radosclient.Step) {
							if w.looksBack(kind, steps) && w.c.Object(extraPoolName, "", w.mOID) != nil {
								w.clock.Advance(lapsed)
								Expect(w.s.Abort(ctx, w.up)).To(Succeed())
							}
						})
						Expect(s.Complete(ctx, w.up, w.parts)).Error().To(MatchError(ContainSubstring("another request ended the upload")))
						settle(s)
						w.putOver(ctx, "")
						Expect(w.dataLeft(ctx)).To(BeEmpty())
						Expect(w.faults(ctx, kind, "")).To(BeEmpty())
					})
				}
				It("completes when nobody took the lock, from any op after its record", func(ctx SpecContext) {
					recorded := false
					for k := int64(1); ; k++ {
						w := stalledWorld(ctx, rel, kind)
						fired, at, res, err := stall(ctx, w, k, func() {
							o := w.c.Object(extraPoolName, "", w.mOID)
							recorded = o == nil || o.Xattrs["user.rgw.mp_completion_tag"] != nil
						})
						if !fired {
							break
						}
						if !recorded {
							continue
						}
						Expect(err).NotTo(HaveOccurred(), "before op %d (%s)", k, at)
						Expect(w.faults(ctx, kind, res.Version)).To(BeEmpty(), "before op %d (%s)", k, at)
					}
				})
				It("replaces nothing when an abort ran before its head write", func(ctx SpecContext) {
					w := stalledWorld(ctx, rel, kind)
					before := w.state()
					s, ac := w.gateway(ctx)
					ac.set(onFirst("bucket_prepare_op", func(send sendFunc) (uint64, error) {
						ver, err := send()
						w.clock.Advance(lapsed)
						Expect(w.s.Abort(ctx, w.up)).To(Succeed())
						return ver, err
					}))
					Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().To(MatchError(ContainSubstring("another request ended the upload")))
					settle(s)
					Expect(w.faults(ctx, kind)).To(BeEmpty())
					after := w.state()
					gone := func(oid string) bool { return strings.Contains(oid, w.up.ID) }
					Expect(after.data).To(ConsistOf(slices.DeleteFunc(before.data, gone)))
					Expect(after.index).To(ConsistOf(slices.DeleteFunc(before.index, gone)))
				})
				// The gateway's clock stood still, as a paused machine's does, so
				// that nothing tells it of the stall before its head write. A
				// radosgw that completes the upload once that head is there writes
				// over it and frees the parts itself.
				It("leaves what a radosgw completed the same parts into", func(ctx SpecContext) {
					var bad []string
					for k := int64(1); ; k++ {
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						driver.SetClock(s, func(now time.Time) func() time.Time { return func() time.Time { return now } }(w.clock.Now()))
						at, fired := "", false
						var written atomic.Bool
						var acked []string
						beforeOp(ac, func(n int64, steps []radosclient.Step) {
							if w.looksBack(kind, steps) {
								written.Store(true)
							}
							if n != k || written.Load() {
								return
							}
							at, fired = opName(steps), true
							driver.WaitQuotaRefreshesForTest(s)
							w.clock.Advance(lapsed)
							w.asRadosgw()
							if res, err := w.s.Complete(ctx, w.completion(kind, "v2"), w.parts); err == nil {
								acked = append(acked, res.Version)
							}
							settle(w.s)
						})
						res, err := s.Complete(ctx, w.completion(kind, "v1"), w.parts)
						settle(s)
						if !fired {
							break
						}
						if err == nil {
							acked = append(acked, res.Version)
						}
						for _, f := range w.faults(ctx, kind, acked...) {
							bad = append(bad, fmt.Sprintf("before op %d (%s), the radosgw acknowledged as %q and the completion answered %v: %s", k, at, acked, err, f))
						}
					}
					Expect(bad).To(BeEmpty())
				})
				It("is completed by a retry once another completion took its lock and stopped", func(ctx SpecContext) {
					w := stalledWorld(ctx, rel, kind)
					s, ac := w.gateway(ctx)
					other, oc := w.gateway(ctx)
					oc.setReadCtx(func(context.Context, *radosclient.ReadOp) error { return syscall.EIO }) // once it has the lock
					oc.set(onFirst("unlock", failWith(syscall.EIO)))
					var once sync.Once
					asks := 0
					beforeOp(ac, func(_ int64, steps []radosclient.Step) {
						if w.looksBack(kind, steps) {
							asks++
							once.Do(func() {
								w.clock.Advance(lapsed)
								Expect(other.Complete(ctx, w.completion(kind, "v2"), w.parts)).Error().To(HaveOccurred())
							})
						}
					})
					Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().To(MatchError(ContainSubstring("another request holds the upload")))
					settle(s)
					driver.WaitQuotaRefreshesForTest(s)
					Expect(w.head(kind.instance).Xattrs).To(And(HaveKey(meta.AttrManifest), Not(HaveKey(HavePrefix(meta.AttrOLHPendingPrefix)))))
					Expect(asks).To(Equal(10), "it asks no longer")
					w.later(lapsed)
					res, err := w.s.Complete(ctx, w.completion(kind, "v3"), w.parts)
					Expect(err).NotTo(HaveOccurred())
					Expect(w.faults(ctx, kind, res.Version)).To(BeEmpty())
				})
				It("removes its head by its tag and version", func(ctx SpecContext) {
					w := stalledWorld(ctx, rel, kind)
					s, ac := w.gateway(ctx)
					var undo []radosclient.Step
					var landed atomic.Bool
					var asks atomic.Int64
					beforeOp(ac, func(_ int64, steps []radosclient.Step) {
						switch {
						case w.writesHead(kind, steps) && landed.CompareAndSwap(false, true):
							w.clock.Advance(lapsed)
							Expect(w.s.Abort(ctx, w.up)).To(Succeed())
						case landed.Load() && undo == nil && callsMethod(steps, "obj_remove"):
							undo = steps
						case landed.Load() && w.looksBack(kind, steps):
							asks.Add(1)
						}
					})
					Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().To(MatchError(ContainSubstring("another request ended the upload")))
					settle(s)
					driver.WaitQuotaRefreshesForTest(s)
					Expect(asks.Load()).To(Equal(int64(1)), "an upload that is gone stays gone")
					Expect(undo).To(ContainElements(BeAssignableToTypeOf(&radosclient.AssertVersionStep{}), BeAssignableToTypeOf(&radosclient.CmpXattrStep{})))
					if h := w.head(kind.instance); h != nil { // the key's OLH
						Expect(h.Xattrs).NotTo(Or(HaveKey(meta.AttrManifest), HaveKey(HavePrefix(meta.AttrOLHPendingPrefix))))
					}
					Expect(w.faults(ctx, kind)).To(BeEmpty())
				})
				for _, before := range []bool{true, false} {
					It(fmt.Sprintf("leaves a record that took its own's place, before its head write: %v", before), func(ctx SpecContext) {
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						record := func() []byte {
							return w.c.Object(extraPoolName, "", w.mOID).Xattrs["user.rgw.mp_completion_tag"]
						}
						var once sync.Once
						beforeOp(ac, func(_ int64, steps []radosclient.Step) {
							if before && callsMethod(steps, "bucket_prepare_op") || w.looksBack(kind, steps) {
								once.Do(func() { w.clock.Advance(lapsed); copy(record(), "other") })
							}
						})
						Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().To(MatchError(ContainSubstring("another request holds the upload")))
						settle(s)
						driver.WaitQuotaRefreshesForTest(s)
						Expect(string(record())).To(HavePrefix("other"))
						written := false
						if h := w.head(kind.instance); h != nil {
							written = bytes.Contains(h.Xattrs[meta.AttrManifest], []byte(w.up.ID))
						}
						Expect(written).To(Equal(!before))
					})
				}
				// The head write is in flight past the lock's term. A retry takes the
				// lock, stops before its i-th op, which may be past its look for the
				// head, and goes on before the completion asks for the j-th time.
				It("loses nothing to a retry that takes the lock and gives it back", func(ctx SpecContext) {
					for i := int64(1); ; i++ {
						stopped := false
						for _, j := range []int64{1, 2, 5, 11} { // the last once the completion has answered
							w := stalledWorld(ctx, rel, kind)
							s, ac := w.gateway(ctx)
							other, oc := w.gateway(ctx)
							paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
							beforeOp(oc, func(n int64, _ []radosclient.Step) {
								if n == i {
									close(paused)
									<-resume
								}
							})
							goOn := sync.OnceFunc(func() { close(resume); <-done; settle(other) })
							var again *op.PutResult
							var err2 error
							var once sync.Once
							started, asks := false, int64(0)
							beforeOp(ac, func(_ int64, steps []radosclient.Step) {
								switch {
								case w.writesHead(kind, steps):
									once.Do(func() {
										started = true
										w.clock.Advance(lapsed)
										go func() {
											defer close(done)
											again, err2 = other.Complete(ctx, w.completion(kind, "v2"), w.parts)
										}()
										select {
										case <-paused:
											stopped = true
										case <-done:
										}
									})
								case started && w.looksBack(kind, steps):
									if asks++; asks == j {
										goOn()
									}
								}
							})
							res, err := s.Complete(ctx, w.completion(kind, "v1"), w.parts)
							settle(s)
							driver.WaitQuotaRefreshesForTest(s)
							Expect(started).To(BeTrue())
							goOn()
							driver.WaitQuotaRefreshesForTest(other)
							what := fmt.Sprintf("the retry stopped before op %d until ask %d; the completion answered %v and the retry %v", i, j, err, err2)
							var acked []string
							if err == nil {
								acked = append(acked, res.Version)
							}
							if err2 == nil {
								acked = append(acked, again.Version)
							}
							inst := cmp.Or(kind.instance, map[bool]string{true: meta.NullInstance}[kind.flags != 0])
							Expect(w.lost(ctx, inst)).To(BeEmpty(), what)
							if j <= 5 && err2 != nil {
								Expect(err).NotTo(HaveOccurred(), what)
							}
							if len(acked) == 0 {
								w.later(lapsed)
								last, lerr := w.s.Complete(ctx, w.completion(kind, "v3"), w.parts)
								Expect(lerr).NotTo(HaveOccurred(), what)
								acked = append(acked, last.Version)
							}
							Expect(w.faults(ctx, kind, acked...)).To(BeEmpty(), what)
						}
						if !stopped {
							Expect(i).To(BeNumerically(">", 4))
							break
						}
					}
				})
				if kind.instance == "" && kind.over && kind.flags != 0 {
					// A PUT of the null version before each op from the completion's
					// look at its lock, and a PUT of another version or a DELETE before
					// each op once its head is removed.
					for _, by := range []struct {
						what, instance string
						marker         bool
					}{{what: "PUT"}, {what: "PUT of version w1", instance: "w1"}, {what: "DELETE", marker: true}} {
						It("unlinks the null version it replaced and nothing of a "+by.what+" meanwhile", func(ctx SpecContext) {
							acted := 0
							for k := int64(1); ; k++ {
								w := stalledWorld(ctx, rel, kind)
								s, ac := w.gateway(ctx)
								var once sync.Once
								var mu sync.Mutex // an index op's cancel runs beside the unlink
								n, landed, removed, done, at := int64(0), false, false, false, ""
								beforeOp(ac, func(_ int64, steps []radosclient.Step) {
									mu.Lock()
									defer mu.Unlock()
									if w.writesHead(kind, steps) {
										once.Do(func() {
											w.clock.Advance(lapsed)
											Expect(w.s.Abort(ctx, w.up)).To(Succeed())
											landed = true
										})
										return
									}
									if !landed {
										return
									}
									gone := removed
									removed = removed || callsMethod(steps, "obj_remove")
									if n++; n == k {
										at = opName(steps)
										var err error
										switch {
										case by.marker && gone:
											_, err = w.s.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
										case !by.marker && (by.instance == "" || gone):
											_, err = w.s.PutObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: by.instance}, strings.NewReader("yy"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 2})
										default:
											return
										}
										settle(w.s)
										done = err == nil
									}
								})
								Expect(s.Complete(ctx, w.up, w.parts)).Error().To(HaveOccurred())
								settle(s)
								driver.WaitQuotaRefreshesForTest(s)
								if at == "" {
									break
								}
								if !done {
									continue
								}
								acted++
								got := w.send(ctx, http.MethodGet, "/plain/k", "")
								if by.marker {
									Expect(n).To(BeNumerically("<", 60), "ops sent, with a marker linked before op %d (%s)", k, at)
									Expect(w.faults(ctx, kind)).To(BeEmpty(), "before op %d (%s)", k, at)
									Expect(got.Code).To(Equal(http.StatusNotFound), "before op %d (%s)", k, at)
									Expect(w.send(ctx, http.MethodGet, "/plain?versions", "").Body.String()).To(MatchRegexp("<DeleteMarker>.*<VersionId>null</VersionId><IsLatest>true"), "before op %d (%s)", k, at)
								} else {
									Expect(w.faults(ctx, kind, by.instance)).To(BeEmpty(), "before op %d (%s)", k, at)
									Expect(got.Body.String()).To(Equal("yy"), "before op %d (%s)", k, at)
								}
							}
							Expect(acted).To(BeNumerically(">", 5))
						})
					}
				}
				if kind.instance != "" {
					// The completion stalls before its index completion or its link.
					// A retry replays its record, stops before each of its ops until
					// the completion has answered, and goes on.
					It("leaves its version to a retry that is finishing it", func(ctx SpecContext) {
						for _, at := range []string{"bucket_complete_op", "bucket_link_olh"} {
							for k := int64(1); ; k++ {
								w := stalledWorld(ctx, rel, kind)
								s, ac := w.gateway(ctx)
								other, oc := w.gateway(ctx)
								paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
								beforeOp(oc, func(n int64, _ []radosclient.Step) {
									if n == k {
										close(paused)
										<-resume
									}
								})
								var once sync.Once
								var again *op.PutResult
								var err2 error
								stopped := false
								beforeOp(ac, func(_ int64, steps []radosclient.Step) {
									if !callsMethod(steps, at) {
										return
									}
									once.Do(func() {
										w.clock.Advance(lapsed)
										go func() {
											defer close(done)
											again, err2 = other.Complete(ctx, w.completion(kind, "v2"), w.parts)
										}()
										select {
										case <-paused:
											stopped = true
										case <-done:
										}
									})
								})
								var acked []string
								res, err := s.Complete(ctx, w.completion(kind, "v1"), w.parts)
								if err == nil {
									acked = append(acked, res.Version)
								}
								settle(s)
								driver.WaitQuotaRefreshesForTest(s)
								close(resume)
								<-done
								settle(other)
								driver.WaitQuotaRefreshesForTest(other)
								if err2 == nil {
									acked = append(acked, again.Version)
								}
								what := fmt.Sprintf("stalled before %s, the retry stopped before op %d; the completion answered %v and the retry %v", at, k, err, err2)
								Expect(acked).NotTo(BeEmpty(), what)
								Expect(w.faults(ctx, kind, acked...)).To(BeEmpty(), what)
								if !stopped {
									Expect(k).To(BeNumerically(">", 8))
									break
								}
							}
						}
					})
					It("answers an error for a version an abort removed before its link", func(ctx SpecContext) {
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						ac.set(onFirst("bucket_link_olh", func(send sendFunc) (uint64, error) {
							w.clock.Advance(3 * time.Hour)
							Expect(w.s.Abort(ctx, w.up)).To(Succeed())
							return send()
						}))
						_, err := s.Complete(ctx, w.completion(kind, "v1"), w.parts)
						Expect(err).To(HaveOccurred(), "no client knows v1, so no delete took it")
						settle(s)
						Expect(w.head("v1")).To(BeNil())
					})
				}
				It("asks for its lock before its head write over an object, from half the term on, and when the clock went back", func(ctx SpecContext) {
					const term = 10 * time.Minute
					for passed, want := range map[time.Duration]bool{0: false, term/2 - time.Second: false, term / 2: true, term - time.Second: true, -time.Second: true} {
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						var offset atomic.Int64
						driver.SetClock(s, func() time.Time { return w.clock.Now().Add(time.Duration(offset.Load())) })
						asked, landed := false, false
						beforeOp(ac, func(_ int64, steps []radosclient.Step) {
							switch {
							case callsMethod(steps, "bucket_prepare_op"):
								offset.Store(int64(passed))
							case w.writesHead(kind, steps):
								landed = true
							case !landed && opName(steps) == "assert_locked":
								asked = true
							}
						})
						Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().NotTo(HaveOccurred())
						settle(s)
						driver.WaitQuotaRefreshesForTest(s)
						Expect(asked).To(Equal(want || kind.over), "after %v", passed)
					}
				})
				// The abort takes the lapsed lock while the head write is in
				// flight and stops before each of its ops until the completion
				// has answered. The client then completes the upload again.
				for _, slow := range []bool{false, true} {
					It(fmt.Sprintf("loses and leaks nothing to an abort that outlasts its looks at the lock, the first failing and the second slow: %v", slow), func(ctx SpecContext) {
						for k := int64(1); ; k++ {
							w := stalledWorld(ctx, rel, kind)
							s, ac := w.gateway(ctx)
							looks := 0
							ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
								if !slow || !w.looksBack(kind, o.Steps()) {
									return nil
								}
								switch looks++; looks {
								case 1:
									return &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "read"}
								case 2:
									w.clock.Advance(11 * time.Second) // past holdTime
								}
								return nil
							})
							other, oc := w.gateway(ctx)
							paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
							beforeOp(oc, func(n int64, _ []radosclient.Step) {
								if n == k {
									close(paused)
									<-resume
								}
							})
							var once sync.Once
							var aborted error
							stopped := false
							beforeOp(ac, func(_ int64, steps []radosclient.Step) {
								if !w.writesHead(kind, steps) {
									return
								}
								once.Do(func() {
									w.clock.Advance(lapsed)
									go func() {
										defer close(done)
										aborted = other.Abort(ctx, w.up)
									}()
									select {
									case <-paused:
										stopped = true
									case <-done:
									}
								})
							})
							var acked []string
							res, err := s.Complete(ctx, w.completion(kind, "v1"), w.parts)
							if err == nil {
								acked = append(acked, res.Version)
							}
							settle(s)
							driver.WaitQuotaRefreshesForTest(s)
							close(resume)
							<-done
							settle(other)
							driver.WaitQuotaRefreshesForTest(other)
							res, again := w.s.Complete(ctx, w.completion(kind, "v2"), w.parts)
							if again == nil {
								acked = append(acked, res.Version)
							}
							settle(w.s)
							Expect(w.faults(ctx, kind, acked...)).To(BeEmpty(),
								"the abort stopped before op %d; the completion answered %v, the abort %v and the next completion %v", k, err, aborted, again)
							if !stopped {
								Expect(k).To(BeNumerically(">", 8))
								break
							}
						}
					})
				}
				It("raises the meta object's version once, when it first finds the lock held, and over its own record alone", func(ctx SpecContext) {
					for _, c := range []struct {
						own  bool
						took time.Duration // by the raise
						want []string
					}{
						{own: true, want: append([]string{"look", "raise"}, slices.Repeat([]string{"look"}, 9)...)},
						{own: true, took: 11 * time.Second, want: []string{"look", "raise"}},
						{own: false},
					} {
						own := c.own
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						xattrs := func() map[string][]byte { return w.c.Object(extraPoolName, "", w.mOID).Xattrs }
						held := &radosclient.Error{Errno: int32(syscall.EBUSY), Op: "operate"}
						landed := false
						var sent []string
						ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
							if !w.looksBack(kind, o.Steps()) {
								return nil
							}
							sent = append(sent, "look")
							return held
						})
						ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
							switch steps := o.Steps(); {
							case w.writesHead(kind, steps):
								landed = true
								if !own {
									copy(xattrs()["user.rgw.mp_completion_tag"], "other")
								}
							case landed && own && callsMethod(steps, "lock"):
								return 0, held
							case callsMethod(steps, "inc"):
								sent = append(sent, "raise")
								w.clock.Advance(c.took)
							}
							return send()
						})
						before := bytes.Clone(xattrs()["ceph.objclass.version"])
						Expect(before).NotTo(BeEmpty())
						Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().To(MatchError(ContainSubstring("another request holds the upload")))
						settle(s)
						driver.WaitQuotaRefreshesForTest(s)
						if own {
							Expect(sent).To(Equal(c.want), "the raise took %v", c.took)
						}
						Expect(bytes.Equal(xattrs()["ceph.objclass.version"], before)).To(Equal(!own))
					}
				})
				It("asks no more than twice when each look at the lock takes half a minute, and four times at four seconds", func(ctx SpecContext) {
					for took, want := range map[time.Duration]int{30 * time.Second: 2, 4 * time.Second: 4} {
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						asks := 0
						ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
							if !w.looksBack(kind, o.Steps()) {
								return nil
							}
							asks++
							w.clock.Advance(took)
							return &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "read"}
						})
						Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().To(MatchError(op.ErrInternalError))
						settle(s)
						driver.WaitQuotaRefreshesForTest(s)
						Expect(asks).To(Equal(want), "at %v", took)
					}
				})
				It("completes when its look at the lock fails a few times", func(ctx SpecContext) {
					w := stalledWorld(ctx, rel, kind)
					s, ac := w.gateway(ctx)
					fails := 0
					ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
						if w.looksBack(kind, o.Steps()) && fails < 9 {
							fails++
							return &radosclient.Error{Errno: int32(syscall.ETIMEDOUT), Op: "read"}
						}
						return nil
					})
					res, err := s.Complete(ctx, w.completion(kind, "v1"), w.parts)
					Expect(err).NotTo(HaveOccurred())
					settle(s)
					Expect(w.faults(ctx, kind, res.Version)).To(BeEmpty())
				})
				for _, errno := range []syscall.Errno{syscall.EIO, syscall.ETIMEDOUT} {
					It(fmt.Sprintf("keeps its head and record when its look at the lock ends in %v, and a retry finishes it", errno), func(ctx SpecContext) {
						w := stalledWorld(ctx, rel, kind)
						s, ac := w.gateway(ctx)
						ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
							if w.looksBack(kind, o.Steps()) {
								return &radosclient.Error{Errno: int32(errno), Op: "read"}
							}
							return nil
						})
						links := 0
						ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
							if callsMethod(o.Steps(), "bucket_link_olh") {
								links++
							}
							return send()
						})
						_, err := s.Complete(ctx, w.completion(kind, "v1"), w.parts)
						Expect(err).To(And(MatchError(op.ErrInternalError), Not(MatchError(radosclient.ErrTimedOut)), Not(MatchError(ContainSubstring("another request")))))
						settle(s)
						driver.WaitQuotaRefreshesForTest(s)
						Expect(links).To(BeZero())
						Expect(w.head(kind.instance).Xattrs).To(HaveKey(meta.AttrManifest))
						Expect(w.c.Object(extraPoolName, "", w.mOID).Xattrs).To(HaveKey("user.rgw.mp_completion_tag"))
						res, err := w.s.Complete(ctx, w.completion(kind, "v2"), w.parts)
						Expect(err).NotTo(HaveOccurred())
						Expect(res.Version).To(Equal(kind.instance))
						Expect(w.faults(ctx, kind, res.Version)).To(BeEmpty())
					})
				}
				// The first completion stops before it looks at its lock again, its
				// head written, and goes on before the j-th op of what took the
				// upload over.
				for _, abort := range []bool{true, false} {
					what := map[bool]string{true: "an abort", false: "a second completion"}[abort]
					It("loses and leaks nothing when it goes on in the middle of "+what, func(ctx SpecContext) {
						var bad []string
						for j := int64(1); ; j++ {
							w := stalledWorld(ctx, rel, kind)
							s, ac := w.gateway(ctx)
							paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
							var once sync.Once
							beforeOp(ac, func(_ int64, steps []radosclient.Step) {
								if w.looksBack(kind, steps) {
									once.Do(func() { close(paused); <-resume })
								}
							})
							var first *op.PutResult
							var ferr error
							go func() {
								defer GinkgoRecover()
								defer close(done)
								first, ferr = s.Complete(ctx, w.completion(kind, "v1"), w.parts)
							}()
							select {
							case <-paused:
							case <-done:
								Fail("the completion never looked at its lock")
							}
							w.clock.Advance(lapsed)
							goOn := sync.OnceFunc(func() { close(resume); <-done; settle(s) })
							other, oc := w.gateway(ctx)
							at := ""
							n := beforeOp(oc, func(n int64, steps []radosclient.Step) {
								if n == j {
									at = opName(steps)
									goOn()
								}
							})
							var acked []string
							var serr error
							if abort {
								serr = other.Abort(ctx, w.up)
							} else {
								var second *op.PutResult
								if second, serr = other.Complete(ctx, w.completion(kind, "v2"), w.parts); serr == nil {
									acked = append(acked, second.Version)
								}
							}
							settle(other)
							ran := n.Load() >= j
							goOn()
							driver.WaitQuotaRefreshesForTest(s)
							driver.WaitQuotaRefreshesForTest(other)
							if ferr == nil {
								acked = append(acked, first.Version)
							}
							for _, f := range w.faults(ctx, kind, acked...) {
								bad = append(bad, fmt.Sprintf("before op %d (%s) of it, which answered %v, the completion %v: %s", j, at, serr, ferr, f))
							}
							if !ran {
								Expect(j).To(BeNumerically(">", 5))
								break
							}
						}
						Expect(bad).To(BeEmpty())
					})
				}
			})
		}
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("costs an ordinary completion one op, one over an object two and a replay one, on %v", rel), func(ctx SpecContext) {
			for _, kind := range stalledKinds {
				w := stalledWorld(ctx, rel, kind)
				// The first completion's removal of the meta object fails, so that
				// the second replays it.
				count := func(ac *aroundCluster, fail bool) *atomic.Int64 {
					var n atomic.Int64
					tally := func(steps []radosclient.Step) {
						if name := opName(steps); name == "assert_locked" || name == "CmpXattr SetXattr" {
							n.Add(1)
						}
					}
					ac.setBeforeRead(func(o *radosclient.ReadOp) { tally(o.Steps()) })
					ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						steps := o.Steps()
						tally(steps)
						if fail && callsMethod(steps, "check_conds") {
							return failWith(syscall.EIO)(send)
						}
						return send()
					})
					return &n
				}
				s, ac := w.gateway(ctx)
				n := count(ac, true)
				Expect(s.Complete(ctx, w.completion(kind, "v1"), w.parts)).Error().NotTo(HaveOccurred())
				settle(s)
				driver.WaitQuotaRefreshesForTest(s)
				Expect(n.Load()).To(Equal(map[bool]int64{false: 1, true: 2}[kind.over]), kind.name)

				before := w.head(kind.instance).Mtime
				w.later(lapsed)
				other, oc := w.gateway(ctx)
				n = count(oc, false)
				res, err := other.Complete(ctx, w.completion(kind, "v2"), w.parts)
				Expect(err).NotTo(HaveOccurred())
				settle(other)
				driver.WaitQuotaRefreshesForTest(other)
				Expect(n.Load()).To(Equal(int64(1)), kind.name)
				after := w.head(kind.instance)
				Expect(after.Mtime).To(Equal(before), kind.name)
				Expect(res.Epoch).To(Equal(after.Version), kind.name)
			}
		})
		// The abort of another upload ends the completion's index op. A retry of
		// the completion runs before each op that follows, after which the client
		// completes the upload again.
		It(fmt.Sprintf("leaves an upload that a retry can finish when its index op was ended, on %v", rel), func(ctx SpecContext) {
			rs := refusals()
			r := rs[slices.IndexFunc(rs, func(r refusal) bool { return r.other })]
			for k := int64(1); ; k++ {
				w := newRefusedWorld(ctx, rel, r)
				s, ac := w.gateway(ctx)
				var (
					mu           sync.Mutex
					n            int64
					ended, fired bool
					acked        []string
				)
				complete := func(s *driver.Store, instance string) error {
					u := *w.up
					u.Key.Instance, u.WriteTag = instance, "tx-"+instance
					res, err := s.Complete(ctx, &u, w.parts)
					if err == nil {
						acked = append(acked, res.Version)
					}
					settle(s)
					return err
				}
				var again error
				next := func(steps []radosclient.Step) {
					mu.Lock()
					ended = ended || callsMethod(steps, "bucket_complete_op")
					if ended {
						n++
					}
					run := ended && n == k
					fired = fired || run
					mu.Unlock()
					if !run {
						return
					}
					w.clock.Advance(lapsed)
					again = complete(w.s, "c2")
				}
				cause := onFirstMatching(r.at, func(send sendFunc) (uint64, error) { return r.during(ctx, w, send) })
				ac.setBeforeRead(func(o *radosclient.ReadOp) { next(o.Steps()) })
				ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					next(o.Steps())
					return cause(o, send)
				})
				err := complete(s, "c1")
				driver.WaitQuotaRefreshesForTest(s)
				w.later(lapsed)
				last := error(nil)
				if len(acked) == 0 {
					last = complete(w.s, "c3")
				}
				what := fmt.Sprintf("the retry ran before op %d; the completion answered %v, the retry %v and the next one %v", k, err, again, last)
				Expect(acked).NotTo(BeEmpty(), what)
				Expect(w.faults(ctx, stalledKind{instance: "c1", flags: meta.BucketVersioned}, acked...)).To(BeEmpty(), what)
				if !fired {
					Expect(k).To(BeNumerically(">", 5))
					break
				}
			}
		})
		// The entry of a null write that a gateway prepared is no longer behind a
		// version marker once the key has no other version: an rgw-go's delete of
		// the last one moves it to the plain key, and a radosgw's leaves it where
		// it was, the marker gone. Its op must still keep the parts, as a
		// completion of a radosgw's never looks at its lock.
		for _, by := range []string{"an rgw-go", "a radosgw"} {
			It(fmt.Sprintf("is seen by an abort when it prepared the null version of a key that lost its other version to %s, on %v", by, rel), func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.rec.Info.Flags |= meta.BucketVersionsSuspended
				Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
				w.prepared(ctx, "", "tx-1", rgwcls.OpAdd)
				at, gateway := "k", w.s
				if by == "a radosgw" {
					at = rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)
					r := newRGWWriter(w.c, w.s, w.rec, rel, "base")
					r.ReadHead(ctx)
					var ac *aroundCluster
					gateway, ac = w.gateway(ctx)
					ac.set(onFirst("bucket_clear_olh", func(sendFunc) (uint64, error) { return 0, r.ClearIndex(ctx) }))
				}
				Expect(gateway.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "base"}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
				settle(gateway)
				Expect(w.state().index).To(ConsistOf(HavePrefix("_multipart_"), HavePrefix("_multipart_"), HavePrefix("_multipart_"), at,
					rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false)))
				en, _ := w.c.Entry(rookIndexPool, "", indexShardOID(w.rec, "k"), at)
				Expect(en.Flags&rgwcls.FlagVerMarker).To(BeZero(), "no version marker is left")
				Expect(en.PendingMap).To(ConsistOf(HaveField("Tag", "tx-1")))
				w.later(time.Hour)
				stripes := w.stripesOf(w.head("v1"))
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				w.collect(ctx)
				Expect(w.state().data).To(ContainElements(stripes))
			})
		}
	}
})
