//go:build integration

package op_test

import (
	"context"
	"errors"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// threeListed is what ObjectParts gives of threeParts.
func threeListed() []op.ObjectPart {
	return []op.ObjectPart{{Number: 1, Size: 8 << 10}, {Number: 2, Size: 8 << 10}, {Number: 3, Size: 4 << 10}}
}

// encoded is rec as Squid encodes it, which either release reads.
func encoded(rec encoder) []byte {
	e := denc.NewEncoder()
	rec.Encode(e, denc.Squid)
	return e.Bytes()
}

// These specs read what an upload of three parts leaves, on a site whose
// stripes are of 4 KiB, and what the records of its heads can say.
var _ = Describe("GetObjectAttributes of stored parts and records", cephtest.CheckCluster, func() {
	var (
		f *objectReadFixture
		k meta.ObjKey
	)
	BeforeEach(func(ctx SpecContext) { f, k = newObjectReadSite(ctx), meta.ObjKey{Name: "k"} })

	It("lists a multipart object's parts, stating each part head and sizing it from the manifest", func(ctx SpecContext) {
		f = newColdReadSite(ctx)
		st := f.complete(ctx, k, threeParts())
		p := f.headOf(partOf(st, 1))
		Expect(f.site().Site.Object(p.pool, p.ns, p.oid).Data).To(HaveLen(partStripe), "the part's head holds half of it")
		reads := f.objectReads()
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(*o.PartsCount).To(Equal(3), "counted on Squid too")
		Expect(o.Parts).To(Equal(threeListed()))
		Expect(o.PartsTruncated).To(BeFalse())
		Expect(o.NextPartMarker).To(Equal(3))
		Expect(f.readOf(reads)).To(Equal(append([]string{"k"}, partHeads(st, 1, 2, 3)...)), "no data is read")

		other := f.copyToOther(ctx, st)
		partReads := f.site().Site.Record(cephtap.Reads, func(o cephtap.Op) bool { return strings.Contains(o.OID, meta.NSMultipart) })
		r := f.req("k")
		r.Bucket = other.Info.Bucket.Name
		o = &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(o.Parts).To(Equal(threeListed()))
		Expect(f.readOf(partReads)).To(Equal(partHeads(st, 1, 2, 3)), "a copy's parts live in its source bucket")
		Expect(partReads.Ops()).To(HaveEach(HaveField("Pool", f.site().Site.Place(p.pool, p.ns))), "under the request bucket's placement")
	})
	It("gives each part its own head's checksum, and none to a part whose head has none", func(ctx SpecContext) {
		st := f.complete(ctx, k, threeParts())
		first := &cksum.Cksum{Type: cksum.CRC32C, Digest: []byte{1, 2, 3, 4}, Flags: cksum.FlagFullObject}
		third := &cksum.Cksum{Type: cksum.CRC32C, Digest: []byte{5, 6, 7, 8}, Flags: cksum.FlagFullObject}
		f.setChecksum(partOf(st, 1), first)
		f.setChecksum(partOf(st, 3), third)
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(o.Parts).To(HaveExactElements(
			HaveField("Checksum", Equal(first)),
			HaveField("Checksum", BeNil()),
			HaveField("Checksum", Equal(third)),
		), "never the part's before it")
	})
	It("shows no part checksum of type none, as radosgw's ObjectParts skips one", func(ctx SpecContext) {
		f.setChecksum(partOf(f.complete(ctx, k, threeParts()), 1), &cksum.Cksum{Flags: cksum.FlagV2})
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(o.Parts).To(HaveLen(3))
		Expect(o.Parts[0].Checksum).To(BeNil())
	})
	DescribeTable("reports the object's checksum, when Checksum is asked for, by the GET's whole-object rules, never reading x-amz-checksum-mode",
		func(ctx SpecContext, requested op.ObjectAttrs, multipart bool, c *cksum.Cksum, want *op.ReadChecksum) {
			if multipart {
				f.complete(ctx, k, threeParts())
			} else {
				f.put("k", "ten bytes.")
			}
			f.setChecksum(k, c)
			o := &op.GetObjectAttributes{Requested: requested}
			o.ChecksumMode = "enabled"
			Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
			Expect(o.Checksum).To(Equal(want))
		},
		Entry("a multipart object's composite, with its parts count, on Squid too", op.AttrChecksum, true,
			&cksum.Cksum{Type: cksum.SHA1, Digest: make([]byte, 20), Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagComposite},
			&op.ReadChecksum{Type: cksum.SHA1, Value: "AAAAAAAAAAAAAAAAAAAAAAAAAAA=-3", ChecksumType: cksum.CompositeType}),
		Entry("a multipart object's combined CRC, bare", op.AttrChecksum, true,
			&cksum.Cksum{Type: cksum.CRC32, Digest: []byte{1, 2, 3, 4}, Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagFullObject},
			&op.ReadChecksum{Type: cksum.CRC32, Value: "AQIDBA==", ChecksumType: cksum.FullObjectType}),
		Entry("a PutObject's record", op.AttrChecksum, false,
			&cksum.Cksum{Type: cksum.CRC32, Digest: []byte{1, 2, 3, 4}},
			&op.ReadChecksum{Type: cksum.CRC32, Value: "AQIDBA==", ChecksumType: cksum.FullObjectType}),
		Entry("a composite on an object without parts, which shows nothing", op.AttrChecksum, false,
			&cksum.Cksum{Type: cksum.SHA1, Digest: make([]byte, 20), Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagComposite},
			(*op.ReadChecksum)(nil)),
		Entry("Checksum not asked for", op.AttrETag|op.AttrObjectSize, true,
			&cksum.Cksum{Type: cksum.CRC32, Digest: []byte{1, 2, 3, 4}, Flags: cksum.FlagV2 | cksum.FlagCombined | cksum.FlagFullObject},
			(*op.ReadChecksum)(nil)),
	)
	It("lists nothing, and reads no part head, unless ObjectParts is asked for", func(ctx SpecContext) {
		f.complete(ctx, k, threeParts())
		reads := f.objectReads()
		o := &op.GetObjectAttributes{Requested: op.AttrETag | op.AttrObjectSize}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(*o.PartsCount).To(Equal(3))
		Expect(o.Parts).To(BeEmpty())
		Expect(f.readOf(reads)).To(Equal([]string{"k"}))
	})
	DescribeTable("pages as list_parts does",
		func(ctx SpecContext, maxParts, marker *int, want []int, truncated bool, next int) {
			st := f.complete(ctx, k, threeParts())
			reads := f.objectReads()
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts, MaxParts: maxParts, PartMarker: marker}
			Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
			got := make([]int, 0, len(o.Parts))
			for _, p := range o.Parts {
				got = append(got, p.Number)
			}
			Expect(got).To(Equal(want))
			Expect(o.PartsTruncated).To(Equal(truncated))
			Expect(o.NextPartMarker).To(Equal(next))
			Expect(f.readOf(reads)).To(Equal(append([]string{"k"}, partHeads(st, want...)...)), "a part head is read only for a part listed")
		},
		Entry("max-parts 2", new(2), nil, []int{1, 2}, true, 2),
		Entry("after part 1", nil, new(1), []int{2, 3}, false, 3),
		Entry("one part after part 2, which is the last: not truncated", new(1), new(2), []int{3}, false, 3),
		Entry("a marker at the count lists nothing", nil, new(3), []int{}, false, 3),
		Entry("a negative marker names no part", nil, new(-1), []int{}, false, -1),
		Entry("max-parts 0 truncates at the first part, resuming at the marker", new(0), new(1), []int{}, true, 1),
	)
	DescribeTable("lists an empty last part from the manifest, reading no head for it",
		func(ctx SpecContext, maxParts, marker *int, want []int, truncated bool, next int) {
			st := f.complete(ctx, k, append(threeParts()[:2], ""))
			reads := f.objectReads()
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts, MaxParts: maxParts, PartMarker: marker}
			Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
			Expect(*o.PartsCount).To(Equal(3))
			all := []op.ObjectPart{{Number: 1, Size: 8 << 10}, {Number: 2, Size: 8 << 10}, {Number: 3}}
			listed, heads := []op.ObjectPart(nil), []int{}
			for _, n := range want {
				listed = append(listed, all[n-1])
				if n != 3 {
					heads = append(heads, n)
				}
			}
			Expect(o.Parts).To(Equal(listed))
			Expect(o.PartsTruncated).To(Equal(truncated))
			Expect(o.NextPartMarker).To(Equal(next))
			Expect(f.readOf(reads)).To(Equal(append([]string{"k"}, partHeads(st, heads...)...)))
		},
		Entry("all", nil, nil, []int{1, 2, 3}, false, 3),
		Entry("a page that ends before it, truncated", new(2), nil, []int{1, 2}, true, 2),
		Entry("the page of it alone", new(1), new(2), []int{3}, false, 3),
		Entry("a page of none before it", new(0), new(2), nil, true, 2),
		Entry("a page of the one before it", new(1), new(1), []int{2}, true, 2),
		Entry("after it", nil, new(3), nil, false, 3),
	)
	It("counts and pages an object whose part numbers skip one as list_parts does", func(ctx SpecContext) {
		f.complete(ctx, k, threeParts()[:2], 1, 3)
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(*o.PartsCount).To(Equal(3), "the count is the last part's number")
		Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 8 << 10}, {Number: 3, Size: 8 << 10}}))
		Expect(o.NextPartMarker).To(Equal(2), "two parts listed after marker 0")

		o = &op.GetObjectAttributes{Requested: op.AttrObjectParts, PartMarker: new(1)}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(o.Parts).To(BeEmpty(), "there is no part 2 to resume at")
		Expect(o.PartsTruncated).To(BeFalse())
	})
	It("lists the one part of a single-part upload, whose rule has no part size", func(ctx SpecContext) {
		st := f.complete(ctx, k, []string{string(payload(10 << 10))})
		Expect(st.Manifest.Rules).To(Equal(map[uint64]meta.ManifestRule{0: {StartPartNum: 1, StripeMaxSize: partStripe}}))
		reads := f.objectReads()
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(*o.PartsCount).To(Equal(1))
		Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 10 << 10}}))
		Expect(f.readOf(reads)).To(Equal(append([]string{"k"}, partHeads(st, 1)...)))
	})
	It("sizes a compressed object's parts from their heads' compression info", func(ctx SpecContext) {
		st := f.complete(ctx, k, threeParts())
		f.setRecord(k, meta.AttrCompression, meta.CompressionInfo{Type: "zlib", OrigSize: 60 << 20, Blocks: []meta.CompressionBlock{{Len: 1}}})
		for i, typ := range []string{"zlib", "zlib", "none"} {
			f.setRecord(partOf(st, i+1), meta.AttrCompression,
				meta.CompressionInfo{Type: typ, OrigSize: uint64(i+1) * 10 << 20, Blocks: []meta.CompressionBlock{{Len: 1}}})
		}
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts | op.AttrObjectSize}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(o.ObjSize).To(BeEquivalentTo(60 << 20))
		Expect(o.Parts).To(Equal([]op.ObjectPart{{Number: 1, Size: 10 << 20}, {Number: 2, Size: 20 << 20}, {Number: 3, Size: 30 << 20}}),
			"accounted_size is orig_size whatever the compression type")
	})
	It("sizes a part whose head has a manifest of its own by that manifest", func(ctx SpecContext) {
		pm := meta.NewManifest()
		pm.ObjSize = 7 << 20
		f.setRecord(partOf(f.complete(ctx, k, threeParts()), 2), meta.AttrManifest, pm)
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(o.Parts[1]).To(Equal(op.ObjectPart{Number: 2, Size: 7 << 20}))
	})
	It("lists a part whose head is missing at its manifest size, as get_obj_state's ENOENT is no failure", func(ctx SpecContext) {
		second := f.headOf(partOf(f.complete(ctx, k, threeParts()), 2))
		f.site().Site.Remove(second.pool, second.ns, second.oid)
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(o.Parts).To(Equal(threeListed()))
	})
	DescribeTable("fails at a part head it cannot read with that failure, where radosgw answers the parts listed so far as all there are",
		func(ctx SpecContext, part int, why cephtap.Refusal, want error) {
			st := f.complete(ctx, k, threeParts())
			f.site().Site.On(cephtap.Reads, f.at(partOf(st, part))).Refuse(why)
			reads := f.objectReads()
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
			err := op.Run(ctx, o, f.req("k"))
			Expect(err).To(MatchError(want))
			Expect(err).To(MatchError(ContainSubstring("part "+strconv.Itoa(part))), "the log's error names the part")
			read := []int{1, 2, 3}[:part]
			Expect(f.readOf(reads)).To(Equal(append([]string{"k"}, partHeads(st, read...)...)), "no later part's head is read")
		},
		Entry("the first, for an EIO", 1, cephtap.EIO, op.ErrUnknown),
		Entry("the second, for an EIO", 2, cephtap.EIO, op.ErrUnknown),
		Entry("the last, for an EIO", 3, cephtap.EIO, op.ErrUnknown),
		Entry("one Ceph does not answer in time", 2, cephtap.ETIMEDOUT, op.ErrRequestTimedOut),
		Entry("one Ceph refuses to let the gateway read", 2, cephtap.EPERM, op.ErrAccessDenied),
	)
	It("answers the pages that do not list the part whose head it cannot read, and fails the one that does", func(ctx SpecContext) {
		st := f.complete(ctx, k, threeParts())
		f.site().Site.On(cephtap.Reads, f.at(partOf(st, 2))).Refuse(cephtap.EIO)
		page := func(marker int) (*op.GetObjectAttributes, error) {
			o := &op.GetObjectAttributes{Requested: op.AttrObjectParts, MaxParts: new(1), PartMarker: &marker}
			return o, op.Run(ctx, o, f.req("k"))
		}
		for _, marker := range []int{0, 2} { // before the failing page, which takes the refusal
			o, err := page(marker)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Parts).To(Equal(threeListed()[marker : marker+1]))
		}
		_, err := page(1)
		Expect(err).To(MatchError(op.ErrUnknown))
	})
	It("answers every other attribute though no part's head can be read, as it reads none", func(ctx SpecContext) {
		st := f.complete(ctx, k, threeParts())
		var arms []*cephtap.Arm
		for n := 1; n <= 3; n++ {
			arms = append(arms, f.site().Site.On(cephtap.Reads, f.at(partOf(st, n))).MayTakeNone().Refuse(cephtap.EIO))
		}
		o := &op.GetObjectAttributes{Requested: op.AttrETag | op.AttrChecksum | op.AttrStorageClass | op.AttrObjectSize}
		Expect(op.Run(ctx, o, f.req("k"))).To(Succeed())
		Expect(o.ObjSize).To(BeEquivalentTo(20 << 10))
		for _, arm := range arms {
			Expect(arm.Hits()).To(BeZero())
		}
	})
	It("fails where the manifest walk does not move forward, where radosgw's never ends", func(ctx SpecContext) {
		st := f.complete(ctx, k, threeParts())
		f.editManifest(k, func(m *meta.Manifest) {
			m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1, PartSize: 8 << 10}}
		})
		reads := f.objectReads()
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		err := op.Run(ctx, o, f.req("k"))
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(errors.Is(err, denc.ErrMalformed)).To(BeTrue(), "%v", err)
		Expect(f.readOf(reads)).To(Equal(append([]string{"k"}, partHeads(st, 1)...)), "the count is taken, part 1's head read, and the walk past part 1 fails")
	})
	It("refuses a manifest whose tail needs more stripes than the walk's bound before it reads a part head", func(ctx SpecContext) {
		f.complete(ctx, k, threeParts())
		f.editManifest(k, func(m *meta.Manifest) {
			m.ObjSize = uint64(meta.MaxWalkStripes) + 1
			m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1, PartSize: m.ObjSize, StripeMaxSize: 1}}
		})
		reads := f.objectReads()
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		err := op.Run(ctx, o, f.req("k"))
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(err).To(MatchError(meta.ErrTooManyStripes))
		Expect(f.readOf(reads)).To(Equal([]string{"k"}), "the object's head alone")
	})
	It("returns a canceled request's error", func(ctx SpecContext) {
		st := f.complete(ctx, k, threeParts())
		cctx, cancel := context.WithCancel(ctx)
		defer cancel()
		f.site().Site.On(cephtap.Reads, f.at(partOf(st, 1))).Before(func(context.Context, cephtap.Op) { cancel() }).Send()
		o := &op.GetObjectAttributes{Requested: op.AttrObjectParts}
		Expect(op.Run(cctx, o, f.req("k"))).To(MatchError(context.Canceled))
		Expect(o.Parts).To(BeEmpty())
	})
	DescribeTable("refuses as GetObject does",
		func(ctx SpecContext, attrs map[string]string, want error) {
			f.put("k", "abc")
			for name, v := range attrs {
				f.setXattr(k, name, []byte(v))
			}
			o := &op.GetObjectAttributes{}
			o.Secure = true
			Expect(op.Run(ctx, o, f.req("k"))).To(MatchError(want))
		},
		Entry("SSE-KMS without a key server", map[string]string{meta.AttrCryptMode: "SSE-KMS", meta.AttrCryptKeyID: "kid"}, op.ErrInvalidArgument),
		Entry("SSE-C without the customer key", map[string]string{meta.AttrCryptMode: "SSE-C-AES256"}, op.ErrInvalidArgument),
		Entry("a crypt mode rgw-go does not know, whose attributes radosgw answers", map[string]string{meta.AttrCryptMode: "AES256-GCM"}, op.ErrNotImplemented),
		Entry("compression info without blocks", map[string]string{meta.AttrCompression: string(encoded(meta.CompressionInfo{Type: "zlib", OrigSize: 9}))}, op.ErrUnknown),
		Entry("a Swift large object", map[string]string{meta.AttrSLOManifest: "x"}, op.ErrNotImplemented),
	)
	// rgw_s3_prepare_decrypt reads the algorithm header as beast files it
	// on both releases: v19.2.7 answers ?attributes as a GET, v20.2.4's
	// get_decrypt_filter makes the same checks without a decryption.
	DescribeTable("reads an SSE-C object's algorithm header as sent, on both releases",
		func(ctx SpecContext, algorithm *string, want error) {
			f.put("k", "abc")
			f.setXattr(k, meta.AttrCryptMode, []byte("SSE-C-AES256"))
			o := &op.GetObjectAttributes{}
			o.Secure, o.SSECAlgorithm = true, algorithm
			Expect(op.Run(ctx, o, f.req("k"))).To(MatchError(want))
		},
		Entry("absent: radosgw's EINVAL", nil, op.ErrInvalidArgument),
		Entry("sent empty, which beast files and strcmp refuses", new(""), op.ErrInvalidEncryptionAlgorithm),
		Entry("AES128", new("AES128"), op.ErrInvalidEncryptionAlgorithm),
		Entry("AES256 without a key", new("AES256"), op.ErrInvalidArgument),
	)
	It("makes no cloud-tier check on Tentacle, as a HEAD does not", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		f.put("k", "abc")
		f.editManifest(k, func(m *meta.Manifest) { m.TierType = meta.TierTypeCloudS3 })
		f.setXattr(k, meta.AttrStorageClass, []byte("CLOUDTIER"))
		Expect(op.Run(ctx, &op.GetObjectAttributes{}, f.req("k"))).To(Succeed())
	})
})
