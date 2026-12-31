//go:build integration

package driver_test

import (
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The class copies the version of every cancel, and of every completion it
// skips, onto the entry (docs/ceph-upstream-bugs.md, "cls_rgw complete_op writes
// a stale epoch back when it cancels"). Each schedule here has a write whose
// completion comes last, behind one that could have lowered the entry's version.
var _ = Describe("a write whose completion comes late", cephtest.CheckCluster, func() {
	// via has gateway g send what e.sends or e.writes adds next as gateway 0.
	via := func(e *contested, g int) { e.gateways = append(slices.Clone(e.all[g:]), e.all[:g]...) }
	sends := func(e *contested, g, i int, token string) *request {
		via(e, g)
		defer via(e, 0)
		return e.sends(i, token)
	}
	whole := func(e *contested, r *request) { e.Until(r.Actor, never) }
	// lands takes r's head write, and leaves its completion.
	lands := func(e *contested, r *request, instance string) {
		schedReached(e.Past(r.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID(instance)))), r.Name+"'s head")
	}
	// comes has r come to its head write.
	comes := func(e *contested, r *request, instance string) {
		schedReached(e.Until(r.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID(instance)))), r.Name+"'s head")
	}
	// completes lets gateway g send the completions that it owes.
	completes := func(e *contested, g int) {
		a := &cephsched.Actor{Name: gatewayName(g)}
		schedReached(e.Let(a), a.Name+"'s completion")
		for e.Let(a) {
		}
	}
	run := func(gateways int, order func(e *contested)) {
		GinkgoHelper()
		report := runSchedules("late", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &contested{schedEnv: l.open(s, gateways), holds: map[string][]*request{}, writes: map[string]*request{}}
			e.all = e.gateways
			order(e)
			return e.ends("by hand")
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(BeEmpty(), "%v", report)
	}

	DescribeTable("makes no entry again of a version that a removal took,", run,
		Entry("over the cancel of a tag write through the gateway of the removal", 2, func(e *contested) {
			e.has("12")
			late := sends(e, 1, 0, "A1")
			lands(e, late, "v1")
			refused := sends(e, 0, 1, "A1")
			comes(e, refused, "v1")
			whole(e, sends(e, 0, 2, "P1"))
			whole(e, refused)
			completes(e, 0)
			completes(e, 1)
		}),
		Entry("over the cancel of a tag write through a third gateway", 3, func(e *contested) {
			e.has("12")
			late := sends(e, 1, 0, "A1")
			lands(e, late, "v1")
			refused := sends(e, 2, 1, "A1")
			comes(e, refused, "v1")
			whole(e, sends(e, 0, 2, "P1"))
			whole(e, refused)
			completes(e, 2)
			completes(e, 1)
		}),
		Entry("a transition over the cancel of a tag write", 3, func(e *contested) {
			e.has("12")
			late := sends(e, 1, 0, "T1")
			lands(e, late, "v1")
			refused := sends(e, 2, 1, "A1")
			comes(e, refused, "v1")
			whole(e, sends(e, 0, 2, "P1"))
			whole(e, refused)
			completes(e, 2)
			whole(e, late)
		}),
		Entry("two tag writes, the older first", 3, func(e *contested) {
			e.has("12")
			older := sends(e, 1, 0, "A1")
			lands(e, older, "v1")
			newer := sends(e, 2, 1, "A1")
			lands(e, newer, "v1")
			whole(e, sends(e, 0, 2, "P1"))
			completes(e, 1)
			completes(e, 2)
		}),
		Entry("a tag write and then a transition", 3, func(e *contested) {
			e.has("12")
			older := sends(e, 1, 0, "A1")
			lands(e, older, "v1")
			newer := sends(e, 2, 1, "T1")
			lands(e, newer, "v1")
			whole(e, sends(e, 0, 2, "P1"))
			completes(e, 1)
			whole(e, newer)
		}),
	)

	// headAgain is a PUT of the null version up to its head write over the head
	// that is there: the first tries to create one.
	headAgain := func(e *contested, r *request) {
		comes(e, r, "")
		schedReached(e.Let(r.Actor), r.Name+"'s first head write")
		comes(e, r, "")
	}
	// ofNull runs order on a key with a null version, and then compares the
	// entry of that version with its head: one write's, whichever is last.
	ofNull := func(order func(e *contested)) {
		GinkgoHelper()
		report := runSchedules("late null", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &contested{schedEnv: l.open(s, 2), holds: map[string][]*request{}, writes: map[string]*request{}}
			e.all = e.gateways
			order(e)
			s.Rest()
			e.settled()
			e.rest(3)
			st := e.state("v1")
			en, v := st.entries["k"], st.versions[""]
			if en.Flags&rgwcls.FlagVerMarker != 0 {
				en = st.entries[rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)]
			}
			var more verdict
			more.add(v == nil || string(v.attrs[meta.AttrIDTag]) != en.Tag+"\x00", entryOther, "", "the null version's entry is of the write %q", en.Tag)
			return e.judge(st, more)
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(BeEmpty(), "%v", report)
	}

	// The slow request goes through the first gateway, and the others through the
	// one that others names.
	for others, through := range []string{"through one gateway", "through two gateways"} {
		for _, before := range []bool{false, true} {
			what := through
			if before {
				what += ", where it completes before the loser's cancel"
			}
			// A is slow to complete, B replaces it, and C loses to B and cancels.
			It("leaves the PUT that replaced it listed on a suspended bucket, "+what, func() {
				ofNull(func(e *contested) {
					e.suspended()
					a := e.schedEnv.writes(0, "A", op.PutParams{})
					headAgain(e, a)
					schedReached(e.Let(a.Actor), "A's head")
					c := e.schedEnv.writes(others, "C", op.PutParams{})
					headAgain(e, c)
					whole(e, e.schedEnv.writes(others, "B", op.PutParams{}))
					if before {
						whole(e, a)
					}
					whole(e, c)
					for e.Let(&cephsched.Actor{Name: gatewayName(others)}) {
					}
					whole(e, a)
				})
			})
			It("leaves the tag write after it listed on a null version under versioning, "+what, func() {
				ofNull(func(e *contested) {
					e.old()
					e.rec.Info.Flags |= meta.BucketVersioned
					e.storeRecord()
					a := e.tagsKey(0, "A").request
					lands(e, a, "")
					c := e.tagsKey(others, "C").request
					comes(e, c, "")
					whole(e, e.tagsKey(others, "B").request)
					if before {
						whole(e, a)
					}
					whole(e, c)
					for e.Let(&cephsched.Actor{Name: gatewayName(others)}) {
					}
					whole(e, a)
				})
			})
		}
		It("leaves the PUT after a DELETE of the null version listed, "+through, func() {
			ofNull(func(e *contested) {
				e.suspended()
				d := e.deletesNull(0, "D")
				schedReached(e.Until(d.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op"))), "the DELETE's completion")
				c := e.schedEnv.writes(others, "C", op.PutParams{})
				comes(e, c, "")
				whole(e, e.schedEnv.writes(others, "B", op.PutParams{}))
				whole(e, c)
				for e.Let(&cephsched.Actor{Name: gatewayName(others)}) {
				}
				whole(e, d)
			})
		})
	}

	// The DELETE takes the data of a radosgw's PUT that is about to link its
	// version. A tag write that read the head before that prepares an entry where
	// there is none, and the PUT's link lists the version by that one. An rgw-go's
	// PUT would not (olhLink.Absent).
	DescribeTable("leaves a listed null version's entry, for a DELETE to find it by,",
		func(writer int) {
			report := runSchedules("late listed", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				e := &contested{schedEnv: l.open(s, 2), holds: map[string][]*request{}, writes: map[string]*request{}}
				e.suspended()
				e.onlyNull()
				e.settled()
				p := e.schedEnv.writes(0, "P", op.PutParams{})
				schedReached(e.Past(p.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op"))), "the PUT's completion")
				t := e.tagsKey(writer, "T").request
				schedReached(e.Until(t.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))), "the tag write's prepare")
				link := lateRemoval{e.schedEnv}.radosgwInit()
				whole(e, e.deletesNull(0, "D"))
				schedReached(e.Until(p.Actor, cephsched.Sends(cephtap.Calls("bucket_link_olh"))), "the PUT's link")
				schedReached(e.Past(t.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))), "the tag write's prepare")
				lateRemoval{e.schedEnv}.radosgwLink(p, link)
				Expect(e.state().listed).NotTo(BeEmpty(), "the link lists the version")
				whole(e, t)
				for e.Let(&cephsched.Actor{Name: gatewayName(writer)}) { // the cancel
				}
				for _, name := range []string{"D1", "D2"} {
					whole(e, e.deletesNull(0, name))
				}
				whole(e, p)
				s.Rest()
				e.settled()
				e.rest(3)
				st := e.state()
				var more verdict
				more.add(len(st.listed) > 0, listedNoData, "", "%d entries are listed that no DELETE takes", len(st.listed))
				return e.judge(st, more)
			})
			Expect(report.Kinds()).To(BeEmpty(), "%v", report)
			Expect(report.Known()).To(BeEmpty(), "%v", report)
		},
		Entry("under the cancel of a tag write through its gateway", 0),
		Entry("under the cancel of a tag write through another gateway", 1),
	)
})
