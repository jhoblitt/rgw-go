package driver_test

import (
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// refusal is one way the link of a completion's version is refused.
type refusal struct {
	name                 string
	ifMatch, ifNoneMatch string
	answer               error
	// first is whether the completion's version is the key's first.
	first bool
	// other is whether another upload of the key, whose version was never
	// linked, stands when the completion begins.
	other bool
	// lost is whether the key lists a delete marker and the version base over
	// it when the completion begins, and a radosgw's clear took its OLH entry.
	lost bool
	// at is the write op of the completion during which another request runs.
	at     func(*radosclient.WriteOp) bool
	during func(context.Context, *refusedWorld, sendFunc) (uint64, error)
}

func writesHead(o *radosclient.WriteOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.SetXattrStep)
		return ok && x.Name == meta.AttrManifest
	})
}

func linksVersion(o *radosclient.WriteOp) bool { return callsMethod(o.Steps(), "bucket_link_olh") }

// linksAbove matches the link sent over a key whose OLH entry is gone, which
// alone does not require that there is one.
func linksAbove(o *radosclient.WriteOp) bool {
	return linksVersion(o) && !slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.OmapCmpStep)
		return ok && x.Op == radosclient.CmpGT
	})
}

// looksBelow matches the read of a name's first versions that a link above a
// lost OLH entry rests on.
func looksBelow(o *radosclient.ReadOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.OmapGetValsStep)
		return ok && x.StartAfter == "k" && x.Max > 2
	})
}

// takesRecord matches the write op that takes the completion record off a
// meta object.
func takesRecord(o *radosclient.WriteOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.RmXattrStep)
		return ok && x.Name == "user.rgw.mp_completion_tag"
	})
}

func putsAnother(ctx context.Context, w *refusedWorld, send sendFunc) (uint64, error) {
	GinkgoHelper()
	w.another(ctx)
	return send()
}

func refusals() []refusal {
	return []refusal{
		{
			name: "an If-None-Match that another write voided before the link", ifNoneMatch: "*", answer: op.ErrPreconditionFailed,
			first: true, at: writesHead, during: putsAnother,
		},
		{
			name: "an If-Match that another write voided before the link", ifMatch: md5hex("x"), answer: op.ErrPreconditionFailed,
			at: writesHead, during: putsAnother,
		},
		{
			name: "an If-None-Match that another write voided under the link", ifNoneMatch: "*", answer: op.ErrPreconditionFailed,
			first: true, at: linksVersion, during: putsAnother,
		},
		{
			name: "an If-Match that another write voided under the link", ifMatch: md5hex("x"), answer: op.ErrPreconditionFailed,
			at: linksVersion, during: putsAnother,
		},
		{
			name: "an abort of another upload that ended its op", answer: op.ErrSlowDown,
			other: true, at: writesHead, during: func(ctx context.Context, w *refusedWorld, send sendFunc) (uint64, error) {
				w.later(121 * time.Second)
				Expect(w.s.Abort(ctx, w.otherUp)).To(Succeed())
				return send()
			},
		},
		{
			name: "the index", answer: op.ErrUnknown,
			at: linksVersion, during: func(_ context.Context, _ *refusedWorld, send sendFunc) (uint64, error) {
				return failWith(syscall.EIO)(send)
			},
		},
		{
			name: "an If-Match that another write voided under the link above a lost OLH entry", ifMatch: md5hex("x"), answer: op.ErrPreconditionFailed,
			lost: true, at: linksAbove, during: putsAnother,
		},
	}
}

// refusedWorld is an upload of k in a versioned bucket, whose completion as
// c1 is refused its link by r.
type refusedWorld struct {
	*unlinkedWorld
	r       refusal
	otherUp *op.Upload
}

func newRefusedWorld(ctx context.Context, rel denc.Release, r refusal) *refusedWorld {
	GinkgoHelper()
	w := &refusedWorld{r: r}
	switch {
	case r.other:
		first := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
		w.unlinkedWorld, w.otherUp = &unlinkedWorld{partWorld: first.partWorld, rel: rel}, first.up
	default:
		w.unlinkedWorld = &unlinkedWorld{partWorld: newPartWorld(ctx, rel, nil), rel: rel}
		w.rec.Info.Flags |= meta.BucketVersioned
		Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
		if r.lost {
			_, err := w.s.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			settle(w.s)
		}
		if !r.first {
			w.putOver(ctx, "base")
		}
		if r.lost {
			w.clearAsRadosgw(ctx)
		}
	}
	w.start(ctx)
	return w
}

// clearAsRadosgw clears the key's OLH entry as a radosgw does whose removal of
// the key's OLH head failed.
func (w *refusedWorld) clearAsRadosgw(ctx context.Context) {
	GinkgoHelper()
	rw := newRGWWriter(w.c, w.s, w.rec, w.rel, "")
	rw.ReadHead(ctx)
	Expect(rw.ClearIndex(ctx)).To(Succeed())
	_, ok := w.c.OLHEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), "k")
	Expect(ok).To(BeFalse())
}

// lostEntry is the refusal by a write under a link above a lost OLH entry.
func lostEntry() refusal {
	rs := refusals()
	return rs[slices.IndexFunc(rs, func(r refusal) bool { return r.lost })]
}

// another puts a version of the key with an ETag of its own.
func (w *refusedWorld) another(ctx context.Context) {
	GinkgoHelper()
	_, err := w.s.PutObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "other"}, strings.NewReader("yy"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 2})
	Expect(err).NotTo(HaveOccurred())
	settle(w.s)
}

// putNull writes body as the null version, as a gateway that sees the bucket's
// versioning suspended does.
func (w *refusedWorld) putNull(ctx context.Context, body string) {
	GinkgoHelper()
	Expect(w.putNullOn(ctx, w.s, body)).To(Succeed())
	settle(w.s)
}

func (w *refusedWorld) putNullOn(ctx context.Context, s *driver.Store, body string) error {
	rec := *w.rec
	rec.Info.Flags |= meta.BucketVersionsSuspended
	_, err := s.PutObject(ctx, &rec, meta.ObjKey{Name: "k"}, strings.NewReader(body), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: int64(len(body))})
	return err
}

// showsVersion matches the write op by which a replay brings the key's head
// to a logged change.
func showsVersion(o *radosclient.WriteOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.SetXattrStep)
		return ok && x.Name == meta.AttrOLHVer && len(x.Value) > 0
	})
}

// unshown runs put on a gateway none of whose replays reaches the key's head,
// and takes off the head the modifications put left pending, as a radosgw
// cancels its own after a link that timed out.
func (w *refusedWorld) unshown(ctx context.Context, put func(*driver.Store) error) {
	GinkgoHelper()
	pending := func() []string {
		return slices.DeleteFunc(slices.Collect(maps.Keys(w.head("").Xattrs)), func(k string) bool { return !strings.HasPrefix(k, meta.AttrOLHPendingPrefix) })
	}
	before := pending()
	s, ac := w.gateway(ctx)
	ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
		if showsVersion(o) {
			return failWith(syscall.EIO)(send)
		}
		return send()
	})
	_ = put(s) //nolint:errcheck // its replay fails
	settle(s)
	driver.WaitQuotaRefreshesForTest(s)
	for _, k := range pending() {
		if !slices.Contains(before, k) {
			delete(w.head("").Xattrs, k)
		}
	}
	e, _ := w.c.OLHEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), "k")
	Expect(e.PendingLog).NotTo(BeEmpty())
}

// raise leaves the key's OLH entry at an epoch above its head's olh.ver with
// nothing logged: put runs over a delete marker, whose removal follows.
func (w *refusedWorld) raise(ctx context.Context, put func()) {
	GinkgoHelper()
	_, err := w.s.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
	Expect(err).NotTo(HaveOccurred())
	settle(w.s)
	e, _ := w.c.OLHEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), "k")
	Expect(e.DeleteMarker).To(BeTrue())
	put()
	_, err = w.s.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: e.Key.Instance}, op.DeleteParams{})
	Expect(err).NotTo(HaveOccurred())
	settle(w.s)
	e, _ = w.c.OLHEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), "k")
	Expect(e.PendingLog).To(BeEmpty())
	Expect(strconv.FormatUint(e.Epoch, 10)).NotTo(Equal(strings.TrimRight(string(w.head("").Xattrs[meta.AttrOLHVer]), "\x00")))
}

// completes completes the upload as instance through s, under the refusal's
// conditions when cond.
func (w *refusedWorld) completes(ctx context.Context, s *driver.Store, instance string, cond bool) error {
	u := *w.up
	u.Key.Instance, u.WriteTag = instance, "tx-"+instance
	if cond {
		u.IfMatch, u.IfNoneMatch = w.r.ifMatch, w.r.ifNoneMatch
	}
	_, err := s.Complete(ctx, &u, w.parts)
	settle(s)
	return err
}

// refused completes the upload as c1 on a gateway of its own, whose link is
// refused, every write op of it going through around as well.
func (w *refusedWorld) refused(ctx context.Context, around func(o *radosclient.WriteOp, send sendFunc) (uint64, error)) error {
	GinkgoHelper()
	s, ac := w.gateway(ctx)
	ran := false
	cause := onFirstMatching(w.r.at, func(send sendFunc) (uint64, error) {
		driver.WaitQuotaRefreshesForTest(s)
		ran = true
		return w.r.during(ctx, w, send)
	})
	ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
		if around == nil {
			return cause(o, send)
		}
		return around(o, func() (uint64, error) { return cause(o, send) })
	})
	err := w.completes(ctx, s, "c1", true)
	driver.WaitQuotaRefreshesForTest(s)
	Expect(ran).To(BeTrue())
	return err
}

// refusedAt is refused on a gateway that stops at its k-th write after the one
// during which the other request ran, and reports how many it tried from that
// one on. Two hours then pass.
func (w *refusedWorld) refusedAt(ctx context.Context, k int) int {
	GinkgoHelper()
	var (
		writes  atomic.Int64
		started atomic.Bool // the index ops the completion does not await come from other goroutines
	)
	_ = w.refused(ctx, func(o *radosclient.WriteOp, send sendFunc) (uint64, error) { //nolint:errcheck // the caller judges what it left
		if w.r.at(o) {
			started.Store(true)
		}
		if !started.Load() {
			return send()
		}
		if writes.Add(1) > int64(k) {
			return failWith(syscall.EIO)(send)
		}
		return send()
	})
	w.later(2 * time.Hour)
	return int(writes.Load())
}

func (w *refusedWorld) record() string {
	o := w.c.Object(extraPoolName, "", w.mOID)
	if o == nil {
		return "no meta object"
	}
	return string(o.Xattrs["user.rgw.mp_completion_tag"]) + string(o.Xattrs["user.rgw.mp_completion_instance"])
}

// queued is the upload's objects the GC has been given.
func (w *refusedWorld) queued() []string {
	settle(w.s)
	return slices.DeleteFunc(chainOIDs(allGCEntries(w.c)), func(oid string) bool { return !strings.Contains(oid, w.up.ID) })
}

// left is dataLeft, but the head of the version other.
func (w *refusedWorld) left(ctx context.Context) []string {
	GinkgoHelper()
	return slices.DeleteFunc(w.dataLeft(ctx), func(oid string) bool { return oid == w.headOID("other") })
}

// only expects the version instance to be whole and nothing else of the
// upload's to be left.
func (w *refusedWorld) only(ctx context.Context, instance, why string) {
	GinkgoHelper()
	w.whole(ctx, instance)
	Expect(w.left(ctx)).To(ConsistOf(append(w.stripes(ctx, instance), w.headOID(instance))), why)
}

// asRadosgwCompletes completes the upload as a radosgw does, which reads no
// record.
func (w *refusedWorld) asRadosgwCompletes(ctx context.Context, instance string) error {
	w.asRadosgw()
	return w.completes(ctx, w.s, instance, false)
}

var _ = Describe("a completion whose link is refused", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, r := range refusals() {
			Describe(fmt.Sprintf("on %v, by %s,", rel, r.name), func() {
				var w *refusedWorld
				BeforeEach(func(ctx SpecContext) { w = newRefusedWorld(ctx, rel, r) })

				It("removes its version and its record, and queues none of its parts", func(ctx SpecContext) {
					Expect(w.refused(ctx, nil)).To(MatchError(r.answer))
					Expect(w.head("c1")).To(BeNil())
					_, ok := w.entry("c1")
					Expect(ok).To(BeFalse())
					Expect(w.record()).To(BeEmpty())
					Expect(w.queued()).To(BeEmpty())
					Expect(w.send(ctx, http.MethodGet, "/plain?versions", "").Body.String()).NotTo(ContainSubstring("<VersionId>c1<"))
				})
				It("is completed by a retry", func(ctx SpecContext) {
					Expect(w.refused(ctx, nil)).To(MatchError(r.answer))
					if r.ifMatch+r.ifNoneMatch != "" {
						Expect(w.completes(ctx, w.s, "c2", true)).To(MatchError(op.ErrPreconditionFailed), "with its condition")
					}
					Expect(w.completes(ctx, w.s, "c3", false)).To(Succeed())
					w.only(ctx, "c3", "")
				})
				It("is completed by a radosgw's retry, over parts the GC leaves", func(ctx SpecContext) {
					Expect(w.refused(ctx, nil)).To(MatchError(r.answer))
					Expect(w.asRadosgwCompletes(ctx, "c2")).To(Succeed())
					w.only(ctx, "c2", "")
				})
				It("is aborted, which frees every part", func(ctx SpecContext) {
					Expect(w.refused(ctx, nil)).To(MatchError(r.answer))
					Expect(w.s.Abort(ctx, w.up)).To(Succeed())
					Expect(w.left(ctx)).To(BeEmpty())
					Expect(w.state().index).NotTo(ContainElement(ContainSubstring(w.up.ID)))
				})
				It("loses nothing wherever its gateway stops", func(ctx SpecContext) {
					for k := 1; ; k++ {
						at := fmt.Sprintf("write %d", k)
						tried := w.refusedAt(ctx, k)
						Expect(w.queued()).To(BeEmpty(), at)
						Expect(w.asRadosgwCompletes(ctx, "c2")).To(Succeed(), at)
						w.whole(ctx, "c2")

						w = newRefusedWorld(ctx, rel, r)
						w.refusedAt(ctx, k)
						if err := w.completes(ctx, w.s, "c2", false); err == nil {
							Expect(w.c.Object(extraPoolName, "", w.mOID)).To(BeNil(), at)
							instance := "c2"
							if w.head("c1") != nil {
								instance = "c1"
							}
							w.only(ctx, instance, at)
						} else {
							Expect(err).To(MatchError(op.ErrInternalError), at)
							Expect(w.s.Abort(ctx, w.up)).To(Succeed(), at)
							Expect(w.left(ctx)).To(BeEmpty(), at)
						}

						w = newRefusedWorld(ctx, rel, r)
						w.refusedAt(ctx, k)
						linked := strings.Contains(w.send(ctx, http.MethodGet, "/plain?versions", "").Body.String(), "<VersionId>c1<")
						Expect(linked).To(BeFalse(), at)
						Expect(w.s.Abort(ctx, w.up)).To(Succeed(), at)
						Expect(w.left(ctx)).To(BeEmpty(), at)
						if tried < k {
							Expect(k).To(BeNumerically(">", 4))
							return
						}
						w = newRefusedWorld(ctx, rel, r)
					}
				})
				It("queues none of its parts though a reader replays the key's OLH before any write that follows", func(ctx SpecContext) {
					for k := int64(1); ; k++ {
						var (
							writes  atomic.Int64
							started atomic.Bool
						)
						err := w.refused(ctx, func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
							if !started.Load() {
								started.Store(w.r.at(o))
								return send()
							}
							if writes.Add(1) == k {
								_, _ = w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k"}) //nolint:errcheck // the key may have no version yet
								settle(w.s)
							}
							return send()
						})
						Expect(err).To(HaveOccurred())
						Expect(w.queued()).To(BeEmpty(), "write %d", k)
						Expect(w.asRadosgwCompletes(ctx, "c2")).To(Succeed())
						w.whole(ctx, "c2")
						if writes.Load() < k {
							return
						}
						w = newRefusedWorld(ctx, rel, r)
					}
				})
				It("leaves the record of a later completion that took its lapsed lock", func(ctx SpecContext) {
					later := func() {
						o := w.c.Object(extraPoolName, "", w.mOID)
						o.Xattrs["user.rgw.mp_completion_tag"] = []byte("tx-later\x00")
						o.Xattrs["user.rgw.mp_completion_instance"] = []byte("c9")
					}
					Expect(w.refused(ctx, beforeFirst(takesRecord, later))).To(MatchError(r.answer))
					Expect(w.record()).To(Equal("tx-later\x00c9"))
				})
			})
		}

		Describe(fmt.Sprintf("on %v", rel), func() {
			It("keeps its parts when a retry that finds its record is refused under its own link", func(ctx SpecContext) {
				r := refusals()[3]
				w := newRefusedWorld(ctx, rel, r)
				s, ac := w.gateway(ctx)
				ac.set(onFirst("bucket_link_olh", failWith(syscall.ETIMEDOUT)))
				Expect(w.completes(ctx, s, "c1", true)).To(MatchError(op.ErrRequestTimedOut))
				w.later(2 * time.Hour)
				ac.set(onFirst("bucket_link_olh", func(send sendFunc) (uint64, error) { return putsAnother(ctx, w, send) }))
				Expect(w.completes(ctx, s, "c2", true)).To(MatchError(op.ErrPreconditionFailed))
				driver.WaitQuotaRefreshesForTest(s)
				Expect(w.queued()).To(BeEmpty())
				Expect(w.completes(ctx, w.s, "c3", false)).To(Succeed())
				w.only(ctx, "c1", "the version the record names")
			})
			// The key's current version is base, the null version, or it has
			// none, and another request changes that before each op of the
			// completion in turn.
			deletes := func(instance string) func(context.Context, *refusedWorld) {
				return func(ctx context.Context, w *refusedWorld) {
					_, err := w.s.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: instance}, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
					settle(w.s)
				}
			}
			writes := func(ctx context.Context, w *refusedWorld) { w.another(ctx) }
			writesNull := func(ctx context.Context, w *refusedWorld) { w.putNull(ctx, "yy") }
			for _, c := range []struct {
				what   string
				r      refusal
				before func(context.Context, *refusedWorld)
				change func(context.Context, *refusedWorld)
			}{
				{what: "an If-None-Match beside a write", r: refusals()[0], change: writes},
				{what: "an If-Match beside a write", r: refusals()[1], change: writes},
				{what: "an If-Match beside a delete marker", r: refusals()[1], change: deletes("")},
				{what: "an If-Match beside a delete of the version it matched", r: refusals()[1], change: deletes("base")},
				{
					what: "an If-Match beside a write, the OLH entry raised,", r: refusals()[1], change: writes,
					before: func(ctx context.Context, w *refusedWorld) { w.raise(ctx, func() { w.putOver(ctx, "top") }) },
				},
				{
					what: "an If-Match of the null version beside another write of it", r: refusals()[1], change: writesNull,
					before: func(ctx context.Context, w *refusedWorld) { w.putNull(ctx, "x") },
				},
				{
					what: "an If-Match of the null version beside another write of it, the OLH entry raised,", r: refusals()[1], change: writesNull,
					before: func(ctx context.Context, w *refusedWorld) { w.raise(ctx, func() { w.putNull(ctx, "x") }) },
				},
				{
					what: "an If-Match of the null version beside another write of it that no replay shows", r: refusals()[1],
					before: func(ctx context.Context, w *refusedWorld) { w.putNull(ctx, "x") },
					change: func(ctx context.Context, w *refusedWorld) {
						w.unshown(ctx, func(s *driver.Store) error { return w.putNullOn(ctx, s, "yy") })
					},
				},
			} {
				It(c.what+" succeeds only on the version its condition held on", func(ctx SpecContext) {
					ends := map[bool]int{}
					for k := int64(1); ; k++ {
						w := newRefusedWorld(ctx, rel, c.r)
						if c.before != nil {
							c.before(ctx, w)
						}
						s, ac := w.gateway(ctx)
						var ops atomic.Int64
						before := func() {
							if ops.Add(1) == k {
								c.change(ctx, w)
							}
						}
						ac.setBeforeRead(func(*radosclient.ReadOp) { before() })
						// Whether the change came before the link landed.
						linked, late := false, false
						ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
							before()
							ver, err := send()
							if err == nil && linksVersion(o) {
								linked, late = true, ops.Load() < k
							}
							return ver, err
						})
						err := w.completes(ctx, s, "c1", true)
						driver.WaitQuotaRefreshesForTest(s)
						tried := ops.Load()
						if tried < k {
							Expect(err).NotTo(HaveOccurred())
							break
						}
						ends[err == nil]++
						Expect(err == nil).To(Equal(linked && late), "op %d: %v", k, err)
						if err != nil {
							Expect(w.record()).To(BeEmpty(), "op %d", k)
							Expect(w.queued()).To(BeEmpty(), "op %d", k)
						}
						Expect(w.completes(ctx, w.s, "c2", false)).To(Or(Succeed(), MatchError(op.ErrCompletionInProgress)))
						w.whole(ctx, map[bool]string{true: "c1", false: "c2"}[err == nil])
					}
					Expect(ends[true]).To(BeNumerically(">", 3))
					Expect(ends[false]).To(BeNumerically(">", 5))
				})
			}
			It("links under a condition that holds though a delete marker's removal raised the OLH entry's epoch", func(ctx SpecContext) {
				for i, c := range []struct {
					r   refusal
					put func(context.Context, *refusedWorld)
				}{
					{r: refusals()[1], put: func(ctx context.Context, w *refusedWorld) { w.putOver(ctx, "top") }},
					{r: refusals()[1], put: func(ctx context.Context, w *refusedWorld) { w.putNull(ctx, "x") }},
					{r: refusal{ifNoneMatch: "*"}, put: func(ctx context.Context, w *refusedWorld) { deletes("")(ctx, w) }},
					{r: refusal{ifNoneMatch: md5hex("another")}, put: func(ctx context.Context, w *refusedWorld) { w.putOver(ctx, "top") }},
				} {
					w := newRefusedWorld(ctx, rel, c.r)
					w.raise(ctx, func() { c.put(ctx, w) })
					Expect(w.completes(ctx, w.s, "c1", true)).To(Succeed(), "%d", i)
					w.whole(ctx, "c1")
				}
			})
			It("answers 412 past its wait for a version linked in the index that no replay brings to the key's head", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, refusals()[1])
				var linked atomic.Bool
				s, ac := w.gateway(ctx)
				ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if linksVersion(o) {
						linked.Store(true)
					}
					if showsVersion(o) {
						return failWith(syscall.EIO)(send)
					}
					return send()
				})
				w.unshown(ctx, func(s *driver.Store) error {
					_, err := s.PutObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "other"}, strings.NewReader("yy"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 2})
					return err
				})
				waits := 0
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					waits++
					return nil
				})
				Expect(w.completes(ctx, s, "c1", true)).To(MatchError(op.ErrPreconditionFailed))
				driver.WaitQuotaRefreshesForTest(s)
				Expect(waits).To(Equal(8))
				Expect(linked.Load()).To(BeFalse())
				Expect(w.head("c1")).To(BeNil())
				Expect(w.queued()).To(BeEmpty())
				Expect(w.completes(ctx, w.s, "c2", false)).To(Succeed())
				w.whole(ctx, "c2")
			})
			It("answers 412 when the key's head is an older copy than the index's current version", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, refusals()[1])
				old := maps.Clone(w.head("").Xattrs)
				w.another(ctx)
				for _, k := range []string{meta.AttrOLHInfo, meta.AttrOLHVer} {
					w.head("").Xattrs[k] = old[k]
				}
				s, _ := w.gateway(ctx)
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
				Expect(w.completes(ctx, s, "c1", true)).To(MatchError(op.ErrPreconditionFailed))
				driver.WaitQuotaRefreshesForTest(s)
				Expect(w.head("c1")).To(BeNil())
				Expect(w.queued()).To(BeEmpty())
			})
			It("keeps a version that a retry adopted and acknowledged before any write of its removal", func(ctx SpecContext) {
				acked := 0
				for k := int64(1); ; k++ {
					w := newRefusedWorld(ctx, rel, refusals()[5])
					var (
						writes  atomic.Int64
						started atomic.Bool
						version string
					)
					retries := func() {
						w.later(11 * time.Minute)
						u := *w.up
						u.Key.Instance, u.WriteTag = "c2", "tx-c2"
						res, err := w.s.Complete(ctx, &u, w.parts)
						settle(w.s)
						if err == nil {
							version = res.Version
						}
					}
					Expect(w.refused(ctx, func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if !started.Load() {
							started.Store(w.r.at(o))
							return send()
						}
						if writes.Add(1) == k {
							retries()
						}
						return send()
					})).NotTo(Succeed())
					if version != "" {
						w.whole(ctx, version)
						if version == "c1" {
							acked++
						}
					}
					if writes.Load() < k {
						Expect(acked).NotTo(BeZero())
						return
					}
				}
			})
			It("starts no removal of a version whose link landed though its replay failed", func(ctx SpecContext) {
				for _, errno := range []syscall.Errno{syscall.EIO, syscall.ETIMEDOUT} {
					w := newRefusedWorld(ctx, rel, refusals()[1])
					var (
						linked   atomic.Bool
						prepares atomic.Int64
					)
					s, ac := w.gateway(ctx)
					ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if showsVersion(o) {
							return failWith(errno)(send)
						}
						if linked.Load() && callsMethod(o.Steps(), "bucket_prepare_op") {
							prepares.Add(1)
						}
						ver, err := send()
						if err == nil && linksVersion(o) {
							linked.Store(true)
						}
						return ver, err
					})
					Expect(w.completes(ctx, s, "c1", true)).NotTo(Succeed(), "%v", errno)
					driver.WaitQuotaRefreshesForTest(s)
					Expect(linked.Load()).To(BeTrue())
					Expect(prepares.Load()).To(BeZero(), "%v", errno)
					e, _ := w.entry("c1")
					Expect(e.PendingMap).To(BeEmpty())
					Expect(w.record()).To(Equal("tx-c1\x00c1"))
					Expect(w.queued()).To(BeEmpty())
					w.later(11 * time.Minute)
					Expect(w.completes(ctx, w.s, "c2", true)).To(Succeed(), "%v", errno)
					Expect(w.head("c2")).To(BeNil())
					w.only(ctx, "c1", errno.Error())
				}
			})
			It("sees a version linked in the index that the key's head does not show", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, refusals()[1])
				w.unshown(ctx, func(s *driver.Store) error {
					_, err := s.PutObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "other"}, strings.NewReader("yy"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 2})
					return err
				})
				Expect(w.completes(ctx, w.s, "c1", true)).To(MatchError(op.ErrPreconditionFailed))
				Expect(w.head("c1")).To(BeNil())
				Expect(w.queued()).To(BeEmpty())
			})
			It("links under a condition over an OLH entry that a stopped clear left behind", func(ctx SpecContext) {
				r := refusals()[0]
				r.first = false
				w := newRefusedWorld(ctx, rel, r)
				s, ac := w.gateway(ctx)
				ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_clear_olh") {
						return failWith(syscall.EIO)(send)
					}
					return send()
				})
				_, err := s.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "base"}, op.DeleteParams{})
				Expect(err).To(HaveOccurred())
				settle(s)
				driver.WaitQuotaRefreshesForTest(s)
				_, ok := w.c.OLHEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), "k")
				Expect(ok).To(BeTrue())
				Expect(w.completes(ctx, w.s, "c1", true)).To(Succeed())
				w.only(ctx, "c1", "")
			})
			It("links under a condition on the shard the bucket now names", func(ctx SpecContext) {
				for i, r := range refusals()[:2] {
					w := newRefusedWorld(ctx, rel, r)
					stale := w.reshard(ctx)
					w.c.Remove(rookIndexPool, "", indexShardOID(stale.Bucket, "k"))
					u := *stale
					u.Key.Instance, u.IfMatch, u.IfNoneMatch = "c1", r.ifMatch, r.ifNoneMatch
					Expect(w.complete(ctx, &u, w.parts...)).To(Succeed(), "%d", i)
					w.only(ctx, "c1", r.name)
				}
			})
			It("links under its condition though a delete clears the key's OLH entry under the link", func(ctx SpecContext) {
				r := refusals()[0]
				r.first = false
				w := newRefusedWorld(ctx, rel, r)
				deleter, dc := w.gateway(ctx)
				headGone, clears, deleted := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				dc.set(onFirst("bucket_clear_olh", func(send sendFunc) (uint64, error) {
					close(headGone)
					<-clears
					return send()
				}))
				go func() {
					_, err := deleter.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "base"}, op.DeleteParams{})
					deleted <- err
				}()
				Eventually(ctx, headGone).Should(BeClosed())
				s, ac := w.gateway(ctx)
				ac.set(onFirst("bucket_link_olh", func(send sendFunc) (uint64, error) {
					close(clears)
					Expect(<-deleted).NotTo(HaveOccurred())
					_, ok := w.c.OLHEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), "k")
					Expect(ok).To(BeFalse())
					return send()
				}))
				Expect(w.completes(ctx, s, "c1", true)).To(Succeed())
				settle(deleter)
				driver.WaitQuotaRefreshesForTest(s)
				driver.WaitQuotaRefreshesForTest(deleter)
				w.only(ctx, "c1", "")
			})
			It("links under its condition above a lost OLH entry, whatever a radosgw links there meanwhile", func(ctx SpecContext) {
				for _, meanwhile := range []bool{false, true} {
					w := newRefusedWorld(ctx, rel, lostEntry())
					s, ac := w.gateway(ctx)
					ac.set(onFirstMatching(linksAbove, func(send sendFunc) (uint64, error) {
						if meanwhile { // its entry starts at epoch 2, which no replay takes, so base stays current
							rw := newRGWWriter(w.c, w.s, w.rec, rel, "r")
							for _, step := range []func(context.Context){rw.Prepare, rw.Complete, rw.ReadHead, rw.InitRetrying, rw.Link} {
								step(ctx)
							}
						}
						return send()
					}))
					Expect(w.completes(ctx, s, "c1", true)).To(Succeed(), "%t", meanwhile)
					driver.WaitQuotaRefreshesForTest(s)
					st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k"})
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Key.Instance).To(Equal("c1"), "%t", meanwhile)
					list := w.c.ListEntries(rookIndexPool, "", indexShardOID(w.rec, "k"), "k")
					Expect(list[0].Key.Instance).To(Equal("c1"), "%t", meanwhile)
					Expect(list).To(HaveLen(map[bool]int{false: 3, true: 4}[meanwhile]))
					w.whole(ctx, "c1")
				}
			})
			It("is refused when another write lands between its condition's check and its look below a lost OLH entry", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, lostEntry())
				s, ac := w.gateway(ctx)
				var looks atomic.Int64
				ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
					if looksBelow(o) && looks.Add(1) == 1 {
						w.another(ctx)
					}
					return nil
				})
				Expect(w.completes(ctx, s, "c1", true)).To(MatchError(op.ErrPreconditionFailed))
				ac.setReadCtx(nil)
				driver.WaitQuotaRefreshesForTest(s)
				Expect(looks.Load()).To(BeEquivalentTo(1))
				Expect(w.head("c1")).To(BeNil())
				st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Key.Instance).To(Equal("other"))
			})
			It("is completed by a retry when its look at the versions below a lost OLH entry failed", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, lostEntry())
				s, ac := w.gateway(ctx)
				var looks atomic.Int64
				ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
					if looksBelow(o) {
						looks.Add(1)
						return &radosclient.Error{Errno: int32(syscall.EIO)}
					}
					return nil
				})
				Expect(w.completes(ctx, s, "c1", true)).NotTo(Succeed())
				ac.setReadCtx(nil)
				driver.WaitQuotaRefreshesForTest(s)
				Expect(looks.Load()).To(BeEquivalentTo(1))
				Expect(w.head("c1")).To(BeNil())
				Expect(w.record()).To(BeEmpty())
				Expect(w.queued()).To(BeEmpty())
				Expect(w.completes(ctx, w.s, "c2", true)).To(Succeed())
				w.only(ctx, "c2", "")
			})
			It("keeps its record when another request removed its version's head, whose parts may be queued", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, refusals()[5])
				s, ac := w.gateway(ctx)
				ac.set(onFirst("bucket_link_olh", func(send sendFunc) (uint64, error) {
					w.c.Remove(testDataPool, "", w.headOID("c1"))
					return failWith(syscall.EIO)(send)
				}))
				Expect(w.completes(ctx, s, "c1", false)).NotTo(Succeed())
				driver.WaitQuotaRefreshesForTest(s)
				Expect(w.record()).To(Equal("tx-c1\x00c1"))
				Expect(w.completes(ctx, w.s, "c2", false)).To(MatchError(op.ErrInternalError))
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				Expect(w.left(ctx)).To(BeEmpty())
			})
			It("takes its object off the quota cache and leaves its parts' bytes on it", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, refusals()[5])
				s, ac := w.gateway(ctx)
				_, err := s.PutObject(ctx, w.rec, meta.ObjKey{Name: "warm", Instance: "w1"}, strings.NewReader("yy"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 2})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				driver.WaitQuotaRefreshesForTest(s)
				before := driver.CachedBucketStatsForTest(s, w.rec)
				Expect(before.NumObjects).NotTo(BeZero())
				ac.set(onFirst("bucket_link_olh", failWith(syscall.EIO)))
				Expect(w.completes(ctx, s, "c1", false)).NotTo(Succeed())
				driver.WaitQuotaRefreshesForTest(s)
				Expect(w.head("c1")).To(BeNil())
				Expect(driver.CachedBucketStatsForTest(s, w.rec)).To(Equal(before))
			})
			It("frees the tails of a PutObject refused so", func(ctx SpecContext) {
				w := newRefusedWorld(ctx, rel, refusals()[1])
				s, ac := w.gateway(ctx)
				ac.set(onFirstMatching(writesHead, func(send sendFunc) (uint64, error) { return putsAnother(ctx, w, send) }))
				_, err := s.PutObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "c1"}, strings.NewReader(strings.Repeat("z", 6<<20)),
					op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 6 << 20, IfMatch: md5hex("x")})
				Expect(err).To(MatchError(op.ErrPreconditionFailed))
				settle(s)
				driver.WaitQuotaRefreshesForTest(s)
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				Expect(w.left(ctx)).To(BeEmpty())
			})
		})
	}
})

// beforeFirst is an around that runs before ahead of the first write op
// match takes.
func beforeFirst(match func(*radosclient.WriteOp) bool, before func()) func(*radosclient.WriteOp, sendFunc) (uint64, error) {
	return onFirstMatching(match, func(send sendFunc) (uint64, error) {
		before()
		return send()
	})
}
