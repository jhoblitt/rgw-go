//go:build integration

package driver_test

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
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
		Entry("a replay takes a null write's data for a removal that is over, a GET's", map[string]int{}, func(e *schedEnv) {
			e.suspended()
			e.removedTwice(false, true)
		}),
		Entry("a replay takes a null write's data for a removal that is over, the DELETE's own", map[string]int{}, func(e *schedEnv) {
			e.suspended()
			e.removedTwice(true, true)
		}),
		Entry("a replay takes a null write's data for a removal left in the log", map[string]int{}, func(e *schedEnv) {
			e.suspended()
			d := e.deletes(0, "D", meta.NullInstance)
			schedReached(e.Until(d.Actor, cephsched.Sends(cephtap.Calls("bucket_trim_olh_log"))), "the DELETE's trim")
			d.Dies = new(0)
			whole(e, e.gets(0, "G1"))
			w := e.writes(0, "W", op.PutParams{})
			past(e, w, "bucket_complete_op")
			whole(e, e.gets(0, "G2"))
		}),
		Entry("a replay takes a null write's data for a removal that another has carried out and not recorded yet", map[string]int{"V79 " + writeLost: 1}, func(e *schedEnv) {
			e.suspended()
			e.onlyNull()
			e.logRemoval()
			schedReached(e.Until(e.gets(0, "G0").Actor, e.recordsRemovals()), "the first replay's record")
			// With no other version left N reads the head, which tells the judge
			// that the removal is over.
			whole(e, e.deletes(0, "N", meta.NullInstance))
			w := e.writes(0, "W", op.PutParams{})
			past(e, w, "bucket_complete_op")
			whole(e, e.gets(0, "G1"))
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
		Entry("nothing, where a write is linked between a transition's reads of the key's two entries", map[string]int{}, func(e *schedEnv) {
			e.suspended()
			e.settled()
			t, d := e.transitions(0, "T"), e.deletes(0, "D", meta.NullInstance)
			schedReached(e.Until(t.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))), "the transition's head")
			past(e, d, "bucket_unlink_instance")
			past(e, t, "obj_remove")
			past(e, d, "bucket_trim_olh_log") // its removal refused, and v1 current
			past(e, t, "bucket_complete_op")
			past(e, t, "bi_get")
			whole(e, e.writes(0, "W", op.PutParams{}))
			whole(e, t)
			whole(e, d)
		}),
		Entry("nothing, where a refused DELETE comes to a plain object written since the key's OLH was cleared", map[string]int{}, func(e *schedEnv) {
			e.suspended()
			e.onlyNull()
			e.settled()
			d := e.deletes(0, "D", meta.NullInstance)
			past(e, d, "bucket_read_olh_log")
			schedReached(e.Past(d.Actor, cephsched.Sends(cephtap.Reads, e.on(schedData, e.headOID("")))), "the DELETE's read of the head")
			whole(e, e.gets(0, "G")) // removes the data and clears the OLH
			whole(e, e.writes(0, "W0", op.PutParams{}))
			e.settled()
			w1 := e.writes(0, "W1", op.PutParams{})
			past(e, w1, "obj_remove")
			whole(e, d)
			whole(e, w1)
		}),
		Entry("nothing, where a refused delete marker comes to a plain object written since the key's OLH was cleared", map[string]int{}, func(e *schedEnv) {
			e.suspended()
			e.onlyNull()
			e.settled()
			d := e.deletes(0, "D", "")
			past(e, d, "bucket_read_olh_log")
			schedReached(e.Past(d.Actor, cephsched.Sends(cephtap.Reads, e.on(schedData, e.headOID("")))), "the DELETE's read of the head")
			whole(e, e.gets(0, "G"))                       // removes the data
			whole(e, e.deletes(0, "N", meta.NullInstance)) // the marker, and with it the OLH
			whole(e, e.writes(0, "W0", op.PutParams{}))
			e.settled()
			w1 := e.writes(0, "W1", op.PutParams{})
			past(e, w1, "obj_remove")
			whole(e, d)
			whole(e, w1)
		}),
		Entry("nothing, where a DELETE is refused for a tag write and begins again", map[string]int{}, func(e *schedEnv) {
			refusedFor(e, func() *request { return e.tagsKey(0, "O").request })
		}),
		Entry("nothing, where a DELETE is refused for a copy of the key onto itself and begins again", map[string]int{}, func(e *schedEnv) {
			refusedFor(e, func() *request { return e.copiesItself(0, "O") })
		}),
		Entry("nothing, where a DELETE is refused for a transition and begins again", map[string]int{}, func(e *schedEnv) {
			refusedFor(e, func() *request { return e.transitions(0, "O") })
		}),
		Entry("nothing, where the write that replaced a transition's null version links between the transition's reads", map[string]int{}, func(e *schedEnv) {
			e.suspended()
			e.settled()
			t := e.transitions(0, "T")
			schedReached(e.Past(t.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))), "the transition's head")
			whole(e, e.deletes(0, "D", meta.NullInstance))
			w := e.writes(0, "W", op.PutParams{})
			past(e, w, "bucket_complete_op")
			past(e, t, "bucket_complete_op")
			past(e, t, "bi_get") // the OLH entry, which names v1
			whole(e, w)
			whole(e, t)
		}),
		Entry("a pass removes the record that a write answered 503 counts on", map[string]int{"V76 " + refusedNotListed: 1}, func(e *schedEnv) {
			e.suspended()
			s := &stopped{schedEnv: e}
			// A delete that has yet to decide the lock lists X again when it is
			// refused.
			d := s.stopsAs(func() *request { return e.writes(0, "W", op.PutParams{}) }, op.DeleteParams{LockDecided: true, Again: permitted})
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

	It("leaves no entry where a tag write completes over a removal of its version and a cancel", func() {
		report := runSchedules("known", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &contested{schedEnv: l.open(s, 1), holds: map[string][]*request{}, writes: map[string]*request{}}
			e.has("01")
			p, a, k := e.sends(0, "P0"), e.sends(1, "A0"), e.sends(2, "K0")
			past(e.schedEnv, p, "bucket_prepare_op")
			schedReached(e.Past(a.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))), "the tag write's head")
			whole(e.schedEnv, k)
			whole(e.schedEnv, p)
			whole(e.schedEnv, a)
			return e.ends("by hand")
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(BeEmpty(), "%v", report)
	})

	// refusedNewer has a delete of v3, the newest, that a hold written behind its
	// unlink is to refuse.
	refusedNewer := func(e *contested) *request {
		e.has("123")
		newer := e.sends(0, "E3")
		past(e.schedEnv, newer, "bucket_unlink_instance")
		whole(e.schedEnv, e.sends(1, "H3"))
		return newer
	}
	byHand := func(order func(e *contested)) *cephsched.Report {
		return runSchedules("known", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &contested{schedEnv: l.open(s, 1), holds: map[string][]*request{}, writes: map[string]*request{}}
			order(e)
			return e.ends("by hand")
		})
	}

	It("is known by its steps: a refused delete makes its version current before a newer one's refusal is recorded", func() {
		report := byHand(func(e *contested) {
			newer := refusedNewer(e)
			older := e.sends(2, "E2")
			past(e.schedEnv, older, "bucket_unlink_instance")
			whole(e.schedEnv, e.sends(3, "A2"))
			whole(e.schedEnv, older) // its replay keeps v3 for the hold
			whole(e.schedEnv, newer)
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(Equal(map[string]int{"documented " + olderCurrent: 1}), "%v", report)
	})

	It("is known by its steps: a refused delete makes its version current while its replay's removal of a newer one stalls that one's", func() {
		report := byHand(func(e *contested) {
			e.has("123")
			newer, older := e.sends(0, "E3"), e.sends(1, "E2")
			past(e.schedEnv, newer, "bucket_read_olh_log")
			past(e.schedEnv, newer, "bi_get") // v3's entry, before the other removal's prepare
			past(e.schedEnv, older, "bucket_unlink_instance")
			past(e.schedEnv, older, "bucket_prepare_op") // of v3's removal
			whole(e.schedEnv, e.sends(2, "A2"))
			whole(e.schedEnv, e.sends(3, "A3"))
			for e.Let(&cephsched.Actor{Name: gatewayName(0)}) {
			}
			whole(e.schedEnv, newer) // gives way to that removal
			whole(e.schedEnv, older) // whose head op the tag write refuses
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(Equal(map[string]int{"documented " + olderCurrent: 1}), "%v", report)
	})

	DescribeTable("is not taken for the one that docs/differences.md states: a version made current once the newer one's refusal is recorded",
		func(looks bool) {
			report := byHand(func(e *contested) {
				newer := refusedNewer(e)
				schedReached(e.Past(newer.Actor, cephsched.Sends(cephtap.Writes, cephtap.Step(func(x *radosclient.OmapSetStep) bool {
					return bytes.Contains(x.Values[driver.UnlistedKeyForTest(schedKey("v3"))], []byte(driver.RemovalRefused))
				}))), "the refusal's record")
				links := &request{}
				e.joins(links, "relist", func(ctx context.Context) error {
					g, v2 := e.gateways[0], schedKey("v2")
					if err := g.UnlinkObjInstanceForTest(ctx, e.rec, v2, driver.OLHUnlink{SkipUpdate: true}); err != nil {
						return err
					}
					if looks {
						if err := g.ReadRecordsForTest(ctx, e.rec, v2); err != nil {
							return err
						}
					}
					return g.SetOLHForTest(ctx, e.rec, v2, driver.OLHLink{KeepVersion: true})
				})
				whole(e.schedEnv, links)
				whole(e.schedEnv, newer)
			})
			Expect(report.Kinds()).To(HaveKeyWithValue(olderCurrent, 1), "%v", report)
			Expect(report.Known()).To(BeEmpty(), "%v", report)
		},
		Entry("without a look for it", false),
		Entry("after a read of that record", true),
	)

	It("is known by its steps: a transition links a version below the one that a refused delete made current", func() {
		report := runSchedules("known", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &contested{schedEnv: l.open(s, 1), holds: map[string][]*request{}, writes: map[string]*request{}}
			e.has("12")
			t, d := e.sends(0, "T2"), e.sends(1, "E2")
			schedReached(e.Until(t.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("v2")))), "the transition's head")
			past(e.schedEnv, d, "bucket_unlink_instance")
			past(e.schedEnv, t, "bucket_complete_op")
			past(e.schedEnv, d, "bucket_trim_olh_log")
			past(e.schedEnv, t, "bucket_link_olh")
			return e.ends("by hand")
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(Equal(map[string]int{"V78 " + olderCurrent: 1}), "%v", report)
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
	{"V52", []string{logLeft, storedNotListed, storedNoEntry}, (*schedEnv).wroteOverRefusedClear},
	{"V52", []string{storedNotListed, storedNoEntry}, (*schedEnv).storedOverEmpty},
	{"V65", []string{deleteKept}, (*schedEnv).relisted},
	{"V69", []string{tailsLeft}, (*schedEnv).landedOnUnread},
	{"V70", []string{tailsLeft}, (*schedEnv).clearedWithData},
	{"V70", []string{entryStuck}, (*schedEnv).clearedBeforeEntry},
	{"V70", []string{stats}, (*schedEnv).clearedBeforeCount},
	{"V76", []string{refusedNotListed}, (*schedEnv).recordRemovedLate},
	{"V77", []string{refusedNotListed, keyServes, logLeft}, (*schedEnv).heldForUpload},
	{"V78", []string{olderCurrent}, (*schedEnv).linkedAtOldEpoch},
	// No defect with a task: docs/differences.md states it, "What stays" of "A
	// refused versioned removal re-links the version, unless a newer null write
	// owns the null key".
	{"documented", []string{olderCurrent}, (*schedEnv).linkedBeforeRefusal},
	{"documented", []string{olderCurrent}, (*schedEnv).linkedBesideStalled},
	{"WP-60", []string{heldMoved, uploadStuck}, (*schedEnv).olhOverCompletion},
	{"V79", []string{writeLost}, (*schedEnv).takenAgain},
	// The class's own, which writes that two gateways send, or that one awaits
	// on a bucket ever versioned, cannot avoid:
	// https://tracker.ceph.com/issues/80894.
	{"#80894", wentBackKinds, (*schedEnv).entryWentBackInTwo},
	{"#80894", []string{entryOther}, (*schedEnv).entryWentBackAwaited},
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
	// compares are the attributes it compared, sets those it set, and drops those
	// it removed.
	compares, sets, drops []string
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
		case *radosclient.RmXattrStep:
			h.drops = append(h.drops, x.Name)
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

// recordsRemovals takes a replay's head op, as it is about to be sent.
func (e *schedEnv) recordsRemovals() func(cephsched.Step) bool {
	return cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")), func(o cephtap.Op) bool {
		h := newHeadStep(cephsched.Step{Op: o})
		return h.records() && !h.stores
	})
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
// (olhFaults), and the data on the head, which has no entry, is what
// wroteEmptyHead left there.
func (e *schedEnv) wroteOverRefusedClear(f *found) bool {
	return e.wroteEmptyHead(f) && slices.ContainsFunc(e.Taken(), func(st cephsched.Step) bool {
		if st.Refused == "" || !cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))(st) {
			return false
		}
		h := newHeadStep(st)
		return h.gone && h.olhGuarded()
	})
}

// storedOverEmpty: the data on the head is what a request that rewrites it, a
// transition, stored over a head that had none when it read it. The request then
// finds the version's entry gone, makes none and answers that there is no such
// key.
func (e *schedEnv) storedOverEmpty(f *found) bool {
	head := e.headSteps()
	for _, h := range slices.Backward(head) {
		if h.stores || h.takes {
			return f.ofNull() && h.stores && e.request(h.Who).rewrites && e.emptyFor(head, h.Who, h.At)
		}
	}
	return false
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

// linkedAtOldEpoch: a delete of the version had taken its entries from the index
// when a transition of the version, which stayed, linked it at the epoch it had
// before, and nothing linked it since.
func (e *schedEnv) linkedAtOldEpoch(f *found) bool {
	unlinked, epoch := 0, uint64(0)
	var last cephsched.Step
	for _, st := range e.did(cephsched.Sends(cephtap.Writes, e.on(schedIndex, schedShard(e.rec)))) {
		for _, step := range st.Op.Steps() {
			x, ok := step.(*radosclient.ExecStep)
			if !ok {
				continue
			}
			switch x.Method {
			case "bucket_unlink_instance":
				if o := rgwcls.DecodeUnlinkInstanceOp(denc.NewDecoder(x.In)); o.Key.Instance == f.about {
					unlinked = st.At
				}
			case "bucket_link_olh":
				if o := rgwcls.DecodeLinkOLHOp(denc.NewDecoder(x.In)); o.Key.Instance == f.about {
					last, epoch = st, o.OLHEpoch
				}
			}
		}
	}
	return unlinked > 0 && unlinked < last.At && epoch > 0 && e.request(last.Who).transitions
}

// linkedBeforeRefusal: the relist of an older version made it current when it had
// looked for newer ones held out of the listing, and the record of this one did
// not yet say that its removal was refused, as it did later. A relist that did
// not look, or that read the refusal, is no such one.
func (e *schedEnv) linkedBeforeRefusal(f *found) bool {
	looked, ok := e.olderRelisted(f)
	at, states := e.recorded(f.about)
	read, _ := slices.BinarySearch(at, looked) // the records written before the look
	return ok && (read == 0 || !listsFirst(states[read-1])) && slices.ContainsFunc(states[read:], listsFirst)
}

// linkedBesideStalled: the relist of an older version made it current when the
// record of this one said that its removal was refused, and named a DEL besides
// that its own relist had given way to.
func (e *schedEnv) linkedBesideStalled(f *found) bool {
	looked, ok := e.olderRelisted(f)
	at, states := e.recorded(f.about)
	read, _ := slices.BinarySearch(at, looked)
	return ok && read > 0 && slices.Contains(states[read-1], driver.RemovalRefused) && slices.Contains(states[read-1], driver.RemovalStalled)
}

// olderRelisted is when the relist that made an older version than f's current
// had last looked for newer ones held out of the listing, and whether it looked
// after this one's entries had gone.
func (e *schedEnv) olderRelisted(f *found) (looked int, ok bool) {
	unlinked, taken := map[string]int{}, math.MaxInt // when each version's entries went last, and this one's first
	var linked cephsched.Step
	older := ""
	for _, st := range e.did(cephsched.Sends(cephtap.Writes, e.on(schedIndex, schedShard(e.rec)))) {
		for _, step := range st.Op.Steps() {
			x, ok := step.(*radosclient.ExecStep)
			if !ok {
				continue
			}
			switch x.Method {
			case "bucket_unlink_instance":
				in := rgwcls.DecodeUnlinkInstanceOp(denc.NewDecoder(x.In)).Key.Instance
				unlinked[in] = st.At
				if in == f.about {
					taken = min(taken, st.At)
				}
			case "bucket_link_olh":
				o := rgwcls.DecodeLinkOLHOp(denc.NewDecoder(x.In))
				switch in := o.Key.Instance; {
				case o.DeleteMarker:
					unlinked[""] = st.At // the null version's place
				case o.OLHEpoch == 0 && in != f.about && unlinked[in] > 0:
					linked, older = st, in
				}
			}
		}
	}
	// A replay's prune lists the same object, but not by the key.
	ofKey := cephtap.Step(func(x *radosclient.OmapGetValsStep) bool { return x.FilterPrefix != "" })
	for _, st := range e.did(cephsched.Sends(cephtap.Reads, e.on(schedIndex, driver.UnlistedOIDForTest(&e.rec.Info)), ofKey)) {
		if st.Who == linked.Who && st.At > unlinked[older] && st.At < linked.At {
			looked = st.At
		}
	}
	return looked, looked > taken
}

// recorded are the steps that wrote a record of the version, each with the
// states of the removals that the record then named.
func (e *schedEnv) recorded(instance string) (at []int, states [][]string) {
	key := driver.UnlistedKeyForTest(schedKey(instance))
	for _, st := range e.did(cephsched.Sends(cephtap.Writes, e.on(schedIndex, driver.UnlistedOIDForTest(&e.rec.Info)))) {
		for _, step := range st.Op.Steps() {
			set, ok := step.(*radosclient.OmapSetStep)
			if !ok || set.Values[key] == nil {
				continue
			}
			var note struct {
				Removals map[string]string `json:"removals"`
			}
			schedMust("the record of "+shown(instance), json.Unmarshal(set.Values[key], &note))
			at, states = append(at, st.At), append(states, slices.Collect(maps.Values(note.Removals)))
		}
	}
	return at, states
}

// listsFirst reports whether a record with states has a relist list its version
// before an older one: a removal of it was refused, and none may still take it.
func listsFirst(states []string) bool {
	return slices.Contains(states, driver.RemovalRefused) &&
		!slices.Contains(states, driver.RemovalPending) && !slices.Contains(states, driver.RemovalStalled)
}

// loggedNull are the removals of the null version that the key's OLH log was
// given, by the op tag: the step of the schedule that logged each, 0 when it was
// logged before.
func (e *schedEnv) loggedNull() map[string]int {
	logged := map[string]int{}
	log := func(o cephtap.Op, at int) {
		for _, step := range o.Steps() {
			x, ok := step.(*radosclient.ExecStep)
			if !ok {
				continue
			}
			switch x.Method {
			case "bucket_unlink_instance":
				if u := rgwcls.DecodeUnlinkInstanceOp(denc.NewDecoder(x.In)); u.Key.Instance == "" {
					logged[u.OpTag] = at
				}
			case "bucket_link_olh":
				if l := rgwcls.DecodeLinkOLHOp(denc.NewDecoder(x.In)); l.Key.Instance == "" && l.DeleteMarker {
					logged[l.OpTag] = at
				}
			}
		}
	}
	for _, w := range carriedOut(e.lane.site.WritesTo(schedIndex, "", schedShard(e.rec))) {
		log(w.Op, 0)
	}
	for _, st := range e.did(cephsched.Sends(cephtap.Writes, e.on(schedIndex, schedShard(e.rec)))) {
		log(st.Op, st.At)
	}
	return logged
}

// replayWaits is how many backoffs a replay waits for the log before it carries
// out a removal that may be over (takenRounds).
const replayWaits = 3

// takenAgain: a replay took the write's data for a removal that another replay
// had carried out before the data landed, with its head op, which records that,
// still to come. It is this defect only where nothing told the replay so. The
// head that it had just read did not record the removal. It had met no data
// there, from its read of the removal in the log until the write landed. And it
// had waited its backoffs for the log, but where the write was linked by then,
// whose entry gives no reason to.
func (e *schedEnv) takenAgain(f *found) bool {
	head := e.headSteps()
	by := slices.IndexFunc(head, func(h headStep) bool { return h.stores && h.Who == f.about })
	if by < 0 {
		return false
	}
	// The data that was lost is the write's, or of one that took its place.
	took := by
	for took < len(head) && !head[took].takes {
		took++
	}
	if took == len(head) || head[took].gone {
		return false
	}
	landed := by
	for i := by; i < took; i++ {
		if head[i].stores {
			landed = i
		}
	}
	late, land := head[took], head[landed]
	last := func(steps []cephsched.Step, who string, before int) (at int) {
		for _, st := range steps {
			if st.Who == who && st.At < before {
				at = st.At
			}
		}
		return at
	}
	headReads, logReads := e.headReads(), e.calls("bucket_read_olh_log")
	judged, read := last(headReads, late.Who, late.At), last(logReads, late.Who, late.At)
	waits := 0
	for _, st := range e.Taken() {
		if st.Who == late.Who && st.Wait == "backoff" && st.At > read && st.At < late.At {
			waits++
		}
	}
	linked := math.MaxInt
	for _, st := range e.calls("bucket_link_olh") {
		if st.Who == land.Who && st.At > land.At {
			linked = min(linked, st.At)
		}
	}
	if linked < read || waits < replayWaits && linked > judged {
		return false
	}
	for tag, logged := range e.loggedNull() {
		first := slices.IndexFunc(logReads, func(st cephsched.Step) bool {
			return st.Who == late.Who && st.At > logged && st.At < late.At
		})
		over := slices.ContainsFunc(head[:landed], func(h headStep) bool {
			return h.takes && h.At > logged && h.Who != late.Who && !e.noData(head, h.At)
		})
		if first < 0 || !over {
			continue
		}
		recorded := slices.ContainsFunc(head, func(h headStep) bool {
			return h.At > logged && h.At < judged && h.records() && slices.Contains(h.drops, meta.AttrOLHPendingPrefix+tag)
		})
		met := slices.ContainsFunc(headReads, func(st cephsched.Step) bool {
			return st.Who == late.Who && st.At > logReads[first].At && st.At < land.At && !e.noData(head, st.At)
		})
		if !recorded && !met {
			return true
		}
	}
	return false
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
// put the entry's version back: lowered. A later completion mends the entry and
// not the listing, where a link has copied it. It is as the class compares them in
// one pool:
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1046-L1094
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1181-L1229
func (e *schedEnv) wentBack() (old, newest, lowered indexStep, ok bool) {
	var (
		has    uint64
		links  = e.calls("bucket_link_olh")
		listed struct {
			old, newest, lowered indexStep
			ok                   bool
		}
	)
	copied := func(before int) {
		for len(links) > 0 && links[0].At < before {
			listed.old, listed.newest, listed.lowered, listed.ok = old, newest, lowered, ok
			links = links[1:]
		}
	}
	for _, st := range e.indexSteps() {
		if st.prepares || st.clears {
			continue
		}
		copied(st.At)
		if st.op == rgwcls.OpCancel {
			continue // it leaves the entry its version (cancelFaults)
		}
		if st.epoch == 0 || st.epoch > has {
			if ok = st.epoch < newest.epoch; ok {
				old = st
			} else {
				newest = st
			}
		} else {
			lowered = st
		}
		has = st.epoch
	}
	copied(math.MaxInt)
	if !ok && listed.ok {
		return listed.old, listed.newest, listed.lowered, true
	}
	return old, newest, lowered, ok
}

func (e *schedEnv) entryWentBackAwaited(f *found) bool {
	inOne, ok := e.wentBackInOne()
	return ok && f.ofNull() && inOne && e.rec.Info.Versioned()
}

// gatewayOf is the gateway that sent the step, which the write tags that it makes
// begin with. ok is false for a tag of neither its own nor the schedule's.
func (e *schedEnv) gatewayOf(st indexStep) (gateway int, ok bool) {
	if g, noted := e.sentBy.Load(st.tag); noted {
		gateway, ok = g.(int)
		return gateway, ok
	}
	_, err := fmt.Sscanf(strings.TrimPrefix(st.tag, "_"), "g%1d", &gateway) // a completion's tag has the "_"
	return gateway, err == nil
}

// entryWentBackInTwo: more than one gateway sent the completions of which the
// null version's entry went back.
func (e *schedEnv) entryWentBackInTwo(f *found) bool {
	inOne, ok := e.wentBackInOne()
	return ok && f.ofNull() && !inOne
}

// wentBackInOne reports whether one gateway sent all the completions of which the
// entry went back. ok is false when it did not, or a gateway is not known.
func (e *schedEnv) wentBackInOne() (inOne, ok bool) {
	old, newest, lowered, ok := e.wentBack()
	if !ok {
		return false, false
	}
	first, ok := e.gatewayOf(newest)
	inOne = true
	for _, st := range []indexStep{old, lowered} {
		g, known := e.gatewayOf(st)
		ok, inOne = ok && known, inOne && g == first
	}
	return inOne, ok
}
