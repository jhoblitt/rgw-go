//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Each spec runs schedules of one family of races for one key, a seed each,
// and looks at what each left (cephsched, keyState). make check-schedules runs
// more of them.
var _ = Describe("a schedule of the requests for one key", cephtest.CheckCluster, func() {
	noFault := func(name string, seeds int, family func(l *schedLane, s *cephsched.Sched) cephsched.Outcome) {
		GinkgoHelper()
		Expect(schedules(name, seeds, family).Kinds()).To(BeEmpty())
	}

	// A write of the null version lands its data on the key's OLH head, so a
	// delete that read that head can prepare its removal before the write's
	// first link.
	for _, shape := range []string{"drawn", "with the removal prepared before the write", "with the removal prepared after the write's data"} {
		It("links a null write against a removal of the null version, "+shape, func() {
			noFault("null-link "+shape, 120, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome { return nullLink(l, s, shape) })
		})
	}

	// Every request that follows a key's OLH replays the removals its log
	// holds. A letter is a request, from its start: G a GET, W a null write, w
	// one that begins once every delete has answered, N a delete of the null
	// version, K a delete of the key. After an x a GET dies at a random step. A
	// leading o makes the null version the key's only one, so that a replay
	// clears the key's OLH.
	for _, group := range []struct {
		name string
		arms []string
	}{
		{name: "beside writes", arms: []string{"GG", "GGW", "GGGW", "GGWW"}},
		{name: "one of which dies", arms: []string{"GGx", "GGWx", "GGGWx", "GGWNx"}},
		{name: "beside writes and deletes", arms: []string{"GGWN", "GNW", "GNNW", "GGKW", "GGWWN"}},
		{name: "with a write after the deletes", arms: []string{"GNw", "GGNw", "GGKw", "GNNw"}},
		{name: "that clear the key's OLH", arms: []string{"oGGW", "oGGGW", "oGNW", "oGGNw"}},
	} {
		It("carries out one logged removal of the null version by several replays "+group.name, func() {
			noFault("replays "+group.name, 120, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome { return replays(l, s, group.arms) })
		})
	}

	// This order alone catches the return of V45's defect. In the families, what
	// it leaves is excused as V46's or V52's.
	It("keeps a null write's data from a replay that finds another one's removal of the old data pending", func() {
		var w *request
		report := runSchedules("a removal pending", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := l.open(s, 1)
			e.suspended()
			w = e.removedTwice(false, false)
			e.settled()
			e.rest(3)
			return e.judge(e.state("v1"), nil)
		})
		Expect(report.Found).To(BeEmpty(), "%v", report)
		// A write that lost its data here is answered 503, which is no fault.
		Expect(w.Err).NotTo(HaveOccurred(), "%v", report.Last)
	})

	It("keeps the entry of a null write that ran between the steps of two replays of one logged removal", func() {
		noFault("replays held", 120, heldReplays)
	})

	for _, kind := range []string{"unversioned", "suspended plain", "suspended"} {
		It("keeps every write answered 200, or a later one: "+kind, func() {
			noFault("writes "+kind, 150, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome { return manyWrites(l, s, kind) })
		})
		// A copy of a key onto itself stores the data anew where the object has
		// no tail that the new head could share.
		It("keeps every write answered 200 over a copy of the key onto itself that stores its data anew: "+kind, func() {
			noFault("copies onto itself "+kind, 150, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome { return selfCopies(l, s, kind) })
		})
	}
})

// nullLink is a null write and a delete of the null version. In the two shapes
// that are not drawn from the start, the removal waits at its prepare until the
// write's link has backed off a drawn number of times, more than the link
// waits at most among them. The clock moves on by half a minute at each of the
// backoffs or not, which ages the pending removal past the shard's tag
// timeout, and the gateway's clock is ahead of the OSD's by more than that
// timeout or not.
func nullLink(l *schedLane, s *cephsched.Sched, shape string) cephsched.Outcome {
	e := l.open(s, 1)
	e.suspended()
	stall := time.Duration(s.Rand.IntN(2)) * 30 * time.Second
	skew := time.Duration(s.Rand.IntN(2)) * 130 * time.Second
	time.Sleep(skew)
	s.AfterStep(func(st cephsched.Step) {
		if cephsched.Waits(st) && st.Who == "W" {
			time.Sleep(stall)
		}
	})
	prepares := cephsched.Sends(cephtap.Calls("bucket_prepare_op"))
	write := func() *request { return e.writes(0, "W", op.PutParams{}) }
	remove := func() *request { return e.deletes(0, "D", meta.NullInstance) }
	hold := func(w *request) {
		for range s.Rand.IntN(10) {
			s.Past(w.Actor, func(st cephsched.Step) bool { return st.Wait == "backoff" })
		}
	}
	switch shape {
	case "with the removal prepared before the write":
		d := remove()
		schedReached(s.Past(d.Actor, prepares), "the removal's prepare")
		if skew == 0 {
			s.CatchUp()
		}
		hold(write())
	case "with the removal prepared after the write's data":
		w := write()
		schedReached(s.Until(w.Actor, cephsched.Sends(cephtap.Calls("bucket_link_olh"))), "the write's link")
		d := remove()
		schedReached(s.Past(d.Actor, prepares), "the removal's prepare")
		hold(w)
	default:
		write()
		remove()
	}
	s.Rest()
	e.rest(3)
	out := e.judge(e.state("v1"), nil)
	out.Line = fmt.Sprintf("stall %v, skew %v: %s", stall, skew, out.Line)
	return out
}

// never is no step: a request goes on until it has ended.
func never(cephsched.Step) bool { return false }

// schedReached fails a schedule that did not come to where its family begins.
func schedReached(ok bool, where string) {
	if !ok {
		panic(fmt.Errorf("the schedule never came to %s", where))
	}
}

// logRemoval has the key's OLH log a removal of the null version that nobody
// has replayed, as a delete that died there leaves it. Whoever replays it, the
// old data is to go, and until somebody has, it takes a later write's.
func (e *schedEnv) logRemoval() {
	schedMust("logging the removal", e.gateways[0].UnlinkObjInstanceForTest(context.Background(), e.rec, schedKey(""),
		driver.OLHUnlink{NullVersion: true, SkipUpdate: true}))
	e.requests[0].Err = op.ErrNoSuchKey
	e.requests = append(e.requests, &request{Actor: &cephsched.Actor{Name: "removal"}, removes: true})
}

// heldReplays has two GETs replay one logged removal of the null version, both
// past the prepare of its index operation, and one of them past the removal of
// the data too. A null write then runs up to its link, which waits for them, and
// the rest is drawn, with a third GET.
func heldReplays(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
	e := l.open(s, 1)
	e.suspended()
	e.logRemoval()
	one, two := e.gets(0, "G0"), e.gets(0, "G1")
	for _, r := range []*request{one, two} {
		schedReached(s.Past(r.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))), "the prepare of "+r.Name)
	}
	schedReached(s.Until(one.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op"))), "the completion of "+one.Name)
	w := e.writes(0, "W2", op.PutParams{})
	schedReached(s.Until(w.Actor, func(st cephsched.Step) bool { return st.Wait == "backoff" }), "the write's wait for the removal")
	e.gets(0, "G3")
	s.Rest()
	e.rest(3)
	return e.judge(e.state("v1"), nil)
}

// removedTwice has two replays hold one removal of the null version: slow has
// taken the data and not completed, and late has read the log. A third answers,
// a null write completes its entry, and late goes on, behind slow's completion or
// before it. The DELETE is the one that answers, or late. It gives the write.
func (e *schedEnv) removedTwice(deleteIsLate, slowFirst bool) *request {
	whole := func(r *request) { e.Until(r.Actor, never) }
	past := func(r *request, what string, match ...cephtap.Match) {
		schedReached(e.Past(r.Actor, cephsched.Sends(match...)), r.Name+"'s "+what)
	}
	reads := cephtap.Calls("bucket_read_olh_log")
	d := e.deletes(0, "D", meta.NullInstance)
	past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
	slow, get := e.gets(0, "G0"), e.gets(0, "G1")
	answers, late := d, get
	if deleteIsLate {
		answers, late = get, d
		past(late, "read of the log", reads)
	}
	past(slow, "removal", cephtap.Writes, e.on(schedData, e.headOID("")), cephtap.Calls("obj_remove"))
	if !deleteIsLate {
		past(late, "read of the log", reads)
	}
	whole(answers)
	w := e.writes(0, "W", op.PutParams{})
	past(w, "completion", cephtap.Calls("bucket_complete_op"))
	if slowFirst {
		whole(slow)
	}
	whole(late)
	e.Rest()
	return w
}

// replays has an arm's requests meet a removal of the null version that the
// key's OLH has logged and nobody has replayed.
func replays(l *schedLane, s *cephsched.Sched, arms []string) cephsched.Outcome {
	arm := arms[s.Rand.IntN(len(arms))]
	e := l.open(s, 1)
	e.suspended()
	letters, only := strings.CutPrefix(arm, "o")
	if only {
		e.onlyNull()
	}
	e.logRemoval()
	letters, dies := strings.CutSuffix(letters, "x")
	deletes := func() bool {
		return !slices.ContainsFunc(e.requests[2:], func(r *request) bool { return r.removes && !r.Done })
	}
	for i, c := range letters {
		name := fmt.Sprintf("%c%d", c, i)
		switch c {
		case 'G':
			r := e.gets(0, name)
			if dies {
				r.Dies, dies = new(1+s.Rand.IntN(14)), false
			}
		case 'W':
			e.writes(0, name, op.PutParams{})
		case 'w':
			e.writes(0, name, op.PutParams{}).When = deletes
		case 'N':
			e.deletes(0, name, meta.NullInstance)
		case 'K':
			e.deletes(0, name, "")
		}
	}
	s.Rest()
	e.rest(3)
	out := e.judge(e.state("v1"), nil)
	out.Line = arm + ": " + out.Line
	return out
}

// attrWrite is a request that writes the attributes of the object it read.
type attrWrite struct {
	*request
	tags string
	// sawTag and sawData are the tail tag and the head's data of that object.
	sawTag, sawData string
}

// joins has a request in the schedule that do carries out.
func (e *schedEnv) joins(r *request, name string, do func(ctx context.Context) error) *request {
	r.Actor = e.Go(name, do)
	e.requests = append(e.requests, r)
	return r
}

// rewrite is a request that writes the head of the object it read. It answers
// NoSuchKey where there is none, and ConcurrentModification where another has
// taken its place.
func rewrite() *request {
	return &request{rewrites: true, may: []error{op.ErrNoSuchKey, op.ErrConcurrentModification}}
}

// tagsKey has a PutObjectTagging of k in the schedule.
func (e *schedEnv) tagsKey(gateway int, name string) *attrWrite {
	a, g := &attrWrite{request: rewrite(), tags: "of " + name}, e.gateways[gateway]
	e.joins(a.request, name, func(ctx context.Context) error {
		st, err := existing(g.PrefetchObject(ctx, e.rec, schedKey("")))
		if err != nil {
			return err
		}
		a.sawTag, a.sawData = string(st.Attrs[meta.AttrTailTag]), string(st.Head)
		return g.SetObjectAttrs(ctx, st, map[string][]byte{tags.Attr: []byte(a.tags)}, nil)
	})
	return a
}

// copiesItself has a copy of k onto itself in the schedule. It is a rewrite of
// the head it read and no write of data, whether it shares the tails or stores
// the data anew, unless what it read was v1, whose data it then stores as the
// null version.
func (e *schedEnv) copiesItself(gateway int, name string) *request {
	r, g := rewrite(), e.gateways[gateway]
	r.may = append(r.may, op.ErrSlowDown)
	return e.joins(r, name, func(ctx context.Context) error {
		st, err := existing(g.PrefetchObject(ctx, e.rec, schedKey("")))
		if err != nil {
			return err
		}
		if st.Key.Instance == "v1" {
			r.stores = e.body("one")
		}
		_, err = g.CopyObject(ctx, st, e.rec, schedKey(""), op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: e.tagOf(gateway, "tag-"+name)})
		return err
	})
}

// transitions has a lifecycle transition of k's current version in the
// schedule, as one that read it as the null version makes it.
func (e *schedEnv) transitions(gateway int, name string) *request {
	g := e.gateways[gateway]
	return e.joins(rewrite(), name, func(ctx context.Context) error {
		st, err := existing(g.StatObject(ctx, e.rec, schedKey("")))
		if err != nil {
			return err
		}
		own, err := driver.TransitionAttrsForTest(st)
		if err != nil {
			return err
		}
		_, err = g.CopyDataForTest(ctx, st, e.rec, schedKey(""), coldClass, own, true)
		return err
	})
}

// keyOf has k in a bucket of the kind, with old data as its null version.
func (e *schedEnv) keyOf(kind string) {
	switch kind {
	case "suspended plain":
		e.rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
		e.storeRecord()
		e.old()
	case "suspended":
		e.suspended()
	default:
		e.old()
	}
}

// deletesNull has a DELETE of k's null version in the schedule, which in a
// bucket never versioned is the key.
func (e *schedEnv) deletesNull(gateway int, name string) *request {
	instance := ""
	if e.rec.Info.Versioned() {
		instance = meta.NullInstance
	}
	return e.deletes(gateway, name, instance)
}

// selfCopies is a write, a copy of the key onto itself and one more of the two
// or an attribute write, of objects without a tail.
func selfCopies(l *schedLane, s *cephsched.Sched, kind string) cephsched.Outcome {
	e := l.open(s, 2)
	e.small = true
	e.keyOf(kind)
	e.settled()
	copies := []*request{e.copiesItself(s.Rand.IntN(2), "self0")}
	e.writes(s.Rand.IntN(2), "put1", op.PutParams{})
	var tagged []*attrWrite
	switch s.Rand.IntN(3) {
	case 0:
		e.writes(s.Rand.IntN(2), "put2", op.PutParams{})
	case 1:
		tagged = append(tagged, e.tagsKey(s.Rand.IntN(2), "tag2"))
	default:
		copies = append(copies, e.copiesItself(s.Rand.IntN(2), "self2"))
	}
	s.Rest()
	e.rest(3)
	st := e.state("v1")
	return e.judge(st, e.tagFaults(st, tagged, copies))
}

// manyWrites is overwrites, attribute writes, fences, copies, transitions and
// deletes of the key through two gateways.
func manyWrites(l *schedLane, s *cephsched.Sched, kind string) cephsched.Outcome {
	e := l.open(s, 2)
	e.rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
	e.keyOf(kind)
	ctx := context.Background()
	key := schedKey("")
	// What a request needs stored is stored before the first begins.
	var begin []func()
	var tagged []*attrWrite
	var copies []*request
	for i := range 2 + s.Rand.IntN(4) {
		gateway := s.Rand.IntN(2)
		g := e.gateways[gateway]
		pick := s.Rand.IntN(12)
		if i == 0 {
			pick %= 5 // one write of data at least
		}
		stores := func(name string) (*request, string) {
			return &request{stores: e.body(name), may: []error{op.ErrSlowDown}}, name
		}
		switch pick {
		case 0, 1:
			begin = append(begin, func() { e.writes(gateway, fmt.Sprint("put", i), op.PutParams{}) })
		case 2:
			begin = append(begin, func() { e.writes(gateway, fmt.Sprint("putany", i), op.PutParams{IfMatch: "*"}) })
		case 3:
			r, name := stores(fmt.Sprint("copy", i))
			from := meta.ObjKey{Name: fmt.Sprint("source", i)}
			bucket := schedSources()
			_, err := g.PutObject(ctx, bucket, from, strings.NewReader(r.stores), op.PutParams{Attrs: e.attrs, Size: int64(len(r.stores)), Tag: "tag-" + from.Name})
			schedMust("putting a copy's source", err)
			src, err := g.PrefetchObject(ctx, bucket, from)
			schedMust("reading a copy's source", err)
			begin = append(begin, func() {
				e.joins(r, name, func(ctx context.Context) error {
					_, err := g.CopyObject(ctx, src, e.rec, key, op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: e.tagOf(gateway, fmt.Sprint("tag-copy", i))})
					return err
				})
			})
		case 4:
			r, name := stores(fmt.Sprint("complete", i))
			up, err := g.CreateUpload(ctx, e.rec, key, op.UploadParams{
				Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
			})
			schedMust("starting an upload", err)
			part, err := g.PutPart(ctx, up, 1, strings.NewReader(r.stores), op.PutParams{Attrs: e.attrs, Size: int64(len(r.stores))})
			schedMust("putting a part", err)
			begin = append(begin, func() {
				e.joins(r, name, func(ctx context.Context) error {
					_, err := g.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
					return err
				})
			})
		case 5, 6, 7:
			begin = append(begin, func() { tagged = append(tagged, e.tagsKey(gateway, fmt.Sprint("tag", i))) })
		case 8:
			begin = append(begin, func() {
				e.joins(rewrite(), fmt.Sprint("fence", i), func(ctx context.Context) error {
					_, err := g.FenceHeadForTest(ctx, e.rec, key)
					return err
				})
			})
		case 9:
			begin = append(begin, func() { copies = append(copies, e.copiesItself(gateway, fmt.Sprint("self", i))) })
		case 10:
			begin = append(begin, func() { e.transitions(gateway, fmt.Sprint("transition", i)) })
		default:
			begin = append(begin, func() { e.deletesNull(gateway, fmt.Sprint("delete", i)) })
		}
	}
	e.settled()
	for _, fn := range begin {
		fn()
	}
	s.Rest()
	e.rest(3)
	st := e.state("v1")
	return e.judge(st, e.tagFaults(st, tagged, copies))
}

// tagFaults are those of the attribute writes: tags that stand on the data of
// another object than the request read, and tags answered 200 that the object
// has not. A copy of the key onto itself replaces the tags of the same object.
func (e *schedEnv) tagFaults(st *keyState, tagged []*attrWrite, copies []*request) (out verdict) {
	v := st.versions[""]
	if v == nil {
		return nil
	}
	copied := slices.ContainsFunc(copies, func(r *request) bool { return r.Err == nil })
	final := string(v.attrs[tags.Attr])
	for _, a := range tagged {
		if a.Err != nil {
			continue
		}
		out.add(final == a.tags && !strings.HasPrefix(v.data, a.sawData), tagsCarried, a.Name, "%s's tags stand on another object's data", a.Name)
		out.add(final == "" && a.sawTag == string(v.attrs[meta.AttrTailTag]) && !copied, tagsLost, a.Name, "%s was answered 200, and its object has no tags", a.Name)
	}
	return out
}
