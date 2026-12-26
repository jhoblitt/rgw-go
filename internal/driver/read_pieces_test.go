//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/klauspost/compress/snappy"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// decodeGolden decodes the manifest golden name from meta's testdata and
// moves it into bucket, whose marker names its stripes.
func decodeGolden(name string, bucket meta.BucketID) meta.Manifest {
	GinkgoHelper()
	b, err := os.ReadFile(filepath.Join("..", "meta", "testdata", "manifests", name+".bin"))
	Expect(err).NotTo(HaveOccurred())
	d := denc.NewDecoder(b)
	m := meta.DecodeManifest(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	m.Obj.Bucket, m.TailPlacement.Bucket = bucket, bucket
	return m
}

// failingSink takes its first write and answers every later one with fail.
type failingSink struct {
	writes int
	fail   func(p []byte) (int, error)
}

func (f *failingSink) Write(p []byte) (int, error) {
	f.writes++
	if f.writes == 1 {
		return len(p), nil
	}
	return f.fail(p)
}

// stepTypes names the type of each step, in order.
func stepTypes(steps []radosclient.Step) []string {
	out := make([]string, 0, len(steps))
	for _, s := range steps {
		out = append(out, fmt.Sprintf("%T", s))
	}
	return out
}

// readCall is one read op: its object and the extent of its read step, zero
// for an op without one.
type readCall struct {
	oid    string
	ofs, n uint64
}

// callsOf describes ops as readCall does.
func callsOf(ops []cephtap.Op) []readCall {
	calls := make([]readCall, len(ops))
	for i := range ops {
		calls[i].oid = ops[i].OID
		for _, step := range ops[i].Steps() {
			if st, ok := step.(*radosclient.ReadStep); ok {
				calls[i].ofs, calls[i].n = st.Offset, st.Length
			}
		}
	}
	return calls
}

// plaintextCompressible is compressible and seeded, like populate.sh's
// payload_compressible.
func plaintextCompressible(n int) []byte {
	r := rand.New(rand.NewPCG(1, 2))
	out := make([]byte, n)
	words := []string{"alpha ", "beta ", "gamma ", "delta "}
	for i := 0; i < n; {
		i += copy(out[i:], words[r.IntN(len(words))])
	}
	return out
}

// errSinkGone is a client that went away mid-response.
var errSinkGone = errors.New("client went away")

// leavingSink is a client that leaves as its first write arrives: it cancels
// its request's context and fails the write with it.
type leavingSink struct {
	leave func()
	wrote int
}

func (l *leavingSink) Write(p []byte) (int, error) {
	l.wrote += len(p)
	l.leave()
	return 0, context.Canceled
}

// blockingSink collects what it is written. On its at'th write it closes
// writing, then waits for resume before taking the bytes.
type blockingSink struct {
	at      int
	writes  int
	writing chan struct{}
	resume  chan struct{}
	buf     bytes.Buffer
}

func (b *blockingSink) Write(p []byte) (int, error) {
	b.writes++
	if b.writes == b.at {
		close(b.writing)
		<-b.resume
	}
	return b.buf.Write(p)
}

const (
	// readMarker is the marker of readBucket's bucket, and largePrefix the
	// prefix of large.bin's stripes.
	readMarker  = "m1"
	largePrefix = ".AkTbQPoXT3s8QcthZt-DpS5NPRLqS5u_"
)

// readBucket is the bucket of the ReadObject specs.
func readBucket() *op.BucketRecord {
	return &op.BucketRecord{Info: meta.BucketInfo{
		Bucket:        meta.BucketID{Name: "plain", Marker: readMarker, ID: readMarker},
		PlacementRule: meta.ParsePlacementRule("default-placement"),
	}}
}

// readPayload is n bytes that seed sets.
func readPayload(n int, seed byte) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = seed + byte(i%251)
	}
	return b
}

// largeManifestIn is large.bin's layout in rec's bucket for an object of n
// bytes: a 4 MiB head, then 4 MiB stripes.
func largeManifestIn(rec *op.BucketRecord, n uint64) meta.Manifest {
	return stripedManifestIn(rec, n, 4<<20)
}

// stripedManifestIn is largeManifestIn with a head and stripes of stripe bytes.
func stripedManifestIn(rec *op.BucketRecord, n, stripe uint64) meta.Manifest {
	m := meta.NewManifest()
	m.Obj = meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "large.bin"}}
	m.ObjSize, m.HeadSize, m.MaxHeadSize = n, stripe, stripe
	m.Prefix = largePrefix
	m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: stripe, StripeMaxSize: stripe}}
	m.TailPlacement = meta.BucketPlacement{Bucket: rec.Info.Bucket, PlacementRule: rec.Info.PlacementRule}
	m.HeadPlacementRule = rec.Info.PlacementRule
	return m
}

func largeAttrs(m meta.Manifest) map[string][]byte {
	return map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrManifest: encode(m)}
}

func readFrom(ctx context.Context, store *driver.Store, st *op.ObjectState, ofs, n uint64) ([]byte, error) {
	var out bytes.Buffer
	err := store.ReadObject(ctx, st, op.ByteRange{Offset: ofs, Length: n}, &out)
	return out.Bytes(), err
}

// compressedBlocks is 10 MiB of plaintext, the same compressed with snappy per
// 4 MiB block (RGWPutObj_Compress), and its block map.
func compressedBlocks() (plain, comp []byte, ci meta.CompressionInfo) {
	plain = plaintextCompressible(10 << 20)
	ci = meta.NewCompressionInfo()
	ci.Type, ci.OrigSize = compression.Snappy, 10<<20
	for ofs := 0; ofs < len(plain); ofs += 4 << 20 {
		b := snappy.Encode(nil, plain[ofs:min(ofs+4<<20, len(plain))])
		ci.Blocks = append(ci.Blocks, meta.CompressionBlock{OldOfs: uint64(ofs), NewOfs: uint64(len(comp)), Len: uint64(len(b))})
		comp = append(comp, b...)
	}
	return plain, comp, ci
}

func compressedAttrs(m meta.Manifest, ci meta.CompressionInfo) map[string][]byte {
	attrs := largeAttrs(m)
	attrs[meta.AttrCompression] = encode(ci)
	return attrs
}

// These specs look at the reads themselves: which there are, and what each
// waits for.
var _ = Describe("ReadObject", cephtest.CheckCluster, func() {
	const (
		marker = readMarker
		prefix = largePrefix
		// quarter is a quarter of rgw_max_chunk_size's and
		// rgw_get_obj_max_req_size's default, 4 MiB.
		quarter = 1 << 20
	)
	var (
		c     *site
		ids   rookZone
		plain *op.BucketRecord
	)
	put := func(oid string, data []byte, attrs map[string][]byte) {
		GinkgoHelper()
		c.Store(testDataPool, "", oid, &cephstate.Object{Data: data, Xattrs: attrs})
	}
	// inData matches the reads of the data pool.
	inData := func() []cephtap.Match {
		return []cephtap.Match{cephtap.Reads, cephtap.In(c.Place(testDataPool, ""))}
	}
	// tails matches the reads of large.bin's stripes past its head.
	tails := func() []cephtap.Match {
		return append(inData(), func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, marker+"__shadow_"+prefix) })
	}
	tail := func(i int) string { return marker + "__shadow_" + prefix + strconv.Itoa(i) }
	// putStriped stores data as large.bin by m: a head of m's size, then
	// stripes of stripe bytes.
	putStriped := func(m meta.Manifest, data []byte, stripe int) {
		GinkgoHelper()
		put(marker+"_large.bin", data[:m.HeadSize], largeAttrs(m))
		for i, rest := 1, data[m.HeadSize:]; len(rest) > 0; i++ {
			n := min(stripe, len(rest))
			put(tail(i), rest[:n], nil)
			rest = rest[n:]
		}
	}
	// quarterStore is a store that reads a quarter of the defaults at once: an
	// object of 7 MiB has as many stripes there as one of 28 MiB at the
	// defaults.
	quarterStore := func(ctx context.Context) *driver.Store {
		GinkgoHelper()
		s, err := c.open(ctx, map[string]string{
			"rgw_zone": "ceph-objectstore", "rgw_max_chunk_size": strconv.Itoa(quarter),
			"rgw_get_obj_max_req_size": strconv.Itoa(quarter), "rgw_get_obj_window_size": strconv.Itoa(4 * quarter),
		}, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		return s
	}

	BeforeEach(func(ctx SpecContext) {
		c = newSite(ctx)
		ids = seedRookZone(c, "ceph-objectstore", true)
		plain = readBucket()
	})

	It("reads a head-only object larger than a request in pieces of rgw_get_obj_max_req_size", func(ctx SpecContext) {
		data := readPayload(9<<20, 2)
		put(marker+"_nine.bin", data, map[string][]byte{meta.AttrETag: []byte("e")})
		s := openZone(ctx, c)
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "nine.bin"})
		Expect(err).NotTo(HaveOccurred())
		reads := c.Record(inData()...)
		Expect(readFrom(ctx, s, st, 1, 9<<20-1)).To(Equal(data[1:]))
		Expect(callsOf(reads.Ops())).To(ConsistOf(
			readCall{marker + "_nine.bin", 1, 4 << 20},
			readCall{marker + "_nine.bin", 4<<20 + 1, 4 << 20},
			readCall{marker + "_nine.bin", 8<<20 + 1, 1<<20 - 1},
		), "iterate_obj's loop without a manifest")
	})

	It("serves a prefetched head without a RADOS read, and an unprefetched one with a guarded read", func(ctx SpecContext) {
		data := readPayload(3<<20, 2)
		put(marker+"_k", data, map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrIDTag: []byte("tag\x00")})
		s := openZone(ctx, c)
		reads := c.Record(inData()...)
		st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s, st, 0, 3<<20)).To(Equal(data))
		Expect(reads.Ops()).To(HaveLen(1), "the prefetch op was the only RADOS op")

		st, err = s.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		reads.Clear()
		Expect(readFrom(ctx, s, st, 10, 100)).To(Equal(data[10:110]))
		ops := reads.Ops()
		Expect(ops).To(HaveLen(1))
		Expect(ops[0].OID).To(Equal(marker + "_k"))
		steps := ops[0].Steps()
		Expect(steps).To(HaveLen(2))
		Expect(steps[0]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrIDTag, Op: radosclient.CmpEQ, Value: []byte("tag\x00")}),
			"append_atomic_test on a head read")
		Expect(steps[1]).To(And(BeAssignableToTypeOf(&radosclient.ReadStep{}), HaveField("Offset", BeEquivalentTo(10)), HaveField("Length", BeEquivalentTo(100))))
	})

	It("reads a prefetched part past the prefetch with one guarded read for the rest", func(ctx SpecContext) {
		data := readPayload(5<<20, 3)
		put(marker+"_k", data, map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrIDTag: []byte("tag\x00")})
		s := openZone(ctx, c)
		st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Head).To(HaveLen(4 << 20))
		reads := c.Record(inData()...)
		Expect(readFrom(ctx, s, st, 3<<20, 2<<20)).To(Equal(data[3<<20:]))
		ops := reads.Ops()
		Expect(ops).To(HaveLen(1))
		steps := ops[0].Steps()
		Expect(stepTypes(steps)).To(Equal([]string{"*radosclient.CmpXattrStep", "*radosclient.ReadStep"}))
		Expect(steps[1]).To(And(HaveField("Offset", BeEquivalentTo(4<<20)), HaveField("Length", BeEquivalentTo(1<<20))),
			"get_obj_iterate_cb serves the prefetched part and reads from where it ends")
	})

	It("serves a head of exactly rgw_max_chunk_size from the prefetch alone", func(ctx SpecContext) {
		data := readPayload(4<<20, 4)
		put(marker+"_large.bin", data, largeAttrs(largeManifestIn(plain, 4<<20)))
		s := openZone(ctx, c)
		reads := c.Record(inData()...)
		st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s, st, 0, 4<<20)).To(Equal(data))
		Expect(reads.Ops()).To(HaveLen(1))
	})

	It("issues iterate_obj's pieces: per stripe, at most rgw_get_obj_max_req_size, with location_ofs", func(ctx SpecContext) {
		// An explicit manifest: head 1 MiB, then a 6 MiB piece stored at loc_ofs 512 in one shadow object.
		m := meta.NewManifest()
		m.ExplicitObjs = true
		m.Obj = meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "x"}}
		shadow := meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "sh", NS: meta.NSShadow}}
		m.ObjSize, m.HeadSize, m.MaxHeadSize = 7<<20, 1<<20, 1<<20
		m.Objs = map[uint64]meta.ManifestPart{0: {Loc: m.Obj, Size: 1 << 20}, 1 << 20: {Loc: shadow, LocOfs: 512, Size: 6 << 20}}
		data := readPayload(7<<20, 5)
		put(marker+"_x", data[:1<<20], largeAttrs(m))
		put(marker+"__shadow_sh", append(make([]byte, 512), data[1<<20:]...), nil)
		s := openZone(ctx, c)
		reads := c.Record(inData()...)
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "x"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s, st, 1<<20-10, 6<<20+10)).To(Equal(data[1<<20-10:]))
		calls := callsOf(reads.Ops())
		Expect(calls[0]).To(Equal(readCall{oid: marker + "_x"}), "the stat")
		Expect(calls[1:]).To(ConsistOf(
			readCall{marker + "_x", 1<<20 - 10, 10},
			readCall{marker + "__shadow_sh", 512, 4 << 20},
			readCall{marker + "__shadow_sh", 512 + 4<<20, 2 << 20},
		))
	})

	It("reads a multipart object's range across a part boundary from the right stripes", func(ctx SpecContext) {
		const p = "multipart.bin.2~vXcCS0UgSATwQOecOwRkZrWyEyux7jO"
		data := readPayload(7<<20, 6)
		put(marker+"_multipart.bin", nil, largeAttrs(decodeGolden("squid-multipart", plain.Info.Bucket)))
		put(marker+"__shadow_"+p+".2_1", data[:4<<20], nil)
		put(marker+"__multipart_"+p+".3", data[4<<20:], nil)
		s := openZone(ctx, c)
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "multipart.bin"})
		Expect(err).NotTo(HaveOccurred())
		reads := c.Record(inData()...)
		Expect(readFrom(ctx, s, st, 13<<20, 5<<20)).To(Equal(data[1<<20 : 6<<20]))
		Expect(callsOf(reads.Ops())).To(ConsistOf(
			readCall{marker + "__shadow_" + p + ".2_1", 1 << 20, 3 << 20},
			readCall{marker + "__multipart_" + p + ".3", 0, 2 << 20},
		))
	})

	It("holds a piece's share of the window until it is written, so reads held behind a slow one start no more", func(ctx SpecContext) {
		// 7 MiB: a prefetched 1 MiB head and six 1 MiB tails under a 4 MiB
		// window. Tails 1-4 wait for the spec; 5 and 6 answer at once. Tails
		// 2-4 finish their reads before tail 1, and the bytes still come out
		// in offset order.
		data := readPayload(7*quarter, 5)
		putStriped(stripedManifestIn(plain, 7*quarter, quarter), data, quarter)
		s := quarterStore(ctx)
		st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		var started, inflight, peak atomic.Int32
		c.Before(func(context.Context, cephtap.Op) {
			started.Add(1)
			n := inflight.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
		}, tails()...)
		c.After(func(context.Context, cephtap.Op) { inflight.Add(-1) }, tails()...)
		gate := c.On(tails()...).Every().Hold()
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- s.ReadObject(ctx, st, op.ByteRange{Offset: 0, Length: 7 * quarter}, &out) }()
		Eventually(func() []*cephtap.Held { return gate.Held() }).WithTimeout(10*time.Second).Should(HaveLen(4), "4 MiB window / 1 MiB pieces")
		for _, h := range gate.Held() {
			if h.Op().OID != tail(1) {
				h.Send()
			}
		}
		Eventually(inflight.Load).WithTimeout(10*time.Second).Should(BeEquivalentTo(1), "tails 2-4 are read and wait to be written behind tail 1")
		Consistently(started.Load).Should(BeEquivalentTo(4),
			"no fifth read starts while tails 2-4 hold the window, where radosgw's throttle would start three more")
		gate.Open()
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(Succeed()))
		Expect(out.Bytes()).To(Equal(data))
		Expect(started.Load()).To(BeEquivalentTo(6))
		Expect(peak.Load()).To(BeNumerically("<=", 4))
		Expect(s.PooledBuffersForTest()).To(BeNumerically(">", 0), "buffers of reads that ended went back to the free list")
	})

	It("holds a piece's share of the window while the sink takes its bytes, so a slow client starts no more reads", func(ctx SpecContext) {
		// 7 MiB: a prefetched 1 MiB head and six 1 MiB tails under a 4 MiB
		// window. No read is held; the sink takes the head, then blocks on
		// tail 1.
		data := readPayload(7*quarter, 15)
		putStriped(stripedManifestIn(plain, 7*quarter, quarter), data, quarter)
		s := quarterStore(ctx)
		st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		reads := c.Record(tails()...)
		started := func() int { return len(reads.Ops()) }
		sink := &blockingSink{at: 2, writing: make(chan struct{}), resume: make(chan struct{})}
		resume := sync.OnceFunc(func() { close(sink.resume) })
		defer resume()
		done := make(chan error, 1)
		go func() { done <- s.ReadObject(ctx, st, op.ByteRange{Length: 7 * quarter}, sink) }()
		Eventually(sink.writing).WithTimeout(10*time.Second).Should(BeClosed(), "the sink took the head and is taking tail 1")
		Eventually(started).WithTimeout(10*time.Second).Should(Equal(4), "tails 1-4 fill the window")
		Consistently(started).Should(Equal(4),
			"no fifth read starts while tail 1 is being written: it holds its share, and tails 2-4, read, hold theirs")
		resume()
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(Succeed()))
		Expect(sink.buf.Bytes()).To(Equal(data))
		Expect(started()).To(Equal(6))
	})

	It("counts a pooled buffer against the window, not the bytes its piece asks for", func(ctx SpecContext) {
		// Stripes of 512 KiB+1 each take a pooled 1 MiB buffer: four fit the
		// 4 MiB window, where their lengths alone would let seven in.
		const stripeLen = quarter/2 + 1
		m := stripedManifestIn(plain, quarter+8*stripeLen, quarter)
		m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: quarter, StripeMaxSize: stripeLen}}
		data := readPayload(quarter+8*stripeLen, 16)
		putStriped(m, data, stripeLen)
		s := quarterStore(ctx)
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		reads := c.Record(tails()...)
		started := func() int { return len(reads.Ops()) }
		gate := c.On(tails()...).Every().Hold()
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() {
			done <- s.ReadObject(ctx, st, op.ByteRange{Offset: quarter, Length: 8 * stripeLen}, &out)
		}()
		Eventually(started).WithTimeout(10 * time.Second).Should(Equal(4))
		Consistently(started).Should(Equal(4), "four 1 MiB buffers fill the window")
		gate.Open()
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(Succeed()))
		Expect(started()).To(Equal(8))
		Expect(out.Bytes()).To(Equal(data[quarter:]))
	})

	DescribeTable("stops on a sink that fails mid-stream: it cancels the reads in flight, drops their buffers and waits for them",
		func(ctx SpecContext, fail func(p []byte) (int, error), want error) {
			// 5 MiB: the prefetched head, then four tails, all four in flight
			// before tail 1 answers; the sink takes the head and fails on tail 1.
			putStriped(stripedManifestIn(plain, 5*quarter, quarter), readPayload(5*quarter, 14), quarter)
			s := quarterStore(ctx)
			st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
			Expect(err).NotTo(HaveOccurred())
			gate := c.On(tails()...).Every().MayNotLand().Hold()
			sink := &failingSink{fail: fail}
			done := make(chan error, 1)
			active := -1
			go func() {
				err := s.ReadObject(ctx, st, op.ByteRange{Length: 5 * quarter}, sink)
				active = len(gate.Held())
				done <- err
			}()
			Eventually(func() []*cephtap.Held { return gate.Held() }).WithTimeout(10 * time.Second).Should(HaveLen(4))
			held := gate.Held()
			for _, h := range held {
				if h.Op().OID == tail(1) {
					h.Send()
				}
			}
			Eventually(done).WithTimeout(10 * time.Second).Should(Receive(MatchError(want)))
			Expect(sink.writes).To(Equal(2), "the head, then tail 1")
			Expect(active).To(BeZero(), "every read had returned before ReadObject did")
			canceled := 0
			for _, h := range held {
				if h.Op().Sent == 0 {
					canceled++
				}
			}
			Expect(canceled).To(Equal(3), "the failure canceled tails 2-4")
			Expect(s.PooledBuffersForTest()).To(BeEquivalentTo(1), "tail 1's buffer went back to the free list; the abandoned reads' did not")
			Expect(s.LentBufBytesForTest()).To(BeEquivalentTo(quarter),
				"the abandoned reads' buffers left the lent bytes; the prefetched head's, which the state owns, stays lent")
			st.ReleaseHead()
			Expect(s.LentBufBytesForTest()).To(BeZero(), "and leaves them with the state's release")
		},
		Entry("an error", func([]byte) (int, error) { return 0, errSinkGone }, errSinkGone),
		Entry("a short write", func(p []byte) (int, error) { return len(p) / 2, nil }, io.ErrShortWrite),
	)

	It("returns from a GET whose client leaves as its head is written with nothing reading the head, so its release is safe", func(ctx SpecContext) {
		putStriped(stripedManifestIn(plain, 5*quarter, quarter), readPayload(5*quarter, 14), quarter)
		s := quarterStore(ctx)
		reqCtx, leave := context.WithCancel(ctx)
		defer leave()
		st, err := s.PrefetchObject(reqCtx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		held := st.Head
		gate := c.On(tails()...).Every().MayNotLand().Hold()
		sink := &leavingSink{leave: func() {
			gate.Next(ctx) // a tail's read is in flight
			leave()
		}}
		err = s.ReadObject(reqCtx, st, op.ByteRange{Length: 5 * quarter}, sink)
		Expect(err).To(MatchError(context.Canceled))
		Expect(sink.wrote).To(Equal(quarter), "the client left as the head was written")
		Expect(s.LentBufBytesForTest()).To(BeEquivalentTo(quarter), "the head's buffer is still the state's")
		Expect(s.IdleBufsForTest(quarter)).To(BeZero())
		st.ReleaseHead()
		Expect(s.LentBufBytesForTest()).To(BeZero())
		Expect(s.IdleBufsForTest(quarter)).To(Equal(1))
		for i := range held {
			held[i] = 0xFF
		}
		next := s.GetBufForTest(quarter)
		Expect(&(*next)[0]).To(BeIdenticalTo(&held[0]), "the next request is lent the head's buffer, which the race detector sees no reader of")
	})

	It("returns the context error and drops the buffers of abandoned reads", func(ctx SpecContext) {
		putStriped(stripedManifestIn(plain, 5*quarter, quarter), readPayload(5*quarter, 14), quarter)
		s := quarterStore(ctx)
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		gate := c.On(tails()...).Every().MayNotLand().Hold()
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		done := make(chan error, 1)
		go func() {
			done <- s.ReadObject(rctx, st, op.ByteRange{Offset: quarter, Length: 4 * quarter}, io.Discard)
		}()
		gate.Next(ctx)
		cancel()
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(MatchError(context.Canceled)))
		Expect(s.PooledBuffersForTest()).To(BeZero(), "no buffer of an abandoned read went back to the free list")
		Expect(s.LentBufBytesForTest()).To(BeZero(), "the abandoned reads' buffers left the lent bytes")
	})

	It("takes a stripe for the head only when it is the head's RADOS object, as iterate_obj compares raw objects", func(ctx SpecContext) {
		// An explicit manifest's pieces carry no placement rule, so radosgw
		// places even the piece that names the head by the zonegroup's
		// default placement. In a bucket of another storage class that is
		// another pool, where the piece is read, unguarded, though the
		// prefetch holds it.
		editRoot(c, meta.ZoneInfoOID(ids.zoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			z.PlacementPools["default-placement"].StorageClasses["COLD"] = meta.ZoneStorageClass{DataPool: new(meta.ParsePool("cold.data"))}
		})
		s := openZone(ctx, c)
		cold := &op.BucketRecord{Info: meta.BucketInfo{Bucket: plain.Info.Bucket, PlacementRule: meta.ParsePlacementRule("default-placement/COLD")}}
		m := meta.NewManifest()
		m.ExplicitObjs = true
		m.Obj = meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "old.bin"}}
		m.ObjSize, m.HeadSize = 1024, 1024
		m.Objs = map[uint64]meta.ManifestPart{0: {Loc: m.Obj, Size: 1024}}
		attrs := largeAttrs(m)
		attrs[meta.AttrIDTag] = []byte("tag\x00")
		// The two pools' objects differ, so the bytes say which was read.
		data, piece := readPayload(1024, 9), readPayload(1024, 10)
		c.Store("cold.data", "", marker+"_old.bin", &cephstate.Object{Data: data, Xattrs: attrs})
		put(marker+"_old.bin", piece, attrs)
		reads := c.Record(cephtap.Reads)

		st, err := s.PrefetchObject(ctx, cold, meta.ObjKey{Name: "old.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Head).To(Equal(data))
		Expect(readFrom(ctx, s, st, 0, 1024)).To(Equal(piece))
		ops := reads.Ops()
		Expect(ops).To(HaveLen(2), "the piece went to RADOS")
		Expect(ops[1].OID).To(Equal(marker + "_old.bin"))
		Expect(stepTypes(ops[1].Steps())).To(Equal([]string{"*radosclient.ReadStep"}), "without the idtag guard")
		Expect(ops[0].Pool).To(Equal(c.Place("cold.data", "")), "the head")
		Expect(ops[1].Pool).To(Equal(c.Place(testDataPool, "")), "the piece")

		st, err = s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "old.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s, st, 0, 1024)).To(Equal(piece))
		Expect(reads.Ops()).To(HaveLen(3), "in the default placement the piece is the head, served from the prefetch")
	})

	Describe("a compressed object", func() {
		It("reads exactly the compressed range fixup_range selects", func(ctx SpecContext) {
			plain10, comp, ci := compressedBlocks()
			Expect(len(comp)).To(BeNumerically("<", 4<<20), "everything is in the head")
			put(marker+"_large.bin", comp, compressedAttrs(largeManifestIn(plain, uint64(len(comp))), ci))
			s := openZone(ctx, c)
			st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
			Expect(err).NotTo(HaveOccurred())
			reads := c.Record(inData()...)
			Expect(readFrom(ctx, s, st, 5<<20, 1<<20)).To(Equal(plain10[5<<20 : 6<<20]))
			b := ci.Blocks[1]
			Expect(callsOf(reads.Ops())).To(Equal([]readCall{{marker + "_large.bin", b.NewOfs, b.Len}}))
		})
	})
})
