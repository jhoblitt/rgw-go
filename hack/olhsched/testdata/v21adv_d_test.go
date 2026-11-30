package driver_test

// V21 adversarial harness, part F: step sweeps that measure the relist
// race's window, the null version, concurrent replays of a paged log, and a
// tracer for one random schedule. Copied beside the driver's specs by
// hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// classifyNull is classify for the null version, whose data is the OLH
// head's.
func (e *advEnv) classifyNull() string {
	o := e.c.Object(testDataPool, "", e.olhOID)
	data := false
	if o != nil {
		_, data = o.Xattrs[meta.AttrETag]
	}
	_, inst := e.c.InstanceEntry(rookIndexPool, "", e.shard, rgwcls.ObjKey{Name: "k"})
	listed := false
	for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
		if en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker == 0 {
			listed = true
		}
	}
	target, removed, st := e.olh()
	named := st == "ok" && !removed && target == ""
	switch {
	case data && listed:
		return "KEPT"
	case !data && !listed && !named:
		return "GONE"
	}
	return fmt.Sprintf("BROKEN[data=%t,inst=%t,list=%t,olh-names-it=%t]", data, inst, listed, named)
}

// nullCurrent is k with version v1 and, written after it on the suspended
// bucket, the null version, current.
func nullCurrent(ctx context.Context, rel denc.Release) *advEnv {
	GinkgoHelper()
	e := newAdvEnv(ctx, rel)
	e.put(ctx, "v1")
	e.rec.Info.Flags |= meta.BucketVersionsSuspended
	e.ac.sc.Store(nil)
	attrs := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	_, err := e.s.PutObject(ctx, e.rec, e.v(""), strings.NewReader("null-body"), op.PutParams{Attrs: attrs, Size: int64(len("null-body")), Tag: "nulltag-1"})
	Expect(err).NotTo(HaveOccurred())
	e.settle()
	e.ac.sc.Store(e.sc)
	return e
}

var _ = Describe("V21ADV F: sweeps, the null version, and concurrent replays", func() {
	unlinkOp := gCalls("bucket_unlink_instance")
	linkOp := gCalls("bucket_link_olh")
	trimOp := gCalls("bucket_trim_olh_log")

	It("B8: a second delete at each step of a refused delete after its unlink", func(ctx SpecContext) {
		for _, third := range []bool{false, true} {
			for _, kind := range []string{"skip-update", "plain", "plain-replays-last"} {
				counts := map[string]int{}
				var span []string
				n := 0
				for i := 0; ; i++ {
					e := newAdvEnv(ctx, denc.Squid)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					if third {
						e.put(ctx, "v3")
					}
					d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
					aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
					Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
					e.sc.finish(aw)
					for j := 0; j < i && !d1.done; j++ {
						e.sc.step(d1)
					}
					if d1.done {
						break
					}
					n++
					at := d1.gate.String()
					d2 := e.sc.spawn("D2", func(ctx context.Context) error {
						return e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: kind == "skip-update"})
					})
					if kind == "plain-replays-last" {
						e.sc.past(d2, unlinkOp)
						e.sc.finish(d1, d2)
					} else {
						e.sc.finish(d2, d1)
					}
					get := e.rest(ctx)
					class, inv := e.classify("v2"), e.invariants()
					outcome := "delete-honoured"
					switch {
					case d2.err == nil && class == "KEPT":
						outcome = "LOST-DELETE"
					case class != "GONE" || inv != "-":
						outcome = "BROKEN-STATE"
					case d2.err != nil:
						outcome = "second-delete-refused(" + advAck(d2.err) + ")"
					}
					counts[outcome]++
					if outcome == "LOST-DELETE" || outcome == "BROKEN-STATE" {
						span = append(span, fmt.Sprintf("%d", i))
					}
					advOut("B8", strings.Join([]string{
						fmt.Sprintf("v2-%s", map[bool]string{false: "current", true: "noncurrent"}[third]), kind, fmt.Sprintf("step=%d", i), "D1-parked-before=" + at,
						"D1=" + advAck(d1.err) + ",D2=" + advAck(d2.err), "v2:" + class, inv, get, e.probePut(ctx), outcome,
					}, "\t"))
				}
				var cs []string
				for _, k := range slices.Sorted(maps.Keys(counts)) {
					cs = append(cs, fmt.Sprintf("%s=%d", k, counts[k]))
				}
				advOut("B8-summary", fmt.Sprintf("tree=%s\tv2-%s\t%s\tsteps=%d\t%s\tfaulty-steps=%s", advTree(),
					map[bool]string{false: "current", true: "noncurrent"}[third], kind, n, strings.Join(cs, " "), strings.Join(span, ",")))
			}
		}
	})

	It("B9: the attr write at each step of a guarded delete", func(ctx SpecContext) {
		counts := map[string]int{}
		n := 0
		for i := 0; ; i++ {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			for j := 0; j < i && !d1.done; j++ {
				e.sc.step(d1)
			}
			if d1.done {
				break
			}
			n++
			at := d1.gate.String()
			unlinked := slices.ContainsFunc(e.c.WritesTo(rookIndexPool, "", e.shard), func(w fakerados.RecordedWrite) bool { return callsMethod(w.Steps(), "bucket_unlink_instance") })
			e.sc.finish(aw)
			relinked := false
			for !d1.done {
				if linkOp(d1.gate) {
					relinked = true
				}
				e.sc.step(d1)
			}
			get := e.rest(ctx)
			outcome := fmt.Sprintf("D1=%s,AW=%s,v2:%s,relist-linked=%t", advAck(d1.err), advAck(aw.err), e.classify("v2"), relinked)
			counts[outcome]++
			advOut("B9", fmt.Sprintf("step=%d\tD1-parked-before=%s\tunlink-landed=%t\t%s\t%s\t%s", i, at, unlinked, outcome, e.invariants(), get))
		}
		for _, k := range slices.Sorted(maps.Keys(counts)) {
			advOut("B9-summary", fmt.Sprintf("tree=%s\tsteps=%d\t%s\tcount=%d", advTree(), n, k, counts[k]))
		}
	})

	It("B10: the null version: a second delete of it in the relist's gap", func(ctx SpecContext) {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			e := nullCurrent(ctx, rel)
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, meta.NullInstance, 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue(), "D1's unlink of the null version")
			e.sc.finish(aw)
			note := "relist-linked=false"
			var d2 *advActor
			if e.sc.past(d1, trimOp) && e.sc.past(d1, gInit) {
				d2 = e.sc.spawn("D2skip", func(ctx context.Context) error {
					return e.del(ctx, meta.NullInstance, op.DeleteParams{SkipOLHUpdate: true})
				})
				e.sc.finish(d2)
				if e.sc.past(d1, linkOp) {
					note = "relist-linked=true,log=" + e.logString()
				}
			}
			e.sc.finish(d1)
			acks := "D1=" + advAck(d1.err) + ",AW=" + advAck(aw.err)
			if d2 != nil {
				acks += ",D2skip=" + advAck(d2.err)
			}
			get := e.rest(ctx)
			advOut("B10", strings.Join([]string{"B10@" + rel.String(), acks, "null:" + e.classifyNull(), get, note}, "\t"))
		}
	})

	It("C2: random interleavings on the null version", func(ctx SpecContext) {
		seeds := advSeeds()
		tally := map[string]int{}
		counts := map[string]int{}
		for seed := range seeds {
			e := nullCurrent(ctx, denc.Squid)
			lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, meta.NullInstance, 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			d := e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, meta.NullInstance, op.DeleteParams{}) })
			e.sc.random(rand.New(rand.NewPCG(seed, 2027)))
			get := e.rest(ctx)
			class := e.classifyNull()
			acked := lc.err == nil || d.err == nil
			verdict := "ok"
			switch {
			case acked && class == "KEPT":
				verdict = "LOST-DELETE"
			case strings.HasPrefix(class, "BROKEN"):
				verdict = "BROKEN-STATE"
			case !acked && class != "KEPT":
				verdict = "REMOVED-UNACKED"
			}
			counts[verdict]++
			tally[strings.Join([]string{verdict, "LC=" + advAck(lc.err) + ",AW=" + advAck(aw.err) + ",D=" + advAck(d.err), "null:" + class, get}, "\t")]++
		}
		var cs []string
		for _, k := range slices.Sorted(maps.Keys(counts)) {
			cs = append(cs, fmt.Sprintf("%s=%d", k, counts[k]))
		}
		advOut("C-summary", fmt.Sprintf("tree=%s\tF6 null version: lifecycle expiry + attr write + client delete [null current]\truns=%d\t%s", advTree(), seeds, strings.Join(cs, " ")))
		for _, k := range slices.Sorted(maps.Keys(tally)) {
			advOut("C", fmt.Sprintf("F6 null version\t%s\truns=%d", k, tally[k]))
		}
	})

	It("E5: two rgw-go replays of one paged log at once", func(ctx SpecContext) {
		tally := map[string]int{}
		for seed := range uint64(40) {
			e := newAdvEnv(ctx, denc.Squid)
			for _, x := range []string{"va", "vb", "vc"} {
				e.write(ctx, x)
			}
			log := advFiller(2, 2050)
			log[500] = append(log[500], advEntry(500, 0, rgwcls.OLHOpRemoveInstance, "va", false))
			log[1500] = append(log[1500], advEntry(1500, 0, rgwcls.OLHOpLinkOLH, "va", false))
			log[990] = append(log[990], advEntry(990, 0, rgwcls.OLHOpRemoveInstance, "vb", false))
			log[2040] = append(log[2040], advEntry(2040, 0, rgwcls.OLHOpLinkOLH, "vb", false))
			log[1200] = append(log[1200], advEntry(1200, 0, rgwcls.OLHOpRemoveInstance, "vc", false))
			e.advPaged(log, "")
			replay := func(ctx context.Context) error {
				head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
				if err != nil {
					return err
				}
				return e.s.UpdateOLHForTest(ctx, e.rec, head)
			}
			r1, r2 := e.sc.spawn("R1", replay), e.sc.spawn("R2", replay)
			e.sc.random(rand.New(rand.NewPCG(seed, 5)))
			e.ac.sc.Store(nil)
			e.settle()
			left := "log-empty"
			if oe, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k"); ok && len(oe.PendingLog) > 0 {
				left = fmt.Sprintf("log-left=%d", len(oe.PendingLog))
			}
			tally[fmt.Sprintf("R1=%s,R2=%s\tva-kept=%t\tvb-kept=%t\tvc-kept=%t\t%s", advAck(r1.err), advAck(r2.err), e.ver("va").head, e.ver("vb").head, e.ver("vc").head, left)]++
		}
		for _, k := range slices.Sorted(maps.Keys(tally)) {
			advOut("E", fmt.Sprintf("E5\t%s\truns=%d", k, tally[k]))
		}
	})

	It("E6: a page that ends on the unlink of the key's only version, its link on the next page", func(ctx SpecContext) {
		for _, pending := range []bool{true, false} {
			e := newAdvEnv(ctx, denc.Squid)
			e.write(ctx, "va")
			log := advFiller(2, 1000)
			log[1001] = []rgwcls.OLHLogEntry{
				{Epoch: 1001, Op: rgwcls.OLHOpUnlinkOLH, OpTag: "x001001.0", Key: rgwcls.ObjKey{Name: "k"}},
				advEntry(1001, 1, rgwcls.OLHOpRemoveInstance, "va", false),
			}
			link := advEntry(1002, 0, rgwcls.OLHOpLinkOLH, "va", false)
			log[1002] = []rgwcls.OLHLogEntry{link}
			e.advPaged(log, "")
			if pending {
				e.c.Object(testDataPool, "", e.olhOID).Xattrs[meta.AttrOLHPendingPrefix+link.OpTag] = encode(meta.OLHPendingInfo{Time: e.now()})
			}
			head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
			Expect(err).NotTo(HaveOccurred())
			rerr := e.s.UpdateOLHForTest(ctx, e.rec, head)
			e.settle()
			target, _, st := e.olh()
			_, entry := e.c.OLHEntry(rookIndexPool, "", e.shard, "k")
			advOut("E", fmt.Sprintf("E6/link-pending-attr=%t\treplay=%s\tva-head=%t\tva-instance-entry=%t\tolh-head=%s:%s\tolh-entry=%t", pending, advAck(rerr), e.ver("va").head, e.ver("va").inst, st, advInst(target), entry))
		}
	})

	It("T: traces one random schedule", func(ctx SpecContext) {
		spec := os.Getenv("V21ADV_TRACE")
		if spec == "" {
			Skip("V21ADV_TRACE=<family index>:<third>:<seed> names the schedule")
		}
		for _, one := range strings.Split(spec, ",") {
			parts := strings.Split(one, ":")
			Expect(parts).To(HaveLen(3))
			fi := slices.IndexFunc(advFamilies, func(f advFamily) bool { return strings.HasPrefix(f.name, parts[0]+" ") })
			Expect(fi).To(BeNumerically(">=", 0), "a family named %s", parts[0])
			var err error
			third := parts[1] == "true"
			seed, err := strconv.ParseUint(parts[2], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			f := advFamilies[fi]
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			if third {
				e.put(ctx, "v3")
			}
			advOut("T", fmt.Sprintf("=== %s third=%t seed=%d tree=%s", f.name, third, seed, advTree()))
			e.sc.onStep = func(a *advActor, ran *advGate) {
				v := e.ver("v2")
				advOut("T", fmt.Sprintf("%s\t%s\tlog=%s\tv2[head=%t inst=%t list=%t hold=%t]\tthen-parked=%s done=%t", a.name, ran, e.logString(), v.head, v.inst, v.list, v.hold, a.gate, a.done))
			}
			f.actors(e)
			e.sc.random(rand.New(rand.NewPCG(seed, 2026)))
			var acks []string
			for _, a := range e.sc.actors {
				acks = append(acks, a.name+"="+advAck(a.err))
			}
			get := e.rest(ctx)
			advOut("T", fmt.Sprintf("--- %s\tv2:%s\t%s\t%s", strings.Join(acks, ","), e.classify("v2"), e.invariants(), get))
		}
	})
})
