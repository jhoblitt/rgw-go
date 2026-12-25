package driver_test

import (
	"context"
	"maps"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// extraPoolName is the data-extra pool of the zone seedRookZone seeds for the
// store "ceph-objectstore"; its objects are in no namespace.
const extraPoolName = "ceph-objectstore.rgw.buckets.non-ec"

// metaOID is the RADOS name of the meta object of upload id of key in rec's
// bucket.
func metaOID(rec *op.BucketRecord, key, id string) string {
	return rec.Info.Bucket.Marker + "__multipart_" + key + "." + id + ".meta"
}

// metaIndexKey is the index key of that meta object.
func metaIndexKey(key, id string) string { return "_multipart_" + key + "." + id + ".meta" }

// initiator is the fixture bucket's owner, alice, under a name of its own:
// naming put_test.go's alice from a file ordered before ownerbuckets_test.go
// stretches that variable's span over the local alice there, which govet's
// shadow check reports.
var initiator = meta.UserOwner(meta.UserID{ID: "alice"})

// attrsWithACL is an attr set holding owner's default ACL, with the display
// name "Alice".
func attrsWithACL(owner meta.Owner) map[string][]byte {
	return map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, "Alice"))}
}

// seedMeta stores what radosgw's CreateMultipartUpload leaves for upload id
// of key in rec's bucket: in the data-extra pool, the meta object holding the
// Squid encoding of the multipart_upload_info naming dest, with attrs and,
// when v is not nil, v as its cls_version xattr; and on the shard of key, its
// MultiMeta index entry, prepared and completed through the rgw class.
func seedMeta(ctx context.Context, c cluster, rec *op.BucketRecord, key, id string, dest meta.PlacementRule, attrs map[string][]byte, v *version.ObjVersion) {
	GinkgoHelper()
	oid := metaOID(rec, key, id)
	data := encode(meta.MultipartUploadInfo{DestPlacement: dest})
	xattrs := maps.Clone(attrs)
	if v != nil {
		xattrs = withVersion(attrs, meta.ObjVersion(*v))
	}
	c.store(extraPoolName, "", oid, &stored{Data: data, Xattrs: xattrs})
	obj := c.stored(extraPoolName, "", oid)
	p, err := c.Pool(ctx, rookIndexPool, "")
	Expect(err).NotTo(HaveOccurred())
	shard := indexShardOID(rec, key)
	idx := rgwcls.ObjKey{Name: metaIndexKey(key, id)}
	w := radosclient.NewWriteOp()
	rgwcls.BucketPrepareOp(w, rgwcls.PrepareOp{Op: rgwcls.OpAdd, Key: idx, Tag: "_seed"}, denc.Squid)
	_, err = p.Write(ctx, shard, w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
	w = radosclient.NewWriteOp()
	rgwcls.BucketCompleteOp(w, rgwcls.CompleteOp{
		Op: rgwcls.OpAdd, Key: idx, Tag: "_seed", Ver: rgwcls.EntryVer{Pool: c.PoolID(extraPoolName), Epoch: 1},
		Meta: rgwcls.DirEntryMeta{Category: rgwcls.CategoryMultiMeta, Size: uint64(len(data)), Mtime: obj.Mtime},
	}, denc.Squid)
	_, err = p.Write(ctx, shard, w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
}
