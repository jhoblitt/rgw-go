package driver_test

import (
	"math"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// The owners the bucket specs create for.
var (
	aliceOwner = meta.UserOwner(meta.UserID{ID: "alice"})
	bobOwner   = meta.UserOwner(meta.UserID{ID: "bob"})
)

var _ = Describe("the layout of a new bucket with more shards than meta.ShardsMax", func() {
	const (
		oneTooMany = meta.ShardsMax + 1
		many       = 70000
	)
	// stored is l as release r's radosgw reads it back from the instance.
	stored := func(l meta.BucketLayout, r denc.Release) meta.BucketLayout {
		GinkgoHelper()
		d := denc.NewDecoder(encodeAt(l, r))
		got := meta.DecodeBucketLayout(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		return got
	}

	// radosgw bounds neither count when it creates a bucket
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L2790-L2796 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L2905-L2914 at v20.2.4).
	DescribeTable("keeps the configured count, in the index and in its log",
		func(r denc.Release, zone, override, want uint32) {
			l := stored(driver.DefaultLayoutForTest(zone, override, meta.IndexNormal), r)
			Expect(l.Current.Layout.Normal.NumShards).To(Equal(want))
			Expect(l.Logs).To(HaveLen(1))
			Expect(l.Logs[0].Layout.InIndex.Layout).To(Equal(l.Current.Layout.Normal), "the in-index log's shards are the index's")
		},
		Entry("the zone's, on Squid", denc.Squid, uint32(oneTooMany), uint32(0), uint32(oneTooMany)),
		Entry("the zone's, on Tentacle", denc.Tentacle, uint32(oneTooMany), uint32(0), uint32(oneTooMany)),
		Entry("the option's over the zone's, on Squid", denc.Squid, uint32(11), uint32(many), uint32(many)),
		Entry("the option's over the zone's, on Tentacle", denc.Tentacle, uint32(11), uint32(many), uint32(many)),
	)

	DescribeTable("puts every key's entry, and its log, on a shard object that creation makes and that a listing and a removal name",
		func(r denc.Release, shards uint32) {
			info := meta.BucketInfo{Bucket: meta.BucketID{Name: "b", ID: "id"}}
			info.Layout = stored(driver.DefaultLayoutForTest(shards, 0, meta.IndexNormal), r)
			gen := info.Layout.Current
			made := map[string]bool{}
			for _, oid := range driver.ShardOIDsForTest(&info) {
				made[oid] = true
			}
			Expect(made).To(HaveLen(int(shards)), "one object a shard")
			highest := uint32(0)
			for _, hash := range []uint32{
				0, 1, meta.ShardsMax - 1, meta.ShardsMax, meta.ShardsMax + 1, many - 1, many, many + 1,
				math.MaxInt32, math.MaxInt32 + 1, math.MaxUint32 / meta.ShardsMax * meta.ShardsMax, math.MaxUint32 - 1, math.MaxUint32,
			} {
				shard := meta.ShardsMod(hash, gen.Layout.Normal.NumShards)
				Expect(shard).To(BeNumerically("<", meta.ShardsMax), "hash %d", hash)
				Expect(made).To(HaveKey(info.IndexShardOID(gen, shard)), "hash %d", hash)
				Expect(meta.ShardsMod(hash, info.Layout.Logs[0].Layout.InIndex.Layout.NumShards)).To(Equal(shard), "the log of hash %d", hash)
				highest = max(highest, shard)
			}
			Expect(highest).To(BeEquivalentTo(meta.ShardsMax-1), "the last shard a key reaches; those past it stay empty")
		},
		Entry("one too many, on Squid", denc.Squid, uint32(oneTooMany)),
		Entry("one too many, on Tentacle", denc.Tentacle, uint32(oneTooMany)),
		Entry("thousands too many, on Squid", denc.Squid, uint32(many)),
		Entry("thousands too many, on Tentacle", denc.Tentacle, uint32(many)),
	)
})
