package driver_test

// V22 adversarial harness: a link of the version at each op of a replay's
// removal (attack 2), a removal starved by changes of its instance entry
// (attack 5), and the dangling schedules of the random families with every
// seed named (attack 3). Copied beside the driver's specs by
// hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

func v22Seeds() uint64 {
	if n, err := strconv.ParseUint(os.Getenv("V22ADV_SEEDS"), 10, 64); err == nil {
		return n
	}
	return 2000
}

// instEpoch is the versioned_epoch of version x's instance entry.
func (e *advEnv) instEpoch(x string) uint64 {
	en, ok := e.c.InstanceEntry(rookIndexPool, "", e.shard, rgwcls.ObjKey{Name: "k", Instance: x})
	if !ok {
		return 0
	}
	return en.VersionedEpoch
}

var _ = Describe("V22ADV P: a link of the version at each op of a replay's removal", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("P1 on %s", rel), func(ctx SpecContext) {
			for _, cur := range []bool{true, false} {
				for _, kind := range []string{"new-epoch", "old-epoch"} {
					for k := 0; k < 200; k++ {
						e := newAdvEnv(ctx, rel)
						e.put(ctx, "v1")
						e.put(ctx, "v2")
						if !cur {
							e.put(ctx, "v3")
						}
						own := e.instEpoch("v2")
						Expect(e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true})).To(Succeed())
						e.settle()
						r := e.sc.spawn("R", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
						Expect(e.sc.past(r, gCalls("bucket_read_olh_log"))).To(BeTrue())
						var path []string
						for range k {
							if r.done {
								break
							}
							path = append(path, r.gate.String())
							e.sc.step(r)
						}
						at := "R-done"
						if !r.done {
							at = r.gate.String()
						}
						l := e.sc.spawn("L", func(ctx context.Context) error {
							p := driver.OLHLink{KeepVersion: true, SkipUpdate: true}
							if kind == "old-epoch" {
								p.Epoch = own
							}
							return e.s.SetOLHForTest(ctx, e.rec, e.v("v2"), p)
						})
						e.sc.finish(l)
						e.sc.finish(r)
						get := e.rest(ctx)
						advOut("P", fmt.Sprintf("P1\t%s\tv2-current=%t\t%s\tk=%d\tR-parked-before=%s\tR=%s,L=%s\tv2:%s\t%s\t%s",
							rel, cur, kind, k, at, advAck(r.err), advAck(l.err), e.classify("v2"), e.invariants(), get))
						if at == "R-done" {
							break
						}
					}
				}
			}
		})

		// The delete's own replay meets a change of the version's instance
		// entry between each of its reads of that entry and its prepare.
		It(fmt.Sprintf("P2 on %s", rel), func(ctx SpecContext) {
			for _, every := range []int{1, 2} {
				e := newAdvEnv(ctx, rel)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				d := e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
				Expect(e.sc.past(d, gCalls("bucket_unlink_instance"))).To(BeTrue())
				changes, prepares := 0, 0
				for !d.done {
					if !e.sc.until(d, gCalls("bucket_prepare_op")) {
						break
					}
					prepares++
					if prepares%every == 0 {
						aw := e.sc.spawn(fmt.Sprintf("AW%d", prepares), func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
						e.sc.finish(aw)
						changes++
					}
					e.sc.step(d)
				}
				readable := "head-gone"
				if st, herr := e.head(ctx, "v2"); herr == nil && st.Exists {
					readable = "v2-head-READABLE"
				}
				before := e.state("v2") + "\tlog=" + e.logString()
				get := e.rest(ctx)
				advOut("P", fmt.Sprintf("P2\t%s\tchange-every=%d\tD=%s\tprepares=%d\tchanges=%d\tafter-D:%s\t%s\tafter-rest:v2:%s\t%s\t%s",
					rel, every, advAck(d.err), prepares, changes, readable, before, e.state("v2"), e.invariants(), get))
			}
		})
	}
})

// v22Family builds one random family's schedule, as part H's specs build it.
func v22Family(ctx context.Context, fam string) (*advEnv, uint64, func() string) {
	var e *advEnv
	switch fam {
	case "H1":
		e = newAdvEnv(ctx, denc.Squid)
		e.put(ctx, "v1")
		e.put(ctx, "v2")
		e.put(ctx, "v3")
		d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
		d3 := e.sc.spawn("D3", func(ctx context.Context) error { return e.guardedDelete(ctx, "v3", 0, false) })
		e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
		e.sc.spawn("AW3", func(ctx context.Context) error { return e.attrWrite(ctx, "v3", false) })
		return e, 2030, func() string {
			return "D2=" + advAck(d2.err) + ",D3=" + advAck(d3.err) + "\tv2:" + e.state("v2") + "\tv3:" + e.state("v3")
		}
	case "H4":
		e = newAdvEnv(ctx, denc.Squid)
		e.put(ctx, "v1")
		e.put(ctx, "v2")
		lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
		aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
		for i := range 2 {
			e.sc.spawn(fmt.Sprintf("R%d", i), func(ctx context.Context) error {
				for range 6 {
					_, _ = e.s.StatObject(ctx, e.rec, e.v(""))
				}
				return nil
			})
		}
		return e, 2032, func() string {
			return "LC=" + advAck(lc.err) + ",AW=" + advAck(aw.err) + "\tv2:" + e.state("v2")
		}
	case "H5":
		e = newAdvEnv(ctx, denc.Squid)
		e.put(ctx, "v1")
		e.put(ctx, "v2")
		lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
		e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
		d := e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
		for i := range 2 {
			e.sc.spawn(fmt.Sprintf("W%d", i), func(ctx context.Context) error {
				for n := range 6 {
					if err := e.putErr(ctx, fmt.Sprintf("w%d-%d", i, n)); err != nil {
						return err
					}
				}
				return nil
			})
		}
		return e, 2033, func() string {
			return "LC=" + advAck(lc.err) + ",D=" + advAck(d.err) + "\tv2:" + e.state("v2")
		}
	case "T1", "T4", "T5":
		e = newAdvEnv(ctx, denc.Squid)
		e.put(ctx, "v1")
		e.put(ctx, "v2")
		t := e.sc.spawn("T", func(ctx context.Context) error { return e.s.V22TransitionForTest(ctx, e.rec, e.v("v2")) })
		var d, lc *advActor
		if fam == "T1" || fam == "T5" {
			d = e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
		}
		if fam == "T4" || fam == "T5" {
			lc = e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
		}
		for i := range 2 {
			e.sc.spawn(fmt.Sprintf("R%d", i), func(ctx context.Context) error {
				for range 6 {
					_, _ = e.s.StatObject(ctx, e.rec, e.v(""))
				}
				return nil
			})
		}
		return e, 2050, func() string {
			st := e.state("v2")
			verdict := "ok"
			switch {
			case d != nil && d.err == nil && st == "KEPT":
				verdict = "LOST-DELETE(D)"
			case lc != nil && lc.err == nil && st == "KEPT":
				verdict = "LOST-DELETE(LC)"
			}
			acks := "T=" + v22TAck(t.err)
			if d != nil {
				acks += ",D=" + advAck(d.err)
			}
			if lc != nil {
				acks += ",LC=" + advAck(lc.err)
			}
			return verdict + "\t" + acks + "\tv2:" + st
		}
	case "H10":
		e = v22OlderNull(ctx, 1)
		d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
		e.sc.spawn("AWn", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
		d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v1", 0, false) })
		e.sc.spawn("AW1", func(ctx context.Context) error { return e.attrWrite(ctx, "v1", false) })
		return e, 2040, func() string {
			return "D1=" + advAck(d1.err) + ",D2=" + advAck(d2.err) + "\tv1:" + e.state("v1") + "\tnull:" + e.classifyNull()
		}
	}
	Fail("no family " + fam)
	return nil, 0, nil
}

// v22OlderNull is part H's olderNull.
func v22OlderNull(ctx context.Context, n int) *advEnv {
	e := newAdvEnv(ctx, denc.Squid)
	e.write(ctx, "")
	e.known = slices.DeleteFunc(e.known, func(x string) bool { return x == "" })
	for i := range n {
		e.put(ctx, fmt.Sprintf("v%d", i+1))
	}
	e.rec.Info.Flags |= meta.BucketVersionsSuspended
	return e
}

func v22TAck(err error) string {
	if errors.Is(err, driver.ErrV22KeepCurrent) {
		return "KEEPCURRENT-" + advAck(err)
	}
	return advAck(err)
}

func v22Dangles(s string) bool {
	if strings.Contains(s, "LOST-DELETE") {
		return true
	}
	return strings.Contains(s, "list=true") && (strings.Contains(s, "head=false,inst=false") || strings.Contains(s, "data=false,inst=false")) ||
		strings.Contains(s, "OLH-NAMES-MISSING") || strings.Contains(s, "LISTED-NOT-STORED")
}

var _ = Describe("V22ADV S: the random families' dangling schedules, every seed named", func() {
	It("S1: H1, H4, H5, H10", func(ctx SpecContext) {
		fams := strings.Split(os.Getenv("V22ADV_FAMS"), ",")
		if os.Getenv("V22ADV_FAMS") == "" {
			fams = []string{"H4", "H10", "H1", "H5"}
		}
		for _, fam := range fams {
			n := 0
			var seeds []string
			for seed := range v22Seeds() {
				e, stream, out := v22Family(ctx, fam)
				e.sc.random(rand.New(rand.NewPCG(seed, stream)))
				get := e.rest(ctx)
				line := out() + "\t" + e.invariants() + "\t" + get
				if v22Dangles(line) {
					n++
					seeds = append(seeds, strconv.FormatUint(seed, 10))
					advOut("S", fmt.Sprintf("S1\t%s\tseed=%d\t%s", fam, seed, line))
				}
			}
			advOut("S", fmt.Sprintf("S1-total\t%s\tseeds=%d\tdangling=%d\tat=%s", fam, v22Seeds(), n, strings.Join(seeds, ",")))
		}
	})

	It("ST: traces the schedules V22ADV_TRACE names", func(ctx SpecContext) {
		spec := os.Getenv("V22ADV_TRACE")
		if spec == "" {
			Skip("V22ADV_TRACE=<fam>:<seed>[,...]")
		}
		for _, one := range strings.Split(spec, ",") {
			parts := strings.Split(one, ":")
			seed, err := strconv.ParseUint(parts[1], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			e, stream, out := v22Family(ctx, parts[0])
			watch := []string{"v2"}
			switch parts[0] {
			case "H1":
				watch = []string{"v2", "v3"}
			case "H10":
				watch = []string{"v1"}
			}
			advOut("ST", fmt.Sprintf("=== %s seed=%d tree=%s", parts[0], seed, advTree()))
			e.sc.onStep = func(a *advActor, ran *advGate) {
				var st []string
				for _, x := range watch {
					v := e.ver(x)
					st = append(st, fmt.Sprintf("%s[head=%t inst=%t list=%t]", x, v.head, v.inst, v.list))
				}
				if parts[0] == "H10" {
					st = append(st, e.nullLine())
				}
				target, removed, how := e.olh()
				advOut("ST", fmt.Sprintf("%s\t%s\tlog=%s\t%s\tolh=%s:%s,removed=%t", a.name, ran, e.logString(), strings.Join(st, " "), how, advInst(target), removed))
			}
			e.sc.random(rand.New(rand.NewPCG(seed, stream)))
			get := e.rest(ctx)
			advOut("ST", fmt.Sprintf("--- %s\t%s\t%s", out(), e.invariants(), get))
		}
	})
})
