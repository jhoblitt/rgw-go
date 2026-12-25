//go:build integration

package driver_test

import (
	"context"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("multipart layout", cephtest.CheckCluster, func() {
	var (
		c   *site
		s   *driver.Store
		rec *op.BucketRecord
	)
	open := func(ctx context.Context) *driver.Store {
		return openPutStore(ctx, c, cephlink.Release(), nil, time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC))
	}
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		s = open(ctx)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
	})
	withRule := func(rule meta.PlacementRule) *op.BucketRecord {
		r := testBucket(putBucketID, 11)
		r.Info.PlacementRule = rule
		return r
	}

	It("puts the meta object in the placement's data-extra pool whatever the storage class", func(ctx SpecContext) {
		ref, err := s.MetaRefForTest(ctx, rec, meta.ObjKey{Name: "multipart.bin"}, "2~AkTb")
		Expect(err).NotTo(HaveOccurred())
		Expect(poolOf(ref.Pool)).To(Equal(c.Place(extraPoolName, "")))
		Expect(ref.OID).To(Equal(rec.Info.Bucket.Marker + "__multipart_multipart.bin.2~AkTb.meta"))
		Expect(ref.Loc).To(BeEmpty(), "a namespaced key has no locator")
		Expect(ref.Key).To(Equal(meta.ObjKey{Name: "multipart.bin.2~AkTb.meta", NS: meta.NSMultipart}))

		cold := withRule(meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"})
		ref, err = s.MetaRefForTest(ctx, cold, meta.ObjKey{Name: "multipart.bin"}, "2~AkTb")
		Expect(err).NotTo(HaveOccurred())
		Expect(poolOf(ref.Pool)).To(Equal(c.Place(extraPoolName, "")), "get_data_extra_pool ignores the class")
	})

	It("names a key that starts with an underscore without escaping it, as the namespace already sets it apart", func(ctx SpecContext) {
		ref, err := s.MetaRefForTest(ctx, rec, meta.ObjKey{Name: "_u"}, "2~x")
		Expect(err).NotTo(HaveOccurred())
		Expect(ref.OID).To(Equal(rec.Info.Bucket.Marker + "__multipart__u.2~x.meta"))
		Expect(ref.Loc).To(BeEmpty())
	})

	DescribeTable("resolves the data-extra pool as rgw_get_obj_data_pool does for in_extra_data",
		func(ctx SpecContext, edit func(), bucket func() *op.BucketRecord, want string) {
			if edit != nil {
				edit()
			}
			s2 := open(ctx)
			ref, err := s2.MetaRefForTest(ctx, bucket(), meta.ObjKey{Name: "k"}, "2~x")
			Expect(err).NotTo(HaveOccurred())
			Expect(poolOf(ref.Pool)).To(Equal(c.Place(want, "")))
		},
		Entry("STANDARD's data pool when the placement names no extra pool", func() {
			editStoredPlacement(c, func(pi *meta.ZonePlacementInfo) { pi.DataExtraPool = meta.Pool{} })
		}, func() *op.BucketRecord { return rec }, testDataPool),
		Entry("the zonegroup default placement's extra pool for a rule the zone lacks", nil,
			func() *op.BucketRecord { return withRule(meta.PlacementRule{Name: "gone"}) }, extraPoolName),
		Entry("the zonegroup default placement's extra pool for an empty rule", nil,
			func() *op.BucketRecord { return withRule(meta.PlacementRule{}) }, extraPoolName),
		Entry("the bucket's explicit data-extra pool", nil, func() *op.BucketRecord {
			r := testBucket(putBucketID, 11)
			r.Info.Bucket.ExplicitPlacement = meta.DataPlacement{DataPool: c.AddPool("exp.data", ""), DataExtraPool: c.AddPool("exp.extra", "")}
			return r
		}, "exp.extra"),
		Entry("the bucket's explicit data pool when it names no extra pool", nil, func() *op.BucketRecord {
			r := testBucket(putBucketID, 11)
			r.Info.Bucket.ExplicitPlacement = meta.DataPlacement{DataPool: c.AddPool("exp.data", "")}
			return r
		}, "exp.data"),
	)

	It("answers UnknownError, radosgw's -EIO, when neither placement resolves", func(ctx SpecContext) {
		gone := withRule(meta.PlacementRule{Name: "gone"})
		editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			z.PlacementPools = map[string]meta.ZonePlacementInfo{"other": z.PlacementPools["default-placement"]}
		})
		s2 := open(ctx)
		_, err := s2.MetaRefForTest(ctx, gone, meta.ObjKey{Name: "k"}, "2~x")
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(err.Error()).To(ContainSubstring(`"gone"`))
	})

	It("answers InvalidArgument for an extra pool without a name, as librados refuses to open one", func(ctx SpecContext) {
		editStoredPlacement(c, func(pi *meta.ZonePlacementInfo) {
			pi.DataExtraPool = meta.Pool{}
			pi.StorageClasses[meta.StorageClassStandard] = meta.ZoneStorageClass{}
		})
		s2 := open(ctx)
		_, err := s2.MetaRefForTest(ctx, rec, meta.ObjKey{Name: "k"}, "2~x")
		Expect(err).To(MatchError(op.ErrInvalidArgument))
	})

	It("reads the meta object in one op composing version, xattrs, stat and its first 4 KiB", func(ctx SpecContext) {
		cold := meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"}
		seedMeta(ctx, c, rec, "multipart.bin", "2~AkTb", cold, attrsWithACL(initiator), &version.ObjVersion{Ver: 3, Tag: "t"})
		c.Edit(extraPoolName, "", metaOID(rec, "multipart.bin", "2~AkTb"), func(o *cephstate.Object) { o.Xattrs["user.other"] = []byte("x") })
		c.ResetCounters()
		st, err := s.ReadMetaForTest(ctx, rec, meta.ObjKey{Name: "multipart.bin"}, "2~AkTb")
		Expect(err).NotTo(HaveOccurred())
		oid := metaOID(rec, "multipart.bin", "2~AkTb")
		Expect(st.Ref.OID).To(Equal(oid))
		Expect(c.Reads(extraPoolName, "", oid)).To(Equal(1))
		steps := c.LastRead(extraPoolName, "", oid).Steps()
		Expect(steps).To(HaveLen(4))
		Expect(steps[0]).To(BeAssignableToTypeOf(&radosclient.ExecStep{}))
		Expect(steps[0]).To(HaveField("Class", "version"))
		Expect(steps[0]).To(HaveField("Method", "read"), "cls_version_read first: RGWObjVersionTracker::prepare_op_for_read")
		Expect(steps[1]).To(BeAssignableToTypeOf(&radosclient.GetXattrsStep{}))
		Expect(steps[2]).To(BeAssignableToTypeOf(&radosclient.StatStep{}))
		Expect(steps[3]).To(BeAssignableToTypeOf(&radosclient.ReadStep{}))
		Expect(steps[3]).To(HaveField("Offset", BeZero()))
		Expect(steps[3]).To(HaveField("Length", BeEquivalentTo(4<<10)), "metaReadSize, where raw_obj_stat reads rgw_max_chunk_size")
		Expect(st.Info.DestPlacement).To(Equal(cold))
		Expect(st.Version).To(Equal(version.ObjVersion{Ver: 3, Tag: "t"}))
		Expect(st.Attrs).To(HaveKey(meta.AttrACL))
		Expect(st.Attrs).NotTo(HaveKey("user.other"), "rgw_filter_attrset keeps user.rgw. only")
		Expect(st.Attrs).NotTo(HaveKey(version.XattrName))
		Expect(st.Size).To(BeEquivalentTo(len(encode(meta.MultipartUploadInfo{DestPlacement: cold}))))
		Expect(st.Mtime).To(Equal(c.Object(extraPoolName, "", oid).Mtime))
	})

	It("fits the longest info radosgw writes, on either release, in the first read's 4 KiB", func(ctx SpecContext) {
		rule := meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"}
		info := meta.MultipartUploadInfo{
			DestPlacement: rule,
			Retention:     &meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)},
			LegalHold:     &meta.ObjectLegalHold{Status: "OFF"},
			CksumType:     1, CksumFlags: 1,
		}
		for rel, fixed := range map[denc.Release]int{denc.Squid: 61, denc.Tentacle: 65} {
			e := denc.NewEncoder()
			info.Encode(e, rel)
			Expect(e.Bytes()).To(HaveLen(fixed+len(rule.String())), "metaReadSize's sum on %v", rel)
		}
		oid := metaOID(rec, "k", "2~x")
		seedMeta(ctx, c, rec, "k", "2~x", rule, attrsWithACL(initiator), nil)
		c.ResetCounters()
		Expect(s.ReadMetaForTest(ctx, rec, meta.ObjKey{Name: "k"}, "2~x")).Error().NotTo(HaveOccurred())
		Expect(c.Reads(extraPoolName, "", oid)).To(Equal(1))
	})

	DescribeTable("reads a meta object longer than its first read again, by the same op, into a buffer the memory budget counts",
		func(ctx SpecContext, class string, tail int, chunked bool) {
			rule := meta.PlacementRule{Name: "default-placement", StorageClass: class}
			oid := metaOID(rec, "k", "2~x")
			seedMeta(ctx, c, rec, "k", "2~x", rule, attrsWithACL(initiator), nil)
			if tail > 0 {
				c.Edit(extraPoolName, "", oid, func(o *cephstate.Object) { o.Data = append(o.Data, make([]byte, tail)...) })
			}
			o := c.Object(extraPoolName, "", oid)
			length := len(o.Data)
			if chunked {
				length = 4 << 20
			}
			reads := 0
			var held []int64
			st := s
			c.BeforeRead(extraPoolName, "", oid, func() {
				reads++
				held = append(held, st.MemoryBudgetStats().PieceHeld)
			})
			got, err := s.ReadMetaForTest(ctx, rec, meta.ObjKey{Name: "k"}, "2~x")
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Info.DestPlacement).To(Equal(rule), "decoded the same")
			Expect(reads).To(Equal(2))
			steps := c.LastRead(extraPoolName, "", oid).Steps()
			Expect(steps).To(HaveLen(4), "version, xattrs, stat and the read again")
			Expect(steps[3]).To(HaveField("Length", BeEquivalentTo(length)))
			Expect(held).To(HaveExactElements(BeZero(), BeEquivalentTo(length)), "the first read draws nothing, the second its buffer")
			Expect(s.MemoryBudgetStats().PieceHeld).To(BeZero())
		},
		Entry("whole, an info whose storage class is longer than 4 KiB", strings.Repeat("C", 5000), 0, false),
		Entry("up to rgw_max_chunk_size, as raw_obj_stat reads it, bytes past the info", "COLD", 5<<20, true),
	)

	It("makes a long meta object's second read wait for the memory budget, and answers it SlowDown", func(ctx SpecContext) {
		oid := metaOID(rec, "k", "2~x")
		seedMeta(ctx, c, rec, "k", "2~x", meta.PlacementRule{Name: "default-placement"}, attrsWithACL(initiator), nil)
		c.Edit(extraPoolName, "", oid, func(o *cephstate.Object) {
			o.Data = append(o.Data, make([]byte, 8<<10)...)
		})
		s.SetMemoryBudgetForTest(64<<20, 50*time.Millisecond)
		DeferCleanup(s.FillMemoryBudgetForTest())
		c.ResetCounters()
		_, err := s.ReadMetaForTest(ctx, rec, meta.ObjKey{Name: "k"}, "2~x")
		Expect(err).To(MatchError(op.ErrSlowDown))
		Expect(c.Reads(extraPoolName, "", oid)).To(Equal(1), "the first read alone")
		Expect(s.MemoryBudgetStats().PieceSlowdowns).To(BeEquivalentTo(1))
	})

	It("reads a meta object without a version as version zero", func(ctx SpecContext) {
		seedMeta(ctx, c, rec, "k", "2~x", meta.PlacementRule{Name: "default-placement"}, attrsWithACL(initiator), nil)
		st, err := s.ReadMetaForTest(ctx, rec, meta.ObjKey{Name: "k"}, "2~x")
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Version).To(Equal(version.ObjVersion{}))
	})

	DescribeTable("refuses as get_info does",
		func(ctx SpecContext, seed func(ctx context.Context), want error) {
			seed(ctx)
			_, err := s.ReadMetaForTest(ctx, rec, meta.ObjKey{Name: "k"}, "2~x")
			Expect(err).To(MatchError(want))
		},
		Entry("a missing object is NoSuchUpload", func(context.Context) {}, op.ErrNoSuchUpload),
		Entry("an empty head is NoSuchUpload, rgw_sal_rados.cc:3700-3702", func(context.Context) {
			c.Put(extraPoolName, "", metaOID(rec, "k", "2~x"), nil)
		}, op.ErrNoSuchUpload),
		Entry("an upload info that does not decode is radosgw's -EIO, UnknownError", func(context.Context) {
			c.Put(extraPoolName, "", metaOID(rec, "k", "2~x"), []byte{0xff, 0xff, 0xff})
		}, op.ErrUnknown),
		Entry("a missing extra pool is NoSuchUpload: radosgw would create it and find nothing", func(ctx context.Context) {
			editStoredPlacement(c, func(pi *meta.ZonePlacementInfo) { pi.DataExtraPool = cephsite.NoPool })
			s = open(ctx)
		}, op.ErrNoSuchUpload),
	)

	It("does not take a regular object named like a meta object for the upload", func(ctx SpecContext) {
		name := "k.2~x.meta"
		_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: name}, strings.NewReader(""), op.PutParams{Size: 0, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		c.Put(extraPoolName, "", rec.Info.Bucket.Marker+"_"+name, encode(meta.MultipartUploadInfo{}))
		_, err = s.ReadMetaForTest(ctx, rec, meta.ObjKey{Name: "k"}, "2~x")
		Expect(err).To(MatchError(op.ErrNoSuchUpload), "only the multipart namespace holds meta objects")
	})
})
