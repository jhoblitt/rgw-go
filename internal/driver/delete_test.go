//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"crypto/md5" //nolint:gosec // generate_fake_tag's digest
	"encoding/hex"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// deleteTag is the tag a delete prepares under, append_rand_alpha's "_" and
// 31 characters, which the PUT fixture's random source fixes.
const deleteTag = "_" + putPrefix

var _ = Describe("DeleteObject", cephtest.CheckCluster, func() {
	var (
		c       *site
		s       *driver.Store
		rec     *op.BucketRecord
		key     meta.ObjKey
		mtime   time.Time
		body    []byte
		headOID string
		tail    string
		shard   string
	)
	// setup opens the store and writes k, 6 MiB with one tail, under
	// the write tag tx-put, then forgets the ops that took.
	setup := func(ctx context.Context) {
		GinkgoHelper()
		s = openPutStore(ctx, c, cephlink.Release(), nil, mtime)
		_, err := s.PutObject(ctx, rec, key, bytes.NewReader(body), op.PutParams{
			Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(attrsOwner, "Alice"))},
			Size:  int64(len(body)), Tag: "tx-put",
		})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		c.ResetCounters()
	}
	indexWrites := func() []cephstate.Sent {
		GinkgoHelper()
		settle(s)
		return c.WritesTo(rookIndexPool, "", shard)
	}
	gcEntries := func() []rgwcls.GCObjInfo {
		return c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", driver.GCShardForTest(s, "tx-put\x00")))
	}
	BeforeEach(func(ctx SpecContext) {
		// A fraction of a second, which the S3 conditions drop.
		mtime = time.Date(2026, 10, 5, 12, 0, 0, 250_000_000, time.UTC)
		c = newPutSite(ctx)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		key = meta.ObjKey{Name: "k"}
		body = bytes.Repeat([]byte("d"), 6<<20)
		headOID = putBucketID + "_k"
		tail = tailOID(putPrefix, 1)
		shard = indexShardOID(rec, "k")
	})

	It("deletes with radosgw's stat, prepare, guarded remove, complete_del and GC enqueue", func(ctx SpecContext) {
		setup(ctx)
		epoch := c.Object(testDataPool, "", headOID).Version
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().To(Succeed())
		Expect(c.Reads(testDataPool, "", headOID)).To(Equal(1), "one get_obj_state")
		Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
		w := c.LastWrite(testDataPool, "", headOID)
		Expect(w.Flags()).To(Equal(radosclient.OpFlagFullTry), "ioctx.set_pool_full_try, rgw_rados.cc:5943")
		steps := w.Steps()
		Expect(steps).To(HaveLen(2))
		Expect(steps[0]).To(Equal(&radosclient.CmpXattrStep{Name: "user.rgw.idtag", Op: radosclient.CmpEQ, Value: []byte("tx-put\x00")}),
			"prepare_atomic_modification's guard, rgw_rados.cc:6508-6513")
		Expect(execIn(w, 1, "obj_remove", rgwcls.DecodeObjRemoveOp).KeepAttrPrefixes).To(Equal([]string{"user.rgw.olh."}), "remove_rgw_head_obj")
		_, stamped := w.Mtime()
		Expect(stamped).To(BeFalse())

		writes := indexWrites()
		Expect(writes).To(HaveLen(2), "the prepare and complete_del")
		prep := execIn(writes[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
		Expect(prep.Op).To(Equal(rgwcls.OpDel))
		Expect(prep.Tag).To(Equal(deleteTag), "the removal sets no write tag: UpdateIndex::prepare's append_rand_alpha, rgw_rados.cc:7087-7093")
		comp := execIn(writes[1], 2, "bucket_complete_op", rgwcls.DecodeCompleteOp)
		Expect(comp.Op).To(Equal(rgwcls.OpDel))
		Expect(comp.Tag).To(Equal(deleteTag))
		Expect(comp.Ver.Pool).To(Equal(c.PoolID(testDataPool)))
		Expect(w.Op.Version).To(BeNumerically(">", epoch))
		Expect(comp.Ver.Epoch).To(Equal(w.Op.Version), "the remove's version")
		Expect(comp.Meta).To(Equal(rgwcls.DirEntryMeta{Category: rgwcls.CategoryNone, Mtime: mtime}), "cls_obj_complete_del: the removed object's mtime")
		_, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeFalse())
		Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeZero())

		entries := gcEntries()
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Tag).To(Equal("tx-put\x00"), "complete_atomic_modification under the tail tag")
		Expect(entries[0].Chain).To(Equal([]rgwcls.GCObj{{Pool: c.Place(testDataPool, "").String(), Key: rgwcls.ObjKey{Name: tail}}}))
		Expect(c.Object(testDataPool, "", tail)).NotTo(BeNil(), "tails wait for the GC worker")
	})

	DescribeTable("takes a key naming the null version for the plain key, removing its head and its plain index entry",
		func(ctx SpecContext) {
			setup(ctx)
			Expect(s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: "null"}, op.DeleteParams{})).Error().To(Succeed())
			Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
			writes := indexWrites()
			Expect(writes).To(HaveLen(2), "the prepare and complete_del")
			Expect(execIn(writes[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp).Key).To(Equal(rgwcls.ObjKey{Name: "k"}),
				"delete_obj clears the null instance, rgw_rados.cc:5768-5770 at v19.2.6, :6456-6458 at v20.2.4")
			Expect(execIn(writes[1], 2, "bucket_complete_op", rgwcls.DecodeCompleteOp).Key).To(Equal(rgwcls.ObjKey{Name: "k"}))
			_, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeFalse())
			Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeZero())
		},
		Entry("on Squid", cephtest.On(denc.Squid)),
		Entry("on Tentacle", cephtest.On(denc.Tentacle)),
	)
	It("adjusts the quota cache by one object and the accounted size", func(ctx SpecContext) {
		setup(ctx)
		Expect(driver.CachedBucketStatsForTest(s, rec)).To(Equal(op.Stats{Size: 6 << 20, SizeRounded: 6 << 20, NumObjects: 1}), "the PUT")
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().To(Succeed())
		Expect(driver.CachedBucketStatsForTest(s, rec)).To(Equal(op.Stats{}), "update_stats(-1, 0, accounted_size), rgw_rados.cc:5984")
	})

	It("removes a compressed object's original size from the quota cache", func(ctx SpecContext) {
		setup(ctx)
		ci := meta.NewCompressionInfo()
		ci.Type, ci.OrigSize = "zlib", 2<<20
		c.Edit(testDataPool, "", headOID, func(o *cephstate.Object) { o.Xattrs[meta.AttrCompression] = encode(ci) })
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().To(Succeed())
		Expect(driver.CachedBucketStatsForTest(s, rec)).To(Equal(op.Stats{Size: 4 << 20, SizeRounded: 4 << 20}),
			"accounted_size is the compression's orig_size, not the stored size")
	})

	It("queues nothing for an object held in its head", func(ctx SpecContext) {
		s = openPutStore(ctx, c, cephlink.Release(), nil, mtime)
		_, err := s.PutObject(ctx, rec, key, bytes.NewReader([]byte("small")), op.PutParams{Size: 5, Tag: "tx-put"})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().To(Succeed())
		Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
		Expect(gcEntries()).To(BeEmpty())
	})

	It("answers NoSuchKey for a missing head without touching the index", func(ctx SpecContext) {
		setup(ctx)
		missing := meta.ObjKey{Name: "missing"}
		Expect(s.DeleteObject(ctx, rec, missing, op.DeleteParams{})).Error().To(MatchError(op.ErrNoSuchKey))
		Expect(c.Reads(testDataPool, "", putBucketID+"_missing")).To(Equal(1))
		Expect(c.Writes(rookIndexPool, "", indexShardOID(rec, "missing"))).To(BeZero(), "rgw_rados.cc:5903-5912: ENOENT before the prepare")
	})

	It("leaves a pending index entry whose head is gone to the listing", func(ctx SpecContext) {
		setup(ctx)
		staleShard := indexShardOID(rec, "stale")
		stale := entry("stale", 1)
		// A pending op past the 120 s tag timeout, which the class drops.
		stale.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{State: rgwcls.PendingModify, Timestamp: mtime.Add(-time.Hour), Op: uint8(rgwcls.OpDel)}}}
		seedIndexEntry(c, rookIndexPool, staleShard, stale)
		Expect(s.DeleteObject(ctx, rec, meta.ObjKey{Name: "stale"}, op.DeleteParams{})).Error().To(MatchError(op.ErrNoSuchKey))
		Expect(c.Writes(rookIndexPool, "", staleShard)).To(BeZero())
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"k"}), "check_disk_state finds no head")
		Eventually(func() bool {
			_, ok := c.Entry(rookIndexPool, "", staleShard, "stale")
			return ok
		}).Should(BeFalse(), "its CEPH_RGW_REMOVE suggestion")
	})

	It("completes the delete when the head vanished between the stat and the remove", func(ctx SpecContext) {
		setup(ctx)
		s.ForgetOrdersForTest()
		var last uint64
		c.BeforeWrite(testDataPool, "", headOID, func(o *cephstate.Object) {
			last = o.Version
			c.Remove(testDataPool, "", headOID)
		})
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().To(Succeed(), "ENOENT from the remove is success, rgw_rados.cc:5955-5967")
		writes := indexWrites()
		Expect(writes).To(HaveLen(3), "the prepare, the completion that finding nothing has withdrawn, and the one in its place")
		Expect(writes[1].Op.Sent).To(BeZero())
		comp := settledIn(writes[2])
		Expect(comp.Op).To(Equal(rgwcls.OpDel))
		Expect(last).NotTo(BeZero())
		Expect(comp.Ver.Pool).To(Equal(c.PoolID(testDataPool)))
		reply := c.LastWrite(testDataPool, "", headOID).Op.Version
		Expect(reply).To(BeNumerically(">", last), "that of the removal before it")
		Expect(comp.Ver.Epoch).To(Equal(reply), "the version the failed remove's ENOENT reply carries")
		Expect(gcEntries()).To(HaveLen(1), "complete_atomic_modification runs on ENOENT too")
		Expect(driver.CachedBucketStatsForTest(s, rec).NumObjects).To(BeZero())
	})

	It("cancels at the entry's version, not radosgw's -1:0, and reports the race when another write replaced the data underneath", func(ctx SpecContext) {
		setup(ctx)
		was, _ := c.Entry(rookIndexPool, "", shard, "k")
		c.BeforeWrite(testDataPool, "", headOID, func(o *cephstate.Object) {
			o.Xattrs[meta.AttrIDTag], o.Xattrs[meta.AttrETag], o.Mtime = []byte("tx-racer\x00"), []byte("racer"), mtime.Add(time.Second)
		})
		_, err := s.DeleteObject(ctx, rec, key, op.DeleteParams{})
		Expect(err).To(MatchError(op.ErrConcurrentModification), "ECANCELED; the op answers 204 (rgw_op.cc:5302-5304)")
		writes := indexWrites()
		Expect(writes).To(HaveLen(2), "the prepare and the cancel")
		cancel := settledIn(writes[1])
		Expect(cancel.Op).To(Equal(rgwcls.OpCancel))
		Expect(cancel.Tag).To(Equal(deleteTag))
		Expect(cancel.Ver).To(Equal(was.Ver))
		Expect(c.Object(testDataPool, "", headOID)).NotTo(BeNil(), "the racer's object stands")
		Expect(gcEntries()).To(BeEmpty())
		Expect(driver.CachedBucketStatsForTest(s, rec).NumObjects).To(BeEquivalentTo(1), "the quota cache is left alone")
	})

	It("keeps Squid's guard on Tentacle, so a replacement made after the read stands", func(ctx SpecContext) {
		setup(ctx)
		c.BeforeWrite(testDataPool, "", headOID, func(o *cephstate.Object) {
			o.Xattrs[meta.AttrIDTag], o.Xattrs[meta.AttrETag] = []byte("tx-racer\x00"), []byte(md5hex("replacement"))
			o.Data, o.Mtime = []byte("replacement"), mtime.Add(time.Second)
		})
		_, err := s.DeleteObject(ctx, rec, key, op.DeleteParams{IfMatch: `"` + md5hex(body) + `"`})
		Expect(err).To(MatchError(op.ErrConcurrentModification), "v20.2.4 sends no guard and would remove the replacement (docs/differences.md)")
		Expect(c.Object(testDataPool, "", headOID).Data).To(Equal([]byte("replacement")))
		writes := indexWrites()
		Expect(writes).To(HaveLen(2))
		Expect(settledIn(writes[1]).Op).To(Equal(rgwcls.OpCancel))
		Expect(gcEntries()).To(BeEmpty(), "the tails the delete read are not queued")
	})

	It("compares only the absence of a write tag for a head whose tag radosgw would fake, and queues its tails under the fake tag", func(ctx SpecContext) {
		setup(ctx)
		c.Edit(testDataPool, "", headOID, func(head *cephstate.Object) {
			delete(head.Xattrs, meta.AttrIDTag)
			delete(head.Xattrs, meta.AttrTailTag)
		})
		head := c.Object(testDataPool, "", headOID)
		sum := md5.Sum(append(slices.Clone(head.Xattrs[meta.AttrManifest]), head.Xattrs[meta.AttrETag]...))
		fake := tail + "_" + hex.EncodeToString(sum[:]) + "\x00"
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().To(Succeed())
		w := c.LastWrite(testDataPool, "", headOID)
		Expect(w.Steps()).To(HaveLen(2), "radosgw sends no cmpxattr: need_guard is false for a fake tag, rgw_rados.cc:6493-6495")
		Expect(w.Steps()[0]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrIDTag, Op: radosclient.CmpEQ}), "a lock written since would have given the head a tag")
		execIn(w, 1, "obj_remove", rgwcls.DecodeObjRemoveOp)
		entries := c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", driver.GCShardForTest(s, fake)))
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Tag).To(Equal(fake), "generate_fake_tag, rgw_rados.cc:6052-6083")
		Expect(entries[0].Chain).To(Equal([]rgwcls.GCObj{{Pool: c.Place(testDataPool, "").String(), Key: rgwcls.ObjKey{Name: tail}}}))
	})

	It("leaves the pending entry alone when the remove times out", func(ctx SpecContext) {
		setup(ctx)
		c.FailNextWrite(testDataPool, "", headOID, syscall.ETIMEDOUT)
		_, err := s.DeleteObject(ctx, rec, key, op.DeleteParams{})
		Expect(err).To(MatchError(op.ErrRequestTimedOut))
		Consistently(func() int { return c.Writes(rookIndexPool, "", shard) }).WithTimeout(50*time.Millisecond).Should(Equal(1),
			"the prepare only: neither complete_del nor cancel, rgw_rados.cc:5951-5954")
		en, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect(en.PendingMap).To(HaveLen(1), "the listing's check_disk_state reconciles it")
		Expect(gcEntries()).To(BeEmpty())
		Expect(driver.CachedBucketStatsForTest(s, rec).NumObjects).To(BeEquivalentTo(1))
	})

	It("refuses a delete of an object modified after x-amz-delete-if-unmodified-since, and checks it in the op otherwise", func(ctx SpecContext) {
		setup(ctx)
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{UnmodifiedSince: mtime.Add(-time.Second)})).Error().To(MatchError(op.ErrPreconditionFailed))
		Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero(), "refused before the prepare")
		Expect(c.Writes(testDataPool, "", headOID)).To(BeZero())
		since := mtime.Truncate(time.Second)
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{UnmodifiedSince: since})).Error().To(Succeed(), "the same second")
		w := c.LastWrite(testDataPool, "", headOID)
		Expect(execIn(w, 0, "obj_check_mtime", rgwcls.DecodeCheckMtimeOp)).To(Equal(rgwcls.CheckMtimeOp{Mtime: since, Type: rgwcls.MtimeLE}),
			"appended before prepare_atomic_modification's guard, rgw_rados.cc:5874 and :5914; S3 requests compare in whole seconds")
		Expect(w.Steps()[1]).To(BeAssignableToTypeOf(&radosclient.CmpXattrStep{}))
		execIn(w, 2, "obj_remove", rgwcls.DecodeObjRemoveOp)
	})

	It("cancels when the object changed after the stat under x-amz-delete-if-unmodified-since, and answers for its new time", func(ctx SpecContext) {
		setup(ctx)
		c.BeforeWrite(testDataPool, "", headOID, func(o *cephstate.Object) { o.Mtime = mtime.Add(time.Hour) })
		_, err := s.DeleteObject(ctx, rec, key, op.DeleteParams{Again: permitted, UnmodifiedSince: mtime})
		Expect(err).To(MatchError(op.ErrPreconditionFailed), "after obj_check_mtime's ECANCELED")
		Expect(c.Object(testDataPool, "", headOID)).NotTo(BeNil())
		Expect(settledIn(indexWrites()[1]).Op).To(Equal(rgwcls.OpCancel))
	})

	DescribeTable("refuses a delete whose conditions fail before touching the index",
		func(ctx SpecContext, p func() op.DeleteParams) {
			setup(ctx)
			Expect(s.DeleteObject(ctx, rec, key, p())).Error().To(MatchError(op.ErrPreconditionFailed))
			Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero())
			Expect(c.Object(testDataPool, "", headOID)).NotTo(BeNil())
		},
		Entry("If-Match naming another ETag on Tentacle", cephtest.On(denc.Tentacle), func() op.DeleteParams { return op.DeleteParams{IfMatch: `"nope"`} }),
		Entry("If-Match naming another ETag on Squid, as Tentacle", cephtest.On(denc.Squid), func() op.DeleteParams { return op.DeleteParams{IfMatch: `"nope"`} }),
		Entry("x-amz-if-match-size on Tentacle", cephtest.On(denc.Tentacle), func() op.DeleteParams { return op.DeleteParams{IfMatchSize: new(uint64(1))} }),
		Entry("x-amz-if-match-size on Squid, as Tentacle", cephtest.On(denc.Squid), func() op.DeleteParams { return op.DeleteParams{IfMatchSize: new(uint64(1))} }),
		Entry("x-amz-if-match-last-modified-time on Tentacle", cephtest.On(denc.Tentacle), func() op.DeleteParams {
			return op.DeleteParams{IfMatchLastModified: mtime.Add(time.Second)}
		}),
		Entry("x-amz-if-match-last-modified-time on Squid, as Tentacle", cephtest.On(denc.Squid), func() op.DeleteParams {
			return op.DeleteParams{IfMatchLastModified: mtime.Add(time.Second)}
		}),
		Entry("x-amz-delete-if-unmodified-since on Tentacle", cephtest.On(denc.Tentacle), func() op.DeleteParams {
			return op.DeleteParams{UnmodifiedSince: mtime.Add(-time.Second)}
		}),
	)

	DescribeTable("honors the three match headers with Tentacle's checks, guarded on both releases",
		func(ctx SpecContext) {
			setup(ctx)
			size := uint64(len(body))
			p := op.DeleteParams{
				IfMatch: `"` + md5hex(body) + `"`, IfMatchSize: &size, IfMatchLastModified: mtime.Add(500 * time.Millisecond),
				UnmodifiedSince: mtime.Add(time.Hour),
			}
			Expect(s.DeleteObject(ctx, rec, key, p)).Error().To(Succeed())
			w := c.LastWrite(testDataPool, "", headOID)
			Expect(w.Steps()).To(HaveLen(4))
			Expect(execIn(w, 0, "obj_check_mtime", rgwcls.DecodeCheckMtimeOp)).To(Equal(rgwcls.CheckMtimeOp{Mtime: p.UnmodifiedSince, Type: rgwcls.MtimeLE}))
			Expect(execIn(w, 1, "obj_check_mtime", rgwcls.DecodeCheckMtimeOp)).To(Equal(rgwcls.CheckMtimeOp{Mtime: p.IfMatchLastModified, Type: rgwcls.MtimeEQ}),
				"cls_obj_check_mtime EQ for last-modified-match, rgw_rados.cc:6665-6668 at v20.2.4")
			Expect(w.Steps()[2]).To(Equal(&radosclient.CmpXattrStep{Name: "user.rgw.idtag", Op: radosclient.CmpEQ, Value: []byte("tx-put\x00")}),
				"Squid's guard, kept on Tentacle (docs/differences.md)")
			execIn(w, 3, "obj_remove", rgwcls.DecodeObjRemoveOp)
			Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
		},
		Entry("on Squid", cephtest.On(denc.Squid)),
		Entry("on Tentacle", cephtest.On(denc.Tentacle)),
	)

	It("passes If-Match: * for an existing object", func(ctx SpecContext) {
		setup(ctx)
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{IfMatch: "*"})).Error().To(Succeed())
		Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
	})

	DescribeTable("takes the unversioned path on a bucket whose flags hold others but not BUCKET_VERSIONED, which radosgw never writes",
		func(ctx SpecContext, flags uint32) {
			setup(ctx)
			rec.Info.Flags |= flags
			Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}),
				"delete_obj reads BUCKET_VERSIONED alone, rgw_rados.cc:5850 at v19.2.7")
			settle(s)
			Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
			_, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeFalse(), "the plain entry, removed")
			Expect(gcEntries()).To(HaveLen(1), "the tail queued")
		},
		Entry("BUCKET_VERSIONS_SUSPENDED", uint32(meta.BucketVersionsSuspended)),
		Entry("BUCKET_OBJ_LOCK_ENABLED", uint32(meta.BucketObjLockEnabled)),
	)

	It("refuses the expected state of an object that exists before it reads the head", func(ctx SpecContext) {
		setup(ctx)
		Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{Expect: &op.ObjectState{Exists: true}})).Error().To(MatchError(op.ErrNotImplemented))
		Expect(c.Reads(testDataPool, "", headOID)).To(BeZero())
		Expect(c.Object(testDataPool, "", headOID)).NotTo(BeNil())
		Expect(indexWrites()).To(BeEmpty())
	})

	It("refuses an object where none was expected, with nothing written, and answers a missing one NoSuchKey", func(ctx SpecContext) {
		setup(ctx)
		none := op.DeleteParams{Expect: &op.ObjectState{}}
		Expect(s.DeleteObject(ctx, rec, key, none)).Error().To(MatchError(op.ErrConcurrentModification))
		Expect(c.Object(testDataPool, "", headOID)).NotTo(BeNil())
		Expect(indexWrites()).To(BeEmpty())
		Expect(s.DeleteObject(ctx, rec, meta.ObjKey{Name: "missing"}, none)).Error().To(MatchError(op.ErrNoSuchKey))
	})

	Describe("with AssertEpoch", func() {
		It("asserts the head's version first on the removal's op, ahead of its conditions and guard", func(ctx SpecContext) {
			setup(ctx)
			st, err := s.StatObject(ctx, rec, key)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{UnmodifiedSince: mtime, AssertEpoch: st.Epoch})).Error().To(Succeed())
			w := c.LastWrite(testDataPool, "", headOID)
			Expect(w.Steps()).To(HaveLen(4))
			Expect(w.Steps()[0]).To(Equal(&radosclient.AssertVersionStep{Version: st.Epoch}), "the OSD checks it in the op that removes the head")
			execIn(w, 1, "obj_check_mtime", rgwcls.DecodeCheckMtimeOp)
			Expect(w.Steps()[2]).To(BeAssignableToTypeOf(&radosclient.CmpXattrStep{}))
			execIn(w, 3, "obj_remove", rgwcls.DecodeObjRemoveOp)
			Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
		})

		DescribeTable("fails the removal with ConcurrentModification when the head is not at that version, canceling the prepare and keeping the object, its entry and its count",
			func(ctx SpecContext, attrWrite bool, ahead uint64) {
				setup(ctx)
				st, err := s.StatObject(ctx, rec, key)
				Expect(err).NotTo(HaveOccurred())
				if attrWrite {
					Expect(s.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrPrefix + "x-amz-meta-a": []byte("on")}, nil)).To(Succeed())
					settle(s)
					c.ResetCounters()
				}
				_, err = s.DeleteObject(ctx, rec, key, op.DeleteParams{AssertEpoch: st.Epoch + ahead})
				Expect(err).To(MatchError(op.ErrConcurrentModification))
				Expect(err).NotTo(MatchError(op.ErrInvalidRange), "not FromRADOS's answer for ERANGE")
				writes := indexWrites()
				Expect(writes).To(HaveLen(2), "the prepare and the cancel")
				Expect(settledIn(writes[1]).Op).To(Equal(rgwcls.OpCancel))
				Expect(c.Object(testDataPool, "", headOID)).NotTo(BeNil())
				_, ok := c.Entry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue(), "the index entry stays")
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(1))
				Expect(driver.CachedBucketStatsForTest(s, rec).NumObjects).To(BeEquivalentTo(1), "the quota cache is left alone")
				Expect(gcEntries()).To(BeEmpty())
			},
			Entry("after an attr write since the read, ERANGE", true, uint64(0)),
			Entry("at a version ahead of the head's, EOVERFLOW", false, uint64(1)),
		)

		It("sends an S3 delete's op unchanged when zero", func(ctx SpecContext) {
			setup(ctx)
			Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{UnmodifiedSince: mtime})).Error().To(Succeed())
			steps := c.LastWrite(testDataPool, "", headOID).Steps()
			Expect(steps).To(HaveLen(3), "obj_check_mtime, the guard and obj_remove")
			Expect(steps).NotTo(ContainElement(BeAssignableToTypeOf(&radosclient.AssertVersionStep{})))
		})

		It("is refused on a versioned bucket before anything is read", func(ctx SpecContext) {
			setup(ctx)
			rec.Info.Flags |= meta.BucketVersioned
			Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{AssertEpoch: 1})).Error().To(MatchError(op.ErrNotImplemented))
			Expect(c.Reads(testDataPool, "", headOID)).To(BeZero())
			Expect(c.Object(testDataPool, "", headOID)).NotTo(BeNil())
		})
	})
})

var _ = Describe("checkDiskState's multipart-part sweep", cephtest.CheckCluster, func() {
	var (
		c     *site
		s     *driver.Store
		rec   *op.BucketRecord
		mtime time.Time
	)
	BeforeEach(func(ctx SpecContext) {
		mtime = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
		c = newPutSite(ctx)
		s = openPutStore(ctx, c, cephlink.Release(), nil, mtime)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
	})
	// partNameOnShard is the first of head.2~u.1, head.2~u.2, ... whose own
	// name hashes to head's shard when same, and to another when not.
	partNameOnShard := func(head string, same bool) string {
		for i := 1; ; i++ {
			name := fmt.Sprintf("%s.2~u.%d", head, i)
			if (shardOf(rec, name) == shardOf(rec, head)) == same {
				return name
			}
		}
	}
	// completeDels decodes the bucket_complete_op DELs among writes.
	completeDels := func(writes []cephstate.Sent) []rgwcls.CompleteOp {
		var out []rgwcls.CompleteOp
		for _, w := range writes {
			for _, st := range w.Steps() {
				if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_complete_op" {
					if c := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)); c.Op == rgwcls.OpDel {
						out = append(out, c)
					}
				}
			}
		}
		return out
	}
	// seedMultipartHead writes head, then gives it an explicit manifest with
	// one piece in the head and one in the multipart namespace, the shortest
	// way to name a part head (get_implicit_location puts a part's first
	// stripe there,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_obj_manifest.cc#L236-L239).
	// The head's entry is left pending, as when the completion's complete
	// did not land, and the part's entry sits where the part writer put it:
	// on the shard the HEAD's name hashes to, accounted in its header. It
	// returns the head's mtime.
	seedMultipartHead := func(ctx context.Context, head, part string) time.Time {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: head}, bytes.NewReader(bytes.Repeat([]byte("h"), 1<<20)), op.PutParams{
			Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(attrsOwner, "Alice"))}, Size: 1 << 20, Tag: "tx-mp",
		})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		headObj := meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: head}}
		m := meta.NewManifest()
		m.ExplicitObjs, m.ObjSize, m.Obj = true, 2<<20, headObj
		m.Objs = map[uint64]meta.ManifestPart{
			0:       {Loc: headObj, Size: 1 << 20},
			1 << 20: {Loc: meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: part, NS: meta.NSMultipart}}, Size: 1 << 20},
		}
		c.Edit(testDataPool, "", putBucketID+"_"+head, func(o *cephstate.Object) { o.Xattrs[meta.AttrManifest] = encode(m) })
		st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: head})
		Expect(err).NotTo(HaveOccurred())
		headShard := indexShardOID(rec, head)
		pending := entry(head, 1<<20)
		pending.Exists = false
		// A pending op inside the tag timeout: the listing's suggestion for
		// the head changes nothing, so only the sweep changes the shard.
		pending.PendingMap = []rgwcls.PendingEntry{{Tag: "tx-mp", Info: rgwcls.PendingInfo{State: rgwcls.PendingModify, Timestamp: time.Now(), Op: uint8(rgwcls.OpAdd)}}}
		c.PutEntry(rookIndexPool, "", headShard, head, pending)
		partEntry := entry("part", 1<<20)
		partEntry.Key.Name = meta.ObjKey{Name: part, NS: meta.NSMultipart}.IndexKeyName()
		seedIndexEntry(c, rookIndexPool, headShard, partEntry)
		h := c.Header(rookIndexPool, "", headShard)
		main := h.Stats[rgwcls.CategoryMain]
		main.NumEntries++
		main.TotalSize += 1 << 20
		main.TotalSizeRounded += 1 << 20
		main.ActualSize += 1 << 20
		h.Stats[rgwcls.CategoryMain] = main
		seedShardHeader(c, rookIndexPool, headShard, h)
		c.ResetCounters()
		return st.Mtime
	}

	// seedImplicitHead writes head, then gives it the manifest a completed
	// upload of parts 6 MiB parts leaves, striped at 4 MiB under the prefix
	// head.2~u, with no data in the head, and leaves the head's entry
	// pending. It returns the head's mtime and the parts' names.
	seedImplicitHead := func(ctx context.Context, head string, parts int) (time.Time, []string) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: head}, bytes.NewReader([]byte("x")), op.PutParams{Size: 1, Tag: "tx-mp"})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		headObj := meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: head}}
		m := meta.NewManifest()
		m.Obj, m.ObjSize, m.Prefix = headObj, uint64(parts)*(6<<20), head+".2~u"
		m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1, PartSize: 6 << 20, StripeMaxSize: 4 << 20}}
		m.TailPlacement = meta.BucketPlacement{Bucket: rec.Info.Bucket, PlacementRule: rec.Info.PlacementRule}
		c.Edit(testDataPool, "", putBucketID+"_"+head, func(obj *cephstate.Object) {
			obj.Data = nil
			obj.Xattrs[meta.AttrManifest] = encode(m)
		})
		st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: head})
		Expect(err).NotTo(HaveOccurred())
		pending := entry(head, uint64(parts)*(6<<20))
		pending.Exists = false
		pending.PendingMap = []rgwcls.PendingEntry{{Tag: "tx-mp", Info: rgwcls.PendingInfo{State: rgwcls.PendingModify, Timestamp: time.Now(), Op: uint8(rgwcls.OpAdd)}}}
		c.PutEntry(rookIndexPool, "", indexShardOID(rec, head), head, pending)
		c.ResetCounters()
		names := make([]string, parts)
		for i := range names {
			names[i] = fmt.Sprintf("%s.2~u.%d", head, i+1)
		}
		return st.Mtime, names
	}
	// delsByKey is every complete_op DEL sent to the bucket's shards: the
	// shards each index key's went to.
	delsByKey := func() map[string][]string {
		out := map[string][]string{}
		for i := range rec.Info.Layout.Current.Layout.Normal.NumShards {
			oid := rec.Info.IndexShardOID(rec.Info.Layout.Current, i)
			for _, d := range completeDels(c.WritesTo(rookIndexPool, "", oid)) {
				out[d.Key.Name] = append(out[d.Key.Name], oid)
			}
		}
		return out
	}
	// partKeys maps each part's index key to the shard its own name hashes to.
	partKeys := func(parts ...string) map[string][]string {
		out := map[string][]string{}
		for _, p := range parts {
			out[meta.ObjKey{Name: p, NS: meta.NSMultipart}.IndexKeyName()] = []string{indexShardOID(rec, p)}
		}
		return out
	}

	It("sends one complete_del per part of an implicit multipart manifest, on the shard each part's name hashes to", func(ctx SpecContext) {
		headMtime, parts := seedImplicitHead(ctx, "big", 3)
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"big"}))
		settle(s)
		Expect(delsByKey()).To(Equal(partKeys(parts...)), "each part's first stripe is in the multipart namespace; its other stripes are shadow (rgw_obj_manifest.cc:223-245)")
		for i := range rec.Info.Layout.Current.Layout.Normal.NumShards {
			for _, d := range completeDels(c.WritesTo(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, i))) {
				Expect(d.Ver).To(Equal(rgwcls.EntryVer{Pool: -1, Epoch: 0}))
				Expect(d.Meta.Mtime).To(BeTemporally("==", headMtime))
			}
		}
	})

	// sweepStore opens another Store as the Describe's own is opened.
	sweepStore := func(ctx context.Context) *driver.Store {
		GinkgoHelper()
		return openPutStore(ctx, c, cephlink.Release(), nil, mtime)
	}
	// reshardAll sets the reshard status of every shard of the bucket.
	reshardAll := func(ctx context.Context, status uint8) {
		GinkgoHelper()
		for _, o := range bucketShardOIDs(rec) {
			setReshardStatus(ctx, c, o, status)
		}
	}
	// listBig lists the bucket through st, which checks big's pending entry
	// and sweeps its parts.
	listBig := func(ctx context.Context, st *driver.Store) {
		GinkgoHelper()
		res, err := st.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"big"}))
	}
	// completeOpOf decodes the bucket_complete_op w sends.
	completeOpOf := func(w cephtap.Op) (rgwcls.CompleteOp, bool) {
		for _, st := range w.Steps() {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_complete_op" {
				return rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)), true
			}
		}
		return rgwcls.CompleteOp{}, false
	}
	// sweepDel reports whether w is a sweep's unprepared part DEL.
	sweepDel := func(w cephtap.Op) bool {
		co, ok := completeOpOf(w)
		return ok && co.Op == rgwcls.OpDel && co.Tag == "" && strings.HasPrefix(co.Key.Name, "_"+meta.NSMultipart+"_")
	}
	// completeSync sends y's awaited completion in a goroutine and returns
	// its answer.
	completeSync := func(ctx context.Context, y *driver.IndexOp) chan error {
		done := make(chan error, 1)
		go func() {
			done <- y.CompleteSync(ctx, rgwcls.EntryVer{Pool: 7, Epoch: 2}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		}()
		return done
	}

	It("waits a reshard out with one poller for the part completions every listing during it sends, queueing each part's once, and no goroutine more per part", func(ctx SpecContext) {
		const parts = 100
		seedImplicitHead(ctx, "big", parts)
		polls := reshardPolls(c)
		st := sweepStore(ctx)
		st.SetReshardWaitForTest(time.Hour)
		reshardAll(ctx, rgwcls.ReshardInProgress)
		logs := gbytes.NewBuffer()
		DeferCleanup(driver.CaptureLog(logs))
		stop := runStore(ctx, st)
		// retries counts the goroutines in a completion's retry.
		retries := func() int {
			buf := make([]byte, 1<<20)
			for {
				n := runtime.Stack(buf, true)
				if n < len(buf) {
					return strings.Count(string(buf[:n]), "(*completionManager).retry(")
				}
				buf = make([]byte, 2*len(buf))
			}
		}
		// The count also holds still while Run or a worker waits to be
		// scheduled, which would leave goroutines out of base, so it waits
		// first for every worker Run starts to log its start, and for the
		// control watches, which the control-watch worker registers from
		// goroutines of its own. A worker logs its start before it runs, so
		// the lifecycle workers its worker starts are left to the count
		// holding still. There are rgw_lc_max_worker of them, 3 in conf(),
		// inside the 4 of slack the bound below leaves beside the bucket's
		// retrier. Every goroutine a worker starts from its own fn shares that
		// slack, so a change that adds such goroutines, raises
		// rgw_lc_max_worker or tightens the bound must keep them inside it or
		// wait for them here.
		want := []string{`"msg":"all control watches registered"`}
		for _, name := range st.WorkerNamesForTest() {
			want = append(want, fmt.Sprintf(`"msg":"worker started","worker":%q`, name))
		}
		Eventually(func() []string {
			return slices.DeleteFunc(slices.Clone(want), func(line string) bool { return bytes.Contains(logs.Contents(), []byte(line)) })
		}).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeEmpty(), "Run's workers have started")
		Eventually(func() bool {
			n := runtime.NumGoroutine()
			time.Sleep(50 * time.Millisecond)
			return runtime.NumGoroutine() == n
		}).WithTimeout(soon).Should(BeTrue(), "and the goroutines they keep")
		base := runtime.NumGoroutine()
		for i := 1; i <= 3; i++ {
			listBig(ctx, st)
			// The retrier holds the first part's DEL in its wait, so a later
			// listing's copy of that one is queued again; every other copy
			// is the same request as one queued.
			queued := parts - 1
			if i > 1 {
				queued = parts
			}
			Eventually(st.PendingCompletionsForTest).WithTimeout(soon).Should(Equal(queued+1), "listing %d: the sweep's DELs, refused by the reshard, each part's once", i)
			Eventually(st.QueuedCompletionsForTest).WithTimeout(soon).Should(Equal(queued), "listing %d", i)
			Eventually(retries).WithTimeout(soon).Should(Equal(1), "listing %d: the bucket's one retrier", i)
			Eventually(runtime.NumGoroutine).WithTimeout(soon).Should(BeNumerically("<=", base+5), "listing %d: the first sends have ended, and no goroutine waits per part", i)
		}
		Consistently(polls).WithTimeout(100*time.Millisecond).Should(BeEquivalentTo(1), "the bucket's one retry polls the reshard status, and sleeps the wait")
		Expect(stop()).To(Succeed())
		Expect(st.PendingCompletionsForTest()).To(BeZero(), "Run's stop abandons the queued retries")
	})

	It("lets an OLH call to another key go once the reshard ends, while the part completions the listings during it sent still wait for their retry", func(ctx SpecContext) {
		const parts = 100
		seedImplicitHead(ctx, "big", parts)
		st := sweepStore(ctx)
		st.SetReshardWaitForTest(time.Hour)
		y := st.NewIndexOpForTest(rec, meta.ObjKey{Name: "zzz"}, "tag-zzz")
		Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		reshardAll(ctx, rgwcls.ReshardInProgress)
		polls := c.Record(cephtap.Reads, cephtap.Calls("get_bucket_resharding"))
		stop := runStore(ctx, st)
		for range 3 {
			listBig(ctx, st)
		}
		// A retrier whose first read finds the reshard over never sleeps. The
		// read comes before the count, which until the retrier takes a
		// completion to send counts that one too.
		Eventually(func() bool {
			return slices.ContainsFunc(polls.Ops(), func(o cephtap.Op) bool { return o.Sent > 0 && o.Err == nil })
		}).WithTimeout(soon).Should(BeTrue(), "the retrier's read of the reshard status answered, and the reshard still on")
		Eventually(st.QueuedCompletionsForTest).WithTimeout(soon).Should(BeNumerically(">=", parts-1), "the sweeps' DELs, refused and queued")
		reshardAll(ctx, rgwcls.ReshardNone)
		Eventually(completeSync(ctx, y)).WithTimeout(soon).Should(Receive(Succeed()), "no part's entry is zzz's")
		Expect(st.PendingCompletionsForTest()).To(BeNumerically(">=", parts), "the part DELs still wait for the bucket's retrier, asleep in its wait for the reshard")
		Expect(stop()).To(Succeed())
	})

	DescribeTable("sends the retry of a key a call waits on ahead of the part completions queued before it, once the reshard ends",
		func(ctx SpecContext, onFirstSend bool) {
			const parts = 300
			seedImplicitHead(ctx, "big", parts)
			st := sweepStore(ctx)
			// The first part's retry polls this often, and is given up after
			// a hundred polls, longer than the spec takes to the reshard's end.
			st.SetReshardWaitForTest(100 * time.Millisecond)
			k := meta.ObjKey{Name: "k"}
			x := st.NewIndexOpForTest(rec, k, "tag-x")
			Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			y := st.NewIndexOpForTest(rec, k, "tag-y")
			Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			reshardAll(ctx, rgwcls.ReshardInProgress)
			stop := runStore(ctx, st)
			listBig(ctx, st)
			Eventually(st.QueuedCompletionsForTest).WithTimeout(soon).Should(Equal(parts-1), "the sweep's DELs, all but the one the retrier holds")

			var first *cephtap.Gate
			if onFirstSend {
				first = c.On(cephtap.Writes, func(w cephtap.Op) bool { co, ok := completeOpOf(w); return ok && co.Tag == "tag-x" }).Hold()
			}
			var slow atomic.Bool
			c.Before(func(context.Context, cephtap.Op) {
				if slow.Load() {
					time.Sleep(10 * time.Millisecond)
				}
			}, cephtap.Writes, sweepDel)
			x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
			var done chan error
			if onFirstSend {
				held := first.Next(ctx)
				done = completeSync(ctx, y)
				Consistently(done).WithTimeout(100*time.Millisecond).ShouldNot(Receive(), "the call waits on x's first send, held")
				held.Send()
			}
			Eventually(st.QueuedCompletionsForTest).WithTimeout(soon).Should(Equal(parts), "x's completion, refused and queued after the parts'")
			if !onFirstSend {
				done = completeSync(ctx, y)
			}
			Consistently(done).WithTimeout(100*time.Millisecond).ShouldNot(Receive(), "the call waits for x's retry")

			slow.Store(true)
			reshardAll(ctx, rgwcls.ReshardNone)
			Eventually(done).WithTimeout(soon).Should(Receive(Succeed()))
			Expect(st.PendingCompletionsForTest()).To(BeNumerically(">", parts/2), "x's retry went ahead of the part DELs queued before it, each of which now takes 10 ms")
			Expect(stop()).To(Succeed())
		},
		Entry("a call that began waiting once the completion was queued", false),
		Entry("a call that began waiting on the completion's first send, which the reshard then refused", true),
	)

	It("holds no OLH call behind the part completions a listing's sweep sends, a call to an object named as a part included", func(ctx SpecContext) {
		_, parts := seedImplicitHead(ctx, "big", 3)
		st := sweepStore(ctx)
		sweep := c.On(cephtap.Writes, sweepDel).Times(len(parts)).Hold()
		listBig(ctx, st)
		Eventually(sweep.Held).WithTimeout(soon).Should(HaveLen(len(parts)), "the sweep's DELs, held in flight")
		y := st.NewIndexOpForTest(rec, meta.ObjKey{Name: parts[0]}, "tag-y")
		Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Eventually(completeSync(ctx, y)).WithTimeout(soon).Should(Receive(Succeed()),
			"the part's entry is in the multipart namespace, which no OLH call reads or writes, though its shard is found from the part's own name, the object's")
		sweep.Open()
		settle(st)
	})

	It("stops the sweep with a warning past its stripe bound, and the listing goes on", func(ctx SpecContext) {
		logs := gbytes.NewBuffer()
		DeferCleanup(driver.CaptureLog(logs))
		_, parts := seedImplicitHead(ctx, "big", 3)
		s.SetSweepLimitForTest(3)
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"big"}))
		settle(s)
		Expect(delsByKey()).To(Equal(partKeys(parts[:2]...)), "parts 1 and 2 lie in the first three stripes; part 3 stays in the index")
		Expect(logs).To(gbytes.Say(`could not walk the manifest for its multipart parts' index entries`))
		Expect(logs).To(gbytes.Say(`too many stripes`))
	})

	It("sends delete_obj_index's complete_del for every multipart stripe to the shard the part's own name hashes to", func(ctx SpecContext) {
		part := partNameOnShard("mp", false)
		headMtime := seedMultipartHead(ctx, "mp", part)
		partShard := indexShardOID(rec, part)
		headShard := indexShardOID(rec, "mp")
		partKey := meta.ObjKey{Name: part, NS: meta.NSMultipart}.IndexKeyName()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"mp"}), "the head is reconciled and kept")
		var dels []rgwcls.CompleteOp
		Eventually(func() []rgwcls.CompleteOp {
			dels = completeDels(c.WritesTo(rookIndexPool, "", partShard))
			return dels
		}).WithTimeout(soon).Should(HaveLen(1), "delete_obj_index, rgw_rados.cc:6033-6050")
		del := dels[0]
		Expect(del.Tag).To(BeEmpty(), "an UpdateIndex never prepared: its optag is empty")
		Expect(del.Ver).To(Equal(rgwcls.EntryVer{Pool: -1, Epoch: 0}))
		Expect(del.Key).To(Equal(rgwcls.ObjKey{Name: partKey}))
		Expect(del.Meta).To(Equal(rgwcls.DirEntryMeta{Category: rgwcls.CategoryNone, Mtime: headMtime.UTC()}), "cls_obj_complete_del: ent.meta.mtime = astate->mtime")
		Expect(del.RemoveObjs).To(BeEmpty())
		settle(s)
		Expect(completeDels(c.WritesTo(rookIndexPool, "", headShard))).To(BeEmpty(), "nothing is sent to the shard that holds the entry")
		_, ok := c.Entry(rookIndexPool, "", headShard, partKey)
		Expect(ok).To(BeTrue(),
			"radosgw's sweep misses the entry on a multi-shard bucket: 'not on disk, no action' on the wrong shard (cls_rgw.cc:1127-1140); bucket check reports it")
	})

	It("retires the entry when the part's name hashes to the shard that holds it", func(ctx SpecContext) {
		part := partNameOnShard("mp", true)
		seedMultipartHead(ctx, "mp", part)
		shard := indexShardOID(rec, "mp")
		partKey := meta.ObjKey{Name: part, NS: meta.NSMultipart}.IndexKeyName()
		before := c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries
		_, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() bool {
			_, ok := c.Entry(rookIndexPool, "", shard, partKey)
			return ok
		}).WithTimeout(soon).Should(BeFalse())
		settle(s)
		Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(Equal(before-1), "unaccount_entry dropped the part; the head stays")
		_, ok := c.Entry(rookIndexPool, "", shard, "mp")
		Expect(ok).To(BeTrue())
	})

	It("sends nothing for a head whose manifest has no multipart stripe", func(ctx SpecContext) {
		_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: "plain"}, bytes.NewReader(bytes.Repeat([]byte("x"), 6<<20)), op.PutParams{Size: 6 << 20, Tag: "tx-plain"})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		shard := indexShardOID(rec, "plain")
		pending := entry("plain", 6<<20)
		pending.Exists = false
		pending.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{State: rgwcls.PendingModify, Timestamp: time.Now()}}}
		c.PutEntry(rookIndexPool, "", shard, "plain", pending)
		c.ResetCounters()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"plain"}))
		settle(s)
		for i := range rec.Info.Layout.Current.Layout.Normal.NumShards {
			oid := rec.Info.IndexShardOID(rec.Info.Layout.Current, i)
			Expect(completeDels(c.WritesTo(rookIndexPool, "", oid))).To(BeEmpty(), "the head's and the shadow tail's stripes are not in the multipart namespace")
		}
	})

	It("sends nothing for a pending entry whose head is gone", func(ctx SpecContext) {
		shard := indexShardOID(rec, "gone")
		gone := entry("gone", 1)
		gone.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{State: rgwcls.PendingModify, Timestamp: time.Now()}}}
		seedIndexEntry(c, rookIndexPool, shard, gone)
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(BeEmpty())
		settle(s)
		Expect(completeDels(c.WritesTo(rookIndexPool, "", shard))).To(BeEmpty(), "check_disk_state returns -ENOENT before the sweep (rgw_rados.cc:10362-10378)")
	})
})
