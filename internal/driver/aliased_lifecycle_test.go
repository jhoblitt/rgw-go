//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/lifecycle/lifecyclefakes"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// noncurrentExpiry is an enabled rule removing the noncurrent versions filter
// takes a day after they became noncurrent.
func noncurrentExpiry(filter lifecycle.Filter) lifecycle.Rule {
	return lifecycle.Rule{ID: "noncurrent", Status: "Enabled", Filter: filter, NoncurExpiration: lifecycle.Expiration{Days: "1"}}
}

// A lifecycle pass takes no action on a version at an instance that names
// none, and says so in the log.
var _ = Describe("a lifecycle pass over a version whose id holds an underscore", cephtest.CheckCluster, func() {
	const day = 10 * time.Second // rgw_lc_debug_interval
	var (
		c     *site
		clk   *specClock
		s     *driver.Store
		h     *driver.LCHarness
		notes *lifecyclefakes.FakeNotifier
		logs  *gbytes.Buffer
	)
	open := func(ctx context.Context, rel denc.Release) {
		GinkgoHelper()
		logs = gbytes.NewBuffer()
		DeferCleanup(driver.CaptureDebugLog(logs))
		c = newPutSite(ctx)
		editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			p.PeriodConfig.BucketQuota = meta.Quota{MaxSize: -1, MaxObjects: -1}
		})
		clk = &specClock{t: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
		var err error
		s, err = openOn(ctx, c, map[string]string{"rgw_lc_debug_interval": "10", "rgw_lc_max_objs": "1", "rgw_lc_max_wp_worker": "1", "rgw_cache_enabled": "false"}, driver.Options{Release: &rel})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, clk.Now)
		h = s.LCHarnessForTest(clk.Now)
		notes = &lifecyclefakes.FakeNotifier{}
		h.SetNotifier(notes)
	}
	reload := func(ctx context.Context) *op.BucketRecord {
		GinkgoHelper()
		rec, err := s.GetBucket(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		return rec
	}
	create := func(ctx context.Context, flags uint32, rule lifecycle.Rule) *op.BucketRecord {
		GinkgoHelper()
		rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "b", Owner: attrsOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(attrsOwner, "Alice"))}, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
		rec = reload(ctx)
		rec.Info.Flags |= flags
		Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
		Expect(s.SetEntry(ctx, rec)).To(Succeed())
		return reload(ctx)
	}
	put := func(ctx context.Context, rec *op.BucketRecord, instance string, body []byte) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: "k", Instance: instance}, bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(attrsOwner), Size: int64(len(body))})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
	}
	const (
		enabled = uint32(meta.BucketVersioned)
		skipped = `a version id holding an underscore names no version; answering as a version that does not exist","bucket":"b","key":"k","instance":"x_y"`
		unread  = `lifecycle could not read an expired object again; it stays",.*"key":"k","instance":"x_y"`
	)

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		DescribeTable("skips it on "+rel.String()+", and says so in the log", cephtest.On(rel),
			func(ctx SpecContext, flags uint32, current bool, rule lifecycle.Rule, line string) {
				for _, aliased := range []bool{false, true} {
					open(ctx, rel)
					rec := create(ctx, flags, rule)
					put(ctx, rec, writableInstance, bytes.Repeat([]byte("d"), 6<<20))
					if !current {
						clk.Advance(time.Second)
						put(ctx, rec, "newer", []byte("newer"))
					}
					v := keep(ctx, s, rec)
					if aliased {
						aliasVersions(c)
					}
					clk.Advance(2 * day)
					h.Pass(ctx)
					settle(s)
					if !aliased {
						Expect(notes.NotifyCallCount()+strings.Count(string(logs.Contents()), "lifecycle transitioned")).To(BeNumerically(">", 0),
							"the same pass acts on a version whose id holds none")
						continue
					}
					Expect(notes.NotifyCallCount()).To(BeZero(), "no action is taken")
					v.expectWhole(c)
					res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
					Expect(err).NotTo(HaveOccurred())
					want := 1
					if !current {
						want = 2
					}
					Expect(res.Entries).To(HaveLen(want), "and none is written")
					Expect(res.Entries[want-1].Key).To(Equal(aliasedKey))
					Expect(logs).To(gbytes.Say(line))
				}
			},
			Entry("a noncurrent version's expiration", enabled, false, noncurrentExpiry(lifecycle.Filter{}), skipped),
			Entry("a noncurrent version's transition", enabled, false, noncurrentTo("move", "COLD"), skipped),
			Entry("the current version's transition", enabled, true, transitionTo("move", "k", "COLD"), skipped),
			Entry("the current version's expiration", enabled, true, expireRule("expire", "k"), unread),
			Entry("the current version's expiration on a bucket never versioned", uint32(0), true, expireRule("expire", "k"), skipped),
			Entry("a noncurrent version's expiration under a size filter", enabled, false, noncurrentExpiry(lifecycle.Filter{SizeGT: "100"}), skipped),
			Entry("the current version's expiration on a suspended bucket", enabled|meta.BucketVersionsSuspended, true, expireRule("expire", "k"), unread),
		)

		It("aborts an expired upload of its key on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
			open(ctx, rel)
			rec := create(ctx, enabled, lifecycle.Rule{ID: "abort", Status: "Enabled", MPExpiration: lifecycle.Expiration{Days: "1"}})
			up, err := s.CreateUpload(ctx, rec, meta.ObjKey{Name: "k"}, op.UploadParams{Owner: attrsOwner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(attrsOwner)})
			Expect(err).NotTo(HaveOccurred())
			put(ctx, rec, writableInstance, bytes.Repeat([]byte("d"), 6<<20))
			v := keep(ctx, s, rec)
			aliasVersions(c)
			clk.Advance(2 * day)
			h.Pass(ctx)
			settle(s)
			Expect(c.Object(extraPoolName, "", rec.Info.Bucket.Marker+"_"+meta.ObjKey{Name: meta.MultipartMetaName("k", up.ID), NS: meta.NSMultipart}.OID())).To(BeNil(), "the upload is gone")
			v.expectWhole(c)
		})
	}
})
