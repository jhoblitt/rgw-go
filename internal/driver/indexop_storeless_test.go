package driver_test

import (
	"context"
	"maps"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// rookIndexPool is the index pool of the zone seedRookZone seeds for the
// store "ceph-objectstore".
const rookIndexPool = "ceph-objectstore.rgw.buckets.index"

// testBucket is a Rook-shaped bucket record "plain" with the given id and
// shard count at index generation 0.
func testBucket(id string, shards uint32) *op.BucketRecord {
	info := meta.NewBucketInfo()
	info.Bucket = meta.BucketID{Name: "plain", Marker: id, ID: id}
	info.Owner = meta.UserOwner(meta.UserID{ID: "alice"})
	info.PlacementRule = meta.PlacementRule{Name: "default-placement"}
	info.Layout = meta.NewBucketLayout()
	info.Layout.Current.Layout.Normal.NumShards = shards
	return &op.BucketRecord{Info: info}
}

// seedShards creates the shards of rec's current index generation with
// empty headers.
func seedShards(c cluster, rec *op.BucketRecord) {
	gen := rec.Info.Layout.Current
	for i := range max(gen.Layout.Normal.NumShards, 1) {
		seedShardHeader(c, rookIndexPool, rec.Info.IndexShardOID(gen, i), rgwcls.DirHeader{Stats: map[uint8]rgwcls.CategoryStats{}})
	}
}

// seedRecordInstance stores rec's bucket instance in the domain root, where
// a reshard's refresh reads it.
func seedRecordInstance(c cluster, rec *op.BucketRecord) {
	seedInstance(c, rec.Info, nil, meta.ObjVersion{Ver: 1, Tag: "instance"})
}

// indexShardOID is the oid of the current generation's shard that holds name.
func indexShardOID(rec *op.BucketRecord, name string) string {
	sh, _ := meta.IndexShard(name, rec.Info.Layout.Current.Layout.Normal.NumShards)
	return rec.Info.IndexShardOID(rec.Info.Layout.Current, sh)
}

// resharded is rec resharded in place: the same instance at its next index
// generation.
func resharded(rec *op.BucketRecord) *op.BucketRecord {
	next := testBucket(rec.Info.Bucket.ID, rec.Info.Layout.Current.Layout.Normal.NumShards)
	next.Info.Layout.Current.Gen = rec.Info.Layout.Current.Gen + 1
	return next
}

// nextGeneration is rec resharded in place, its shards seeded and its
// instance stored.
func nextGeneration(c cluster, rec *op.BucketRecord) *op.BucketRecord {
	next := resharded(rec)
	seedShards(c, next)
	seedRecordInstance(c, next)
	return next
}

// commitReshardBefore makes a reshard of rec commit just before the next
// write to rec's shard of name, after its writer found that shard. Before
// that write the instance moves to the next index generation, whose shards
// are seeded and whose shard of name takes the old shard's entries, and the
// old shard is removed, as commit_reshard removes it in a zone that logs no
// data. It returns the resharded record.
func commitReshardBefore(c cluster, rec *op.BucketRecord, name string) *op.BucketRecord {
	next := resharded(rec)
	oid, nextOID := indexShardOID(rec, name), indexShardOID(next, name)
	beforeWriteOn(c, rookIndexPool, "", oid, func(old *stored) {
		beforeWriteOn(c, rookIndexPool, "", oid, nil)
		seedShards(c, next)
		if len(old.Omap) > 0 {
			editOn(c, rookIndexPool, "", nextOID, func(o *stored) { maps.Copy(o.Omap, old.Omap) })
		}
		seedRecordInstance(c, next)
		c.Remove(rookIndexPool, "", oid)
	})
	return next
}

// setReshardStatus sets a shard header's reshard status with a write op, so
// the change takes the cluster's lock while the driver runs.
func setReshardStatus(ctx context.Context, c cluster, oid string, status uint8) {
	GinkgoHelper()
	p, err := c.Pool(ctx, rookIndexPool, "")
	Expect(err).NotTo(HaveOccurred())
	w := radosclient.NewWriteOp()
	rgwcls.SetBucketResharding(w, rgwcls.InstanceEntry{ReshardStatus: status}, denc.Squid)
	_, err = p.Write(ctx, oid, w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
}

// execIn decodes the input of a write's step i, an exec of method.
func execIn[T any](w written, i int, method string, dec func(*denc.Decoder) T) T {
	GinkgoHelper()
	steps := w.Steps()
	Expect(len(steps)).To(BeNumerically(">", i))
	step, ok := steps[i].(*radosclient.ExecStep)
	Expect(ok).To(BeTrue(), "step %d is %T", i, steps[i])
	Expect(step.Method).To(Equal(method))
	d := denc.NewDecoder(step.In)
	v := dec(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return v
}

// newIndexCluster is a cluster with the classes the index specs need and
// the zone seedRookZone seeds.
func newIndexCluster() *fakerados.Cluster {
	c := driver.NewCluster()
	c.RegisterClass("version", fakerados.VersionClass(), fakerados.VersionWriteMethods...)
	c.RegisterClass("user", fakerados.UserClass(), fakerados.UserWriteMethods...)
	c.RegisterClassMethods("rgw", fakerados.RGWClass(), fakerados.RGWMethods, fakerados.RGWWriteMethods)
	seedRookZone(c, "ceph-objectstore", true)
	return c
}
