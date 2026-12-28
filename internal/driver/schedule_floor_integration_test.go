//go:build integration

package driver_test

import (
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
	whole := func(e *contested, r *request) { e.Until(r.Actor, never) }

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
