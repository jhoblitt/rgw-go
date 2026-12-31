//go:build integration

package driver_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A DELETE stopped once it had taken the null version's data. The pass over the
// bucket's record has judged that data gone. Before it writes, a PUT stores its
// data, gives up its link beside another removal and is answered 503, and the
// head op of a GET's replay refuses the pass's, which begins again.
var _ = Describe("a pass that has judged the null version's data gone", cephtest.CheckCluster, func() {
	for _, held := range []bool{false, true} {
		name := "keeps the data of a PUT that landed since"
		if held {
			name += ", under a legal hold"
		}
		It(name, func() {
			var w, r *request
			first, again := false, false
			st, holds, faults := runOrder(true, func(e lateRemoval) {
				e.suspended()
				e.onlyNull()
				e.settled()
				d := e.deletes(0, "D", meta.NullInstance)
				e.past(d, "removal", e.takesData())
				e.past(d, "completion", beforeCompletion)
				d.Dies = new(0)
				r = e.joins(&request{}, "R", func(ctx context.Context) error {
					return e.gateways[0].SettleGoneForTest(ctx, e.rec, schedKey(""))
				})
				e.until(r, "head op", e.headOp())
				g := e.gets(0, "G")
				e.until(g, "head op", e.headOp())
				complete := e.prepares(rgwcls.OpDel, "late")
				w = e.writes(0, "W", op.PutParams{})
				e.whole(w)
				complete(rgwcls.OpCancel)
				e.past(g, "head op", e.headOp())
				g.Dies = new(0)
				if held {
					e.rec.Info.Flags |= meta.BucketObjLockEnabled
					e.rec.Info.Flags &^= meta.BucketVersionsSuspended
					e.storeRecord()
					e.holds()
				}
				first = e.Past(r.Actor, cephsched.Sends(e.headOp()))
				again = e.Past(r.Actor, cephsched.Sends(cephtap.Calls("bucket_read_olh_log")))
				e.whole(r)
			})
			Expect(first).To(BeTrue())
			Expect(again).To(BeTrue(), "the pass was not refused")
			Expect(w.Err).To(MatchError(op.ErrSlowDown))
			Expect(holds).To(Equal("W"))
			Expect(listsNull(st)).To(BeTrue(), "the pass over the record lists it")
			Expect(faults).To(BeEmpty())
			if held {
				Expect(st.versions[""].attrs).To(HaveKey(meta.AttrObjectLegalHold))
			}
		})
	}
})
