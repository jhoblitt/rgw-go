//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"errors"
	"fmt"
	"io"
	"math"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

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

// panicCluster is a cluster whose client panics at a write of the object oid.
type panicCluster struct {
	radosclient.Cluster
	oid string
}

func (c panicCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return panicPool{Pool: p, oid: c.oid}, nil
}

type panicPool struct {
	radosclient.Pool
	oid string
}

func (p panicPool) WithLocator(loc string) radosclient.Pool {
	return panicPool{Pool: p.Pool.WithLocator(loc), oid: p.oid}
}

func (p panicPool) Write(ctx context.Context, oid string, w *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	if oid == p.oid {
		panic("boom")
	}
	return p.Pool.Write(ctx, oid, w, flags)
}

var _ = Describe("planPut", cephtest.CheckCluster, func() {
	var (
		c   *site
		s   *driver.Store
		rec *op.BucketRecord
		key meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		rec = testBucket(putBucketID, 11)
		key = meta.ObjKey{Name: "k"}
	})

	It("puts the head chunk in the head when head and tail share a pool", func(ctx SpecContext) {
		l, err := s.PlanPutForTest(ctx, rec, key, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.MaxHead).To(BeEquivalentTo(4 << 20))
		Expect(l.Chunk).To(BeEquivalentTo(4 << 20))
		Expect(l.Stripe).To(BeEquivalentTo(4 << 20))
		Expect(poolOf(l.HeadPool)).To(Equal(c.Place(testDataPool, "")))
		Expect(poolOf(l.TailPool)).To(Equal(c.Place(testDataPool, "")))
		Expect(l.TailRule).To(Equal(meta.PlacementRule{Name: "default-placement"}), "inherit_from the bucket rule")
	})
	It("keeps the head empty when the storage class lives in another pool", func(ctx SpecContext) {
		l, err := s.PlanPutForTest(ctx, rec, key, "COLD")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.MaxHead).To(BeZero(), "rgw_putobj_processor.cc:292-301")
		Expect(poolOf(l.TailPool)).To(Equal(c.Place(coldPool, "")))
		Expect(l.TailRule).To(Equal(meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"}))
	})
	It("keeps the head empty when the placement keeps no data inline", func(ctx SpecContext) {
		editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			pi := z.PlacementPools["default-placement"]
			pi.InlineData = false
			z.PlacementPools["default-placement"] = pi
		})
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		l, err := s.PlanPutForTest(ctx, rec, key, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(l.MaxHead).To(BeZero(), "rgw_putobj_processor.cc:304-310")
		Expect(l.Chunk).To(BeEquivalentTo(4 << 20))
	})
	It("inlines the head of a bucket whose placement the zone does not name, as get_placement's failure does", func(ctx SpecContext) {
		editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			pi := z.PlacementPools["default-placement"]
			pi.InlineData = false
			z.PlacementPools["default-placement"] = pi
		})
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		rec.Info.PlacementRule = meta.PlacementRule{}
		l, err := s.PlanPutForTest(ctx, rec, key, "")
		Expect(err).NotTo(HaveOccurred())
		Expect(poolOf(l.HeadPool)).To(Equal(c.Place(testDataPool, "")), "the zonegroup's default placement holds the data")
		Expect(l.MaxHead).To(BeEquivalentTo(4<<20), "get_placement(\"\") fails, which inlines")
	})
	It("fails with UnknownError when no placement gives the bucket a data pool", func(ctx SpecContext) {
		rec.Info.PlacementRule = meta.PlacementRule{Name: "nope"}
		editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			z.PlacementPools = map[string]meta.ZonePlacementInfo{}
		})
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		_, err := s.PlanPutForTest(ctx, rec, key, "")
		Expect(err).To(MatchError(op.ErrUnknown), "prepare's -EIO, rgw_putobj_processor.cc:276-278")
	})
})

// alignmentReads is a cluster that counts the reads of a pool's required
// alignment.
type alignmentReads struct {
	radosclient.Cluster
	n atomic.Int64
}

func (c *alignmentReads) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return alignmentReadsPool{Pool: p, n: &c.n}, nil
}

type alignmentReadsPool struct {
	radosclient.Pool
	n *atomic.Int64
}

func (p alignmentReadsPool) RequiredAlignment(ctx context.Context) (uint64, error) {
	p.n.Add(1)
	return p.Pool.RequiredAlignment(ctx)
}

var _ = Describe("planPut", cephtest.CheckCluster, func() {
	// plan is the layout of a PUT into the storage class in a zone whose pools
	// have the alignments given.
	plan := func(ctx context.Context, class string, alignments map[string]uint64) (driver.Layout, error) {
		GinkgoHelper()
		c := newPutSiteOf(ctx, cephsite.Config{Alignments: alignments})
		s := openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		return s.PlanPutForTest(ctx, testBucket(putBucketID, 11), meta.ObjKey{Name: "k"}, class)
	}

	DescribeTable("aligns the chunk and stripe to the pool's alignment, as get_max_aligned_size does",
		func(ctx SpecContext, alignments map[string]uint64, chunk, stripe uint64) {
			l, err := plan(ctx, "", alignments)
			Expect(err).NotTo(HaveOccurred())
			Expect([]uint64{l.Chunk, l.Stripe, l.MaxHead}).To(Equal([]uint64{chunk, stripe, chunk}))
		},
		Entry("rounded down to a multiple", map[string]uint64{testDataPool: 3 << 20}, uint64(3<<20), uint64(3<<20)),
		Entry("raised to an alignment above the size", map[string]uint64{testDataPool: 8 << 20}, uint64(8<<20), uint64(8<<20)),
		Entry("kept by no alignment", nil, uint64(4<<20), uint64(4<<20)),
	)

	It("aligns a tail in another pool's chunk to that pool and its stripe to the head pool's alignment", func(ctx SpecContext) {
		l, err := plan(ctx, "COLD", map[string]uint64{coldPool: 3 << 20})
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Chunk).To(BeEquivalentTo(3<<20), "rgw_putobj_processor.cc:295")
		Expect(l.Stripe).To(BeEquivalentTo(4<<20), "rgw_putobj_processor.cc:317 aligns the stripe by the head pool")
	})

	It("refuses a PUT whose aligned chunk passes the put window with radosgw's UnknownError", func(ctx SpecContext) {
		_, err := plan(ctx, "", map[string]uint64{testDataPool: 32 << 20})
		Expect(err).To(MatchError(op.ErrUnknown),
			"BlockingAioThrottle::get fails a piece above the window with EDEADLK (rgw_aio_throttle.cc:40-42), which no S3 error names")
	})

	It("asks the pool for its alignment on every PUT, as radosgw does", func(ctx SpecContext) {
		reads := &alignmentReads{Cluster: cephlink.Cluster()}
		c := newPutSiteOf(ctx, cephsite.Config{Alignments: map[string]uint64{testDataPool: 3 << 20}, Cluster: reads})
		s := openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		for range 2 {
			before := reads.n.Load()
			l, err := s.PlanPutForTest(ctx, testBucket(putBucketID, 11), meta.ObjKey{Name: "k"}, "")
			Expect(err).NotTo(HaveOccurred())
			Expect(l.Chunk).To(BeEquivalentTo(3 << 20))
			Expect(reads.n.Load()).To(Equal(before+1), "one read of the alignment")
		}
	})
})

var _ = Describe("tailWriter", cephtest.CheckCluster, func() {
	var (
		c   *site
		s   *driver.Store
		rec *op.BucketRecord
		key meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		rec = testBucket(putBucketID, 11)
		key = meta.ObjKey{Name: "k"}
	})
	writer := func(ctx context.Context) *driver.TailWriter {
		GinkgoHelper()
		tw, err := s.NewTailWriterForTest(ctx, rec, key, "")
		Expect(err).NotTo(HaveOccurred())
		return tw
	}

	It("streams a 10 MiB body as a 4 MiB head and two tails, hashing every byte", func(ctx SpecContext) {
		body := bytes.Repeat([]byte("0123456789abcdef"), (10<<20)/16)
		tw := writer(ctx)
		h := md5.New()
		head, size, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), h)
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(10 << 20))
		Expect(head).To(Equal(body[:4<<20]))
		sum := md5.Sum(body)
		Expect(h.Sum(nil)).To(Equal(sum[:]))
		Expect(tw.Tails()).To(Equal([]string{tailOID(putPrefix, 1), tailOID(putPrefix, 2)}))
		Expect(c.Object(testDataPool, "", tailOID(putPrefix, 1)).Data).To(Equal(body[4<<20 : 8<<20]))
		Expect(c.Object(testDataPool, "", tailOID(putPrefix, 2)).Data).To(Equal(body[8<<20:]))
		w := c.LastWrite(testDataPool, "", tailOID(putPrefix, 2))
		Expect(w.Steps()).To(HaveLen(2))
		Expect(w.Steps()[0]).To(Equal(&radosclient.SetAllocHintStep{}), "add_write_hint: set_alloc_hint2(0, 0, 0)")
		Expect(w.Steps()[1]).To(Equal(&radosclient.WriteFullStep{Data: body[8<<20:]}))
		_, stamped := w.Mtime()
		Expect(stamped).To(BeFalse(), "a tail write carries no mtime")
	})

	It("hints every tail write of compressed data incompressible", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "1048576"}, time.Now())
		body := mibPattern(6)
		tw := writer(ctx)
		tw.SetIncompressibleForTest()
		_, _, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		var n int
		for _, oid := range tw.Tails() {
			for _, w := range c.WritesTo(testDataPool, "", oid) {
				Expect(w.Steps()[0]).To(Equal(&radosclient.SetAllocHintStep{Flags: 512}),
					"add_write_hint's ALLOC_HINT_FLAG_INCOMPRESSIBLE, rgw_putobj_processor.cc:146-155 at v20.2.4; %s", oid)
				n++
			}
		}
		Expect(n).To(Equal(5), "every piece of both tails")
	})

	It("writes a stripe in pieces when the chunk is smaller than the stripe", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "1048576"}, time.Now())
		body := bytes.Repeat([]byte("abcdefgh"), (6<<20)/8)
		tw := writer(ctx)
		head, size, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(6 << 20))
		Expect(head).To(Equal(body[:1<<20]), "the head takes one chunk")
		Expect(tw.Tails()).To(Equal([]string{tailOID(putPrefix, 1), tailOID(putPrefix, 2)}))
		writes := c.WritesTo(testDataPool, "", tailOID(putPrefix, 1))
		Expect(writes).To(HaveLen(4))
		Expect(writes[0].Steps()).To(Equal([]radosclient.Step{&radosclient.SetAllocHintStep{}, &radosclient.WriteFullStep{Data: body[1<<20 : 2<<20]}}))
		for i, w := range writes[1:] {
			ofs := uint64(i+1) << 20
			Expect(w.Steps()).To(Equal([]radosclient.Step{
				&radosclient.SetAllocHintStep{}, &radosclient.WriteStep{Data: body[(1<<20)+ofs : (2<<20)+ofs], Offset: ofs},
			}), "piece %d", i+1)
		}
		Expect(c.Object(testDataPool, "", tailOID(putPrefix, 1)).Data).To(Equal(body[1<<20 : 5<<20]))
		Expect(c.Object(testDataPool, "", tailOID(putPrefix, 2)).Data).To(Equal(body[5<<20:]))
	})

	It("writes a stripe's pieces one at a time in stream order, while other stripes go on", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "1048576"}, time.Now())
		body := mibPattern(6)
		var started atomic.Int32
		release := make(chan struct{})
		c.BeforeWrite(testDataPool, "", tailOID(putPrefix, 1), func(*cephstate.Object) {
			if started.Add(1) == 1 {
				<-release
			}
		})
		tw := writer(ctx)
		done := make(chan error, 1)
		go func() {
			_, _, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
			done <- err
		}()
		Eventually(func() int { return c.Writes(testDataPool, "", tailOID(putPrefix, 2)) }).
			WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(Equal(1), "stripe _2 is written while _1's first piece is held")
		Eventually(started.Load).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeEquivalentTo(1))
		Consistently(started.Load).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).Should(BeEquivalentTo(1),
			"RadosWriter::process submits a stripe's pieces in stream order: none starts before the one before it ends")
		close(release)
		Eventually(done).WithTimeout(soon).Should(Receive(BeNil()))
		Expect(tw.Drain()).To(Succeed())
		var offsets []uint64
		for _, w := range c.WritesTo(testDataPool, "", tailOID(putPrefix, 1)) {
			switch st := w.Steps()[1].(type) {
			case *radosclient.WriteFullStep:
				offsets = append(offsets, 0)
			case *radosclient.WriteStep:
				offsets = append(offsets, st.Offset)
			}
		}
		Expect(offsets).To(Equal([]uint64{0, 1 << 20, 2 << 20, 3 << 20}))
		Expect(c.Object(testDataPool, "", tailOID(putPrefix, 1)).Data).To(Equal(body[1<<20 : 5<<20]))
	})

	It("keeps every piece of a stripe on one processor, where a newer goroutine runs first", func(ctx SpecContext) {
		prev := runtime.GOMAXPROCS(1)
		DeferCleanup(func() { runtime.GOMAXPROCS(prev) })
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "1048576"}, time.Now())
		body := mibPattern(4)
		tw := writer(ctx)
		_, size, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(4 << 20))
		Expect(c.Object(testDataPool, "", tailOID(putPrefix, 1)).Data).To(Equal(body[1<<20:]), "stripe _1 holds bytes 1-4 MiB")
	})

	It("keeps at most the put window in flight", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_put_obj_min_window_size": "8388608"}, time.Now())
		var started atomic.Int32
		release := make(chan struct{})
		for n := 1; n <= 4; n++ {
			c.BeforeWrite(testDataPool, "", tailOID(putPrefix, n), func(*cephstate.Object) {
				started.Add(1)
				<-release
			})
		}
		tw := writer(ctx)
		body := bytes.Repeat([]byte("w"), 20<<20)
		done := make(chan error, 1)
		go func() {
			_, _, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
			done <- err
		}()
		Eventually(started.Load).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeEquivalentTo(2))
		Consistently(started.Load).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).Should(BeEquivalentTo(2),
			"two 4 MiB writes fill an 8 MiB window")
		close(release)
		Eventually(done).WithTimeout(soon).Should(Receive(BeNil()))
		Expect(tw.Drain()).To(Succeed())
		Expect(started.Load()).To(BeEquivalentTo(4))
	})

	DescribeTable("holds no more than the window and one chunk of tail buffers while the writes are slow, however long the body",
		func(ctx SpecContext, chunk uint64, started int32, stop int64) {
			s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": strconv.FormatUint(chunk, 10)}, time.Now())
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			DeferCleanup(unblock)
			var held atomic.Int32
			// 64 MiB is a head and as many whole stripes as the rest fills.
			tails := int((64<<20 - chunk + 4<<20 - 1) >> 22)
			for n := 1; n <= tails; n++ {
				c.BeforeWrite(testDataPool, "", tailOID(putPrefix, n), func(*cephstate.Object) {
					held.Add(1)
					<-release
				})
			}
			tw := writer(ctx)
			var read atomic.Int64
			body := &countingReader{r: io.LimitReader(zeros{}, 64<<20), n: &read}
			done := make(chan error, 1)
			go func() {
				_, _, err := tw.Consume(ctx, body, -1, md5.New())
				done <- err
			}()
			// stop is where the reading ends: the head, the pieces in the window,
			// and the next, read before it waits for room.
			Eventually(read.Load).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(Equal(stop),
				"consume stops reading once the window is full, long before the body's end")
			Consistently(read.Load).WithTimeout(100 * time.Millisecond).WithPolling(10 * time.Millisecond).Should(Equal(stop))
			Expect(tw.PeakBuffered()).To(BeNumerically("<=", (16<<20)+chunk),
				"rgw_put_obj_min_window_size weighs every buffer in flight, plus the piece waiting for room")
			Eventually(held.Load).Should(Equal(started), "the stripes whose first write the window lets start")
			unblock()
			Eventually(done).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
			Expect(tw.Drain()).To(Succeed())
		},
		// A 4 MiB head, four pieces in flight and a fifth.
		Entry("a stripe of one chunk: four 4 MiB writes fill the window", uint64(4<<20), int32(4), int64(24<<20)),
		// A 3 MiB head, then three stripes of a 3 MiB and a 1 MiB piece: five in
		// flight and the sixth.
		Entry("a stripe that is not a multiple of the chunk, whose short pieces still hold a whole buffer: five 3 MiB buffers over three stripes",
			uint64(3<<20), int32(3), int64(15<<20)),
	)

	It("sizes the head by the declared length, as get_data sizes its read", func(ctx SpecContext) {
		tw := writer(ctx)
		head, _, err := tw.Consume(ctx, bytes.NewReader([]byte("hello")), 5, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(head).To(Equal([]byte("hello")))
		Expect(head).To(HaveCap(5), "rgw_rest.cc:1068-1085 reads min(length - ofs, rgw_max_chunk_size)")
	})

	It("issues nothing for a body within the head, and no empty writes", func(ctx SpecContext) {
		tw := writer(ctx)
		body := bytes.Repeat([]byte("h"), 4<<20)
		head, size, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect([]any{len(head), size}).To(Equal([]any{4 << 20, uint64(4 << 20)}))
		Expect(tw.Tails()).To(BeEmpty())
		tw = writer(ctx)
		head, size, err = tw.Consume(ctx, bytes.NewReader(nil), 0, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(head).NotTo(BeNil(), "an empty head is still written with write_full")
		Expect([]any{len(head), size}).To(Equal([]any{0, uint64(0)}))
		Expect(tw.Tails()).To(BeEmpty())
		Expect(poolObjects(ctx, c, testDataPool, "")).To(BeEmpty())
	})

	It("ends a body that ends on a stripe boundary without another tail", func(ctx SpecContext) {
		tw := writer(ctx)
		body := bytes.Repeat([]byte("s"), 8<<20)
		_, size, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(8 << 20))
		Expect(tw.Tails()).To(Equal([]string{tailOID(putPrefix, 1)}))
	})

	DescribeTable("returns the body's error, deletes what it wrote and leaves the pool clean",
		func(ctx SpecContext, cause, want error) {
			tw := writer(ctx)
			body := &cutReader{r: bytes.NewReader(bytes.Repeat([]byte("x"), 9<<20)), err: cause}
			_, _, err := tw.Consume(ctx, body, 10<<20, md5.New())
			Expect(err).To(BeIdenticalTo(want))
			Expect(tw.Tails()).To(Equal([]string{tailOID(putPrefix, 1)}), "the full stripe _1 was issued, the partial _2 piece was not")
			tw.Discard()
			Expect(poolObjects(ctx, c, testDataPool, "")).To(BeEmpty(), "~RadosWriter removes what it wrote")
		},
		Entry("io.ErrUnexpectedEOF, a body cut short, is RequestTimeout", io.ErrUnexpectedEOF, op.ErrRequestTimeout),
		Entry("an auth verdict comes back verbatim", op.ErrSignatureDoesNotMatch, op.ErrSignatureDoesNotMatch),
	)

	It("survives a client disconnect without canceling the writes in flight", func(ctx SpecContext) {
		reqCtx, cancel := context.WithCancel(ctx)
		release := make(chan struct{})
		entered := make(chan struct{})
		enter := sync.OnceFunc(func() { close(entered) })
		c.BeforeWrite(testDataPool, "", tailOID(putPrefix, 1), func(*cephstate.Object) {
			enter()
			<-release
		})
		tw := writer(ctx)
		body := io.MultiReader(bytes.NewReader(bytes.Repeat([]byte("y"), 8<<20)), ctxReader{reqCtx})
		done := make(chan error, 1)
		go func() {
			_, _, err := tw.Consume(reqCtx, body, 12<<20, md5.New())
			done <- err
		}()
		Eventually(entered).WithTimeout(soon).Should(BeClosed())
		cancel()
		Eventually(done).WithTimeout(soon).Should(Receive(MatchError(context.Canceled)))
		close(release)
		Eventually(func() *cephstate.Object { return c.Object(testDataPool, "", tailOID(putPrefix, 1)) }).
			WithTimeout(5*time.Second).WithPolling(time.Millisecond).ShouldNot(BeNil(), "the write in flight lands under the driver's lifetime")
		tw.Discard()
		Expect(c.Object(testDataPool, "", tailOID(putPrefix, 1))).To(BeNil())
	})

	It("reports a failed tail write no later than drain, as process_completed and drain do", func(ctx SpecContext) {
		// The connection that closes is the gateway's own.
		g := c.gateway(ctx, nil)
		closed := make(chan error, 1)
		g.Tap.On(cephtap.Writes, cephtap.In(c.Place(testDataPool, ""))).
			Before(func(context.Context, cephtap.Op) { closed <- g.Tap.Direct.Close() }).Send()
		tw, err := g.NewTailWriterForTest(ctx, rec, key, "")
		Expect(err).NotTo(HaveOccurred())
		body := bytes.Repeat([]byte("f"), 10<<20)
		_, _, err = tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
		if err == nil {
			err = tw.Drain()
		}
		Expect(closed).To(Receive(BeNil()))
		Expect(err).To(MatchError(radosclient.ErrClosed))
		Expect(err).To(MatchError(op.ErrInternalError), "a failure without an errno")
	})

	It("refuses to plan a PUT whose tail pool does not open", func(ctx SpecContext) {
		editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			z.PlacementPools["default-placement"].StorageClasses["COLD"] = meta.ZoneStorageClass{DataPool: new(cephsite.NoPool)}
		})
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		_, err := s.NewTailWriterForTest(ctx, rec, key, "COLD")
		Expect(err).To(MatchError(ContainSubstring(cephsite.NoPool.Name)))
	})
})

var _ = Describe("part writer", cephtest.CheckCluster, func() {
	const prefix = "k.2~id"
	var (
		c      *site
		s      *driver.Store
		rec    *op.BucketRecord
		target meta.Obj
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		rec = testBucket(putBucketID, 11)
		target = meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "k"}}
	})
	partOID := func(n int) string { return fmt.Sprintf("%s__multipart_%s.%d", putBucketID, prefix, n) }
	shadowOID := func(n, stripe int) string { return fmt.Sprintf("%s__shadow_%s.%d_%d", putBucketID, prefix, n, stripe) }
	writer := func(ctx context.Context, n uint32) *driver.PartWriter {
		GinkgoHelper()
		l, err := s.PlanPutForTest(ctx, rec, target.Key, "")
		Expect(err).NotTo(HaveOccurred())
		m := meta.NewPartManifest(target, rec.Info.PlacementRule, meta.PlacementRule{}, prefix, n, l.Stripe)
		return s.NewPartWriterForTest(&m, l, n)
	}

	It("creates the part head exclusively, names later stripes as shadows, and awaits the first write", func(ctx SpecContext) {
		body := mibPattern(9)
		tw := writer(ctx, 2)
		h := md5.New()
		size, err := tw.Consume(ctx, bytes.NewReader(body), -1, h)
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(9 << 20))
		sum := md5.Sum(body)
		Expect(h.Sum(nil)).To(Equal(sum[:]))
		// A recorded step holds the writer's buffer, which later pieces reuse,
		// so the bytes are checked on the stored objects.
		steps := c.LastWrite(testDataPool, "", partOID(2)).Steps()
		Expect(steps).To(HaveLen(3))
		Expect(steps[:2]).To(Equal([]radosclient.Step{&radosclient.CreateStep{Exclusive: true}, &radosclient.SetAllocHintStep{}}),
			"write_exclusive: create(true), add_write_hint, write_full (rgw_putobj_processor.cc:161-178)")
		Expect(steps[2]).To(BeAssignableToTypeOf(&radosclient.WriteFullStep{}))
		Expect(c.Writes(testDataPool, "", partOID(2))).To(Equal(1))
		Expect(c.Object(testDataPool, "", partOID(2)).Data).To(Equal(body[:4<<20]))
		Expect(c.Object(testDataPool, "", shadowOID(2, 1)).Data).To(Equal(body[4<<20 : 8<<20]))
		Expect(c.Object(testDataPool, "", shadowOID(2, 2)).Data).To(Equal(body[8<<20:]))
		Expect(c.LastWrite(testDataPool, "", shadowOID(2, 1)).Steps()[0]).To(Equal(&radosclient.SetAllocHintStep{}), "a later stripe is no exclusive create")
		Expect(c.WriteOrder(testDataPool, "")[0]).To(Equal(partOID(2)), "the exclusive create completed before any shadow was issued")
	})

	It("hints the part head's exclusive create and every shadow write of compressed data incompressible", func(ctx SpecContext) {
		tw := writer(ctx, 2)
		tw.SetIncompressibleForTest()
		_, err := tw.Consume(ctx, bytes.NewReader(mibPattern(9)), -1, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		hint := &radosclient.SetAllocHintStep{Flags: 512}
		Expect(c.LastWrite(testDataPool, "", partOID(2)).Steps()[:2]).To(Equal([]radosclient.Step{&radosclient.CreateStep{Exclusive: true}, hint}))
		for _, oid := range []string{shadowOID(2, 1), shadowOID(2, 2)} {
			Expect(c.LastWrite(testDataPool, "", oid).Steps()[0]).To(Equal(hint), oid)
		}
	})

	It("writes the whole first stripe in one exclusive write when the chunk is smaller", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "1048576"}, time.Now())
		body := mibPattern(6)
		tw := writer(ctx, 1)
		_, err := tw.Consume(ctx, bytes.NewReader(body), -1, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(c.WritesTo(testDataPool, "", partOID(1))).To(HaveLen(1), "HeadObjectProcessor holds a part's whole first stripe, its head chunk being the stripe size")
		Expect(c.Object(testDataPool, "", partOID(1)).Data).To(Equal(body[:4<<20]))
		writes := c.WritesTo(testDataPool, "", shadowOID(1, 1))
		Expect(writes).To(HaveLen(2), "the second stripe goes in chunks")
		Expect(writes[1].Steps()[1]).To(BeAssignableToTypeOf(&radosclient.WriteStep{}))
		Expect(writes[1].Steps()[1]).To(HaveField("Offset", BeEquivalentTo(1<<20)))
		Expect(c.Object(testDataPool, "", shadowOID(1, 1)).Data).To(Equal(body[4<<20:]))
	})

	It("writes a shadow stripe's pieces one at a time in stream order", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "1048576"}, time.Now())
		body := mibPattern(10)
		var started atomic.Int32
		release := make(chan struct{})
		c.BeforeWrite(testDataPool, "", shadowOID(1, 1), func(*cephstate.Object) {
			if started.Add(1) == 1 {
				<-release
			}
		})
		tw := writer(ctx, 1)
		done := make(chan error, 1)
		go func() {
			_, err := tw.Consume(ctx, bytes.NewReader(body), -1, md5.New())
			done <- err
		}()
		Eventually(func() int { return c.Writes(testDataPool, "", shadowOID(1, 2)) }).
			WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(Equal(2), "stripe _2 is written while _1's first piece is held")
		Eventually(started.Load).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeEquivalentTo(1))
		Consistently(started.Load).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).Should(BeEquivalentTo(1),
			"RadosWriter::process submits a stripe's pieces in stream order")
		close(release)
		Eventually(done).WithTimeout(soon).Should(Receive(BeNil()))
		Expect(tw.Drain()).To(Succeed())
		Expect(c.Object(testDataPool, "", shadowOID(1, 1)).Data).To(Equal(body[4<<20 : 8<<20]))
		Expect(c.Object(testDataPool, "", shadowOID(1, 2)).Data).To(Equal(body[8<<20:]))
	})

	It("holds no more than the window and one stripe of buffers while the writes are slow", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_chunk_size": "1048576"}, time.Now())
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		DeferCleanup(unblock)
		for n := 1; n <= 15; n++ {
			c.BeforeWrite(testDataPool, "", shadowOID(1, n), func(*cephstate.Object) { <-release })
		}
		tw := writer(ctx, 1)
		var read atomic.Int64
		body := &countingReader{r: io.LimitReader(zeros{}, 64<<20), n: &read}
		done := make(chan error, 1)
		go func() {
			_, err := tw.Consume(ctx, body, -1, md5.New())
			done <- err
		}()
		// The 4 MiB first stripe, sixteen 1 MiB pieces in the window, and the
		// next, read before it waits for room.
		const stop = 21 << 20
		Eventually(read.Load).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeEquivalentTo(stop),
			"consume stops reading once the window is full, long before the body's end")
		Consistently(read.Load).WithTimeout(100 * time.Millisecond).WithPolling(10 * time.Millisecond).Should(BeEquivalentTo(stop))
		Expect(tw.PeakBuffered()).To(BeNumerically("<=", (16<<20)+(4<<20)),
			"the window, plus the piece waiting for room, which may be the pooled first-stripe buffer")
		unblock()
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
		Expect(tw.Drain()).To(Succeed())
	})

	It("returns ErrExists with the first stripe kept when the part head exists", func(ctx SpecContext) {
		c.Put(testDataPool, "", partOID(2), []byte("old"))
		tw := writer(ctx, 2)
		body := bytes.Repeat([]byte("n"), 5<<20)
		_, err := tw.Consume(ctx, bytes.NewReader(body), -1, md5.New())
		Expect(err).To(MatchError(radosclient.ErrExists))
		Expect(tw.First()).To(Equal(body[:4<<20]))
		Expect(c.Object(testDataPool, "", partOID(2)).Data).To(Equal([]byte("old")), "untouched")
		Expect(c.Object(testDataPool, "", shadowOID(2, 1))).To(BeNil(), "nothing else was issued")
		tw.Discard()
		Expect(c.Object(testDataPool, "", partOID(2)).Data).To(Equal([]byte("old")), "the head it did not write is not removed")
	})

	It("writes an empty part as an exclusive empty head", func(ctx SpecContext) {
		tw := writer(ctx, 1)
		size, err := tw.Consume(ctx, strings.NewReader(""), -1, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeZero())
		obj := c.Object(testDataPool, "", partOID(1))
		Expect(obj).NotTo(BeNil())
		Expect(obj.Data).To(BeEmpty())
		Expect(c.LastWrite(testDataPool, "", partOID(1)).Steps()).To(Equal([]radosclient.Step{
			&radosclient.CreateStep{Exclusive: true}, &radosclient.SetAllocHintStep{}, &radosclient.WriteFullStep{Data: []byte{}},
		}), "process_first_chunk's flush of an empty head chunk")
	})

	It("removes the part head with the rest on discard", func(ctx SpecContext) {
		tw := writer(ctx, 1)
		_, err := tw.Consume(ctx, bytes.NewReader(mibPattern(5)), -1, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		tw.Discard()
		Expect(poolObjects(ctx, c, testDataPool, "")).To(BeEmpty())
	})

	It("fails a first stripe longer than the put window with radosgw's UnknownError, and takes a shorter one", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_obj_stripe_size": "33554432"}, time.Now())
		tw := writer(ctx, 1)
		var read atomic.Int64
		body := &countingReader{r: bytes.NewReader(make([]byte, 20<<20)), n: &read}
		_, err := tw.Consume(ctx, body, -1, md5.New())
		Expect(err).To(MatchError(op.ErrUnknown), "BlockingAioThrottle::get's EDEADLK (rgw_aio_throttle.cc:40-42)")
		Expect(poolObjects(ctx, c, testDataPool, "")).To(BeEmpty())
		Expect(read.Load()).To(BeEquivalentTo((16<<20)+1), "one byte past the window shows the stripe cannot fit")
		Expect(tw.PeakBuffered()).To(BeNumerically("<=", (16<<20)+1), "no more than the window and one byte, though the stripe is 32 MiB")
		tw = writer(ctx, 1)
		_, err = tw.Consume(ctx, bytes.NewReader(make([]byte, 1<<20)), 1<<20, md5.New())
		Expect(err).NotTo(HaveOccurred(), "a first stripe within the window fits it")
		Expect(tw.Drain()).To(Succeed())
		Expect(c.Object(testDataPool, "", partOID(1)).Data).To(HaveLen(1 << 20))
		Expect(tw.PeakBuffered()).To(BeEquivalentTo(1<<20), "the declared length sizes the buffer")
	})

	It("stops counting as lent a first-stripe buffer of one chunk that the body outgrows", func(ctx SpecContext) {
		// A 32 MiB stripe grows past the 4 MiB the part declares, to the
		// window and one byte, a buffer the free list does not lend.
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_obj_stripe_size": "33554432"}, time.Now())
		tw := writer(ctx, 1)
		body := mibPattern(5)
		size, err := tw.Consume(ctx, bytes.NewReader(body), 4<<20, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(5 << 20))
		Expect(c.Object(testDataPool, "", partOID(1)).Data).To(Equal(body), "the grown first stripe holds the whole body")
		Expect(s.LentBufBytesForTest()).To(BeZero(), "the chunk buffer the body outgrew left the lent bytes")
	})

	It("sizes a small part's buffer by its declared length, and grows it when the body runs past it", func(ctx SpecContext) {
		tw := writer(ctx, 1)
		_, err := tw.Consume(ctx, strings.NewReader("x"), 1, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.PeakBuffered()).To(BeEquivalentTo(1), "as readHead sizes a head: no whole stripe for one byte")
		tw = writer(ctx, 2)
		body := mibPattern(5)
		size, err := tw.Consume(ctx, bytes.NewReader(body), 10, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(5<<20), "the length check is the caller's")
		Expect(c.Object(testDataPool, "", partOID(2)).Data).To(Equal(body[:4<<20]))
		Expect(c.Object(testDataPool, "", shadowOID(2, 1)).Data).To(Equal(body[4<<20:]))
	})

	DescribeTable("draws a part's first-stripe buffer of one chunk from the free list it goes back to, so parts add none to it",
		func(ctx SpecContext, declared int64) {
			const parts = 8
			afterFirst := 0
			for i := range parts {
				n := uint32(i + 1)
				// A 4 MiB first stripe and a 3 MiB shadow piece read to the
				// end. A body ending on a chunk would draw one more buffer to
				// find its end while the last write may still hold its own, and
				// the list's count would depend on which came first.
				body := partPattern(i, 7)
				tw := writer(ctx, n)
				_, err := tw.Consume(ctx, bytes.NewReader(body), declared, md5.New())
				Expect(err).NotTo(HaveOccurred(), "part %d", n)
				Expect(tw.Drain()).To(Succeed(), "part %d", n)
				Expect(c.Object(testDataPool, "", partOID(i+1)).Data).To(Equal(body[:4<<20]), "part %d's head", n)
				Expect(c.Object(testDataPool, "", shadowOID(i+1, 1)).Data).To(Equal(body[4<<20:]), "part %d's shadow", n)
				if i == 0 {
					afterFirst = s.IdleBufsForTest(4 << 20)
				}
			}
			Expect(s.IdleBufsForTest(4<<20)).To(Equal(afterFirst), "the free list holds after %d parts what it held after the first", parts)
			Expect(s.LentBufBytesForTest()).To(BeZero(), "every buffer the list lent came back")
		},
		Entry("a part of its declared length, whose first stripe is one chunk", int64(7<<20)),
		Entry("a part whose body runs past its declared length, whose first stripe grows to one chunk", int64(10)),
	)

	DescribeTable("never writes or hashes the stale bytes of a recycled first-stripe buffer",
		func(ctx SpecContext, body []byte, draws int, after func(body []byte) []byte) {
			poison := bytes.Repeat([]byte{0xAA}, 4<<20)
			poisoned := &poison
			s.PutBufForTest(poisoned)
			drawn := s.CountDrawsForTest(poisoned)
			tw := writer(ctx, 1)
			h := md5.New()
			// A declared length short of the body grows the first stripe's
			// buffer to one chunk, which is drawn.
			size, err := tw.Consume(ctx, bytes.NewReader(body), 10, h)
			Expect(err).NotTo(HaveOccurred())
			Expect(tw.Drain()).To(Succeed())
			Expect(size).To(BeEquivalentTo(len(body)))
			Expect(drawn()).To(Equal(draws), "the first stripe, and any shadow piece after it, was read into the poisoned chunk buffer")
			Expect(*poisoned).To(Equal(after(body)), "the buffer holds stale bytes past what was read into it last")
			Expect(s.GetBufForTest(4<<20)).To(BeIdenticalTo(poisoned), "the poisoned buffer went back to the free list, last")
			stored := bytes.Clone(c.Object(testDataPool, "", partOID(1)).Data)
			if shadow := c.Object(testDataPool, "", shadowOID(1, 1)); shadow != nil {
				stored = append(stored, shadow.Data...)
			}
			Expect(stored).To(Equal(body), "the part head and its shadow hold the body and nothing else")
			Expect(bytes.IndexByte(stored, 0xAA)).To(Equal(-1), "no poisoned byte was written")
			sum := md5.Sum(body)
			Expect(h.Sum(nil)).To(Equal(sum[:]), "the part's MD5 is the body's")
		},
		Entry("a first stripe shorter than a chunk, beside a megabyte of the poison", mibPattern(3), 1,
			func(body []byte) []byte { return append(bytes.Clone(body), bytes.Repeat([]byte{0xAA}, 1<<20)...) }),
		Entry("a first stripe of one chunk, then a shadow piece read into the same buffer beside the head's bytes", mibPattern(5), 2,
			func(body []byte) []byte { return append(bytes.Clone(body[4<<20:]), body[1<<20:4<<20]...) }),
	)
})

var _ = Describe("memory budget on the write path", cephtest.CheckCluster, func() {
	var (
		c   *site
		s   *driver.Store
		rec *op.BucketRecord
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		s = openPutStore(ctx, c, cephlink.Release(), nil, time.Now())
		rec = testBucket(putBucketID, 11)
	})
	// prefix is the tail prefix of the i-th PUT of a spec.
	prefix := func(i int) string { return fmt.Sprintf("%031d", i) }
	writer := func(ctx context.Context, i int) *driver.TailWriter {
		GinkgoHelper()
		s.SetRandForTest(fixedRand(prefix(i)))
		tw, err := s.NewTailWriterForTest(ctx, rec, meta.ObjKey{Name: prefix(i)}, "")
		Expect(err).NotTo(HaveOccurred())
		return tw
	}
	held := func() int64 { return s.MemoryBudgetForTest().Held }
	// blockTails makes the writes of tails 1 to n of the i-th PUT wait for
	// the returned release.
	blockTails := func(i, n int) (release func()) {
		ch := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(ch) })
		DeferCleanup(unblock)
		for t := 1; t <= n; t++ {
			c.BeforeWrite(testDataPool, "", tailOID(prefix(i), t), func(*cephstate.Object) { <-ch })
		}
		return unblock
	}

	It("is unbounded on a Store opened without a memory limit", func() {
		Expect(s.MemoryBudgetForTest().Size).To(BeEquivalentTo(int64(math.MaxInt64)))
	})

	DescribeTable("is sized from the Go memory limit",
		func(ctx SpecContext, limit int64, ratio float64, want func(*driver.Store) int64) {
			st, err := openOn(ctx, c, nil, driver.Options{MaxConcurrentRequests: 1024, MemoryLimit: limit, MemoryBudgetRatio: ratio})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.MaxConcurrentRequests()).To(BeEquivalentTo(1024), "the cap the store was given")
			Expect(st.MemoryBudgetForTest().Size).To(Equal(want(st)))
		},
		Entry("half the limit by default", int64(1<<30), 0.0, func(*driver.Store) int64 { return 512 << 20 }),
		Entry("the ratio given", int64(1<<30), 0.25, func(*driver.Store) int64 { return 256 << 20 }),
		Entry("raised to the least one request needs when the share is smaller",
			int64(64<<20), 0.0, func(st *driver.Store) int64 { return st.MemoryBudgetFloorForTest() }),
	)

	It("caps the free list's idle bytes at the budget it sizes", func(ctx SpecContext) {
		st, err := openOn(ctx, c, nil, driver.Options{MemoryLimit: 256 << 20})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.MemoryBudgetForTest().Size).To(BeEquivalentTo(128 << 20))
		const half = 64<<20 + 1
		st.PutBufForTest(new(make([]byte, half)))
		st.PutBufForTest(new(make([]byte, half)))
		Expect(st.IdleBufsForTest(half)).To(Equal(1), "a second block would take the list past the budget")
		Expect(st.MemoryBudgetStats().FreeListIdle).To(BeEquivalentTo(half))
	})

	It("does not hand back a tail buffer whose write is abandoned to the driver's lifetime, and no later get is lent it", func(ctx SpecContext) {
		st, err := openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		st.SetRandForTest(fixedRand(prefix(0)))
		gate := c.On(cephtap.Writes, cephtap.In(c.Place(testDataPool, ""))).MayNotLand().Hold()
		buf := new(make([]byte, 4<<20))
		st.PutBufForTest(buf)
		drawn := st.CountDrawsForTest(buf)
		tw, err := st.NewTailWriterForTest(ctx, rec, meta.ObjKey{Name: prefix(0)}, "")
		Expect(err).NotTo(HaveOccurred())
		// A 4 MiB head and a 3 MiB tail piece: the body ends inside the
		// piece, so the writer draws one buffer, buf, which the held write has.
		_, _, err = tw.Consume(ctx, bytes.NewReader(mibPattern(7)), 7<<20, md5.New())
		Expect(err).NotTo(HaveOccurred())
		tail := gate.Next(ctx).Op()
		Expect(tail.Steps()).To(ContainElement(HaveField("Data", HaveLen(3<<20))), "the tail write is in flight")
		Expect(drawn()).To(Equal(1))
		st.EndLifetimeForTest()
		Expect(tw.Drain()).To(HaveOccurred(), "the write was abandoned")
		Expect(st.IdleBufsForTest(4<<20)).To(BeZero(), "librados may still read the buffer, so it did not go back")
		Expect(st.LentBufBytesForTest()).To(BeZero(), "and it is not counted as lent")
		Expect(st.GetBufForTest(4<<20)).NotTo(BeIdenticalTo(buf), "a later get of 4 MiB is not lent the abandoned write's buffer")
	}, SpecTimeout(20*time.Second))

	It("needs at the defaults room for a copy's hold twice and the largest piece four times", func() {
		Expect(s.MemoryBudgetFloorForTest()).To(BeEquivalentTo(2*((16<<20)+(10<<20)+(8<<20))),
			"a 16 MiB read window, a compressor's 10 MiB and two 4 MiB decoder blocks")
	})

	It("holds back another PUT while stalled clients hold the budget, and lets it through once one leaves", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(16<<20, 0)
		slowCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		slowDone := make(chan error, 4)
		for i := range 4 {
			slow := writer(ctx, i)
			go func() {
				// Its head and a megabyte of its first tail piece, then nothing,
				// as a client sending a byte within each request_timeout_ms.
				body := io.MultiReader(bytes.NewReader(make([]byte, 5<<20)), ctxReader{slowCtx})
				_, _, err := slow.Consume(slowCtx, body, 64<<20, md5.New())
				slowDone <- err
			}()
		}
		Eventually(held).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeEquivalentTo(16<<20),
			"each stalled client holds its piece's share while it sends nothing")
		fast := writer(ctx, 4)
		body := mibPattern(20)
		fastDone := make(chan error, 1)
		go func() {
			_, _, err := fast.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
			fastDone <- err
		}()
		Consistently(fastDone).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).ShouldNot(Receive(),
			"the stalled clients hold back the next PUT's tail")
		cancel()
		for range 4 {
			Eventually(slowDone).WithTimeout(soon).Should(Receive(MatchError(context.Canceled)))
		}
		Eventually(fastDone).WithTimeout(5*time.Second).Should(Receive(BeNil()), "the shares they gave back let it through")
		Expect(fast.Drain()).To(Succeed())
		Expect(c.Object(testDataPool, "", tailOID(prefix(4), 4)).Data).To(Equal(body[16<<20:]))
		Expect(held()).To(BeZero())
	}, SpecTimeout(20*time.Second))

	It("holds no more than the budget in the tail buffers of concurrent PUTs whose windows exceed it", func(ctx SpecContext) {
		// Five PUTs of two tail pieces each, whose 16 MiB windows would take
		// them all at once, on a budget eight pieces spend.
		const budget, puts = 32 << 20, 5
		s.SetMemoryBudgetForTest(budget, 0)
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		DeferCleanup(unblock)
		var started atomic.Int32
		writers := make([]*driver.TailWriter, puts)
		for i := range writers {
			for n := 1; n <= 2; n++ {
				c.BeforeWrite(testDataPool, "", tailOID(prefix(i), n), func(*cephstate.Object) {
					started.Add(1)
					<-release
				})
			}
			writers[i] = writer(ctx, i)
		}
		done := make(chan error, puts)
		for _, tw := range writers {
			// A byte short of three chunks, so the second piece ends the body
			// and no probe of its end takes a share.
			body := io.LimitReader(zeros{}, 12<<20-1)
			go func() {
				_, _, err := tw.Consume(ctx, body, -1, md5.New())
				done <- err
			}()
		}
		// A PUT reads a tail piece only once it holds the piece's share, so
		// once each has returned or waits for a share, none reads on.
		Eventually(func() int64 { return s.MemoryBudgetStats().PieceWaiting + int64(len(done)) }).
			WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeEquivalentTo(puts), "every PUT stops reading once the budget is spent")
		Eventually(started.Load).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeEquivalentTo(8),
			"eight 4 MiB pieces in flight spend the budget")
		var buffered uint64
		for _, tw := range writers {
			buffered += tw.Buffered()
		}
		Expect(buffered).To(BeNumerically("<=", budget), "five 16 MiB windows, whose tail buffers share one 32 MiB budget")
		Expect(s.MemoryBudgetForTest()).To(And(HaveField("Held", BeEquivalentTo(buffered)), HaveField("Peak", BeEquivalentTo(budget))),
			"every buffer carries its share")
		unblock()
		for range puts {
			Eventually(done).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
		}
		for _, tw := range writers {
			Expect(tw.Drain()).To(Succeed())
		}
		Expect(held()).To(BeZero(), "every write gave its share back")
	})

	It("waits for the budget before it reads a piece, and holds nothing when canceled while it waits", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(16<<20, 0)
		unblock := blockTails(0, 4)
		first := writer(ctx, 0)
		firstDone := make(chan error, 1)
		go func() {
			_, _, err := first.Consume(ctx, bytes.NewReader(mibPattern(20)), 20<<20, md5.New())
			firstDone <- err
		}()
		Eventually(held).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeEquivalentTo(16<<20),
			"the first PUT's tail pieces in flight hold the whole budget")
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		second := writer(ctx, 1)
		var read atomic.Int64
		body := &countingReader{r: bytes.NewReader(mibPattern(8)), n: &read}
		secondDone := make(chan error, 1)
		go func() {
			_, _, err := second.Consume(reqCtx, body, 8<<20, md5.New())
			secondDone <- err
		}()
		Eventually(read.Load).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeEquivalentTo(4<<20), "the head is read")
		Consistently(read.Load).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).Should(BeEquivalentTo(4<<20),
			"the tail piece is not read before its share is taken")
		cancel()
		Eventually(secondDone).WithTimeout(soon).Should(Receive(MatchError(context.Canceled)))
		Expect(held()).To(BeEquivalentTo(16<<20), "the canceled PUT took nothing")
		unblock()
		Eventually(firstDone).WithTimeout(soon).Should(Receive(BeNil()))
		Expect(first.Drain()).To(Succeed())
		Expect(held()).To(BeZero())
	})

	It("answers SlowDown for a first piece that waits past its deadline, holding nothing", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(16<<20, 50*time.Millisecond)
		unblock := blockTails(0, 4)
		first := writer(ctx, 0)
		firstDone := make(chan error, 1)
		go func() {
			_, _, err := first.Consume(ctx, bytes.NewReader(mibPattern(20)), 20<<20, md5.New())
			firstDone <- err
		}()
		Eventually(held).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeEquivalentTo(16 << 20))
		_, _, err := writer(ctx, 1).Consume(ctx, bytes.NewReader(mibPattern(8)), 8<<20, md5.New())
		Expect(err).To(MatchError(op.ErrSlowDown))
		Expect(held()).To(BeEquivalentTo(16<<20), "the refused PUT took nothing")
		Expect(s.MemoryBudgetStats()).To(HaveField("PieceSlowdowns", BeEquivalentTo(1)))
		unblock()
		Eventually(firstDone).WithTimeout(soon).Should(Receive(BeNil()))
		Expect(first.Drain()).To(Succeed())
	}, SpecTimeout(10*time.Second))

	It("gives a PUT's share back when its client goes away mid-piece, to the PUT waiting for it", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(16<<20, 0)
		reqCtx, cancel := context.WithCancel(ctx)
		defer cancel()
		stalled := make([]*driver.TailWriter, 4)
		stalledDone := make(chan error, len(stalled))
		for i := range stalled {
			stalled[i] = writer(ctx, i)
			go func() {
				body := io.MultiReader(bytes.NewReader(make([]byte, 5<<20)), ctxReader{reqCtx})
				_, _, err := stalled[i].Consume(reqCtx, body, 12<<20, md5.New())
				stalledDone <- err
			}()
		}
		Eventually(held).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeEquivalentTo(16<<20),
			"the stalled PUTs' tail pieces hold the whole budget while their clients send nothing")
		next := writer(ctx, 4)
		body := mibPattern(8)
		nextDone := make(chan error, 1)
		go func() {
			_, _, err := next.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
			nextDone <- err
		}()
		Consistently(nextDone).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).ShouldNot(Receive(),
			"the next PUT's tail waits for the budget")
		cancel()
		for range stalled {
			Eventually(stalledDone).WithTimeout(soon).Should(Receive(MatchError(context.Canceled)))
		}
		Eventually(nextDone).WithTimeout(5*time.Second).Should(Receive(BeNil()), "the canceled PUTs' shares let the next one read")
		Expect(next.Drain()).To(Succeed())
		Expect(c.Object(testDataPool, "", tailOID(prefix(4), 1)).Data).To(Equal(body[4<<20:]))
		for _, tw := range stalled {
			tw.Discard()
		}
		Expect(held()).To(BeZero())
	})

	It("completes a PUT whose pieces exceed the room the budget keeps for pieces, each taking that room", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(1<<20, 0)
		tw := writer(ctx, 0)
		body := mibPattern(20)
		_, size, err := tw.Consume(ctx, bytes.NewReader(body), int64(len(body)), md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(tw.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(20 << 20))
		for n := 1; n <= 4; n++ {
			Expect(c.Object(testDataPool, "", tailOID(prefix(0), n)).Data).To(Equal(body[n<<22:(n+1)<<22]), "tail %d", n)
		}
		Expect(s.MemoryBudgetForTest()).To(And(HaveField("Held", BeZero()), HaveField("Peak", BeNumerically("<=", 1<<20))),
			"a 4 MiB piece takes the quarter of the 1 MiB budget pieces always keep, and proceeds")
	}, SpecTimeout(10*time.Second))

	It("gives every share back when a tail write fails", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(32<<20, 0)
		c.FailNextWrite(testDataPool, "", tailOID(prefix(0), 1), syscall.ETIMEDOUT)
		tw := writer(ctx, 0)
		_, _, err := tw.Consume(ctx, bytes.NewReader(mibPattern(16)), 16<<20, md5.New())
		if err == nil {
			err = tw.Drain()
		}
		Expect(err).To(MatchError(op.ErrRequestTimedOut))
		tw.Discard()
		Expect(held()).To(BeZero())
	})

	// partWriterAt is the writer of part 1 of "part" under prefix.
	partWriterAt := func(ctx context.Context, prefix string) *driver.PartWriter {
		GinkgoHelper()
		target := meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "part"}}
		l, err := s.PlanPutForTest(ctx, rec, target.Key, "")
		Expect(err).NotTo(HaveOccurred())
		m := meta.NewPartManifest(target, rec.Info.PlacementRule, meta.PlacementRule{}, prefix, 1, l.Stripe)
		return s.NewPartWriterForTest(&m, l, 1)
	}
	partWriter := func(ctx context.Context) *driver.PartWriter {
		GinkgoHelper()
		return partWriterAt(ctx, "part.2~id")
	}
	const partHead = putBucketID + "__multipart_part.2~id.1"

	It("hands a part's kept first stripe and its share over through resume, and gives the share back once written", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(32<<20, 0)
		c.Put(testDataPool, "", partHead, []byte("old"))
		body := bytes.NewReader(mibPattern(6))
		first := partWriter(ctx)
		_, err := first.Consume(ctx, body, 6<<20, md5.New())
		Expect(err).To(MatchError(radosclient.ErrExists))
		Expect(held()).To(BeEquivalentTo(4<<20), "the kept first stripe holds its share")
		retry := partWriterAt(ctx, "part.2~retry")
		size, err := retry.Resume(ctx, first, body, md5.New())
		Expect(err).NotTo(HaveOccurred())
		Expect(retry.Drain()).To(Succeed())
		Expect(size).To(BeEquivalentTo(6 << 20))
		Expect(first.First()).To(BeNil(), "resume took the stripe")
		Expect(held()).To(BeZero())
	})

	It("gives a kept first stripe's share back on discard", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(32<<20, 0)
		c.Put(testDataPool, "", partHead, []byte("old"))
		first := partWriter(ctx)
		_, err := first.Consume(ctx, bytes.NewReader(mibPattern(6)), 6<<20, md5.New())
		Expect(err).To(MatchError(radosclient.ErrExists))
		Expect(held()).To(BeEquivalentTo(4 << 20))
		first.Discard()
		Expect(held()).To(BeZero())
	})

	DescribeTable("gives a part's first-stripe share back when it cannot be read whole",
		func(ctx SpecContext, kv map[string]string, body func() io.Reader, want error) {
			s = openPutStore(ctx, c, cephlink.Release(), kv, time.Now())
			s.SetMemoryBudgetForTest(256<<20, 0)
			_, err := partWriter(ctx).Consume(ctx, body(), -1, md5.New())
			Expect(err).To(MatchError(want))
			Expect(held()).To(BeZero())
		},
		Entry("a body cut short", map[string]string(nil),
			func() io.Reader { return &cutReader{r: bytes.NewReader(mibPattern(1)), err: io.ErrUnexpectedEOF} }, op.ErrRequestTimeout),
		Entry("a stripe past rgw_max_put_size", map[string]string{"rgw_max_put_size": "1048576"},
			func() io.Reader { return bytes.NewReader(mibPattern(2)) }, op.ErrEntityTooLarge),
		Entry("a stripe past the put window", map[string]string{"rgw_obj_stripe_size": "33554432"},
			func() io.Reader { return bytes.NewReader(make([]byte, 20<<20)) }, op.ErrUnknown),
	)

	It("gives a tail piece's share back when the body passes rgw_max_put_size", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_max_put_size": "6291456"}, time.Now())
		s.SetMemoryBudgetForTest(32<<20, 0)
		tw := writer(ctx, 0)
		_, _, err := tw.Consume(ctx, bytes.NewReader(mibPattern(10)), -1, md5.New())
		Expect(err).To(MatchError(op.ErrEntityTooLarge))
		Expect(tw.Tails()).To(BeEmpty(), "the piece past the limit was never issued")
		Expect(held()).To(BeZero())
	})

	DescribeTable("gives every share back when a panic unwinds the request, which the handler's recovery survives",
		func(ctx SpecContext, start func(context.Context) func() error) {
			s.SetMemoryBudgetForTest(32<<20, 0)
			consume := start(ctx)
			var err error
			Expect(func() { err = consume() }).To(PanicWith("boom"))
			Expect(err).NotTo(HaveOccurred(), "Consume never returned")
			Eventually(held).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeZero())
		},
		Entry("a body reader that panics mid-piece", func(ctx context.Context) func() error {
			tw := writer(ctx, 0)
			return func() error {
				_, _, err := tw.Consume(ctx, panicReader{bytes.NewReader(mibPattern(6))}, -1, md5.New())
				return err
			}
		}),
		Entry("a body reader that panics within a part's first stripe", func(ctx context.Context) func() error {
			pw := partWriter(ctx)
			return func() error {
				_, err := pw.Consume(ctx, panicReader{bytes.NewReader(mibPattern(1))}, -1, md5.New())
				return err
			}
		}),
		Entry("a write of a part's first stripe that panics", func(ctx context.Context) func() error {
			var err error
			s, err = driver.Open(ctx, panicCluster{Cluster: c.Tap, oid: partHead}, c.options(nil), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(s.Close)
			s.SetMemoryBudgetForTest(32<<20, 0)
			pw := partWriter(ctx)
			return func() error {
				_, err := pw.Consume(ctx, bytes.NewReader(mibPattern(5)), 5<<20, md5.New())
				return err
			}
		}),
	)

	It("takes a part's first stripe's share before it reads the stripe, and its window room after", func(ctx SpecContext) {
		s.SetMemoryBudgetForTest(16<<20, 0)
		unblock := blockTails(0, 4)
		tail := writer(ctx, 0)
		tailDone := make(chan error, 1)
		go func() {
			_, _, err := tail.Consume(ctx, bytes.NewReader(mibPattern(20)), 20<<20, md5.New())
			tailDone <- err
		}()
		Eventually(held).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeEquivalentTo(16 << 20))
		part := partWriter(ctx)
		var read atomic.Int64
		partDone := make(chan error, 1)
		go func() {
			_, err := part.Consume(ctx, &countingReader{r: bytes.NewReader(mibPattern(5)), n: &read}, 5<<20, md5.New())
			partDone <- err
		}()
		Consistently(read.Load).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).Should(BeZero(),
			"the part's first stripe waits for its share before it is read")
		unblock()
		Eventually(tailDone).WithTimeout(soon).Should(Receive(BeNil()))
		Eventually(partDone).WithTimeout(soon).Should(Receive(BeNil()))
		Expect(tail.Drain()).To(Succeed())
		Expect(part.Drain()).To(Succeed())
		Expect(read.Load()).To(BeEquivalentTo(5 << 20))
		Expect(held()).To(BeZero())
	})
})

// panicReader reads r, then panics with "boom" where r would end.
type panicReader struct{ r io.Reader }

func (p panicReader) Read(b []byte) (int, error) {
	n, err := p.r.Read(b)
	if errors.Is(err, io.EOF) {
		panic("boom")
	}
	return n, err
}

// partPattern is mibPattern for the k-th of several bodies, k below 15: n MiB,
// n below 16, whose every MiB holds a byte value of its own and of k, so a
// piece of another body or of another MiB shows.
func partPattern(k, n int) []byte {
	b := make([]byte, n<<20)
	for i := range b {
		b[i] = byte(16*k + 1 + i>>20)
	}
	return b
}
