//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// radosgwDay is a lifecycle day of a radosgw that shares a spec's shard, its
// debug interval: longer than a spec, so that no day ends but by nextLCDay.
const radosgwDay = time.Hour

// lcRadosgw is c for a radosgw-admin with the one lifecycle shard of the specs
// and their day.
type lcRadosgw struct{ c *site }

func (r lcRadosgw) Args() []string {
	return append(r.c.Args(), "--rgw-lc-max-objs=1", "--rgw-lc-debug-interval=3600")
}

// lcHead is the head of the zone's first lifecycle shard.
func lcHead(ctx context.Context, c *site) rgwcls.LCHead {
	GinkgoHelper()
	pool, err := c.Pool(ctx, rookLCPool, rookLCNS)
	Expect(err).NotTo(HaveOccurred())
	r := radosclient.NewReadOp()
	res := rgwcls.LCGetHead(r)
	_, err = pool.Read(ctx, "lc.0", r, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
	head, err := res.Result()
	Expect(err).NotTo(HaveOccurred())
	return head
}

// nextLCDay takes a day off the times that the first shard's entries and its
// head hold.
func nextLCDay(ctx context.Context, c *site) {
	GinkgoHelper()
	const day = uint64(radosgwDay / time.Second)
	past := func(at uint64) uint64 { return at - min(at, day) }
	pool, err := c.Pool(ctx, rookLCPool, rookLCNS)
	Expect(err).NotTo(HaveOccurred())
	w, head := radosclient.NewWriteOp(), lcHead(ctx, c)
	head.StartDate, head.ShardRolloverDate = past(head.StartDate), past(head.ShardRolloverDate)
	rgwcls.LCPutHead(w, head)
	for _, e := range lcEntries(c) {
		e.StartTime = past(e.StartTime)
		rgwcls.LCSetEntry(w, e)
	}
	_, err = pool.Write(ctx, "lc.0", w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
}

// radosgwLCPass runs radosgw's own pass over the zone's one lifecycle shard,
// the release's "radosgw-admin lc process", which claims or skips one entry a
// call. It returns the keys of the entries radosgw completed, in its order. It
// ends once the head is back at no entry, or after a call that changed nothing.
func radosgwLCPass(ctx context.Context, c *site) []string {
	GinkgoHelper()
	stored := func() map[string][]byte { return c.Object(rookLCPool, rookLCNS, "lc.0").Omap }
	var done []string
	for {
		entries, head := stored(), lcHead(ctx, c)
		rgwpause.Admin(ctx, lcRadosgw{c}, "lc", "process")
		after, now := stored(), lcHead(ctx, c)
		for _, key := range slices.Sorted(maps.Keys(after)) {
			if bytes.Equal(after[key], entries[key]) {
				continue
			}
			if e := rgwcls.DecodeLCEntry(denc.NewDecoder(after[key])); e.Status == rgwcls.LCStatusComplete {
				done = append(done, key)
			}
		}
		if now.Marker == "" || maps.EqualFunc(after, entries, bytes.Equal) && now == head {
			return done
		}
	}
}

// These specs of the worker have a radosgw's pass beside rgw-go's, which needs
// a zone and buckets that both can load, so they are not in lc_worker_test.go,
// whose package cannot import a site.
var _ = Describe("the lifecycle worker", cephtest.CheckCluster, func() {
	var (
		c *site
		s *driver.Store
		h *driver.LCHarness
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		tier := func(zg *meta.ZoneGroup) {
			t := zg.PlacementTargets["default-placement"]
			t.TierTargets = map[string]meta.ZoneGroupPlacementTier{"CLOUDY": {TierType: meta.TierTypeCloudS3, StorageClass: "CLOUDY"}}
			zg.PlacementTargets["default-placement"] = t
		}
		editRoot(c, meta.ZoneGroupInfoOID("zg-ceph-objectstore"), meta.DecodeZoneGroup, tier)
		editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			zg := p.PeriodMap.ZoneGroups["zg-ceph-objectstore"]
			tier(&zg)
			p.PeriodMap.ZoneGroups["zg-ceph-objectstore"] = zg
		})
		var err error
		s, err = openOn(ctx, c, map[string]string{"rgw_lc_debug_interval": "3600", "rgw_lc_max_objs": "1"}, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		h = s.LCHarnessForTest(time.Now)
	})
	// bucket makes the bucket name with a rule for its objects, its entry
	// uninitial, and returns the entry's key.
	bucket := func(ctx context.Context, name string, rule lifecycle.Rule) string {
		GinkgoHelper()
		rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: attrsOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(attrsOwner, "Alice"))}, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
		Expect(s.SetEntry(ctx, rec)).To(Succeed())
		return ":" + name + ":" + rec.Info.Bucket.Marker
	}
	// inPairForm stores the entry under key as the pair<string, int> of
	// bucket and status that releases through v15.2.4 stored.
	inPairForm := func(ctx context.Context, key string) {
		GinkgoHelper()
		pool, err := c.Pool(ctx, rookLCPool, rookLCNS)
		Expect(err).NotTo(HaveOccurred())
		pair := denc.NewEncoder()
		pair.String(key)
		pair.U32(rgwcls.LCStatusFailed)
		w := radosclient.NewWriteOp()
		w.OmapSet(map[string][]byte{key: pair.Bytes()})
		_, err = pool.Write(ctx, "lc.0", w, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
	}
	statuses := func() map[string]uint32 {
		GinkgoHelper()
		out := map[string]uint32{}
		for k, e := range lcEntries(c) {
			out[k] = e.Status
		}
		return out
	}
	const uninitial, complete = rgwcls.LCStatusUninitial, rgwcls.LCStatusComplete

	Describe("the head rule", func() {
		It("follows the head radosgw's worker moves past an entry rgw-go refuses", func(ctx SpecContext) {
			cloud := expireRule("cloud", "")
			cloud.Transitions = map[string]lifecycle.Transition{"CLOUDY": {Days: "30", StorageClass: "CLOUDY"}}
			a, e, z := bucket(ctx, "bucket-a", expireRule("expire", "")), bucket(ctx, "bucket-e", cloud), bucket(ctx, "bucket-z", expireRule("expire", ""))
			set := c.Record(cephtap.Calls("lc_set_entry"))
			h.Pass(ctx)
			Expect(statuses()).To(Equal(map[string]uint32{a: complete, e: uninitial, z: complete}))
			Expect(set.Ops()).To(HaveLen(4), "A and Z, each claimed once and completed")
			Expect(lcHead(ctx, c).Marker).To(Equal(e))

			Expect(radosgwLCPass(ctx, c)).To(Equal([]string{e}), "radosgw claims E, and skips Z, done this interval")
			Expect(lcHead(ctx, c)).To(HaveField("Marker", ""), "and moves the head to the end")

			nextLCDay(ctx, c)
			before := lcEntries(c)
			set.Clear()
			h.Pass(ctx)
			after := lcEntries(c)
			Expect(set.Ops()).To(HaveLen(4), "A and Z once more")
			Expect(after[a].StartTime).To(BeNumerically(">", before[a].StartTime))
			Expect(after[z].StartTime).To(BeNumerically(">", before[z].StartTime))
			Expect(after[e]).To(Equal(before[e]))
			Expect(lcHead(ctx, c).Marker).To(Equal(e), "rgw-go starts the shard over from the head radosgw left, and keeps the head at E")
		})
	})

	Describe("a pair-form entry", func() {
		var a, p, z string
		BeforeEach(func(ctx SpecContext) {
			a, p, z = bucket(ctx, "bucket-a", expireRule("expire", "")), bucket(ctx, "bucket-p", expireRule("expire", "")), bucket(ctx, "bucket-z", expireRule("expire", ""))
			inPairForm(ctx, p)
		})

		It("is rewritten as an entry when the head reaches it, so a pass processes A, P and Z, and radosgw's next pass does not stall", func(ctx SpecContext) {
			h.Pass(ctx)
			Expect(statuses()).To(Equal(map[string]uint32{a: complete, p: complete, z: complete}))
			nextLCDay(ctx, c)
			Expect(radosgwLCPass(ctx, c)).To(Equal([]string{a, p, z}))
			Expect(time.Unix(int64(lcHead(ctx, c).ShardRolloverDate), 0)).To(BeTemporally("~", time.Now(), radosgwDay/2), "radosgw reaches the shard's end")
		})

		It("stalls radosgw's pass, without the rewrite, at the entry before it", func(ctx SpecContext) {
			Expect(radosgwLCPass(ctx, c)).To(BeEmpty())
			entries := c.Object(rookLCPool, rookLCNS, "lc.0").Omap
			Expect(rgwcls.DecodeLCEntry(denc.NewDecoder(entries[a])).Status).To(Equal(rgwcls.LCStatusProcessing), "claimed, its head never moved")
			Expect(rgwcls.DecodeLCEntry(denc.NewDecoder(entries[z])).Status).To(Equal(uninitial))
		})
	})
})
