package driver_test

// V21 adversarial harness, part K's K5, written for re-run 5: J5 for the
// null version removed by a delete naming versionId=null (removeVersion's
// relistNull), which J5 does not run: its null rows are a suspended bucket's
// null delete marker. R4-M3's corrected text says a version left unlisted by
// a delete naming its id, `null` included, leaves the key reading the
// version the unlink promoted, or 404. Runs on every tree.

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

var _ = Describe("V21ADV K5: the state an ended relist of a delete naming null leaves", func() {
	It("K5: a delete naming null refused, its relist never run, then read and deleted by id", func(ctx SpecContext) {
		unlinkOp := gCalls("bucket_unlink_instance")
		trimOp := gCalls("bucket_trim_olh_log")
		clearOp := gCalls("bucket_clear_olh")
		for _, kind := range []string{
			"suspended,an-older-version-below",
			"suspended,the-key's-only-version",
			"enabled,an-older-version-below",
			"enabled,noncurrent-below-v3",
		} {
			var e *advEnv
			switch kind {
			case "suspended,the-key's-only-version":
				e = newAdvEnv(ctx, denc.Squid)
				e.rec.Info.Flags |= meta.BucketVersionsSuspended
				e.ac.sc.Store(nil)
				Expect(e.nullPut(ctx, "null-body", "nulltag-1")).To(Succeed())
				e.ac.sc.Store(e.sc)
			default:
				e = nullCurrent(ctx, denc.Squid)
			}
			if strings.HasPrefix(kind, "enabled") {
				e.rec.Info.Flags &^= meta.BucketVersionsSuspended
			}
			if kind == "enabled,noncurrent-below-v3" {
				e.ac.sc.Store(nil)
				e.put(ctx, "v3")
				e.ac.sc.Store(e.sc)
			}
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, meta.NullInstance, 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue(), "the null version's unlink")
			e.sc.finish(aw)
			Expect(aw.err).NotTo(HaveOccurred())
			ended := e.sc.past(d1, func(g *advGate) bool { return trimOp(g) || clearOp(g) })
			// D1 goes no further: its relist never links.
			read := func() string {
				return fmt.Sprintf("%s,read-by-id=%s,%s,%s,head=%s,index-counts-%d", e.rest(ctx), e.statByID(ctx, ""), e.listings(ctx), e.record(""),
					e.nullData(), e.c.Header(rookIndexPool, "", e.shard).Stats[rgwcls.CategoryMain].NumEntries)
			}
			s0 := read()
			var steps []string
			for n := 1; n <= 2; n++ {
				err := e.del(ctx, meta.NullInstance, op.DeleteParams{})
				e.settle()
				steps = append(steps, fmt.Sprintf("delete-by-id-%d=%s:%s", n, advAck(err), read()))
			}
			advOut("K", fmt.Sprintf("K5/%s\ttree=%s\tpositions=1\trefused-replay-ended=%t\tleft:%s\t%s", kind, advTree(), ended, s0, strings.Join(steps, "\t")))
		}
	})
})

// K6: no other writer. The bucket's index shard starts resharding just
// before the relist's link and stays so for a while; the link's reshard
// guard sends the call up to ten times and waits after each, ten reads of
// the status reshardWait apart, so one index write can wait 90 times
// reshardWait. Here reshardWait is 20 ms, so up to 1.8 s, and the backstop,
// where the tree has one, is 1 s: the reshard lasts 0.5 s (inside the
// backstop) or 1.4 s (past it, inside the guard's patience).
var _ = Describe("V21ADV K6: a reshard during an uncontended relist's link", func() {
	It("K6: the relist's link meeting a reshard", func(ctx SpecContext) {
		linkOp := gCalls("bucket_link_olh")
		trimOp := gCalls("bucket_trim_olh_log")
		unlinkOp := gCalls("bucket_unlink_instance")
		for _, lasts := range []time.Duration{500 * time.Millisecond, 1400 * time.Millisecond} {
			for _, kind := range []string{"v2-current", "null"} {
				var e *advEnv
				inst, first := "v2", unlinkOp
				if kind == "null" {
					e, inst, first = nullCurrent(ctx, denc.Squid), "", linkOp
				} else {
					e = newAdvEnv(ctx, denc.Squid)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
				}
				e.s.SetReshardWaitForTest(20 * time.Millisecond)
				advSetBackstop(e.s, time.Second)
				d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, inst, 0, false) })
				aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, inst, false) })
				Expect(e.sc.past(d1, first)).To(BeTrue())
				e.sc.finish(aw)
				Expect(aw.err).NotTo(HaveOccurred())
				Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "the refused replay trims")
				t0 := time.Now()
				Expect(e.sc.until(d1, linkOp)).To(BeTrue(), "the relist's first link")
				reshard := func(status uint8) {
					p, err := e.c.Pool(context.Background(), rookIndexPool, "")
					if err != nil {
						return
					}
					w := radosclient.NewWriteOp()
					rgwcls.SetBucketResharding(w, rgwcls.InstanceEntry{ReshardStatus: status}, denc.Squid)
					_, _ = p.Write(context.Background(), e.shard, w, radosclient.OpFlagNone)
				}
				reshard(rgwcls.ReshardInProgress)
				done := time.AfterFunc(lasts, func() { reshard(rgwcls.ReshardNone) })
				e.sc.finish(d1)
				took := time.Since(t0)
				done.Stop()
				time.Sleep(lasts)
				reshard(rgwcls.ReshardNone)
				atEnd := e.refused(inst)
				get := e.rest(ctx)
				advOut("K", fmt.Sprintf("K6/reshard-lasts-%dms/%s\ttree=%s\tbackstop=%t\tD1=%s\trelist-took-from-its-link=%dms\tat-its-end:%s\tafter-a-read:%s\t%s\theads-pending=%d,%s",
					lasts.Milliseconds(), kind, advTree(), advHasBackstop, advAck(d1.err), took.Milliseconds(), atEnd, e.refused(inst), get, e.headPending(), e.record(inst)))
			}
		}
	})
})
