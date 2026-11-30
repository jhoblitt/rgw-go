package driver_test

// V23 fix round 4: the two cases round 3 stopped on, as scripted schedules.
// Copied beside the driver's specs by hack/olhsched/run.sh, which its README
// documents.

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// gRecordWrite takes a write of the bucket's unlisted-version object.
func gRecordWrite(g *advGate) bool {
	return g != nil && g.kind == "w" && strings.HasPrefix(g.oid, "rgw-go.unlisted.")
}

// v23sVerdict is ACKED-DELETE-KEPT when a delete answered success while the
// version it named is still stored, and ok otherwise.
func (e *advEnv) v23sVerdict(err error, x string) string {
	if err == nil && e.v23Stored(x) {
		return "ACKED-DELETE-KEPT(" + x + ")"
	}
	return "ok"
}

var _ = Describe("V23SC: the round 4 stop cases", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		// S1, stop case 1: W, a guarded delete of v3, unlinks it; a legal hold
		// lands on v3; W's first pass refuses its removal and records it, and
		// W parks before its head op. v2's guarded delete runs whole, an attr
		// write after its unlink: its replay keeps W's removal for the hold and
		// trims, its relist lists v3 first. The hold goes off, then W runs on.
		It(fmt.Sprintf("S1 on %s", rel), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			for _, x := range []string{"v1", "v2", "v3"} {
				e.put(ctx, x)
			}
			st3, err := e.head(ctx, "v3")
			Expect(err).NotTo(HaveOccurred())
			w := e.sc.spawn("Wv3", func(ctx context.Context) error { return e.del(ctx, "v3", op.DeleteParams{Expect: st3}) })
			Expect(e.sc.past(w, gCalls("bucket_unlink_instance"))).To(BeTrue(), "W's unlink")
			Expect(e.holdWrite(ctx, "v3", true)).To(Succeed())
			Expect(e.sc.past(w, gRecordWrite)).To(BeTrue(), "W's first pass records its refusal")
			Expect(e.sc.until(w, gApply)).To(BeTrue(), "W parked before its head op")
			recs := e.v23Records()
			d2 := e.sc.spawn("Dv2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			Expect(e.sc.past(d2, gCalls("bucket_unlink_instance"))).To(BeTrue())
			aw := e.sc.spawn("AWv2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			e.sc.finish(aw)
			e.sc.finish(d2)
			mid := e.v23Dump() + " records=" + e.v23Records()
			Expect(e.holdWrite(ctx, "v3", false)).To(Succeed())
			e.sc.finish(w)
			get := e.rest(ctx)
			advOut("V23SC", fmt.Sprintf("S1\t%s\t%s\tWv3=%s,Dv2=%s\trecords-after-W-pass1=%s\tafter-Dv2:%s\t%s\tv2:%s v3:%s\t%s\t%s", rel, e.v23sVerdict(w.err, "v3"),
				advAck(w.err), advAck(d2.err), recs, mid, get, e.state("v2"), e.state("v3"), e.invariants(), e.v23Dump()))
		})

		// S2, stop case 2 (main's delete_lock_op_test.go spec): v1 under a
		// legal hold; P, a delete with no Expect, unlinks v1; a reader's replay
		// keeps v1 for the hold; a writer links v1 again; then P runs on.
		It(fmt.Sprintf("S2 on %s", rel), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			for _, x := range []string{"v1", "v2"} {
				e.put(ctx, x)
			}
			Expect(e.holdWrite(ctx, "v1", true)).To(Succeed())
			p := e.sc.spawn("Pv1", func(ctx context.Context) error { return e.del(ctx, "v1", op.DeleteParams{}) })
			Expect(e.sc.past(p, gCalls("bucket_unlink_instance"))).To(BeTrue(), "P's unlink")
			r := e.sc.spawn("R", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
			e.sc.finish(r)
			kept := e.v23Dump() + " records=" + e.v23Records()
			l := e.sc.spawn("Lv1", func(ctx context.Context) error {
				return e.s.SetOLHForTest(ctx, e.rec, e.v("v1"), driver.OLHLink{})
			})
			e.sc.finish(l)
			e.sc.finish(p)
			get := e.rest(ctx)
			advOut("V23SC", fmt.Sprintf("S2\t%s\t%s\tPv1=%s,R=%s,Lv1=%s\tafter-R:%s\t%s\tv1:%s\t%s\t%s\trecords=%s", rel, e.v23sVerdict(p.err, "v1"),
				advAck(p.err), advAck(r.err), advAck(l.err), kept, get, e.state("v1"), e.invariants(), e.v23Dump(), e.v23Records()))
		})
	}
})
