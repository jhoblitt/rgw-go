//go:build integration

package driver_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"math"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Each of these has the fewest steps that lead to a defect with a task. The task
// that mends it has its entry expect nothing, and takes its lines out of
// knownDefects.
var _ = Describe("a defect of the requests for one key", cephtest.CheckCluster, func() {
	past := func(e *schedEnv, r *request, call string) {
		schedReached(e.Past(r.Actor, cephsched.Sends(cephtap.Calls(call))), r.Name+"'s "+call)
	}
	whole := func(e *schedEnv, r *request) { e.Until(r.Actor, never) }
	// refusedFor has a DELETE on a bucket never versioned held before its
	// removal while another request writes the head.
	refusedFor := func(e *schedEnv, another func() *request) {
		e.old()
		e.settled()
		d := e.deletesNull(0, "D")
		schedReached(e.Until(d.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")), cephtap.Calls("obj_remove"))), "the DELETE's removal")
		whole(e, another())
	}

	DescribeTable("is known by its steps:", func(known map[string]int, order func(e *schedEnv)) {
		report := runSchedules("known", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := l.open(s, 1)
			order(e)
			s.Rest()
			e.settled()
			e.rest(3)
			return e.judge(e.state("v1"), nil)
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(Equal(known), "%v", report)
	},
		Entry("a replay takes a null write's data for a removal that is over, a GET's", map[string]int{"V68 " + writeLost: 1}, func(e *schedEnv) {
			e.suspended()
			e.removedTwice(false, true)
		}),
		Entry("a replay takes a null write's data for a removal that is over, the DELETE's own", map[string]int{"V68 " + writeLost: 1}, func(e *schedEnv) {
			e.suspended()
			e.removedTwice(true, true)
		}),
		Entry("a replay takes a null write's data for a removal left in the log", map[string]int{"V68 " + writeLost: 1}, func(e *schedEnv) {
			e.suspended()
			d := e.deletes(0, "D", meta.NullInstance)
			schedReached(e.Until(d.Actor, cephsched.Sends(cephtap.Calls("bucket_trim_olh_log"))), "the DELETE's trim")
			d.Dies = new(0)
			whole(e, e.gets(0, "G1"))
			w := e.writes(0, "W", op.PutParams{})
			past(e, w, "bucket_complete_op")
			whole(e, e.gets(0, "G2"))
		}),
		Entry("a write's late link undoes the DELETE of the one that replaced it", map[string]int{"V65 " + deleteKept: 1}, func(e *schedEnv) {
			e.suspended()
			w0 := e.writes(0, "W0", op.PutParams{})
			past(e, w0, "bucket_complete_op")
			whole(e, e.writes(0, "W1", op.PutParams{}))
			past(e, e.deletes(0, "D", meta.NullInstance), "bucket_unlink_instance")
			whole(e, w0)
		}),
		Entry("a write's late link undoes the delete marker over the one that replaced it", map[string]int{"V65 " + deleteKept: 1}, func(e *schedEnv) {
			e.suspended()
			w0 := e.writes(0, "W0", op.PutParams{})
			past(e, w0, "bucket_complete_op")
			whole(e, e.writes(0, "W1", op.PutParams{}))
			past(e, e.deletes(0, "D", ""), "bucket_link_olh")
			whole(e, w0)
		}),
		Entry("two writes over a head without data, and the first one's tails stay", map[string]int{"V69 " + tailsLeft: 1}, func(e *schedEnv) {
			e.suspended()
			schedMust("removing the null version", e.remove(context.Background(), 0, meta.NullInstance))
			e.requests, e.bare = nil, true
			w0 := e.writes(0, "W0", op.PutParams{})
			schedReached(e.Until(w0.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")), cephtap.Calls("obj_remove"))), "the first write's head")
			whole(e, e.writes(0, "W1", op.PutParams{}))
			whole(e, w0)
		}),
		Entry("a clear of the key's OLH takes the data of a write answered 503", map[string]int{"V70 " + tailsLeft: 1, "V70 " + entryStuck: 1}, func(e *schedEnv) {
			e.suspended()
			e.onlyNull()
			e.settled()
			d := e.deletes(0, "D", meta.NullInstance)
			past(e, d, "obj_remove")
			whole(e, e.writes(0, "W", op.PutParams{}))
			whole(e, d)
		}),
		Entry("a DELETE is refused for a tag write and answered 204", map[string]int{"V71 " + deleteKept: 1}, func(e *schedEnv) {
			refusedFor(e, func() *request { return e.tagsKey(0, "O").request })
		}),
		Entry("a DELETE is refused for a copy of the key onto itself and answered 204", map[string]int{"V71 " + deleteKept: 1}, func(e *schedEnv) {
			refusedFor(e, func() *request { return e.copiesItself(0, "O") })
		}),
		Entry("a DELETE is refused for a transition and answered 204", map[string]int{"V71 " + deleteKept: 1}, func(e *schedEnv) {
			refusedFor(e, func() *request { return e.transitions(0, "O") })
		}),
		Entry("a pass removes the record that a write answered 503 counts on", map[string]int{"V76 " + refusedNotListed: 1}, func(e *schedEnv) {
			e.suspended()
			s := &stopped{schedEnv: e}
			d := s.stops(func() *request { return e.writes(0, "W", op.PutParams{}) })
			whole(e, e.gets(0, "G")) // carries the removal out
			aged()
			p := s.passes("P", false)
			record := cephtap.Step(func(x *radosclient.OmapSetStep) bool { return x.Values[driver.UnlistedKeyForTest(schedKey(""))] != nil })
			schedReached(e.Past(p.Actor, cephsched.Sends(cephtap.Writes, record)), "the pass's claim")
			whole(e, e.writes(0, "X", op.PutParams{}))
			whole(e, d)
			e.Until(p.Actor, never)
		}),
		Entry("the passes leave a completion answered 503 to its client", map[string]int{"V77 " + refusedNotListed: 1, "V77 " + keyServes: 1, "V77 " + logLeft: 1}, func(e *schedEnv) {
			e.keyOf("suspended plain")
			s := &stopped{schedEnv: e}
			up := s.starts("first", 0)
			e.settled()
			c := s.completes(0, "C", up)
			schedReached(e.Until(c.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))), "the completion's head")
			d := e.deletesNull(0, "D")
			schedReached(e.Until(d.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op"))), "the DELETE's index completion")
			past(e, c, "bucket_complete_op")
			// Up to the last look at the entry but one, which still finds the
			// DELETE's operation pending.
			for range 8 {
				schedReached(e.Past(c.Actor, func(st cephsched.Step) bool { return st.Wait == "backoff" }), "the completion's wait")
			}
			past(e, c, "bi_get")
			past(e, c, "bi_get")
			whole(e, d)
			whole(e, c)
		}),
	)

	It("is known by its steps: a pass makes the OLH anew on the head that a completion has recorded", func() {
		report := runSchedules("known", 0, 2, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &stopped{schedEnv: l.open(s, 2)}
			e.suspended()
			e.onlyNull()
			up := e.starts("first", 0)
			e.settled()
			e.stops(func() *request { return e.writes(0, "W", op.PutParams{}) }).Dies = new(0)
			aged()
			p := e.passes("P", false)
			past(e.schedEnv, &request{Actor: p.Actor}, "bucket_complete_op") // the cancel of the removal
			c := e.completes(1, "C", up)
			past(e.schedEnv, c, "bucket_clear_olh")
			past(e.schedEnv, c, "bucket_complete_op")
			c.Dies = new(0)
			e.Until(p.Actor, never)
			e.ended()
			return e.settles("oPC")
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(Equal(map[string]int{"WP-60 " + heldMoved: 2, "WP-60 " + uploadStuck: 2}), "%v", report)
	})
})

// defect is one that the schedules still meet, with the open task of
// docs/superpowers/plans that mends it. A fault of one of its kinds is its when
// the schedule took the steps that lead there. The task that mends it takes it
// out of the list.
type defect struct {
	task  string
	kinds []string
	led   func(e *schedEnv, f *found) bool
}

// wentBackKinds is what can be wrong once an older write's completion, or a
// removal's, has taken the null version's entry from the newest write's.
var wentBackKinds = []string{listedNoData, storedNotListed, storedNoEntry, entryStuck, currents, stats, entryOther, keyServes, writeHidden}

var knownDefects = []defect{
	{"V46", []string{listedNoData, olhMissing, keyServes, servedOther}, (*schedEnv).linkedOverNothing},
	{"V46", []string{wrongAnswer}, (*schedEnv).refusedForDelete},
	{"V48", []string{tailsLeft}, (*schedEnv).partOfLoser},
	{"V50", []string{tailsQueued, tailsGone, unreadable, copyBroken}, (*schedEnv).landedTwice},
	{"V52", []string{strayHead, listedNoData, unreadable, servedOther, keyServes, olhMissing}, (*schedEnv).wroteEmptyHead},
	{"V52", []string{keyServes, servedOther}, (*schedEnv).servedEmptyHead},
	{"V52", []string{logLeft}, (*schedEnv).wroteOverRefusedClear},
	{"V65", []string{deleteKept}, (*schedEnv).relisted},
	{"V68", []string{writeLost}, (*schedEnv).removedAgain},
	{"V69", []string{tailsLeft}, (*schedEnv).landedOnUnread},
	{"V70", []string{tailsLeft}, (*schedEnv).clearedWithData},
	{"V70", []string{entryStuck}, (*schedEnv).clearedBeforeEntry},
	{"V70", []string{stats}, (*schedEnv).clearedBeforeCount},
	{"V71", []string{deleteKept}, (*schedEnv).refusedForRewrite},
	{"V76", []string{refusedNotListed}, (*schedEnv).recordRemovedLate},
	{"V77", []string{refusedNotListed, keyServes, logLeft}, (*schedEnv).heldForUpload},
	{"WP-60", []string{heldMoved, uploadStuck}, (*schedEnv).olhOverCompletion},
	{"V60", []string{entryOther}, (*schedEnv).entryWentBackAwaited},
	{"V64", []string{entryOther, listedNoData, storedNotListed, storedNoEntry}, (*schedEnv).entryWentBackInOne},
	// The class's own, which writes that two gateways send cannot avoid:
	// https://tracker.ceph.com/issues/80894.
	{"#80894", wentBackKinds, (*schedEnv).entryWentBackInTwo},
}

// known is the task that mends the defect f comes from, "" when none is known.
func (e *schedEnv) known(f *found) string {
	for _, d := range knownDefects {
		if slices.Contains(d.kinds, f.Kind) && d.led(e, f) {
			return d.task
		}
	}
	return ""
}

// ofNull reports whether the fault can come from what was done to the null
// version, and is not v1's own, which no request touches. What a GET of the key
// gives is judged by whichever version the listing calls current.
func (f *found) ofNull() bool { return f.about != "v1" || f.Kind == keyServes }

// headStep is a step that Ceph carried out on the key's OLH head.
type headStep struct {
	cephsched.Step
	// stores says that it stored data, whose tails are tails, and takes that it
	// took the data away and stored none, with the head itself when gone.
	stores, takes, gone bool
	tails               []string
	// compares are the attributes it compared, and sets those it set.
	compares, sets []string
}

func (h *headStep) olhGuarded() bool { return slices.Contains(h.compares, meta.AttrOLHIDTag) }
func (h *headStep) tagGuarded() bool { return slices.Contains(h.compares, meta.AttrIDTag) }

// records reports whether it is a replay's head op, which says up to where in
// the log the head is.
func (h *headStep) records() bool { return slices.Contains(h.sets, meta.AttrOLHVer) }

// clears reports whether it is the clear of the key's OLH, without a look at the
// data there.
func (h *headStep) clears() bool { return h.gone && h.olhGuarded() && !h.tagGuarded() }

func newHeadStep(st cephsched.Step) headStep {
	h := headStep{Step: st}
	for _, step := range st.Op.Steps() {
		switch x := step.(type) {
		case *radosclient.ExecStep:
			h.takes = h.takes || x.Method == "obj_remove"
		case *radosclient.RemoveStep:
			h.takes, h.gone = true, true
		case *radosclient.CmpXattrStep:
			h.compares = append(h.compares, x.Name)
		case *radosclient.SetXattrStep:
			h.sets = append(h.sets, x.Name)
			if x.Name != meta.AttrManifest {
				continue
			}
			h.stores = true
			stripes, err := schedDecode("a manifest", x.Value, meta.DecodeManifest).Stripes()
			schedMust("the stripes of a manifest", err)
			for i := range stripes {
				h.tails = append(h.tails, stripes[i].OID())
			}
		}
	}
	h.takes = h.takes && !h.stores
	return h
}

// carriedOut are the writes of one object that Ceph carried out, in the order it
// did, by the version each left.
func carriedOut(sent []cephstate.Sent) []cephstate.Sent {
	out := slices.DeleteFunc(sent, func(w cephstate.Sent) bool { return w.Op.Err != nil || w.Op.Sent == 0 })
	slices.SortStableFunc(out, func(a, b cephstate.Sent) int { return cmp.Compare(a.Op.Version, b.Op.Version) })
	return out
}

// did are the schedule's steps that Ceph carried out and that at takes.
func (e *schedEnv) did(at func(cephsched.Step) bool) []cephsched.Step {
	return slices.DeleteFunc(slices.Clone(e.Taken()), func(st cephsched.Step) bool { return st.Refused != "" || !at(st) })
}

func (e *schedEnv) calls(method string) []cephsched.Step {
	return e.did(cephsched.Sends(cephtap.Calls(method)))
}

func (e *schedEnv) headSteps() []headStep {
	var out []headStep
	for _, st := range e.did(cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))) {
		out = append(out, newHeadStep(st))
	}
	return out
}

func (e *schedEnv) headReads() []cephsched.Step {
	return e.did(cephsched.Sends(cephtap.Reads, e.on(schedData, e.headOID(""))))
}

// tookLast is the last of head's steps that took the null version's data and
// stored none, before the step before, or nil.
func tookLast(head []headStep, before int) *headStep {
	for i := len(head) - 1; i >= 0; i-- {
		if h := &head[i]; h.At < before && (h.stores || h.takes) {
			if h.takes {
				return h
			}
			return nil
		}
	}
	return nil
}

// noData reports whether the head had no data before the step before.
func (e *schedEnv) noData(head []headStep, before int) bool {
	for i := len(head) - 1; i >= 0; i-- {
		if h := &head[i]; h.At < before && (h.stores || h.takes) {
			return h.takes
		}
	}
	return e.bare
}

// emptyFor reports whether the head had no data when who read it last before
// the step before.
func (e *schedEnv) emptyFor(head []headStep, who string, before int) bool {
	reads := e.headReads()
	for _, r := range slices.Backward(reads) {
		if r.At < before && r.Who == who {
			return e.noData(head, r.At)
		}
	}
	return false
}

func (e *schedEnv) request(name string) *request {
	if i := slices.IndexFunc(e.requests, func(r *request) bool { return r.Name == name }); i >= 0 {
		return e.requests[i]
	}
	return &request{Actor: &cephsched.Actor{}}
}

// lostTail is the step that took the data tail belongs to off the head, nil
// when no head write that landed named the tail or none took it.
func (e *schedEnv) lostTail(tail string) *headStep {
	head := e.headSteps()
	from := -1
	for i := range head {
		if slices.Contains(head[i].tails, tail) {
			from = i
		}
	}
	if from < 0 && !e.named(tail) {
		return nil
	}
	for i := from + 1; i < len(head); i++ {
		if head[i].stores || head[i].takes {
			return &head[i]
		}
	}
	return nil
}

// named reports whether a head write that landed, before the schedule or in it,
// named the tail.
func (e *schedEnv) named(tail string) bool {
	return slices.ContainsFunc(carriedOut(e.lane.site.WritesTo(schedData, "", e.headOID(""))), func(w cephstate.Sent) bool {
		return slices.Contains(newHeadStep(cephsched.Step{Op: w.Op}).tails, tail)
	})
}

// leftByTheDead reports whether f is what a request that died left behind as
// any gateway that stops there does: the tails of the data it took, or the log
// it had carried out and not trimmed.
func (e *schedEnv) leftByTheDead(f *found) bool {
	dead := func(who string) bool { return e.request(who).Dies != nil && !e.request(who).Done }
	switch f.Kind {
	case tailsLeft:
		h := e.lostTail(f.about)
		return h != nil && dead(h.Who)
	case logLeft:
		trims := e.calls("bucket_trim_olh_log")
		return slices.ContainsFunc(e.headSteps(), func(h headStep) bool {
			return h.records() && dead(h.Who) && !slices.ContainsFunc(trims, func(st cephsched.Step) bool { return st.At > h.At })
		})
	}
	return false
}

// linkedOverNothing: a write listed the null version after a removal had taken
// its data.
func (e *schedEnv) linkedOverNothing(f *found) bool {
	took := tookLast(e.headSteps(), math.MaxInt)
	return f.about == nullData && took != nil && slices.ContainsFunc(e.calls("bucket_link_olh"), func(st cephsched.Step) bool {
		return st.At > took.At && e.request(st.Who).stores != ""
	})
}

// partOfLoser: the tail is a part of a completion whose head write did not land.
func (e *schedEnv) partOfLoser(f *found) bool {
	return strings.Contains(f.about, "_k.2~") && !e.named(f.about)
}

// refusedForDelete: a write answered NoSuchKey, since the index had its entry no
// more: a removal had taken its data, which it is to answer success for.
func (e *schedEnv) refusedForDelete(f *found) bool {
	r, head := e.request(f.about), e.headSteps()
	if r.stores == "" || !errors.Is(r.Err, op.ErrNoSuchKey) {
		return false
	}
	i := slices.IndexFunc(head, func(h headStep) bool { return h.stores && h.Who == r.Name })
	return i >= 0 && slices.ContainsFunc(head[i+1:], func(h headStep) bool { return h.takes && h.At < r.Ended })
}

// indexStep is a prepare or a completion of the null version's entry, or a clear
// of the key's OLH, that the class carried out.
type indexStep struct {
	cephsched.Step
	prepares, clears bool
	op               rgwcls.ModifyOp
	tag              string
	epoch            uint64
}

func (e *schedEnv) indexSteps() []indexStep {
	var out []indexStep
	for _, st := range e.did(cephsched.Sends(cephtap.Writes, e.on(schedIndex, schedShard(e.rec)))) {
		for _, step := range st.Op.Steps() {
			x, ok := step.(*radosclient.ExecStep)
			if !ok {
				continue
			}
			switch x.Method {
			case "bucket_prepare_op":
				if o := rgwcls.DecodePrepareOp(denc.NewDecoder(x.In)); o.Key.Instance == "" {
					out = append(out, indexStep{Step: st, prepares: true, op: o.Op, tag: o.Tag})
				}
			case "bucket_complete_op":
				if o := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)); o.Key.Instance == "" && o.Key.Name == "k" {
					out = append(out, indexStep{Step: st, op: o.Op, tag: o.Tag, epoch: o.Ver.Epoch})
				}
			case "bucket_clear_olh":
				out = append(out, indexStep{Step: st, clears: true})
			}
		}
	}
	return out
}

// servedEmptyHead: a read gave what the head holds, which is no object but the
// key's OLH alone.
func (e *schedEnv) servedEmptyHead(f *found) bool {
	return f.about == nullData && f.empty
}

// wroteEmptyHead: a request wrote the attributes, or the data in another class,
// of a head that had none when it read it.
func (e *schedEnv) wroteEmptyHead(f *found) bool {
	head := e.headSteps()
	return f.ofNull() && slices.ContainsFunc(head, func(h headStep) bool {
		return e.request(h.Who).rewrites && e.emptyFor(head, h.Who, h.At)
	})
}

// wroteOverRefusedClear: the log is what a replay leaves whose clear a writer's
// pending attribute refused, which is no fault of a key without versions
// (olhFaults), and the data on the head is what wroteEmptyHead left there.
func (e *schedEnv) wroteOverRefusedClear(f *found) bool {
	return e.wroteEmptyHead(f) && slices.ContainsFunc(e.Taken(), func(st cephsched.Step) bool {
		if st.Refused == "" || !cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))(st) {
			return false
		}
		h := newHeadStep(st)
		return h.gone && h.olhGuarded()
	})
}

// relisted: a write whose data another had replaced listed the null version
// again behind the DELETE's removal of it.
func (e *schedEnv) relisted(f *found) bool {
	logged := math.MaxInt
	for _, method := range []string{"bucket_unlink_instance", "bucket_link_olh"} {
		for _, st := range e.calls(method) {
			if st.Who == f.about {
				logged = min(logged, st.At)
			}
		}
	}
	head := e.headSteps()
	return slices.ContainsFunc(e.calls("bucket_link_olh"), func(st cephsched.Step) bool {
		if st.At < logged || e.request(st.Who).stores == "" {
			return false
		}
		for _, h := range slices.Backward(head) {
			if h.stores && h.At < st.At {
				return h.Who != st.Who
			}
		}
		return false
	})
}

// refusedForRewrite: Ceph refused the DELETE's removal of the head, on which
// nothing had landed since the DELETE read it but writes of the same object.
func (e *schedEnv) refusedForRewrite(f *found) bool {
	at := 0
	for _, st := range e.Taken() {
		if st.Who == f.about && st.Refused != "" && cephsched.Sends(e.on(schedData, e.headOID("")), cephtap.Calls("obj_remove"))(st) {
			at = st.At
		}
	}
	read := 0
	for _, st := range e.headReads() {
		if st.Who == f.about && st.At < at {
			read = st.At
		}
	}
	since := slices.DeleteFunc(e.headSteps(), func(h headStep) bool { return h.At < read || h.At > at })
	return read > 0 && len(since) > 0 && !slices.ContainsFunc(since, func(h headStep) bool { return !e.request(h.Who).rewrites })
}

// removedAgain: a replay carried out on the write's data a removal that the head
// it had just read records as carried out. It is this defect only where neither
// of the replay's other guards could have told it. Either the head had recorded
// it before the write landed, the replay had met no data there since it read the
// log, and no other removal was pending in the entry. Or it waited for the
// removal to leave the log, which nobody had trimmed. A replay that recorded the
// removal itself before it took the data is no such one.
func (e *schedEnv) removedAgain(f *found) bool {
	head := e.headSteps()
	landed := 0
	for i := range head {
		if head[i].stores && head[i].Who == f.about {
			landed = head[i].At
		}
	}
	i := slices.IndexFunc(head, func(h headStep) bool { return h.takes && h.At > landed })
	if landed == 0 || i < 0 {
		return false
	}
	took, judged := &head[i], 0
	for _, st := range e.headReads() {
		if st.Who == took.Who && st.At < took.At {
			judged = st.At
		}
	}
	recorded := slices.IndexFunc(head, func(h headStep) bool { return h.records() && h.At < judged })
	if recorded < 0 {
		return false
	}
	read := 0
	for _, st := range e.calls("bucket_read_olh_log") {
		if st.Who == took.Who && st.At < took.At {
			read = st.At
		}
	}
	if slices.ContainsFunc(head, func(h headStep) bool { return h.records() && h.Who == took.Who && h.At > read && h.At < took.At }) {
		return false
	}
	if !slices.ContainsFunc(e.calls("bucket_trim_olh_log"), func(st cephsched.Step) bool { return st.At > head[recorded].At && st.At < read }) && read > landed {
		return true
	}
	return head[recorded].At < landed && read < landed && !e.metData(head, took.Who, read, landed) && !e.removalPending(took)
}

// metData reports whether who read null data on the head between the steps.
func (e *schedEnv) metData(head []headStep, who string, from, to int) bool {
	reads := e.headReads()
	return slices.ContainsFunc(reads, func(st cephsched.Step) bool {
		return st.Who == who && st.At > from && st.At < to && !e.noData(head, st.At)
	})
}

// removalPending reports whether the null version's entry held another's
// removal when the one that ended in took was prepared.
func (e *schedEnv) removalPending(took *headStep) bool {
	pending, others := map[string]bool{}, 0
	for _, st := range e.indexSteps() {
		switch {
		case st.At > took.At || st.clears:
		case !st.prepares:
			delete(pending, st.tag)
		case st.op == rgwcls.OpDel:
			if st.Who == took.Who {
				others = len(pending)
			}
			pending[st.tag] = true
		}
	}
	return others > 0
}

// landedOnUnread: a write that had read a head without data landed, comparing no
// write tag, on what another had stored there since.
func (e *schedEnv) landedOnUnread(f *found) bool {
	h := e.lostTail(f.about)
	return h != nil && h.stores && !h.tagGuarded() && e.emptyFor(e.headSteps(), h.Who, h.At)
}

// clearedWithData: the clear of the key's OLH removed the head with the data
// that a write had stored there since the removal.
func (e *schedEnv) clearedWithData(f *found) bool {
	h := e.lostTail(f.about)
	return h != nil && h.clears()
}

// clearedBeforeEntry: such a clear left the write's entry behind.
func (e *schedEnv) clearedBeforeEntry(f *found) bool {
	head := e.headSteps()
	return f.about == nullData && slices.ContainsFunc(head, func(h headStep) bool { return h.clears() && !e.noData(head, h.At) })
}

// clearedBeforeCount: the next write of the key, which found no head after such
// a clear, took the place of the entry left behind, and the entry is still counted.
func (e *schedEnv) clearedBeforeCount(f *found) bool {
	if f.extra != 1 {
		return false
	}
	head := e.headSteps()
	for i := range head {
		if head[i].clears() && !e.noData(head, head[i].At) {
			return slices.ContainsFunc(head[i+1:], func(h headStep) bool { return h.stores })
		}
	}
	return false
}

// lastStored is the head's last step that stored data or took it, nil unless it
// stored it.
func lastStored(head []headStep) *headStep {
	for i := range slices.Backward(head) {
		if h := &head[i]; h.stores || h.takes {
			if h.stores {
				return h
			}
			return nil
		}
	}
	return nil
}

// recordRemovedLate: a write whose data landed after a pass had read the head
// was answered 503 and recorded nothing, since the pass's record was still
// there, and the pass then removed that.
func (e *schedEnv) recordRemovedLate(f *found) bool {
	w := lastStored(e.headSteps())
	if f.about != nullData || w == nil || !errors.Is(e.request(w.Who).Err, op.ErrSlowDown) {
		return false
	}
	record := driver.UnlistedKeyForTest(schedKey(""))
	removed := e.did(func(st cephsched.Step) bool {
		return st.At > w.At && st.Who != w.Who && slices.ContainsFunc(st.Op.Steps(), func(step radosclient.Step) bool {
			rm, ok := step.(*radosclient.OmapRmKeysStep)
			return ok && slices.Contains(rm.Keys, record)
		})
	})
	if len(removed) == 0 {
		return false
	}
	recorded := slices.ContainsFunc(e.did(cephsched.Sends(cephtap.Writes)), func(st cephsched.Step) bool {
		return st.Who == w.Who && st.At > w.At && slices.ContainsFunc(st.Op.Steps(), func(step radosclient.Step) bool {
			set, ok := step.(*radosclient.OmapSetStep)
			return ok && set.Values[record] != nil
		})
	})
	pass := removed[len(removed)-1]
	read := 0
	for _, st := range e.headReads() {
		if st.Who == pass.Who && st.At < pass.At {
			read = st.At
		}
	}
	return !recorded && read > 0 && read < w.At
}

// heldForUpload: the null version is of a completion that gave way to a removal
// and was answered 503. Its upload has its write tag recorded, so that every pass
// leaves the version, the removal in the log and its own record to the client.
func (e *schedEnv) heldForUpload(f *found) bool {
	w := lastStored(e.headSteps())
	if f.about != nullData || w == nil || !errors.Is(e.request(w.Who).Err, op.ErrSlowDown) {
		return false
	}
	head := e.lane.site.Object(schedData, "", e.headOID(""))
	if _, recorded := e.gateways[0].UnlistedRemovalsForTest(context.Background(), e.rec, schedKey("")); !recorded || head == nil {
		return false
	}
	return slices.ContainsFunc(e.uploadIDs, func(id string) bool {
		up := e.lane.site.Object(schedExtra, "", e.metaOID(id))
		return up != nil && len(up.Xattrs[driver.AttrMPCompletionTag]) > 0 && bytes.Equal(up.Xattrs[driver.AttrMPCompletionTag], head.Xattrs[meta.AttrIDTag])
	})
}

// olhOverCompletion: a completion stored its data on a head without an OLH, and
// a pass that listed it made the OLH there, with another write tag than the one
// the upload has recorded.
func (e *schedEnv) olhOverCompletion(f *found) bool {
	head := e.headSteps()
	for i := range head {
		h := &head[i]
		if h.stores || !slices.Contains(h.sets, meta.AttrIDTag) || !slices.Contains(h.sets, meta.AttrOLHIDTag) {
			continue
		}
		if on := lastStored(head[:i]); on != nil && (f.about == h.Who || f.about == on.Who) {
			return true
		}
	}
	return false
}

// wentBack is the completions of the null version's entry of which the class
// applied old behind the newer newest, as one between the two that it skipped had
// put the entry's version back. A later completion mends the entry and not the
// listing, where a link has copied it. It is as the class compares them in one
// pool:
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1046-L1094
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1181-L1229
func (e *schedEnv) wentBack() (old, newest indexStep, ok bool) {
	var (
		has    uint64
		links  = e.calls("bucket_link_olh")
		listed struct {
			old, newest indexStep
			ok          bool
		}
	)
	copied := func(before int) {
		for len(links) > 0 && links[0].At < before {
			listed.old, listed.newest, listed.ok = old, newest, ok
			links = links[1:]
		}
	}
	for _, st := range e.indexSteps() {
		if st.prepares || st.clears {
			continue
		}
		copied(st.At)
		if st.op != rgwcls.OpCancel && (st.epoch == 0 || st.epoch > has) {
			if ok = st.epoch < newest.epoch; ok {
				old = st
			} else {
				newest = st
			}
		}
		has = st.epoch
	}
	copied(math.MaxInt)
	if !ok && listed.ok {
		return listed.old, listed.newest, true
	}
	return old, newest, ok
}

// inOne reports whether one gateway sent the two.
func inOne(a, b indexStep) bool { return a.tag[:min(3, len(a.tag))] == b.tag[:min(3, len(b.tag))] }

func (e *schedEnv) entryWentBackAwaited(f *found) bool {
	old, newest, ok := e.wentBack()
	return ok && f.ofNull() && inOne(old, newest) && e.rec.Info.Versioned()
}

func (e *schedEnv) entryWentBackInOne(f *found) bool {
	old, newest, ok := e.wentBack()
	return ok && f.ofNull() && inOne(old, newest) && !e.rec.Info.Versioned()
}

func (e *schedEnv) entryWentBackInTwo(f *found) bool {
	old, newest, ok := e.wentBack()
	return ok && f.ofNull() && !inOne(old, newest)
}
