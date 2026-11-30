package driver_test

// V21 adversarial harness, part H, written for re-run 2 against 9c463d2: the
// relist's uncapped retry, the request's end during it, readers, and the
// null delete marker's lock answer. Copied beside the driver's specs by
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
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// state is classify with the stored-and-unlisted case named.
func (e *advEnv) state(x string) string {
	v := e.ver(x)
	if v.head && v.inst && !v.list {
		return "STORED-NOT-LISTED"
	}
	return e.classify(x)
}

// lockWrite writes a lock on version instance, the null version for "": a
// legal hold ON, or a COMPLIANCE retention a day ahead. It is refused for a
// null version whose head holds no data.
func (e *advEnv) lockWrite(ctx context.Context, instance, kind string) error {
	st, err := e.head(ctx, instance)
	if err != nil {
		return err
	}
	if _, ok := st.Attrs[meta.AttrETag]; !st.Exists || !ok {
		return op.ErrNoSuchKey
	}
	set := map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}
	if kind == "compliance" {
		set = map[string][]byte{meta.AttrObjectRetention: objectlock.EncodeRetention(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: e.now().Add(24 * time.Hour)})}
	}
	if err := e.s.SetObjectAttrs(ctx, st, set, nil); err != nil {
		return err
	}
	e.settle()
	return nil
}

func advTally(section, name string, tally map[string]int, first map[string]uint64) {
	for _, k := range slices.Sorted(maps.Keys(tally)) {
		advOut(section, fmt.Sprintf("%s\t%s\truns=%d\tfirst-seed=%d", name, k, tally[k], first[k]))
	}
}

var _ = Describe("V21ADV H: the relist's retry, the request's end, readers, and the null marker's lock answer", func() {
	unlinkOp := gCalls("bucket_unlink_instance")
	linkOp := gCalls("bucket_link_olh")
	trimOp := gCalls("bucket_trim_olh_log")

	It("H1: two refused deletes of one key relist at once", func(ctx SpecContext) {
		seeds := advSeeds()
		for _, writers := range []int{0, 2} {
			tally, first := map[string]int{}, map[string]uint64{}
			maxSteps := 0
			for seed := range seeds {
				e := newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				e.put(ctx, "v3")
				d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				d3 := e.sc.spawn("D3", func(ctx context.Context) error { return e.guardedDelete(ctx, "v3", 0, false) })
				e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				e.sc.spawn("AW3", func(ctx context.Context) error { return e.attrWrite(ctx, "v3", false) })
				for i := range writers {
					e.sc.spawn(fmt.Sprintf("W%d", i), func(ctx context.Context) error {
						for n := range 4 {
							if err := e.putErr(ctx, fmt.Sprintf("w%d-%d", i, n)); err != nil {
								return err
							}
						}
						return nil
					})
				}
				e.sc.random(rand.New(rand.NewPCG(seed, 2030)))
				maxSteps = max(maxSteps, len(e.sc.trace))
				e.rest(ctx)
				k := fmt.Sprintf("D2=%s,D3=%s\tv2:%s\tv3:%s", advAck(d2.err), advAck(d3.err), e.state("v2"), e.state("v3"))
				if _, ok := first[k]; !ok {
					first[k] = seed
				}
				tally[k]++
			}
			advTally("H", fmt.Sprintf("H1/writers=%d", writers), tally, first)
			advOut("H", fmt.Sprintf("H1/writers=%d\tmost-steps-in-a-run=%d", writers, maxSteps))
		}
	})

	It("H2: the request ends while the relist's links keep losing", func(ctx SpecContext) {
		for _, mode := range []string{"ended-after-3-lost-links", "ended-before-the-relist,no-contention", "never-ended,12-lost-links"} {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			var end context.CancelFunc
			d1 := e.sc.spawn("D1", func(ctx context.Context) error {
				c, cancel := context.WithCancel(ctx)
				end = cancel
				return e.guardedDelete(c, "v2", 0, false)
			})
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
			e.sc.finish(aw)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue())
			if strings.HasPrefix(mode, "ended-before") {
				end()
			}
			links, lost := 0, 0
			for e.sc.until(d1, linkOp) {
				links++
				switch {
				case strings.HasPrefix(mode, "ended-after") && lost < 100:
					lost++
					e.put(ctx, fmt.Sprintf("w%d", lost))
					if lost == 3 {
						end()
					}
				case strings.HasPrefix(mode, "never-ended") && lost < 12:
					lost++
					e.put(ctx, fmt.Sprintf("w%d", lost))
				}
				e.sc.step(d1)
			}
			get := e.rest(ctx)
			after := e.state("v2")
			// What lists it again: a later write of the key and a later read.
			e.put(ctx, "later")
			get2 := e.rest(ctx)
			advOut("H", strings.Join([]string{
				"H2/" + mode, "D1=" + advAck(d1.err), fmt.Sprintf("relist-links-sent=%d,foreign-links=%d", links, lost),
				"v2:" + after, get, "after-a-later-write-and-read:v2:" + e.state("v2"), get2, e.invariants(),
			}, "\t"))
			end()
		}
	})

	It("H3: a refused delete's relist among writers that keep writing", func(ctx SpecContext) {
		seeds := min(advSeeds(), 500)
		tally, first := map[string]int{}, map[string]uint64{}
		most := 0
		for seed := range seeds {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			links := 0
			e.sc.onStep = func(a *advActor, ran *advGate) {
				if a.name == "LC" && linkOp(ran) {
					links++
				}
			}
			lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			for i := range 3 {
				e.sc.spawn(fmt.Sprintf("W%d", i), func(ctx context.Context) error {
					for n := range 20 {
						if err := e.putErr(ctx, fmt.Sprintf("w%d-%d", i, n)); err != nil {
							return err
						}
					}
					return nil
				})
			}
			e.sc.random(rand.New(rand.NewPCG(seed, 2031)))
			most = max(most, links)
			e.rest(ctx)
			k := "LC=" + advAck(lc.err) + ",AW=" + advAck(aw.err) + "\tv2:" + e.state("v2")
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("H", "H3", tally, first)
		advOut("H", fmt.Sprintf("H3\tmost-relist-links-in-a-run=%d", most))
	})

	It("H4: a refused delete's relist among readers of the key", func(ctx SpecContext) {
		seeds := advSeeds()
		tally, first := map[string]int{}, map[string]uint64{}
		for seed := range seeds {
			e := newAdvEnv(ctx, denc.Squid)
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
			e.sc.random(rand.New(rand.NewPCG(seed, 2032)))
			get := e.rest(ctx)
			k := "LC=" + advAck(lc.err) + ",AW=" + advAck(aw.err) + "\tv2:" + e.state("v2") + "\t" + e.invariants() + "\t" + get
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("H", "H4", tally, first)
	})

	It("H5: a second delete acknowledged while the refused delete relists among writers", func(ctx SpecContext) {
		seeds := advSeeds()
		tally, first := map[string]int{}, map[string]uint64{}
		for seed := range seeds {
			e := newAdvEnv(ctx, denc.Squid)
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
			e.sc.random(rand.New(rand.NewPCG(seed, 2033)))
			e.rest(ctx)
			state := e.state("v2")
			verdict := "ok"
			switch {
			case (d.err == nil || lc.err == nil) && state == "KEPT":
				verdict = "LOST-DELETE"
			case state != "KEPT" && state != "GONE":
				verdict = state
			}
			k := verdict + "\tLC=" + advAck(lc.err) + ",D=" + advAck(d.err) + "\tv2:" + state
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("H", "H5", tally, first)
	})

	It("H6: two null-marker deletes and a COMPLIANCE retention on the null version", func(ctx SpecContext) {
		seeds := advSeeds()
		tally, first := map[string]int{}, map[string]uint64{}
		for seed := range seeds {
			e := nullCurrent(ctx, denc.Squid)
			a := e.sc.spawn("Da", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 3, true) })
			b := e.sc.spawn("Db", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 3, true) })
			h := e.sc.spawn("RETAIN", func(ctx context.Context) error { return e.lockWrite(ctx, "", "compliance") })
			e.sc.random(rand.New(rand.NewPCG(seed, 2034)))
			e.rest(ctx)
			class := e.classifyNull()
			verdict := "ok"
			switch {
			case h.err == nil && class != "KEPT":
				verdict = "RETAINED-DATA-NOT-KEPT"
			case (a.err == nil || b.err == nil) && h.err == nil && class == "KEPT":
				verdict = "DELETE-OK-WHILE-KEPT-UNDER-RETENTION"
			}
			k := verdict + "\tDa=" + advAck(a.err) + ",Db=" + advAck(b.err) + ",RETAIN=" + advAck(h.err) + "\tnull:" + class + fmt.Sprintf("\tmarker-listed=%t", e.nullMarkerListed())
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("H", "H6", tally, first)
	})

	It("H7: a null-marker delete and a null write that carries a legal hold", func(ctx SpecContext) {
		seeds := min(advSeeds(), 1000)
		tally, first := map[string]int{}, map[string]uint64{}
		for seed := range seeds {
			e := nullCurrent(ctx, denc.Squid)
			d := e.sc.spawn("Dm", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 3, true) })
			p := e.sc.spawn("PUT+hold", func(ctx context.Context) error {
				attrs := map[string][]byte{
					meta.AttrACL:             encode(acl.DefaultPolicy(alice, "Alice")),
					meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"}),
				}
				_, err := e.s.PutObject(ctx, e.rec, e.v(""), strings.NewReader("NEW-null"), op.PutParams{Attrs: attrs, Size: int64(len("NEW-null")), Tag: "nulltag-2"})
				e.settle()
				return err
			})
			e.sc.random(rand.New(rand.NewPCG(seed, 2035)))
			get := e.rest(ctx)
			data := "(none)"
			if o := e.c.Object(testDataPool, "", e.olhOID); o != nil && len(o.Data) > 0 {
				data = string(o.Data)
			}
			k := "Dm=" + advAck(d.err) + ",PUT=" + advAck(p.err) + "\tnull-data=" + data + fmt.Sprintf("\tmarker-listed=%t", e.nullMarkerListed()) + "\t" + get
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("H", "H7", tally, first)
	})
	// relistNull links again the version the null delete marker demoted,
	// which may be a delete marker. A marker's unlink logs no removal for
	// the give-way to find, and the relist reads the listing before the OLH
	// entry its link compares.
	It("H8: a delete of the delete marker a null marker demoted, at each step of the refused null-marker delete's relist", func(ctx SpecContext) {
		counts := map[string]int{}
		var undone []string
		n := 0
		for i := 0; ; i++ {
			e := newAdvEnv(ctx, denc.Squid)
			e.write(ctx, "")
			e.known = slices.DeleteFunc(e.known, func(x string) bool { return x == "" })
			e.put(ctx, "v1")
			Expect(e.del(ctx, "", op.DeleteParams{})).To(Succeed(), "a delete marker while versioning is enabled")
			e.settle()
			dm := ""
			for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
				if en.Key.Instance != "" && en.Flags&rgwcls.FlagDeleteMarker != 0 {
					dm = en.Key.Instance
				}
			}
			Expect(dm).NotTo(BeEmpty(), "the named delete marker")
			e.rec.Info.Flags |= meta.BucketVersionsSuspended
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
			e.sc.finish(aw)
			Expect(aw.err).NotTo(HaveOccurred())
			Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
			for j := 0; j < i && !d1.done; j++ {
				e.sc.step(d1)
			}
			if d1.done {
				break
			}
			n++
			at := d1.gate.String()
			d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, dm, op.DeleteParams{}) })
			e.sc.finish(d2, d1)
			get := e.rest(ctx)
			back := false
			for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
				if en.Key.Instance == dm && en.Flags&rgwcls.FlagDeleteMarker != 0 {
					back = true
				}
			}
			outcome := "marker-gone"
			switch {
			case d2.err == nil && back:
				outcome = "ACKNOWLEDGED-MARKER-DELETE-UNDONE"
				undone = append(undone, fmt.Sprint(i))
			case d2.err != nil:
				outcome = "marker-delete-refused(" + advAck(d2.err) + ")"
			}
			counts[outcome]++
			advOut("H8", strings.Join([]string{
				fmt.Sprintf("step=%d", i), "D1-parked-before=" + at, "D1=" + advAck(d1.err) + ",D2=" + advAck(d2.err),
				fmt.Sprintf("marker-listed=%t", back), "null:" + e.classifyNull(), get, outcome,
			}, "\t"))
		}
		var cs []string
		for _, k := range slices.Sorted(maps.Keys(counts)) {
			cs = append(cs, fmt.Sprintf("%s=%d", k, counts[k]))
		}
		advOut("H", fmt.Sprintf("H8\ttree=%s\tsteps=%d\t%s\tundone-at-steps=%s", advTree(), n, strings.Join(cs, " "), strings.Join(undone, ",")))
	})
	// olderNull is k with the null version written first and v1..vn after
	// it, vn current, on a bucket then suspended.
	olderNull := func(ctx context.Context, n int) *advEnv {
		e := newAdvEnv(ctx, denc.Squid)
		e.write(ctx, "")
		e.known = slices.DeleteFunc(e.known, func(x string) bool { return x == "" })
		for i := range n {
			e.put(ctx, fmt.Sprintf("v%d", i+1))
		}
		e.rec.Info.Flags |= meta.BucketVersionsSuspended
		return e
	}

	It("H9: a delete of the data version a null marker demoted, at each step of the refused null-marker delete's relist", func(ctx SpecContext) {
		counts := map[string]int{}
		var faulty []string
		n := 0
		for i := 0; ; i++ {
			e := olderNull(ctx, 1)
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
			e.sc.finish(aw)
			Expect(aw.err).NotTo(HaveOccurred())
			Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
			for j := 0; j < i && !d1.done; j++ {
				e.sc.step(d1)
			}
			if d1.done {
				break
			}
			n++
			at := d1.gate.String()
			d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, "v1", op.DeleteParams{}) })
			e.sc.finish(d2, d1)
			get := e.rest(ctx)
			null, v1 := e.classifyNull(), e.classify("v1")
			outcome := "ok"
			switch {
			case d2.err == nil && v1 != "GONE":
				outcome = "v1:" + v1
			case null != "KEPT":
				outcome = "null:" + null
			case get != "GET=null":
				outcome = get
			}
			if outcome != "ok" {
				faulty = append(faulty, fmt.Sprint(i))
			}
			counts[outcome]++
			advOut("H9", strings.Join([]string{
				fmt.Sprintf("step=%d", i), "D1-parked-before=" + at, "D1=" + advAck(d1.err) + ",D2=" + advAck(d2.err),
				"v1:" + v1, "null:" + null, fmt.Sprintf("marker-listed=%t", e.nullMarkerListed()), get, e.invariants(), outcome,
			}, "\t"))
		}
		var cs []string
		for _, k := range slices.Sorted(maps.Keys(counts)) {
			cs = append(cs, fmt.Sprintf("%s=%d", k, counts[k]))
		}
		advOut("H", fmt.Sprintf("H9\ttree=%s\tsteps=%d\t%s\tfaulty-steps=%s", advTree(), n, strings.Join(cs, " "), strings.Join(faulty, ",")))
	})

	// Round 2 links the null data "as if that version were gone" when the
	// version the null marker demoted has a removal pending. That removal
	// may yet be refused.
	It("H10: a refused null-marker delete and a refused delete of the version it demoted", func(ctx SpecContext) {
		seeds := advSeeds()
		tally, first := map[string]int{}, map[string]uint64{}
		for seed := range seeds {
			e := olderNull(ctx, 1)
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
			e.sc.spawn("AWn", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v1", 0, false) })
			e.sc.spawn("AW1", func(ctx context.Context) error { return e.attrWrite(ctx, "v1", false) })
			e.sc.random(rand.New(rand.NewPCG(seed, 2040)))
			get := e.rest(ctx)
			null, v1 := e.classifyNull(), e.state("v1")
			verdict := "ok"
			switch {
			case d1.err != nil && d2.err != nil && null == "KEPT" && v1 == "KEPT" && get != "GET=v1":
				verdict = "BOTH-REFUSED-AND-THE-OLDER-NULL-DATA-CURRENT"
			case d1.err != nil && null != "KEPT":
				verdict = "REFUSED-null:" + null
			case d2.err != nil && v1 != "KEPT" && v1 != "GONE":
				verdict = "REFUSED-v1:" + v1
			case d2.err == nil && v1 != "GONE":
				verdict = "ACKED-v1:" + v1
			case d1.err == nil && null != "GONE":
				verdict = "ACKED-null:" + null
			}
			k := verdict + "\tD1=" + advAck(d1.err) + ",D2=" + advAck(d2.err) + "\tv1:" + v1 + "\tnull:" + null + "\t" + get
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("H", "H10", tally, first)
	})

	// A refused version goes current again when no LISTED version is newer.
	// While two refused deletes each hold a version unlisted, the older one's
	// relist can find nothing newer listed.
	It("H12: which version is current after two refused deletes of one key relist at once", func(ctx SpecContext) {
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
			e.sc.random(rand.New(rand.NewPCG(seed, 2030)))
			get := e.rest(ctx)
			v2, v3 := e.state("v2"), e.state("v3")
			verdict := "other"
			if d2.err != nil && d3.err != nil && v2 == "KEPT" && v3 == "KEPT" {
				verdict = "both-refused-and-kept," + get
			}
			if _, ok := first[verdict]; !ok {
				first[verdict] = seed
			}
			tally[verdict]++
		}
		advTally("H", "H12", tally, first)
	})

	// B8 runs the second delete whole at each op of the refused delete. This
	// stops the second delete at each of its own ops too, lets the refused
	// delete and its relist run to their end, and then lets it finish.
	It("H13: a second delete stopped at each of its ops, at each op of the refused delete", func(ctx SpecContext) {
		for _, third := range []bool{false, true} {
			counts := map[string]int{}
			var faulty []string
			n := 0
			for i := 0; ; i++ {
				ended := false
				for j := 0; ; j++ {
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
					for k := 0; k < i && !d1.done; k++ {
						e.sc.step(d1)
					}
					if d1.done {
						ended = true
						break
					}
					d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
					for k := 0; k < j && !d2.done; k++ {
						e.sc.step(d2)
					}
					if d2.done {
						break
					}
					n++
					e.sc.finish(d1, d2)
					e.rest(ctx)
					class, inv := e.classify("v2"), e.invariants()
					outcome := "delete-honoured"
					switch {
					case d2.err == nil && class == "KEPT":
						outcome = "LOST-DELETE"
					case class != "GONE" || inv != "-":
						outcome = "BROKEN-STATE(" + class + ";" + inv + ")"
					case d2.err != nil:
						outcome = "second-delete-refused(" + advAck(d2.err) + ")"
					}
					counts[outcome]++
					if outcome != "delete-honoured" {
						faulty = append(faulty, fmt.Sprintf("%d/%d", i, j))
					}
				}
				if ended {
					break
				}
			}
			var cs []string
			for _, k := range slices.Sorted(maps.Keys(counts)) {
				cs = append(cs, fmt.Sprintf("%s=%d", k, counts[k]))
			}
			advOut("H", fmt.Sprintf("H13/v2-%s\ttree=%s\tpositions=%d\t%s\tfaulty=%s", map[bool]string{false: "current", true: "noncurrent"}[third],
				advTree(), n, strings.Join(cs, " "), strings.Join(faulty, ",")))
		}
	})

	It("H11: a refused null-marker delete's relist among deletes of the key's named versions", func(ctx SpecContext) {
		seeds := min(advSeeds(), 1000)
		tally, first := map[string]int{}, map[string]uint64{}
		most := 0
		for seed := range seeds {
			e := olderNull(ctx, 7)
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
			e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			for i := range 2 {
				e.sc.spawn(fmt.Sprintf("X%d", i), func(ctx context.Context) error {
					for n := range 3 {
						if err := e.del(ctx, fmt.Sprintf("v%d", 2+i*3+n), op.DeleteParams{}); err != nil {
							return err
						}
					}
					return nil
				})
			}
			e.sc.random(rand.New(rand.NewPCG(seed, 2041)))
			most = max(most, len(e.sc.trace))
			get := e.rest(ctx)
			null := e.classifyNull()
			verdict := "ok"
			switch {
			case d1.err != nil && null != "KEPT":
				verdict = "REFUSED-null:" + null
			case d1.err == nil && null != "GONE":
				verdict = "ACKED-null:" + null
			case e.invariants() != "-":
				verdict = e.invariants()
			}
			k := verdict + "\tD1=" + advAck(d1.err) + "\tnull:" + null + "\tv1:" + e.state("v1") + "\t" + get
			if _, ok := first[k]; !ok {
				first[k] = seed
			}
			tally[k]++
		}
		advTally("H", "H11", tally, first)
		advOut("H", fmt.Sprintf("H11\tmost-steps-in-a-run=%d", most))
	})
})

// nullLine is the null version's state for a trace: the head's data and
// write tag, and k's list entries.
func (e *advEnv) nullLine() string {
	data, tag := "(none)", ""
	if o := e.c.Object(testDataPool, "", e.olhOID); o != nil {
		if len(o.Data) > 0 {
			data = string(o.Data)
		}
		tag = string(o.Xattrs[meta.AttrIDTag])
	}
	var ls []string
	for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
		ls = append(ls, fmt.Sprintf("%s/f%#x/e%d", advInst(en.Key.Instance), en.Flags, en.VersionedEpoch))
	}
	return fmt.Sprintf("head[data=%s tag=%q] list=%v", data, tag, ls)
}

var _ = Describe("V21ADV HT: traces of part H's schedules", func() {
	It("HT: traces the schedules V21ADV_HTRACE names", func(ctx SpecContext) {
		spec := os.Getenv("V21ADV_HTRACE")
		if spec == "" {
			Skip("V21ADV_HTRACE=<H1|H3|H4|H7>:<seed>[,...] names the schedules")
		}
		for _, one := range strings.Split(spec, ",") {
			parts := strings.Split(one, ":")
			Expect(parts).To(HaveLen(2))
			seed, err := strconv.ParseUint(parts[1], 10, 64)
			Expect(err).NotTo(HaveOccurred())
			var e *advEnv
			var stream uint64
			watch := []string{"v2"}
			switch parts[0] {
			case "H1":
				e = newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				e.put(ctx, "v3")
				e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				e.sc.spawn("D3", func(ctx context.Context) error { return e.guardedDelete(ctx, "v3", 0, false) })
				e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				e.sc.spawn("AW3", func(ctx context.Context) error { return e.attrWrite(ctx, "v3", false) })
				stream, watch = 2030, []string{"v2", "v3"}
			case "H3":
				e = newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				for i := range 3 {
					e.sc.spawn(fmt.Sprintf("W%d", i), func(ctx context.Context) error {
						for n := range 20 {
							if err := e.putErr(ctx, fmt.Sprintf("w%d-%d", i, n)); err != nil {
								return err
							}
						}
						return nil
					})
				}
				stream = 2031
			case "H4":
				e = newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				for i := range 2 {
					e.sc.spawn(fmt.Sprintf("R%d", i), func(ctx context.Context) error {
						for range 6 {
							_, _ = e.s.StatObject(ctx, e.rec, e.v(""))
						}
						return nil
					})
				}
				stream = 2032
			case "H7":
				e = nullCurrent(ctx, denc.Squid)
				e.sc.spawn("Dm", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 3, true) })
				e.sc.spawn("PUT+hold", func(ctx context.Context) error {
					attrs := map[string][]byte{
						meta.AttrACL:             encode(acl.DefaultPolicy(alice, "Alice")),
						meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"}),
					}
					_, err := e.s.PutObject(ctx, e.rec, e.v(""), strings.NewReader("NEW-null"), op.PutParams{Attrs: attrs, Size: int64(len("NEW-null")), Tag: "nulltag-2"})
					e.settle()
					return err
				})
				stream, watch = 2035, nil
			default:
				Fail("no trace for " + parts[0])
			}
			advOut("HT", fmt.Sprintf("=== %s seed=%d tree=%s", parts[0], seed, advTree()))
			e.sc.onStep = func(a *advActor, ran *advGate) {
				var st []string
				for _, x := range watch {
					v := e.ver(x)
					st = append(st, fmt.Sprintf("%s[head=%t inst=%t list=%t]", x, v.head, v.inst, v.list))
				}
				if watch == nil {
					st = append(st, e.nullLine())
				}
				target, removed, how := e.olh()
				advOut("HT", fmt.Sprintf("%s\t%s\tlog=%s\t%s\tolh=%s:%s,removed=%t\tthen-parked=%s done=%t", a.name, ran, e.logString(), strings.Join(st, " "), how, advInst(target), removed, a.gate, a.done))
			}
			e.sc.random(rand.New(rand.NewPCG(seed, stream)))
			var acks []string
			for _, a := range e.sc.actors {
				acks = append(acks, a.name+"="+advAck(a.err))
			}
			get := e.rest(ctx)
			var st []string
			for _, x := range watch {
				st = append(st, x+":"+e.state(x))
			}
			if watch == nil {
				st = append(st, e.nullLine())
			}
			probe := ""
			if parts[0] == "H4" {
				probe = "\t" + e.probePut(ctx)
			}
			advOut("HT", fmt.Sprintf("--- %s\t%s\t%s\t%s%s", strings.Join(acks, ","), strings.Join(st, " "), e.invariants(), get, probe))
		}
	})
})
