//go:build v21bs

package driver_test

// V21 adversarial harness, part K, written for re-run 5 against 71a1e9a: the
// backstop on a whole relist, the cap's clock started late, and R4-M2's
// pairs with abandoned writes landing in librados's per-object order. They
// need SetRelistBackstopForTest, which only 71a1e9a has, so runall.sh adds
// the v21bs tag only where the tree has it. Copied beside the driver's specs
// by hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
)

// advBackstop is the backstop part K gives a relist in place of
// relistBackstop.
const advBackstop = 400 * time.Millisecond

// limitEnv is capEnv with the relist's cap and backstop set before the
// refused delete starts, so that refusedRemoval reads them.
func limitEnv(ctx context.Context, kind string, relCap, backstop time.Duration) (e *advEnv, d1 *advActor, inst string) {
	GinkgoHelper()
	first := gCalls("bucket_unlink_instance")
	inst = "v2"
	if kind == "null-demoted" {
		// The null data below v1 on a suspended bucket: the null delete
		// marker demotes v1, and the relist links v1 at epoch 0 before it
		// lists the null data below it.
		e, inst, first = advOlderNull(ctx, 1), "", gCalls("bucket_link_olh")
	} else if strings.HasPrefix(kind, "null") {
		e, inst, first = nullCurrent(ctx, denc.Squid), "", gCalls("bucket_link_olh")
	} else {
		e = newAdvEnv(ctx, denc.Squid)
		e.put(ctx, "v1")
		e.put(ctx, "v2")
		if kind == "v2-noncurrent" {
			e.put(ctx, "v3")
		}
	}
	driver.SetRelistCapForTest(e.s, relCap)
	driver.SetRelistBackstopForTest(e.s, backstop)
	d1 = e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, inst, 0, false) })
	aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, inst, false) })
	Expect(e.sc.past(d1, first)).To(BeTrue())
	e.sc.finish(aw)
	Expect(aw.err).NotTo(HaveOccurred())
	Expect(e.sc.past(d1, gCalls("bucket_trim_olh_log"))).To(BeTrue(), "the refused replay trims")
	if kind == "null-fallback" {
		e.put(ctx, "v3")
	}
	return e, d1, inst
}

// isActor reports whether ctx is a's.
func isActor(ctx context.Context, a *advActor) bool {
	x, _ := ctx.Value(advActorKey{}).(*advActor)
	return x == a
}

// residue is what the relist left of its pairs' first writes, and what a
// later delete of the version by its id then leaves of the record.
func (e *advEnv) residue(ctx context.Context, inst string) (hp int, rec, tomb string) {
	hp, rec = e.headPending(), e.record(inst)
	if strings.Contains(rec, "pending-tags=") && !strings.Contains(rec, "pending-tags=0") {
		derr := e.delByID(ctx, inst)
		e.rest(ctx)
		tomb = "then-a-delete-by-id=" + advAck(derr) + "," + e.record(inst) + "," + e.refused(inst)
	}
	return hp, rec, tomb
}

var _ = Describe("V21ADV K: the backstop, the late clock, and the pairs in order", func() {
	linkOp := gCalls("bucket_link_olh")

	// K1: no other writer; the backstop passes with the relist parked before
	// each of its ops, its cap an hour away. What the relist leaves there.
	It("K1: the backstop passing before each op of an uncontended relist", func(ctx SpecContext) {
		for _, kind := range append(advCapKinds[:len(advCapKinds):len(advCapKinds)], "null-demoted") {
			counts := map[string]int{}
			var pendAttr, pendTag, tomb []string
			n := 0
			for i := 0; ; i++ {
				e, d1, inst := limitEnv(ctx, kind, time.Hour, advBackstop)
				for k := 0; k < i && !d1.done; k++ {
					e.sc.step(d1)
				}
				if d1.done {
					break
				}
				n++
				at := d1.gate.String()
				time.Sleep(advBackstop + 80*time.Millisecond)
				e.sc.finish(d1)
				atEnd := e.refused(inst)
				get := e.rest(ctx)
				after, ls := e.refused(inst), e.listings(ctx)
				hp, rec, tb := e.residue(ctx, inst)
				outcome := "listed"
				if after != "listed" {
					outcome = "unlisted-at-the-backstop"
					if after != "STORED-NOT-LISTED" && !strings.Contains(after, "data=true,inst=true,list=false") {
						outcome = after
					}
				}
				counts[outcome]++
				if hp > 0 {
					pendAttr = append(pendAttr, fmt.Sprint(i))
				}
				if tb != "" {
					pendTag = append(pendTag, fmt.Sprint(i))
					if !strings.Contains(tb, "record=none") {
						tomb = append(tomb, fmt.Sprint(i))
					}
				}
				advOut("K1", strings.Join([]string{
					kind, fmt.Sprintf("step=%d", i), "backstop-passed-before=" + at, "D1=" + advAck(d1.err), "at-its-end:" + atEnd,
					"after-a-read:" + after, get, ls, fmt.Sprintf("head-pending-attrs=%d", hp), rec, tb, outcome,
				}, "\t"))
			}
			advOut("K", fmt.Sprintf("K1/%s\ttree=%s\tpositions=%d\t%s\tpending-attr-left-on-the-head-at=%s\tpending-tag-left-on-the-record-at=%s\trecord-left-after-a-delete-by-id-at=%s",
				kind, advTree(), n, advCounts(counts), strings.Join(pendAttr, ","), strings.Join(pendTag, ","), strings.Join(tomb, ",")))
		}
	})

	// K2: no other writer; the call the relist is parked before stalls: it
	// answers only when its context ends, as goceph's asynchronous modes
	// answer a call that never returns, and a write so ended lands at once
	// after the relist has returned, in submission order. Does the relist
	// end at the backstop, and what does it leave?
	It("K2: one stalled call at each op of an uncontended relist", func(ctx SpecContext) {
		for _, kind := range advCapKinds {
			counts := map[string]int{}
			var unended, pendAttr, pendTag, tomb []string
			n := 0
			for i := 0; ; i++ {
				e, d1, inst := limitEnv(ctx, kind, time.Hour, advBackstop)
				e.ac.ordered = true
				for k := 0; k < i && !d1.done; k++ {
					e.sc.step(d1)
				}
				if d1.done {
					break
				}
				n++
				at := d1.gate.String()
				armed := true
				e.ac.stall = func(ctx context.Context, _ *advGate) bool {
					if !armed || !isActor(ctx, d1) {
						return false
					}
					armed = false
					return true
				}
				t0 := time.Now()
				e.sc.finish(d1)
				took := time.Since(t0)
				e.ac.stall = nil
				ended, open := e.ac.stallEnded, e.ac.stallUnended
				e.ac.sc.Store(nil)
				var lerrs []string
				for _, f := range e.ac.late {
					lerrs = append(lerrs, advAck(f()))
				}
				e.settle()
				atEnd := e.refused(inst)
				get := e.rest(ctx)
				after, ls := e.refused(inst), e.listings(ctx)
				hp, rec, tb := e.residue(ctx, inst)
				outcome := "listed"
				if after != "listed" {
					outcome = "unlisted"
					if after != "STORED-NOT-LISTED" && !strings.Contains(after, "data=true,inst=true,list=false") {
						outcome = after
					}
				}
				stall := "stall-ended-by-its-context"
				if open > 0 {
					stall = "STALL-NOT-ENDED"
					unended = append(unended, fmt.Sprintf("%d:%s", i, at))
				}
				counts[stall+":"+outcome]++
				if hp > 0 {
					pendAttr = append(pendAttr, fmt.Sprint(i))
				}
				if tb != "" {
					pendTag = append(pendTag, fmt.Sprint(i))
					if !strings.Contains(tb, "record=none") {
						tomb = append(tomb, fmt.Sprint(i))
					}
				}
				advOut("K2", strings.Join([]string{
					kind, fmt.Sprintf("step=%d", i), "stalled=" + at, fmt.Sprintf("ended=%d,unended=%d", ended, open),
					fmt.Sprintf("delete-took=%dms", took.Milliseconds()), "D1=" + advAck(d1.err),
					fmt.Sprintf("late-writes=%d[%s]", len(lerrs), strings.Join(lerrs, ",")), "at-its-end:" + atEnd,
					"after-a-read:" + after, get, ls, fmt.Sprintf("head-pending-attrs=%d", hp), rec, tb, e.invariants(), outcome,
				}, "\t"))
			}
			advOut("K", fmt.Sprintf("K2/%s\ttree=%s\tpositions=%d\t%s\tstall-not-ended-at=%s\tpending-attr-left-on-the-head-at=%s\tpending-tag-left-on-the-record-at=%s\trecord-left-after-a-delete-by-id-at=%s",
				kind, advTree(), n, advCounts(counts), strings.Join(unended, ";"), strings.Join(pendAttr, ","), strings.Join(pendTag, ","), strings.Join(tomb, ",")))
		}
	})

	// K4: the relist's first attempt takes longer than the cap before its
	// link, with no contention; then a writer's link lands ahead of each of
	// the relist's links, 20 ms of wall time apart. The cap's clock starts
	// at the first lost link, so the relist should go on for about the cap
	// from there, or end at the backstop if that comes first.
	It("K4: a slow first attempt, then contention", func(ctx SpecContext) {
		type limits struct {
			name          string
			relCap, bstop time.Duration
			slow          time.Duration
		}
		for _, l := range []limits{
			{"cap-400ms,backstop-default,first-attempt-600ms", 400 * time.Millisecond, 0, 600 * time.Millisecond},
			{"cap-1h,backstop-1s,first-attempt-600ms", time.Hour, time.Second, 600 * time.Millisecond},
			{"cap-400ms,backstop-1s,first-attempt-800ms", 400 * time.Millisecond, time.Second, 800 * time.Millisecond},
		} {
			for _, kind := range []string{"v2-current", "null"} {
				e, d1, inst := limitEnv(ctx, kind, l.relCap, l.bstop)
				t0 := time.Now()
				Expect(e.sc.until(d1, linkOp)).To(BeTrue())
				time.Sleep(l.slow)
				links, lost := 0, 0
				var firstLoss time.Time
				for e.sc.until(d1, linkOp) {
					links++
					if lost < 300 {
						lost++
						if lost == 1 {
							firstLoss = time.Now()
						}
						e.put(ctx, fmt.Sprintf("w%d", lost))
						time.Sleep(20 * time.Millisecond)
					}
					e.sc.step(d1)
				}
				e.sc.finish(d1)
				end := time.Now()
				before := e.refused(inst)
				get := e.rest(ctx)
				advOut("K", fmt.Sprintf("K4/%s/%s\ttree=%s\tD1=%s\trelist-links-sent=%d,lost=%d\tfrom-start=%dms\tfrom-first-loss=%dms\t%s:%s\tafter-a-read:%s\t%s",
					l.name, kind, advTree(), advAck(d1.err), links, lost, end.Sub(t0).Milliseconds(), end.Sub(firstLoss).Milliseconds(),
					advInst(inst), before, e.refused(inst), get))
			}
		}
	})
})

const advHasBackstop = true

func advSetBackstop(s *driver.Store, d time.Duration) { driver.SetRelistBackstopForTest(s, d) }
