package driver_test

// V22 adversarial harness, part Q: a removal completing between an in-place
// rewrite's head write and its index completion, with one or two replays of
// the removal, rgw-go's or radosgw's, and the rewrite a transition or an
// attr write. Copied beside the driver's specs by hack/olhsched/run.sh,
// which its README documents.

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
)

var _ = Describe("V22ADV Q: a removal completing between a rewrite's head write and its index completion", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("P3 on %s", rel), func(ctx SpecContext) {
			for _, writer := range []string{"T", "AW"} {
				for _, second := range []string{"none", "rgw-go", "rgw-go-librados-ver", "radosgw-v21model-cancel", "radosgw-delete_obj"} {
					v22LibradosVersions.Store(second == "rgw-go-librados-ver")
					v22RgwENOENTCompletes.Store(second == "radosgw-delete_obj")
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					head := instanceHeadOID(e.v("v2"))
					var t *advActor
					if writer == "T" {
						t = e.sc.spawn("T", func(ctx context.Context) error { return e.s.V22TransitionForTest(ctx, e.rec, e.v("v2")) })
						Expect(e.sc.past(t, gCalls("obj_store_pg_ver"))).To(BeTrue(), "the transition's head write landed")
					}
					var awComplete func() error
					if writer == "AW" {
						// An attr write's index sequence, held before its completion:
						// prepare, head write, then the completion at the head write's version.
						x := e.s.NewIndexOpForTest(e.rec, e.v("v2"), "aw-tag")
						x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
						Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
						ver := writeInstanceHead(ctx, e.c, e.v("v2"))
						awComplete = func() error {
							return x.CompleteSync(ctx, rgwcls.EntryVer{Pool: e.c.PoolID(testDataPool), Epoch: ver}, versionMeta(e.v("v2")))
						}
					}
					Expect(e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true})).To(Succeed())
					r0 := e.sc.spawn("R0", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
					Expect(e.sc.until(r0, gRemoves(head))).To(BeTrue(), "R0 prepared")
					rs := []*advActor{r0}
					switch second {
					case "rgw-go", "rgw-go-librados-ver":
						r1 := e.sc.spawn("R1", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
						Expect(e.sc.until(r1, gRemoves(head))).To(BeTrue(), "R1 prepared")
						rs = append(rs, r1)
					case "radosgw-v21model-cancel", "radosgw-delete_obj":
						r1 := e.sc.spawn("RGW", func(ctx context.Context) error { return e.rgwUpdateOLH(ctx) })
						Expect(e.sc.until(r1, gRemoves(head))).To(BeTrue(), "radosgw prepared")
						rs = append(rs, r1)
					}
					for _, r := range rs {
						e.sc.finish(r)
					}
					tGate, wAck := "done", ""
					if t != nil {
						if t.gate != nil {
							tGate = t.gate.String()
						}
						e.sc.finish(t)
						wAck = v22TAck(t.err)
					} else {
						tGate = "its completion"
						wAck = advAck(awComplete())
						e.settle()
					}
					get := e.rest(ctx)
					var acks string
					for _, r := range rs {
						acks += r.name + "=" + advAck(r.err) + ","
					}
					state := e.classify("v2") + "\t" + e.invariants()
					hdr := e.c.Header(rookIndexPool, "", e.shard)
					entries := hdr.Stats[rgwcls.CategoryMain].NumEntries
					derr := e.del(ctx, "v2", op.DeleteParams{})
					e.settle()
					_ = e.s.UpdateOLH(ctx, e.rec, e.v(""))
					e.settle()
					hdr = e.c.Header(rookIndexPool, "", e.shard)
					advOut("Q", fmt.Sprintf("P3\t%s\twriter=%s\tsecond=%s\tW-parked-before=%s\tW=%s\t%s\tv2:%s\t%s\tstats-entries=%d\tthen-DELETE-v2=%s\tv2:%s\t%s\tstats-entries=%d", rel, writer, second, tGate, wAck, acks, state, get, entries, advAck(derr), e.classify("v2"), e.invariants(), hdr.Stats[rgwcls.CategoryMain].NumEntries))
					v22LibradosVersions.Store(false)
					v22RgwENOENTCompletes.Store(false)
				}
			}
		})
	}
})

// Q2: dropHeadless meets an entry another writer's prepare rewrote between
// its read and its compare. The other writer, an attr write that read the
// head before the removal took it, then finds the head gone and cancels.
var _ = Describe("V22ADV Q2: dropHeadless and an entry rewritten between its read and its compare", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("Q2 on %s", rel), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			head := instanceHeadOID(e.v("v2"))
			t := e.sc.spawn("T", func(ctx context.Context) error { return e.s.V22TransitionForTest(ctx, e.rec, e.v("v2")) })
			Expect(e.sc.past(t, gCalls("obj_store_pg_ver"))).To(BeTrue(), "the transition's head write landed")
			aw := e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			Expect(e.sc.until(aw, gCalls("bucket_prepare_op"))).To(BeTrue(), "AW2 read the head and is about to prepare")
			Expect(e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true})).To(Succeed())
			r0 := e.sc.spawn("R0", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
			Expect(e.sc.until(r0, gRemoves(head))).To(BeTrue())
			r1 := e.sc.spawn("R1", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
			Expect(e.sc.until(r1, gRemoves(head))).To(BeTrue())
			e.sc.finish(r0, r1)
			Expect(e.sc.past(t, gCalls("bucket_complete_op"))).To(BeTrue(), "the transition's completion")
			reached := e.sc.until(t, gCalls("bucket_complete_op"))
			at := "T-done"
			if reached {
				at = t.gate.String()
				e.sc.past(aw, gCalls("bucket_prepare_op"))
			}
			e.sc.finish(t)
			e.sc.finish(aw)
			e.settle()
			get := e.rest(ctx)
			hdr := e.c.Header(rookIndexPool, "", e.shard)
			advOut("Q", fmt.Sprintf("Q2\t%s\tT-parked-before=%s\tT=%s\tAW2=%s\tv2:%s\t%s\t%s\tstats-entries=%d", rel, at, v22TAck(t.err), advAck(aw.err), e.classify("v2"), e.invariants(), get, hdr.Stats[rgwcls.CategoryMain].NumEntries))
		})
	}
})
