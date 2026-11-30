package driver_test

// V23 harness additions: two and three refused deletes of one key among
// writers. Copied beside the driver's specs by hack/olhsched/run.sh, which
// its README documents.

import (
	"context"
	"fmt"
	"math/rand/v2"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/denc"
)

var _ = Describe("V23ADV: refused deletes of one key and which version is current", func() {
	// H12w: H12 with two writers of two versions each. Every writer's
	// version is newer than v3, so with both deletes refused and both
	// versions kept, the current version is a writer's when one is stored,
	// and v3 otherwise; v2 or v1 current is the older version current.
	It("H12w: two refused deletes of one key among writers", func(ctx SpecContext) {
		seeds := advSeeds()
		tally, first := map[string]int{}, map[string]uint64{}
		for seed := range seeds {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			e.put(ctx, "v3")
			d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			d3 := e.sc.spawn("D3", func(ctx context.Context) error { return e.guardedDelete(ctx, "v3", 0, false) })
			e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			e.sc.spawn("AW3", func(ctx context.Context) error { return e.attrWrite(ctx, "v3", false) })
			var ws []string
			for i := range 2 {
				for n := range 2 {
					ws = append(ws, fmt.Sprintf("w%d-%d", i, n))
				}
				e.sc.spawn(fmt.Sprintf("W%d", i), func(ctx context.Context) error {
					for n := range 2 {
						if err := e.putErr(ctx, fmt.Sprintf("w%d-%d", i, n)); err != nil {
							return err
						}
					}
					return nil
				})
			}
			e.sc.random(rand.New(rand.NewPCG(seed, 2050)))
			get := e.rest(ctx)
			v2, v3 := e.state("v2"), e.state("v3")
			writerStored := false
			for _, w := range ws {
				if e.ver(w).head && e.ver(w).list {
					writerStored = true
				}
			}
			verdict := "other"
			if d2.err != nil && d3.err != nil && v2 == "KEPT" && v3 == "KEPT" {
				switch {
				case get == "GET=v2" || get == "GET=v1":
					verdict = "BOTH-REFUSED-OLDER-CURRENT," + get
				case get == "GET=v3" && writerStored:
					verdict = "BOTH-REFUSED-V3-OVER-A-WRITER," + get
				case get == "GET=v3":
					verdict = "both-refused,GET=v3"
				default:
					verdict = "both-refused,GET=writer"
				}
			}
			k := verdict + "\t" + e.invariants()
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("V23", "H12w", tally, first)
	})

	// H14: three refused deletes of one key, v2, v3 and v4 over v1.
	It("H14: three refused deletes of one key", func(ctx SpecContext) {
		seeds := advSeeds()
		tally, first := map[string]int{}, map[string]uint64{}
		for seed := range seeds {
			e := newAdvEnv(ctx, denc.Squid)
			for _, v := range []string{"v1", "v2", "v3", "v4"} {
				e.put(ctx, v)
			}
			var ds []*advActor
			for _, v := range []string{"v2", "v3", "v4"} {
				ds = append(ds, e.sc.spawn("D-"+v, func(ctx context.Context) error { return e.guardedDelete(ctx, v, 0, false) }))
				e.sc.spawn("AW-"+v, func(ctx context.Context) error { return e.attrWrite(ctx, v, false) })
			}
			e.sc.random(rand.New(rand.NewPCG(seed, 2051)))
			get := e.rest(ctx)
			all := true
			for i, v := range []string{"v2", "v3", "v4"} {
				if ds[i].err == nil || e.state(v) != "KEPT" {
					all = false
				}
			}
			verdict := "other," + get
			if all {
				verdict = "all-refused-and-kept," + get
				if get != "GET=v4" {
					verdict = "ALL-REFUSED-OLDER-CURRENT," + get
				}
			}
			k := verdict + "\t" + e.invariants()
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("V23", "H14", tally, first)
	})
})
