//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// openZone opens a Store over c serving the zone seedRookZone seeds for
// "ceph-objectstore", closed when the spec ends.
func openZone(ctx context.Context, c *site) *driver.Store {
	GinkgoHelper()
	s, err := openOn(ctx, c, map[string]string{"rgw_zone": "ceph-objectstore"}, driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	return s
}

var _ = Describe("ReadObject", cephtest.CheckCluster, func() {
	const (
		dataPool = testDataPool
		marker   = readMarker
		prefix   = largePrefix
	)
	var (
		c     *site
		ids   rookZone
		s     *driver.Store
		plain *op.BucketRecord
	)
	put := func(oid string, data []byte, attrs map[string][]byte) {
		c.store(dataPool, "", oid, &stored{Data: data, Xattrs: attrs})
	}
	// largeManifestOfSize is large.bin's layout for an object of n bytes:
	// a 4 MiB head, then 4 MiB stripes.
	largeManifestOfSize := func(n uint64) meta.Manifest { return largeManifestIn(plain, n) }
	// largeManifest is large.bin's: 10 MiB.
	largeManifest := func() meta.Manifest { return largeManifestOfSize(10 << 20) }
	seedLarge := func(data []byte, tag string) {
		attrs := map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrManifest: encode(largeManifest())}
		if tag != "" {
			attrs[meta.AttrIDTag] = []byte(tag)
		}
		put(marker+"_large.bin", data[:4<<20], attrs)
		put(marker+"__shadow_"+prefix+"1", data[4<<20:8<<20], nil)
		put(marker+"__shadow_"+prefix+"2", data[8<<20:], nil)
	}
	read := func(ctx context.Context, st *op.ObjectState, ofs, n uint64) ([]byte, error) {
		return readFrom(ctx, s, st, ofs, n)
	}

	BeforeEach(func(ctx SpecContext) {
		c = newSite(ctx)
		ids = seedRookZone(c, "ceph-objectstore", true)
		s = openZone(ctx, c)
		plain = readBucket()
	})

	It("reads a head-only object whole and by range", func(ctx SpecContext) {
		data := readPayload(1024, 1)
		put(marker+"_small.bin", data, map[string][]byte{meta.AttrETag: []byte("e")})
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "small.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(read(ctx, st, 0, 1024)).To(Equal(data))
		Expect(read(ctx, st, 100, 50)).To(Equal(data[100:150]))
		Expect(read(ctx, st, 0, 0)).To(BeEmpty())
	})

	It("reads a tailed object whole from the prefetch plus the tails, in order", func(ctx SpecContext) {
		data := readPayload(10<<20, 3)
		seedLarge(data, "tag\x00")
		st, err := s.PrefetchObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Size).To(BeEquivalentTo(10 << 20))
		Expect(read(ctx, st, 0, 10<<20)).To(Equal(data))
		Expect(c.Reads(dataPool, "", marker+"_large.bin")).To(Equal(1), "the head came from the prefetch")
	})

	DescribeTable("reads ranges across the head/tail boundary and inside tails",
		func(ctx SpecContext, ofs, n uint64) {
			data := readPayload(10<<20, 4)
			seedLarge(data, "")
			st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
			Expect(err).NotTo(HaveOccurred())
			Expect(read(ctx, st, ofs, n)).To(Equal(data[ofs : ofs+n]))
		},
		Entry("the last head byte and the first tail byte", uint64(4<<20-1), uint64(2)),
		Entry("inside the first tail", uint64(5<<20), uint64(1<<20)),
		Entry("the last byte", uint64(10<<20-1), uint64(1)),
		Entry("head through both tails", uint64(4<<20-3), uint64(6<<20+3)),
		Entry("whole object without a prefetch", uint64(0), uint64(10<<20)),
	)

	It("stops at the first failed tail, drains the rest, and maps the error", func(ctx SpecContext) {
		data := readPayload(10<<20, 6)
		seedLarge(data, "")
		c.Remove(dataPool, "", marker+"__shadow_"+prefix+"2") // ENOENT on the third stripe
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		out, err := read(ctx, st, 0, 10<<20)
		Expect(err).To(MatchError(op.ErrNoSuchKey))
		Expect(out).To(Equal(data[:8<<20]), "the first two stripes were written, nothing after")
	})

	It("writes a stripe shorter than its manifest says, then fails with InternalError", func(ctx SpecContext) {
		data := readPayload(10<<20, 6)
		seedLarge(data, "")
		put(marker+"__shadow_"+prefix+"2", data[8<<20:9<<20], nil)
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		out, err := read(ctx, st, 0, 10<<20)
		Expect(err).To(MatchError(op.ErrInternalError))
		Expect(err).To(MatchError(io.ErrUnexpectedEOF))
		Expect(out).To(Equal(data[:9<<20]), "get_obj_data::flush hands on the short read and stops there")
	})

	It("answers ConcurrentModification when the head's idtag changed under it", func(ctx SpecContext) {
		data := readPayload(2<<20, 7)
		put(marker+"_k", data, map[string][]byte{meta.AttrETag: []byte("e"), meta.AttrIDTag: []byte("old\x00")})
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		c.Edit(dataPool, "", marker+"_k", func(o *cephstate.Object) { o.Xattrs[meta.AttrIDTag] = []byte("new\x00") })
		_, err = read(ctx, st, 0, 2<<20)
		Expect(err).To(MatchError(op.ErrConcurrentModification))
	})

	It("fails a read that needs a data pool that does not exist, naming the pool", func(ctx SpecContext) {
		// radosgw creates the pool there (rgw_get_rados_ref opens it with
		// create set) and then finds no stripe in it, which is NoSuchKey.
		editRoot(c, meta.ZoneInfoOID(ids.zoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			z.PlacementPools["default-placement"].StorageClasses["COLD"] = meta.ZoneStorageClass{DataPool: new(cephsite.NoPool)}
		})
		s2 := openZone(ctx, c)
		data := readPayload(10<<20, 8)
		m := largeManifest()
		m.TailPlacement.PlacementRule = meta.ParsePlacementRule("default-placement/COLD")
		put(marker+"_large.bin", data[:4<<20], largeAttrs(m))
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		out, err := readFrom(ctx, s2, st, 0, 10<<20)
		Expect(err).To(MatchError(op.ErrNoSuchKey))
		Expect(err).To(MatchError(ContainSubstring(cephsite.NoPool.Name)))
		Expect(out).To(Equal(data[:4<<20]))
	})

	It("refuses a manifest whose walk stops moving with UnknownError, where radosgw's never ends", func(ctx SpecContext) {
		data := readPayload(10<<20, 10)
		m := largeManifest()
		m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: 4 << 20, StripeMaxSize: 0}}
		put(marker+"_large.bin", data[:4<<20], largeAttrs(m))
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		out, err := read(ctx, st, 0, 10<<20)
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(err).To(MatchError(denc.ErrMalformed))
		Expect(out).To(Equal(data[:4<<20]))
	})

	It("refuses a manifest that ends before the range, with UnknownError", func(ctx SpecContext) {
		// An explicit manifest whose only piece is the 1 KiB head of a
		// 2 KiB object.
		m := meta.NewManifest()
		m.ExplicitObjs = true
		m.Obj = meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "short.bin"}}
		m.ObjSize = 2048
		m.Objs = map[uint64]meta.ManifestPart{0: {Loc: m.Obj, Size: 1024}}
		data := readPayload(1024, 11)
		put(marker+"_short.bin", data, largeAttrs(m))
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "short.bin"})
		Expect(err).NotTo(HaveOccurred())
		out, err := read(ctx, st, 0, 2048)
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(out).To(Equal(data))
	})

	It("refuses before reading a range whose stripes pass meta.MaxWalkStripes", func(ctx SpecContext) {
		m := largeManifestOfSize(4<<20 + meta.MaxWalkStripes + 1)
		m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: 4 << 20, StripeMaxSize: 1}}
		put(marker+"_large.bin", readPayload(4<<20, 12), largeAttrs(m))
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
		Expect(err).NotTo(HaveOccurred())
		out, err := read(ctx, st, 0, st.Size)
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(err).To(MatchError(meta.ErrTooManyStripes))
		Expect(out).To(BeEmpty())
		Expect(c.Reads(dataPool, "", marker+"_large.bin")).To(Equal(1), "the stat alone")
	})

	It("refuses a range past the object with InternalError", func(ctx SpecContext) {
		put(marker+"_small.bin", readPayload(10, 13), nil)
		st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "small.bin"})
		Expect(err).NotTo(HaveOccurred())
		_, err = read(ctx, st, 5, 6)
		Expect(err).To(MatchError(op.ErrInternalError))
	})

	Describe("a compressed object", func() {
		// 10 MiB plaintext, snappy per 4 MiB block (RGWPutObj_Compress), the compressed bytes laid out as
		// a head of half of them plus one tail, so the second block straddles the head/tail boundary.
		var (
			plain10 []byte
			comp    []byte
			ci      meta.CompressionInfo
		)
		BeforeEach(func() {
			plain10, comp, ci = compressedBlocks()
		})
		compAttrs := func(m meta.Manifest) map[string][]byte { return compressedAttrs(m, ci) }
		seedCompressed := func(ctx context.Context, headLen int) *op.ObjectState {
			GinkgoHelper()
			m := largeManifestOfSize(uint64(len(comp)))
			m.HeadSize, m.MaxHeadSize = uint64(headLen), uint64(headLen)
			m.Rules = map[uint64]meta.ManifestRule{0: {StartOfs: uint64(headLen), StripeMaxSize: 4 << 20}}
			put(marker+"_large.bin", comp[:headLen], compAttrs(m))
			for i, ofs := 1, headLen; ofs < len(comp); i, ofs = i+1, ofs+4<<20 {
				put(marker+"__shadow_"+prefix+strconv.Itoa(i), comp[ofs:min(ofs+4<<20, len(comp))], nil)
			}
			st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "large.bin"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Compression).NotTo(BeNil())
			Expect(ci.Blocks[1].NewOfs).To(BeNumerically("<", headLen), "the second block starts in the head")
			Expect(ci.Blocks[1].NewOfs+ci.Blocks[1].Len).To(BeNumerically(">", headLen), "and ends in the tail")
			return st
		}

		It("decodes the whole object", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			Expect(read(ctx, st, 0, 10<<20)).To(Equal(plain10))
		})

		DescribeTable("decodes a range, reading only the blocks it needs",
			func(ctx SpecContext, ofs, n uint64) {
				st := seedCompressed(ctx, len(comp)/2)
				got, err := read(ctx, st, ofs, n)
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(plain10[ofs : ofs+n]))
			},
			Entry("inside the first block", uint64(10), uint64(100)),
			Entry("across two blocks", uint64(4<<20-5), uint64(10)),
			Entry("the last bytes", uint64(10<<20-7), uint64(7)),
			Entry("all of the second block exactly", uint64(4<<20), uint64(4<<20)),
		)

		It("decodes a range that starts in a later part of a compressed multipart object", func(ctx SpecContext) {
			// Each 4 MiB of plaintext is a part, compressed as one block and
			// stored as the part's one stripe; parts of different sizes take
			// a rule each, as RGWObjManifest::append lays them out.
			const mp = "mp.bin.2~abc"
			m := meta.NewManifest()
			m.Obj = meta.Obj{Bucket: plain.Info.Bucket, Key: meta.ObjKey{Name: "mp.bin"}}
			m.Prefix = mp
			m.TailPlacement = meta.BucketPlacement{Bucket: plain.Info.Bucket, PlacementRule: plain.Info.PlacementRule}
			m.Rules = map[uint64]meta.ManifestRule{}
			for i, b := range ci.Blocks {
				m.Rules[b.NewOfs] = meta.ManifestRule{StartPartNum: uint32(i + 1), StartOfs: b.NewOfs, PartSize: b.Len, StripeMaxSize: 4 << 20}
				put(marker+"__multipart_"+mp+"."+strconv.Itoa(i+1), comp[b.NewOfs:b.NewOfs+b.Len], nil)
			}
			m.ObjSize = uint64(len(comp))
			put(marker+"_mp.bin", nil, compAttrs(m))
			st, err := s.StatObject(ctx, plain, meta.ObjKey{Name: "mp.bin"})
			Expect(err).NotTo(HaveOccurred())
			Expect(read(ctx, st, 5<<20, 4<<20)).To(Equal(plain10[5<<20 : 9<<20]))
			Expect(c.Reads(dataPool, "", marker+"__multipart_"+mp+".1")).To(BeZero(), "the first part holds no block of the range")
			Expect(c.Reads(dataPool, "", marker+"_mp.bin")).To(Equal(1), "the stat alone: a multipart head holds no data")
		})

		It("answers a block its codec refuses as radosgw does with that codec's DecodeError, after the blocks before it", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			// Past its length header, block 1's head bytes become copies from
			// offsets past what it has decoded, which RawUncompress refuses.
			c.Edit(dataPool, "", marker+"_large.bin", func(obj *cephstate.Object) {
				for i := ci.Blocks[1].NewOfs + 4; i < uint64(len(obj.Data)); i++ {
					obj.Data[i] = 0xff
				}
			})
			out, err := read(ctx, st, 0, 10<<20)
			de, ok := errors.AsType[*compression.DecodeError](err)
			Expect(ok).To(BeTrue(), "a DecodeError: %v", err)
			Expect(de.Ret).To(Equal(-2), "radosgw's 404 NoSuchKey before the body")
			Expect(err).NotTo(MatchError(op.ErrUnknown), "the handler renders it")
			Expect(out).To(Equal(plain10[:4<<20]))
		})

		It("answers a block that decodes to other than its block map's length with UnknownError", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			st.Compression.Blocks[2].OldOfs--
			out, err := read(ctx, st, 0, 10<<20)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err).To(MatchError(compression.ErrCorrupt))
			Expect(errors.As(err, new(*compression.DecodeError))).To(BeFalse(), "radosgw's decompress does not refuse it")
			Expect(out).To(Equal(plain10[:4<<20]))
		})

		DescribeTable("refuses blocks whose new_ofs go backward with UnknownError before reading them",
			func(ctx SpecContext, newOfs func() uint64) {
				st := seedCompressed(ctx, len(comp)/2)
				st.Compression.Blocks[2].NewOfs = newOfs()
				out, err := read(ctx, st, 5<<20, 4<<20)
				Expect(err).To(MatchError(op.ErrUnknown))
				Expect(err).To(MatchError(compression.ErrCorrupt))
				Expect(out).To(BeEmpty())
				Expect(c.Reads(dataPool, "", marker+"_large.bin")).To(Equal(1), "the stat alone")
			},
			Entry("to the start", func() uint64 { return 0 }),
			Entry("to end one byte before they start", func() uint64 { return ci.Blocks[1].NewOfs - ci.Blocks[2].Len }),
		)

		It("refuses a codec it does not know with UnknownError, radosgw's -EIO", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			st.Compression.Type = "brotli"
			out, err := read(ctx, st, 0, 10<<20)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err).To(MatchError(compression.ErrUnknownCodec))
			Expect(out).To(BeEmpty())
		})

		It("refuses a block map that reaches past the stored bytes with UnknownError", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			st.Compression.Blocks[2].Len++
			_, err := read(ctx, st, 9<<20, 1)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err).To(MatchError(compression.ErrCorrupt))
		})

		It("refuses a range past orig_size with InternalError", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			_, err := read(ctx, st, 10<<20-1, 2)
			Expect(err).To(MatchError(op.ErrInternalError))
		})

		It("serves a compressed object of type none undecoded, as radosgw does", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			st.Compression.Type = compression.None
			Expect(read(ctx, st, 0, uint64(len(comp)))).To(Equal(comp))
		})

		It("hands a raw reader the stored bytes, undecoded, across the head and the tail", func(ctx SpecContext) {
			st := seedCompressed(ctx, len(comp)/2)
			var out bytes.Buffer
			Expect(s.ReadStoredForTest(ctx, st, 0, st.Size, &out)).To(Succeed())
			Expect(out.Bytes()).To(Equal(comp), "Read::read returns what the stripes hold (rgw_rados.cc:7224-7343)")
			out.Reset()
			Expect(s.ReadStoredForTest(ctx, st, 0, 0, &out)).To(Succeed())
			Expect(out.Len()).To(BeZero())
		})
	})
})
