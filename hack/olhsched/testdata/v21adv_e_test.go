package driver_test

// V21 adversarial harness, part G, written for re-run 1 against 1531d9e: the
// relist's give-way and its OLH-entry compare, and the guarded delete's lock
// answer. WRITTEN BLIND: the session that wrote this file could run no
// command, so it has never been compiled or run. If it does not build,
// remove this one file; parts A to F do not depend on it. Copied beside the
// driver's specs by hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// putErr is a whole versioned write of a new version, safe to run as an
// actor: the prepare, the head, the awaited completion and the link.
func (e *advEnv) putErr(ctx context.Context, instance string) error {
	v := e.v(instance)
	x := e.s.NewIndexOpForTest(e.rec, v, "go-tag-"+instance)
	x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
	if err := x.Prepare(ctx, rgwcls.OpAdd); err != nil {
		return err
	}
	p, err := e.ac.Pool(ctx, testDataPool, "")
	if err != nil {
		return err
	}
	w := radosclient.NewWriteOp()
	w.WriteFull([]byte("data-" + instance))
	w.SetXattr(meta.AttrIDTag, []byte(versionWriteTag(v)))
	w.SetXattr(meta.AttrETag, []byte("etag-"+instance))
	ver, err := p.Write(ctx, instanceHeadOID(v), w, radosclient.OpFlagNone)
	if err != nil {
		return err
	}
	if err := x.CompleteSync(ctx, rgwcls.EntryVer{Pool: e.c.PoolID(testDataPool), Epoch: ver}, versionMeta(v)); err != nil {
		return err
	}
	e.known = append(e.known, instance)
	return e.s.SetOLHForTest(ctx, e.rec, v, driver.OLHLink{})
}

// nullMarkerListed reports whether k lists a null delete marker.
func (e *advEnv) nullMarkerListed() bool {
	for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
		if en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker != 0 {
			return true
		}
	}
	return false
}

var _ = Describe("V21ADV G: the relist's give-way, its compare, and the lock answer", func() {
	unlinkOp := gCalls("bucket_unlink_instance")
	linkOp := gCalls("bucket_link_olh")
	trimOp := gCalls("bucket_trim_olh_log")

	// The relist gives way to a pending removal on the strength of "that
	// replay removes the version". Here the removal's owner never comes back
	// and the replay that applies it keeps the version for a legal hold.
	It("G1: the second delete dies after its unlink, a legal hold having landed", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			e := newAdvEnv(ctx, rel)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, true) })
			d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, true) })
			hold := e.sc.spawn("HOLD", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", true) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
			Expect(e.sc.until(d2, gInit)).To(BeTrue(), "D2 passed its lock check and its expectRemoval")
			e.sc.finish(hold)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
			Expect(e.sc.past(d2, unlinkOp)).To(BeTrue())
			// D2's gateway dies here: it is never stepped again.
			e.sc.finish(d1)
			get := e.rest(ctx)
			advOut("G", strings.Join([]string{
				"G1@" + rel.String(), "D1=" + advAck(d1.err) + ",D2=DIED-AFTER-UNLINK,HOLD=" + advAck(hold.err),
				"v2:" + e.classify("v2"), e.invariants(), get, fmt.Sprintf("hold-on-head=%t", e.ver("v2").hold),
			}, "\t"))
		}
	})

	// Every link the relist sends meets an OLH entry another writer's link
	// changed since the relist read it: lose is how many of its links lose.
	It("G4: the relist's links lose to another writer's links", func(ctx SpecContext) {
		for _, lose := range []int{1, 3, 5, 6, 100} {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
			e.sc.finish(aw)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue())
			links, lost := 0, 0
			for e.sc.until(d1, linkOp) {
				links++
				if lost < lose {
					lost++
					e.put(ctx, fmt.Sprintf("w%d", lost))
				}
				e.sc.step(d1)
			}
			get := e.rest(ctx)
			advOut("G", strings.Join([]string{
				fmt.Sprintf("G4/writers-links-before-the-relists-link=%d", lose), "D1=" + advAck(d1.err),
				fmt.Sprintf("relist-links-sent=%d,foreign-links=%d", links, lost), "v2:" + e.classify("v2"), e.invariants(), get,
			}, "\t"))
		}
	})

	// A guarded delete whose removal a later link dropped, the version then
	// under a legal hold: with deleteUnderLock's retries it must end LOCKED.
	It("G6: a kept version under a legal hold answers the delete AccessDenied", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			e := newAdvEnv(ctx, rel)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d := e.sc.spawn("Dg", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, true) })
			Expect(e.sc.past(d, unlinkOp)).To(BeTrue())
			hold := e.sc.spawn("HOLD", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", true) })
			e.sc.finish(hold)
			Expect(e.s.SetOLHForTest(ctx, e.rec, e.v("v2"), driver.OLHLink{KeepVersion: true, SkipUpdate: true})).To(Succeed())
			e.sc.finish(d)
			get := e.rest(ctx)
			advOut("G", strings.Join([]string{"G6@" + rel.String(), "Dg=" + advAck(d.err) + ",HOLD=" + advAck(hold.err), "v2:" + e.classify("v2"), e.invariants(), get}, "\t"))
		}
	})

	// The suspended bucket's delete without a version replaces the null
	// version with the null delete marker (writeDeleteMarker), which fix
	// round 1's keptUnderLock does not cover.
	It("G7: two null-marker deletes and a legal hold on the null version, random", func(ctx SpecContext) {
		seeds := advSeeds()
		tally := map[string]int{}
		for seed := range seeds {
			e := nullCurrent(ctx, denc.Squid)
			a := e.sc.spawn("Da", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 3, true) })
			b := e.sc.spawn("Db", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 3, true) })
			// The hold is refused for a head that holds no null data, as the
			// request's read of the null version would refuse it: without
			// this a hold "lands" on the bare OLH head a finished delete left.
			h := e.sc.spawn("HOLD", func(ctx context.Context) error {
				st, err := e.head(ctx, "")
				if err != nil {
					return err
				}
				if _, ok := st.Attrs[meta.AttrETag]; !st.Exists || !ok {
					return op.ErrNoSuchKey
				}
				set := map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}
				if err := e.s.SetObjectAttrs(ctx, st, set, nil); err != nil {
					return err
				}
				e.settle()
				return nil
			})
			e.sc.random(rand.New(rand.NewPCG(seed, 2028)))
			get := e.rest(ctx)
			class, marker := e.classifyNull(), e.nullMarkerListed()
			verdict := "ok"
			switch {
			case h.err == nil && class != "KEPT":
				verdict = "HELD-DATA-NOT-KEPT"
			case (a.err == nil || b.err == nil) && h.err == nil && class == "KEPT":
				verdict = "DELETE-OK-WHILE-KEPT-UNDER-HOLD"
			}
			tally[strings.Join([]string{verdict, "Da=" + advAck(a.err) + ",Db=" + advAck(b.err) + ",HOLD=" + advAck(h.err), "null:" + class, fmt.Sprintf("marker-listed=%t", marker), get}, "\t")]++
		}
		for _, k := range slices.Sorted(maps.Keys(tally)) {
			advOut("G", fmt.Sprintf("G7\t%s\truns=%d", k, tally[k]))
		}
	})

	// A refused delete's relist on a key other writers keep writing.
	It("G8: a refused delete's relist among writers of the key, random", func(ctx SpecContext) {
		seeds := advSeeds()
		for _, writers := range []int{1, 3} {
			// run is one schedule; with trace it records each op in G8T.
			run := func(seed uint64, trace bool) string {
				e := newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				if trace {
					advOut("G8T", fmt.Sprintf("=== G8 writers=%d seed=%d tree=%s", writers, seed, advTree()))
					e.sc.onStep = func(a *advActor, ran *advGate) {
						v := e.ver("v2")
						advOut("G8T", fmt.Sprintf("%s\t%s\tlog=%s\tv2[head=%t inst=%t list=%t]", a.name, ran, e.logString(), v.head, v.inst, v.list))
					}
				}
				lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				for i := range writers {
					e.sc.spawn(fmt.Sprintf("W%d", i), func(ctx context.Context) error {
						for n := range 6 {
							if err := e.putErr(ctx, fmt.Sprintf("w%d-%d", i, n)); err != nil {
								return err
							}
						}
						return nil
					})
				}
				e.sc.random(rand.New(rand.NewPCG(seed, 2029)))
				e.rest(ctx)
				v := e.ver("v2")
				state := e.classify("v2")
				if v.head && v.inst && !v.list {
					state = "STORED-NOT-LISTED"
				}
				out := strings.Join([]string{"LC=" + advAck(lc.err) + ",AW=" + advAck(aw.err), "v2:" + state}, "\t")
				if trace {
					advOut("G8T", "--- "+out)
				}
				return out
			}
			tally := map[string]int{}
			first := map[string]uint64{}
			traced := map[string]bool{}
			for seed := range seeds {
				out := run(seed, false)
				if _, ok := first[out]; !ok {
					first[out] = seed
				}
				tally[out]++
				kind := ""
				switch {
				case strings.Contains(out, "STORED-NOT-LISTED"):
					kind = "unlisted"
				case strings.Contains(out, "BROKEN"):
					kind = "broken"
				}
				if kind != "" && !traced[kind] {
					traced[kind] = true
					run(seed, true)
				}
			}
			for _, k := range slices.Sorted(maps.Keys(tally)) {
				advOut("G", fmt.Sprintf("G8/writers=%d\t%s\truns=%d\tfirst-seed=%d", writers, k, tally[k], first[k]))
			}
		}
	})
})

var _ = op.DeleteParams{}
