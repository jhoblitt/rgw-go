package driver_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"maps"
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

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/radosclientfakes"
)

// fillReadStep answers a read of data, trimmed at its end as RADOS trims it.
func fillReadStep(st *radosclient.ReadStep, data []byte) {
	start := min(st.Offset, uint64(len(data)))
	chunk := data[start:min(start+st.Length, uint64(len(data)))]
	if st.Buf == nil {
		st.Result.Data, st.Result.N = append([]byte(nil), chunk...), len(chunk)
		return
	}
	st.Result.N = copy(st.Buf, chunk)
	st.Result.Data = st.Buf[:st.Result.N]
}

// fillHead answers op as an object holding data, with attrs among its xattrs
// and cls_version {1, "t"}, and returns its version, 1.
func fillHead(rop *radosclient.ReadOp, data []byte, attrs map[string][]byte) uint64 {
	for _, step := range rop.Steps() {
		switch st := step.(type) {
		case *radosclient.ExecStep:
			st.Result.Set(encode(version.ReadRet{Objv: version.ObjVersion{Ver: 1, Tag: "t"}}), 0)
		case *radosclient.GetXattrsStep:
			st.Result.Xattrs = maps.Clone(attrs)
		case *radosclient.StatStep:
			st.Result.Size, st.Result.ModTime = uint64(len(data)), time.Unix(1700000000, 0)
		case *radosclient.ReadStep:
			fillReadStep(st, data)
		}
	}
	return 1
}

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

// readStub is the shape of a FakePool's ReadStub.
type readStub = func(context.Context, string, *radosclient.ReadOp, radosclient.OpFlags) (uint64, error)

// readCall is one op a pool ran: its object and the extent of its read
// step, zero for an op without one.
type readCall struct {
	oid    string
	ofs, n uint64
}

// isStat reports that rop is a head op, which carries a stat.
func isStat(rop *radosclient.ReadOp) bool {
	for _, step := range rop.Steps() {
		if _, ok := step.(*radosclient.StatStep); ok {
			return true
		}
	}
	return false
}

// fillRead answers a read of large.bin's layout with data: the head holds
// its first 4 MiB and the shadow stripe <prefix><i> the 4 MiB from 4 MiB × i.
func fillRead(rop *radosclient.ReadOp, data []byte, oid, prefix, marker string) error {
	stripe := data[:min(4<<20, len(data))]
	if oid != marker+"_large.bin" {
		i, err := strconv.Atoi(strings.TrimPrefix(oid, marker+"__shadow_"+prefix))
		if err != nil {
			return &radosclient.Error{Errno: 2, Op: "read " + oid}
		}
		stripe = data[min(i<<22, len(data)):min((i+1)<<22, len(data))]
	}
	for _, step := range rop.Steps() {
		if st, ok := step.(*radosclient.ReadStep); ok {
			fillReadStep(st, stripe)
		}
	}
	return nil
}

// recordingStub records each op in reads, as readCall describes it, and
// answers it with answer.
func recordingStub(reads *[]readCall, answer func(rop *radosclient.ReadOp)) readStub {
	var mu sync.Mutex
	return func(_ context.Context, oid string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
		call := readCall{oid: oid}
		for _, step := range rop.Steps() {
			if st, ok := step.(*radosclient.ReadStep); ok {
				call.ofs, call.n = st.Offset, st.Length
			}
		}
		mu.Lock()
		*reads = append(*reads, call)
		mu.Unlock()
		answer(rop)
		return 1, nil
	}
}

// recordReads answers the head op as a head of headLen bytes with attrs and
// every data read with zeros, recording each op in reads.
func recordReads(reads *[]readCall, attrs map[string][]byte, headLen int) readStub {
	head := make([]byte, headLen)
	return recordingStub(reads, func(rop *radosclient.ReadOp) {
		if isStat(rop) {
			fillHead(rop, head, attrs)
			return
		}
		for _, step := range rop.Steps() {
			if st, ok := step.(*radosclient.ReadStep); ok {
				fillReadStep(st, make([]byte, st.Offset+st.Length))
			}
		}
	})
}

// recordReadsFrom answers every op as the head object holding head with
// attrs, recording each op in reads.
func recordReadsFrom(reads *[]readCall, head []byte, attrs map[string][]byte) readStub {
	return recordingStub(reads, func(rop *radosclient.ReadOp) { fillHead(rop, head, attrs) })
}

// fakeHeadOnly answers every op as a head-only object holding data, written
// under the idtag tag.
func fakeHeadOnly(data []byte, tag string) readStub {
	attrs := map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrIDTag: []byte(tag)}
	return func(_ context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
		return fillHead(rop, data, attrs), nil
	}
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
	leave context.CancelFunc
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
	m := meta.NewManifest()
	m.Obj = meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "large.bin"}}
	m.ObjSize, m.HeadSize, m.MaxHeadSize = n, 4<<20, 4<<20
	m.Prefix = largePrefix
	m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: 4 << 20, StripeMaxSize: 4 << 20}}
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

// These specs stand on a pool that answers every read itself.
var _ = Describe("ReadObject", func() {
	const (
		marker = readMarker
		prefix = largePrefix
	)
	var plain *op.BucketRecord
	largeManifestOfSize := func(n uint64) meta.Manifest { return largeManifestIn(plain, n) }

	BeforeEach(func() { plain = readBucket() })

	It("reads a head-only object larger than a request in pieces of rgw_get_obj_max_req_size", func(ctx SpecContext) {
		data := readPayload(9<<20, 2)
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		var reads []readCall
		pool.ReadStub = recordReadsFrom(&reads, data, map[string][]byte{meta.AttrETag: []byte("e")})
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "nine.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s2, st, 1, 9<<20-1)).To(Equal(data[1:]))
		Expect(reads[1:]).To(ConsistOf(
			readCall{marker + "_nine.bin", 1, 4 << 20},
			readCall{marker + "_nine.bin", 4<<20 + 1, 4 << 20},
			readCall{marker + "_nine.bin", 8<<20 + 1, 1<<20 - 1},
		), "iterate_obj's loop without a manifest")
	})

	It("serves a prefetched head without a RADOS read, and an unprefetched one with a guarded read", func(ctx SpecContext) {
		data := readPayload(3<<20, 2)
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		pool.ReadStub = fakeHeadOnly(data, "tag\x00")
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s2, st, 0, 3<<20)).To(Equal(data))
		Expect(pool.ReadCallCount()).To(Equal(1), "the prefetch op was the only RADOS op")

		st, err = s2.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s2, st, 10, 100)).To(Equal(data[10:110]))
		_, oid, rop, _ := pool.ReadArgsForCall(pool.ReadCallCount() - 1)
		Expect(oid).To(Equal(marker + "_k"))
		steps := rop.Steps()
		Expect(steps).To(HaveLen(2))
		Expect(steps[0]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrIDTag, Op: radosclient.CmpEQ, Value: []byte("tag\x00")}),
			"append_atomic_test on a head read")
		Expect(steps[1]).To(And(BeAssignableToTypeOf(&radosclient.ReadStep{}), HaveField("Offset", BeEquivalentTo(10)), HaveField("Length", BeEquivalentTo(100))))
	})

	It("reads a prefetched part past the prefetch with one guarded read for the rest", func(ctx SpecContext) {
		data := readPayload(5<<20, 3)
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		pool.ReadStub = fakeHeadOnly(data, "tag\x00")
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Head).To(HaveLen(4 << 20))
		Expect(readFrom(ctx, s2, st, 3<<20, 2<<20)).To(Equal(data[3<<20:]))
		Expect(pool.ReadCallCount()).To(Equal(2))
		_, _, rop, _ := pool.ReadArgsForCall(1)
		steps := rop.Steps()
		Expect(stepTypes(steps)).To(Equal([]string{"*radosclient.CmpXattrStep", "*radosclient.ReadStep"}))
		Expect(steps[1]).To(And(HaveField("Offset", BeEquivalentTo(4<<20)), HaveField("Length", BeEquivalentTo(1<<20))),
			"get_obj_iterate_cb serves the prefetched part and reads from where it ends")
	})

	It("serves a head of exactly rgw_max_chunk_size from the prefetch alone", func(ctx SpecContext) {
		data := readPayload(4<<20, 4)
		m := largeManifestOfSize(4 << 20)
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		pool.ReadStub = func(_ context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			return fillHead(rop, data, largeAttrs(m)), nil
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s2, st, 0, 4<<20)).To(Equal(data))
		Expect(pool.ReadCallCount()).To(Equal(1))
	})

	It("issues iterate_obj's pieces: per stripe, at most rgw_get_obj_max_req_size, with location_ofs", func(ctx SpecContext) {
		// An explicit manifest: head 1 MiB, then a 6 MiB piece stored at loc_ofs 512 in one shadow object.
		m := meta.NewManifest()
		m.ExplicitObjs = true
		m.Obj = meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "x"}}
		shadow := meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "sh", NS: meta.NSShadow}}
		m.ObjSize, m.HeadSize, m.MaxHeadSize = 7<<20, 1<<20, 1<<20
		m.Objs = map[uint64]meta.ManifestPart{0: {Loc: m.Obj, Size: 1 << 20}, 1 << 20: {Loc: shadow, LocOfs: 512, Size: 6 << 20}}
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		var reads []readCall
		pool.ReadStub = recordReads(&reads, largeAttrs(m), 1<<20)
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "x"})
		Expect(err).NotTo(HaveOccurred())
		Expect(s2.ReadObject(ctx, st, op.ByteRange{Offset: 1<<20 - 10, Length: 6<<20 + 10}, io.Discard)).To(Succeed())
		Expect(reads[0]).To(Equal(readCall{oid: marker + "_x"}), "the stat")
		Expect(reads[1:]).To(ConsistOf(
			readCall{marker + "_x", 1<<20 - 10, 10},
			readCall{marker + "__shadow_sh", 512, 4 << 20},
			readCall{marker + "__shadow_sh", 512 + 4<<20, 2 << 20},
		))
	})

	It("reads a multipart object's range across a part boundary from the right stripes", func(ctx SpecContext) {
		m := decodeGolden("squid-multipart", plain.Info.Bucket)
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		var reads []readCall
		pool.ReadStub = recordReads(&reads, largeAttrs(m), 0)
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "multipart.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(s2.ReadObject(ctx, st, op.ByteRange{Offset: 13 << 20, Length: 5 << 20}, io.Discard)).To(Succeed())
		const p = "multipart.bin.2~vXcCS0UgSATwQOecOwRkZrWyEyux7jO"
		Expect(reads[1:]).To(ConsistOf(
			readCall{marker + "__shadow_" + p + ".2_1", 1 << 20, 3 << 20},
			readCall{marker + "__multipart_" + p + ".3", 0, 2 << 20},
		))
	})

	It("holds a piece's share of the window until it is written, so reads held behind a slow one start no more", func(ctx SpecContext) {
		// 28 MiB: a prefetched 4 MiB head and six 4 MiB tails under a 16 MiB
		// window. Tails 1-4 wait for the spec; 5 and 6 answer at once. Tails
		// 2-4 finish their reads before tail 1, and the bytes still come out
		// in offset order.
		var started, inflight, peak atomic.Int32
		stripe := func(n string) string { return marker + "__shadow_" + prefix + n }
		release := map[string]chan struct{}{}
		for _, n := range []string{"1", "2", "3", "4"} {
			release[stripe(n)] = make(chan struct{})
		}
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		m := largeManifestOfSize(28 << 20)
		data := readPayload(28<<20, 5)
		pool.ReadStub = func(_ context.Context, oid string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			if isStat(rop) {
				return fillHead(rop, data[:4<<20], largeAttrs(m)), nil
			}
			started.Add(1)
			n := inflight.Add(1)
			for {
				old := peak.Load()
				if n <= old || peak.CompareAndSwap(old, n) {
					break
				}
			}
			defer inflight.Add(-1)
			if ch, ok := release[oid]; ok {
				<-ch
			}
			return 1, fillRead(rop, data, oid, prefix, marker)
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		var out bytes.Buffer
		done := make(chan error, 1)
		go func() { done <- s2.ReadObject(ctx, st, op.ByteRange{Offset: 0, Length: 28 << 20}, &out) }()
		Eventually(started.Load).Should(BeEquivalentTo(4), "16 MiB window / 4 MiB pieces")
		for _, n := range []string{"2", "3", "4"} {
			close(release[stripe(n)])
		}
		Eventually(inflight.Load).Should(BeEquivalentTo(1), "tails 2-4 are read and wait to be written behind tail 1")
		Consistently(started.Load).Should(BeEquivalentTo(4),
			"no fifth read starts while tails 2-4 hold the window, where radosgw's throttle would start three more")
		close(release[stripe("1")])
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(Succeed()))
		Expect(out.Bytes()).To(Equal(data))
		Expect(started.Load()).To(BeEquivalentTo(6))
		Expect(peak.Load()).To(BeNumerically("<=", 4))
		Expect(s2.PooledBuffersForTest()).To(BeNumerically(">", 0), "buffers of reads that ended went back to the free list")
	})

	It("holds a piece's share of the window while the sink takes its bytes, so a slow client starts no more reads", func(ctx SpecContext) {
		// 28 MiB: a prefetched 4 MiB head and six 4 MiB tails under a 16 MiB
		// window. Every read answers at once; the sink takes the head, then
		// blocks on tail 1.
		var started atomic.Int32
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		m := largeManifestOfSize(28 << 20)
		data := readPayload(28<<20, 15)
		pool.ReadStub = func(_ context.Context, oid string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			if isStat(rop) {
				return fillHead(rop, data[:4<<20], largeAttrs(m)), nil
			}
			started.Add(1)
			return 1, fillRead(rop, data, oid, prefix, marker)
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		sink := &blockingSink{at: 2, writing: make(chan struct{}), resume: make(chan struct{})}
		done := make(chan error, 1)
		go func() { done <- s2.ReadObject(ctx, st, op.ByteRange{Length: 28 << 20}, sink) }()
		Eventually(sink.writing).Should(BeClosed(), "the sink took the head and is taking tail 1")
		Eventually(started.Load).Should(BeEquivalentTo(4), "tails 1-4 fill the window")
		Consistently(started.Load).Should(BeEquivalentTo(4),
			"no fifth read starts while tail 1 is being written: it holds its share, and tails 2-4, read, hold theirs")
		close(sink.resume)
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(Succeed()))
		Expect(sink.buf.Bytes()).To(Equal(data))
		Expect(started.Load()).To(BeEquivalentTo(6))
	})

	It("counts a pooled buffer against the window, not the bytes its piece asks for", func(ctx SpecContext) {
		// Stripes of 2 MiB+1 each take a pooled 4 MiB buffer: four fit the
		// 16 MiB window, where their lengths alone would let seven in.
		const stripeLen = 2<<20 + 1
		m := largeManifestOfSize(4<<20 + 8*stripeLen)
		m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: 4 << 20, StripeMaxSize: stripeLen}}
		var started atomic.Int32
		block := make(chan struct{})
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		pool.ReadStub = func(ctx context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			if isStat(rop) {
				return fillHead(rop, make([]byte, 4<<20), largeAttrs(m)), nil
			}
			started.Add(1)
			select {
			case <-block:
			case <-ctx.Done():
				return 0, ctx.Err()
			}
			for _, step := range rop.Steps() {
				if st, ok := step.(*radosclient.ReadStep); ok {
					fillReadStep(st, make([]byte, st.Offset+st.Length))
				}
			}
			return 1, nil
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		done := make(chan error, 1)
		go func() {
			done <- s2.ReadObject(ctx, st, op.ByteRange{Offset: 4 << 20, Length: 8 * stripeLen}, io.Discard)
		}()
		Eventually(started.Load).Should(BeEquivalentTo(4))
		Consistently(started.Load).Should(BeEquivalentTo(4), "four 4 MiB buffers fill the window")
		close(block)
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(Succeed()))
		Expect(started.Load()).To(BeEquivalentTo(8))
	})

	DescribeTable("stops on a sink that fails mid-stream: it cancels the reads in flight, drops their buffers and waits for them",
		func(ctx SpecContext, fail func(p []byte) (int, error), want error) {
			// 20 MiB: the prefetched head, then four tails, all four in flight
			// before tail 1 answers; the sink takes the head and fails on tail 1.
			var started, active, canceled atomic.Int32
			allStarted := make(chan struct{})
			pool := &radosclientfakes.FakePool{}
			pool.WithLocatorReturns(pool)
			m := largeManifestOfSize(20 << 20)
			data := readPayload(20<<20, 14)
			pool.ReadStub = func(ctx context.Context, oid string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
				if isStat(rop) {
					return fillHead(rop, data[:4<<20], largeAttrs(m)), nil
				}
				active.Add(1)
				defer active.Add(-1)
				if started.Add(1) == 4 {
					close(allStarted)
				}
				if oid == marker+"__shadow_"+prefix+"1" {
					<-allStarted
					return 1, fillRead(rop, data, oid, prefix, marker)
				}
				<-ctx.Done()
				canceled.Add(1)
				return 0, ctx.Err()
			}
			s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
			st, err := s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
			Expect(err).NotTo(HaveOccurred())
			sink := &failingSink{fail: fail}
			err = s2.ReadObject(ctx, st, op.ByteRange{Length: 20 << 20}, sink)
			Expect(err).To(MatchError(want))
			Expect(sink.writes).To(Equal(2), "the head, then tail 1")
			Expect(active.Load()).To(BeZero(), "every read had returned before ReadObject did")
			Expect(canceled.Load()).To(BeEquivalentTo(3), "the failure canceled tails 2-4")
			Expect(s2.PooledBuffersForTest()).To(BeEquivalentTo(1), "tail 1's buffer went back to the free list; the abandoned reads' did not")
			Expect(s2.LentBufBytesForTest()).To(BeEquivalentTo(4<<20),
				"the abandoned reads' buffers left the lent bytes; the prefetched head's, which the state owns, stays lent")
			st.ReleaseHead()
			Expect(s2.LentBufBytesForTest()).To(BeZero(), "and leaves them with the state's release")
		},
		Entry("an error", func([]byte) (int, error) { return 0, errSinkGone }, errSinkGone),
		Entry("a short write", func(p []byte) (int, error) { return len(p) / 2, nil }, io.ErrShortWrite),
	)

	It("returns from a GET whose client leaves as its head is written with nothing reading the head, so its release is safe", func(ctx SpecContext) {
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		m := largeManifestOfSize(20 << 20)
		data := readPayload(20<<20, 14)
		pool.ReadStub = func(ctx context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			if isStat(rop) {
				return fillHead(rop, data[:4<<20], largeAttrs(m)), nil
			}
			<-ctx.Done()
			return 0, ctx.Err()
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		reqCtx, leave := context.WithCancel(ctx)
		defer leave()
		st, err := s2.PrefetchObject(reqCtx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		held := st.Head
		sink := &leavingSink{leave: leave}
		err = s2.ReadObject(reqCtx, st, op.ByteRange{Length: 20 << 20}, sink)
		Expect(err).To(MatchError(context.Canceled))
		Expect(sink.wrote).To(Equal(4<<20), "the client left as the head was written")
		Expect(s2.LentBufBytesForTest()).To(BeEquivalentTo(4<<20), "the head's buffer is still the state's")
		Expect(s2.IdleBufsForTest(4 << 20)).To(BeZero())
		st.ReleaseHead()
		Expect(s2.LentBufBytesForTest()).To(BeZero())
		Expect(s2.IdleBufsForTest(4 << 20)).To(Equal(1))
		for i := range held {
			held[i] = 0xFF
		}
		next := s2.GetBufForTest(4 << 20)
		Expect(&(*next)[0]).To(BeIdenticalTo(&held[0]), "the next request is lent the head's buffer, which the race detector sees no reader of")
	})

	It("returns the context error and drops the buffers of abandoned reads", func(ctx SpecContext) {
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		m := largeManifestOfSize(20 << 20)
		block := make(chan struct{})
		pool.ReadStub = func(ctx context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			if isStat(rop) {
				return fillHead(rop, make([]byte, 4<<20), largeAttrs(m)), nil
			}
			select {
			case <-block:
				return 1, nil
			case <-ctx.Done():
				return 0, ctx.Err()
			}
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		rctx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- s2.ReadObject(rctx, st, op.ByteRange{Offset: 4 << 20, Length: 16 << 20}, io.Discard) }()
		Eventually(pool.ReadCallCount).Should(BeNumerically(">=", 2))
		cancel()
		Eventually(done).Should(Receive(MatchError(context.Canceled)))
		Expect(s2.PooledBuffersForTest()).To(BeZero(), "no buffer of an abandoned read went back to the free list")
		Expect(s2.LentBufBytesForTest()).To(BeZero(), "the abandoned reads' buffers left the lent bytes")
		close(block)
	})

	It("takes a stripe for the head only when it is the head's RADOS object, as iterate_obj compares raw objects", func(ctx SpecContext) {
		// An explicit manifest's pieces carry no placement rule, so radosgw
		// places even the piece that names the head by the zonegroup's
		// default placement. In a bucket of another storage class that is
		// another pool, where the piece is read, unguarded, though the
		// prefetch holds it.
		zone := testZone()
		zone.Params.PlacementPools["default-placement"].StorageClasses["COLD"] = meta.ZoneStorageClass{DataPool: new(meta.ParsePool("cold.data"))}
		cold := &op.BucketRecord{Info: meta.BucketInfo{Bucket: plain.Info.Bucket, PlacementRule: meta.ParsePlacementRule("default-placement/COLD")}}
		m := meta.NewManifest()
		m.ExplicitObjs = true
		m.Obj = meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "old.bin"}}
		m.ObjSize, m.HeadSize = 1024, 1024
		m.Objs = map[uint64]meta.ManifestPart{0: {Loc: m.Obj, Size: 1024}}
		data := readPayload(1024, 9)
		attrs := largeAttrs(m)
		attrs[meta.AttrIDTag] = []byte("tag\x00")
		pool := &radosclientfakes.FakePool{}
		pool.WithLocatorReturns(pool)
		pool.ReadStub = func(_ context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			return fillHead(rop, data, attrs), nil
		}
		cluster := fakeClusterWith(pool)
		s2 := driver.NewStoreForTest(cluster, zone, testReadConfig())

		st, err := s2.PrefetchObject(ctx, cold, meta.ObjKey{Name: "old.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Head).To(Equal(data))
		Expect(readFrom(ctx, s2, st, 0, 1024)).To(Equal(data))
		Expect(pool.ReadCallCount()).To(Equal(2), "the piece went to RADOS")
		_, oid, rop, _ := pool.ReadArgsForCall(1)
		Expect(oid).To(Equal(marker + "_old.bin"))
		Expect(stepTypes(rop.Steps())).To(Equal([]string{"*radosclient.ReadStep"}), "without the idtag guard")
		Expect(cluster.PoolCallCount()).To(Equal(2))
		_, name, _ := cluster.PoolArgsForCall(0)
		Expect(name).To(Equal("cold.data"), "the head")
		_, name, _ = cluster.PoolArgsForCall(1)
		Expect(name).To(Equal(testDataPool), "the piece")

		st, err = s2.PrefetchObject(ctx, plain, meta.ObjKey{Name: "old.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(readFrom(ctx, s2, st, 0, 1024)).To(Equal(data))
		Expect(pool.ReadCallCount()).To(Equal(3), "in the default placement the piece is the head, served from the prefetch")
	})

	Describe("a compressed object", func() {
		var (
			plain10 []byte
			comp    []byte
			ci      meta.CompressionInfo
		)
		BeforeEach(func() { plain10, comp, ci = compressedBlocks() })
		compAttrs := func(m meta.Manifest) map[string][]byte { return compressedAttrs(m, ci) }

		It("reads exactly the compressed range fixup_range selects", func(ctx SpecContext) {
			pool := &radosclientfakes.FakePool{}
			pool.WithLocatorReturns(pool)
			var reads []readCall
			m := largeManifestOfSize(uint64(len(comp)))
			Expect(len(comp)).To(BeNumerically("<", 4<<20), "everything is in the head")
			pool.ReadStub = recordReadsFrom(&reads, comp, compAttrs(m))
			s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
			st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
			Expect(err).NotTo(HaveOccurred())
			Expect(readFrom(ctx, s2, st, 5<<20, 1<<20)).To(Equal(plain10[5<<20 : 6<<20]))
			b := ci.Blocks[1]
			Expect(reads[1:]).To(Equal([]readCall{{marker + "_large.bin", b.NewOfs, b.Len}}))
		})
	})
})
