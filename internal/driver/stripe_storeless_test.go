package driver_test

import (
	"context"
	"io"
	"sync/atomic"
	"time"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// mibPattern is n MiB whose every MiB holds its own byte value, 1 to n, so
// a piece written at the wrong place shows.
func mibPattern(n int) []byte {
	b := make([]byte, n<<20)
	for i := range b {
		b[i] = byte(1 + i>>20)
	}
	return b
}

// zeros reads as an endless run of zero bytes.
type zeros struct{}

func (zeros) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

// countingReader counts the bytes read through it into n.
type countingReader struct {
	r io.Reader
	n *atomic.Int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	k, err := c.r.Read(p)
	c.n.Add(int64(k))
	return k, err
}

// ctxReader blocks until ctx ends and then fails with its error, as a
// request body does when its client goes away.
type ctxReader struct{ ctx context.Context }

func (r ctxReader) Read([]byte) (int, error) {
	<-r.ctx.Done()
	return 0, r.ctx.Err()
}

// These specs need a pool of a given alignment, which only an erasure-coded
// pool has.
var _ = Describe("planPut", func() {
	var (
		c   *fakerados.Cluster
		s   *driver.Store
		rec *op.BucketRecord
		key meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutCluster()
		s = openPutStore(ctx, c, denc.Squid, nil, time.Now())
		rec = testBucket(putBucketID, 11)
		key = meta.ObjKey{Name: "k"}
	})

	DescribeTable("aligns the chunk and stripe to the pool's alignment, as get_max_aligned_size does",
		func(ctx SpecContext, alignment, chunk, stripe uint64) {
			c.SetRequiredAlignment(testDataPool, alignment)
			l, err := s.PlanPutForTest(ctx, rec, key, "")
			Expect(err).NotTo(HaveOccurred())
			Expect([]uint64{l.Chunk, l.Stripe, l.MaxHead}).To(Equal([]uint64{chunk, stripe, chunk}))
		},
		Entry("rounded down to a multiple", uint64(3<<20), uint64(3<<20), uint64(3<<20)),
		Entry("raised to an alignment above the size", uint64(8<<20), uint64(8<<20), uint64(8<<20)),
		Entry("kept by no alignment", uint64(0), uint64(4<<20), uint64(4<<20)),
	)

	It("aligns a tail in another pool's chunk to that pool and its stripe to the head pool's alignment", func(ctx SpecContext) {
		c.SetRequiredAlignment(coldPool, 3<<20)
		l, err := s.PlanPutForTest(ctx, rec, key, "COLD")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Chunk).To(BeEquivalentTo(3<<20), "rgw_putobj_processor.cc:295")
		Expect(l.Stripe).To(BeEquivalentTo(4<<20), "rgw_putobj_processor.cc:317 aligns the stripe by the head pool")
	})

	It("refuses a PUT whose aligned chunk passes the put window with radosgw's UnknownError", func(ctx SpecContext) {
		c.SetRequiredAlignment(testDataPool, 32<<20)
		_, err := s.PlanPutForTest(ctx, rec, key, "")
		Expect(err).To(MatchError(op.ErrUnknown),
			"BlockingAioThrottle::get fails a piece above the window with EDEADLK (rgw_aio_throttle.cc:40-42), which no S3 error names")
	})

	It("asks the pool for its alignment on every PUT, as radosgw does", func(ctx SpecContext) {
		_, err := s.PlanPutForTest(ctx, rec, key, "")
		Expect(err).NotTo(HaveOccurred())
		c.SetRequiredAlignment(testDataPool, 3<<20)
		l, err := s.PlanPutForTest(ctx, rec, key, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Chunk).To(BeEquivalentTo(3 << 20))
	})
})
