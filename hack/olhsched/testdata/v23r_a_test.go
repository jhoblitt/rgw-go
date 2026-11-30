package driver_test

// V23 adversarial review harness: refused deletes, named and null, with
// locks, plain deletes of the held versions, readers and writers, checked
// for an older version current over a newer stored one, a delete answered
// 204 whose version stays, and the index invariants. Copied beside the
// driver's specs by hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"encoding/json"
	"slices"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
)

type v23Fam struct {
	order []string // oldest first; "" is the null version
	acked  map[string]*advActor
	marker *advActor // the null delete marker's delete, when the family has one
}

// stored reports whether version x's data is stored: a named version's head
// and instance entry, the null version's data in the OLH head.
func (e *advEnv) v23Stored(x string) bool {
	if x == "" {
		return strings.HasPrefix(e.classifyNull(), "KEPT") || strings.Contains(e.classifyNull(), "data=true")
	}
	v := e.ver(x)
	return v.head && v.inst
}

func (e *advEnv) v23Verdict(f v23Fam, get string) string {
	var out []string
	cur := strings.TrimPrefix(get, "GET=")
	if f.marker != nil && f.marker.err == nil {
		// The marker's delete was acknowledged: the marker is current.
		if cur != "404" {
			out = append(out, "ACKED-MARKER-NOT-CURRENT("+cur+")")
		}
		for x, a := range f.acked {
			if a.err == nil && e.v23Stored(x) {
				out = append(out, "ACKED-DELETE-KEPT("+advInst(x)+")")
			}
		}
		if len(out) == 0 {
			return "ok"
		}
		return strings.Join(out, ";")
	}
	newest := ""
	newestFound := false
	for _, x := range f.order {
		if e.v23Stored(x) {
			newest, newestFound = x, true
		}
	}
	if newestFound && cur != advInst(newest) {
		curIdx := -1
		for i, x := range f.order {
			if advInst(x) == cur {
				curIdx = i
			}
		}
		if curIdx >= 0 {
			out = append(out, "OLDER-CURRENT("+cur+"<"+advInst(newest)+")")
		} else if cur == "404" {
			out = append(out, "NO-CURRENT-OVER-STORED("+advInst(newest)+")")
		}
	}
	for x, a := range f.acked {
		if a.err == nil && e.v23Stored(x) {
			out = append(out, "ACKED-DELETE-KEPT("+advInst(x)+")")
		}
	}
	if len(out) == 0 {
		return "ok"
	}
	return strings.Join(out, ";")
}

func v23Seeds() uint64 {
	if n, err := strconv.ParseUint(os.Getenv("V23R_SEEDS"), 10, 64); err == nil {
		return n
	}
	return 2000
}

func v23Reader(e *advEnv, n int) func(ctx context.Context) error {
	return func(ctx context.Context) error {
		for range n {
			_, _ = e.s.StatObject(ctx, e.rec, e.v(""))
		}
		return nil
	}
}

// v23Build builds family fam's schedule.
func v23Build(ctx context.Context, fam string) (*advEnv, v23Fam, uint64, []*advActor) {
	var e *advEnv
	f := v23Fam{acked: map[string]*advActor{}}
	var all []*advActor
	spawn := func(name string, fn func(ctx context.Context) error) *advActor {
		a := e.sc.spawn(name, fn)
		all = append(all, a)
		return a
	}
	switch fam {
	case "N2": // null, v1, v2 on a suspended bucket: refused null marker, refused deletes of v1 and v2
		e = v22OlderNull(ctx, 2)
		f.order = []string{"", "v1", "v2"}
		f.marker = spawn("Dn", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
		spawn("AWn", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
		for _, x := range []string{"v1", "v2"} {
			spawn("D"+x, func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, false) })
			spawn("AW"+x, func(ctx context.Context) error { return e.attrWrite(ctx, x, false) })
		}
		spawn("R", v23Reader(e, 4))
		return e, f, 2301, all
	case "N1P": // null, v1: refused null marker, refused delete of v1, and a plain delete of v1
		e = v22OlderNull(ctx, 1)
		f.order = []string{"", "v1"}
		f.marker = spawn("Dn", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
		spawn("AWn", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
		spawn("Dv1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v1", 0, false) })
		spawn("AWv1", func(ctx context.Context) error { return e.attrWrite(ctx, "v1", false) })
		f.acked["v1"] = spawn("Pv1", func(ctx context.Context) error { return e.del(ctx, "v1", op.DeleteParams{}) })
		spawn("R", v23Reader(e, 4))
		return e, f, 2302, all
	case "L3": // v1..v3, refused deletes of v2 and v3 under lock checks, legal holds written
		e = newAdvEnv(ctx, denc.Squid)
		f.order = []string{"v1", "v2", "v3"}
		for _, x := range f.order {
			e.put(ctx, x)
		}
		for _, x := range []string{"v2", "v3"} {
			spawn("D"+x, func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, true) })
			spawn("AW"+x, func(ctx context.Context) error { return e.attrWrite(ctx, x, true) })
		}
		spawn("R", v23Reader(e, 4))
		return e, f, 2303, all
	case "P4": // v1..v3, refused deletes of v2 and v3, and a plain delete of v3
		e = newAdvEnv(ctx, denc.Squid)
		f.order = []string{"v1", "v2", "v3"}
		for _, x := range f.order {
			e.put(ctx, x)
		}
		for _, x := range []string{"v2", "v3"} {
			spawn("D"+x, func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, false) })
			spawn("AW"+x, func(ctx context.Context) error { return e.attrWrite(ctx, x, false) })
		}
		f.acked["v3"] = spawn("Pv3", func(ctx context.Context) error { return e.del(ctx, "v3", op.DeleteParams{}) })
		spawn("R", v23Reader(e, 4))
		return e, f, 2304, all
	case "N3": // null, v1, v2, v3 on a suspended bucket: refused null marker and refused deletes of v1, v2, v3
		e = v22OlderNull(ctx, 3)
		f.order = []string{"", "v1", "v2", "v3"}
		f.marker = spawn("Dn", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
		spawn("AWn", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
		for _, x := range []string{"v1", "v2", "v3"} {
			spawn("D"+x, func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, false) })
			spawn("AW"+x, func(ctx context.Context) error { return e.attrWrite(ctx, x, false) })
		}
		return e, f, 2305, all
	case "N2P": // N2 with plain deletes of v1 and v2 besides the refused ones
		e = v22OlderNull(ctx, 2)
		f.order = []string{"", "v1", "v2"}
		f.marker = spawn("Dn", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
		spawn("AWn", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
		for _, x := range []string{"v1", "v2"} {
			spawn("D"+x, func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, false) })
			spawn("AW"+x, func(ctx context.Context) error { return e.attrWrite(ctx, x, false) })
			f.acked[x] = spawn("P"+x, func(ctx context.Context) error { return e.del(ctx, x, op.DeleteParams{}) })
		}
		return e, f, 2306, all
	}
	Fail("no family " + fam)
	return nil, f, 0, nil
}

var _ = Describe("V23R: refused deletes, which version is current", func() {
	It("V23R families", func(ctx SpecContext) {
		fams := strings.Split(os.Getenv("V23R_FAMS"), ",")
		if os.Getenv("V23R_FAMS") == "" {
			fams = []string{"N2", "N1P", "L3", "P4", "N3", "N2P"}
		}
		for _, fam := range fams {
			tally, first := map[string]int{}, map[string]uint64{}
			for seed := range v23Seeds() {
				e, f, stream, actors := v23Build(ctx, fam)
				e.sc.random(rand.New(rand.NewPCG(seed, stream)))
				var acks []string
				for _, a := range actors {
					if strings.HasPrefix(a.name, "D") || strings.HasPrefix(a.name, "P") {
						acks = append(acks, a.name+"="+advAck(a.err))
					}
				}
				get := e.rest(ctx)
				verdict := e.v23Verdict(f, get)
				k := verdict + "\t" + strings.Join(acks, ",") + "\t" + get + "\t" + e.invariants()
				if verdict == "ok" {
					k = "ok\t" + get + "\t" + e.invariants()
				} else {
					advOut("V23RS", fmt.Sprintf("%s\t%d\t%s", fam, seed, verdict))
				}
				if _, ok := first[k]; !ok {
					first[k] = seed
				}
				tally[k]++
			}
			advTally("V23R", fam, tally, first)
		}
	})
})

var _ = fmt.Sprintf

var _ = Describe("V23RT: traces of named V23R schedules", func() {
	It("V23RT", func(ctx SpecContext) {
		spec := os.Getenv("V23R_TRACE")
		if spec == "" {
			Skip("V23R_TRACE=<fam>:<seed>[,...]")
		}
		for _, one := range strings.Split(spec, ",") {
			parts := strings.Split(one, ":")
			seed, _ := strconv.ParseUint(parts[1], 10, 64)
			e, f, stream, actors := v23Build(ctx, parts[0])
			advOut("V23RT", fmt.Sprintf("=== %s seed=%d tree=%s", parts[0], seed, advTree()))
			e.sc.onStep = func(a *advActor, ran *advGate) {
				var st []string
				for _, x := range f.order {
					if x == "" {
						st = append(st, e.nullLine())
						continue
					}
					v := e.ver(x)
					st = append(st, fmt.Sprintf("%s[h=%t i=%t l=%t c=%t]", x, v.head, v.inst, v.list, v.cur))
				}
				target, removed, how := e.olh()
				recs := ""
				if ran != nil && strings.HasPrefix(ran.oid, "rgw-go.unlisted.") {
					recs = "\trecords=" + e.v23Records()
				}
				advOut("V23RT", fmt.Sprintf("%s\t%s\tlog=%s\t%s\tolh=%s:%s,rm=%t%s", a.name, ran, e.logString(), strings.Join(st, " "), how, advInst(target), removed, recs))
			}
			e.sc.random(rand.New(rand.NewPCG(seed, stream)))
			var acks []string
			for _, a := range actors {
				acks = append(acks, a.name+"="+advAck(a.err))
			}
			get := e.rest(ctx)
			advOut("V23RT", fmt.Sprintf("--- %s\t%s\t%s\t%s", strings.Join(acks, ","), get, e.v23Verdict(f, get), e.invariants()))
		}
	})
})

// C1: concern 1, v3's relist never links: what GET, ListObjectVersions and a
// later delete of the current version see.
var _ = Describe("V23RC: the other relist never links", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("C1 on %s", rel), func(ctx SpecContext) {
			for _, then := range []string{"nothing", "delete-v1", "delete-no-version", "put-v4", "delete-v1+relist", "delete-v1+put-v4", "delete-v1+put-v4+refuse-v4"} {
				e := newAdvEnv(ctx, rel)
				for _, x := range []string{"v1", "v2", "v3"} {
					e.put(ctx, x)
				}
				refuse := func(x string, stopRelist bool) error {
					d := e.sc.spawn("D"+x, func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, false) })
					Expect(e.sc.past(d, gCalls("bucket_unlink_instance"))).To(BeTrue())
					aw := e.sc.spawn("AW"+x, func(ctx context.Context) error { return e.attrWrite(ctx, x, false) })
					e.sc.finish(aw)
					if stopRelist {
						driver.SetRelistBackstopForTest(e.s, time.Nanosecond)
					}
					e.sc.finish(d)
					driver.SetRelistBackstopForTest(e.s, 0)
					e.settle()
					return d.err
				}
				e3 := refuse("v3", true)
				e2 := refuse("v2", false)
				listing := func() string {
					res, err := e.s.ListObjects(ctx, e.rec, op.ListObjectsParams{Prefix: "k", MaxKeys: 1000, ListVersions: true})
					if err != nil {
						return "ERR"
					}
					var out []string
					for _, en := range res.Entries {
						s := advInst(en.Key.Instance)
						if en.IsLatest {
							s += "*"
						}
						if en.DeleteMarker {
							s += "(DM)"
						}
						out = append(out, s)
					}
					return "[" + strings.Join(out, " ") + "]"
				}
				get := func() string {
					st, err := e.s.StatObject(ctx, e.rec, e.v(""))
					switch {
					case err != nil:
						return advAck(err)
					case !st.Exists:
						return "404"
					}
					return advInst(st.Key.Instance)
				}
				before := fmt.Sprintf("D3=%s,D2=%s GET=%s versions=%s v3:%s", advAck(e3), advAck(e2), get(), listing(), e.state("v3"))
				var terr error
				switch then {
				case "delete-v1":
					terr = e.del(ctx, "v1", op.DeleteParams{})
				case "delete-no-version":
					_, terr = e.s.DeleteObject(ctx, e.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
				case "put-v4":
					e.put(ctx, "v4")
				case "delete-v1+relist":
					terr = e.del(ctx, "v1", op.DeleteParams{})
					e.settle()
					advOut("V23RC", "C1dump\t"+rel.String()+"\tafter-delete-v1\t"+e.v23Dump())
					_, rerr := e.s.RelistUnlisted(ctx, e.rec)
					terr = errors.Join(terr, rerr)
				case "delete-v1+put-v4+refuse-v4":
					terr = e.del(ctx, "v1", op.DeleteParams{})
					e.settle()
					e.put(ctx, "v4")
					advOut("V23RC", "C1dump\t"+rel.String()+"\tafter-put-v4\t"+e.v23Dump())
					terr = errors.Join(terr, refuse("v4", false))
					advOut("V23RC", "C1dump\t"+rel.String()+"\tafter-refuse-v4\t"+e.v23Dump())
				case "delete-v1+put-v4":
					terr = e.del(ctx, "v1", op.DeleteParams{})
					e.settle()
					e.put(ctx, "v4")
				}
				e.settle()
				if then == "delete-v1+relist" {
					advOut("V23RC", "C1dump\t"+rel.String()+"\tafter-relist\t"+e.v23Dump())
				}
				after := fmt.Sprintf("then=%s(%s) GET=%s versions=%s v2:%s v3:%s %s", then, advAck(terr), get(), listing(), e.state("v2"), e.state("v3"), e.invariants())
				advOut("V23RC", "C1\t"+rel.String()+"\t"+before+"\t"+after)
			}
		})
	}
})

// v23Dump is k's list entries, epochs and flags, and its OLH entry and head.
func (e *advEnv) v23Dump() string {
	var out []string
	for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
		out = append(out, fmt.Sprintf("%s@e%d/f%x", advInst(en.Key.Instance), en.VersionedEpoch, en.Flags))
	}
	oe, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k")
	olh := "no-olh-entry"
	if ok {
		olh = fmt.Sprintf("olh-entry{key=%s epoch=%d exists=%t log=%s}", advInst(oe.Key.Instance), oe.Epoch, oe.Exists, advLogString(oe.PendingLog))
	}
	target, removed, how := e.olh()
	return "list=[" + strings.Join(out, " ") + "] " + olh + fmt.Sprintf(" olh-head=%s:%s,rm=%t", how, advInst(target), removed)
}

// C2: v2's relist goes below v3, held by v3's refused delete, and a client's
// delete of v3 then removes it before v3's relist links.
var _ = Describe("V23RC2: a held version deleted after a relist went below it", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("C2 on %s", rel), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			for _, x := range []string{"v1", "v2", "v3"} {
				e.put(ctx, x)
			}
			d3 := e.sc.spawn("Dv3", func(ctx context.Context) error { return e.guardedDelete(ctx, "v3", 0, false) })
			Expect(e.sc.past(d3, gCalls("bucket_unlink_instance"))).To(BeTrue())
			aw3 := e.sc.spawn("AWv3", func(ctx context.Context) error { return e.attrWrite(ctx, "v3", false) })
			e.sc.finish(aw3)
			Expect(e.sc.past(d3, gCalls("bucket_trim_olh_log"))).To(BeTrue(), "v3's own replay refused and trimmed")
			d2 := e.sc.spawn("Dv2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			Expect(e.sc.past(d2, gCalls("bucket_unlink_instance"))).To(BeTrue())
			aw2 := e.sc.spawn("AWv2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			e.sc.finish(aw2)
			e.sc.finish(d2)
			mid := e.v23Dump()
			p := e.sc.spawn("Pv3", func(ctx context.Context) error { return e.del(ctx, "v3", op.DeleteParams{}) })
			e.sc.finish(p)
			e.sc.finish(d3)
			get := e.rest(ctx)
			advOut("V23RC", fmt.Sprintf("C2\t%s\tDv3=%s,Dv2=%s,Pv3=%s\tafter-Dv2:%s\t%s\tv2:%s v3:%s\t%s\t%s", rel, advAck(d3.err), advAck(d2.err), advAck(p.err), mid, get, e.state("v2"), e.state("v3"), e.invariants(), e.v23Dump()))
		})
	}
})

// holdWrite sets version x's legal hold ON or OFF.
func (e *advEnv) holdWrite(ctx context.Context, x string, on bool) error {
	st, err := e.head(ctx, x)
	if err != nil {
		return err
	}
	if !st.Exists {
		return op.ErrNoSuchKey
	}
	status := "OFF"
	if on {
		status = "ON"
	}
	set := map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: status})}
	if err := e.s.SetObjectAttrs(ctx, st, set, nil); err != nil {
		return err
	}
	e.settle()
	return nil
}

var _ = Describe("V23RC3: listing-first races", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		// C3: two relists race to list the same held version: the loser of the
		// claim links its own version at epoch 0 while the winner's relist of
		// the held version is about to link.
		It(fmt.Sprintf("C3 on %s", rel), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			for _, x := range []string{"v1", "v2", "v3", "v4"} {
				e.put(ctx, x)
			}
			park := map[string]*advActor{}
			for _, x := range []string{"v4", "v3", "v2"} {
				d := e.sc.spawn("D"+x, func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, false) })
				Expect(e.sc.past(d, gCalls("bucket_unlink_instance"))).To(BeTrue())
				aw := e.sc.spawn("AW"+x, func(ctx context.Context) error { return e.attrWrite(ctx, x, false) })
				e.sc.finish(aw)
				Expect(e.sc.past(d, gCalls("bucket_trim_olh_log"))).To(BeTrue(), "%s's own replay refused and trimmed", x)
				park[x] = d
			}
			unlisted := func(g *advGate) bool {
				return g != nil && g.kind == "w" && strings.HasPrefix(g.oid, "rgw-go.unlisted.")
			}
			a := park["v3"]
			b := park["v2"]
			bAtClaim := os.Getenv("V23R_C3B") != "" && e.sc.until(b, unlisted)
			claimed := e.sc.past(a, unlisted)
			atLink := claimed && e.sc.until(a, gCalls("bucket_link_olh"))
			mid := fmt.Sprintf("b-at-claim=%t ", bAtClaim) + e.v23Dump()
			e.sc.finish(park["v2"])
			e.sc.finish(a)
			e.sc.finish(park["v4"])
			get := e.rest(ctx)
			advOut("V23RC", fmt.Sprintf("C3\t%s\tclaimed=%t,parked-at-link=%t\tDv4=%s,Dv3=%s,Dv2=%s\tmid:%s\tGET=%s\tv2:%s v3:%s v4:%s\t%s\t%s", rel, claimed, atLink,
				advAck(park["v4"].err), advAck(a.err), advAck(park["v2"].err), mid, get, e.state("v2"), e.state("v3"), e.state("v4"), e.invariants(), e.v23Dump()))
		})

		// C4: concern 2. A plain delete of v3 whose removal a reader's replay
		// keeps for a legal hold; the hold goes OFF, a refused delete of v2
		// relists and lists v3 first; the hold goes ON again before the plain
		// delete's check.
		It(fmt.Sprintf("C4 on %s", rel), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			for _, x := range []string{"v1", "v2", "v3"} {
				e.put(ctx, x)
			}
			d := e.sc.spawn("Pv3", func(ctx context.Context) error { return e.del(ctx, "v3", op.DeleteParams{}) })
			Expect(e.sc.past(d, gCalls("bucket_unlink_instance"))).To(BeTrue(), "the plain delete's unlink")
			Expect(e.holdWrite(ctx, "v3", true)).To(Succeed())
			r := e.sc.spawn("R", func(ctx context.Context) error { return e.s.UpdateOLH(ctx, e.rec, e.v("")) })
			e.sc.finish(r)
			kept := e.v23Dump() + " rec=" + fmt.Sprint(e.state("v3"))
			Expect(e.holdWrite(ctx, "v3", false)).To(Succeed())
			d2 := e.sc.spawn("Dv2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			Expect(e.sc.past(d2, gCalls("bucket_unlink_instance"))).To(BeTrue())
			aw := e.sc.spawn("AWv2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			e.sc.finish(aw)
			e.sc.finish(d2)
			mid := e.v23Dump()
			Expect(e.holdWrite(ctx, "v3", true)).To(Succeed())
			e.sc.finish(d)
			get := e.rest(ctx)
			advOut("V23RC", fmt.Sprintf("C4\t%s\tPv3=%s,R=%s,Dv2=%s\tafter-R:%s\tafter-Dv2:%s\tGET=%s\tv3:%s\t%s\t%s", rel, advAck(d.err), advAck(r.err), advAck(d2.err), kept, mid, get, e.state("v3"), e.invariants(), e.v23Dump()))
		})
	}
})

// v23Records is the unlisted-version object's records: instance=reason[,claimed].
func (e *advEnv) v23Records() string {
	var out []string
	for oid, o := range e.c.Objects(rookIndexPool, "") {
		if !strings.HasPrefix(oid, "rgw-go.unlisted.") || o == nil {
			continue
		}
		for k, v := range o.Omap {
			var n struct {
				Reason   string            `json:"reason"`
				Removals map[string]string `json:"removals"`
				Claim    json.RawMessage   `json:"claim"`
			}
			_ = json.Unmarshal(v, &n)
			r := n.Reason
			if n.Removals != nil {
				var rs []string
				for tag, st := range n.Removals {
					if len(tag) > 6 {
						tag = tag[len(tag)-6:]
					}
					rs = append(rs, tag+":"+st)
				}
				slices.Sort(rs)
				r = "{" + strings.Join(rs, ",") + "}"
			}
			if r == "" {
				r = "none"
			}
			if len(n.Claim) > 0 && string(n.Claim) != "null" {
				r += ",claimed"
			}
			out = append(out, k[strings.LastIndex(k, "/")+1:]+"="+r)
		}
	}
	slices.Sort(out)
	return "[" + strings.Join(out, " ") + "]"
}

// C5: a plain delete P and an Expect-guarded delete Dv3 of the same version
// v3, a legal hold written between them. Dv3's own replay keeps P's removal
// for the hold (lock-kept) and refuses its own (refused), recording v3 twice
// in one write; then P's check runs.
var _ = Describe("V23RC5: two removals of one version, one lock-kept and one refused", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("C5 on %s", rel), func(ctx SpecContext) {
			for _, withD2 := range []bool{false, true} {
				e := newAdvEnv(ctx, rel)
				for _, x := range []string{"v1", "v2", "v3"} {
					e.put(ctx, x)
				}
				st0, err := e.head(ctx, "v3")
				Expect(err).NotTo(HaveOccurred())
				p := e.sc.spawn("Pv3", func(ctx context.Context) error { return e.del(ctx, "v3", op.DeleteParams{}) })
				Expect(e.sc.past(p, gCalls("bucket_unlink_instance"))).To(BeTrue(), "P's unlink")
				d3 := e.sc.spawn("Dv3", func(ctx context.Context) error { return e.del(ctx, "v3", op.DeleteParams{Expect: st0}) })
				Expect(e.sc.past(d3, gCalls("bucket_unlink_instance"))).To(BeTrue(), "Dv3's unlink")
				Expect(e.holdWrite(ctx, "v3", true)).To(Succeed())
				Expect(e.sc.past(d3, gCalls("bucket_trim_olh_log"))).To(BeTrue(), "Dv3's own replay kept P's removal, refused its own, trimmed")
				recs := e.v23Records()
				var d2 *advActor
				if withD2 {
					d2 = e.sc.spawn("Dv2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
					Expect(e.sc.past(d2, gCalls("bucket_unlink_instance"))).To(BeTrue())
					aw := e.sc.spawn("AWv2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
					e.sc.finish(aw)
					e.sc.finish(d2)
				}
				e.sc.finish(d3)
				mid := e.v23Dump()
				e.sc.finish(p)
				get := e.rest(ctx)
				d2ack := "-"
				if d2 != nil {
					d2ack = advAck(d2.err)
				}
				advOut("V23RC", fmt.Sprintf("C5\t%s\twithD2=%t\tPv3=%s,Dv3=%s,Dv2=%s\trecords-after-Dv3-replay=%s\tbefore-P-check:%s\tGET=%s\tv3:%s\t%s", rel, withD2,
					advAck(p.err), advAck(d3.err), d2ack, recs, mid, get, e.state("v3"), e.invariants()))
			}
		})
	}
})
