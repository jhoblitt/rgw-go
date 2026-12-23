package driver_test

// V25 adversarial harness: a link of the version at each op of a replay's
// removal through the CompleteMultipartUpload retry's link (P3, P1's sweep
// with an rgw-go linker), and random schedules of a refused delete whose
// reader's removal stops at a random op, a gateway that stops, followed by
// lifecycle's relist of unlisted versions once the records settle (Q1).
// Copied beside the driver's specs by hack/olhsched/run.sh, which its README
// documents.

import (
	"context"
	"fmt"
	"math/rand/v2"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// v25Dangles reports whether a line shows a list entry naming nothing or an
// OLH naming a missing version.
func v25Dangles(s string) bool {
	return strings.Contains(s, "LISTED-NOT-STORED") || strings.Contains(s, "OLH-NAMES-MISSING")
}

var _ = Describe("V25ADV", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		// P3: P1 with the retry's link as L, at a new epoch, at each op of
		// another replay's removal of v2 whose log entry is the delete's.
		It(fmt.Sprintf("P3 on %s", rel), func(ctx SpecContext) {
			for _, cur := range []bool{true, false} {
				dangling, after := 0, 0
				for k := 0; k < 200; k++ {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					if !cur {
						e.put(ctx, "v3")
					}
					Expect(e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true})).To(Succeed())
					e.settle()
					r := e.sc.spawn("R", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
					Expect(e.sc.past(r, gCalls("bucket_read_olh_log"))).To(BeTrue())
					prepared := false
					for range k {
						if r.done {
							break
						}
						if gCalls("bucket_prepare_op")(r.gate) {
							prepared = true
						}
						e.sc.step(r)
					}
					at := "R-done"
					if !r.done {
						at = r.gate.String()
					}
					l := e.sc.spawn("L", func(ctx context.Context) error { return e.s.V25RetryLinkForTest(ctx, e.rec, e.v("v2")) })
					// L runs while R waits, and R goes on at each of L's
					// backoffs, as a live removal goes on during a wait.
					for !l.done {
						if l.gate != nil && l.gate.kind == "sleep" && !r.done {
							e.sc.step(r)
						}
						e.sc.step(l)
					}
					e.sc.finish(r)
					get := e.rest(ctx)
					inv := e.invariants()
					line := fmt.Sprintf("P3\t%s\tv2-current=%t\tk=%d\tR-parked-before=%s\tafter-prepare=%t\tR=%s,L=%s\tv2:%s\t%s\t%s",
						rel, cur, k, at, prepared, advAck(r.err), advAck(l.err), e.classify("v2"), inv, get)
					advOut("V25P", line)
					if v25Dangles(inv) {
						dangling++
						if prepared {
							after++
						}
					}
					if at == "R-done" {
						break
					}
				}
				advOut("V25P", fmt.Sprintf("P3-total\t%s\tv2-current=%t\ttree=%s\tdangling=%d\tafter-prepare=%d", rel, cur, advTree(), dangling, after))
			}
		})
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		// B6r: B6 with the retry's link: a plain delete's replay is about to
		// remove v2's head when the retry links v2, and runs while the link
		// waits.
		It(fmt.Sprintf("B6r on %s", rel), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d := e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
			Expect(e.sc.until(d, gRemoves(instanceHeadOID(e.v("v2"))))).To(BeTrue(), "D's replay is about to remove the head")
			l := e.sc.spawn("LINK", func(ctx context.Context) error { return e.s.V25RetryLinkForTest(ctx, e.rec, e.v("v2")) })
			for !l.done {
				if l.gate != nil && l.gate.kind == "sleep" && !d.done {
					e.sc.step(d)
				}
				e.sc.step(l)
			}
			e.sc.finish(d)
			get := e.rest(ctx)
			advOut("V25B", fmt.Sprintf("B6r@%s\ttree=%s\tD=%s,LINK=%s\tv2:%s\t%s\t%s\tnext-PUT=%s", rel, advTree(), advAck(d.err), advAck(l.err), e.classify("v2"), e.invariants(), get, e.probePut(ctx)))
		})

		// Q2: a refused guarded delete of v2 whose own replay trims its
		// removal while a reader's replay that read it is removing v2; the
		// reader stops for good at each of its ops after the trim, a gateway
		// that dies, and the delete's relist runs. Lifecycle's relist of
		// unlisted versions then runs past the record's settle age.
		It(fmt.Sprintf("Q2 on %s", rel), func(ctx SpecContext) {
			dangling, kept := 0, 0
			for k := 0; k < 40; k++ {
				e := newAdvEnv(ctx, rel)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				d := e.sc.spawn("D", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				Expect(e.sc.past(d, gCalls("bucket_unlink_instance"))).To(BeTrue())
				e.sc.finish(aw)
				r := e.sc.spawn("R", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
				Expect(e.sc.past(r, gCalls("bucket_read_olh_log"))).To(BeTrue(), "R reads the log with D's removal")
				Expect(e.sc.past(d, gCalls("bucket_trim_olh_log"))).To(BeTrue(), "D's refused replay trims")
				for range k {
					if r.done {
						break
					}
					e.sc.step(r)
				}
				at := "R-done"
				if !r.done {
					at = r.gate.String()
				}
				e.sc.finish(d)
				get := e.rest(ctx)
				inv := e.invariants()
				class := e.classify("v2")
				e.clock.Add(int64(driver.UnlistedSettle) + 1)
				n, lerr := e.s.RelistUnlistedForTest(ctx, e.rec)
				e.settle()
				inv2 := e.invariants()
				if v25Dangles(inv) || v25Dangles(inv2) {
					dangling++
				}
				if d.err == nil && e.ver("v2").head {
					kept++
				}
				advOut("V25Q2", fmt.Sprintf("Q2\t%s\tk=%d\tR-stopped-before=%s\tD=%s\tv2:%s\t%s\t%s\t%s\tconsumer=%d,%v\tafter:v2:%s\t%s",
					rel, k, at, advAck(d.err), class, e.record("v2"), inv, get, n, lerr, e.classify("v2"), inv2))
				e.release()
				if at == "R-done" {
					break
				}
			}
			advOut("V25Q2", fmt.Sprintf("Q2-total\t%s\ttree=%s\tdangling=%d\tacked-delete-kept=%d", rel, advTree(), dangling, kept))
		})
	}

	// Q1: a refused guarded delete of v2 (an attr write between its unlink
	// and its replay), a reader whose replays may remove v2, and a writer;
	// the reader's gateway stops at a random op, its pending ops left. Once
	// the rest has run, lifecycle's relist of unlisted versions runs past
	// the record's settle age.
	It("Q1", func(ctx SpecContext) {
		n, dangling, danglingAfter, acked, unlistedAfter := 0, 0, 0, 0, 0
		var seeds []string
		for seed := range v22Seeds() {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d := e.sc.spawn("D", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			r := e.sc.spawn("R", func(ctx context.Context) error {
				for range 6 {
					_, _ = e.s.StatObject(ctx, e.rec, e.v(""))
				}
				return nil
			})
			rng := rand.New(rand.NewPCG(seed, 2510))
			stopAt := rng.IntN(80)
			stopped := false
			for {
				var live []*advActor
				for _, a := range e.sc.actors {
					if !a.done && !(a == r && stopped) {
						live = append(live, a)
					}
				}
				if len(live) == 0 {
					break
				}
				a := live[rng.IntN(len(live))]
				if a == r && r.n >= stopAt {
					stopped = true
					continue
				}
				e.sc.step(a)
			}
			get := e.rest(ctx)
			inv := e.invariants()
			v2 := e.ver("v2")
			before := fmt.Sprintf("D=%s\tR-stopped=%t\tv2[head=%t,inst=%t,list=%t]\t%s\t%s\t%s", advAck(d.err), stopped && !r.done, v2.head, v2.inst, v2.list, e.record("v2"), inv, get)
			e.clock.Add(int64(driver.UnlistedSettle) + 1)
			listedN, lerr := e.s.RelistUnlistedForTest(ctx, e.rec)
			e.settle()
			inv2 := e.invariants()
			v2 = e.ver("v2")
			verdicts := []string{}
			if v25Dangles(inv) {
				dangling++
				verdicts = append(verdicts, "DANGLE")
			}
			if v25Dangles(inv2) {
				danglingAfter++
				verdicts = append(verdicts, "DANGLE-AFTER-CONSUMER")
			}
			if d.err == nil && v2.head {
				acked++
				verdicts = append(verdicts, "ACKED-DELETE-KEPT")
			}
			if v2.head && !v2.list {
				unlistedAfter++
				verdicts = append(verdicts, "STORED-UNLISTED-AFTER-CONSUMER")
			}
			if len(verdicts) > 0 {
				seeds = append(seeds, strconv.FormatUint(seed, 10))
			}
			n++
			advOut("V25Q", fmt.Sprintf("Q1\tseed=%d\tstopAt=%d\t%s\tconsumer=%d,%v\tafter:v2[head=%t,inst=%t,list=%t]\t%s\t%s",
				seed, stopAt, before, listedN, lerr, v2.head, v2.inst, v2.list, inv2, strings.Join(verdicts, ",")))
			e.release()
		}
		advOut("V25Q", fmt.Sprintf("Q1-total\ttree=%s\tseeds=%d\tdangling=%d\tdangling-after-consumer=%d\tacked-delete-kept=%d\tstored-unlisted-after-consumer=%d\tat=%s",
			advTree(), n, dangling, danglingAfter, acked, unlistedAfter, strings.Join(seeds, ",")))
	})
})
