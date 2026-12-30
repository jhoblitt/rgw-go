//go:build integration

package op_test

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// coldRule places in COLD, a class of plain's placement that is not plain's own.
var coldRule = meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"}

// newClassReadSite is newObjectReadSite with a storage class COLD in a pool of
// its own, which compresses what it stores if compress is set.
func newClassReadSite(ctx context.Context, compress bool) *objectReadFixture {
	GinkgoHelper()
	return newObjectReadSiteOf(ctx, cephsite.Config{}, func(classes map[string]meta.ZoneStorageClass) {
		class := meta.ZoneStorageClass{DataPool: &meta.Pool{Name: "cold.data"}}
		if compress {
			class.CompressionType = new("zlib")
		}
		classes["COLD"] = class
	})
}

// coldHeadOf is where the head is of key of plain when COLD places it.
func (f *objectReadFixture) coldHeadOf(key meta.ObjKey) place {
	GinkgoHelper()
	rec := *f.rec
	rec.Info.PlacementRule = coldRule
	return placeOf(f.site().Head(&rec, key))
}

// split leaves the part head of COLD at key as a radosgw before v16.2.8 left
// one: its data there without attrs, and its attrs on an empty object in
// plain's own pool.
func (f *objectReadFixture) split(key meta.ObjKey) {
	GinkgoHelper()
	s, cold, own := f.site().Site, f.coldHeadOf(key), f.headOf(key)
	head := s.Object(cold.pool, cold.ns, cold.oid).Clone()
	Expect(head).NotTo(BeNil())
	s.Store(own.pool, own.ns, own.oid, &cephstate.Object{Xattrs: head.Xattrs, Mtime: head.Mtime})
	s.Edit(cold.pool, cold.ns, cold.oid, func(o *cephstate.Object) { clear(o.Xattrs) })
}

// partReads records the reads of the head of part n of st from here on. What it
// returns names their pools in order, and marks those that read data.
func (f *objectReadFixture) partReads(st *op.ObjectState, n int) func() []string {
	GinkgoHelper()
	key := partOf(st, n)
	cold, own := f.coldHeadOf(key), f.headOf(key)
	at := map[meta.Pool]string{
		f.site().Site.Place(cold.pool, cold.ns): "COLD", f.site().Site.Place(own.pool, own.ns): "own",
	}
	log := f.site().Site.Record(cephtap.Reads, cephtap.Object(own.oid))
	return func() []string {
		pools := []string{}
		for _, o := range log.Ops() {
			name := at[o.Pool]
			if cephtap.Has[*radosclient.ReadStep](o) {
				name += " data"
			}
			pools = append(pools, name)
		}
		return pools
	}
}

var _ = Describe("a read by partNumber", cephtest.CheckCluster, func() {
	var (
		f *objectReadFixture
		k meta.ObjKey
	)
	BeforeEach(func() { k = meta.ObjKey{Name: "k"} })
	// expectPart checks a GET and a HEAD of part n of key: the body, and the
	// status and the place want gives, nil for a 200.
	expectPart := func(ctx context.Context, key string, n int, body string, want *op.PartRange) {
		GinkgoHelper()
		status := http.StatusOK
		if want != nil {
			status = http.StatusPartialContent
		}
		for _, get := range []bool{true, false} {
			o, sink, err := f.get(ctx, key, func(o *op.GetObject) { o.PartNumber, o.GetData = &n, get })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Length).To(BeEquivalentTo(len(body)))
			Expect(o.PartRange).To(Equal(want), "part %d, GET %t", n, get)
			Expect(o.Status).To(Equal(status), "part %d, GET %t", n, get)
			if get {
				Expect(sink.body.String()).To(Equal(body), "part %d's bytes", n)
			}
		}
	}
	// expectParts is expectPart of each of the parts of k.
	expectParts := func(ctx context.Context, parts []string) {
		GinkgoHelper()
		total, ofs := uint64(len(strings.Join(parts, ""))), uint64(0)
		for i, body := range parts {
			expectPart(ctx, "k", i+1, body, &op.PartRange{Offset: ofs, ObjSize: total})
			ofs += uint64(len(body))
		}
	}
	// editInfo changes the compression info of k, not those of its parts.
	editInfo := func(change func(c *meta.CompressionInfo)) {
		GinkgoHelper()
		f.editHead(k, func(o *cephstate.Object) {
			d := denc.NewDecoder(o.Xattrs[meta.AttrCompression])
			c := meta.DecodeCompressionInfo(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			change(&c)
			o.Xattrs[meta.AttrCompression] = encoded(c)
		})
	}

	Describe("in the bucket's own storage class", func() {
		BeforeEach(func(ctx SpecContext) { f = newObjectReadSite(ctx) })

		It("answers 206 and where each part of an upload lies in the object", func(ctx SpecContext) {
			f.complete(ctx, k, threeParts())
			expectParts(ctx, threeParts())
		})
		It("answers 206 for the one part of an upload", func(ctx SpecContext) {
			f.complete(ctx, k, threeParts()[:1])
			expectParts(ctx, threeParts()[:1])
		})
		It("answers part 1 of an object not uploaded in parts as the whole of it, and an empty one with 200", func(ctx SpecContext) {
			expectPart(ctx, "small", 1, string(payload(1024)), &op.PartRange{ObjSize: 1024})
			f.put("empty", "")
			expectPart(ctx, "empty", 1, "", nil)
		})
		It("answers the whole of an object uploaded without a part 1 with 200, and its other parts with 206", func(ctx SpecContext) {
			parts := threeParts()
			f.complete(ctx, k, parts[1:], 2, 3)
			expectPart(ctx, "k", 1, parts[1]+parts[2], nil)
			expectPart(ctx, "k", 2, parts[1], &op.PartRange{ObjSize: 12 << 10})
			expectPart(ctx, "k", 3, parts[2], &op.PartRange{Offset: 8 << 10, ObjSize: 12 << 10})
		})
		It("answers a Range beside it with the range in the part, and one that is no range with 200", func(ctx SpecContext) {
			f.complete(ctx, k, threeParts())
			for _, c := range []struct {
				rng    string
				status int
				length uint64
			}{{"bytes=8-15", http.StatusPartialContent, 8}, {"lines=8-15", http.StatusOK, 8 << 10}} {
				o, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.PartNumber, o.Range = new(2), c.rng })
				Expect(err).NotTo(HaveOccurred())
				Expect(o.PartRange).To(BeNil(), c.rng)
				Expect(o.Status).To(Equal(c.status), c.rng)
				Expect(o.Length).To(Equal(c.length), c.rng)
				Expect(o.ObjSize).To(BeEquivalentTo(8<<10), "the part's own size")
			}
		})
		DescribeTable("refuses a number that names no part",
			func(ctx SpecContext, n int) {
				f.complete(ctx, k, threeParts())
				for _, key := range []string{"k", "small"} {
					_, _, err := f.get(ctx, key, func(o *op.GetObject) { o.PartNumber = &n })
					Expect(err).To(MatchError(op.ErrInvalidPart), key)
				}
			},
			Entry("0", 0), Entry("negative", -1), Entry("past the last", 4), Entry("int's largest", 1<<31-1), Entry("int's smallest", -1<<31),
		)
		It("answers an empty last part with 200 and the object's own attrs, reading the object's head alone", func(ctx SpecContext) {
			st := f.complete(ctx, k, append(threeParts()[:2], ""))
			f.setXattr(k, "user.rgw.x-amz-meta-of", []byte("the object"))
			f.setChecksum(k, &cksum.Cksum{Type: cksum.CRC32, Digest: []byte{1, 2, 3, 4}, Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagFullObject})
			reads := f.objectReads()
			for _, get := range []bool{true, false} {
				reads.Clear()
				o, sink, err := f.get(ctx, "k", func(o *op.GetObject) {
					o.PartNumber, o.GetData, o.ChecksumMode, o.IfMatch = new(3), get, "enabled", st.ETag
				})
				Expect(err).NotTo(HaveOccurred())
				Expect([]any{o.Status, o.Length, o.ObjSize, sink.body.Len()}).To(Equal([]any{http.StatusOK, uint64(0), uint64(0), 0}))
				Expect(o.PartRange).To(BeNil())
				Expect(*o.PartsCount).To(Equal(3), "on Squid too")
				Expect(o.State.ETag).To(Equal(st.ETag))
				Expect(o.State.Attrs).To(HaveKeyWithValue("user.rgw.x-amz-meta-of", []byte("the object")))
				Expect(o.Checksum).To(BeNil(), "the object's checksum is not the part's")
				Expect(f.readOf(reads)).To(HaveLen(1))
			}
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.PartNumber, o.Range = new(3), "bytes=0-0" })
			Expect(err).To(MatchError(op.ErrInvalidRange), "as an empty object")
			_, _, err = f.get(ctx, "k", func(o *op.GetObject) { o.PartNumber = new(4) })
			Expect(err).To(MatchError(op.ErrInvalidPart))
		})
		It("fails where the part's head cannot be read, with that failure and not InvalidPart", func(ctx SpecContext) {
			st := f.complete(ctx, k, threeParts())
			f.site().Site.On(cephtap.Reads, f.at(partOf(st, 2))).Refuse(cephtap.EIO)
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.PartNumber = new(2) })
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(errors.Is(err, op.ErrInvalidPart)).To(BeFalse(), "%v", err)
		})
		It("refuses a part whose head is gone after one read for it", func(ctx SpecContext) {
			st := f.complete(ctx, k, threeParts())
			p := f.headOf(partOf(st, 2))
			f.site().Site.Remove(p.pool, p.ns, p.oid)
			reads := f.site().Site.Record(cephtap.Reads, cephtap.Object(p.oid))
			_, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.PartNumber = new(2) })
			Expect(err).To(MatchError(op.ErrInvalidPart))
			Expect(reads.Ops()).To(HaveLen(1))
		})
		It("costs a GET without it the one read it did", func(ctx SpecContext) {
			reads := f.objectReads()
			o, _, err := f.get(ctx, "small", nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.PartRange).To(BeNil())
			Expect(o.Status).To(Equal(http.StatusOK))
			Expect(f.readOf(reads)).To(Equal([]string{"small data"}))
		})
	})

	Describe("of a compressed object", func() {
		BeforeEach(func(ctx SpecContext) { f = newObjectReadSiteOf(ctx, cephsite.Config{}, compressed) })

		It("answers where the part lies in the client's bytes, not in the stored ones", func(ctx SpecContext) {
			st := f.complete(ctx, k, threeParts())
			Expect(st.Size).To(BeNumerically("<", st.Compression.OrigSize))
			expectParts(ctx, threeParts())
			f.put("one", threeParts()[0])
			expectPart(ctx, "one", 1, threeParts()[0], &op.PartRange{ObjSize: 8 << 10})
		})
		It("answers a part whose stored offset starts no block with 200", func(ctx SpecContext) {
			st := f.complete(ctx, k, threeParts())
			second, _, _, ok, err := st.Manifest.PartBounds(2)
			Expect(err).NotTo(HaveOccurred())
			Expect(ok).To(BeTrue())
			editInfo(func(c *meta.CompressionInfo) {
				i := slices.IndexFunc(c.Blocks, func(b meta.CompressionBlock) bool { return b.NewOfs == second })
				Expect(i).To(BeNumerically(">", 0))
				c.Blocks[i].NewOfs++
			})
			parts := threeParts()
			expectPart(ctx, "k", 1, parts[0], &op.PartRange{ObjSize: 20 << 10})
			expectPart(ctx, "k", 2, parts[1], nil)
			expectPart(ctx, "k", 3, parts[2], &op.PartRange{Offset: 16 << 10, ObjSize: 20 << 10})
		})
		It("answers a part that does not fit in the object with 200", func(ctx SpecContext) {
			f.complete(ctx, k, threeParts())
			editInfo(func(c *meta.CompressionInfo) { c.OrigSize = 16<<10 - 1 })
			parts := threeParts()
			expectPart(ctx, "k", 1, parts[0], &op.PartRange{ObjSize: 16<<10 - 1})
			expectPart(ctx, "k", 2, parts[1], nil)
			expectPart(ctx, "k", 3, parts[2], nil)
		})
	})

	for _, compress := range []bool{false, true} {
		Describe("of an upload to another storage class, "+map[bool]string{false: "plain", true: "compressed"}[compress], func() {
			var st *op.ObjectState
			BeforeEach(func(ctx SpecContext) {
				f = newClassReadSite(ctx, compress)
				st = f.completeIn(ctx, coldRule, k, threeParts())
				Expect(st.Compression != nil).To(Equal(compress))
			})
			get := func(ctx context.Context) error {
				_, _, err := f.get(ctx, "k", func(o *op.GetObject) { o.PartNumber = new(2) })
				return err
			}
			attributes := func(ctx context.Context) ([]op.ObjectPart, error) {
				o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
				err := op.Run(ctx, o, f.req("k"))
				return o.Parts, err
			}

			It("reads the part's head in that class's pool, once", func(ctx SpecContext) {
				expectParts(ctx, threeParts())
				reads := f.partReads(st, 2)
				Expect(get(ctx)).To(Succeed())
				Expect(reads()).To(Equal([]string{"COLD data"}))
				Expect(attributes(ctx)).To(Equal(threeListed()))
				Expect(reads()).To(Equal([]string{"COLD data", "COLD"}))
			})
			It("reads the head in the bucket's own pool where the class's holds the data without attrs", func(ctx SpecContext) {
				for n := range 3 {
					f.split(partOf(st, n+1))
				}
				expectParts(ctx, threeParts())
				reads := f.partReads(st, 2)
				Expect(attributes(ctx)).To(Equal(threeListed()))
				Expect(reads()).To(Equal([]string{"COLD", "own"}))
				l := f.lend()
				Expect(get(ctx)).To(Succeed())
				Expect(l.releasedAtRead.Load()).To(BeEquivalentTo(1), "the first head is given back before the data is read")
			})
			It("reads the head of a part of a copy in another bucket through the bucket of its source", func(ctx SpecContext) {
				other := f.copyToOther(ctx, st)
				sink, r := &captureSink{}, f.req("k")
				r.Bucket = other.Info.Bucket.Name
				reads := f.partReads(st, 2)
				Expect(op.Run(ctx, &op.GetObject{GetData: true, Sink: sink, PartNumber: new(2)}, r)).To(Succeed())
				Expect(sink.body.String()).To(Equal(threeParts()[1]))
				Expect(reads()).To(Equal([]string{"COLD data"}))
			})
			It("refuses a part whose head is in neither pool", func(ctx SpecContext) {
				p := f.coldHeadOf(partOf(st, 2))
				f.site().Site.Remove(p.pool, p.ns, p.oid)
				reads := f.partReads(st, 2)
				Expect(get(ctx)).To(MatchError(op.ErrInvalidPart))
				Expect(reads()).To(Equal([]string{"COLD data", "own data"}))
			})
			It("fails where the read in the class's pool fails, and looks nowhere else", func(ctx SpecContext) {
				p := f.coldHeadOf(partOf(st, 2))
				refuse := func() { f.site().Site.On(cephtap.Reads, f.site().Site.At(p.pool, p.ns, p.oid)).Refuse(cephtap.EIO) }
				reads := f.partReads(st, 2)
				refuse()
				Expect(get(ctx)).To(MatchError(op.ErrUnknown))
				refuse()
				_, err := attributes(ctx)
				Expect(err).To(MatchError(op.ErrUnknown))
				Expect(reads()).To(Equal([]string{"COLD data", "COLD"}))
			})
			It("fails where the read in the bucket's own pool fails", func(ctx SpecContext) {
				f.split(partOf(st, 2))
				refuse := func() { f.site().Site.On(cephtap.Reads, f.at(partOf(st, 2))).Refuse(cephtap.EIO) }
				refuse()
				Expect(get(ctx)).To(MatchError(op.ErrUnknown))
				refuse()
				_, err := attributes(ctx)
				Expect(err).To(MatchError(op.ErrUnknown))
			})
		})
	}
})
