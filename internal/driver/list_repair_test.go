//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var (
	completes = cephtap.Calls("bucket_complete_op")
	clears    = cephtap.Calls("bucket_clear_olh")
	suggests  = cephtap.Calls("dir_suggest_changes")
)

// meetings are where a listing meets a key's first PUT, and what it suggests.
var meetings = []struct {
	what string
	at   cephtap.Match
}{
	{"an update suggested once the key's first PUT had written its head", completes},
	{"a removal suggested before the key's first PUT wrote its head", writesDataOp},
}

// A listing repairs a key's plain index entry in the background, so its
// suggestion can land once the key has been deleted, where the class writes it
// over, or removes with it, the version marker the delete left there
// (docs/ceph-upstream-bugs.md, "radosgw's listing repair of a key's plain entry
// lands after a delete and overwrites the version marker").
var _ = Describe("a listing's repair of a plain entry", cephtest.CheckCluster, func() {
	var (
		f    *removalSite
		gw   *driver.Store
		rec  *op.BucketRecord
		oid  string
		null meta.ObjKey
	)
	open := func(ctx context.Context) *driver.Store {
		GinkgoHelper()
		st, err := openOn(ctx, f.c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		return st
	}
	BeforeEach(func(ctx SpecContext) {
		null = meta.ObjKey{Name: "k", Instance: meta.NullInstance}
		f = newRemovalSite(ctx)
		rec = f.create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
		oid = indexShardOID(rec, "k")
		gw = open(ctx)
	})
	put := func(ctx context.Context, st *driver.Store, name, body string) {
		GinkgoHelper()
		_, err := st.PutObject(ctx, rec, meta.ObjKey{Name: name}, strings.NewReader(body), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: int64(len(body))})
		Expect(err).NotTo(HaveOccurred())
		settle(st)
	}
	remove := func(ctx context.Context, st *driver.Store, key meta.ObjKey, p op.DeleteParams) *op.DeleteObjectResult {
		GinkgoHelper()
		p.Again = permitted
		res, err := st.DeleteObject(ctx, rec, key, p)
		Expect(err).NotTo(HaveOccurred())
		settle(st)
		return res
	}
	// shard is the omap and the stats of k's index shard.
	shard := func() (map[string][]byte, map[uint8]rgwcls.CategoryStats) {
		stats := map[uint8]rgwcls.CategoryStats{}
		for category, s := range f.c.Header(rookIndexPool, "", oid).Stats {
			if s != (rgwcls.CategoryStats{}) {
				stats[category] = s
			}
		}
		return maps.Clone(f.c.Object(rookIndexPool, "", oid).Omap), stats
	}
	unchanged := func(omap map[string][]byte, stats map[uint8]rgwcls.CategoryStats) {
		GinkgoHelper()
		nowOmap, nowStats := shard()
		Expect(slices.Sorted(maps.Keys(nowOmap))).To(Equal(slices.Sorted(maps.Keys(omap))), "the index keys")
		Expect(nowOmap).To(Equal(omap))
		Expect(nowStats).To(Equal(stats))
	}
	// before runs do once, ahead of the first op that match takes.
	before := func(match cephtap.Match, do func()) {
		f.c.On(match).Before(func(context.Context, cephtap.Op) { do() }).Send()
	}
	// repaired waits until the suggestions of st's listings are over.
	repaired := func(st *driver.Store) {
		GinkgoHelper()
		Eventually(func() bool { return driver.SuggestionsDoneForTest(st) }).WithTimeout(soon).WithPolling(time.Millisecond).
			Should(BeTrue(), "the listing's suggestions end")
	}
	list := func(ctx context.Context, st *driver.Store) {
		GinkgoHelper()
		Expect(st.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})).Error().NotTo(HaveOccurred())
	}
	// heldSuggestion lists b through a gateway of its own and holds the
	// suggestion that sends until let is called, which returns Ceph's answer
	// once that gateway is done with it.
	heldSuggestion := func(ctx context.Context) (let func() error) {
		GinkgoHelper()
		st := open(ctx)
		gate := f.c.On(suggests).Hold()
		list(ctx, st)
		waits, cancel := context.WithTimeout(ctx, soon)
		defer cancel()
		held := gate.Next(waits)
		return func() error {
			GinkgoHelper()
			held.Send()
			repaired(st)
			return held.Op().Err
		}
	}
	landLateUpdate := func(en rgwcls.DirEntry) {
		GinkgoHelper()
		landUpdateOn(f.c, oid, en)
	}

	for _, met := range meetings {
		what, at := met.what, met.at
		// suggested is k written with a suggestion of its entry held.
		suggested := func(ctx context.Context) (let func() error) {
			GinkgoHelper()
			before(at, func() { let = heldSuggestion(ctx) })
			put(ctx, gw, "k", "new")
			Expect(let).NotTo(BeNil(), "a listing met the PUT")
			return let
		}
		It("changes nothing when "+what+" lands after a DELETE without a version", func(ctx SpecContext) {
			let := suggested(ctx)
			remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
			omap, stats := shard()
			Expect(omap).To(HaveKey("k"), "the version marker")
			err := let()
			unchanged(omap, stats)
			Expect(err).To(MatchError(radosclient.ErrCanceled))
		})
		It("changes nothing when "+what+" lands after a DELETE of the null version", func(ctx SpecContext) {
			let := suggested(ctx)
			remove(ctx, gw, null, op.DeleteParams{})
			err := let()
			Expect(f.listed(ctx)).To(BeEmpty())
			omap, stats := shard()
			Expect(omap).To(BeEmpty())
			Expect(stats).To(BeEmpty())
			Expect(err).To(MatchError(radosclient.ErrCanceled))
		})
		It("changes nothing when "+what+" lands between the unlink of the null version and the clear of its OLH", func(ctx SpecContext) {
			let := suggested(ctx)
			cleared := false
			before(clears, func() {
				cleared = true
				omap, stats := shard()
				err := let()
				unchanged(omap, stats)
				Expect(err).To(MatchError(radosclient.ErrCanceled))
			})
			remove(ctx, gw, null, op.DeleteParams{})
			Expect(cleared).To(BeTrue())
			Expect(f.listed(ctx)).To(BeEmpty())
		})
	}
	It("sends nothing for an entry a DELETE took between the listing's reply and its head check", func(ctx SpecContext) {
		before(completes, func() {
			st := open(ctx)
			sent := len(suggestionsTo(f.c, oid))
			f.c.On(cephtap.Calls("bucket_list"), f.c.At(rookIndexPool, "", oid)).After(func(context.Context, cephtap.Op) {
				before(cephtap.Reads, func() { remove(ctx, f.other, meta.ObjKey{Name: "k"}, op.DeleteParams{}) })
			}).Send()
			list(ctx, st)
			repaired(st)
			Expect(suggestionsTo(f.c, oid)).To(HaveLen(sent))
		})
		put(ctx, gw, "k", "new")
	})
	It("reads the entry it compares before the head", func(ctx SpecContext) {
		var reads []string
		before(completes, func() {
			st := open(ctx)
			sent := f.c.Record(cephtap.Reads)
			list(ctx, st)
			repaired(st)
			for _, o := range sent.Ops() {
				for _, step := range o.Steps() {
					switch step := step.(type) {
					case *radosclient.OmapGetValsByKeysStep:
						reads = append(reads, "entry "+strings.Join(step.Keys, ","))
					case *radosclient.GetXattrsStep:
						reads = append(reads, "head")
					}
				}
			}
		})
		put(ctx, gw, "k", "new")
		Expect(reads).To(Equal([]string{"entry k", "head"}))
	})

	// abandon leaves name with the pending op of a gateway that died after
	// it prepared a PUT and, with head, had written its head.
	abandon := func(ctx context.Context, name string, head bool) {
		GinkgoHelper()
		at := cephtap.Match(writesDataOp)
		if head {
			at = completes
		}
		g := f.c.gateway(ctx, nil)
		g.Tap.On(at).Before(func(context.Context, cephtap.Op) { Expect(g.Tap.Direct.Close()).To(Succeed()) }).Send()
		_, err := g.PutObject(ctx, rec, meta.ObjKey{Name: name}, strings.NewReader("dead"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 4})
		Expect(err == nil).To(Equal(head), "the PUT's answer: %v", err)
		settle(g.Store.Store)
		en, ok := f.c.Entry(rookIndexPool, "", oid, name)
		Expect(ok).To(BeTrue())
		Expect(en.PendingMap).NotTo(BeEmpty())
	}
	// sameShard is n names on k's shard, k first.
	sameShard := func(n int) []string {
		names := []string{"k"}
		for i := 0; len(names) < n; i++ {
			if name := fmt.Sprintf("n%03d", i); indexShardOID(rec, name) == oid {
				names = append(names, name)
			}
		}
		return names
	}
	for _, head := range []bool{true, false} {
		what := "before its head was written"
		if head {
			what = "once its head was written"
		}
		It("repairs an entry a gateway that died left pending "+what+", once the tag timeout is over", func(ctx SpecContext) {
			abandon(ctx, "k", head)
			datePendingBack(f.c, oid, "k")
			list(ctx, gw)
			Eventually(func(g Gomega) {
				en, ok := f.c.Entry(rookIndexPool, "", oid, "k")
				g.Expect(ok).To(Equal(head))
				g.Expect(en.Exists).To(Equal(head))
				g.Expect(en.PendingMap).To(BeEmpty())
			}).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Succeed())
			_, stats := shard()
			want := map[uint8]rgwcls.CategoryStats{}
			if head {
				want[rgwcls.CategoryMain] = rgwcls.CategoryStats{NumEntries: 1, TotalSize: 4, TotalSizeRounded: 4096, ActualSize: 4}
			}
			Expect(stats).To(Equal(want))
		})
	}
	It("repairs a shard's other entries when one changed, and sends that one no more", func(ctx SpecContext) {
		names := sameShard(3)
		for _, name := range names {
			abandon(ctx, name, true)
		}
		datePendingBack(f.c, oid, names...)
		let := heldSuggestion(ctx)
		remove(ctx, f.other, meta.ObjKey{Name: names[1]}, op.DeleteParams{})
		Expect(let()).To(MatchError(radosclient.ErrCanceled))
		for i, name := range names {
			en, ok := f.c.Entry(rookIndexPool, "", oid, name)
			Expect(ok).To(BeTrue(), name)
			Expect(en.PendingMap).To(BeEmpty(), name)
			Expect(en.Exists).To(Equal(i != 1), name)
			wantFlag := uint16(0)
			if i == 1 {
				wantFlag = rgwcls.FlagVerMarker
			}
			Expect(en.Flags&rgwcls.FlagVerMarker).To(BeEquivalentTo(wantFlag), name)
		}
		var sent []string
		for _, s := range suggestionsTo(f.c, oid) {
			sent = append(sent, s.Entry.Key.Name)
		}
		Expect(sent).To(ConsistOf(names[0], names[1], names[2], names[0], names[2]), "both writes' suggestions")
	})
	It("sends a refused write once more alone", func(ctx SpecContext) {
		names := sameShard(3)
		for _, name := range names {
			abandon(ctx, name, true)
		}
		datePendingBack(f.c, oid, names...)
		for _, name := range names[:2] {
			before(suggests, func() { remove(ctx, f.other, meta.ObjKey{Name: name}, op.DeleteParams{}) })
		}
		list(ctx, gw)
		repaired(gw)
		sends := 0
		for _, w := range f.c.WritesTo(rookIndexPool, "", oid) {
			if callsMethod(w.Steps(), "dir_suggest_changes") {
				sends++
			}
		}
		Expect(sends).To(Equal(2))
	})

	// Only a radosgw's write naming a versionId gives a key of such a bucket
	// versions, and with them a version marker.
	Describe("on a bucket never versioned", func() {
		BeforeEach(func(ctx SpecContext) {
			rec.Info.Flags = 0
			Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
			rec = f.record(ctx, f.s)
		})
		version := func(ctx context.Context, name, instance string) {
			GinkgoHelper()
			_, err := f.other.PutObject(ctx, rec, meta.ObjKey{Name: name, Instance: instance}, strings.NewReader("version"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 7})
			Expect(err).NotTo(HaveOccurred())
			settle(f.other)
		}
		for _, met := range meetings {
			what, at := met.what, met.at
			for _, tc := range []struct {
				after string
				write []string // the instances written in order, "" being a DELETE without a version
				left  []string
			}{
				{"a write of a version", []string{"v1"}, []string{"", "v1"}},
				{"a write of a version and a DELETE without one", []string{"v1", ""}, []string{"v1"}},
				{"a write of the version null and a DELETE without one", []string{meta.NullInstance, ""}, nil},
				{"a DELETE without a version and a write of one", []string{"", "v1"}, []string{"v1"}},
			} {
				It("changes nothing when "+what+" lands after "+tc.after, func(ctx SpecContext) {
					var let func() error
					before(at, func() { let = heldSuggestion(ctx) })
					put(ctx, gw, "k", "new")
					Expect(let).NotTo(BeNil(), "a listing met the PUT")
					for _, instance := range tc.write {
						if instance != "" {
							version(ctx, "k", instance)
							continue
						}
						remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
					}
					omap, stats := shard()
					err := let()
					unchanged(omap, stats)
					if _, versions := omap[rgwcls.OLHDataKey("k")]; versions {
						Expect(err).To(MatchError(radosclient.ErrCanceled))
					}
					listed := func() (instances []string) {
						for _, key := range f.listed(ctx) {
							instances = append(instances, key.Instance)
						}
						slices.Sort(instances)
						return instances
					}
					Expect(listed()).To(Equal(tc.left))
					put(ctx, gw, "k", "newer")
					remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
					Expect(listed()).To(Equal(slices.DeleteFunc(slices.Clone(tc.left), func(in string) bool { return in == "" })))
				})
			}
		}
		It("changes nothing when it lands before a DELETE without a version unlinks the null version's marker", func(ctx SpecContext) {
			var let func() error
			before(completes, func() { let = heldSuggestion(ctx) })
			put(ctx, gw, "k", "new")
			version(ctx, "k", "v1")
			landed := false
			before(cephtap.Calls("bucket_unlink_instance"), func() {
				landed = true
				omap, stats := shard()
				err := let()
				unchanged(omap, stats)
				Expect(err).To(MatchError(radosclient.ErrCanceled))
			})
			remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
			Expect(landed).To(BeTrue())
			Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{{Name: "k", Instance: "v1"}}))
		})
		It("changes nothing when its listing read the bucket before versioning was set on it", func(ctx SpecContext) {
			var let func() error
			before(completes, func() { let = heldSuggestion(ctx) })
			put(ctx, gw, "k", "new")
			cur := f.record(ctx, f.s)
			cur.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
			Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
			rec = f.record(ctx, f.s)
			remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
			omap, stats := shard()
			Expect(omap).To(HaveKey("k"), "the version marker")
			err := let()
			unchanged(omap, stats)
			Expect(err).To(MatchError(radosclient.ErrCanceled))
		})
		It("repairs a shard's other entries when a key got a version, and sends that one no more", func(ctx SpecContext) {
			names := sameShard(3)
			for _, name := range names {
				abandon(ctx, name, true)
			}
			datePendingBack(f.c, oid, names...)
			let := heldSuggestion(ctx)
			version(ctx, names[1], "v1")
			Expect(let()).To(MatchError(radosclient.ErrCanceled))
			for i, name := range names {
				en, ok := f.c.Entry(rookIndexPool, "", oid, name)
				Expect(ok).To(BeTrue(), name)
				Expect(en.Exists).To(Equal(i != 1), name)
				Expect(en.PendingMap).To(BeEmpty(), name)
				if i == 1 {
					Expect(en.Flags).To(Equal(rgwcls.FlagVerMarker), name)
				}
			}
			var sent []string
			for _, s := range suggestionsTo(f.c, oid) {
				sent = append(sent, s.Entry.Key.Name)
			}
			Expect(sent).To(ConsistOf(names[0], names[1], names[2], names[0], names[2]), "both writes' suggestions")
		})
	})

	It("costs a listing with nothing to repair, one of a bucket never versioned, and a delete of a key with its head no op", func(ctx SpecContext) {
		reads, writes := f.c.Record(cephtap.Reads), f.c.Record(cephtap.Writes)
		cost := func(do func()) string {
			reads.Clear()
			writes.Clear()
			do()
			repaired(gw)
			settle(gw)
			return fmt.Sprintf("%d reads, %d writes", len(reads.Ops()), len(writes.Ops()))
		}
		list := func(rec *op.BucketRecord, unordered ...bool) func() {
			return func() {
				for _, unordered := range unordered {
					res, err := gw.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10, AllowUnordered: unordered})
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Entries).To(HaveLen(1))
				}
			}
		}
		put(ctx, gw, "k", "new")
		Expect(cost(list(rec, false, true))).To(Equal("22 reads, 0 writes"), "a listing with nothing to repair")
		Expect(cost(func() { remove(ctx, gw, null, op.DeleteParams{}) })).To(Equal("7 reads, 8 writes"), "a DELETE of the null version")
		put(ctx, gw, "k", "new")
		Expect(cost(func() { remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{}) })).To(Equal("6 reads, 7 writes"), "a DELETE without a version")
		remove(ctx, gw, null, op.DeleteParams{})
		abandon(ctx, "k", true)
		datePendingBack(f.c, oid, "k")
		never := *rec
		never.Info.Flags = 0
		Expect(cost(list(&never, false))).To(Equal("12 reads, 1 writes"), "a listing that repairs an entry of a bucket never versioned")
		Expect(suggestionsTo(f.c, oid)).NotTo(BeEmpty())
	})

	written := func(ctx context.Context) rgwcls.DirEntry {
		GinkgoHelper()
		put(ctx, gw, "k", "new")
		en, ok := f.c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(BeTrue())
		return en
	}
	// overMarker leaves k listed with no data by a late update over the
	// marker of a DELETE without a version, and beforeClear by one over
	// the marker a DELETE of the null version is about to clear.
	overMarker := func(ctx context.Context) {
		GinkgoHelper()
		en := written(ctx)
		remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
		landLateUpdate(en)
	}
	beforeClear := func(ctx context.Context) {
		GinkgoHelper()
		en := written(ctx)
		before(clears, func() { landLateUpdate(en) })
		remove(ctx, gw, null, op.DeleteParams{})
	}
	for _, left := range []struct {
		where    string
		dataless func(ctx context.Context)
	}{
		{"over the marker of a DELETE without a version", overMarker},
		{"over the marker a DELETE of the null version was about to clear", beforeClear},
	} {
		where, dataless := left.where, left.dataless
		It("leaves nothing of a key a late update of radosgw's listed "+where+" after one DELETE of its null version", func(ctx SpecContext) {
			dataless(ctx)
			Expect(f.listed(ctx)).To(ContainElement(meta.ObjKey{Name: "k"}))
			Expect(remove(ctx, f.s, null, op.DeleteParams{}).VersionID).To(Equal(meta.NullInstance))
			Expect(f.listed(ctx)).To(BeEmpty())
			omap, stats := shard()
			Expect(omap).To(BeEmpty())
			Expect(stats).To(BeEmpty())
			Expect(f.data(rec)).To(BeEmpty())
		})
		It("removes the bucket of a key a late update of radosgw's listed "+where+" in one purge", func(ctx SpecContext) {
			dataless(ctx)
			Expect(f.removeBucket(ctx, false)).To(Succeed())
			f.gone(ctx, rec)
		})
		It("removes the bucket of a key a late update of radosgw's listed "+where+" in one bypass-gc purge", func(ctx SpecContext) {
			dataless(ctx)
			Expect(f.removeBucket(ctx, true)).To(Succeed())
			f.gone(ctx, rec)
		})
	}
	It("takes a late update of radosgw's with the OLH entry that waits for its clear", func(ctx SpecContext) {
		en := written(ctx)
		held := false
		before(clears, func() {
			held = true
			landLateUpdate(en)
			remove(ctx, f.other, null, op.DeleteParams{})
			omap, stats := shard()
			Expect(omap).To(BeEmpty(), "no marker, and no OLH entry it would stand for")
			Expect(stats).To(BeEmpty())
		})
		remove(ctx, gw, null, op.DeleteParams{})
		Expect(held).To(BeTrue())
		omap, stats := shard()
		Expect(omap).To(BeEmpty())
		Expect(stats).To(BeEmpty())
	})
	for _, dies := range []bool{false, true} {
		how := "goes on"
		if dies {
			how = "never comes"
		}
		It("lists a PUT that a DELETE of the null version overtook over a late update, when the clear of the key's OLH "+how, func(ctx SpecContext) {
			en := written(ctx)
			first := f.c.gateway(ctx, nil)
			first.Tap.On(clears).Before(func(context.Context, cephtap.Op) {
				landLateUpdate(en)
				st := open(ctx)
				// The DELETE runs after the PUT read the key and before its prepare.
				before(cephtap.Calls("bucket_prepare_op"), func() { remove(ctx, f.other, null, op.DeleteParams{}) })
				put(ctx, st, "k", "newer")
				if dies {
					Expect(first.Tap.Direct.Close()).To(Succeed())
				}
			}).Send()
			_, err := first.DeleteObject(ctx, rec, null, op.DeleteParams{})
			if !dies {
				Expect(err).NotTo(HaveOccurred())
			}
			settle(first.Store.Store)
			Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{{Name: "k"}}))
			st, err := f.s.StatObject(ctx, rec, null)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue())
			_, stats := shard()
			Expect(stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(1))
		})
	}
	It("leaves the OLH entry that waits for its clear when the null version's data entry turns up behind it", func(ctx SpecContext) {
		beforeClear(ctx)
		en, ok := f.c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(BeTrue())
		olh := rgwcls.OLHEntry{Key: rgwcls.ObjKey{Name: "k"}, PendingRemoval: true, Epoch: 3, Tag: "tag"}
		data := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)
		f.c.Apply(rookIndexPool, "", oid, func(w *radosclient.WriteOp, r denc.Release) {
			w.OmapSet(map[string][]byte{rgwcls.OLHDataKey("k"): encodeAt(olh, r)})
		})
		var omap map[string][]byte
		var stats map[uint8]rgwcls.CategoryStats
		f.c.On(suggests).Before(func(context.Context, cephtap.Op) {
			f.c.Apply(rookIndexPool, "", oid, func(w *radosclient.WriteOp, r denc.Release) {
				w.OmapSet(map[string][]byte{data: encodeAt(en, r)})
			})
			omap, stats = shard()
		}).After(func(_ context.Context, o cephtap.Op) {
			Expect(o.Err).To(MatchError(radosclient.ErrCanceled))
			unchanged(omap, stats)
		}).Send()
		f.c.On(suggests).After(func(_ context.Context, o cephtap.Op) {
			Expect(o.Err).NotTo(HaveOccurred())
			Expect(f.c.Object(rookIndexPool, "", oid).Omap).To(HaveKey(rgwcls.OLHDataKey("k")))
			marker, ok := f.c.Entry(rookIndexPool, "", oid, "k")
			Expect(ok).To(BeTrue())
			Expect(marker.Flags).To(Equal(rgwcls.FlagVerMarker), "the data entry is reached through the marker alone")
		}).Send()
		sent := f.c.Record(suggests)
		remove(ctx, gw, null, op.DeleteParams{})
		Expect(sent.Ops()).To(HaveLen(2))
	})
	It("reads the key again when its OLH entry changes before the version marker goes back", func(ctx SpecContext) {
		overMarker(ctx)
		var omap map[string][]byte
		var stats map[uint8]rgwcls.CategoryStats
		f.c.On(suggests).Before(func(context.Context, cephtap.Op) {
			olh, ok := f.c.OLHEntry(rookIndexPool, "", oid, "k")
			Expect(ok).To(BeTrue())
			olh.Epoch++
			f.c.Apply(rookIndexPool, "", oid, func(w *radosclient.WriteOp, r denc.Release) {
				w.OmapSet(map[string][]byte{rgwcls.OLHDataKey("k"): encodeAt(olh, r)})
			})
			omap, stats = shard()
		}).After(func(_ context.Context, o cephtap.Op) {
			Expect(o.Err).To(MatchError(radosclient.ErrCanceled))
			unchanged(omap, stats)
		}).Send()
		remove(ctx, gw, null, op.DeleteParams{})
		omap, stats = shard()
		Expect(omap).To(BeEmpty())
		Expect(stats).To(BeEmpty())
	})
	for _, left := range []struct {
		where    string
		dataless func(ctx context.Context)
	}{
		{"beside an OLH entry with a version", overMarker},
		{"beside an OLH entry that waits for its clear", func(ctx context.Context) {
			GinkgoHelper()
			en := written(ctx)
			refused := f.c.On(clears).Every().Refuse(cephtap.EIO)
			Expect(gw.DeleteObject(ctx, rec, null, op.DeleteParams{})).Error().To(HaveOccurred(), "each clear it sent was refused")
			settle(gw)
			refused.Disarm()
			landLateUpdate(en)
		}},
	} {
		It("changes nothing on a shard whose reshard logs its writes, "+left.where, cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			left.dataless(ctx)
			Expect(f.c.Object(rookIndexPool, "", oid).Omap).To(HaveKey(rgwcls.OLHDataKey("k")))
			omap, stats := shard()
			setReshardStatus(ctx, f.c, oid, rgwcls.ReshardInLogRecord)
			_, err := f.s.DeleteObject(ctx, rec, null, op.DeleteParams{})
			Expect(err).To(MatchError(op.ErrSlowDown))
			unchanged(omap, stats)
			setReshardStatus(ctx, f.c, oid, rgwcls.ReshardNone)
			remove(ctx, f.s, null, op.DeleteParams{})
			omap, stats = shard()
			Expect(omap).To(BeEmpty())
			Expect(stats).To(BeEmpty())
		})
	}
	It("logs the removal of a late update in a zone that logs data", func(ctx SpecContext) {
		overMarker(ctx)
		logDataOn(f.c)
		st := open(ctx)
		Expect(st.Zone().LogData).To(BeTrue())
		remove(ctx, st, null, op.DeleteParams{})
		sent := suggestionsTo(f.c, oid)
		Expect(sent).NotTo(BeEmpty())
		Expect(sent[len(sent)-1]).To(And(HaveField("Op", rgwcls.SuggestRemove), HaveField("Log", true)))
	})
	It("removes the data of a null version whose head has no ETag", func(ctx SpecContext) {
		put(ctx, gw, "k", "new")
		f.c.Edit(testDataPool, "", f.data(rec)[0], func(o *cephstate.Object) { delete(o.Xattrs, meta.AttrETag) })
		sent := len(suggestionsTo(f.c, oid))
		remove(ctx, gw, null, op.DeleteParams{})
		Expect(suggestionsTo(f.c, oid)).To(HaveLen(sent), "its entry is not one without data")
		Expect(f.data(rec)).To(BeEmpty())
		omap, stats := shard()
		Expect(omap).To(BeEmpty())
		Expect(stats).To(BeEmpty())
	})
	It("answers a DELETE of the null version whose condition only the entry without data met 412, with the entry gone", func(ctx SpecContext) {
		overMarker(ctx)
		_, err := f.s.DeleteObject(ctx, rec, null, op.DeleteParams{Again: permitted, IfMatch: `"` + md5hex("new") + `"`})
		Expect(err).To(MatchError(op.ErrPreconditionFailed))
		Expect(f.listed(ctx)).To(HaveLen(1), "the null delete marker is what is left")
		_, stats := shard()
		Expect(stats).To(BeEmpty())
	})
	It("puts no version marker back once the OLH it stood for is cleared", func(ctx SpecContext) {
		en := written(ctx)
		cleared := f.c.On(clears).Hold()
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			remove(ctx, gw, null, op.DeleteParams{})
		}()
		waits, cancel := context.WithTimeout(ctx, soon)
		defer cancel()
		held := cleared.Next(waits)
		landLateUpdate(en)
		before(suggests, func() {
			held.Send()
			Eventually(cleared.Hits).WithTimeout(soon).WithPolling(time.Millisecond).Should(Equal(1), "the clear lands")
		})
		remove(ctx, f.other, null, op.DeleteParams{})
		Eventually(done).WithTimeout(soon).Should(BeClosed())
		omap, stats := shard()
		Expect(omap).To(BeEmpty())
		Expect(stats).To(BeEmpty())
	})
	It("keeps a PUT that lands before the version marker would go back", func(ctx SpecContext) {
		en := written(ctx)
		before(clears, func() {
			landLateUpdate(en)
			st := open(ctx)
			var omap map[string][]byte
			var stats map[uint8]rgwcls.CategoryStats
			f.c.On(suggests).Before(func(context.Context, cephtap.Op) {
				put(ctx, f.other, "k", "newer")
				omap, stats = shard()
			}).After(func(_ context.Context, o cephtap.Op) {
				Expect(o.Err).To(MatchError(radosclient.ErrCanceled))
				unchanged(omap, stats)
			}).Send()
			remove(ctx, st, null, op.DeleteParams{})
		})
		remove(ctx, gw, null, op.DeleteParams{})
	})
	It("takes a late update of radosgw's for a caller that read no null version", func(ctx SpecContext) {
		overMarker(ctx)
		st, err := f.s.StatObject(ctx, rec, null)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeFalse())
		remove(ctx, f.s, null, op.DeleteParams{Expect: st})
		omap, stats := shard()
		Expect(omap).To(BeEmpty())
		Expect(stats).To(BeEmpty())
	})
	It("takes a late update of radosgw's and the null delete marker below it, and keeps the key's named version", func(ctx SpecContext) {
		en := written(ctx)
		remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
		on := *rec
		on.Info.Flags &^= meta.BucketVersionsSuspended
		v1 := meta.ObjKey{Name: "k", Instance: meta.NewInstance()}
		_, err := gw.PutObject(ctx, &on, v1, strings.NewReader("v1"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 2})
		Expect(err).NotTo(HaveOccurred())
		settle(gw)
		_, was := shard()
		landLateUpdate(en)
		Expect(remove(ctx, f.s, null, op.DeleteParams{}).DeleteMarker).To(BeTrue(), "the null version is the delete marker")
		Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{v1}))
		_, stats := shard()
		Expect(stats).To(Equal(was))
		marker, ok := f.c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(BeTrue())
		Expect(marker.Flags).To(Equal(rgwcls.FlagVerMarker))
		Expect(marker.Exists).To(BeFalse())
		put(ctx, gw, "k", "after")
		Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{{Name: "k"}, v1}), "the key takes a null write as before")
	})
	It("takes a late update of radosgw's whose ETag a DELETE of the null version names", func(ctx SpecContext) {
		beforeClear(ctx)
		_, err := f.s.DeleteObject(ctx, rec, null, op.DeleteParams{IfMatch: `"` + md5hex("other") + `"`})
		Expect(err).To(MatchError(op.ErrPreconditionFailed))
		Expect(f.listed(ctx)).NotTo(BeEmpty())
		remove(ctx, f.s, null, op.DeleteParams{IfMatch: `"` + md5hex("new") + `"`})
		omap, stats := shard()
		Expect(omap).To(BeEmpty())
		Expect(stats).To(BeEmpty())
	})
	It("keeps a PUT under way on a key listed without data from being taken for one", func(ctx SpecContext) {
		beforeClear(ctx)
		sent := len(suggestionsTo(f.c, oid))
		met := false
		before(writesDataOp, func() {
			met = true
			_, err := f.other.DeleteObject(ctx, rec, null, op.DeleteParams{Again: permitted})
			Expect(err).NotTo(HaveOccurred())
		})
		put(ctx, gw, "k", "newer")
		Expect(met).To(BeTrue())
		Expect(suggestionsTo(f.c, oid)).To(HaveLen(sent), "no removal of the entry the PUT prepared")
	})
	It("starts a DELETE of the null version again when the entry it found without data changed", func(ctx SpecContext) {
		beforeClear(ctx)
		raced := false
		before(suggests, func() {
			raced = true
			put(ctx, f.other, "k", "newer")
		})
		remove(ctx, gw, null, op.DeleteParams{})
		Expect(raced).To(BeTrue(), "the DELETE took the entry")
		Expect(f.listed(ctx)).To(BeEmpty())
		Expect(f.data(rec)).To(BeEmpty())
		omap, stats := shard()
		Expect(omap).To(BeEmpty())
		Expect(stats).To(BeEmpty())
	})
})
