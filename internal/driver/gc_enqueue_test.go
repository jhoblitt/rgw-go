//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("enqueueGC", cephtest.CheckCluster, func() {
	const tails = 49
	var (
		chunk   int // rgw_max_chunk_size and rgw_obj_stripe_size
		c       *site
		s       *driver.Store
		rec     *op.BucketRecord
		key     meta.ObjKey
		gcOID   string
		oldTail func(n int) string
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		now := time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC)
		// The estimate of an entry counts the pool's name for each object, and
		// the run's pool has a longer one than radosgw's own default, for which
		// an entry of 4096 bytes takes 19 objects.
		chunk = 4096 + 19*(len(c.Place(testDataPool, "").String())-len(testDataPool))
		size := strconv.Itoa(chunk)
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": size, "rgw_obj_stripe_size": size}, now)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		key = meta.ObjKey{Name: "k"}
		_, err := s.PutObject(ctx, rec, key, bytes.NewReader(bytes.Repeat([]byte("g"), chunk*(tails+1))),
			op.PutParams{Size: int64(chunk) * (tails + 1), Tag: "tx-old"})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		gcOID = fmt.Sprintf("gc.%d", driver.GCShardForTest(s, "tx-old\x00"))
		oldTail = func(n int) string { return tailOID(putPrefix, n) }
		s.SetRandForTest(fixedRand(secondPrefix))
	})
	overwrite := func(ctx context.Context) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, key, strings.NewReader("new"), op.PutParams{Size: 3, Tag: "tx-new"})
		Expect(err).NotTo(HaveOccurred())
	}
	chainOIDs := func(chain []rgwcls.GCObj) []string {
		out := make([]string, 0, len(chain))
		for _, o := range chain {
			out = append(out, o.Key.Name)
		}
		return out
	}
	allTails := func() []string {
		out := make([]string, 0, tails)
		for n := 1; n <= tails; n++ {
			out = append(out, oldTail(n))
		}
		return out
	}

	It("splits the chain into entries whose estimated encoding stays within rgw_max_chunk_size", func(ctx SpecContext) {
		overwrite(ctx)
		entries := c.GCEntries(gcPoolName, gcNS, gcOID)
		// The estimate is 45 bytes for the request around the 7-byte tag and
		// 207 or 209 bytes for each object in a pool of testDataPool's name, as
		// the object's has one or two digits, so 19, 19 and the last 11 fit 4096
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.cc#L72-L109).
		Expect(entries).To(HaveLen(3))
		sizes := []int{len(entries[0].Chain), len(entries[1].Chain), len(entries[2].Chain)}
		Expect(sizes).To(Equal([]int{19, 19, 11}))
		var got []string
		for _, e := range entries {
			Expect(e.Tag).To(Equal("tx-old\x00"))
			got = append(got, chainOIDs(e.Chain)...)
		}
		Expect(got).To(Equal(allTails()), "every stripe but the head, in order")
	})

	It("deletes inline what a refused batch and the rest of the chain hold, the batch's last object twice", func(ctx SpecContext) {
		c.On(cephtap.Calls("rgw_gc_queue_enqueue")).Skip(1).Every().Refuse(cephtap.EIO)
		c.ResetCounters()
		overwrite(ctx)
		entries := c.GCEntries(gcPoolName, gcNS, gcOID)
		Expect(entries).To(HaveLen(1))
		Expect(chainOIDs(entries[0].Chain)).To(Equal(allTails()[:19]))
		for n := 1; n <= tails; n++ {
			want := 0
			switch {
			case n == 38:
				want = 2 // https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.cc#L89-L96: --it leaves the batch's last object at the start of the remainder
			case n > 19:
				want = 1
			}
			Expect(c.Writes(testDataPool, "", oldTail(n))).To(Equal(want), "tail %d", n)
			if n > 19 {
				Expect(c.Object(testDataPool, "", oldTail(n))).To(BeNil(), "tail %d", n)
			} else {
				Expect(c.Object(testDataPool, "", oldTail(n))).NotTo(BeNil(), "tail %d, queued for the GC worker", n)
			}
		}
	})

	It("sends an object whose estimate alone passes rgw_max_chunk_size in an entry of its own", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "200", "rgw_obj_stripe_size": "200"}, time.Now())
		small := meta.ObjKey{Name: "small"}
		_, err := s.PutObject(ctx, rec, small, bytes.NewReader(bytes.Repeat([]byte("h"), 1000)), op.PutParams{Size: 1000, Tag: "tx-small"})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		s.SetRandForTest(fixedRand(secondPrefix))
		_, err = s.PutObject(ctx, rec, small, strings.NewReader("new"), op.PutParams{Size: 3, Tag: "tx-new"})
		Expect(err).NotTo(HaveOccurred())
		entries := c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", driver.GCShardForTest(s, "tx-small\x00")))
		var sizes []int
		for _, e := range entries {
			sizes = append(sizes, len(e.Chain))
		}
		Expect(sizes).To(Equal([]int{1, 1, 1, 1}), "radosgw loops forever here (docs/differences.md)")
	})
})
