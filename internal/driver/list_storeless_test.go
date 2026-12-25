package driver_test

import (
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/driver/driverfakes"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// keys is the names of the listed entries, in listing order.
func keys(entries []op.ObjectEntry) []string {
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		names = append(names, e.Key.Name)
	}
	return names
}

var _ = Describe("ListObjects over a store that reads no heads", func() {
	// No store answers so any more: every one reads its heads itself.
	It("keeps an entry and sends nothing when the object store is not implemented yet", func(ctx SpecContext) {
		c := newIndexCluster()
		s, err := driver.Open(ctx, c, conf(nil), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(s.Close)
		rec := testBucket("zone-ceph-objectstore.4157.1", 2)
		seedShards(c, rec)
		stater := &driverfakes.FakeHeadStater{}
		driver.SetHeadStaterForTest(s, stater)
		shard := ".dir.zone-ceph-objectstore.4157.1." + strconv.FormatUint(uint64(shardOf(rec, "p")), 10)
		p := entry("p", 1)
		p.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{State: rgwcls.PendingModify, Timestamp: indexMtime, Op: uint8(rgwcls.OpAdd)}}}
		seedIndexEntry(c, rookIndexPool, shard, p)
		stater.StatObjectReturns(nil, op.ErrNotImplemented)
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"p"}))
		Consistently(func() int { return c.Writes(rookIndexPool, "", shard) }).
			WithTimeout(50 * time.Millisecond).WithPolling(5 * time.Millisecond).Should(BeZero())
	})
})
