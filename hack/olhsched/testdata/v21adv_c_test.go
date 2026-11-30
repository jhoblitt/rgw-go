package driver_test

// V21 adversarial harness, parts C, D and E: random interleavings with a
// tally of what each leaves, mixed-gateway replays against the radosgw
// model, and logs longer than a page. Copied beside the driver's specs by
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

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

func advSeeds() uint64 {
	if n, err := strconv.ParseUint(os.Getenv("V21ADV_SEEDS"), 10, 64); err == nil && n > 0 {
		return n
	}
	return 300
}

// advFamily is a set of actors over versions v1 and v2 of k, v2 the
// contested one, and with third a newer v3 above it.
type advFamily struct {
	name   string
	third  bool
	actors func(e *advEnv) (deletes []*advActor, hold *advActor)
}

var advFamilies = []advFamily{
	{
		name: "F1 lifecycle expiry + attr write + client delete",
		actors: func(e *advEnv) ([]*advActor, *advActor) {
			lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			d := e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
			return []*advActor{lc, d}, nil
		},
	},
	{
		name: "F2 lock bucket: two client deletes + attr write",
		actors: func(e *advEnv) ([]*advActor, *advActor) {
			a := e.sc.spawn("Da", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, true) })
			b := e.sc.spawn("Db", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, true) })
			e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			return []*advActor{a, b}, nil
		},
	},
	{
		name: "F3 lifecycle expiry + attr write + DeleteObjects[v2 skip-update, then v1]",
		actors: func(e *advEnv) ([]*advActor, *advActor) {
			lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			var first error
			m := e.sc.spawn("MULTI", func(ctx context.Context) error {
				first = e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true})
				_ = e.del(ctx, "v1", op.DeleteParams{})
				return first
			})
			return []*advActor{lc, m}, nil
		},
	},
	{
		name: "F7 lifecycle expiry + attr write + DeleteObjects[v2 skip-update, 40 steps on other entries, then v1]",
		actors: func(e *advEnv) ([]*advActor, *advActor) {
			lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			m := e.sc.spawn("MULTI", func(ctx context.Context) error {
				first := e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true})
				for range 40 {
					_, _ = e.head(ctx, "v1")
				}
				_ = e.del(ctx, "v1", op.DeleteParams{})
				return first
			})
			return []*advActor{lc, m}, nil
		},
	},
	{
		name: "F4 lock bucket: two client deletes + legal hold",
		actors: func(e *advEnv) ([]*advActor, *advActor) {
			a := e.sc.spawn("Da", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, true) })
			b := e.sc.spawn("Db", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, true) })
			h := e.sc.spawn("HOLD", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", true) })
			return []*advActor{a, b}, h
		},
	},
	{
		name: "F5 lifecycle expiry + two attr writes + two client deletes",
		actors: func(e *advEnv) ([]*advActor, *advActor) {
			lc := e.sc.spawn("LC", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			e.sc.spawn("AW1", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
			d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
			return []*advActor{lc, d1, d2}, nil
		},
	},
}

var _ = Describe("V21ADV C: random interleavings", func() {
	It("tallies what each family leaves", func(ctx SpecContext) {
		seeds := advSeeds()
		for _, f := range advFamilies {
			for _, third := range []bool{false, true} {
				tally := map[string]int{}
				first := map[string]uint64{}
				counts := map[string]int{}
				for seed := range seeds {
					e := newAdvEnv(ctx, denc.Squid)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					if third {
						e.put(ctx, "v3")
					}
					deletes, hold := f.actors(e)
					e.sc.random(rand.New(rand.NewPCG(seed, 2026)))
					get := e.rest(ctx)
					class, inv := e.classify("v2"), e.invariants()
					var acks []string
					acked := false
					for _, a := range e.sc.actors {
						acks = append(acks, a.name+"="+advAck(a.err))
					}
					for _, d := range deletes {
						acked = acked || d.err == nil
					}
					var verdict []string
					switch {
					case acked && class == "KEPT":
						verdict = append(verdict, "LOST-DELETE")
					case !acked && class != "KEPT":
						verdict = append(verdict, "REMOVED-UNACKED")
					}
					if strings.HasPrefix(class, "BROKEN") || inv != "-" {
						verdict = append(verdict, "BROKEN-STATE")
					}
					if hold != nil && hold.err == nil && class != "KEPT" {
						verdict = append(verdict, "LOCKED-VERSION-REMOVED")
					}
					if len(verdict) == 0 {
						verdict = []string{"ok"}
					}
					for _, v := range verdict {
						counts[v]++
					}
					key := strings.Join([]string{strings.Join(verdict, "+"), strings.Join(acks, ","), "v2:" + class, inv, get}, "\t")
					if _, ok := first[key]; !ok {
						first[key] = seed
					}
					tally[key]++
				}
				name := fmt.Sprintf("%s [v2 %s]", f.name, map[bool]string{false: "current", true: "noncurrent"}[third])
				var cs []string
				for _, k := range slices.Sorted(maps.Keys(counts)) {
					cs = append(cs, fmt.Sprintf("%s=%d", k, counts[k]))
				}
				advOut("C-summary", fmt.Sprintf("tree=%s\t%s\truns=%d\t%s", advTree(), name, seeds, strings.Join(cs, " ")))
				for _, k := range slices.Sorted(maps.Keys(tally)) {
					advOut("C", fmt.Sprintf("%s\t%s\truns=%d\tfirst-seed=%d", name, k, tally[k], first[k]))
				}
			}
		}
	})
})

// snapshot is k's index and OLH state, for comparing two environments.
func (e *advEnv) snapshot() string {
	var b strings.Builder
	for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
		fmt.Fprintf(&b, "list{%s@%d flags=%#x exists=%t size=%d} ", advInst(en.Key.Instance), en.VersionedEpoch, en.Flags, en.Exists, en.Meta.Size)
	}
	for _, x := range e.known {
		if en, ok := e.c.InstanceEntry(rookIndexPool, "", e.shard, rgwcls.ObjKey{Name: "k", Instance: x}); ok {
			fmt.Fprintf(&b, "inst{%s@%d flags=%#x exists=%t pending=%d} ", x, en.VersionedEpoch, en.Flags, en.Exists, len(en.PendingMap))
		}
		if v := e.ver(x); v.head {
			fmt.Fprintf(&b, "head{%s} ", x)
		}
	}
	if oe, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k"); ok {
		fmt.Fprintf(&b, "olh-entry{%s epoch=%d exists=%t dm=%t pending-removal=%t log=%d} ", advInst(oe.Key.Instance), oe.Epoch, oe.Exists, oe.DeleteMarker, oe.PendingRemoval, len(oe.PendingLog))
	}
	target, removed, st := e.olh()
	ver := ""
	if o := e.c.Object(testDataPool, "", e.olhOID); o != nil {
		ver = string(o.Xattrs[meta.AttrOLHVer])
	}
	fmt.Fprintf(&b, "olh-head{%s %s dm=%t ver=%s} ", st, advInst(target), removed, ver)
	st2 := e.c.Header(rookIndexPool, "", e.shard).Stats[rgwcls.CategoryMain]
	fmt.Fprintf(&b, "stats{entries=%d size=%d}", st2.NumEntries, st2.TotalSize)
	return b.String()
}

var _ = Describe("V21ADV D: mixed gateways", func() {
	unlinkOp := gCalls("bucket_unlink_instance")
	readLogOp := gCalls("bucket_read_olh_log")

	// relistShape leaves the log a delete's removal of v2 and then a link of
	// v2 make, REMOVE_INSTANCE then LINK_OLH, with an rgw-go replay of the
	// key parked before its read of the log. Re-run 1: at 1531d9e rgw-go's
	// relist no longer writes that log (it gives way, or its link's compare
	// refuses), so the shape is built from the one rgw-go link that still
	// can: a DeleteObjects entry's unlink, answered with its replay left to a
	// later one, then the link a CompleteMultipartUpload retry sends. The
	// first actor is that replay, where it was the relisting delete.
	relistShape := func(ctx context.Context, e *advEnv) (d1, d2 *advActor) {
		GinkgoHelper()
		e.put(ctx, "v1")
		e.put(ctx, "v2")
		d2 = e.sc.spawn("D2skip", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true}) })
		e.sc.finish(d2)
		Expect(d2.err).NotTo(HaveOccurred())
		Expect(e.s.SetOLHForTest(ctx, e.rec, e.v("v2"), driver.OLHLink{KeepVersion: true, SkipUpdate: true})).To(Succeed())
		d1 = e.sc.spawn("REPLAY", func(ctx context.Context) error {
			head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
			if err != nil {
				return err
			}
			return e.s.UpdateOLHForTest(ctx, e.rec, head)
		})
		Expect(e.sc.until(d1, readLogOp)).To(BeTrue())
		return d1, d2
	}
	out := func(ctx context.Context, e *advEnv, name, log, note string, actors ...*advActor) {
		var acks []string
		for _, a := range actors {
			acks = append(acks, a.name+"="+advAck(a.err))
		}
		get := e.rest(ctx)
		class, data, inv := e.classify("v2"), e.ver("v2").data, e.invariants()
		advOut("D", strings.Join([]string{name, strings.Join(acks, ","), "v2:" + class, "v2-data=" + data, inv, get, "log-before-replay=" + log, note, e.probePut(ctx)}, "\t"))
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		sfx := "@" + rel.String()

		It("D1: radosgw replays the log rgw-go's relist wrote, on "+rel.String(), func(ctx SpecContext) {
			e := newAdvEnv(ctx, rel)
			d1, d2 := relistShape(ctx, e)
			log := e.logString()
			err := e.rgwUpdateOLH(ctx)
			e.sc.finish(d1)
			out(ctx, e, "D1"+sfx, log, "radosgw-replay="+advAck(err), d1, d2)
		})

		It("D2: a log radosgw wrote, a delete's removal then a write of the same version id, on "+rel.String(), func(ctx SpecContext) {
			for _, order := range []string{"rgw-go-replays", "radosgw-replays"} {
				for _, early := range []bool{false, true} {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					d := e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
					rw := newRGWWriter(e.c, e.s, e.rec, rel, "v2")
					headWrite := func() {
						rw.Prepare(ctx)
						p, err := e.c.Pool(ctx, testDataPool, "")
						Expect(err).NotTo(HaveOccurred())
						w := radosclient.NewWriteOp()
						w.WriteFull([]byte("NEW-v2"))
						w.SetXattr(meta.AttrIDTag, []byte("newtag-v2"))
						w.SetXattr(meta.AttrETag, []byte("etag-v2"))
						rw.headVer, err = p.Write(ctx, instanceHeadOID(e.v("v2")), w, radosclient.OpFlagNone)
						Expect(err).NotTo(HaveOccurred())
						rw.Complete(ctx)
					}
					if early {
						headWrite()
					}
					Expect(e.sc.past(d, unlinkOp)).To(BeTrue())
					if !early {
						headWrite()
					}
					rw.ReadHead(ctx)
					rw.InitRetrying(ctx)
					rw.Link(ctx)
					log := e.logString()
					var rerr error
					if order == "radosgw-replays" {
						rerr = e.rgwUpdateOLH(ctx)
						e.sc.finish(d)
					} else {
						e.sc.finish(d)
						rerr = e.rgwUpdateOLH(ctx)
					}
					out(ctx, e, fmt.Sprintf("D2/%s/write-before-unlink=%t%s", order, early, sfx), log, "PUT(v2)=OK,radosgw-replay="+advAck(rerr), d)
				}
			}
		})

		It("D3: both gateways replay the relist's log at once, on "+rel.String(), func(ctx SpecContext) {
			// rgw-go has read the log and decided; radosgw's whole replay
			// runs before rgw-go's head op.
			e := newAdvEnv(ctx, rel)
			d1, d2 := relistShape(ctx, e)
			log := e.logString()
			Expect(e.sc.until(d1, gApply)).To(BeTrue(), "rgw-go's replay is before its head op")
			err := e.rgwUpdateOLH(ctx)
			e.sc.finish(d1)
			out(ctx, e, "D3/radosgw-inside-rgw-go"+sfx, log, "radosgw-replay="+advAck(err), d1, d2)

			// radosgw has read the log and is about to remove the version;
			// rgw-go's whole replay runs first.
			e = newAdvEnv(ctx, rel)
			d1, d2 = relistShape(ctx, e)
			log = e.logString()
			rg := e.sc.spawn("RGW", e.rgwUpdateOLH)
			Expect(e.sc.until(rg, gRemoves(instanceHeadOID(e.v("v2"))))).To(BeTrue(), "radosgw's replay is before its removal")
			e.sc.finish(d1)
			e.sc.finish(rg)
			out(ctx, e, "D3/rgw-go-inside-radosgw"+sfx, log, "", d1, d2, rg)
		})

		It("D4: the state a kept version is left in, against a write of that version after the delete, on "+rel.String(), func(ctx SpecContext) {
			kept := newAdvEnv(ctx, rel)
			kept.put(ctx, "v1")
			kept.put(ctx, "v2")
			d := kept.sc.spawn("D", func(ctx context.Context) error { return kept.del(ctx, "v2", op.DeleteParams{}) })
			Expect(kept.sc.past(d, unlinkOp)).To(BeTrue())
			Expect(kept.s.SetOLHForTest(ctx, kept.rec, kept.v("v2"), driver.OLHLink{KeepVersion: true, SkipUpdate: true})).To(Succeed())
			kept.sc.finish(d)
			kept.rest(ctx)

			ref := newAdvEnv(ctx, rel)
			ref.put(ctx, "v1")
			ref.put(ctx, "v2")
			Expect(ref.del(ctx, "v2", op.DeleteParams{})).To(Succeed())
			ref.settle()
			ref.put(ctx, "v2")
			ref.rest(ctx)

			a, b := kept.snapshot(), ref.snapshot()
			advOut("D", fmt.Sprintf("D4%s\tsame=%t\tkept: %s\tkept-inv=%s\treference: %s\treference-inv=%s", sfx, a == b, a, kept.invariants(), b, ref.invariants()))

			// A radosgw-shaped write of another version over the kept state,
			// where the replay kept the version.
			if kept.classify("v2") != "KEPT" {
				advOut("D", fmt.Sprintf("D4-then-radosgw-write%s\tskipped: v2 is %s", sfx, kept.classify("v2")))
				return
			}
			newRGWWriter(kept.c, kept.s, kept.rec, rel, "v8").Run(ctx)
			kept.known = append(kept.known, "v8")
			get := kept.rest(ctx)
			advOut("D", fmt.Sprintf("D4-then-radosgw-write%s\t%s\t%s\t%s", sfx, kept.snapshot(), kept.invariants(), get))
		})
	}
})

// advPaged seeds k with an OLH head and an OLH entry whose pending log is
// log, its last epoch the entry's, as the paged specs of olh_test.go do.
func (e *advEnv) advPaged(log map[uint64][]rgwcls.OLHLogEntry, nullData string) {
	const tag = "pagespagespagespagespagespages00"
	last := slices.Max(slices.Collect(maps.Keys(log)))
	tail := log[last][len(log[last])-1]
	e.c.Object(rookIndexPool, "", e.shard).Omap[rgwcls.OLHDataKey("k")] = encode(rgwcls.OLHEntry{
		Key: tail.Key, Epoch: last, PendingLog: log, Tag: tag, Exists: true, DeleteMarker: tail.DeleteMarker,
	})
	e.c.Put(testDataPool, "", e.olhOID, []byte(nullData))
	o := e.c.Object(testDataPool, "", e.olhOID)
	o.Xattrs[meta.AttrOLHIDTag] = []byte(tag)
	o.Xattrs[meta.AttrOLHVer] = []byte{}
	if nullData != "" {
		o.Xattrs[meta.AttrETag] = []byte("etag-null")
	}
}

func advFiller(from, to uint64) map[uint64][]rgwcls.OLHLogEntry {
	log := map[uint64][]rgwcls.OLHLogEntry{}
	for epoch := from; epoch <= to; epoch++ {
		log[epoch] = []rgwcls.OLHLogEntry{{Epoch: epoch, Op: rgwcls.OLHOpLinkOLH, OpTag: fmt.Sprintf("op%06d", epoch), Key: rgwcls.ObjKey{Name: "k", Instance: fmt.Sprintf("v%06d", epoch)}}}
	}
	return log
}

func advEntry(epoch uint64, n int, o rgwcls.OLHLogOp, instance string, dm bool) rgwcls.OLHLogEntry {
	return rgwcls.OLHLogEntry{Epoch: epoch, Op: o, OpTag: fmt.Sprintf("x%06d.%d", epoch, n), Key: rgwcls.ObjKey{Name: "k", Instance: instance}, DeleteMarker: dm}
}

var _ = Describe("V21ADV E: logs longer than a page", func() {
	trimOp := gCalls("bucket_trim_olh_log")

	It("E1: a static log's replay removes what the whole log says, wherever its pages fall", func(ctx SpecContext) {
		r := rand.New(rand.NewPCG(5, 21))
		insts := []string{"va", "vb", ""}
		runs, bad := 0, 0
		for i := range 60 {
			e := newAdvEnv(ctx, denc.Squid)
			e.write(ctx, "va")
			e.write(ctx, "vb")
			log := advFiller(2, 2060)
			n := 2 + r.IntN(7)
			for j := range n {
				var epoch uint64
				switch r.IntN(4) {
				case 0:
					epoch = uint64(995 + r.IntN(12))
				case 1:
					epoch = uint64(1995 + r.IntN(12))
				default:
					epoch = uint64(2 + r.IntN(2050))
				}
				inst := insts[r.IntN(len(insts))]
				var en rgwcls.OLHLogEntry
				switch x := r.IntN(10); {
				case x < 5:
					en = advEntry(epoch, j, rgwcls.OLHOpRemoveInstance, inst, false)
				case x < 9:
					en = advEntry(epoch, j, rgwcls.OLHOpLinkOLH, inst, false)
				default:
					en = advEntry(epoch, j, rgwcls.OLHOpLinkOLH, inst, true)
				}
				log[epoch] = append(log[epoch], en)
			}
			e.advPaged(log, "null-data")
			head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
			Expect(err).NotTo(HaveOccurred())
			Expect(e.s.UpdateOLHForTest(ctx, e.rec, head)).To(Succeed())
			e.settle()
			removed := specDrop(log, advTree() != "main")
			for _, x := range insts {
				want := !slices.Contains(removed, advInst(x))
				var got bool
				if x == "" {
					got = len(e.c.Object(testDataPool, "", e.olhOID).Data) > 0
				} else {
					got = e.ver(x).head
				}
				runs++
				if got != want {
					bad++
					var es []string
					for _, ep := range slices.Sorted(maps.Keys(log)) {
						for _, en := range log[ep] {
							if strings.HasPrefix(en.OpTag, "x") {
								es = append(es, fmt.Sprintf("%d:%s", ep, advLogString(map[uint64][]rgwcls.OLHLogEntry{ep: {en}})))
							}
						}
					}
					advOut("E", fmt.Sprintf("E1-MISMATCH\tlog=%d\tinstance=%s\tkept=%t\twhole-log-spec-kept=%t\t%s", i, advInst(x), got, want, strings.Join(es, " ")))
				}
			}
		}
		advOut("E", fmt.Sprintf("E1\ttree=%s\tlogs=60\tversion-checks=%d\tmismatches=%d", advTree(), runs, bad))
	})

	// staleNull: three pages. REMOVE of the null version sits on page 2. A
	// null write, its data in the OLH head and its LINK_OLH at a fresh epoch
	// on page 3, lands after page 1's apply and before page 2 is read. With
	// early, page 1 holds an unpaired removal of a named version, the usual
	// page of a log of deletes.
	staleNull := func(ctx context.Context, early bool) string {
		e := newAdvEnv(ctx, denc.Squid)
		e.write(ctx, "vdead")
		log := advFiller(2, 2050)
		if early {
			log[500] = append(log[500], advEntry(500, 0, rgwcls.OLHOpRemoveInstance, "vdead", false))
		}
		log[1500] = append(log[1500], advEntry(1500, 0, rgwcls.OLHOpRemoveInstance, "", false))
		e.advPaged(log, "old-null-data")
		r := e.sc.spawn("REPLAY", func(ctx context.Context) error {
			head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
			if err != nil {
				return err
			}
			return e.s.UpdateOLHForTest(ctx, e.rec, head)
		})
		Expect(e.sc.past(r, trimOp)).To(BeTrue(), "page 1 applied and trimmed")
		// The null write: its head write, then its link at the next epoch.
		oe, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k")
		Expect(ok).To(BeTrue())
		oe.Epoch = 2051
		oe.Key = rgwcls.ObjKey{Name: "k"}
		oe.PendingLog[2051] = []rgwcls.OLHLogEntry{advEntry(2051, 0, rgwcls.OLHOpLinkOLH, "", false)}
		e.c.Object(rookIndexPool, "", e.shard).Omap[rgwcls.OLHDataKey("k")] = encode(oe)
		o := e.c.Object(testDataPool, "", e.olhOID)
		o.Data = []byte("NEW-null-data")
		o.Xattrs[meta.AttrETag] = []byte("etag-new-null")
		e.sc.finish(r)
		e.ac.sc.Store(nil)
		e.settle()
		o = e.c.Object(testDataPool, "", e.olhOID)
		target, _, st := e.olh()
		data, ver := "(no olh head)", ""
		if o != nil {
			data, ver = string(o.Data), string(o.Xattrs[meta.AttrOLHVer])
		}
		return fmt.Sprintf("replay=%s\tolh=%s:%s\tolh.ver=%s\tnull-data-in-head=%q", advAck(r.err), st, advInst(target), ver, data)
	}

	It("E2: a null write that links during a multi-page pass", func(ctx SpecContext) {
		advOut("E", "E2/named-removal-on-page-1\t"+staleNull(ctx, true))
		advOut("E", "E2/no-earlier-removal\t"+staleNull(ctx, false))
	})

	It("E3: a named version linked again during a multi-page pass", func(ctx SpecContext) {
		e := newAdvEnv(ctx, denc.Squid)
		e.write(ctx, "va")
		e.write(ctx, "vb")
		log := advFiller(2, 2050)
		log[500] = append(log[500], advEntry(500, 0, rgwcls.OLHOpRemoveInstance, "va", false))
		log[1500] = append(log[1500], advEntry(1500, 0, rgwcls.OLHOpRemoveInstance, "vb", false))
		e.advPaged(log, "")
		r := e.sc.spawn("REPLAY", func(ctx context.Context) error {
			head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
			if err != nil {
				return err
			}
			return e.s.UpdateOLHForTest(ctx, e.rec, head)
		})
		Expect(e.sc.past(r, trimOp)).To(BeTrue())
		oe, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k")
		Expect(ok).To(BeTrue())
		oe.Epoch = 2051
		oe.Key = rgwcls.ObjKey{Name: "k", Instance: "vb"}
		oe.PendingLog[2051] = []rgwcls.OLHLogEntry{advEntry(2051, 0, rgwcls.OLHOpLinkOLH, "vb", false)}
		e.c.Object(rookIndexPool, "", e.shard).Omap[rgwcls.OLHDataKey("k")] = encode(oe)
		e.sc.finish(r)
		e.ac.sc.Store(nil)
		e.settle()
		target, _, st := e.olh()
		advOut("E", fmt.Sprintf("E3\treplay=%s\tolh=%s:%s\tvb-head=%t\tvb-instance-entry=%t", advAck(r.err), st, advInst(target), e.ver("vb").head, e.ver("vb").inst))
	})

	It("E4: the read-ahead's cost over a log of deletes", func(ctx SpecContext) {
		e := newAdvEnv(ctx, denc.Squid)
		log := advFiller(2, 2)
		for epoch := uint64(3); epoch <= 5000; epoch++ {
			log[epoch] = []rgwcls.OLHLogEntry{advEntry(epoch, 0, rgwcls.OLHOpRemoveInstance, fmt.Sprintf("gone%06d", epoch), false)}
		}
		log[5001] = advFiller(5001, 5001)[5001]
		e.advPaged(log, "")
		e.c.ResetCounters()
		reads := 0
		e.c.BeforeRead(rookIndexPool, "", e.shard, func() { reads++ })
		head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
		Expect(err).NotTo(HaveOccurred())
		Expect(e.s.UpdateOLHForTest(ctx, e.rec, head)).To(Succeed())
		e.c.BeforeRead(rookIndexPool, "", e.shard, nil)
		advOut("E", fmt.Sprintf("E4\ttree=%s\tepochs=5000\tpages=6\tshard-reads=%d", advTree(), reads))
	})
})
