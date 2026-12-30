//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"strings"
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
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const (
	cloudClass = "CLOUDY"
	// longAgo is a lifecycle Date every object is past.
	longAgo = "2020-01-01T00:00:00.000Z"
)

// datedTo is the enabled rule that moves every object to class now.
func datedTo(class string) lifecycle.Rule {
	return lifecycle.Rule{ID: "move", Status: "Enabled", Transitions: map[string]lifecycle.Transition{class: {Date: longAgo, StorageClass: class}}}
}

// lcSite is a site with the bucket "plain", its store and its lifecycle worker,
// whose key is "k".
type lcSite struct {
	c     *site
	s     *driver.Store
	h     *driver.LCHarness
	rec   *op.BucketRecord
	key   meta.ObjKey
	shard string
}

func newLCSite(ctx context.Context) *lcSite {
	GinkgoHelper()
	f := &lcSite{c: newPutSite(ctx), key: meta.ObjKey{Name: "k"}}
	editRoot(f.c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
		p.PeriodConfig.BucketQuota = meta.Quota{MaxSize: -1, MaxObjects: -1}
	})
	var err error
	f.s, err = openOn(ctx, f.c, map[string]string{"rgw_lc_debug_interval": "3600", "rgw_lc_max_objs": "1"}, driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	f.h = f.s.LCHarnessForTest(time.Now)
	f.rec = f.bucket(ctx, "plain")
	f.shard = indexShardOID(f.rec, f.key.Name)
	return f
}

func (f *lcSite) bucket(ctx context.Context, name string) *op.BucketRecord {
	GinkgoHelper()
	rec, err := f.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: name, Owner: attrsOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(attrsOwner, "Alice"))}, Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	return rec
}

func (f *lcSite) put(ctx context.Context, data string) {
	GinkgoHelper()
	_, err := f.s.PutObject(ctx, f.rec, f.key, strings.NewReader(data), op.PutParams{Attrs: attrsWithACL(attrsOwner), Size: int64(len(data))})
	Expect(err).NotTo(HaveOccurred())
	settle(f.s)
}

// rules makes rule the bucket's only one, and its lifecycle entry new.
func (f *lcSite) rules(ctx context.Context, rule lifecycle.Rule) {
	GinkgoHelper()
	rec, err := f.s.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	Expect(f.s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
	Expect(f.s.SetEntry(ctx, rec)).To(Succeed())
}

func (f *lcSite) headOID() string { return f.rec.Info.Bucket.Marker + "_" + f.key.Name }

func (f *lcSite) head() *cephstate.Object {
	GinkgoHelper()
	return f.c.Object(testDataPool, "", f.headOID())
}

func (f *lcSite) stat(ctx context.Context) *op.ObjectState {
	GinkgoHelper()
	st, err := f.s.StatObject(ctx, f.rec, f.key)
	Expect(err).NotTo(HaveOccurred())
	return st
}

func (f *lcSite) entry() rgwcls.DirEntry {
	GinkgoHelper()
	settle(f.s)
	en, ok := f.c.Entry(rookIndexPool, "", f.shard, f.key.Name)
	Expect(ok).To(BeTrue(), "the index entry of %s", f.key.Name)
	return en
}

// listed is the category and the storage class the index has for the key.
func (f *lcSite) listed() []any {
	GinkgoHelper()
	m := f.entry().Meta
	return []any{m.Category, m.StorageClass}
}

// cloudState is an object as a radosgw leaves it once a lifecycle rule moved
// its data to a cloud
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3506-L3582 at v20.2.4),
// or once a restore brought it back
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5650-L5729 at v20.2.4).
type cloudState struct {
	what string
	tier string // the manifest's, "" for an object that is the cluster's again
	data bool   // whether the cluster has the data
	// attrs are the restore's.
	attrs    map[string][]byte
	category uint8
	class    string // the entry's
}

func restoring(status meta.RestoreStatus) map[string][]byte {
	return map[string][]byte{meta.AttrRestoreStatus: {byte(status)}}
}

func restoredFor(kind byte) map[string][]byte {
	attrs := restoring(meta.CloudRestored)
	attrs[meta.AttrRestoreType] = []byte{kind}
	attrs[meta.AttrStorageClass] = []byte(meta.StorageClassStandard)
	return attrs
}

func restoredForDays() map[string][]byte {
	at := denc.NewEncoder()
	at.Time(time.Now().Add(24 * time.Hour))
	attrs := restoredFor(1)
	attrs[meta.AttrCloudTierStorageClass] = []byte(cloudClass)
	attrs[meta.AttrRestoreExpiryDate], attrs[meta.AttrDeleteAt] = at.Bytes(), at.Bytes()
	return attrs
}

func inCloud(tier string) cloudState {
	return cloudState{what: "in " + tier, tier: tier, category: rgwcls.CategoryCloudTiered, class: cloudClass}
}

// restores are the states only a Tentacle radosgw makes.
func restores() []cloudState {
	stub := inCloud(meta.TierTypeCloudS3)
	failed, running := stub, stub
	failed.what, failed.attrs = "that a restore failed for", restoring(meta.RestoreFailed)
	running.what, running.attrs = "being restored", restoring(meta.RestoreAlreadyInProgress)
	return []cloudState{failed, running, {
		what: "restored for a time", tier: meta.TierTypeCloudS3, data: true, attrs: restoredForDays(),
		category: rgwcls.CategoryCloudTiered, class: cloudClass,
	}, {
		what: "restored for good", data: true, attrs: restoredFor(2), category: rgwcls.CategoryMain, class: meta.StorageClassStandard,
	}}
}

// store makes the key's object and its entry state's.
func (f *lcSite) store(state cloudState) {
	GinkgoHelper()
	f.c.Edit(testDataPool, "", f.headOID(), func(o *cephstate.Object) {
		d := denc.NewDecoder(o.Xattrs[meta.AttrManifest])
		m := meta.DecodeManifest(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		if state.tier != "" {
			tier := meta.NewObjTier()
			tier.Name, tier.Tier.TierType, tier.Tier.StorageClass = cloudClass, state.tier, cloudClass
			if !state.data {
				placement := m.TailPlacement
				m = meta.NewManifest()
				m.Obj = meta.Obj{Bucket: f.rec.Info.Bucket, Key: f.key}
				m.HeadPlacementRule, m.TailPlacement = f.rec.Info.PlacementRule, placement
				o.Data = nil
				o.Xattrs[meta.AttrStorageClass] = []byte(cloudClass)
			}
			m.TierType, m.TierConfig = state.tier, tier
		}
		o.Xattrs[meta.AttrManifest] = encodeAt(m, f.s.Release())
		maps.Copy(o.Xattrs, state.attrs)
	})
	en := f.entry()
	en.Meta.Category, en.Meta.StorageClass = state.category, state.class
	if !state.data {
		en.Meta.Size, en.Meta.AccountedSize = 0, 0
	}
	f.c.PutEntry(rookIndexPool, "", f.shard, f.key.Name, en)
}

// attrChanges are the requests that change an object's attrs, by what they set.
var attrChanges = map[string]func() map[string][]byte{
	"tags": func() map[string][]byte {
		var set tags.Set
		Expect(set.Add("a", "b", tags.MaxObjectTags)).To(Succeed())
		return map[string][]byte{tags.Attr: encode(set)}
	},
	"an ACL": func() map[string][]byte {
		return map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(attrsOwner, "Alice Renamed"))}
	},
	"a retention": func() map[string][]byte {
		return map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: time.Now().Add(time.Hour)})}
	},
}

// rgw-go moves nothing to a cloud (docs/exclusions.md, "Cloud transition and
// restore"). A radosgw on the zone does, and leaves an empty head that alone
// names the object there.
var _ = Describe("an object a radosgw moved to a cloud", cephtest.CheckCluster, func() {
	const body = "the only copy of it is in the cloud"
	var f *lcSite
	BeforeEach(func(ctx SpecContext) { f = newLCSite(ctx) })

	It("is left there by lifecycle once its tags were set, as radosgw's own transition left it", func(ctx SpecContext) {
		cloud := f.bucket(ctx, "cloud")
		f.put(ctx, body)
		gw, _ := startRadosgw(ctx, f.c)
		tier := func(zg *meta.ZoneGroup) {
			t := zg.PlacementTargets["default-placement"]
			to := meta.NewZoneGroupPlacementTier()
			to.TierType, to.StorageClass, to.RetainHeadObject = meta.TierTypeCloudS3, cloudClass, true
			to.S3.Endpoint, to.S3.Key.ID, to.S3.Key.Secret, to.S3.TargetPath = gw.URL, "ALICE", "secret", "cloud"
			t.TierTargets = map[string]meta.ZoneGroupPlacementTier{cloudClass: to}
			zg.PlacementTargets["default-placement"] = t
		}
		editRoot(f.c, meta.ZoneGroupInfoOID("zg-ceph-objectstore"), meta.DecodeZoneGroup, tier)
		editRoot(f.c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			zg := p.PeriodMap.ZoneGroups["zg-ceph-objectstore"]
			tier(&zg)
			p.PeriodMap.ZoneGroups["zg-ceph-objectstore"] = zg
		})
		f.rules(ctx, datedTo(cloudClass))
		Expect(radosgwLCPass(ctx, f.c)).To(HaveLen(1), "radosgw's pass over the bucket")
		Expect(f.listed()).To(Equal([]any{rgwcls.CategoryCloudTiered, cloudClass}), "the entry radosgw's transition left")
		st := f.stat(ctx)
		Expect([]any{st.Size, st.Manifest.TierType}).To(Equal([]any{uint64(0), meta.TierTypeCloudS3}), "the head it left")
		moved, err := f.s.ListObjects(ctx, cloud, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(moved.Entries).To(HaveLen(1), "the object in the cloud")

		Expect(f.s.SetObjectAttrs(ctx, st, attrChanges["tags"](), nil)).To(Succeed())
		Expect(f.listed()).To(Equal([]any{rgwcls.CategoryCloudTiered, cloudClass}), "after the tags")
		f.rules(ctx, datedTo("COLD"))
		f.h.Pass(ctx)
		after := f.stat(ctx)
		Expect(after.Manifest.TierType).To(Equal(meta.TierTypeCloudS3), "the head names the object in the cloud")
		Expect(after.Manifest.TierConfig).To(Equal(st.Manifest.TierConfig))
	})

	for name, change := range attrChanges {
		for _, state := range append([]cloudState{inCloud(meta.TierTypeCloudS3), inCloud(meta.TierTypeCloudS3Glacier)}, restores()...) {
			labels := Label()
			if state.attrs != nil {
				labels = cephtest.On(denc.Tentacle)
			}
			It(fmt.Sprintf("keeps its entry when a request sets %s on one %s", name, state.what), labels, func(ctx SpecContext) {
				f.put(ctx, body)
				f.store(state)
				want := f.entry().Meta
				Expect(f.s.SetObjectAttrs(ctx, f.stat(ctx), change(), nil)).To(Succeed())
				got := f.entry().Meta
				Expect([]any{got.Category, got.StorageClass, got.Size}).To(Equal([]any{want.Category, want.StorageClass, want.Size}))
			})
		}
	}

	for _, state := range append([]cloudState{inCloud(meta.TierTypeCloudS3), inCloud(meta.TierTypeCloudS3Glacier)}, restores()[:3]...) {
		// A restore is Tentacle's, but a head that says so is left alone by either.
		for _, sound := range []bool{true, false} {
			entry := "its sound entry"
			if !sound {
				entry = "an entry that names an ordinary object"
			}
			It(fmt.Sprintf("is left as it is by a rule that moves everything, %s, over %s", state.what, entry), func(ctx SpecContext) {
				f.put(ctx, body)
				f.store(state)
				if !sound {
					en := f.entry()
					en.Meta.Category = rgwcls.CategoryMain
					f.c.PutEntry(rookIndexPool, "", f.shard, f.key.Name, en)
				}
				before := f.head()
				f.rules(ctx, datedTo("COLD"))
				f.h.Pass(ctx)
				after := f.head()
				Expect(after.Version).To(Equal(before.Version), "writes to the head")
				Expect(after.Xattrs).To(Equal(before.Xattrs))
				Expect(poolObjects(ctx, f.c, coldPool, "")).To(BeEmpty())
			})
		}
	}

	It("is moved by a rule once it was restored for good", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		f.put(ctx, body)
		f.store(restores()[3])
		f.rules(ctx, datedTo("COLD"))
		f.h.Pass(ctx)
		Expect(f.listed()).To(Equal([]any{rgwcls.CategoryMain, "COLD"}))
		var b bytes.Buffer
		Expect(f.s.ReadObject(ctx, f.stat(ctx), op.ByteRange{Length: uint64(len(body))}, &b)).To(Succeed())
		Expect(b.String()).To(Equal(body))
	})

	It("keeps its category when a listing repairs an entry a dead gateway left pending", func(ctx SpecContext) {
		f.put(ctx, body)
		f.store(inCloud(meta.TierTypeCloudS3))
		en := f.entry()
		en.PendingMap = []rgwcls.PendingEntry{{Tag: "dead", Info: rgwcls.PendingInfo{Timestamp: time.Now().Add(-24 * time.Hour), Op: uint8(rgwcls.OpAdd)}}}
		f.c.PutEntry(rookIndexPool, "", f.shard, f.key.Name, en)
		res, err := f.s.ListObjects(ctx, f.rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(HaveExactElements(HaveField("Category", rgwcls.CategoryCloudTiered)))
		settleSuggestions(f.s)
		Expect(f.entry().PendingMap).To(BeEmpty(), "the repair landed")
		Expect(f.listed()).To(Equal([]any{rgwcls.CategoryCloudTiered, cloudClass}))
	})
})
