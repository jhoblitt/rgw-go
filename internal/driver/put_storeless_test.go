package driver_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"io"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// The PUT fixture: the zone seedRookZone seeds for "ceph-objectstore", whose
// default-placement keeps data inline and has a COLD class in coldPool, with
// its gc pool in the log pool's gc namespace and the short id 12345, and the
// bucket "plain" with eleven index shards.
const (
	putBucketID  = "zone-ceph-objectstore.4156.1"
	putZoneID    = "zone-ceph-objectstore"
	coldPool     = "cold.data"
	gcPoolName   = "ceph-objectstore.rgw.log"
	gcNS         = "gc"
	putPrefix    = "AkTbQPoXT3s8QcthZt-DpS5NPRLqS5u"
	secondPrefix = "SECONDSECONDSECONDSECONDSECOND1"
)

// alice is the fixture bucket's owner.
var alice = meta.UserOwner(meta.UserID{ID: "alice"})

// seedGCShards creates gc.0 to gc.<n-1> in the gc pool at cls version 1, as
// RGWGC::initialize leaves a shard that has moved to the rgw_gc queue.
func seedGCShards(c cluster, n int) {
	for i := range n {
		storeOn(c, gcPoolName, gcNS, fmt.Sprintf("gc.%d", i), nil, withVersion(nil, meta.ObjVersion{Ver: 1}))
	}
}

// newPutCluster is the cluster of the PUT fixture, with the classes a PUT
// calls and the user alice, whose quotas a PUT's quota check loads.
func newPutCluster() *fakerados.Cluster {
	c := newIndexCluster()
	c.RegisterClass("rgw_gc", fakerados.GCQueueClass(), fakerados.GCQueueWriteMethods...)
	c.RegisterClass("refcount", fakerados.RefcountClass(), fakerados.RefcountWriteMethods...)
	seedGCShards(c, 32)
	stagePut(c)
	return c
}

// stagePut makes the zone seedRookZone stored the PUT fixture's: a GC pool,
// inline data, a COLD class and the zone's short id, and the user alice.
func stagePut(c cluster) {
	editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
		z.GCPool = meta.Pool{Name: gcPoolName, NS: gcNS}
		pi := z.PlacementPools["default-placement"]
		pi.InlineData = true
		pi.StorageClasses["COLD"] = meta.ZoneStorageClass{DataPool: new(meta.ParsePool(coldPool))}
		z.PlacementPools["default-placement"] = pi
	})
	editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
		p.PeriodMap.ShortZoneIDs = map[string]uint32{putZoneID: 12345}
	})
	owner := meta.NewUserInfo()
	owner.UserID, owner.DisplayName = meta.UserID{ID: "alice"}, "Alice"
	seedUser(c, owner, nil, meta.ObjVersion{Ver: 1, Tag: "alice"})
}

// openPutStore opens a Store over c at rel with the options kv, its clock at
// now and its random strings fixedRand(putPrefix).
func openPutStore(ctx context.Context, c cluster, rel denc.Release, kv map[string]string, now time.Time) *driver.Store {
	GinkgoHelper()
	s, err := openOn(ctx, c, kv, driver.Options{Release: &rel})
	Expect(err).NotTo(HaveOccurred())
	driver.SetClock(s, func() time.Time { return now })
	s.SetRandForTest(fixedRand(putPrefix))
	return s
}

// fixedRand returns s, cut to n characters, for every call.
func fixedRand(s string) func(int) string {
	return func(n int) string { return s[:min(n, len(s))] }
}

func md5hex[T string | []byte](b T) string {
	sum := md5.Sum([]byte(b))
	return hex.EncodeToString(sum[:])
}

// names lists the names the SetXattr steps among steps set.
func names(steps []radosclient.Step) []string {
	var out []string
	for _, st := range steps {
		if x, ok := st.(*radosclient.SetXattrStep); ok {
			out = append(out, x.Name)
		}
	}
	return out
}

// settle waits for every bucket index completion s submitted.
func settle(s *driver.Store) {
	GinkgoHelper()
	Eventually(s.PendingCompletionsForTest).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeZero())
}

// poolObjects lists a namespace's objects.
func poolObjects(ctx context.Context, c cluster, pool, ns string) []string {
	GinkgoHelper()
	p, err := c.Pool(ctx, pool, ns)
	Expect(err).NotTo(HaveOccurred())
	var oids []string
	Expect(p.ListObjects(ctx, func(oid, _ string) error {
		oids = append(oids, oid)
		return nil
	})).To(Succeed())
	return oids
}

// tailOID is the RADOS name of tail stripe n of a PUT under prefix.
func tailOID(prefix string, n int) string {
	return fmt.Sprintf("%s__shadow_.%s_%d", putBucketID, prefix, n)
}

// compClass is the PUT fixture's storage class whose compression type is typ.
func compClass(typ string) string { return "COMP_" + strings.ToUpper(typ) }

// withCompressionClasses gives the fixture zone's default-placement a class
// for each of types, named by compClass, its data in the STANDARD pool.
func withCompressionClasses(c cluster, types ...string) {
	editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
		pi := z.PlacementPools["default-placement"]
		for _, t := range types {
			pi.StorageClasses[compClass(t)] = meta.ZoneStorageClass{DataPool: new(meta.ParsePool(testDataPool)), CompressionType: new(t)}
		}
		z.PlacementPools["default-placement"] = pi
	})
}

// hexNoise is n seeded random hex digits, half the entropy of random bytes:
// every codec stores 10 MiB of it in more than one 4 MiB head.
func hexNoise(n int) []byte {
	r := rand.New(rand.NewPCG(3, 4))
	const digits = "0123456789abcdef"
	out := make([]byte, n)
	for i := range out {
		out[i] = digits[r.IntN(len(digits))]
	}
	return out
}

// readBack is n bytes at ofs of st, read through ReadObject.
func readBack(ctx context.Context, s *driver.Store, st *op.ObjectState, ofs, n uint64) []byte {
	GinkgoHelper()
	var buf bytes.Buffer
	Expect(s.ReadObject(ctx, st, op.ByteRange{Offset: ofs, Length: n}, &buf)).To(Succeed())
	return buf.Bytes()
}

// check9 is the check string of the CRC catalog, whose CRC32 is 0xCBF43926,
// CRC32C 0xE3069283 and CRC-64/NVME 0xAE8B14860A799888.
var check9 = []byte("123456789")

func be32(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }

func be64(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// check9Digests is each writable type's digest of check9, as a record stores
// it: a CRC big-endian, computed without rgw-go's cksum package.
func check9Digests() map[cksum.Type][]byte {
	s1, s256, s512 := sha1.Sum(check9), sha256.Sum256(check9), sha512.Sum512(check9)
	return map[cksum.Type][]byte{
		cksum.CRC32: be32(0xcbf43926), cksum.CRC32C: be32(0xe3069283), cksum.CRC64NVME: be64(0xae8b14860a799888),
		cksum.SHA1: s1[:], cksum.SHA256: s256[:], cksum.SHA512: s512[:],
	}
}

// cksumRecord hand-builds the user.rgw.cksum Cksum::encode writes:
// ENCODE_START(2, 1)'s struct_v, compat and u32 length, then the u16 type,
// the u16 digest size, the digest and the u16 flags.
func cksumRecord(t cksum.Type, digest []byte, flags uint16) []byte {
	body := binary.LittleEndian.AppendUint16(nil, uint16(t))
	body = binary.LittleEndian.AppendUint16(body, uint16(len(digest))) //nolint:gosec // a digest is at most 64 bytes
	body = binary.LittleEndian.AppendUint16(append(body, digest...), flags)
	return slices.Concat([]byte{2, 1}, binary.LittleEndian.AppendUint32(nil, uint32(len(body))), body) //nolint:gosec // as above
}

// suppliedArmor is a ChecksumRequest's Expected that supplies digest's armor,
// counting its calls into asked.
func suppliedArmor(digest []byte, asked *int) func() (string, bool) {
	return func() (string, bool) {
		*asked++
		return base64.StdEncoding.EncodeToString(digest), true
	}
}

// expectReadableChecksums asserts that every user.rgw.cksum a write op set on
// an object of the data pool, and every checksum a part record sent to the
// extra pool's meta objects carries, is a record a v20.2.4 radosgw reads:
// one cksum.DecodeCksum takes, of a type of at most 8, its index into
// radosgw's table. It reads the ops, not the objects: the PUT fixture's fake
// cluster is a Squid one, whose mp_upload_part_info_update stores the record
// as a Squid OSD re-encodes it, without the checksum.
func expectReadableChecksums(c cluster) {
	GinkgoHelper()
	check := func(where string, b []byte) {
		d := denc.NewDecoder(b)
		got := cksum.DecodeCksum(d)
		Expect(d.Err()).NotTo(HaveOccurred(), where)
		Expect(got.Type).To(BeNumerically("<=", cksum.CRC64NVME), where)
	}
	for _, pool := range []string{testDataPool, extraPoolName} {
		for _, oid := range slices.Compact(slices.Sorted(slices.Values(c.WriteOrder(pool, "")))) {
			for _, w := range writesOn(c, pool, "", oid) {
				for _, st := range w.Steps() {
					switch st := st.(type) {
					case *radosclient.SetXattrStep:
						if st.Name == meta.AttrCksum {
							check(oid, st.Value)
						}
					case *radosclient.ExecStep:
						if st.Method != "mp_upload_part_info_update" {
							continue
						}
						upd := rgwcls.DecodeMPUploadPartInfoUpdateOp(denc.NewDecoder(st.In))
						d := denc.NewDecoder(upd.Info)
						info := meta.DecodeUploadPartInfo(d)
						Expect(d.Err()).NotTo(HaveOccurred(), "%s %s", oid, upd.PartKey)
						if info.Cksum != nil {
							Expect(info.Cksum[0]).To(Equal(byte(1)), "%s %s: the optional's presence byte", oid, upd.PartKey)
							check(oid+" "+upd.PartKey, info.Cksum[1:])
						}
					}
				}
			}
		}
	}
}

// errAfter yields data, then err with the read that returns its last bytes.
type errAfter struct {
	data []byte
	err  error
}

func (e *errAfter) Read(p []byte) (int, error) {
	n := copy(p, e.data)
	e.data = e.data[n:]
	if len(e.data) == 0 {
		return n, e.err
	}
	return n, nil
}

// piecesReader yields each of pieces in reads of its own, then err, counting
// the bytes it has handed out.
type piecesReader struct {
	pieces [][]byte
	err    error
	read   int
}

func (r *piecesReader) Read(p []byte) (int, error) {
	if len(r.pieces) == 0 {
		return 0, r.err
	}
	n := copy(p, r.pieces[0])
	r.pieces[0] = r.pieces[0][n:]
	if len(r.pieces[0]) == 0 {
		r.pieces = r.pieces[1:]
	}
	r.read += n
	return n, nil
}

var _ = Describe("the plaintext stage", func() {
	It("hands every byte of the body to each sink and counts them", func() {
		body := mibPattern(3)
		h, buf := md5.New(), &bytes.Buffer{}
		r, n := driver.PlaintextForTest(bytes.NewReader(body), uint64(len(body)), 1<<20, h, buf)
		got, err := io.ReadAll(r)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(Equal(body))
		Expect(buf.Bytes()).To(Equal(body))
		sum := md5.Sum(body)
		Expect(h.Sum(nil)).To(Equal(sum[:]))
		Expect(n()).To(BeEquivalentTo(len(body)), "a body of exactly rgw_max_put_size passes")
	})
	It("refuses with EntityTooLarge at the end of the chunk that carries the body past its limit", func() {
		r, n := driver.PlaintextForTest(bytes.NewReader([]byte("0123456789")), 6, 4)
		p := make([]byte, 4)
		k, err := r.Read(p)
		Expect([]any{k, err}).To(Equal([]any{4, nil}))
		_, err = r.Read(p)
		Expect(err).To(MatchError(op.ErrEntityTooLarge), "get_data's ERR_TOO_LARGE, rgw_rest.cc:1101-1103 at v19.2.7 and v20.2.4")
		Expect(n()).To(BeEquivalentTo(8))
	})
	It("lets a body error inside that chunk win, as get_data returns recv_body's error before its size check", func() {
		r, _ := driver.PlaintextForTest(&piecesReader{pieces: [][]byte{[]byte("0123456")}, err: op.ErrBadDigest}, 6, 4)
		_, err := io.ReadAll(r)
		Expect(err).To(MatchError(op.ErrBadDigest), "rgw_rest.cc:1090-1093 at v19.2.7 and v20.2.4")
	})
	It("reads no further than that chunk's end, and refuses there, ahead of a later body error", func() {
		body := &piecesReader{pieces: [][]byte{[]byte("0123456"), []byte("78901")}, err: op.ErrBadDigest}
		r, _ := driver.PlaintextForTest(body, 6, 4)
		_, err := io.ReadAll(r)
		Expect(err).To(MatchError(op.ErrEntityTooLarge))
		Expect(body.read).To(Equal(8), "recv_body fills the chunk and reads no more")
	})
	It("refuses a body that ends inside that chunk", func() {
		r, _ := driver.PlaintextForTest(&piecesReader{pieces: [][]byte{[]byte("0123456")}, err: io.EOF}, 6, 4)
		_, err := io.ReadAll(r)
		Expect(err).To(MatchError(op.ErrEntityTooLarge))
	})
	It("refuses at once a read that runs past that chunk's end, whatever error comes with it", func() {
		r, _ := driver.PlaintextForTest(&errAfter{data: []byte("0123456789"), err: op.ErrBadDigest}, 6, 4)
		_, err := io.ReadAll(r)
		Expect(err).To(MatchError(op.ErrEntityTooLarge), "the chunk was whole before the error came")
	})
})

var _ = Describe("the CRC64NVME batch", func() {
	DescribeTable("is no larger than the body, and none where hash/crc64 runs a byte at a time anyway",
		func(t cksum.Type, size int64, written, want int) {
			got, err := driver.ChecksumBatchForTest(&op.ChecksumRequest{Type: t}, size, make([]byte, written))
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(Equal(want))
		},
		Entry("none for a 9-byte body", cksum.CRC64NVME, int64(9), 9, 0),
		Entry("none for a 2047-byte body, all of it below the 2048 bytes crc64's slicing needs", cksum.CRC64NVME, int64(2047), 2047, 0),
		Entry("a 2048-byte body's own length", cksum.CRC64NVME, int64(2048), 1, 2048),
		Entry("a 100 KiB body's own length", cksum.CRC64NVME, int64(100<<10), 1, 100<<10),
		Entry("128 KiB for a 1 MiB body", cksum.CRC64NVME, int64(1<<20), 1, 128<<10),
		Entry("128 KiB for a body of unknown length, once it is written", cksum.CRC64NVME, int64(-1), 1, 128<<10),
		Entry("none for a body of unknown length never written", cksum.CRC64NVME, int64(-1), 0, 0),
		Entry("none for a CRC32C body", cksum.CRC32C, int64(1<<20), 1, 0),
	)
})

// These specs need a pool of a given alignment, which only an erasure-coded
// pool has.
var _ = Describe("PutObject on a pool that aligns its writes", func() {
	var (
		c       *fakerados.Cluster
		s       *driver.Store
		rec     *op.BucketRecord
		key     meta.ObjKey
		attrs   map[string][]byte
		headOID string
	)
	BeforeEach(func(ctx SpecContext) {
		c = newPutCluster()
		withCompressionClasses(c, compression.Zstd)
		s = openPutStore(ctx, c, denc.Squid, nil, time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC))
		DeferCleanup(s.Close)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		key = meta.ObjKey{Name: "k"}
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
		headOID = putBucketID + "_k"
	})
	put := func(ctx context.Context, body []byte, class string) error {
		_, err := s.PutObject(ctx, rec, key, bytes.NewReader(body), op.PutParams{Attrs: attrs, StorageClass: class, Size: int64(len(body)), Tag: "t"})
		return err
	}

	It("refuses a PUT whose aligned chunk passes the put window before it writes anything", func(ctx SpecContext) {
		c.SetRequiredAlignment(testDataPool, 32<<20)
		Expect(put(ctx, []byte("small"), "")).To(MatchError(op.ErrUnknown), "BlockingAioThrottle's EDEADLK, which set_req_state_err answers with 500 UnknownError")
		Expect(poolObjects(ctx, c, testDataPool, "")).To(BeEmpty())
		Expect(c.Writes(rookIndexPool, "", indexShardOID(rec, "k"))).To(BeZero())
	})

	It("cuts its blocks by rgw_max_chunk_size, not by the chunk a pool's alignment makes", func(ctx SpecContext) {
		c.SetRequiredAlignment(testDataPool, 3<<20)
		Expect(put(ctx, hexNoise(10<<20), compClass(compression.Zstd))).To(Succeed())
		d := denc.NewDecoder(c.Object(testDataPool, "", headOID).Xattrs[meta.AttrCompression])
		ci := meta.DecodeCompressionInfo(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		Expect(ci.Blocks).To(HaveLen(3))
		Expect([]uint64{ci.Blocks[1].OldOfs, ci.Blocks[2].OldOfs}).To(Equal([]uint64{4 << 20, 8 << 20}), "get_data reads rgw_max_chunk_size, rgw_rest.cc:1076")
		Expect(c.Object(testDataPool, "", headOID).Data).To(HaveLen(3<<20), "the head chunk is the aligned one")
	})
})

// cappedReader yields r in reads of at most n bytes, as a request body yields
// what each TLS record or socket read carries.
type cappedReader struct {
	r io.Reader
	n int
}

func (p *cappedReader) Read(b []byte) (int, error) { return p.r.Read(b[:min(len(b), p.n)]) }

// BenchmarkPutObjectChecksum measures a 4 MiB PutObject on fakerados, a
// head-only object, without a checksum and with each CRC, its body read in
// pieces of 1 KiB, of a TLS record's 16 KiB and of 128 KiB. Run it alone:
// go test -tags=ceph_preview -run '^$' -bench PutObjectChecksum ./internal/driver/
func BenchmarkPutObjectChecksum(b *testing.B) {
	RegisterTestingT(b)
	b.Cleanup(driver.CaptureLog(io.Discard))
	ctx := b.Context()
	c := newPutCluster()
	s := openPutStore(ctx, c, denc.Tentacle, nil, time.Date(2026, 10, 20, 12, 0, 0, 0, time.UTC))
	b.Cleanup(func() { Expect(s.Close()).To(Succeed()) })
	rec := testBucket(putBucketID, 11)
	seedShards(c, rec)
	seedRecordInstance(c, rec)
	attrs := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	body := hexNoise(4 << 20)
	for _, piece := range []int{1 << 10, 16 << 10, 128 << 10} {
		for _, t := range []cksum.Type{cksum.None, cksum.CRC32C, cksum.CRC64NVME} {
			b.Run(fmt.Sprintf("%s/%dKiB", t.Info().Name, piece>>10), func(b *testing.B) {
				var req *op.ChecksumRequest
				if t != cksum.None {
					req = &op.ChecksumRequest{Type: t}
				}
				p := op.PutParams{Attrs: attrs, Size: int64(len(body)), Tag: "t", Checksum: req}
				b.SetBytes(int64(len(body)))
				b.ReportAllocs()
				for b.Loop() {
					// The cluster records every write op, the head's data
					// with it.
					c.ResetCounters()
					if _, err := s.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, &cappedReader{r: bytes.NewReader(body), n: piece}, p); err != nil {
						b.Fatal(err)
					}
				}
			})
		}
	}
}
