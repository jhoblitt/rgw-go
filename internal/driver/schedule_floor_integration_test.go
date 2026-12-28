//go:build integration

package driver_test

import (
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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

	// The DELETE takes the data of a PUT that is about to link its version. A tag
	// write that reads the head it leaves prepares an entry where there is none, and
	// the PUT's link lists the version by that one.
	DescribeTable("leaves a listed null version's entry, for a DELETE to find it by,",
		func(writer int) {
			report := runSchedules("late listed", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				e := &contested{schedEnv: l.open(s, 2), holds: map[string][]*request{}, writes: map[string]*request{}}
				e.suspended()
				e.onlyNull()
				e.settled()
				p := e.schedEnv.writes(0, "P", op.PutParams{})
				schedReached(e.Past(p.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op"))), "the PUT's completion")
				whole(e, e.deletesNull(0, "D"))
				schedReached(e.Until(p.Actor, cephsched.Sends(cephtap.Calls("bucket_link_olh"))), "the PUT's link")
				t := e.tagsKey(writer, "T").request
				schedReached(e.Past(t.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))), "the tag write's prepare")
				whole(e, p)
				whole(e, t)
				for _, name := range []string{"D1", "D2"} {
					whole(e, e.deletesNull(0, name))
				}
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
