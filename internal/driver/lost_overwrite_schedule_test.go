package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// scheduleSeeds is the schedules each release and bucket runs in the suite.
const scheduleSeeds = 250

// actorKey carries a scheduled request's actor in its context.
type actorKey struct{}

// actor is one request of a schedule. start and end are the scheduler's step
// at which it was first let run and at which it answered.
type actor struct {
	name       string
	do         func(ctx context.Context) error
	body       string // what it stores, for a write of data
	turn       chan struct{}
	start, end int
	err        error
	done       bool
	// sawTag and sawBody are the tail tag and the data of the head an
	// attribute write read, and tags what it wrote.
	sawTag, tags, sawBody string
	// streams is the ETag of the data a copy of the key onto itself read, when
	// it stores it anew: no guard ties its head write to the head it read, so
	// it is a write of that data like any other, a radosgw's too.
	streams string
}

// schedule runs requests one RADOS op at a time, each op's request picked at
// random among those with one to send, so that a seed is one interleaving.
type schedule struct {
	arrived chan struct{}
	trace   []string
}

// gate parks the request ctx belongs to until its next turn.
func (s *schedule) gate(ctx context.Context) {
	a, ok := ctx.Value(actorKey{}).(*actor)
	if !ok {
		return
	}
	s.arrived <- struct{}{}
	<-a.turn
}

// gatedWrite reports whether o is a step of the protocol between requests, a
// head's or the index's op, and not a tail's data or the GC's.
func gatedWrite(o *radosclient.WriteOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		switch x := st.(type) {
		case *radosclient.SetXattrStep, *radosclient.RmXattrStep, *radosclient.CmpXattrStep:
			return true
		case *radosclient.ExecStep:
			return strings.HasPrefix(x.Method, "bucket_") || strings.HasPrefix(x.Method, "obj_")
		}
		return false
	})
}

// existing is a read of a head as the handlers take it: a missing one is
// NoSuchKey.
func existing(st *op.ObjectState, err error) (*op.ObjectState, error) {
	if err == nil && !st.Exists {
		err = op.ErrNoSuchKey
	}
	return st, err
}

// run runs actors to their ends; quiet waits for what no request waits for.
func (s *schedule) run(ctx context.Context, r *rand.Rand, actors []*actor, quiet func()) {
	GinkgoHelper()
	live := slices.Clone(actors)
	for _, a := range actors {
		a.turn = make(chan struct{})
		go func() {
			defer GinkgoRecover()
			<-a.turn
			a.err = a.do(context.WithValue(ctx, actorKey{}, a))
			a.done = true
			s.arrived <- struct{}{}
		}()
	}
	for step := 1; len(live) > 0; step++ {
		a := live[r.IntN(len(live))]
		if a.start == 0 {
			a.start = step
		}
		a.turn <- struct{}{}
		select {
		case <-s.arrived:
		case <-time.After(20 * time.Second):
			Fail(fmt.Sprintf("%s neither sent an op nor answered: %v", a.name, s.trace))
		}
		quiet()
		s.trace = append(s.trace, a.name)
		if a.done {
			a.end = step
			s.trace = append(s.trace, fmt.Sprintf("%s=%v", a.name, a.err))
			live = slices.DeleteFunc(live, func(b *actor) bool { return b == a })
		}
	}
}

// Overwrites, attribute writes, fences, copies, transitions and deletes of
// one key, through two gateways, in random interleavings. Whatever the
// interleaving, a write of data answered 200 has its data on the key, or a
// request that did not end before the write began took its place, and that
// is judged against every request, so neither an overwrite lost to a change
// that wrote no data nor one landing over a newer one passes.
var _ = Describe("a random schedule of the writes of one key", func() {
	runSeed := func(ctx context.Context, release denc.Release, kind string, seed uint64) []string {
		GinkgoHelper()
		judged := false
		defer func() {
			if !judged {
				GinkgoWriter.Printf("the failing seed is %d\n", seed)
			}
		}()
		r := rand.New(rand.NewPCG(seed, uint64(release))) //nolint:gosec // a spec's reproducible schedule
		var clock atomic.Int64
		clock.Store(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC).UnixNano())
		now := func() time.Time { return time.Unix(0, clock.Add(int64(time.Millisecond))).UTC() }
		c := newPutCluster()
		c.SetClock(now)
		ac := &aroundCluster{Cluster: c}
		rec := testBucket(putBucketID, 1)
		rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard := indexShardOID(rec, "k")
		var gateways []*driver.Store
		for i := range 2 {
			s, err := driver.Open(ctx, ac, conf(map[string]string{"rgw_max_chunk_size": "64", "rgw_obj_stripe_size": "64"}), driver.Options{Release: &release})
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(s.Close()).To(Succeed()) }()
			driver.SetClock(s, now)
			s.SetReshardWaitForTest(0)
			var n atomic.Int64
			s.SetRandForTest(func(k int) string { v := fmt.Sprintf("g%d%029d", i, n.Add(1)); return v[:min(k, len(v))] })
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
			gateways = append(gateways, s)
		}
		quiet := func() {
			for _, s := range gateways {
				settle(s)
			}
		}
		attrs := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
		key := meta.ObjKey{Name: "k"}
		put := func(ctx context.Context, s *driver.Store, k meta.ObjKey, tag, body string, p op.PutParams) error {
			p.Attrs, p.Size, p.Tag = attrs, int64(len(body)), tag
			_, err := s.PutObject(ctx, rec, k, strings.NewReader(body), p)
			return err
		}
		body := func(name string) string { return strings.Repeat(name+".", 60) }
		read := func(ctx context.Context) (st *op.ObjectState, data string, err error) {
			if st, err = gateways[0].StatObject(ctx, rec, key); err != nil {
				return nil, "", err
			}
			var b bytes.Buffer
			err = gateways[0].ReadStoredForTest(ctx, st, 0, st.Size, &b)
			return st, b.String(), err
		}

		old := &actor{name: "old", body: body("old"), done: true}
		switch kind {
		case "suspended plain":
			rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
		case "suspended":
			rec.Info.Flags |= meta.BucketVersioned
			Expect(put(ctx, gateways[0], meta.ObjKey{Name: "k", Instance: "v1"}, "tag-v1", "one", op.PutParams{})).To(Succeed())
			quiet()
			rec.Info.Flags |= meta.BucketVersionsSuspended
		}
		Expect(put(ctx, gateways[0], key, "tag-old", old.body, op.PutParams{})).To(Succeed())
		quiet()

		var actors []*actor
		for i := range 2 + r.IntN(4) {
			s := gateways[r.IntN(2)]
			a := &actor{}
			pick := r.IntN(12)
			if i == 0 {
				pick %= 5
			}
			switch pick {
			case 0, 1:
				a.name = fmt.Sprintf("put%d", i)
				a.body = body(a.name)
				a.do = func(ctx context.Context) error { return put(ctx, s, key, "tag-"+a.name, a.body, op.PutParams{}) }
			case 2:
				a.name = fmt.Sprintf("putany%d", i)
				a.body = body(a.name)
				a.do = func(ctx context.Context) error {
					return put(ctx, s, key, "tag-"+a.name, a.body, op.PutParams{IfMatch: "*"})
				}
			case 3:
				a.name = fmt.Sprintf("copy%d", i)
				a.body = body(a.name)
				from := meta.ObjKey{Name: "src" + a.name}
				Expect(put(ctx, s, from, "tag-src"+a.name, a.body, op.PutParams{})).To(Succeed())
				quiet()
				st, err := s.PrefetchObject(ctx, rec, from)
				Expect(err).NotTo(HaveOccurred())
				a.do = func(ctx context.Context) error {
					_, err := s.CopyObject(ctx, st, rec, key, op.CopyParams{Attrs: attrs, ReplaceAttrs: true, Tag: "tag-" + a.name})
					return err
				}
			case 4:
				a.name = fmt.Sprintf("complete%d", i)
				a.body = body(a.name)
				up, err := s.CreateUpload(ctx, rec, key, op.UploadParams{
					Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
				})
				Expect(err).NotTo(HaveOccurred())
				part, err := s.PutPart(ctx, up, 1, strings.NewReader(a.body), op.PutParams{Attrs: attrs, Size: int64(len(a.body))})
				Expect(err).NotTo(HaveOccurred())
				quiet()
				a.do = func(ctx context.Context) error {
					_, err := s.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
					return err
				}
			case 5, 6, 7:
				a.name = fmt.Sprintf("tag%d", i)
				a.tags = "tags-" + a.name
				a.do = func(ctx context.Context) error {
					st, err := existing(s.PrefetchObject(ctx, rec, key))
					if err != nil {
						return err
					}
					a.sawTag, a.sawBody = string(st.Attrs[meta.AttrTailTag]), string(st.Head)
					return s.SetObjectAttrs(ctx, st, map[string][]byte{tags.Attr: []byte(a.tags)}, nil)
				}
			case 8:
				a.name = fmt.Sprintf("fence%d", i)
				a.do = func(ctx context.Context) error {
					_, err := s.FenceHeadForTest(ctx, rec, key)
					return err
				}
			case 9:
				a.name = fmt.Sprintf("self%d", i)
				a.do = func(ctx context.Context) error {
					st, err := existing(s.PrefetchObject(ctx, rec, key))
					if err != nil {
						return err
					}
					if len(st.Attrs[meta.AttrStorageClass]) > 0 {
						a.streams = st.ETag
					}
					_, err = s.CopyObject(ctx, st, rec, key, op.CopyParams{Attrs: attrs, ReplaceAttrs: true, Tag: "tag-" + a.name})
					return err
				}
			case 10:
				a.name = fmt.Sprintf("transition%d", i)
				a.do = func(ctx context.Context) error {
					st, err := existing(s.StatObject(ctx, rec, key))
					if err != nil {
						return err
					}
					own, err := driver.TransitionAttrsForTest(st)
					if err != nil {
						return err
					}
					_, err = s.CopyDataForTest(ctx, st, rec, key, "COLD", own, true)
					return err
				}
			default:
				a.name = fmt.Sprintf("delete%d", i)
				a.do = func(ctx context.Context) error {
					k := key
					if rec.Info.Versioned() {
						k.Instance = meta.NullInstance
					}
					_, err := s.DeleteObject(ctx, rec, k, op.DeleteParams{})
					return err
				}
			}
			actors = append(actors, a)
		}

		sch := &schedule{arrived: make(chan struct{})}
		ac.setWriteCtx(func(ctx context.Context, o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if gatedWrite(o) {
				sch.gate(ctx)
			}
			return send()
		})
		ac.setReadCtx(func(ctx context.Context, o *radosclient.ReadOp) error {
			if gatedRead(o) {
				sch.gate(ctx)
			}
			return nil
		})
		sch.run(ctx, r, actors, quiet)
		ac.setWriteCtx(nil)
		ac.setReadCtx(nil)
		judged = true

		var bad []string
		report := func(format string, args ...any) {
			bad = append(bad, fmt.Sprintf("seed %d on %s, %s: ", seed, release, kind)+fmt.Sprintf(format, args...)+fmt.Sprintf(" %v", sch.trace))
		}
		st, err := gateways[0].ReadOLHHeadForTest(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		stored := st.Exists && len(st.Attrs[meta.AttrETag]) > 0
		data := ""
		if stored {
			if _, data, err = read(ctx); err != nil {
				report("UNREADABLE: %v", err)
				return bad
			}
		}
		holder := func() *actor {
			for _, a := range append([]*actor{old}, actors...) {
				if a.body != "" && a.body == data {
					return a
				}
			}
			return nil
		}()
		if holder != nil {
			for _, a := range actors {
				if a.streams != "" && a.streams == st.ETag && a.err == nil {
					holder.end = max(holder.end, a.end)
				}
			}
		}
		removed := func(after int) bool {
			return slices.ContainsFunc(actors, func(a *actor) bool { return strings.HasPrefix(a.name, "delete") && a.end > after })
		}
		for _, w := range append([]*actor{old}, actors...) {
			if w.body == "" || w.err != nil || w == holder {
				continue
			}
			switch {
			case holder != nil && holder.end < w.start:
				report("LOST: %s answered 200 and the key holds %s, written before it began", w.name, holder.name)
			case holder == nil && !removed(w.start):
				report("LOST: %s answered 200 and the key holds %q", w.name, data)
			}
		}
		if !stored {
			return bad
		}
		named := func(etag string) string {
			for _, a := range append([]*actor{old}, actors...) {
				if a.body != "" && (md5hex(a.body) == etag || strings.Contains(etag, "-") && strings.HasPrefix(a.name, "complete")) {
					return a.name
				}
			}
			return fmt.Sprintf("%q", etag)
		}
		if holder != nil && holder != old && holder.err != nil && !errors.Is(holder.err, op.ErrSlowDown) {
			report("REFUSED: %s answered %v and is stored", holder.name, holder.err)
		}
		final := string(st.Attrs[tags.Attr])
		for _, a := range actors {
			switch {
			case a.tags == "" || a.err != nil:
			case final == a.tags && !strings.HasPrefix(data, a.sawBody):
				report("CARRIED: %s's tags stand on another object's data", a.name)
			case final == "" && a.sawTag == string(st.Attrs[meta.AttrTailTag]) &&
				!slices.ContainsFunc(actors, func(b *actor) bool { return strings.HasPrefix(b.name, "self") && b.err == nil }):
				report("TAGS: %s answered 200 and its object has no tags", a.name)
			}
		}
		e, ok := c.Entry(rookIndexPool, "", shard, "k")
		if ok && e.Flags&rgwcls.FlagVerMarker != 0 {
			e, ok = c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
		}
		// The index is judged where nothing but the head writes decides it. A
		// canceled index op, or a completion older than the entry, lets another
		// old completion land after a newer one (tracker #80894),
		// and a null version's removal clears the key's OLH, its version
		// marker with it, whatever completed behind that since it read.
		cleared := rec.Info.Versioned() && removed(0)
		switch {
		case cleared:
		case ok && len(e.PendingMap) != 0:
			report("PENDING: %v on the entry of %s", e.PendingMap, named(e.Meta.ETag))
		case loweredVersion(c, shard):
		case !ok || !e.Exists:
			report("UNLISTED: the key holds %s's data", holder.name)
		case e.Meta.ETag != st.ETag:
			report("INDEX: the entry has %s's ETag and tag %q, the head %s's and %q", named(e.Meta.ETag), e.Tag, named(st.ETag), st.WriteTag)
		}
		queued := map[string]string{}
		for _, e := range allGCEntries(c) {
			for _, o := range e.Chain {
				if tag, ok := queued[o.Key.Name]; ok && tag != e.Tag {
					report("TWICE: %s is queued for the GC under %q and %q", o.Key.Name, tag, e.Tag)
				}
				queued[o.Key.Name] = e.Tag
			}
		}
		for _, oid := range manifestOIDs(st) {
			if c.Object(testDataPool, "", oid) == nil && c.Object(coldPool, "", oid) == nil {
				report("TAIL: %s, which the head names, is gone", oid)
			}
			if tag, ok := queued[oid]; ok {
				report("TAIL: %s, which the head names, is queued under %q", oid, tag)
			}
		}
		return bad
	}

	for _, release := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, kind := range []string{"unversioned", "suspended plain", "suspended"} {
			It(fmt.Sprintf("keeps every write answered 200, or a later one: %s on %s", kind, release), func(ctx SpecContext) {
				var bad []string
				for seed := range uint64(scheduleSeeds) {
					bad = append(bad, runSeed(ctx, release, kind, seed)...)
				}
				GinkgoWriter.Printf("SCHEDULE %s %s: %d violations\n", kind, release, len(bad))
				for _, b := range bad {
					GinkgoWriter.Println("SCHEDULE", b)
				}
				Expect(bad).To(BeEmpty())
			})
		}
	}
})

// loweredVersion reports whether k's entry in the index shard oid took back
// an older version of its head, which the class writes with a cancel and with
// a completion it skips as older than the entry's.
func loweredVersion(c *fakerados.Cluster, oid string) bool {
	last := uint64(0)
	for _, w := range c.WritesTo(rookIndexPool, "", oid) {
		for _, st := range w.Steps() {
			x, ok := st.(*radosclient.ExecStep)
			if !ok || x.Method != "bucket_complete_op" {
				continue
			}
			o := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In))
			if o.Key.Name != "k" {
				continue
			}
			if o.Op == rgwcls.OpCancel || o.Ver.Epoch <= last {
				return true
			}
			last = o.Ver.Epoch
		}
	}
	return false
}
