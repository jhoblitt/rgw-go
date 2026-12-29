//go:build integration

package driver_test

import (
	"context"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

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

var _ = Describe("indexOp", cephtest.CheckCluster, func() {
	const (
		bucketID = "zone-ceph-objectstore.4156.1"
		tag      = "tx0000000000000000000001-0068d7a1b2-4155-ceph-objectstore"
	)
	var (
		c   *site
		s   *driver.Store
		rec *op.BucketRecord
		key meta.ObjKey
		oid string
	)
	BeforeEach(func(ctx SpecContext) {
		c = newIndexSite(ctx)
		key = meta.ObjKey{Name: "k"}
		var err error
		s, err = openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		s.SetReshardWaitForTest(time.Millisecond)
		rec = testBucket(bucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		oid = indexShardOID(rec, "k")
	})
	trace := func() []string { return []string{s.Zone().ID + ":plain:" + bucketID} }

	It("prepares on the shard meta.IndexShard names, guarded, with Squid's zones_trace", cephtest.On(denc.Squid), func(ctx SpecContext) {
		Expect(s.NewIndexOpForTest(rec, key, tag).Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1))
		w := c.LastWrite(rookIndexPool, "", oid)
		Expect(w.Steps()).To(HaveLen(3))
		Expect(w.Steps()[0]).To(BeAssignableToTypeOf(&radosclient.AssertExistsStep{}))
		Expect(execIn(w, 1, "guard_bucket_resharding", rgwcls.DecodeGuardOp).RetErr).To(BeEquivalentTo(-2300))
		Expect(execIn(w, 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)).To(Equal(rgwcls.PrepareOp{
			Op: rgwcls.OpAdd, Key: rgwcls.ObjKey{Name: "k"}, Tag: tag, ZonesTrace: trace(),
		}), "rgw_rados.cc:9456-9479 at v19.2.6; log_op false in a single zone")
		Expect(trace()).To(Equal([]string{"zone-ceph-objectstore:plain:" + bucketID}))
		en, ok := c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(BeTrue())
		Expect(en.PendingMap).To(HaveLen(1))
		Expect(en.Exists).To(BeFalse())
	})

	It("sends neither log_op nor zones_trace in a prepare on Tentacle, and the zone trace in its completion", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		p := execIn(c.LastWrite(rookIndexPool, "", oid), 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
		Expect(p.ZonesTrace).To(BeEmpty(), "v20.2.4 cls_rgw_client.cc:164-175")
		Expect(p.LogOp).To(BeFalse())
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{})
		Eventually(func() int { return c.Writes(rookIndexPool, "", oid) }).WithTimeout(soon).Should(Equal(2))
		comp := execIn(c.LastWrite(rookIndexPool, "", oid), 2, "bucket_complete_op", rgwcls.DecodeCompleteOp)
		Expect(comp.ZonesTrace).To(Equal(trace()), "v20.2.4 rgw_rados.cc:10433-10437")
		Expect(comp.LogOp).To(BeFalse(), "need_to_log_data is false in a single zone")
	})

	It("escapes and locates a key that starts with an underscore", func(ctx SpecContext) {
		Expect(s.NewIndexOpForTest(rec, meta.ObjKey{Name: "_u"}, "tag").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		p := execIn(c.LastWrite(rookIndexPool, "", indexShardOID(rec, "_u")), 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
		Expect(p.Key.Name).To(Equal("__u"), "get_index_key_name escapes the leading underscore")
		Expect(p.Locator).To(Equal("_u"), "get_loc keeps the name as the locator")
	})

	It("uses the bare .dir.<id> object for an unsharded index", func(ctx SpecContext) {
		flat := testBucket("zone-ceph-objectstore.4156.2", 0)
		seedShards(c, flat)
		Expect(s.NewIndexOpForTest(flat, key, "tag").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Expect(c.Writes(rookIndexPool, "", ".dir.zone-ceph-objectstore.4156.2")).To(Equal(1))
	})

	It("does nothing at all for an indexless bucket", func(ctx SpecContext) {
		blind := testBucket("zone-ceph-objectstore.4156.3", 0)
		blind.Info.Layout.Current.Layout.Type = meta.IndexIndexless
		x := s.NewIndexOpForTest(blind, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Expect(x.PreparedForTest()).To(BeFalse(), "UpdateIndex::prepare returns before setting prepared, rgw_rados.cc:7082-7084 at v19.2.6")
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{})
		x.CompleteDel(rgwcls.EntryVer{Pool: 7, Epoch: 1}, time.Time{})
		x.Cancel()
		Expect(s.PendingCompletionsForTest()).To(BeZero(), "UpdateIndex::blind")
		Expect(c.Writes(rookIndexPool, "", ".dir.zone-ceph-objectstore.4156.3")).To(BeZero())
	})

	It("tags an op the request gave no tag with append_rand_alpha's 32 characters", func(ctx SpecContext) {
		s.SetRandForTest(func(n int) string { return strings.Repeat("x", n) })
		Expect(s.NewIndexOpForTest(rec, key, "").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		p := execIn(c.LastWrite(rookIndexPool, "", oid), 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
		Expect(p.Tag).To(Equal("_"+strings.Repeat("x", 31)), "rgw_common.h:1621-1628 at v19.2.6")
	})

	It("completes an ADD off the request path with the entry radosgw writes", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		mtime := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
		meta := rgwcls.DirEntryMeta{
			Category: rgwcls.CategoryMain, Size: 5, AccountedSize: 5, Mtime: mtime,
			ETag: "5d41402abc4b2a76b9719d911017c592", Owner: "alice", OwnerDisplayName: "Alice", ContentType: "text/plain",
		}
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 42}, meta)
		Eventually(func() int { return c.Writes(rookIndexPool, "", oid) }).WithTimeout(soon).Should(Equal(2))
		w := c.LastWrite(rookIndexPool, "", oid)
		Expect(w.Steps()[0]).To(BeAssignableToTypeOf(&radosclient.AssertExistsStep{}))
		execIn(w, 1, "guard_bucket_resharding", rgwcls.DecodeGuardOp)
		Expect(execIn(w, 2, "bucket_complete_op", rgwcls.DecodeCompleteOp)).To(Equal(rgwcls.CompleteOp{
			Op: rgwcls.OpAdd, Key: rgwcls.ObjKey{Name: "k"}, Ver: rgwcls.EntryVer{Pool: 7, Epoch: 42}, Meta: meta,
			Tag: "tag", ZonesTrace: trace(),
		}), "rgw_rados.cc:9481-9523 at v19.2.6")
		Eventually(s.PendingCompletionsForTest).WithTimeout(soon).Should(BeZero())
		en, _ := c.Entry(rookIndexPool, "", oid, "k")
		Expect(en.Exists).To(BeTrue())
		Expect(en.Meta.ETag).To(Equal("5d41402abc4b2a76b9719d911017c592"))
		Expect(en.PendingMap).To(BeEmpty())
		Expect(c.Header(rookIndexPool, "", oid).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(1))
	})

	It("completes under the category its caller names, as UpdateIndex::complete's argument", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMultiMeta, Size: 3})
		Eventually(s.PendingCompletionsForTest).WithTimeout(soon).Should(BeZero())
		comp := execIn(c.LastWrite(rookIndexPool, "", oid), 2, "bucket_complete_op", rgwcls.DecodeCompleteOp)
		Expect(comp.Meta.Category).To(Equal(rgwcls.CategoryMultiMeta), "rgw_rados.cc:9498-9499 at v19.2.6")
		Expect(c.Header(rookIndexPool, "", oid).Stats[rgwcls.CategoryMultiMeta].NumEntries).To(BeEquivalentTo(1))
	})

	It("completes a DEL with the removed mtime under category None", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
		mtime := time.Date(2026, 9, 28, 12, 0, 0, 0, time.UTC)
		x.CompleteDel(rgwcls.EntryVer{Pool: 7, Epoch: 43}, mtime)
		Eventually(func() int { return c.Writes(rookIndexPool, "", oid) }).WithTimeout(soon).Should(Equal(2))
		comp := execIn(c.LastWrite(rookIndexPool, "", oid), 2, "bucket_complete_op", rgwcls.DecodeCompleteOp)
		Expect(comp.Op).To(Equal(rgwcls.OpDel))
		Expect(comp.Ver).To(Equal(rgwcls.EntryVer{Pool: 7, Epoch: 43}))
		Expect(comp.Meta).To(Equal(rgwcls.DirEntryMeta{Category: rgwcls.CategoryNone, Mtime: mtime}), "rgw_rados.cc:9536-9551 at v19.2.6")
		Eventually(s.PendingCompletionsForTest).WithTimeout(soon).Should(BeZero())
		_, ok := c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(BeFalse(), "a never-completed key is removed by the DEL")
	})

	It("cancels at pool -1 and epoch 0, as cls_obj_complete_cancel does, on the entry its prepare made", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		x.Cancel()
		Eventually(func() int { return c.Writes(rookIndexPool, "", oid) }).WithTimeout(soon).Should(Equal(2))
		comp := settledIn(c.LastWrite(rookIndexPool, "", oid))
		Expect(comp.Op).To(Equal(rgwcls.OpCancel))
		Expect(comp.Ver).To(Equal(rgwcls.EntryVer{Pool: -1, Epoch: 0}), "rgw_rados.cc:9553-9563 at v19.2.6")
		Expect(comp.Meta).To(Equal(rgwcls.DirEntryMeta{Category: rgwcls.CategoryNone}))
		Eventually(s.PendingCompletionsForTest).WithTimeout(soon).Should(BeZero())
		_, ok := c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(BeFalse(), "cls_rgw.cc:1097-1108: nothing existed and nothing else is pending")
	})

	It("leaves an existing entry its version with its cancel, so a stale completion does not apply after it (tracker #80894)", func(ctx SpecContext) {
		first := s.NewIndexOpForTest(rec, key, "tag-1")
		Expect(first.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		lost := s.NewIndexOpForTest(rec, key, "tag-2")
		Expect(lost.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		stale := s.NewIndexOpForTest(rec, key, "tag-3")
		Expect(stale.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		first.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 10}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Size: 10, AccountedSize: 10, ETag: "ten"})
		Eventually(func() int { return c.Writes(rookIndexPool, "", oid) }).WithTimeout(soon).Should(Equal(4))
		settle(s)
		s.ForgetOrdersForTest()
		lost.Cancel()
		settle(s)
		en, _ := c.Entry(rookIndexPool, "", oid, "k")
		Expect(en.Ver).To(Equal(rgwcls.EntryVer{Pool: 7, Epoch: 10}), "cls_rgw.cc:1094 copies the cancel's version onto the entry")
		Expect(en.Meta.ETag).To(Equal("ten"))
		stale.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 5}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Size: 5, AccountedSize: 5, ETag: "five"})
		settle(s)
		en, _ = c.Entry(rookIndexPool, "", oid, "k")
		Expect(en.Meta.ETag).To(Equal("ten"), "behind radosgw's cancel the pool comparison fails (cls_rgw.cc:1082-1083), and the older completion applies")
		Expect(en.PendingMap).To(BeEmpty())
	})

	It("returns a missing shard's ErrNotFound after one call when the bucket, read again, names the same shard", func(ctx SpecContext) {
		c.Remove(rookIndexPool, "", oid)
		err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
		Expect(err).To(MatchError(radosclient.ErrNotFound), "the shard must exist: assert_exists")
		Expect(op.FromRADOS(err, op.ScopeObject)).To(MatchError(op.ErrNoSuchKey), "a write that meets it answers 404 NoSuchKey")
		Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1), "v19.2.7 sends it ten times (rgw_rados.cc:7225-7230); rgw-go stops once the instance names the same shard")
		Expect(c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(Equal(1), "the instance read again")
	})

	It("returns a call the shard refuses for another reason at once and unchanged, without reading the bucket again", func(ctx SpecContext) {
		c.FailNextWrite(rookIndexPool, "", oid, syscall.EIO)
		err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
		Expect(err).To(BeAssignableToTypeOf(&radosclient.Error{}), "the shard's answer, unwrapped")
		Expect(err).To(HaveField("Errno", BeEquivalentTo(syscall.EIO)))
		Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1))
		Expect(c.Reads(rookIndexPool, "", oid)).To(BeZero(), "no reshard wait")
		Expect(c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(BeZero(), "v19.2.7 re-reads after ENOENT alone, rgw_rados.cc:7226")
	})

	It("answers UnknownError when the bucket, read again after a missing shard, has an index hash type radosgw does not know", func(ctx SpecContext) {
		unknown := testBucket(bucketID, 11)
		unknown.Info.Layout.Current.Layout.Normal.HashType = meta.HashMod + 1
		seedRecordInstance(c, unknown)
		c.Remove(rookIndexPool, "", oid)
		err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
		Expect(err).To(MatchError(op.ErrUnknown), "open_bucket_index_shard's ENOTSUP, which init_bs returns, rgw_rados.cc:7218-7222 at v19.2.7")
		Expect(err).To(MatchError(ContainSubstring("index hash type")))
		Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1))
	})

	It("marks the op prepared only once a prepare succeeded, as UpdateIndex::prepare does", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.PreparedForTest()).To(BeFalse())
		c.Remove(rookIndexPool, "", oid)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(MatchError(radosclient.ErrNotFound))
		Expect(x.PreparedForTest()).To(BeFalse(), "a failed prepare leaves it unset")
		seedShards(c, rec)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Expect(x.PreparedForTest()).To(BeTrue(), "rgw_rados.cc:7104 at v19.2.6, :7955 at v20.2.4")
	})

	It("answers UnknownError for a bucket without an id, as open_bucket_index_base's EIO", func(ctx SpecContext) {
		rec.Info.Bucket.ID = ""
		err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
		Expect(err).To(MatchError(op.ErrUnknown))
	})

	It("answers UnknownError for an index hash type radosgw does not know, as its ENOTSUP", func(ctx SpecContext) {
		rec.Info.Layout.Current.Layout.Normal.HashType = meta.HashMod + 1
		err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
		Expect(err).To(MatchError(op.ErrUnknown), "svc_bi_rados.cc:269-270 at v19.2.6; ENOTSUP has no S3 row")
		Expect(c.Writes(rookIndexPool, "", oid)).To(BeZero())
	})

	Describe("behind a reshard", func() {
		It("waits out a reshard on prepare and retries once the shard is free", func(ctx SpecContext) {
			s.SetReshardWaitForTest(20 * time.Millisecond)
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
			done := make(chan struct{})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				Eventually(func() int { return c.Reads(rookIndexPool, "", oid) }).WithTimeout(soon).WithPolling(time.Millisecond).
					Should(BeNumerically(">=", 1))
				setReshardStatus(ctx, c, oid, rgwcls.ReshardNone)
			}()
			Expect(s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			Eventually(done).WithTimeout(soon).Should(BeClosed())
			Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(4), "the staging write, the refused prepare, the reshard's end and the prepare that landed")
			Expect(c.Reads(rookIndexPool, "", oid)).To(BeNumerically(">=", 1), "get_bucket_resharding polls")
			en, ok := c.Entry(rookIndexPool, "", oid, "k")
			Expect(ok).To(BeTrue())
			Expect(en.PendingMap).To(HaveLen(1))
		})

		It("gives up after ten busy polls with ErrBusyResharding, which the op layer answers as radosgw's 500", func(ctx SpecContext) {
			s.SetReshardWaitForTest(0)
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(radosclient.ErrBusyResharding))
			Expect(op.FromRADOS(err, op.ScopeObject)).To(MatchError(op.ErrUnknown), "ERR_BUSY_RESHARDING has no S3 row (rgw_common.cc)")
			Expect(c.Reads(rookIndexPool, "", oid)).To(Equal(10*10), "10 guard attempts, each followed by 10 polls")
			Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1 + 10))
		})

		DescribeTable("reads a reshard status as busy or finished as each release does",
			func(ctx SpecContext, status uint8, polls, refused int, answer types.GomegaMatcher) {
				s.SetReshardWaitForTest(0)
				refuseGuardOnce(c, oid, status)
				Expect(s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)).To(answer)
				Expect(c.Reads(rookIndexPool, "", oid)).To(Equal(polls))
				Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(2+refused), "the reshard's two writes and the prepares")
			},
			Entry("Squid, in progress", cephtest.On(denc.Squid), rgwcls.ReshardInProgress, 10*10, 10, MatchError(radosclient.ErrBusyResharding)),
			Entry("Squid, done: resharding_in_progress() is false", cephtest.On(denc.Squid), rgwcls.ReshardDone, 10, 10, MatchError(radosclient.ErrBusyResharding)),
			Entry("Squid, in log record: resharding_in_progress() is false", cephtest.On(denc.Squid), rgwcls.ReshardInLogRecord, 10, 10, MatchError(radosclient.ErrBusyResharding)),
			Entry("Tentacle, in progress", cephtest.On(denc.Tentacle), rgwcls.ReshardInProgress, 10*10, 10, MatchError(radosclient.ErrBusyResharding)),
			// Tentacle's class refuses under neither status, so the shard takes
			// the prepare sent after the wait
			// (https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L906-L921).
			Entry("Tentacle, done: resharding() is true", cephtest.On(denc.Tentacle), rgwcls.ReshardDone, 10, 2, Succeed()),
			Entry("Tentacle, in log record: resharding() is true", cephtest.On(denc.Tentacle), rgwcls.ReshardInLogRecord, 10, 2, Succeed()),
		)

		DescribeTable("goes to the shard the stored instance names after one read of the status, whatever it is",
			func(ctx SpecContext, status uint8) {
				s.SetReshardWaitForTest(time.Hour)
				refuseGuardOnce(c, oid, status)
				nextOID := indexShardOID(nextGeneration(c, rec), "k")
				Expect(nextOID).NotTo(Equal(oid))

				bound, cancel := context.WithTimeout(ctx, 20*time.Second)
				defer cancel()
				Expect(s.NewIndexOpForTest(rec, key, "tag").Prepare(bound, rgwcls.OpAdd)).To(Succeed(), "no pause")
				Expect(c.Reads(rookIndexPool, "", oid)).To(Equal(1), "one poll")
				Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(2+1), "the reshard's two writes and the refused prepare")
				Expect(c.Writes(rookIndexPool, "", nextOID)).To(Equal(1), "the prepare the refreshed instance's shard took")
				Expect(c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(Equal(1), "one read of the instance")
				_, ok := c.Entry(rookIndexPool, "", nextOID, "k")
				Expect(ok).To(BeTrue())
			},
			Entry("in progress", rgwcls.ReshardInProgress), Entry("done", rgwcls.ReshardDone), Entry("in log record", rgwcls.ReshardInLogRecord),
			Entry("none", rgwcls.ReshardNone),
		)

		It("starts the count of its calls over on a shard that the bucket, read again while the old one reads as busy, names", func(ctx SpecContext) {
			s.SetReshardWaitForTest(0)
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
			// The bucket is resharded in the last of the rounds.
			instOID, reads := rec.Info.Bucket.InstanceOID(), 0
			next := resharded(rec)
			nextOID := indexShardOID(next, "k")
			c.BeforeRead(rookMetaPool, rookRoot, instOID, func() {
				if reads++; reads == 10*10 {
					nextGeneration(c, rec)
					setReshardStatus(ctx, c, nextOID, rgwcls.ReshardInProgress)
				}
			})
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(radosclient.ErrBusyResharding))
			Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1 + 10))
			Expect(c.Reads(rookIndexPool, "", nextOID)).To(Equal(9*10), "nine calls of ten polls")
		})

		It("ends in ErrBusyResharding when a shard whose status reads as finished keeps refusing the guard", cephtest.On(denc.Squid), func(ctx SpecContext) {
			s.SetReshardWaitForTest(0)
			setReshardStatus(ctx, c, oid, rgwcls.ReshardDone)
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(radosclient.ErrBusyResharding))
			Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1+10), "ten attempts on the same shard")
			Expect(c.Reads(rookIndexPool, "", oid)).To(Equal(10), "one poll after each")
		})

		It("refreshes the instance when the polled shard is gone, and retries on the shard it names", func(ctx SpecContext) {
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
			next := nextGeneration(c, rec)
			c.On(cephtap.Writes, c.At(rookIndexPool, "", oid)).After(func(context.Context, cephtap.Op) { c.Remove(rookIndexPool, "", oid) }).Send()
			s.SetReshardWaitForTest(0)
			Expect(s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			Expect(c.Reads(rookIndexPool, "", oid)).To(Equal(1), "the poll that found no shard")
			_, ok := c.Entry(rookIndexPool, "", indexShardOID(next, "k"), "k")
			Expect(ok).To(BeTrue())
		})

		It("counts a missing shard's retry toward the ten calls that a busy shard's retries count", cephtest.On(denc.Squid), func(ctx SpecContext) {
			s.SetReshardWaitForTest(0)
			next := commitReshardBefore(c, rec, "k")
			nextOID := indexShardOID(next, "k")
			// The new shard refuses the guard although its status reads as
			// finished, so no wait starts the count over.
			c.BeforeWrite(rookIndexPool, "", nextOID, func(*cephstate.Object) {
				seedShardHeader(c, rookIndexPool, nextOID, rgwcls.DirHeader{
					Stats: map[uint8]rgwcls.CategoryStats{}, NewInstance: rgwcls.InstanceEntry{ReshardStatus: rgwcls.ReshardDone},
				})
			})
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(radosclient.ErrBusyResharding))
			Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1), "the call the missing shard refused")
			Expect(c.Writes(rookIndexPool, "", nextOID)).To(Equal(9), "the nine calls left of the ten")
			Expect(c.Reads(rookIndexPool, "", nextOID)).To(Equal(9), "one poll after each")
		})

		It("gives up with ErrNotFound after ten calls when each re-read names another shard that is gone too", func(ctx SpecContext) {
			gens := []*op.BucketRecord{rec}
			for range 10 {
				gens = append(gens, commitReshardBefore(c, gens[len(gens)-1], "k"))
			}
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(radosclient.ErrNotFound), "NUM_RESHARD_RETRIES bounds the ENOENT retries, rgw_rados.cc:7216-7230 at v19.2.7")
			for i, g := range gens[:10] {
				Expect(c.Writes(rookIndexPool, "", indexShardOID(g, "k"))).To(Equal(1), "generation %d's shard", i)
			}
			Expect(c.Writes(rookIndexPool, "", indexShardOID(gens[10], "k"))).To(BeZero(), "a move after a missing shard does not start the count over")
		})

		It("returns the tenth missing shard's ErrNotFound without reading the bucket again, since no call is left", func(ctx SpecContext) {
			gens := []*op.BucketRecord{rec}
			for range 10 {
				gens = append(gens, commitReshardBefore(c, gens[len(gens)-1], "k"))
			}
			instOID := rec.Info.Bucket.InstanceOID()
			reads := 0
			c.BeforeRead(rookMetaPool, rookRoot, instOID, func() {
				if reads++; reads == 10 {
					c.FailNextRead(rookMetaPool, rookRoot, instOID, syscall.EIO)
				}
			})
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(radosclient.ErrNotFound), "v19.2.7 leaves its loop on the tenth ENOENT, rgw_rados.cc:7226-7229, :7258-7261")
			Expect(c.Reads(rookMetaPool, rookRoot, instOID)).To(Equal(9), "one re-read after each of the nine calls that left a call")
		})

		It("answers NoSuchKey when the bucket is deleted before a missing shard's retry reads it again", func(ctx SpecContext) {
			c.Remove(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
			c.Remove(rookIndexPool, "", oid)
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(op.ErrNoSuchKey), "init_bs's -ENOENT, which guard_reshard returns, rgw_rados.cc:7218-7222 at v19.2.7")
			Expect(err).NotTo(MatchError(op.ErrNoSuchBucket))
			Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1))
		})

		// cacheInstance runs s's workers until the spec ends and waits until
		// its metadata cache serves rec's instance. A reshard the spec then
		// stores in RADOS alone sends no notify, so the cache keeps the old
		// instance.
		cacheInstance := func(ctx SpecContext) {
			GinkgoHelper()
			runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
			done := make(chan error, 1)
			go func() { done <- s.Run(runCtx) }()
			DeferCleanup(func() {
				cancel()
				Eventually(done).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(Receive())
			})
			instOID := rec.Info.Bucket.InstanceOID()
			Eventually(func(g Gomega) {
				_, err := s.GetBucketInstance(ctx, rec.Info.Bucket)
				g.Expect(err).NotTo(HaveOccurred())
				n := c.Reads(rookMetaPool, rookRoot, instOID)
				_, err = s.GetBucketInstance(ctx, rec.Info.Bucket)
				g.Expect(err).NotTo(HaveOccurred())
				g.Expect(c.Reads(rookMetaPool, rookRoot, instOID)).To(Equal(n), "the second lookup is served from the cache")
			}).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(Succeed())
		}

		It("reads the bucket instance again past a metadata cache that the reshard's notify has not reached", func(ctx SpecContext) {
			cacheInstance(ctx)
			next := commitReshardBefore(c, rec, "k")
			Expect(s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			_, ok := c.Entry(rookIndexPool, "", indexShardOID(next, "k"), "k")
			Expect(ok).To(BeTrue(), "the prepare landed on the shard the stored instance names")
		})

		It("reads the bucket instance again past the metadata cache after a reshard wait too", func(ctx SpecContext) {
			s.SetReshardWaitForTest(0)
			cacheInstance(ctx)
			// The reshard has committed, and the old shard refused the guard
			// before that.
			next := nextGeneration(c, rec)
			refuseGuardOnce(c, oid, rgwcls.ReshardNone)
			Expect(s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(2+1), "the reshard's two writes and the refused prepare")
			Expect(c.Reads(rookIndexPool, "", oid)).To(Equal(1), "the poll that read the reshard as finished")
			_, ok := c.Entry(rookIndexPool, "", indexShardOID(next, "k"), "k")
			Expect(ok).To(BeTrue(), "the prepare landed on the shard the stored instance names")
		})

		It("answers NoSuchKey, as radosgw does, when the bucket is deleted while the write waits out its reshard", func(ctx SpecContext) {
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
			// The bucket goes once the refused prepare ran: its instance
			// and its index shards, as RGWRados::delete_bucket removes them.
			c.On(cephtap.Writes, c.At(rookIndexPool, "", oid)).After(func(context.Context, cephtap.Op) {
				c.Remove(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
				c.Remove(rookIndexPool, "", oid)
			}).Send()
			s.SetReshardWaitForTest(0)
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(op.ErrNoSuchKey), "fetch_new_bucket_info's -ENOENT, rgw_common.cc:97 at v19.2.6, :98 at v20.2.4")
			Expect(err).NotTo(MatchError(op.ErrNoSuchBucket))
		})

		It("answers NoSuchKey when the bucket is gone although its shard reads as no longer resharding", func(ctx SpecContext) {
			s.SetReshardWaitForTest(0)
			c.Remove(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
			refuseGuardOnce(c, oid, rgwcls.ReshardNone)
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(ctx, rgwcls.OpAdd)
			Expect(err).To(MatchError(op.ErrNoSuchKey), "rgw_rados.cc:7837-7844 at v19.2.6, :8779-8786 at v20.2.4")
		})

		It("stops waiting when the request's context ends", func(ctx SpecContext) {
			s.SetReshardWaitForTest(time.Hour)
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
			reqCtx, cancel := context.WithCancel(ctx)
			go func() {
				defer GinkgoRecover()
				Eventually(func() int { return c.Reads(rookIndexPool, "", oid) }).WithTimeout(soon).WithPolling(time.Millisecond).
					Should(Equal(1))
				cancel()
			}()
			err := s.NewIndexOpForTest(rec, key, "tag").Prepare(reqCtx, rgwcls.OpAdd)
			Expect(err).To(MatchError(context.Canceled))
		})
	})
})

var _ = DescribeTable("a PUT whose index shard a reshard removed after the request read the bucket", cephtest.CheckCluster,
	func(ctx SpecContext) {
		c := newPutSite(ctx)
		s := openPutStore(ctx, c, cephlink.Release(), nil, time.Date(2026, 10, 14, 12, 0, 0, 0, time.UTC))
		rec := testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		next := commitReshardBefore(c, rec, "k")
		oid, nextOID := indexShardOID(rec, "k"), indexShardOID(next, "k")

		res, err := s.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader("hello"),
			op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 5})
		Expect(err).NotTo(HaveOccurred(), "v20.2.4 answers 404 NoSuchKey here (rgw_rados.cc:7888-7891)")
		settle(s)
		Expect(c.Writes(rookIndexPool, "", oid)).To(Equal(1), "the prepare the missing shard refused")
		Expect(c.Writes(rookIndexPool, "", nextOID)).To(Equal(2), "the prepare and the completion")
		en, ok := c.Entry(rookIndexPool, "", nextOID, "k")
		Expect(ok).To(BeTrue(), "k's entry on the shard the bucket now names")
		Expect(en.Exists).To(BeTrue())
		Expect(en.Meta.ETag).To(Equal(res.ETag))
		Expect(en.PendingMap).To(BeEmpty())
	},
	Entry("on Squid, as v19.2.7", cephtest.On(denc.Squid)),
	Entry("on Tentacle, which takes v19.2.7's retry (docs/exclusions.md)", cephtest.On(denc.Tentacle)),
)
