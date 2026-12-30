//go:build integration

package driver_test

import (
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The class applies a completion that is newer than the version its entry has,
// and one that it skips leaves its own, older version there
// (docs/ceph-upstream-bugs.md, "cls_rgw complete_op writes a stale epoch back
// when it cancels"). So three completions that land newest, oldest, middle would
// leave the middle one's. Each schedule here has the requests answer in turn, or
// up to their completions, which are then sent in such an order.
var _ = Describe("the completions of a key that are sent in another order than its writes landed", cephtest.CheckCluster, func() {
	const add, del = rgwcls.OpAdd, rgwcls.OpDel
	completion := func(st cephsched.Step) bool { return cephsched.Sends(cephtap.Calls("bucket_complete_op"))(st) }
	// asIs takes a completion of one of the kinds that is sent without a look at
	// its entry.
	asIs := func(kinds ...rgwcls.ModifyOp) func(st cephsched.Step) bool {
		return func(st cephsched.Step) bool {
			if !completion(st) || slices.ContainsFunc(st.Op.Steps(), func(step radosclient.Step) bool {
				_, compares := step.(*radosclient.OmapCmpStep)
				return compares
			}) {
				return false
			}
			c, ok := completionOf(st.Op.Write)
			return ok && slices.Contains(kinds, c.Op)
		}
	}
	// sends has gateway g send the first such completion of those it has yet to,
	// or that of the PUT named.
	sends := func(e *contested, g int, kind rgwcls.ModifyOp, put ...string) {
		a := &cephsched.Actor{Name: gatewayName(g)}
		schedReached(e.LetOne(a, func(st cephsched.Step) bool {
			if !asIs(kind)(st) {
				return false
			}
			c, _ := completionOf(st.Op.Write)
			return len(put) == 0 || c.Tag == "tag-"+put[0]
		}), a.Name+"'s completion")
	}
	// looks has gateway g end the ones that it decides on their entry.
	looks := func(e *contested, g int) {
		direct := asIs(add, del)
		for e.LetOne(&cephsched.Actor{Name: gatewayName(g)}, func(st cephsched.Step) bool { return !direct(st) }) {
		}
	}
	whole := func(e *contested, r *request) { e.Until(r.Actor, never) }
	put := func(e *contested, g int, name string) *request { return e.schedEnv.writes(g, name, op.PutParams{}) }
	// stalls has what is held become late.
	stalls := func(e *contested) {
		for _, st := range e.gateways {
			st.SetLateAfterForTest(-1)
		}
	}
	removes := func(st cephsched.Step) bool { return cephsched.Sends(cephtap.Calls("obj_remove"))(st) }
	// readies has a DELETE come to the removal of the head that it read.
	readies := func(e *contested, g int, name string) *request {
		r := e.deletesNull(g, name)
		schedReached(e.Until(r.Actor, removes), r.Name+"'s removal")
		return r
	}
	// waits has r come to its completion, which it awaits.
	waits := func(e *contested, r *request) *request {
		schedReached(e.Until(r.Actor, completion), r.Name+"'s completion")
		return r
	}
	run := func(gateways int, order func(e *contested)) {
		GinkgoHelper()
		report := runSchedules("order", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
			e := &contested{schedEnv: l.open(s, gateways), holds: map[string][]*request{}, writes: map[string]*request{}}
			e.all = e.gateways
			order(e)
			s.Rest()
			e.settled()
			e.rest(3)
			return e.judge(e.state("v1"), nil)
		})
		Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		Expect(report.Known()).To(BeEmpty(), "%v", report)
	}
	never := func(e *contested) {
		e.old()
		e.settled()
	}
	DescribeTable("leave the newest write listed, or nothing after a DELETE, on a bucket never versioned,", run,
		Entry("a PUT and a DELETE behind a PUT, one gateway", 1, func(e *contested) {
			never(e)
			whole(e, put(e, 0, "A"))
			whole(e, e.deletesNull(0, "D"))
			whole(e, put(e, 0, "N"))
			sends(e, 0, add, "N")
			sends(e, 0, add, "A")
			sends(e, 0, del)
		}),
		Entry("a PUT and a tag write behind a DELETE, one gateway", 1, func(e *contested) {
			never(e)
			whole(e, put(e, 0, "A"))
			whole(e, e.tagsKey(0, "T").request)
			whole(e, e.deletesNull(0, "D"))
			sends(e, 0, del)
			sends(e, 0, add)
			looks(e, 0)
		}),
		Entry("two PUTs behind a DELETE, one gateway", 1, func(e *contested) {
			never(e)
			whole(e, put(e, 0, "A"))
			whole(e, put(e, 0, "B"))
			whole(e, e.deletesNull(0, "D"))
			sends(e, 0, del)
			sends(e, 0, add)
			sends(e, 0, add)
		}),
		Entry("two PUTs behind a DELETE, three gateways", 3, func(e *contested) {
			never(e)
			whole(e, put(e, 1, "A"))
			whole(e, put(e, 2, "B"))
			whole(e, e.deletesNull(0, "D"))
			stalls(e)
			sends(e, 0, del)
			sends(e, 1, add)
			sends(e, 2, add)
		}),
		Entry("two PUTs behind a PUT, three gateways", 3, func(e *contested) {
			never(e)
			whole(e, put(e, 1, "A"))
			whole(e, put(e, 2, "B"))
			whole(e, put(e, 0, "N"))
			stalls(e)
			sends(e, 0, add)
			sends(e, 1, add)
			sends(e, 2, add)
		}),
		Entry("a PUT and a DELETE behind a PUT, three gateways", 3, func(e *contested) {
			never(e)
			whole(e, put(e, 1, "A"))
			whole(e, e.deletesNull(2, "D"))
			whole(e, put(e, 0, "N"))
			stalls(e)
			sends(e, 0, add)
			sends(e, 1, add)
			sends(e, 2, del)
		}),
		// Each of the two DELETEs that find nothing answers at the version of the
		// last removal.
		Entry("two DELETEs that found nothing behind a PUT, three gateways", 3, func(e *contested) {
			never(e)
			first, second := readies(e, 1, "F"), readies(e, 2, "S")
			whole(e, e.deletesNull(0, "D"))
			whole(e, first)
			whole(e, put(e, 0, "A"))
			whole(e, e.deletesNull(0, "E"))
			whole(e, second)
			whole(e, put(e, 0, "N"))
			for _, kind := range []rgwcls.ModifyOp{del, add, del, add} {
				sends(e, 0, kind)
			}
			sends(e, 1, del)
			sends(e, 2, del)
		}),
	)

	DescribeTable("leave the newest write listed, or nothing after a DELETE, on a suspended bucket,", run,
		Entry("two PUTs behind a PUT, one gateway", 1, func(e *contested) {
			e.suspended()
			a, b := waits(e, put(e, 0, "A")), waits(e, put(e, 0, "B"))
			whole(e, put(e, 0, "N"))
			whole(e, a)
			whole(e, b)
		}),
		Entry("two PUTs behind a PUT, three gateways", 3, func(e *contested) {
			e.suspended()
			a, b := waits(e, put(e, 1, "A")), waits(e, put(e, 2, "B"))
			whole(e, put(e, 0, "N"))
			stalls(e)
			whole(e, a)
			whole(e, b)
		}),
		Entry("two PUTs behind a DELETE of the null version of a key with an OLH, one gateway", 1, func(e *contested) {
			e.keyOf("suspended")
			a, b := waits(e, put(e, 0, "A")), waits(e, put(e, 0, "B"))
			whole(e, e.deletesNull(0, "D"))
			whole(e, a)
			whole(e, b)
		}),
		Entry("two PUTs behind a DELETE of the null version of a key with an OLH, two gateways", 2, func(e *contested) {
			e.keyOf("suspended")
			a, b := waits(e, put(e, 0, "A")), waits(e, put(e, 1, "B"))
			whole(e, e.deletesNull(0, "D"))
			stalls(e)
			whole(e, a)
			whole(e, b)
		}),
		Entry("two PUTs behind a DELETE of the null version of a key without one, one gateway", 1, func(e *contested) {
			e.keyOf("suspended plain")
			a, b := waits(e, put(e, 0, "A")), waits(e, put(e, 0, "B"))
			whole(e, e.deletesNull(0, "D"))
			whole(e, a)
			whole(e, b)
		}),
		Entry("two PUTs behind a DELETE of the null version of a key without one, two gateways", 2, func(e *contested) {
			e.keyOf("suspended plain")
			a, b := waits(e, put(e, 0, "A")), waits(e, put(e, 1, "B"))
			whole(e, e.deletesNull(0, "D"))
			stalls(e)
			whole(e, a)
			whole(e, b)
		}),
	)
})
