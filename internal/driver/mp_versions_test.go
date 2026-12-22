package driver_test

import (
	"bytes"
	"context"
	"maps"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// The search for the version that names an upload's parts, which an abort or a
// completion makes once some completion has locked the upload
// (docs/differences.md, "CompleteMultipartUpload finishes an earlier completion
// of its upload instead of writing it again").
var _ = Describe("the search of a key's versions for an upload's parts", func() {
	const suspended = uint32(meta.BucketVersioned | meta.BucketVersionsSuspended)
	var (
		c   *fakerados.Cluster
		ac  *aroundCluster
		s   *driver.Store
		rec *op.BucketRecord
	)
	open := func(ctx context.Context, rel denc.Release, flags uint32) {
		GinkgoHelper()
		at := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
		c = newPutCluster()
		c.SetClock(func() time.Time { return at })
		ac = &aroundCluster{Cluster: c}
		var err error
		s, err = driver.Open(ctx, ac, conf(map[string]string{"rgw_cache_enabled": "false"}), driver.Options{Release: &rel})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(s.Close)
		driver.SetClock(s, func() time.Time { return at })
		s.SetRandForTest(fixedRand(putPrefix))
		rec = testBucket(putBucketID, 11)
		rec.Info.Flags |= flags
	}
	upload := func(ctx context.Context) (*op.Upload, []op.CompletePart) {
		GinkgoHelper()
		up, err := s.CreateUpload(ctx, rec, plainKey, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		body := bytes.Repeat([]byte("a"), 5<<20)
		r, err := s.PutPart(ctx, up, 1, bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		return up, []op.CompletePart{{Number: 1, ETag: `"` + r.ETag + `"`}}
	}
	metaObject := func(up *op.Upload) *fakerados.Object {
		return c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		// Tentacle's radosgw creates an indexless bucket without shard objects
		// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L456-L458 at v20.2.4).
		DescribeTable("reads no index on an indexless bucket without shard objects, on "+rel.String(),
			func(ctx SpecContext, flags uint32) {
				open(ctx, rel, flags)
				rec.Info.Layout.Current.Layout.Type = meta.IndexIndexless
				seedRecordInstance(c, rec)
				rejected := func() (*op.Upload, []op.CompletePart) {
					GinkgoHelper()
					up, parts := upload(ctx)
					_, err := s.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: strings.Repeat("0", 32)}})
					Expect(err).To(MatchError(op.ErrInvalidPart))
					Expect(metaObject(up).Xattrs).To(HaveKey("lock.RGWCompleteMultipart"), "the next request searches")
					return up, parts
				}
				up, parts := rejected()
				_, err := s.Complete(ctx, up, parts)
				Expect(err).NotTo(HaveOccurred(), "the corrected completion")
				settle(s)
				Expect(metaObject(up)).To(BeNil())

				s.SetRandForTest(fixedRand(secondPrefix))
				up, _ = rejected()
				Expect(s.Abort(ctx, up)).To(Succeed())
				settle(s)
				Expect(metaObject(up)).To(BeNil())
				Expect(chainOIDs(allGCEntries(c))).To(ContainElement(partHeadOID("k."+up.ID, 1)))
			},
			Entry("never versioned", uint32(0)),
			Entry("suspended", suspended),
			Entry("versioned", uint32(meta.BucketVersioned)),
		)

		Describe("a version only an instance entry names, on "+rel.String(), func() {
			var up *op.Upload
			// The version zz is completed from up, whose meta object outlives it
			// with no record, and loses its list entry; v1 to v4 are written
			// over it, whose instance entries sort before its own.
			BeforeEach(func(ctx SpecContext) {
				open(ctx, rel, uint32(meta.BucketVersioned))
				seedShards(c, rec)
				seedRecordInstance(c, rec)
				var parts []op.CompletePart
				up, parts = upload(ctx)
				oid := metaOID(rec, "k", up.ID)
				before := *metaObject(up)
				before.Xattrs, before.Omap = maps.Clone(before.Xattrs), maps.Clone(before.Omap)
				zz := *up
				zz.Key.Instance = "zz"
				_, err := s.Complete(ctx, &zz, parts)
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				c.Put(extraPoolName, "", oid, before.Data)
				o := c.Object(extraPoolName, "", oid)
				o.Xattrs, o.Omap, o.Mtime = before.Xattrs, before.Omap, before.Mtime
				lockedOnce(c, oid)
				for _, id := range []string{"v1", "v2", "v3", "v4"} {
					_, err = s.PutObject(ctx, rec, meta.ObjKey{Name: "k", Instance: id}, strings.NewReader(id), op.PutParams{Attrs: attrsWithACL(initiator), Size: 2})
					Expect(err).NotTo(HaveOccurred())
				}
				settle(s)
				shard := indexShardOID(rec, "k")
				en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k", Instance: "zz"})
				Expect(ok).To(BeTrue())
				listKey := rgwcls.ListIndexKey(en.Key, en.VersionedEpoch)
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(listKey))
				pool, err := c.Pool(ctx, rookIndexPool, "")
				Expect(err).NotTo(HaveOccurred())
				w := radosclient.NewWriteOp()
				w.OmapRmKeys([]string{listKey})
				_, err = pool.Write(ctx, shard, w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
			})
			kept := func() {
				GinkgoHelper()
				settle(s)
				Expect(metaObject(up)).NotTo(BeNil(), "the upload stays")
				Expect(allGCEntries(c)).To(BeEmpty())
				Expect(c.Object(testDataPool, "", partHeadOID("k."+up.ID, 1))).NotTo(BeNil())
			}

			It("is found past the first page of instance entries", func(ctx SpecContext) {
				DeferCleanup(driver.SetVersionInstancesPageForTest, driver.SetVersionInstancesPageForTest(2))
				Expect(s.Abort(ctx, up)).To(MatchError(op.ErrNoSuchUpload))
				kept()
			})

			It("keeps the parts when the instance entries cannot be listed", func(ctx SpecContext) {
				ac.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
					if callsMethod(o.Steps(), "bi_list") {
						return &radosclient.Error{Errno: int32(syscall.EIO), Op: "read"}
					}
					return nil
				})
				err := s.Abort(ctx, up)
				Expect(err).To(HaveOccurred())
				Expect(err).NotTo(MatchError(op.ErrNoSuchUpload))
				kept()
			})
		})
	}
})
