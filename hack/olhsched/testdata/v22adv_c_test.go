package driver_test

// V22 adversarial harness, re-run 2: Q3, a cancel at pool -1 lowering the
// entry's version between a removal and a late completion; RS1, a reader's
// replay restarted by removals other replays trim during its backoff. Copied
// beside the driver's specs by hack/olhsched/run.sh, which its README
// documents.

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
)

var _ = Describe("V22ADV Q3: an attr write's cancel between a removal and a late completion", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("Q3 on %s", rel), func(ctx SpecContext) {
			for _, writer := range []string{"T", "AW"} {
				for _, lower := range []string{"none", "AW2-cancel"} {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					head := instanceHeadOID(e.v("v2"))
					var t *advActor
					var awComplete func() error
					if writer == "T" {
						t = e.sc.spawn("T", func(ctx context.Context) error { return e.s.V22TransitionForTest(ctx, e.rec, e.v("v2")) })
						Expect(e.sc.past(t, gCalls("obj_store_pg_ver"))).To(BeTrue(), "the transition's head write landed")
					} else {
						x := e.s.NewIndexOpForTest(e.rec, e.v("v2"), "aw-tag")
						x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
						Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
						ver := writeInstanceHead(ctx, e.c, e.v("v2"))
						awComplete = func() error {
							return x.CompleteSync(ctx, rgwcls.EntryVer{Pool: e.c.PoolID(testDataPool), Epoch: ver}, versionMeta(e.v("v2")))
						}
					}
					var aw2 *advActor
					if lower == "AW2-cancel" {
						aw2 = e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
						Expect(e.sc.past(aw2, gCalls("bucket_prepare_op"))).To(BeTrue(), "AW2 read the head and prepared")
					}
					Expect(e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true})).To(Succeed())
					r0 := e.sc.spawn("R0", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
					Expect(e.sc.until(r0, gRemoves(head))).To(BeTrue(), "R0 prepared")
					e.sc.finish(r0)
					if aw2 != nil {
						e.sc.finish(aw2)
						e.settle()
					}
					var wAck string
					if t != nil {
						e.sc.finish(t)
						wAck = v22TAck(t.err)
					} else {
						wAck = advAck(awComplete())
						e.settle()
					}
					get := e.rest(ctx)
					state := e.classify("v2") + "\t" + e.invariants()
					hdr := e.c.Header(rookIndexPool, "", e.shard)
					aw2Ack := "-"
					if aw2 != nil {
						aw2Ack = advAck(aw2.err)
					}
					advOut("Q", fmt.Sprintf("Q3\t%s\twriter=%s\tlower=%s\tW=%s\tAW2=%s\tR0=%s\tv2:%s\t%s\tstats-entries=%d",
						rel, writer, lower, wAck, aw2Ack, advAck(r0.err), state, get, hdr.Stats[rgwcls.CategoryMain].NumEntries))
				}
			}
		})
	}
})

var _ = Describe("V22ADV RS: a reader's replay restarted by removals other replays trim", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("RS1 on %s", rel), func(ctx SpecContext) {
			for _, rounds := range []int{3, 12} {
				e := newAdvEnv(ctx, rel)
				e.put(ctx, "v1")
				var xs []string
				for i := range rounds {
					x := fmt.Sprintf("x%02d", i)
					e.put(ctx, x)
					xs = append(xs, x)
				}
				e.put(ctx, "vtop")
				Expect(e.del(ctx, xs[0], op.DeleteParams{SkipOLHUpdate: true})).To(Succeed())
				r := e.sc.spawn("R", func(ctx context.Context) error {
					st, err := e.s.StatObject(ctx, e.rec, e.v(""))
					if err == nil && !st.Exists {
						return op.ErrNoSuchKey
					}
					return err
				})
				leftLogs := 0
				for i, x := range xs {
					if !e.sc.until(r, gCalls("bucket_prepare_op")) {
						break
					}
					aw := e.sc.spawn(fmt.Sprintf("AW%d", i), func(ctx context.Context) error { return e.attrWrite(ctx, x, false) })
					e.sc.finish(aw)
					e.sc.step(r) // the refused prepare
					if !e.sc.until(r, func(g *advGate) bool { return g != nil && g.kind == "sleep" }) {
						break
					}
					o := e.sc.spawn(fmt.Sprintf("O%d", i), func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
					e.sc.finish(o)
					if !e.sc.until(r, gCalls("bucket_read_olh_log")) {
						break
					}
					leftLogs++
					if i+1 < len(xs) {
						Expect(e.del(ctx, xs[i+1], op.DeleteParams{SkipOLHUpdate: true})).To(Succeed())
					}
				}
				e.sc.finish(r)
				get := e.rest(ctx)
				advOut("RS", fmt.Sprintf("RS1\t%s\tremovals=%d\trestarts-forced=%d\tGET-during=%s\tvtop:%s\t%s\t%s",
					rel, rounds, leftLogs, advAck(r.err), e.classify("vtop"), e.invariants(), get))
			}
		})
	}
})
