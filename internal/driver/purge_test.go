//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // generate_fake_tag's digest
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// shortPages lists a bucket of its store at most n entries a page.
type shortPages struct {
	op.BucketStore
	n int
}

func (p shortPages) ListObjects(ctx context.Context, rec *op.BucketRecord, l op.ListObjectsParams) (op.ListObjectsResult, error) {
	l.MaxKeys = min(l.MaxKeys, p.n)
	return p.BucketStore.ListObjects(ctx, rec, l)
}

var _ = Describe("PurgeBypassGC", cephtest.CheckCluster, func() {
	const zgID = "zg-ceph-objectstore"
	var (
		c      *site
		s      *driver.Store
		rec    *op.BucketRecord
		bodies map[string][]byte
	)
	createBucket := func(ctx context.Context, name string) *op.BucketRecord {
		GinkgoHelper()
		r, err := s.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: initiator, Zonegroup: zgID,
			Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs:     attrsWithACL(initiator), Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		return r
	}
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		s = openPutStore(ctx, c, cephlink.Release(), map[string]string{"rgw_gc_max_concurrent_io": "2", "rgw_cache_enabled": "false"},
			time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC))
		// Every tag, tail prefix and upload id distinct, so objects never
		// share a tail by accident of a fixed random source.
		var n atomic.Int64
		s.SetRandForTest(func(k int) string {
			return (fmt.Sprintf("R%dR", n.Add(1)) + strings.Repeat("x", k))[:k]
		})
		bodies = map[string][]byte{}
		rec = createBucket(ctx, "b")
	})
	AfterEach(func() { settle(s) })

	headOID := func(r *op.BucketRecord, name string) string { return r.Info.Bucket.Marker + "_" + name }
	putObject := func(ctx context.Context, r *op.BucketRecord, name string, size int) {
		GinkgoHelper()
		body := bytes.Repeat([]byte(name[:1]), size)
		_, err := s.PutObject(ctx, r, meta.ObjKey{Name: name}, bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(size)})
		Expect(err).NotTo(HaveOccurred())
		bodies[r.Info.Bucket.Name+"/"+name] = body
		settle(s)
	}
	// putRawHead stores a head without a manifest and its index entry, as a
	// head a gateway wrote whole once was.
	putRawHead := func(r *op.BucketRecord, name string, data []byte) {
		c.Put(testDataPool, "", headOID(r, name), data)
		seedIndexEntry(c, rookIndexPool, indexShardOID(r, name), entry(name, uint64(len(data))))
	}
	// tailOIDs lists name's stripes past its head, from its manifest.
	tailOIDs := func(ctx context.Context, r *op.BucketRecord, name string) []string {
		GinkgoHelper()
		st, err := s.StatObject(ctx, r, meta.ObjKey{Name: name})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Manifest).NotTo(BeNil(), name)
		stripes, err := st.Manifest.Stripes()
		Expect(err).NotTo(HaveOccurred())
		var oids []string
		for _, sp := range stripes {
			if oid := sp.OID(); oid != headOID(r, name) {
				oids = append(oids, oid)
			}
		}
		Expect(oids).NotTo(BeEmpty(), "%s has tails", name)
		return oids
	}
	// dataObjects lists the data pool's objects named under r's marker.
	dataObjects := func(r *op.BucketRecord) []string {
		oids := []string{}
		for oid := range c.Objects(testDataPool, "") {
			if strings.HasPrefix(oid, r.Info.Bucket.Marker+"_") {
				oids = append(oids, oid)
			}
		}
		return oids
	}
	gcOIDs := func() []string { return chainOIDs(allGCEntries(c)) }
	gcTags := func() []string {
		var tags []string
		for _, e := range allGCEntries(c) {
			tags = append(tags, e.Tag)
		}
		return tags
	}
	// indexKeys lists the plain entries of r's index shards that are stored
	// as existing, so a listing's own repair of a stale entry cannot stand in
	// for the purge's. A removed head's entry stays behind as not existing,
	// pending under the prepare's tag, as delete_obj_aio leaves it.
	indexKeys := func(r *op.BucketRecord) []string {
		GinkgoHelper()
		settle(s)
		keys := []string{}
		for oid, o := range c.Objects(rookIndexPool, "") {
			if base := ".dir." + r.Info.Bucket.ID; oid != base && !strings.HasPrefix(oid, base+".") {
				continue
			}
			for k := range o.Omap {
				if en, ok := c.Entry(rookIndexPool, "", oid, k); ok && !strings.HasPrefix(k, "\x80") && en.Exists {
					keys = append(keys, k)
				}
			}
		}
		return keys
	}
	listedKeys := func(ctx context.Context, r *op.BucketRecord) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, r, op.ListObjectsParams{MaxKeys: 1000})
		Expect(err).NotTo(HaveOccurred())
		keys := []string{}
		for _, e := range res.Entries {
			keys = append(keys, e.Key.Name)
		}
		return keys
	}
	readBack := func(ctx context.Context, r *op.BucketRecord, name string) []byte {
		GinkgoHelper()
		st, err := s.PrefetchObject(ctx, r, meta.ObjKey{Name: name})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), name)
		var out bytes.Buffer
		Expect(s.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &out)).To(Succeed(), name)
		return out.Bytes()
	}
	copyObject := func(ctx context.Context, from *op.BucketRecord, src string, to *op.BucketRecord, dst string) {
		GinkgoHelper()
		st, err := s.PrefetchObject(ctx, from, meta.ObjKey{Name: src})
		Expect(err).NotTo(HaveOccurred())
		_, err = s.CopyObject(ctx, st, to, meta.ObjKey{Name: dst}, op.CopyParams{Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		bodies[to.Info.Bucket.Name+"/"+dst] = bodies[from.Info.Bucket.Name+"/"+src]
		settle(s)
	}
	initUpload := func(ctx context.Context, r *op.BucketRecord, name string) *op.Upload {
		GinkgoHelper()
		up, err := s.CreateUpload(ctx, r, meta.ObjKey{Name: name}, op.UploadParams{
			Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
		})
		Expect(err).NotTo(HaveOccurred())
		return up
	}
	putPart := func(ctx context.Context, up *op.Upload, n, size int) string {
		GinkgoHelper()
		res, err := s.PutPart(ctx, up, n, bytes.NewReader(bytes.Repeat([]byte("p"), size)), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(size)})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		return res.ETag
	}
	// runAdmin runs o over the driver's env for an identity holding
	// buckets=*.
	runAdmin := func(ctx context.Context, o op.Op) error {
		admin := meta.NewUserInfo()
		admin.UserID = meta.UserID{ID: "admin"}
		return op.Run(ctx, o, &op.Request{Env: s.Env(), Identity: op.Identity{
			User: &admin, Owner: meta.UserOwner(admin.UserID), OpMask: op.OpTypeAll, Caps: meta.Caps{"buckets": meta.CapAll},
		}})
	}

	It("releases every tail directly, the first object's and a multipart object's included, and leaves no GC entry", func(ctx SpecContext) {
		putObject(ctx, rec, "big1", 9<<20)
		putObject(ctx, rec, "big2", 9<<20)
		putObject(ctx, rec, "small", 10)
		putRawHead(rec, "raw", []byte("x"))
		done := initUpload(ctx, rec, "done")
		etag := putPart(ctx, done, 1, 5<<20)
		_, err := s.Complete(ctx, done, []op.CompletePart{{Number: 1, ETag: etag}})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		up := initUpload(ctx, rec, "mp")
		putPart(ctx, up, 1, 5<<20)

		Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
		settle(s)
		Expect(gcTags()).To(ConsistOf(up.ID), "the aborted upload's parts go to GC under the upload id, as abort_multiparts sends them")
		Expect(dataObjects(rec)).To(ConsistOf(append([]string{headOID(rec, "raw")}, gcOIDs()...)),
			"an object without a manifest is the ordinary purge's; the aborted parts wait for GC")
		Expect(indexKeys(rec)).To(ConsistOf("raw"))
		Expect(listedKeys(ctx, rec)).To(ConsistOf("raw"), "the listing the ordinary purge makes next")
		_, err = s.GetBucket(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred(), "the bucket itself is the ordinary purge's")
	})

	It("keeps at most rgw_gc_max_concurrent_io deletes in flight", func(ctx SpecContext) {
		for i := range 6 {
			putObject(ctx, rec, fmt.Sprintf("o%d", i), 13<<20)
		}
		var inFlight, peak atomic.Int32
		// The first delete waits for a second, and both for a third that must
		// not come.
		full := sync.OnceFunc(func() {
			defer GinkgoRecover()
			Eventually(peak.Load).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeNumerically(">=", 2))
			Consistently(peak.Load).WithTimeout(200 * time.Millisecond).WithPolling(time.Millisecond).Should(BeNumerically("==", 2))
		})
		hook := func(*cephstate.Object) {
			n := inFlight.Add(1)
			for p := peak.Load(); n > p && !peak.CompareAndSwap(p, n); p = peak.Load() {
			}
			full()
			inFlight.Add(-1)
		}
		for i := range 6 {
			name := fmt.Sprintf("o%d", i)
			for _, oid := range append(tailOIDs(ctx, rec, name), headOID(rec, name)) {
				c.BeforeWrite(testDataPool, "", oid, hook)
			}
		}
		Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
		Expect(peak.Load()).To(BeNumerically("==", 2), "the bound is reached and never passed")
		Expect(dataObjects(rec)).To(BeEmpty())
	})

	It("counts a tail stripe already gone as deleted, as the garbage collector counts it", func(ctx SpecContext) {
		putObject(ctx, rec, "big", 9<<20)
		c.Remove(testDataPool, "", tailOIDs(ctx, rec, "big")[0])
		Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
		Expect(dataObjects(rec)).To(BeEmpty())
		Expect(indexKeys(rec)).To(BeEmpty())
	})

	It("stops at a failed delete, keeps the failed object's head, and returns the failure", func(ctx SpecContext) {
		putObject(ctx, rec, "big", 9<<20)
		tails := tailOIDs(ctx, rec, "big")
		c.FailNextWrite(testDataPool, "", tails[1], syscall.EPERM)
		Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(MatchError(op.ErrAccessDenied))
		Expect(c.Object(testDataPool, "", headOID(rec, "big"))).NotTo(BeNil(), "a retry walks the object again")
		Expect(indexKeys(rec)).To(ConsistOf("big"))

		Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed(), "the retry counts the released stripe as gone")
		Expect(dataObjects(rec)).To(BeEmpty())
		Expect(indexKeys(rec)).To(BeEmpty())
		Expect(listedKeys(ctx, rec)).To(BeEmpty())
	})

	It("issues nothing more once its context ends, keeping the head of an object whose tails it did not finish", func(ctx SpecContext) {
		putObject(ctx, rec, "big", 13<<20)
		tails := tailOIDs(ctx, rec, "big")
		pctx, cancel := context.WithCancel(ctx)
		defer cancel()
		c.BeforeWrite(testDataPool, "", tails[0], func(*cephstate.Object) {
			c.BeforeWrite(testDataPool, "", tails[0], nil)
			cancel()
		})
		Expect(s.PurgeBypassGC(pctx, heldAs(rec))).To(MatchError(context.Canceled))
		Expect(c.Object(testDataPool, "", headOID(rec, "big"))).NotTo(BeNil(), "the head waits for every tail")
		Expect(indexKeys(rec)).To(ConsistOf("big"))

		Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
		Expect(dataObjects(rec)).To(BeEmpty())
	})

	Describe("the head removal", func() {
		var head, shard string
		BeforeEach(func(ctx SpecContext) {
			putObject(ctx, rec, "big", 9<<20)
			head, shard = headOID(rec, "big"), indexShardOID(rec, "big")
		})
		// entry is big's index entry as stored.
		entry := func() rgwcls.DirEntry {
			GinkgoHelper()
			settle(s)
			en, ok := c.Entry(rookIndexPool, "", shard, "big")
			Expect(ok).To(BeTrue(), "big's index entry")
			return en
		}
		retried := func(ctx context.Context) {
			GinkgoHelper()
			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed(), "the retry")
			Expect(dataObjects(rec)).To(BeEmpty())
			Expect(indexKeys(rec)).To(BeEmpty())
			Expect(listedKeys(ctx, rec)).To(BeEmpty())
		}

		It("cancels its index change when it fails, so the object stays listed for a retry", func(ctx SpecContext) {
			c.FailNextWrite(testDataPool, "", head, syscall.EPERM)
			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(MatchError(op.ErrAccessDenied))
			Expect(c.Object(testDataPool, "", head)).NotTo(BeNil())
			en := entry()
			Expect(en.Exists).To(BeTrue(), "the entry is not completed as removed, as radosgw's delete_obj_aio completes it")
			Expect(en.PendingMap).To(BeEmpty(), "the prepare is canceled")
			Expect(listedKeys(ctx, rec)).To(ConsistOf("big"))
			retried(ctx)
		})
		It("counts a head already gone as removed", func(ctx SpecContext) {
			c.BeforeWrite(testDataPool, "", head, func(*cephstate.Object) {
				c.BeforeWrite(testDataPool, "", head, nil)
				c.Remove(testDataPool, "", head)
			})
			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed(), "where radosgw's drain answers its ENOENT")
			Expect(dataObjects(rec)).To(BeEmpty())
			Expect(indexKeys(rec)).To(BeEmpty())
			Expect(listedKeys(ctx, rec)).To(BeEmpty())
			retried(ctx)
		})
		It("leaves its index change pending when it times out, for the listing to check", func(ctx SpecContext) {
			c.FailNextWrite(testDataPool, "", head, syscall.ETIMEDOUT)
			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(MatchError(op.ErrRequestTimedOut))
			Expect(c.Object(testDataPool, "", head)).NotTo(BeNil())
			en := entry()
			Expect(en.Exists).To(BeTrue())
			Expect(en.PendingMap).To(HaveLen(1), "the prepare stays pending, neither completed nor canceled")
			retried(ctx)
		})
	})

	DescribeTable("removes a bucket whose versioning was ever enabled or that has object lock through the admin op, every object and upload with it, whatever their retention or legal hold",
		func(ctx SpecContext, flags uint32, edit func(*op.RemoveBucketAdmin)) {
			putObject(ctx, rec, "big", 9<<20)
			bigTails := tailOIDs(ctx, rec, "big")
			c.Edit(testDataPool, "", headOID(rec, "big"), func(held *cephstate.Object) {
				held.Xattrs[meta.AttrObjectRetention] = encode(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: time.Date(2100, 1, 1, 0, 0, 0, 0, time.UTC)})
				held.Xattrs[meta.AttrObjectLegalHold] = encode(meta.ObjectLegalHold{Status: "ON"})
			})
			putObject(ctx, rec, "small", 10)
			up := initUpload(ctx, rec, "mp")
			putPart(ctx, up, 1, 5<<20)
			cur, err := s.GetBucket(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
			cur.Info.Flags |= flags
			Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())

			o := op.NewRemoveBucketAdmin()
			o.Bucket = "b"
			edit(o)
			Expect(runAdmin(ctx, o)).To(Succeed())
			settle(s)
			_, err = s.GetBucket(ctx, "", "b")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			for _, name := range []string{"big", "small"} {
				Expect(c.Object(testDataPool, "", headOID(rec, name))).To(BeNil(), "%s's head", name)
			}
			Expect(gcOIDs()).To(ContainElements(dataObjects(rec)), "every stripe left is queued for the GC")
			if o.BypassGC {
				Expect(gcOIDs()).NotTo(ContainElements(bigTails), "big's tails released directly")
				for _, oid := range bigTails {
					Expect(c.Object(testDataPool, "", oid)).To(BeNil(), oid)
				}
			}
		},
		Entry("purge-objects, versioning enabled", uint32(meta.BucketVersioned), func(o *op.RemoveBucketAdmin) { o.PurgeObjects = true }),
		Entry("purge-objects, versioning suspended", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), func(o *op.RemoveBucketAdmin) { o.PurgeObjects = true }),
		Entry("purge-objects, object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled), func(o *op.RemoveBucketAdmin) { o.PurgeObjects = true }),
		Entry("bypass-gc, versioning enabled", uint32(meta.BucketVersioned), func(o *op.RemoveBucketAdmin) { o.BypassGC = true }),
		Entry("bypass-gc, versioning suspended", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), func(o *op.RemoveBucketAdmin) { o.BypassGC = true }),
		Entry("bypass-gc, object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled), func(o *op.RemoveBucketAdmin) { o.BypassGC = true }),
		Entry("purge-objects, object lock without versioning, which radosgw never writes and purges as unversioned", uint32(meta.BucketObjLockEnabled), func(o *op.RemoveBucketAdmin) { o.PurgeObjects = true }),
		Entry("bypass-gc, object lock without versioning, which radosgw never writes and purges as unversioned", uint32(meta.BucketObjLockEnabled), func(o *op.RemoveBucketAdmin) { o.BypassGC = true }),
	)

	It("fails on a bucket without index objects, as read_stats fails", func(ctx SpecContext) {
		nx := testBucket("zone-ceph-objectstore.4156.99", 0)
		nx.Info.Layout.Current.Layout.Type = meta.IndexIndexless
		Expect(s.PurgeBypassGC(ctx, heldAs(nx))).To(MatchError(op.ErrNoSuchBucket))
	})

	DescribeTable("releases the tails under the tag radosgw's refcount holds them by, allowed into a full pool's reserve, and removes the head unguarded",
		func(ctx SpecContext, edit func(head *cephstate.Object, firstTail string) string) {
			putObject(ctx, rec, "big", 9<<20)
			tails := tailOIDs(ctx, rec, "big")
			var want string
			c.Edit(testDataPool, "", headOID(rec, "big"), func(o *cephstate.Object) { want = edit(o, tails[0]) })
			c.ResetCounters()
			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
			for _, oid := range tails {
				w := c.LastWrite(testDataPool, "", oid)
				Expect(w.Flags()).To(Equal(radosclient.OpFlagFullTry), oid)
				Expect(w.Steps()).To(HaveLen(1), oid)
				Expect(execIn(w, 0, "put", refcount.DecodePutOp)).To(Equal(refcount.PutOp{Tag: want, ImplicitRef: true}), oid)
			}
			w := c.LastWrite(testDataPool, "", headOID(rec, "big"))
			Expect(w.Flags()).To(Equal(radosclient.OpFlagNone), "delete_obj_aio sets no flags")
			Expect(w.Steps()).To(HaveLen(1), "no guard")
			Expect(execIn(w, 0, "obj_remove", rgwcls.DecodeObjRemoveOp).KeepAttrPrefixes).To(BeEmpty())
			Expect(dataObjects(rec)).To(BeEmpty())

			settle(s)
			writes := c.WritesTo(rookIndexPool, "", indexShardOID(rec, "big"))
			Expect(writes).To(HaveLen(2), "the prepare and delete_obj_index's completion")
			prep := execIn(writes[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
			Expect(prep.Op).To(Equal(rgwcls.OpDel))
			Expect(prep.Tag).NotTo(BeEmpty(), "UpdateIndex::prepare's random tag")
			comp := execIn(writes[1], 2, "bucket_complete_op", rgwcls.DecodeCompleteOp)
			Expect(comp.Op).To(Equal(rgwcls.OpDel))
			Expect(comp.Tag).To(BeEmpty(), "an UpdateIndex never prepared")
			Expect(comp.Ver).To(Equal(rgwcls.EntryVer{Pool: -1, Epoch: 0}))
			en, ok := c.Entry(rookIndexPool, "", indexShardOID(rec, "big"), "big")
			Expect(ok).To(BeTrue())
			Expect(en.Exists).To(BeFalse())
			Expect(en.PendingMap).To(HaveLen(1), "the prepare stays pending, as radosgw leaves it, for the listing to clear")
		},
		Entry("the tail tag first", func(head *cephstate.Object, _ string) string {
			head.Xattrs[meta.AttrTailTag] = []byte("tail-tag\x00")
			return "tail-tag\x00"
		}),
		Entry("the idtag without a tail tag", func(head *cephstate.Object, _ string) string {
			delete(head.Xattrs, meta.AttrTailTag)
			head.Xattrs[meta.AttrIDTag] = []byte("id-tag\x00")
			return "id-tag\x00"
		}),
		Entry("the tag get_obj_state fakes without either", func(head *cephstate.Object, firstTail string) string {
			delete(head.Xattrs, meta.AttrTailTag)
			delete(head.Xattrs, meta.AttrIDTag)
			sum := md5.Sum(append(slices.Clone(head.Xattrs[meta.AttrManifest]), head.Xattrs[meta.AttrETag]...)) //nolint:gosec // generate_fake_tag's digest
			return firstTail + "_" + hex.EncodeToString(sum[:]) + "\x00"
		}),
	)

	Describe("tails another object shares", func() {
		var other *op.BucketRecord
		BeforeEach(func(ctx SpecContext) {
			other = createBucket(ctx, "other")
			putObject(ctx, rec, "big", 9<<20)
		})
		It("leaves another bucket's copy readable when the source's bucket goes first, and frees the stripes with the copy", func(ctx SpecContext) {
			shared := tailOIDs(ctx, rec, "big")
			copyObject(ctx, rec, "big", other, "copy")
			Expect(tailOIDs(ctx, other, "copy")).To(Equal(shared), "the copy shares the source's tails")

			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
			Expect(dataObjects(rec)).To(ConsistOf(shared), "the source's head is gone, the shared tails stay")
			Expect(readBack(ctx, other, "copy")).To(Equal(bodies["b/big"]))

			Expect(s.PurgeBypassGC(ctx, heldAs(other))).To(Succeed())
			Expect(dataObjects(rec)).To(BeEmpty(), "the last holder's release removes the stripes")
			Expect(dataObjects(other)).To(BeEmpty())
			Expect(gcOIDs()).To(BeEmpty())
		})
		It("leaves the source readable when the copy's bucket goes first", func(ctx SpecContext) {
			shared := tailOIDs(ctx, rec, "big")
			copyObject(ctx, rec, "big", other, "copy")

			Expect(s.PurgeBypassGC(ctx, heldAs(other))).To(Succeed())
			Expect(dataObjects(other)).To(BeEmpty())
			Expect(readBack(ctx, rec, "big")).To(Equal(bodies["b/big"]))

			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
			for _, oid := range shared {
				Expect(c.Object(testDataPool, "", oid)).To(BeNil(), oid)
			}
		})
		It("releases a tail two objects of the bucket share once for each", func(ctx SpecContext) {
			copyObject(ctx, rec, "big", rec, "twin")
			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
			Expect(dataObjects(rec)).To(BeEmpty())
			Expect(gcOIDs()).To(BeEmpty())
		})
		It("leaves a copy of a multipart object readable", func(ctx SpecContext) {
			up := initUpload(ctx, rec, "mp")
			etag := putPart(ctx, up, 1, 5<<20)
			_, err := s.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: etag}})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			bodies["b/mp"] = bytes.Repeat([]byte("p"), 5<<20)
			copyObject(ctx, rec, "mp", other, "copy")

			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
			Expect(readBack(ctx, other, "copy")).To(Equal(bodies["b/mp"]))
		})
	})

	Describe("on a versioned bucket", func() {
		putVersion := func(ctx context.Context, name, instance string, size int) {
			GinkgoHelper()
			body := bytes.Repeat([]byte(name[:1]), size)
			_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: name, Instance: instance}, bytes.NewReader(body),
				op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(size)})
			Expect(err).NotTo(HaveOccurred(), "%s version %q", name, instance)
			settle(s)
		}
		// setFlags sets flags on b, with a bucket quota of its own that lifts
		// the period's limit of seven objects.
		setFlags := func(ctx context.Context, flags uint32) {
			GinkgoHelper()
			cur, err := s.GetBucket(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
			cur.Info.Flags |= flags
			cur.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
			Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())
			rec, err = s.GetBucket(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
		}
		deleteKey := func(ctx context.Context, key meta.ObjKey) {
			GinkgoHelper()
			_, err := s.DeleteObject(ctx, rec, key, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred(), "the delete of %s version %q", key.Name, key.Instance)
			settle(s)
		}
		versionHeadOID := func(name, instance string) string {
			return rec.Info.Bucket.Marker + "_" + meta.ObjKey{Name: name, Instance: instance}.OID()
		}
		// versionTails lists the stripes past the head of name's version.
		versionTails := func(ctx context.Context, name, instance string) []string {
			GinkgoHelper()
			st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: name, Instance: instance})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Manifest).NotTo(BeNil(), "%s version %q", name, instance)
			stripes, err := st.Manifest.Stripes()
			Expect(err).NotTo(HaveOccurred())
			var oids []string
			for _, sp := range stripes {
				if oid := sp.OID(); oid != versionHeadOID(name, instance) {
					oids = append(oids, oid)
				}
			}
			Expect(oids).NotTo(BeEmpty(), "%s version %q has tails", name, instance)
			return oids
		}
		// leftovers lists the omap keys of rec's index shards but an entry, plain
		// or a version's instance entry, stored as not existing under a pending
		// removal, which the bypass-gc pass's removal of a head leaves as
		// delete_obj_aio leaves it and the bucket's removal takes with its
		// shards: every list and OLH entry, and every entry that exists. A
		// version whose head the pass removed keeps its instance entry so, as
		// the replay of its unlink finds no head and sends no index op.
		leftovers := func() []string {
			keys := []string{}
			for oid, o := range c.Objects(rookIndexPool, "") {
				if base := ".dir." + rec.Info.Bucket.ID; oid != base && !strings.HasPrefix(oid, base+".") {
					continue
				}
				for k := range o.Omap {
					if en, ok := c.Entry(rookIndexPool, "", oid, k); ok && !strings.HasPrefix(k, "\x801001_") && !en.Exists && len(en.PendingMap) > 0 {
						continue
					}
					keys = append(keys, k)
				}
			}
			return keys
		}
		// emptyIndex checks that rec lists nothing, keeps no entry leftovers
		// counts, and that logs, the spec's log, records no failed index
		// completion.
		emptyIndex := func(ctx context.Context, logs *gbytes.Buffer) {
			GinkgoHelper()
			settle(s)
			res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 1000})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Entries).To(BeEmpty(), "the listing with versions")
			Expect(leftovers()).To(BeEmpty(), "no list, instance or OLH entry, but those the bypass-gc pass leaves marked gone")
			Expect(string(logs.Contents())).NotTo(ContainSubstring("completion failed"))
		}
		// inPages is s's Env, its listings in pages of n in place of the purge's
		// 1000, whose entries it would remove one after another.
		inPages := func(n int) *op.Env {
			env := s.Env()
			env.Buckets = shortPages{env.Buckets, n}
			return env
		}
		captureLogs := func() *gbytes.Buffer {
			logs := gbytes.NewBuffer()
			DeferCleanup(driver.CaptureLog(logs))
			return logs
		}

		It("releases a version's tails directly and leaves its OLH, its markers and the null version to the ordinary purge, which empties the index", func(ctx SpecContext) {
			logs := captureLogs()
			putObject(ctx, rec, "pre", 9<<20)
			preTails := tailOIDs(ctx, rec, "pre")
			putObject(ctx, rec, "k", 9<<20)
			nullTails := tailOIDs(ctx, rec, "k")
			setFlags(ctx, meta.BucketVersioned)
			putVersion(ctx, "k", "v1", 9<<20)
			v1Tails := versionTails(ctx, "k", "v1")
			putVersion(ctx, "k", "v2", 10)
			deleteKey(ctx, meta.ObjKey{Name: "k"})
			putVersion(ctx, "m", "m1", 10)
			setFlags(ctx, meta.BucketVersionsSuspended)
			deleteKey(ctx, meta.ObjKey{Name: "m"})
			shard := indexShardOID(rec, "k")
			c.ResetCounters()

			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed(), "an OLH head is skipped, not refused")
			settle(s)
			for _, oid := range append(slices.Clone(v1Tails), preTails...) {
				Expect(c.Object(testDataPool, "", oid)).To(BeNil(), "%s released directly", oid)
			}
			Expect(c.Object(testDataPool, "", headOID(rec, "pre"))).To(BeNil(), "the pre-versioning object's head")
			Expect(c.Object(testDataPool, "", versionHeadOID("k", "v1"))).To(BeNil(), "v1's head")
			en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k", Instance: "v1"})
			Expect(ok).To(BeTrue(), "v1's instance entry, which delete_obj_aio's completion leaves under the prepare's tag")
			Expect([]any{en.Exists, len(en.PendingMap)}).To(Equal([]any{false, 1}))
			Expect(c.Writes(testDataPool, "", headOID(rec, "k"))).To(BeZero(), "k's OLH head, holding the null version, untouched")
			Expect(c.Writes(testDataPool, "", headOID(rec, "m"))).To(BeZero(), "m's OLH head, under its null delete marker, untouched")
			for _, oid := range nullTails {
				Expect(c.Object(testDataPool, "", oid)).NotTo(BeNil(), "%s, the null version's, left", oid)
			}
			Expect(gcOIDs()).To(BeEmpty())

			Expect(op.PurgeObjects(ctx, s.Env(), heldAs(rec))).To(Succeed())
			emptyIndex(ctx, logs)
			Expect(dataObjects(rec)).To(ConsistOf(nullTails), "every head gone, the null version's tails left for the GC")
			Expect(gcOIDs()).To(ConsistOf(nullTails), "the null version's tails queued, v1's released before and so not queued")
			Expect(s.DeleteBucket(ctx, rec)).To(Succeed(), "no BucketNotEmpty")
		})

		It("is followed by an ordinary purge that leaves no version behind when its pages end on a key's versions", func(ctx SpecContext) {
			logs := captureLogs()
			setFlags(ctx, meta.BucketVersioned)
			for i := range 23 {
				putVersion(ctx, "k", fmt.Sprintf("v%04d", i), 1)
			}
			putVersion(ctx, "z", "z1", 1)

			Expect(op.PurgeObjects(ctx, inPages(20), heldAs(rec))).To(Succeed())
			emptyIndex(ctx, logs)
			Expect(dataObjects(rec)).To(BeEmpty())
			Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
		})

		// k's list entries name instance entries that are gone and its data
		// is not, so its versions list but each removal answers NoSuchKey;
		// m's names sort after k's on k's shard, so the listing reaches them
		// past k.
		It("is followed by an ordinary purge that steps past a key holding more than a page of versions it cannot remove", func(ctx SpecContext) {
			setFlags(ctx, meta.BucketVersioned)
			shard := indexShardOID(rec, "k")
			for i := range 21 {
				en := rgwcls.NewDirEntry()
				en.Key = rgwcls.ObjKey{Name: "k", Instance: fmt.Sprintf("orphan%04d", i)}
				en.Flags, en.VersionedEpoch, en.Exists = rgwcls.FlagVer, uint64(2+i), true
				c.PutEntry(rookIndexPool, "", shard, rgwcls.ListIndexKey(en.Key, en.VersionedEpoch), en)
				c.Put(testDataPool, "", versionHeadOID("k", en.Key.Instance), nil)
			}
			var later []string
			for i := 0; len(later) < 3; i++ {
				if name := fmt.Sprintf("m%d", i); indexShardOID(rec, name) == shard {
					later = append(later, name)
					putVersion(ctx, name, "v1", 1)
				}
			}

			Expect(op.PurgeObjects(ctx, inPages(20), heldAs(rec))).To(Succeed())
			settle(s)
			for _, name := range later {
				Expect(c.Object(testDataPool, "", versionHeadOID(name, "v1"))).To(BeNil(), "%s's version, past k", name)
			}
			res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, AllowUnordered: true, MaxKeys: 5000})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Entries).To(HaveLen(21))
			Expect(res.Entries).To(HaveEach(HaveField("Key.Name", "k")), "only k's versions left")
			Expect(s.DeleteBucket(ctx, rec)).To(MatchError(op.ErrBucketNotEmpty))
		})

		It("leaves the tails a version shares with a copy in another bucket to the copy", func(ctx SpecContext) {
			other := createBucket(ctx, "other")
			setFlags(ctx, meta.BucketVersioned)
			putVersion(ctx, "k", "v1", 9<<20)
			shared := versionTails(ctx, "k", "v1")
			copyObject(ctx, rec, "k", other, "copy")
			Expect(tailOIDs(ctx, other, "copy")).To(Equal(shared), "the copy shares v1's tails")

			Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
			settle(s)
			Expect(c.Object(testDataPool, "", versionHeadOID("k", "v1"))).To(BeNil(), "v1's head")
			for _, oid := range shared {
				Expect(c.Object(testDataPool, "", oid)).NotTo(BeNil(), "%s, which the copy still holds", oid)
			}
			Expect(readBack(ctx, other, "copy")).To(Equal(bytes.Repeat([]byte("k"), 9<<20)))
		})
	})

	It("removes a bucket through the admin op on both paths", func(ctx SpecContext) {
		purged := createBucket(ctx, "purged")
		putObject(ctx, purged, "big", 9<<20)
		purgedTails := tailOIDs(ctx, purged, "big")
		bypassed := createBucket(ctx, "bypassed")
		putObject(ctx, bypassed, "big", 9<<20)

		o := op.NewRemoveBucketAdmin()
		o.Bucket, o.PurgeObjects = "purged", true
		Expect(runAdmin(ctx, o)).To(Succeed())
		settle(s)
		Expect(gcOIDs()).To(ContainElements(purgedTails), "the ordinary purge queues the tails for GC")

		o = op.NewRemoveBucketAdmin()
		o.Bucket, o.BypassGC = "bypassed", true // no purge-objects: bypass-gc purges anyway
		Expect(runAdmin(ctx, o)).To(Succeed())
		settle(s)
		Expect(dataObjects(bypassed)).To(BeEmpty())
		Expect(gcOIDs()).NotTo(ContainElement(HavePrefix(bypassed.Info.Bucket.Marker + "_")))

		for _, name := range []string{"purged", "bypassed"} {
			_, err := s.GetBucket(ctx, "", name)
			Expect(err).To(MatchError(op.ErrNoSuchBucket), name)
		}
	})
})
