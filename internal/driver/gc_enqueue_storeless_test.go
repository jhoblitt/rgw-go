package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
)

var _ = Describe("gcShard", func() {
	DescribeTable("is RGWGC::tag_index",
		func(maxObjs, tag string, want int) {
			Expect(driver.GCShardUnder(conf(map[string]string{"rgw_gc_max_objs": maxObjs}), tag)).To(Equal(want))
		},
		// XXH64 with seed 8675309
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.h#L27),
		// from ceph's src/xxHash: "" 0xef287162ccb95a3a, "tx-old\x00" 0xcfbf586c12d844fb,
		// "tx-put\x00" 0xf69706c59eddf022, the 57-byte transaction tag 0x5c08d368a6c0f208;
		// rgw_shards_mod keeps the low 32 bits. A modulo over the whole hash gives 24, 27, 0
		// and 19 for the 32-shard rows, and the tag without its NUL, "tx-old", is shard 15.
		Entry("an empty tag", "32", "", 13),
		Entry("a write tag with its NUL", "32", "tx-old\x00", 14),
		Entry("another write tag with its NUL", "32", "tx-put\x00", 24),
		Entry("a radosgw transaction id, longer than one 32-byte stripe", "32", "tx00000a1b2c3d4e5f6a7b8-0068d7a1b2-4155-ceph-objectstore\x00", 8),
		Entry("above 7877 shards the second prime reduces", "7878", "tx-old\x00", 864),
		Entry("at rgw_shards_max the low 32 bits modulo 65521", "65521", "tx00000a1b2c3d4e5f6a7b8-0068d7a1b2-4155-ceph-objectstore\x00", 47070),
	)
})
