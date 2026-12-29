//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Every check of a schedule's end state is shown to fire: a schedule that
// leaves nothing wrong is given one fault, by a write to RADOS that no gateway
// of ours makes, or by what the tap does to one of a gateway's.
var _ = Describe("the judge of a schedule", cephtest.CheckCluster, func() {
	// judged runs schedules of a null write beside a GET, over a version and an
	// older null version, and plants a fault once they are over. A plant
	// returns another to make between the reading of the state and the GET that
	// the judge ends with, or nil.
	judged := func(before func(e *schedEnv), plant func(e *schedEnv, st *keyState) (late func())) *cephsched.Report {
		GinkgoHelper()
		return runSchedules("self-test", 0, 2, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := l.open(s, 1)
			e.suspended()
			if before != nil {
				before(e)
			} else {
				e.writes(0, "W", op.PutParams{})
				e.gets(0, "G")
				s.Rest()
				e.rest(1)
			}
			var late func()
			if plant != nil {
				late = plant(e, e.state("v1"))
			}
			st := e.state("v1")
			if late != nil {
				late()
			}
			return e.judge(st, nil)
		})
	}
	now := func(plant func(e *schedEnv, st *keyState)) func(e *schedEnv, st *keyState) func() {
		return func(e *schedEnv, st *keyState) func() {
			plant(e, st)
			return nil
		}
	}

	It("finds nothing wrong in a schedule that left nothing wrong", func() {
		Expect(judged(nil, nil).Kinds()).To(BeEmpty())
	})

	It("finds, after a request that died in a removal, the log it left and a write answered 503 that no listing shows, and nothing in what the dead one has pending", func() {
		report := judged(func(e *schedEnv) {
			d := e.deletes(0, "D", meta.NullInstance)
			schedReached(e.Past(d.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))), "the removal's prepare")
			d.Dies = new(0)
			w := e.writes(0, "W", op.PutParams{})
			e.Rest()
			if !errors.Is(w.Err, op.ErrSlowDown) {
				panic(errors.New("the write was answered " + answer(w.Actor)))
			}
			e.settled()
		}, nil)
		Expect(report.Kinds()).To(Equal(map[string]int{logLeft: report.Schedules, refusedNotListed: report.Schedules}), "%v", report)
	})

	// after is a request made when the schedule was over, at the step at.
	after := func(name string, at int) *cephsched.Actor {
		return &cephsched.Actor{Name: name, Done: true, Began: at, Ended: at}
	}
	// share has a copy of v1 stored as the null version, whose head then shares
	// v1's tails.
	share := func(e *schedEnv) {
		ctx := context.Background()
		st, err := e.gateways[0].PrefetchObject(ctx, e.rec, schedKey("v1"))
		schedMust("reading v1", err)
		_, err = e.gateways[0].CopyObject(ctx, st, e.rec, schedKey(""), op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: "tag-shared"})
		schedMust("copying v1", err)
		e.requests = append(e.requests, &request{Actor: after("shared", math.MaxInt-1), stores: e.body("one")})
		e.settled()
	}
	It("finds nothing wrong in tails that two heads shared when one of the two is removed", func() {
		for _, instance := range []string{"v1", meta.NullInstance} {
			report := judged(nil, now(func(e *schedEnv, _ *keyState) {
				share(e)
				r := &request{Actor: after("removal", math.MaxInt), removes: instance != "v1"}
				schedMust("removing one of the two", e.remove(context.Background(), 0, instance))
				e.keeps = instance != "v1"
				e.requests = append(e.requests, r)
				e.settled()
				if st := e.state("v1"); len(st.queued) == 0 || len(st.versions) != 1 {
					panic(fmt.Errorf("%d tails are queued, and %d versions stored", len(st.queued), len(st.versions)))
				}
			}))
			Expect(report.Kinds()).To(BeEmpty(), "%s: %v", instance, report)
		}
	})

	It("finds nothing wrong in tails whose reference is given back a second time", func() {
		report := judged(nil, now(func(e *schedEnv, _ *keyState) {
			share(e)
			e.copiesOut("away")
			ctx := context.Background()
			schedMust("removing the null version", e.remove(ctx, 0, meta.NullInstance))
			e.requests = append(e.requests, &request{Actor: after("removal", math.MaxInt), removes: true})
			e.settled()
			schedMust("collecting the garbage", e.gateways[0].GCProcessForTest(ctx, false))
			e.queueTails("tag-shared\x00", e.state("v1").versions["v1"].tails...)
		}))
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
	})

	// The client sends an operation again when a connection breaks, and an OSD
	// that lost its record of the first carries it out twice (plan task V50).
	It("finds a head in place whose tails a delete queued between the two landings of the head's write", func() {
		report := runSchedules("self-test, head sent twice", 0, 2, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := l.open(s, 1)
			e.old()
			twice := l.site.On(cephtap.Writes, e.on(schedData, e.headOID("")), overwrites).MayTakeNone().
				After(func(ctx context.Context, _ cephtap.Op) { schedMust("holding the second", s.Wait(ctx, "sent again")) }).SendTwice()
			defer twice.Disarm()
			w := e.writes(0, "W", op.PutParams{})
			schedReached(s.Until(w.Actor, func(st cephsched.Step) bool { return st.Wait == "sent again" }), "the second sending")
			d := e.deletes(0, "D", "")
			s.Until(d.Actor, func(cephsched.Step) bool { return false })
			s.Rest()
			e.settled()
			if twice.Hits() != 1 {
				panic(errors.New("the head's write did not go twice"))
			}
			return e.judge(e.state(), nil)
		})
		Expect(report.Known()).To(HaveKeyWithValue("V50 "+tailsQueued, report.Schedules), "%v%v", report, report.Last)
	})

	DescribeTable("finds, after a removal that stopped,", func(kinds []string, plant func(e *stopped, d *request)) {
		report := runSchedules("self-test, stopped", 0, 2, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &stopped{schedEnv: l.open(s, 1)}
			e.suspended()
			u := e.starts("first", 0)
			e.settled()
			d := e.stops(func() *request { return e.completes(0, "C0", u) })
			plant(e, d)
			e.ended()
			out := cephsched.Outcome{}
			for _, f := range append(e.stuck(), e.passFaults(e.state("v1"))...) {
				out.Faults = append(out.Faults, f.Fault)
			}
			return out
		})
		var found []string
		for kind := range report.Kinds() {
			found = append(found, kind)
		}
		Expect(found).To(ConsistOf(kinds), "%v%v", report, report.Last)
	},
		Entry("what no pass has settled, and an upload that nobody ended", []string{removalLeft, recordLeft, uploadStuck}, func(_ *stopped, d *request) {
			d.Dies = new(0)
		}),
		Entry("a pass that takes a later write's data", []string{laterTaken, recordLeft}, func(e *stopped, d *request) {
			u := e.uploads[0]
			e.Until(d.Actor, never)
			e.Until(e.aborts("A", u).Actor, never)
			e.Until(e.writes(0, "W", op.PutParams{}).Actor, never)
			p := e.beside("P", nil, func(ctx context.Context) error { return e.remove(ctx, 0, meta.NullInstance) })
			p.pass = true
		}),
		Entry("a write answered 200 that never landed", []string{neverLanded, recordLeft}, func(e *stopped, d *request) {
			e.Until(d.Actor, never)
			e.Until(e.aborts("A", e.uploads[0]).Actor, never)
			e.joins(&request{stores: e.body("W")}, "W", func(ctx context.Context) error { return e.Wait(ctx, "nothing") })
		}),
		Entry("a pass that moves the head a completion has recorded", []string{heldMoved, removalLeft, recordLeft, uploadStuck}, func(e *stopped, d *request) {
			d.Dies = new(0)
			e.beside("P", nil, func(ctx context.Context) error {
				_, err := e.gateways[0].FenceHeadForTest(ctx, e.rec, schedKey(""))
				return err
			}).pass = true
		}),
	)

	DescribeTable("finds", func(kind string, before func(e *schedEnv), plant func(e *schedEnv, st *keyState) func()) {
		report := judged(before, plant)
		Expect(report.Kinds()).To(HaveKeyWithValue(kind, report.Schedules), "%v%v", report, report.Last)
	},
		Entry("a version listed whose data is gone", listedNoData, nil, now(func(e *schedEnv, _ *keyState) {
			e.takeOff(schedData, e.headOID("v1"))
		})),
		Entry("a version with data that is in no listing", storedNotListed, nil, now(func(e *schedEnv, st *keyState) {
			e.dropEntries(st.listKey("v1"))
		})),
		Entry("a version with data and no entry", storedNoEntry, nil, now(func(e *schedEnv, _ *keyState) {
			e.dropEntries(rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false))
		})),
		Entry("an entry whose version has neither data nor a place in the listing", entryStuck, nil, now(func(e *schedEnv, st *keyState) {
			e.takeOff(schedData, e.headOID("v1"))
			e.dropEntries(st.listKey("v1"))
		})),
		Entry("an operation left pending by a request that answered", pendingLeft, nil, now(func(e *schedEnv, _ *keyState) {
			w := radosclient.NewWriteOp()
			rgwcls.BucketPrepareOp(w, rgwcls.PrepareOp{Op: rgwcls.OpDel, Key: rgwcls.ObjKey{Name: "k", Instance: "v1"}, Tag: "left"}, cephlink.Release())
			schedMust("preparing an operation", e.write(schedIndex, schedShard(e.rec), w))
		})),
		Entry("an operation left pending by a request of the schedule that answered", pendingLeft, nil, now(func(e *schedEnv, _ *keyState) {
			w := radosclient.NewWriteOp()
			rgwcls.BucketPrepareOp(w, rgwcls.PrepareOp{Op: rgwcls.OpDel, Key: rgwcls.ObjKey{Name: "k", Instance: "v1"}, Tag: "left"}, cephlink.Release())
			schedMust("preparing an operation", e.write(schedIndex, schedShard(e.rec), w))
			e.lane.prepared.Store("left", "W")
		})),
		Entry("a key with no current version", currents, nil, now(func(e *schedEnv, st *keyState) {
			for _, en := range st.listed {
				if en.Flags&rgwcls.FlagCurrent != 0 {
					en.Flags &^= rgwcls.FlagCurrent
					e.setEntry(rgwcls.ListIndexKey(en.Key, en.VersionedEpoch), en)
				}
			}
		})),
		Entry("a key with two current versions", currents, nil, now(func(e *schedEnv, st *keyState) {
			for _, en := range st.listed {
				en.Flags |= rgwcls.FlagCurrent
				e.setEntry(rgwcls.ListIndexKey(en.Key, en.VersionedEpoch), en)
			}
		})),
		Entry("a version listed twice", listedTwice, nil, now(func(e *schedEnv, st *keyState) {
			en := st.listed[slices.IndexFunc(st.listed, func(en rgwcls.DirEntry) bool { return en.Key.Instance == "v1" })]
			en.VersionedEpoch += 7
			e.setEntry(rgwcls.ListIndexKey(en.Key, en.VersionedEpoch), en)
		})),
		Entry("a count of entries that is not theirs, with the size right", stats, nil, now(func(e *schedEnv, st *keyState) {
			null, v1 := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false)
			big, gone := st.entries[null], st.entries[v1]
			big.Meta.AccountedSize += gone.Meta.AccountedSize
			gone.Exists = false
			e.setEntry(null, big)
			e.setEntry(v1, gone)
		})),
		Entry("counts that are not the entries'", stats, nil, now(func(e *schedEnv, st *keyState) {
			en := st.entries[rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false)]
			en.Meta.AccountedSize++
			e.setEntry(rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false), en)
		})),
		Entry("an OLH that names a version there is none of", olhMissing, nil, now(func(e *schedEnv, st *keyState) {
			o := *st.olh
			o.Key.Instance = "none"
			e.setEntry(rgwcls.OLHDataKey("k"), o)
		})),
		Entry("an OLH head that names another version than the index", olhSplit, nil, now(func(e *schedEnv, st *keyState) {
			o := *st.olh
			o.Key.Instance = "v1"
			e.setEntry(rgwcls.OLHDataKey("k"), o)
		})),
		Entry("a key whose GET gives another version than the listing's current one", keyServes, nil, now(func(e *schedEnv, st *keyState) {
			for _, en := range st.listed {
				en.Flags ^= rgwcls.FlagCurrent
				e.setEntry(rgwcls.ListIndexKey(en.Key, en.VersionedEpoch), en)
			}
		})),
		Entry("a head of attributes alone", strayHead, nil, now(func(e *schedEnv, st *keyState) {
			e.takeOff(schedData, e.headOID(""))
			w := radosclient.NewWriteOp()
			w.SetXattr(tags.Attr, []byte("tagged"))
			schedMust("storing a head of attributes", e.write(schedData, e.headOID(""), w))
			e.dropEntries(rgwcls.OLHDataKey("k"))
		})),
		Entry("a version that the schedule does not touch gone, its entries too", otherVersion, nil, now(func(e *schedEnv, st *keyState) {
			schedMust("removing v1", e.remove(context.Background(), 0, "v1"))
			e.settled()
		})),
		Entry("a version that the schedule does not touch with other data", otherVersion, nil, now(func(e *schedEnv, st *keyState) {
			w := radosclient.NewWriteOp()
			w.WriteFull([]byte(strings.Repeat("x", 64)))
			schedMust("changing v1", e.write(schedData, e.headOID("v1"), w))
		})),
		Entry("a removal that is logged and never carried out", logLeft, nil, now(func(e *schedEnv, _ *keyState) {
			schedMust("logging a removal", e.gateways[0].UnlinkObjInstanceForTest(context.Background(), e.rec, schedKey("v1"), driver.OLHUnlink{SkipUpdate: true}))
		})),
		Entry("a head in place whose tails are queued for deletion", tailsQueued, nil, now(func(e *schedEnv, st *keyState) {
			e.queueTails("retired", st.versions[""].tails...)
		})),
		Entry("a head in place whose reference to shared tails is queued", tailsQueued, nil, now(func(e *schedEnv, _ *keyState) {
			share(e)
			e.queueTails("tag-shared\x00", e.state("v1").versions[""].tails...)
		})),
		Entry("shared tails that no head names, queued for one of two references", tailsLeft, nil, now(func(e *schedEnv, _ *keyState) {
			share(e)
			e.queueTails("tag-shared\x00", e.state("v1").versions[""].tails...)
			e.takeOff(schedData, e.headOID(""))
			e.takeOff(schedData, e.headOID("v1"))
		})),
		Entry("a copy one of whose tails is gone", copyBroken, nil, now(func(e *schedEnv, st *keyState) {
			e.copiesOut("away")
			e.takeOff(schedData, st.versions[""].tails[0].oid)
		})),
		Entry("a copy whose reference to shared tails is queued", copyBroken, nil, now(func(e *schedEnv, st *keyState) {
			e.copiesOut("away")
			e.queueTails("tag-away\x00", st.versions[""].tails...)
		})),
		Entry("a head in place one of whose tails is gone", tailsGone, nil, now(func(e *schedEnv, st *keyState) {
			e.takeOff(schedData, st.versions[""].tails[0].oid)
		})),
		Entry("tails that no head names and nobody queued", tailsLeft, nil, now(func(e *schedEnv, _ *keyState) {
			e.takeOff(schedData, e.headOID(""))
		})),
		Entry("tails of the cold class that no head names and nobody queued", tailsLeft, func(e *schedEnv) {
			e.transitions(0, "X")
			e.Rest()
			e.rest(1)
		}, now(func(e *schedEnv, st *keyState) {
			if at := st.versions[""].tails[0]; at.pool != schedCold {
				panic(errors.New(at.String() + " was to be in the cold pool"))
			}
			e.takeOff(schedData, e.headOID(""))
		})),
		Entry("tails of the cold class that are queued as STANDARD's", tailsLeft, func(e *schedEnv) {
			e.transitions(0, "X")
			e.Rest()
			e.rest(1)
		}, now(func(e *schedEnv, st *keyState) {
			e.takeOff(schedData, e.headOID(""))
			var elsewhere []placed
			for _, at := range st.versions[""].tails {
				elsewhere = append(elsewhere, placed{schedData, at.oid})
			}
			e.queueTails("X", elsewhere...)
		})),
		Entry("a part that a head named, that no head names and nobody queued", tailsLeft, func(e *schedEnv) {
			ctx, g := context.Background(), e.gateways[0]
			up, err := g.CreateUpload(ctx, e.rec, schedKey(""), op.UploadParams{
				Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
			})
			schedMust("starting an upload", err)
			data := e.body("C")
			part, err := g.PutPart(ctx, up, 1, strings.NewReader(data), op.PutParams{Attrs: e.attrs, Size: int64(len(data))})
			schedMust("putting a part", err)
			e.joins(&request{stores: data}, "C", func(ctx context.Context) error {
				_, err := g.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
				return err
			})
			e.Rest()
			e.rest(1)
		}, now(func(e *schedEnv, _ *keyState) {
			e.takeOff(schedData, e.headOID(""))
		})),
		Entry("a tail queued by two removals", queuedTwice, nil, now(func(e *schedEnv, st *keyState) {
			e.queueTails("one", st.versions[""].tails...)
			e.queueTails("two", st.versions[""].tails...)
		})),
		Entry("a GET that gives other data than what is stored", servedOther, nil, func(e *schedEnv, st *keyState) func() {
			return func() {
				tail := st.versions[""].tails[0]
				w := radosclient.NewWriteOp()
				w.WriteFull([]byte(strings.Repeat("x", len(st.versions[""].data)-64)))
				schedMust("changing a tail", e.write(schedData, tail.oid, w))
			}
		}),
		Entry("a GET that fails", unreadable, nil, func(e *schedEnv, st *keyState) func() {
			return func() { e.takeOff(schedData, st.versions[""].tails[0].oid) }
		}),
		Entry("data that nobody wrote", unreadable, nil, now(func(e *schedEnv, _ *keyState) {
			schedMust("a stranger's write", e.put(context.Background(), 0, "", schedBody("stranger"), op.PutParams{}))
			e.settled()
		})),
		Entry("a write answered 200 that is not there, but what was before it", writeLost, nil, now(func(e *schedEnv, _ *keyState) {
			schedMust("putting the old data back", e.put(context.Background(), 0, "", schedBody("old"), op.PutParams{}))
			e.settled()
		})),
		Entry("a write answered 200 that is not there, nor anything else", writeLost, nil, now(func(e *schedEnv, _ *keyState) {
			schedMust("removing the null version", e.remove(context.Background(), 0, meta.NullInstance))
			e.settled()
		})),
		Entry("a write answered 200 that is stored, and not current", writeHidden, nil, now(func(e *schedEnv, st *keyState) {
			for _, en := range st.listed {
				en.Flags ^= rgwcls.FlagCurrent
				e.setEntry(rgwcls.ListIndexKey(en.Key, en.VersionedEpoch), en)
			}
		})),
		Entry("a delete answered 204 that left no marker", noMarker, func(e *schedEnv) {
			e.requests = append(e.requests, &request{Actor: after("K", 1), removes: true, marks: true})
			schedMust("removing the null version", e.remove(context.Background(), 0, meta.NullInstance))
			e.settled()
		}, nil),
		Entry("an answer that no request of its kind gives", wrongAnswer, func(e *schedEnv) {
			w := e.writes(0, "W", op.PutParams{IfMatch: `"another"`})
			e.Rest()
			e.rest(1)
			w.may = nil
		}, nil),
		Entry("a request that was never answered", unanswered, func(e *schedEnv) {
			e.requests = append(e.requests, &request{Actor: &cephsched.Actor{Name: "G", Began: 1}})
		}, nil),
		Entry("a delete answered 204 whose version is there", deleteKept, func(e *schedEnv) {
			e.deletes(0, "D", meta.NullInstance)
			e.Rest()
			e.rest(1)
			schedMust("putting the old data back", e.put(context.Background(), 0, "", schedBody("old"), op.PutParams{}))
			e.settled()
		}, nil),
		Entry("a write answered an error that is there", refusedStored, func(e *schedEnv) {
			lost := e.lane.site.On(cephtap.Writes, e.on(schedData, e.headOID("")), overwrites).MayTakeNone().LoseReply()
			defer lost.Disarm()
			w := e.writes(0, "W", op.PutParams{})
			e.Rest()
			e.rest(1)
			if lost.Hits() == 0 || w.Err == nil {
				panic(errors.New("the write's answer was not lost"))
			}
		}, nil),
		Entry("a cancel that left an entry no version", entryLowered, func(e *schedEnv) { e.cancels(rgwcls.EntryVer{Pool: -1}, true) }, nil),
		Entry("a cancel at the version that an entry had, and may have no more", entryLowered, func(e *schedEnv) {
			e.cancels(e.state("v1").entries[rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)].Ver, false)
		}, nil),
		Entry("an entry that is of another write than the head", entryOther, nil, now(func(e *schedEnv, st *keyState) {
			key := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)
			en := st.entries[key]
			en.Meta.ETag = "another"
			e.setEntry(key, en)
		})),
	)

	// The steps of a defect of the null version excuse no fault of v1's.
	DescribeTable("excuses no fault of a version that no request touches by the steps of",
		func(task, kind string, steps func(e *schedEnv), plant func(e *schedEnv, st *keyState)) {
			report := runSchedules("self-test of the excuses", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				e := l.open(s, 1)
				e.suspended()
				steps(e)
				if !slices.ContainsFunc(knownDefects, func(d defect) bool {
					return d.task == task && slices.Contains(d.kinds, kind) && d.led(e, &found{Kind: kind, about: nullData})
				}) {
					panic(errors.New("the steps do not excuse a fault of the null version's"))
				}
				plant(e, e.state("v1"))
				var out cephsched.Outcome
				for _, f := range e.state("v1").faults() {
					if f.about == "v1" && f.Kind == kind {
						f.Known = e.known(&f)
						out.Faults = append(out.Faults, f.Fault)
					}
				}
				return out
			})
			Expect(report.Known()).To(BeEmpty(), "%v", report)
			Expect(report.Kinds()).To(Equal(map[string]int{kind: 1}), "%v", report)
		},
		Entry("tracker 80894, an entry of one gateway's awaited completions", "#80894", entryOther, func(e *schedEnv) { e.goesBack("g00", "g00", "g00") }, otherETag),
		Entry("tracker 80894, an entry", "#80894", entryOther, func(e *schedEnv) { e.goesBack("g00", "g10", "g10") }, otherETag),
		Entry("tracker 80894, an entry that another gateway's completion lowered", "#80894", entryOther, func(e *schedEnv) { e.goesBack("g00", "g10", "g00") }, otherETag),
		Entry("tracker 80894, a completed upload's entry", "#80894", entryOther, func(e *schedEnv) { e.goesBack("_g00", "g10", "g10") }, otherETag),
		Entry("tracker 80894, a listing", "#80894", storedNotListed, func(e *schedEnv) { e.goesBack("g00", "g10", "g10") }, func(e *schedEnv, st *keyState) {
			e.dropEntries(st.listKey("v1"))
		}),
		Entry("V52", "V52", listedNoData, func(e *schedEnv) {
			schedMust("removing the null version", e.remove(context.Background(), 0, meta.NullInstance))
			e.bare = true
			e.sends(schedData, e.headOID(""), rewrite(), "T", func(w *radosclient.WriteOp) { w.SetXattr(tags.Attr, []byte("tagged")) })
		}, func(e *schedEnv, _ *keyState) { e.takeOff(schedData, e.headOID("v1")) }),
		Entry("V52, a transition", "V52", storedNoEntry, func(e *schedEnv) {
			manifest := e.state("v1").versions[""].attrs[meta.AttrManifest]
			schedMust("removing the null version", e.remove(context.Background(), 0, meta.NullInstance))
			e.bare = true
			e.sends(schedData, e.headOID(""), rewrite(), "T", func(w *radosclient.WriteOp) { w.SetXattr(meta.AttrManifest, manifest) })
		}, func(e *schedEnv, _ *keyState) {
			e.dropEntries(rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false))
		}),
	)

	DescribeTable("excuses no entry that the completions of one gateway put back", func(newest, oldest, old string) {
		report := runSchedules("self-test of the excuses", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := l.open(s, 2)
			e.old()
			e.tagOf(1, "tag-A-back0")
			e.tagOf(1, "tag-B-back1")
			e.goesBack(newest, oldest, old)
			Expect(e.known(&found{Kind: entryOther, about: nullData})).To(BeEmpty())
			return cephsched.Outcome{}
		})
		Expect(report.Err()).NotTo(HaveOccurred())
	},
		Entry("under its own tags", "g10", "g10", "g10"),
		Entry("under the schedule's", "tag-A", "tag-B", "g10"),
		Entry("or of one that is not known", "tag-A", "g00", "tag-C"),
	)

	// A replay made by hand, G, takes the data of the write W for a removal of
	// the null version. between is what the schedule does after each of its parts
	// but the last.
	inParts := func(e *schedEnv, parts []func(h *byHand), between ...func()) {
		next := func(st cephsched.Step) bool { return st.Wait == "the next part" }
		g := e.byHand("G", func(h *byHand) {
			for i, part := range parts {
				if i > 0 {
					h.waits(1, "the next part")
				}
				part(h)
			}
		})
		for _, do := range between {
			schedReached(e.Until(g.Actor, next), "the replay's next part")
			do()
			e.Let(g.Actor)
		}
		e.Until(g.Actor, never)
		schedMust("the replay made by hand", g.Err)
	}
	// lands has a write store its data and stops it before its link.
	lands := func(e *schedEnv, name string) *request {
		w := e.writes(0, name, op.PutParams{})
		schedReached(e.Until(w.Actor, cephsched.Sends(cephtap.Calls("bucket_link_olh"))), "the write's link")
		return w
	}
	// again is G in two parts, with the write between them, and first a replay of
	// a gateway's, X, as far as at says.
	again := func(e *schedEnv, x func() *request, at func(cephsched.Step) bool, before, after func(h *byHand)) {
		inParts(e, []func(h *byHand){before, after}, func() {
			if x != nil {
				e.Until(x().Actor, at)
			}
			lands(e, "W")
		})
	}
	// carriesOut has X carry the removal out and stop before it records that.
	carriesOut := func(e *schedEnv) {
		schedReached(e.Until(e.gets(0, "X").Actor, e.recordsRemovals()), "the other replay's record")
	}
	// taken has the null version's data gone from the head when a DELETE logs its
	// removal, the first in the log.
	taken := func(e *schedEnv) {
		d := e.deletes(0, "D", meta.NullInstance)
		schedReached(e.Until(d.Actor, cephsched.Sends(cephtap.Calls("bucket_unlink_instance"))), "the DELETE's unlink")
		e.Until(e.byHand("R", (*byHand).removes).Actor, never)
		e.Let(d.Actor)
	}
	waited := func(h *byHand) {
		h.waits(replayWaits, "backoff")
		h.readsHead()
		h.removes()
	}
	DescribeTable("knows a write whose data a replay took for a removal that was over as", func(task string, order func(e *schedEnv)) {
		known := "not told"
		runSchedules("self-test of the excuses", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := l.open(s, 1)
			e.suspended()
			order(e)
			known = e.known(&found{Kind: writeLost, about: "W"})
			s.Rest()
			return cephsched.Outcome{Line: e.answers()}
		})
		Expect(known).To(Equal(task))
	},
		Entry("V79's, where nothing told the replay", "V79", func(e *schedEnv) {
			e.logRemoval()
			again(e, func() *request { return e.gets(0, "X") }, e.recordsRemovals(), (*byHand).readsLog, waited)
		}),
		Entry("nobody's, where the head that it had read recorded the removal", "", func(e *schedEnv) {
			e.logRemoval()
			again(e, func() *request { return e.gets(0, "X") }, never, (*byHand).readsLog, waited)
		}),
		Entry("nobody's, where it had read the older data since it read the log", "", func(e *schedEnv) {
			e.logRemoval()
			again(e, func() *request { return e.gets(0, "X") }, e.recordsRemovals(), func(h *byHand) {
				h.readsLog()
				h.readsHead()
			}, waited)
		}),
		Entry("nobody's, where it had not waited for the log", "", func(e *schedEnv) {
			e.logRemoval()
			again(e, func() *request { return e.gets(0, "X") }, e.recordsRemovals(), (*byHand).readsLog, func(h *byHand) {
				h.waits(replayWaits-1, "backoff")
				h.readsHead()
				h.removes()
			})
		}),
		Entry("nobody's, where it had carried the removal out itself", "", func(e *schedEnv) {
			e.logRemoval()
			again(e, nil, nil, func(h *byHand) {
				h.readsLog()
				h.removes()
			}, waited)
		}),
		Entry("nobody's, where nobody had carried the removal out", "", func(e *schedEnv) {
			e.logRemoval()
			again(e, nil, nil, (*byHand).readsLog, waited)
		}),
		Entry("nobody's, where the log that it had read did not hold the removal", "", func(e *schedEnv) {
			again(e, func() *request { return e.deletes(0, "X", meta.NullInstance) }, e.recordsRemovals(), (*byHand).readsLog, waited)
		}),
		Entry("nobody's, where a clear of the key's OLH took it", "", func(e *schedEnv) {
			e.logRemoval()
			again(e, func() *request { return e.gets(0, "X") }, e.recordsRemovals(), (*byHand).readsLog, func(h *byHand) {
				h.waits(replayWaits, "backoff")
				h.readsHead()
				h.write(schedData, h.e.headOID(""), (*radosclient.WriteOp).Remove)
			})
		}),
		Entry("V79's, where the write was linked by the time it read the head, and it had no reason to wait", "V79", func(e *schedEnv) {
			e.logRemoval()
			inParts(e, []func(h *byHand){(*byHand).readsLog, func(h *byHand) {
				h.readsHead()
				h.removes()
			}}, func() {
				carriesOut(e)
				e.Let(lands(e, "W").Actor)
			})
		}),
		Entry("nobody's, where it had read the write's link in the log", "", func(e *schedEnv) {
			e.logRemoval()
			inParts(e, []func(h *byHand){(*byHand).readsLog, func(h *byHand) {
				h.readsLog()
				waited(h)
			}}, func() {
				carriesOut(e)
				e.Let(lands(e, "W").Actor)
			})
		}),
		Entry("nobody's, where it had read the write's data, which a newer write then replaced", "", func(e *schedEnv) {
			e.logRemoval()
			inParts(e, []func(h *byHand){(*byHand).readsLog, func(h *byHand) { h.readsHead() }, waited}, func() {
				carriesOut(e)
				lands(e, "W")
			}, func() { lands(e, "W2") })
		}),
		Entry("nobody's, where the older data had been taken before the removal was logged", "", func(e *schedEnv) {
			taken(e)
			again(e, nil, nil, (*byHand).readsLog, waited)
		}),
		Entry("nobody's, where the other replay's removal found no data", "", func(e *schedEnv) {
			taken(e)
			e.Until(e.byHand("X", (*byHand).removes).Actor, never)
			again(e, nil, nil, (*byHand).readsLog, waited)
		}),
	)

	DescribeTable("finds, of a key's versions,", func(kind, versions, requests string, plant func(ctx context.Context, e *contested) error) {
		report := runSchedules("self-test", 0, 2, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &contested{schedEnv: l.open(s, 2), holds: map[string][]*request{}, writes: map[string]*request{}}
			e.has(versions)
			for i, token := range strings.Fields(requests) {
				e.sends(i, token)
			}
			e.Rest()
			e.rest(1)
			schedMust("planting the fault", plant(context.Background(), e))
			e.settled()
			return e.ends("planted")
		})
		Expect(report.Kinds()).To(HaveKeyWithValue(kind, report.Schedules), "%v", report)
	},
		Entry("an older one that is current", olderCurrent, "12", "", func(ctx context.Context, e *contested) error {
			return e.gateways[0].SetOLHForTest(ctx, e.rec, schedKey("v1"), driver.OLHLink{KeepVersion: true})
		}),
		Entry("a held one that is gone", heldGone, "12", "H2", func(ctx context.Context, e *contested) error {
			return e.removeAs(ctx, 0, "v2", op.DeleteParams{LockDecided: true})
		}),
		Entry("one that is gone though no delete took it", refusedRemoved, "12", "", func(ctx context.Context, e *contested) error { return e.remove(ctx, 0, "v2") }),
		Entry("one that is there though its delete was answered 204", deleteKept, "12", "P2", func(ctx context.Context, e *contested) error {
			return e.put(ctx, 0, "v2", schedBody("v2"), op.PutParams{})
		}),
		Entry("one that has other data", otherVersion, "12", "", func(ctx context.Context, e *contested) error {
			return e.put(ctx, 0, "v2", e.body("other"), op.PutParams{})
		}),
		Entry("a written one that is gone", writeLost, "12", "W", func(ctx context.Context, e *contested) error { return e.remove(ctx, 0, "w00") }),
		Entry("a marker that no delete left", noneCurrent, "01", "", func(ctx context.Context, e *contested) error {
			return e.gateways[0].SetOLHForTest(ctx, e.rec, schedKey("dm"), driver.OLHLink{DeleteMarker: true})
		}),
		Entry("no marker though a delete left one", noMarker, "10", "K0", func(ctx context.Context, e *contested) error {
			return e.put(ctx, 0, "", schedBody("null"), op.PutParams{})
		}),
	)

	DescribeTable("finds, of the tags of an object,", func(kind string, plant func(e *schedEnv, w *radosclient.WriteOp)) {
		report := runSchedules("self-test", 0, 2, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := l.open(s, 1)
			e.old()
			a := &attrWrite{request: &request{Actor: &cephsched.Actor{Name: "T", Done: true}}, tags: "tagged"}
			st, err := e.gateways[0].PrefetchObject(context.Background(), e.rec, schedKey(""))
			schedMust("reading the object", err)
			a.sawTag, a.sawData = string(st.Attrs[meta.AttrTailTag]), string(st.Head)
			schedMust("tagging the object", e.gateways[0].SetObjectAttrs(context.Background(), st, map[string][]byte{tags.Attr: []byte(a.tags)}, nil))
			if out := e.tagFaults(e.state(), []*attrWrite{a}, nil); len(out) > 0 {
				panic(errors.New("a fault before one is planted: " + out[0].String()))
			}
			w := radosclient.NewWriteOp()
			plant(e, w)
			schedMust("planting the fault", e.write(schedData, e.headOID(""), w))
			return e.judge(e.state(), e.tagFaults(e.state(), []*attrWrite{a}, nil))
		})
		Expect(report.Kinds()).To(HaveKeyWithValue(kind, report.Schedules), "%v", report)
	},
		Entry("those that another object's data has", tagsCarried, func(e *schedEnv, w *radosclient.WriteOp) {
			schedMust("overwriting the object", e.put(context.Background(), 0, "", schedBody("other"), op.PutParams{}))
			e.settled()
			w.SetXattr(tags.Attr, []byte("tagged"))
		}),
		Entry("those that are gone", tagsLost, func(_ *schedEnv, w *radosclient.WriteOp) { w.RmXattr(tags.Attr) }),
	)
})

// overwrites matches the head write that stores data over what the request read
// there. The first attempt at a null version creates the head, and is refused
// where there is one.
func overwrites(o cephtap.Op) bool {
	return cephtap.Step(func(st *radosclient.SetXattrStep) bool { return st.Name == meta.AttrManifest })(o) &&
		cephtap.Step(func(st *radosclient.CmpXattrStep) bool { return st.Name == meta.AttrIDTag })(o)
}

// sends has a request in the schedule that reads the object and writes it once
// for each of ops, and runs it.
func (e *schedEnv) sends(pool, oid string, r *request, name string, ops ...func(w *radosclient.WriteOp)) {
	at := e.lane.site.Place(pool, "")
	e.joins(r, name, func(ctx context.Context) error {
		p, err := e.lane.site.Tap.Pool(ctx, at.Name, at.NS)
		if err != nil {
			return err
		}
		o := radosclient.NewReadOp()
		o.GetXattrs()
		_, err = p.Read(ctx, oid, o, radosclient.OpFlagNone)
		for _, add := range ops {
			w := radosclient.NewWriteOp()
			add(w)
			if err == nil {
				_, err = p.Write(ctx, oid, w, radosclient.OpFlagNone)
			}
		}
		return errors.Join(err, p.Close())
	})
	e.Rest()
	schedMust("sending the operations of "+name, r.Err)
}

// byHand is a replay of the key's OLH log whose steps a self-test names, which
// heeds nothing of what it reads.
type byHand struct {
	e   *schedEnv
	ctx context.Context
	err error
}

func (e *schedEnv) byHand(name string, do func(h *byHand)) *request {
	return e.joins(&request{}, name, func(ctx context.Context) error {
		h := &byHand{e: e, ctx: ctx}
		do(h)
		return h.err
	})
}

func (h *byHand) in(pool string, do func(p radosclient.Pool) error) {
	at := h.e.lane.site.Place(pool, "")
	p, err := h.e.lane.site.Tap.Pool(h.ctx, at.Name, at.NS)
	if err == nil {
		err = errors.Join(do(p), p.Close())
	}
	h.err = errors.Join(h.err, err)
}

func (h *byHand) waits(times int, what string) {
	for range times {
		h.err = errors.Join(h.err, h.e.Wait(h.ctx, what))
	}
}

func (h *byHand) readsHead() (attrs map[string][]byte) {
	h.in(schedData, func(p radosclient.Pool) error {
		o := radosclient.NewReadOp()
		got := o.GetXattrs()
		_, err := p.Read(h.ctx, h.e.headOID(""), o, radosclient.OpFlagNone)
		attrs = got.Xattrs
		return err
	})
	return attrs
}

func (h *byHand) readsLog() {
	tag := string(h.readsHead()[meta.AttrOLHIDTag])
	h.in(schedIndex, func(p radosclient.Pool) error {
		o := radosclient.NewReadOp()
		got := rgwcls.ReadOLHLog(o, rgwcls.ReadOLHLogOp{OLH: rgwcls.ObjKey{Name: "k"}, OLHTag: tag}, cephlink.Release())
		if _, err := p.Read(h.ctx, schedShard(h.e.rec), o, radosclient.OpFlagNone); err != nil {
			return err
		}
		_, err := got.Result()
		return err
	})
}

func (h *byHand) write(pool, oid string, add func(w *radosclient.WriteOp)) {
	h.in(pool, func(p radosclient.Pool) error {
		w := radosclient.NewWriteOp()
		add(w)
		_, err := p.Write(h.ctx, oid, w, radosclient.OpFlagNone)
		return err
	})
}

// removes takes the null version's data off the head, as a replay's removal does.
func (h *byHand) removes() {
	h.write(schedData, h.e.headOID(""), func(w *radosclient.WriteOp) {
		rgwcls.ObjRemove(w, []string{meta.AttrOLHPrefix}, cephlink.Release())
	})
}

// goesBack has three completions of the null version's entry reach the class,
// under tags that begin as those of their gateways do: the newest, one older
// than both others, which it skips but for the version, and one that it then
// takes for newer.
func (e *schedEnv) goesBack(newest, oldest, old string) {
	var ops []func(w *radosclient.WriteOp)
	for i, c := range []struct {
		tag   string
		epoch uint64
	}{{newest, 9}, {oldest, 1}, {old, 5}} {
		tag, key := fmt.Sprint(c.tag, "-back", i), rgwcls.ObjKey{Name: "k"}
		ops = append(ops, func(w *radosclient.WriteOp) {
			rgwcls.BucketPrepareOp(w, rgwcls.PrepareOp{Op: rgwcls.OpAdd, Key: key, Tag: tag}, cephlink.Release())
		}, func(w *radosclient.WriteOp) {
			rgwcls.BucketCompleteOp(w, rgwcls.CompleteOp{Op: rgwcls.OpAdd, Key: key, Tag: tag, Ver: rgwcls.EntryVer{Epoch: c.epoch}}, cephlink.Release())
		})
	}
	e.sends(schedIndex, schedShard(e.rec), &request{}, "C", ops...)
}

// cancels prepares an op on the null version's entry and cancels it at ver, with
// the entry compared or not.
func (e *schedEnv) cancels(ver rgwcls.EntryVer, compares bool) {
	null, r := rgwcls.ObjKey{Name: "k"}, cephlink.Release()
	key := rgwcls.InstanceIndexKey(null, false)
	e.sends(schedIndex, schedShard(e.rec), &request{}, "C", func(w *radosclient.WriteOp) {
		rgwcls.BucketPrepareOp(w, rgwcls.PrepareOp{Op: rgwcls.OpAdd, Key: null, Tag: "t"}, r)
	}, func(w *radosclient.WriteOp) {
		if compares {
			w.OmapCmp(key, radosclient.CmpEQ, encodeAt(e.state("v1").entries[key], r))
		}
		rgwcls.BucketCompleteOp(w, rgwcls.CompleteOp{Op: rgwcls.OpCancel, Key: null, Tag: "t", Ver: ver}, r)
	})
}

// otherETag gives v1's entry the ETag of other data.
func otherETag(e *schedEnv, st *keyState) {
	key := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false)
	en := st.entries[key]
	en.Meta.ETag = "another"
	e.setEntry(key, en)
}

// takeOff removes an object as no gateway does.
func (e *schedEnv) takeOff(pool, oid string) {
	w := radosclient.NewWriteOp()
	w.Remove()
	schedMust("removing "+oid, e.write(pool, oid, w))
}

func (e *schedEnv) dropEntries(keys ...string) {
	w := radosclient.NewWriteOp()
	w.OmapRmKeys(keys)
	schedMust("dropping entries", e.write(schedIndex, schedShard(e.rec), w))
}

func (e *schedEnv) setEntry(key string, en encoder) {
	w := radosclient.NewWriteOp()
	w.OmapSet(map[string][]byte{key: encodeAt(en, cephlink.Release())})
	schedMust("setting an entry", e.write(schedIndex, schedShard(e.rec), w))
}

// queueTails queues tails for garbage collection under tag, whoever names them.
func (e *schedEnv) queueTails(tag string, tails ...placed) {
	info := rgwcls.GCObjInfo{Tag: tag}
	for _, t := range tails {
		info.Chain = append(info.Chain, rgwcls.GCObj{Pool: e.lane.site.Place(t.pool, "").String(), Key: rgwcls.ObjKey{Name: t.oid}})
	}
	w := radosclient.NewWriteOp()
	gc.QueueEnqueue(w, 7200, info, cephlink.Release())
	schedMust("queueing tails", e.write(schedGC, gc.ShardOID(0), w))
}

// listKey is the key of the version's list entry.
func (st *keyState) listKey(instance string) string {
	i := slices.IndexFunc(st.listed, func(en rgwcls.DirEntry) bool { return en.Key.Instance == instance })
	if i < 0 {
		panic(errors.New("it is not listed: " + instance))
	}
	return rgwcls.ListIndexKey(st.listed[i].Key, st.listed[i].VersionedEpoch)
}
