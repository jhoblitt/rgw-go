//go:build integration

package driver_test

import (
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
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

var _ = Describe("CreateUpload and GetUpload", cephtest.CheckCluster, func() {
	const uploadID = "2~" + putPrefix
	var (
		c     *site
		s     *driver.Store
		rec   *op.BucketRecord
		key   meta.ObjKey
		now   time.Time
		shard string
		oid   string
	)
	BeforeEach(func(ctx SpecContext) {
		now = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
		c = newPutSite(ctx)
		s = openPutStore(ctx, c, cephlink.Release(), nil, now)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		key = meta.ObjKey{Name: "k"}
		shard = indexShardOID(rec, "k")
		oid = metaOID(rec, "k", uploadID)
	})

	It("writes radosgw's meta object and index entry", func(ctx SpecContext) {
		attrs := map[string][]byte{
			meta.AttrACL:              encode(acl.DefaultPolicy(initiator, "Alice")),
			meta.AttrContentType:      []byte("text/plain\x00"),
			meta.AttrMetaPrefix + "k": []byte("v\x00"),
		}
		cold := meta.PlacementRule{Name: "default-placement", StorageClass: "COLD"}
		Expect(s.CheckQuota(ctx, rec, alice, 0, 0)).To(Succeed(), "the period's bucket quota primes the bucket cache with the empty bucket")
		up, err := s.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: cold, Attrs: attrs})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		Expect(up.ID).To(Equal(uploadID), "the v2 prefix and gen_rand_alphanumeric's 31 characters (rgw_sal_rados.cc:3278-3283)")
		Expect(up.Key).To(Equal(key))
		Expect(up.Bucket).To(BeIdenticalTo(rec))
		Expect(up.Owner).To(Equal(initiator))
		Expect(up.OwnerName).To(Equal("Alice"))
		Expect(up.Placement).To(Equal(cold))
		Expect(up.Initiated).To(Equal(now))
		Expect(up.Attrs).To(Equal(attrs))

		obj := c.Object(extraPoolName, "", oid)
		Expect(obj).NotTo(BeNil(), "the meta object lives in the data-extra pool")
		Expect(c.Object(testDataPool, "", oid)).To(BeNil())
		d := denc.NewDecoder(obj.Data)
		Expect(meta.DecodeMultipartUploadInfo(d)).To(Equal(meta.MultipartUploadInfo{DestPlacement: cold}))
		Expect(d.Err()).NotTo(HaveOccurred())
		Expect(obj.Data).To(Equal(encodeAt(meta.MultipartUploadInfo{DestPlacement: cold}, cephlink.Release())), "Squid's version 2, Tentacle's version 4")
		Expect(obj.Xattrs).To(HaveKeyWithValue(meta.AttrACL, attrs[meta.AttrACL]))
		Expect(obj.Xattrs).To(HaveKeyWithValue(meta.AttrContentType, []byte("text/plain\x00")))
		Expect(obj.Xattrs).To(HaveKeyWithValue(meta.AttrMetaPrefix+"k", []byte("v\x00")))
		Expect(obj.Xattrs).To(HaveKey(meta.AttrPGVer))
		Expect(obj.Xattrs).To(HaveKeyWithValue(meta.AttrSourceZone, []byte{0x39, 0x30, 0, 0}))
		Expect(obj.Xattrs).NotTo(HaveKey(meta.AttrIDTag), "RadosMultipartUpload::init never sets the object atomic")
		Expect(obj.Xattrs).NotTo(HaveKey(meta.AttrTailTag))
		Expect(obj.Xattrs).NotTo(HaveKey(meta.AttrManifest))
		Expect(obj.Xattrs).NotTo(HaveKey(meta.AttrStorageClass))
		Expect(obj.Xattrs).NotTo(HaveKey(meta.AttrETag))
		Expect(obj.Mtime).To(BeTemporally("==", now))

		w := c.LastWrite(extraPoolName, "", oid)
		steps := w.Steps()
		Expect(steps[0]).To(Equal(&radosclient.CreateStep{Exclusive: false}), "PUT_OBJ_EXCL is consulted nowhere: create(false)")
		Expect(execIn(w, 1, "obj_remove", rgwcls.DecodeObjRemoveOp).KeepAttrPrefixes).To(Equal([]string{meta.AttrOLHPrefix}))
		Expect(steps[2]).To(Equal(&radosclient.WriteFullStep{Data: obj.Data}))
		Expect(names(steps)).To(Equal([]string{meta.AttrACL, meta.AttrContentType, meta.AttrMetaPrefix + "k", meta.AttrSourceZone}))
		mt, ok := w.Mtime()
		Expect([]any{mt, ok}).To(Equal([]any{now, true}))
		Expect(c.Writes(extraPoolName, "", oid)).To(Equal(1), "the non-atomic write has no guarded second pass")

		Expect(c.Writes(rookIndexPool, "", shard)).To(Equal(2), "prepare and complete on the shard of the upload key")
		writes := c.WritesTo(rookIndexPool, "", shard)
		prep := execIn(writes[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
		Expect(prep.Key).To(Equal(rgwcls.ObjKey{Name: metaIndexKey("k", uploadID)}))
		Expect(prep.Locator).To(BeEmpty())
		Expect(prep.Tag).To(Equal("_"+putPrefix), "a random index tag: the write is non-atomic, so it has no write tag")
		comp := execIn(writes[1], 2, "bucket_complete_op", rgwcls.DecodeCompleteOp)
		Expect(comp.Tag).To(Equal(prep.Tag))
		Expect(comp.Ver).To(Equal(rgwcls.EntryVer{Pool: c.PoolID(extraPoolName), Epoch: obj.Version}))

		en, ok := c.Entry(rookIndexPool, "", shard, metaIndexKey("k", uploadID))
		Expect(ok).To(BeTrue())
		Expect(en.Exists).To(BeTrue())
		Expect(en.Meta.Category).To(Equal(rgwcls.CategoryMultiMeta))
		Expect(en.Meta.Size).To(BeEquivalentTo(len(obj.Data)))
		Expect(en.Meta.AccountedSize).To(BeZero())
		Expect(en.Meta.Mtime).To(Equal(now))
		Expect(en.Meta.Owner).To(Equal("alice"))
		Expect(en.Meta.OwnerDisplayName).To(Equal("Alice"))
		Expect(en.Meta.ContentType).To(Equal("text/plain"))
		Expect(en.Meta.ETag).To(BeEmpty())
		Expect(en.Meta.StorageClass).To(BeEmpty())
		Expect(en.Tag).To(Equal("_" + putPrefix))
		hdr := c.Header(rookIndexPool, "", shard)
		Expect(hdr.Stats[rgwcls.CategoryMultiMeta].NumEntries).To(BeEquivalentTo(1))
		Expect(hdr.Stats[rgwcls.CategoryMultiMeta].TotalSize).To(BeZero())
		Expect(hdr.Stats).NotTo(HaveKey(rgwcls.CategoryMain))
		Expect(driver.CachedBucketStatsForTest(s, rec)).To(Equal(op.Stats{NumObjects: 1}), "update_stats(owner, bucket, 1, 0, 0)")
	})

	It("logs neither its prepare nor its complete, as init passes log_op false, while a PUT in the same zone logs both", func(ctx SpecContext) {
		editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			zg := p.PeriodMap.ZoneGroups["zg-ceph-objectstore"]
			z := zg.Zones[putZoneID]
			z.LogData = true
			zg.Zones[putZoneID] = z
			p.PeriodMap.ZoneGroups["zg-ceph-objectstore"] = zg
		})
		s2 := openPutStore(ctx, c, cephlink.Release(), nil, now)
		Expect(s2.Zone().LogData).To(BeTrue())
		_, err := s2.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		settle(s2)
		writes := c.WritesTo(rookIndexPool, "", shard)
		Expect(writes).To(HaveLen(2))
		Expect(execIn(writes[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp).LogOp).To(BeFalse())
		Expect(execIn(writes[1], 2, "bucket_complete_op", rgwcls.DecodeCompleteOp).LogOp).To(BeFalse())

		_, err = s2.PutObject(ctx, rec, key, strings.NewReader("x"), op.PutParams{Size: 1, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		settle(s2)
		writes = c.WritesTo(rookIndexPool, "", shard)
		Expect(writes).To(HaveLen(4))
		Expect(execIn(writes[2], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp).LogOp).To(Equal(cephlink.Release() == denc.Squid),
			"cls_rgw_bucket_prepare_op takes no log_op on Tentacle")
		Expect(execIn(writes[3], 2, "bucket_complete_op", rgwcls.DecodeCompleteOp).LogOp).To(BeTrue())
	})

	It("reads the upload back with the ACL owner, the mtime and the placement", func(ctx SpecContext) {
		created, err := s.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		up, err := s.GetUpload(ctx, rec, key, created.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(up.ID).To(Equal(created.ID))
		Expect(up.Bucket).To(BeIdenticalTo(rec))
		Expect(up.Key).To(Equal(key))
		Expect(up.Owner).To(Equal(initiator))
		Expect(up.OwnerName).To(Equal("Alice"))
		Expect(up.Initiated).To(BeTemporally("==", created.Initiated))
		Expect(up.Placement).To(Equal(meta.PlacementRule{Name: "default-placement"}))
		Expect(up.Attrs).To(HaveKey(meta.AttrACL))
		Expect(up.Attrs).To(HaveKey(meta.AttrSourceZone), "get_obj_attrs gives every user.rgw. attr")
	})

	It("takes the owner from the meta object's ACL", func(ctx SpecContext) {
		bob := meta.UserOwner(meta.UserID{Tenant: "t", ID: "bob"})
		seedMeta(ctx, c, rec, "k", "2~x", meta.PlacementRule{Name: "default-placement"},
			map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(bob, "Bob"))}, nil)
		up, err := s.GetUpload(ctx, rec, key, "2~x")
		Expect(err).NotTo(HaveOccurred())
		Expect(up.Owner).To(Equal(bob))
		Expect(up.OwnerName).To(Equal("Bob"))
	})

	// decode_policy reads the owner and leaves the rest, so the driver names
	// the owner of a policy whose grant list is two bytes where
	// RGWAccessControlList::decode wants a struct header. No response carries
	// that owner: ListParts decodes the whole policy and answers 500
	// UnknownError for this ACL (internal/op/listparts_test.go,
	// internal/s3/multipart_test.go; docs/differences.md, "ListParts answers
	// 500 for an upload ACL whose grants do not decode, as radosgw does").
	DescribeTable("takes the owner of a meta object ACL whose grants do not decode, refusing the upload on neither release",
		func(ctx SpecContext, rel denc.Release) {
			bob := meta.UserOwner(meta.UserID{Tenant: "t", ID: "bob"})
			e := denc.NewEncoder()
			fr := e.BeginStruct(2, 2)
			acl.Owner{ID: bob.String(), DisplayName: "Bob"}.Encode(e, rel)
			e.Raw([]byte{0xff, 0xff})
			e.EndStruct(fr)
			seedMeta(ctx, c, rec, "k", "2~x", meta.PlacementRule{Name: "default-placement"},
				map[string][]byte{meta.AttrACL: e.Bytes()}, nil)
			up, err := openPutStore(ctx, c, rel, nil, now).GetUpload(ctx, rec, key, "2~x")
			Expect(err).NotTo(HaveOccurred())
			Expect(up.Owner).To(Equal(bob))
			Expect(up.OwnerName).To(Equal("Bob"))
		},
		Entry("on Squid", cephtest.On(denc.Squid), denc.Squid),
		Entry("on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle),
	)

	It("answers NoSuchUpload for an unknown id", func(ctx SpecContext) {
		_, err := s.GetUpload(ctx, rec, key, "2~nope")
		Expect(err).To(MatchError(op.ErrNoSuchUpload))
	})
	It("answers NoSuchUpload for an id holding a dot, which would name another key's upload, and leaves that upload alone", func(ctx SpecContext) {
		seedMeta(ctx, c, rec, "a.b", "2~x", meta.PlacementRule{Name: "default-placement"},
			map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(initiator, "Alice"))}, nil)
		a := meta.ObjKey{Name: "a"}
		_, err := s.GetUpload(ctx, rec, a, "b.2~x")
		Expect(err).To(MatchError(op.ErrNoSuchUpload))
		Expect(s.Abort(ctx, &op.Upload{ID: "b.2~x", Bucket: rec, Key: a})).To(MatchError(op.ErrNoSuchUpload))
		_, err = s.ListParts(ctx, &op.Upload{ID: "b.2~x", Bucket: rec, Key: a}, 0, 10)
		Expect(err).To(MatchError(op.ErrNoSuchUpload))
		_, err = s.GetUpload(ctx, rec, meta.ObjKey{Name: "a.b"}, "2~x")
		Expect(err).NotTo(HaveOccurred(), "key a.b's upload is still there")
	})

	It("encodes Tentacle's version 4 upload info with no checksum", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		s2 := openPutStore(ctx, c, denc.Tentacle, nil, now)
		up, err := s2.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		data := c.Object(extraPoolName, "", metaOID(rec, "k", up.ID)).Data
		Expect(data[0]).To(Equal(byte(4)))
		Expect(data[len(data)-4:]).To(Equal([]byte{0, 0, 0, 0}), "cksum_type none and FLAG_CKSUM_NONE")
		got, err := s2.GetUpload(ctx, rec, key, up.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Placement).To(Equal(meta.PlacementRule{Name: "default-placement"}))
	})

	It("writes Tentacle's version 4 upload info with the checksum type and flags, which GetUpload reads back", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		s2 := openPutStore(ctx, c, denc.Tentacle, nil, now)
		uc := op.UploadChecksum{Type: cksum.SHA256, Flags: cksum.FlagComposite}
		up, err := s2.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator), Checksum: uc})
		Expect(err).NotTo(HaveOccurred())
		Expect(up.Checksum).To(Equal(uc), "the upload created")
		data := c.Object(extraPoolName, "", metaOID(rec, "k", up.ID)).Data
		Expect(data[0]).To(Equal(byte(4)))
		Expect(data[len(data)-4:]).To(Equal([]byte{5, 0, 2, 0}), "u16 cksum_type sha256, then u16 cksum_flags FLAG_COMPOSITE (rgw_common.h:1570-1572 at v20.2.4)")
		got, err := s2.GetUpload(ctx, rec, key, up.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Checksum).To(Equal(uc), "the upload read back")
	})

	It("writes Squid's version 2 upload info without a checksum type, and reads none from a Tentacle radosgw's", cephtest.On(denc.Squid), func(ctx SpecContext) {
		uc := op.UploadChecksum{Type: cksum.CRC32, Flags: cksum.FlagFullObject}
		up, err := s.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator), Checksum: uc})
		Expect(err).NotTo(HaveOccurred())
		Expect(up.Checksum).To(BeZero(), "the upload created")
		obj := c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))
		Expect(obj.Data).To(Equal(encode(meta.MultipartUploadInfo{DestPlacement: meta.PlacementRule{Name: "default-placement"}})), "Squid's version 2")
		e := denc.NewEncoder()
		meta.MultipartUploadInfo{DestPlacement: meta.PlacementRule{Name: "default-placement"}, CksumType: uint16(uc.Type), CksumFlags: uc.Flags}.Encode(e, denc.Tentacle)
		c.Edit(extraPoolName, "", metaOID(rec, "k", up.ID), func(o *cephstate.Object) { o.Data = e.Bytes() })
		got, err := s.GetUpload(ctx, rec, key, up.ID)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Checksum).To(BeZero(), "Squid's DECODE_START(2) reads no checksum field (rgw_common.h:1527-1540 at v19.2.7)")
		Expect(got.Placement).To(Equal(meta.PlacementRule{Name: "default-placement"}))
	})

	It("creates an upload on Squid for a checksum type rgw-go does not compute, keeping none, as Squid's radosgw ignores the algorithm", cephtest.On(denc.Squid), func(ctx SpecContext) {
		up, err := s.CreateUpload(ctx, rec, key, op.UploadParams{
			Owner: initiator, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
			Checksum: op.UploadChecksum{Type: cksum.XXH3, Flags: cksum.FlagComposite},
		})
		Expect(err).NotTo(HaveOccurred())
		Expect(up.Checksum).To(BeZero())
		Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID)).Data).To(Equal(encode(meta.MultipartUploadInfo{DestPlacement: meta.PlacementRule{Name: "default-placement"}})), "Squid's version 2")
	})

	DescribeTable("refuses on Tentacle a checksum type rgw-go does not compute with InvalidArgument, writing nothing", cephtest.On(denc.Tentacle),
		func(ctx SpecContext, t cksum.Type) {
			s2 := openPutStore(ctx, c, denc.Tentacle, nil, now)
			_, err := s2.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, Attrs: attrsWithACL(initiator), Checksum: op.UploadChecksum{Type: t, Flags: cksum.FlagComposite}})
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(c.Object(extraPoolName, "", oid)).To(BeNil())
			Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero())
		},
		Entry("type 9, main's md5, past a v20.2.4 radosgw's table", cksum.Type(9)),
		Entry("xxh3, which rgw-go does not compute", cksum.XXH3),
	)

	It("writes nothing when no extra pool resolves", func(ctx SpecContext) {
		editRoot(c, meta.ZoneInfoOID(putZoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) {
			z.PlacementPools = map[string]meta.ZonePlacementInfo{"other": z.PlacementPools["default-placement"]}
		})
		s2 := openPutStore(ctx, c, cephlink.Release(), nil, now)
		gone := testBucket(putBucketID, 11)
		gone.Info.PlacementRule = meta.PlacementRule{Name: "gone"}
		_, err := s2.CreateUpload(ctx, gone, key, op.UploadParams{Owner: initiator, Attrs: attrsWithACL(initiator)})
		Expect(err).To(MatchError(op.ErrUnknown), "get_obj_head_ref's -EIO")
		Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero())
	})

	It("answers NoSuchUpload, naming the pool, when the data-extra pool is missing, which it does not create", func(ctx SpecContext) {
		editStoredPlacement(c, func(pi *meta.ZonePlacementInfo) { pi.DataExtraPool = cephsite.NoPool })
		s = openPutStore(ctx, c, cephlink.Release(), nil, now)
		_, err := s.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, Attrs: attrsWithACL(initiator)})
		Expect(err).To(MatchError(op.ErrNoSuchUpload), "docs/differences.md, \"No bootstrap\": radosgw creates the pool and the upload")
		Expect(err.Error()).To(ContainSubstring(cephsite.NoPool.Name))
		Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero())
	})
})
