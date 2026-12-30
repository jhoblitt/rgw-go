//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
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

// mpETag is the object ETag RadosMultipartUpload::complete computes: the hex
// MD5 of the parts' binary MD5s, "-" and the part count.
func mpETag(etags ...string) string {
	GinkgoHelper()
	h := md5.New()
	for _, e := range etags {
		raw, err := hex.DecodeString(e)
		Expect(err).NotTo(HaveOccurred())
		h.Write(raw)
	}
	return hex.EncodeToString(h.Sum(nil)) + "-" + strconv.Itoa(len(etags))
}

// execMethods lists the class methods the exec steps of writes call, in
// order.
func execMethods[W written](writes []W) []string {
	var out []string
	for _, w := range writes {
		for _, st := range w.Steps() {
			if x, ok := st.(*radosclient.ExecStep); ok {
				out = append(out, x.Method)
			}
		}
	}
	return out
}

// indexCompletions decodes every bucket_complete_op of mod sent to shard.
func indexCompletions(c cluster, shard string, mod rgwcls.ModifyOp) []rgwcls.CompleteOp {
	GinkgoHelper()
	var out []rgwcls.CompleteOp
	for _, w := range c.written(rookIndexPool, "", shard) {
		for _, st := range w.Steps() {
			x, ok := st.(*radosclient.ExecStep)
			if !ok || x.Method != "bucket_complete_op" {
				continue
			}
			op := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In))
			if op.Op == mod {
				out = append(out, op)
			}
		}
	}
	return out
}

var _ = Describe("Complete", cephtest.CheckCluster, func() {
	var (
		c       *site
		s       *driver.Store
		rec     *op.BucketRecord
		key     meta.ObjKey
		mtime   time.Time
		shard   string
		headOID string
		before  op.Stats
		// stores are the spec's stores, whose index completions AfterEach
		// waits for, so that none outlives its spec.
		stores []*driver.Store
	)
	// openStore opens another store over the spec's cluster.
	openStore := func(ctx context.Context, rel denc.Release) *driver.Store {
		GinkgoHelper()
		st := openPutStore(ctx, c, rel, nil, mtime)
		stores = append(stores, st)
		return st
	}
	BeforeEach(func(ctx SpecContext) {
		mtime = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
		c = newPutSite(ctx)
		stores = nil
		s = openStore(ctx, cephlink.Release())
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		key = meta.ObjKey{Name: "k"}
		shard = indexShardOID(rec, "k")
		headOID = putBucketID + "_k"
		rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
		Expect(s.CheckQuota(ctx, rec, rec.Info.Owner, 0, 0)).To(Succeed())
	})
	AfterEach(func() {
		for _, st := range stores {
			settle(st)
		}
	})
	partAttrs := func() map[string][]byte {
		return map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(initiator, "Alice"))}
	}
	// uploadOn creates an upload of k through st and puts a part of each
	// size, part i+1 filled with one letter, returning the upload and the
	// parts' ETags.
	uploadOn := func(ctx context.Context, st *driver.Store, sizes ...int) (*op.Upload, []string) {
		GinkgoHelper()
		attrs := attrsWithACL(initiator)
		attrs[meta.AttrContentType] = []byte("text/plain\x00")
		up, err := st.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs})
		Expect(err).NotTo(HaveOccurred())
		var etags []string
		for i, n := range sizes {
			body := bytes.Repeat([]byte{byte('a' + i)}, n)
			r, err := st.PutPart(ctx, up, i+1, bytes.NewReader(body), op.PutParams{Attrs: partAttrs(), Size: int64(n)})
			Expect(err).NotTo(HaveOccurred())
			etags = append(etags, r.ETag)
		}
		settle(st)
		before = driver.CachedBucketStatsForTest(st, rec)
		return up, etags
	}
	uploadWithParts := func(ctx context.Context, sizes ...int) (*op.Upload, []string) {
		GinkgoHelper()
		return uploadOn(ctx, s, sizes...)
	}
	completeParts := func(etags []string) []op.CompletePart {
		out := make([]op.CompletePart, len(etags))
		for i, e := range etags {
			out[i] = op.CompletePart{Number: i + 1, ETag: `"` + e + `"`}
		}
		return out
	}
	partEntry := func(up *op.Upload, n int) string { return partIndexKey("k."+up.ID, n) }
	// partsIntact checks that each part of up still has its index entry, its
	// part info and its head object.
	partsIntact := func(up *op.Upload, n int) {
		GinkgoHelper()
		metaObj := c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))
		Expect(metaObj).NotTo(BeNil(), "the meta object stays")
		for i := 1; i <= n; i++ {
			_, ok := c.Entry(rookIndexPool, "", shard, partEntry(up, i))
			Expect(ok).To(BeTrue(), "part %d's index entry", i)
			Expect(metaObj.Omap).To(HaveKey(meta.MultipartPartKey(uint32(i))), "part %d's info", i) //nolint:gosec // a small part number
			Expect(c.Object(testDataPool, "", partHeadOID("k."+up.ID, i))).NotTo(BeNil(), "part %d's head", i)
		}
	}
	// failMetaDeleteWith fails the first write to the meta object of up after
	// the head of k exists, the removal, with errno.
	failMetaDeleteWith := func(up *op.Upload, errno syscall.Errno) {
		cl, head, oid := c, headOID, metaOID(rec, "k", up.ID)
		armed := false
		cl.BeforeWrite(extraPoolName, "", oid, func(*cephstate.Object) {
			if !armed && cl.Object(testDataPool, "", head) != nil {
				armed = true
				cl.FailNextWrite(extraPoolName, "", oid, errno)
			}
		})
	}

	It("assembles three parts into the object radosgw would write", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20, 5<<20, 3<<20)
		up.WriteTag = "tx-complete"
		mOID := metaOID(rec, "k", up.ID)
		metaObj := c.Object(extraPoolName, "", mOID)
		metaPGVer := slices.Clone(metaObj.Xattrs[meta.AttrPGVer])
		metaSize := uint64(len(metaObj.Data))
		c.ResetCounters()
		res, err := s.Complete(ctx, up, completeParts(etags))
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		want := mpETag(etags...)
		Expect(res.ETag).To(Equal(want))
		Expect(res.Size).To(BeEquivalentTo(13 << 20))

		By("the lock, in one op, first; renewed before the head write")
		writes := c.WritesTo(extraPoolName, "", mOID)
		lockOp := writes[0].Steps()
		Expect(lockOp[0]).To(BeAssignableToTypeOf(&radosclient.AssertExistsStep{}))
		Expect(lockOp[1]).To(Equal(&radosclient.CmpXattrStep{Name: "lock.RGWCompleteMultipart", Op: radosclient.CmpEQ}))
		taken := lock.DecodeLockOp(denc.NewDecoder(execStep(lockOp[2]).In))
		Expect(taken.Cookie).To(MatchRegexp(`^[0-9a-f]{32}$`), "the completion's own cookie")
		Expect(taken).To(Equal(lock.LockOp{Name: "RGWCompleteMultipart", Type: lock.TypeExclusive, Cookie: taken.Cookie, Duration: 600 * time.Second}))
		renew := writes[1].Steps()
		Expect(renew[0]).To(BeAssignableToTypeOf(&radosclient.AssertExistsStep{}))
		Expect(lock.DecodeLockOp(denc.NewDecoder(execStep(renew[1]).In))).To(Equal(lock.LockOp{Name: "RGWCompleteMultipart", Type: lock.TypeExclusive, Cookie: taken.Cookie, Duration: 600 * time.Second, Flags: lock.FlagMustRenew}))
		Expect(renew[2:]).To(Equal([]radosclient.Step{
			&radosclient.SetXattrStep{Name: "user.rgw.mp_completion_tag", Value: []byte("tx-complete\x00")},
			&radosclient.SetXattrStep{Name: "user.rgw.mp_completion_instance", Value: []byte("null")},
		}), "the completion record of ceph/ceph#72103, in the renewal's op")
		Expect(c.Reads(extraPoolName, "", mOID)).To(Equal(3), "get_obj_attrs, one omap page, then the lock's assertion")

		By("the head")
		head := c.Object(testDataPool, "", headOID)
		Expect(head).NotTo(BeNil())
		Expect(head.Data).To(BeEmpty(), "every byte is in the part stripes")
		Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrIDTag, []byte("tx-complete\x00")))
		Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrTailTag, []byte("tx-complete\x00")))
		Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrETag, []byte(want)))
		Expect(head.Xattrs).To(HaveKey(meta.AttrACL), "the meta object's attrs become the object's")
		Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrPGVer, metaPGVer), "pg_ver is copied from the meta object")
		Expect(head.Xattrs).NotTo(HaveKey(meta.AttrCompression))
		m := meta.DecodeManifest(denc.NewDecoder(head.Xattrs[meta.AttrManifest]))
		Expect(m.ObjSize).To(BeEquivalentTo(13 << 20))
		Expect(m.HeadSize).To(BeZero())
		Expect(m.Prefix).To(Equal("k." + up.ID))
		Expect(m.Rules).To(Equal(map[uint64]meta.ManifestRule{
			0:        {StartPartNum: 1, StartOfs: 0, PartSize: 5 << 20, StripeMaxSize: 4 << 20},
			10 << 20: {StartPartNum: 3, StartOfs: 10 << 20, PartSize: 3 << 20, StripeMaxSize: 4 << 20},
		}))
		stripes, err := m.Stripes()
		Expect(err).NotTo(HaveOccurred())
		Expect(stripes).To(HaveLen(5), "5+5+3 MiB in 4 MiB stripes: 2+2+1")
		for _, st := range stripes {
			Expect(c.Object(testDataPool, "", st.OID())).NotTo(BeNil(), st.OID())
		}
		steps := c.LastWrite(testDataPool, "", headOID).Steps()
		Expect(steps[0]).To(Equal(&radosclient.CreateStep{Exclusive: true}))
		Expect(execMethods(c.WritesTo(testDataPool, "", headOID))).NotTo(ContainElement("obj_store_pg_ver"), "the attrs carried pg_ver")
		Expect(names(steps)).NotTo(ContainElement(meta.AttrStorageClass), "the default storage class names none")
		Expect(names(steps)).To(ContainElements(meta.AttrIDTag, meta.AttrTailTag, meta.AttrManifest, meta.AttrETag))

		By("the index: the head's entry, then the parts and the meta object retired with the meta object's removal")
		en, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect(en.Meta).To(Equal(rgwcls.DirEntryMeta{
			Category: rgwcls.CategoryMain, Size: 13 << 20, AccountedSize: 13 << 20, Mtime: res.Mtime, ETag: want,
			Owner: "alice", OwnerDisplayName: "Alice", ContentType: "text/plain",
		}))
		adds := indexCompletions(c, shard, rgwcls.OpAdd)
		Expect(adds).To(HaveLen(1))
		Expect(adds[0].RemoveObjs).To(BeEmpty(), "a refused head write must not take the parts' entries with its cancel")
		dels := indexCompletions(c, shard, rgwcls.OpDel)
		Expect(dels).To(HaveLen(1))
		Expect(dels[0].Key.Name).To(Equal(metaIndexKey("k", up.ID)))
		Expect(dels[0].LogOp).To(BeFalse(), "delete_object without FLAG_LOG_OP")
		Expect(dels[0].RemoveObjs).To(ConsistOf(
			rgwcls.ObjKey{Name: partEntry(up, 1)}, rgwcls.ObjKey{Name: partEntry(up, 2)}, rgwcls.ObjKey{Name: partEntry(up, 3)},
		))
		for n := 1; n <= 3; n++ {
			_, found := c.Entry(rookIndexPool, "", shard, partEntry(up, n))
			Expect(found).To(BeFalse(), "part %d retired", n)
		}
		_, ok = c.Entry(rookIndexPool, "", shard, metaIndexKey("k", up.ID))
		Expect(ok).To(BeFalse(), "the meta entry went with complete_del")
		hdr := c.Header(rookIndexPool, "", shard)
		Expect(hdr.Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(1))
		Expect(hdr.Stats[rgwcls.CategoryMain].TotalSize).To(BeEquivalentTo(13 << 20))
		Expect(hdr.Stats[rgwcls.CategoryMultiMeta].NumEntries).To(BeZero())

		By("the meta object's removal behind cls_version_check, with the lock")
		Expect(c.Object(extraPoolName, "", mOID)).To(BeNil())
		del := c.LastWrite(extraPoolName, "", mOID)
		Expect(del.Flags()).To(Equal(radosclient.OpFlagFullTry))
		ds := del.Steps()
		Expect(execStep(ds[0]).Method).To(Equal("assert_locked"))
		Expect(execStep(ds[1]).Method).To(Equal("obj_remove"))
		check := execStep(ds[2])
		Expect([]string{check.Class, check.Method}).To(Equal([]string{"version", "check_conds"}))
		chk := version.DecodeCheckOp(denc.NewDecoder(check.In))
		Expect(chk.Objv.Ver).To(BeEquivalentTo(4), "the first part registration's inc creates the version at 1 and increments it, the next two increment it")
		Expect(execMethods(writes)).NotTo(ContainElement("unlock"), "the lock went with the object")
		Expect(allGCEntries(c)).To(BeEmpty(), "no part history to collect")

		now := driver.CachedBucketStatsForTest(s, rec)
		Expect([]int64{int64(now.NumObjects) - int64(before.NumObjects), int64(now.Size) - int64(before.Size)}).To(Equal([]int64{0, -int64(metaSize)}), //nolint:gosec // spec sizes are small
			"+1 object for the head, no bytes (completeMultipart); -1 object and the meta object's size for its removal")
	})

	It("accepts the parts in any order and keeps a repeated number's last entry", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
		parts := []op.CompletePart{{Number: 2, ETag: etags[1]}, {Number: 1, ETag: `"bogus"`}, {Number: 1, ETag: etags[0]}}
		_, err := s.Complete(ctx, up, parts)
		Expect(err).NotTo(HaveOccurred(), "std::map<int, string>: sorted, last duplicate wins (rgw_multi.cc:44-53)")
	})

	DescribeTable("refuses what radosgw refuses, leaving the upload whole and unlocked",
		func(ctx SpecContext, mutate func(ctx context.Context, up *op.Upload, parts []op.CompletePart) []op.CompletePart, want error) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20, 1<<20)
			parts := mutate(ctx, up, completeParts(etags))
			settle(s)
			c.ResetCounters()
			_, err := s.Complete(ctx, up, parts)
			Expect(err).To(MatchError(want))
			settle(s)
			Expect(c.Object(testDataPool, "", headOID)).To(BeNil(), "nothing written")
			mOID := metaOID(rec, "k", up.ID)
			Expect(execMethods(c.WritesTo(extraPoolName, "", mOID))).To(Equal([]string{"lock", "unlock"}), "RGWCompleteMultipart::complete releases the lock")
			Expect(c.Locks(extraPoolName, "", mOID, "RGWCompleteMultipart")).To(BeEmpty())
			Expect(c.Writes(rookIndexPool, "", shard)).To(BeZero(), "no index change")
			Expect(allGCEntries(c)).To(BeEmpty(), "nothing queued for the GC")
		},
		Entry("a wrong etag", func(_ context.Context, _ *op.Upload, p []op.CompletePart) []op.CompletePart {
			p[1].ETag = `"` + md5hex("x") + `"`
			return p
		}, op.ErrInvalidPart),
		Entry("a missing part", func(_ context.Context, _ *op.Upload, p []op.CompletePart) []op.CompletePart { return p[:2] }, op.ErrInvalidPart),
		Entry("a part that was never uploaded", func(_ context.Context, _ *op.Upload, p []op.CompletePart) []op.CompletePart {
			p[2].Number = 7
			return p
		}, op.ErrInvalidPart),
		Entry("a small part before the last", func(ctx context.Context, up *op.Upload, p []op.CompletePart) []op.CompletePart {
			r, err := s.PutPart(ctx, up, 4, strings.NewReader("tiny"), op.PutParams{Attrs: partAttrs(), Size: 4})
			Expect(err).NotTo(HaveOccurred())
			return append(p, op.CompletePart{Number: 4, ETag: r.ETag})
		}, op.ErrEntityTooSmall),
		Entry("a part whose head object is gone", func(_ context.Context, up *op.Upload, p []op.CompletePart) []op.CompletePart {
			c.Remove(testDataPool, "", partHeadOID("k."+up.ID, 2))
			return p
		}, op.ErrInvalidPart),
	)

	It("GCs a re-uploaded part's earlier objects under the upload id after the head write, and retires both entries", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
		s.SetRandForTest(fixedRand(reprefix))
		second := bytes.Repeat([]byte("b"), 5<<20)
		r, err := s.PutPart(ctx, up, 1, bytes.NewReader(second), op.PutParams{Attrs: partAttrs(), Size: int64(len(second))})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		etags[0] = r.ETag
		_, err = s.Complete(ctx, up, completeParts(etags))
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		for _, name := range []string{partEntry(up, 1), partIndexKey("k."+reprefix, 1), partEntry(up, 2)} {
			_, ok := c.Entry(rookIndexPool, "", shard, name)
			Expect(ok).To(BeFalse(), name)
		}
		entries := c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", driver.GCShardForTest(s, up.ID)))
		Expect(entries).To(HaveLen(1))
		Expect(entries[0].Tag).To(Equal(up.ID), "cleanup_part_history tags the chain with the upload id")
		Expect(chainOIDs(entries)).To(ConsistOf(partHeadOID("k."+up.ID, 1), partShadowOID("k."+up.ID, 1, 1)), "the old part's head and stripe")
		m := meta.DecodeManifest(denc.NewDecoder(c.Object(testDataPool, "", headOID).Xattrs[meta.AttrManifest]))
		Expect(m.Prefix).To(Equal("k."+reprefix), "the first part's manifest is adopted whole")
		Expect(m.Rules[5<<20].OverridePrefix).To(Equal("k."+up.ID), "part 2's rule names the upload's prefix")
	})

	It("answers 500 'already in progress' when another client holds the lock, and touches nothing", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20)
		mOID := metaOID(rec, "k", up.ID)
		p, err := c.Pool(ctx, extraPoolName, "")
		Expect(err).NotTo(HaveOccurred())
		w := radosclient.NewWriteOp()
		lock.LockExisting(w, "RGWCompleteMultipart", "", "", 10*time.Minute, cephlink.Release())
		_, err = p.Write(ctx, mOID, w, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
		c.Edit(extraPoolName, "", mOID, func(obj *cephstate.Object) {
			info := lock.DecodeInfo(denc.NewDecoder(obj.Xattrs["lock.RGWCompleteMultipart"]))
			for id, li := range info.Lockers {
				delete(info.Lockers, id)
				id.Locker.Num = 999
				info.Lockers[id] = li
			}
			obj.Xattrs["lock.RGWCompleteMultipart"] = encode(info)
		})
		_, err = s.Complete(ctx, up, completeParts(etags))
		Expect(err).To(MatchError(op.ErrInternalError))
		Expect(op.AsError(err).Message).To(Equal("This multipart completion is already in progress"))
		Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
		Expect(c.Locks(extraPoolName, "", mOID, "RGWCompleteMultipart")).To(HaveLen(1), "the other client's lock stands")
		partsIntact(up, 1)
	})

	It("answers 500 when this gateway's earlier attempt still holds the lock", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20)
		p, err := c.Pool(ctx, extraPoolName, "")
		Expect(err).NotTo(HaveOccurred())
		w := radosclient.NewWriteOp()
		lock.LockExisting(w, "RGWCompleteMultipart", "", "", 10*time.Minute, cephlink.Release())
		_, err = p.Write(ctx, metaOID(rec, "k", up.ID), w, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
		_, err = s.Complete(ctx, up, completeParts(etags))
		Expect(err).To(MatchError(op.ErrInternalError), "lock_obj's EBUSY: each attempt locks under a cookie of its own")
		Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
		Expect(c.Locks(extraPoolName, "", metaOID(rec, "k", up.ID), "RGWCompleteMultipart")).To(HaveLen(1), "the earlier attempt's hold stands")
	})

	It("fails closed when the lock lapsed before the head write", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
		mOID := metaOID(rec, "k", up.ID)
		lockedOnce(c, mOID)
		lapsed := false
		c.BeforeRead(testDataPool, "", headOID, func() {
			if !lapsed {
				lapsed = true
				lapseLock(c, mOID)
			}
		})
		_, err := s.Complete(ctx, up, completeParts(etags))
		Expect(err).To(MatchError(op.ErrInternalError))
		Expect(op.AsError(err).Message).To(Equal("This multipart completion is already in progress"))
		Expect(lapsed).To(BeTrue())
		Expect(c.Object(testDataPool, "", headOID)).To(BeNil(), "no head without the lock")
		settle(s)
		partsIntact(up, 2)
		Expect(allGCEntries(c)).To(BeEmpty())
	})

	It("answers a re-sent completion of a finished upload with the stored ETag on both releases, and 500 for an unknown id", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
		first, err := s.Complete(ctx, up, completeParts(etags))
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		c.ResetCounters()
		want := &op.PutResult{ETag: first.ETag, Size: first.Size, Mtime: first.Mtime, Epoch: first.Epoch, OrigSize: first.Size}
		for _, st := range []*driver.Store{s, openStore(ctx, cephlink.Release())} {
			again, rerr := st.Complete(ctx, up, completeParts(etags))
			Expect(rerr).NotTo(HaveOccurred())
			Expect(again.Mtime).To(BeTemporally("==", first.Mtime))
			again.Mtime = first.Mtime // the same instant, in another zone
			Expect(again.Epoch).To(BeNumerically(">", want.Epoch), "so that a completion that stalled does not remove the object")
			want.Epoch = again.Epoch
			Expect(again).To(Equal(want),
				"%v: check_previously_completed matches the etags and sets etag = oetag (rgw_op.cc:6584 at v19.2.7, :7472 at v20.2.4)", st.Release())
		}
		Expect(c.Writes(testDataPool, "", headOID)).To(BeEquivalentTo(2))
		_, err = s.Complete(ctx, &op.Upload{ID: "2~nope", Bucket: rec, Key: key}, completeParts(etags[:1]))
		Expect(err).To(MatchError(op.ErrInternalError), "a lock on a missing object is ENOENT, and the etag does not match")
	})

	It("answers a re-sent completion with the head's crypt attrs, which the op decides, and the completion that wrote it with none", func(ctx SpecContext) {
		attrs := attrsWithACL(initiator)
		attrs[meta.AttrCryptMode] = []byte("SSE-KMS")
		attrs[meta.AttrCryptKeyID] = []byte("kid")
		up, err := s.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs})
		Expect(err).NotTo(HaveOccurred())
		part, err := s.PutPart(ctx, up, 1, bytes.NewReader([]byte("a")), op.PutParams{Attrs: partAttrs(), Size: 1})
		Expect(err).NotTo(HaveOccurred())
		first, err := s.Complete(ctx, up, completeParts([]string{part.ETag}))
		Expect(err).NotTo(HaveOccurred())
		Expect(first.Crypt).To(BeNil(), "the completion that wrote the head")
		settle(s)
		again, err := s.Complete(ctx, &op.Upload{ID: "2~bogusbogusbogus", Bucket: rec, Key: key}, completeParts([]string{part.ETag}))
		Expect(err).NotTo(HaveOccurred(), "an id that names no meta object meets the head the parts' ETag names")
		Expect(again.Crypt).To(Equal(map[string][]byte{meta.AttrCryptMode: []byte("SSE-KMS"), meta.AttrCryptKeyID: []byte("kid")}))
	})

	It("retries the meta object's removal after a racing part, and GCs the orphan but not the object's parts", func(ctx SpecContext) {
		up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
		mOID := metaOID(rec, "k", up.ID)
		raced := false
		cl, st, head := c, s, headOID
		cl.BeforeWrite(extraPoolName, "", mOID, func(*cephstate.Object) {
			if !raced && cl.Object(testDataPool, "", head) != nil {
				raced = true
				_, err := st.PutPart(ctx, up, 3, bytes.NewReader(bytes.Repeat([]byte("z"), 5<<20)), op.PutParams{Attrs: partAttrs(), Size: 5 << 20})
				Expect(err).NotTo(HaveOccurred())
			}
		})
		c.ResetCounters()
		res, err := s.Complete(ctx, up, completeParts(etags))
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		Expect(raced).To(BeTrue())
		Expect(res.Size).To(BeEquivalentTo(10<<20), "part 3 is not part of the object")
		Expect(c.Object(extraPoolName, "", mOID)).To(BeNil(), "the second removal succeeded")
		Expect(execMethods(c.WritesTo(extraPoolName, "", mOID))).To(HaveExactElements(
			"lock", "lock", "mp_upload_part_info_update", "inc", "assert_locked", "obj_remove", "check_conds", "assert_locked", "obj_remove", "check_conds"), "the lock, its renewal, part 3, two removals under the lock")
		for n := 1; n <= 3; n++ {
			_, ok := c.Entry(rookIndexPool, "", shard, partEntry(up, n))
			Expect(ok).To(BeFalse(), "part %d", n)
		}
		Expect(chainOIDs(allGCEntries(c))).To(ConsistOf(partHeadOID("k."+up.ID, 3), partShadowOID("k."+up.ID, 3, 1)),
			"cleanup_orphaned_parts collects part 3 alone: the completed parts' prefixes were processed")
		for _, oid := range []string{partHeadOID("k."+up.ID, 1), partShadowOID("k."+up.ID, 1, 1), partHeadOID("k."+up.ID, 2), partShadowOID("k."+up.ID, 2, 1)} {
			Expect(c.Object(testDataPool, "", oid)).NotTo(BeNil(), oid)
		}
	})

	Describe("under a spent memory budget", func() {
		// spend takes all the room s's memory budget has, whose starting
		// draws wait 50 ms, until the spec ends or release gives it back.
		var release func()
		spend := func() {
			release = s.FillMemoryBudgetForTest()
			DeferCleanup(func() { release() })
		}
		// unmoved checks that nothing drew on the budget since spend: it
		// holds what spend took, never held more, and no draw waited.
		unmoved := func() {
			GinkgoHelper()
			b := s.MemoryBudgetForTest()
			Expect(b.Held).To(Equal(b.Size))
			Expect(b.Peak).To(Equal(b.Size), "nothing taken past the budget")
			Expect(s.MemoryBudgetStats().PieceWaits).To(BeZero())
		}
		BeforeEach(func() { s.SetMemoryBudgetForTest(64<<20, 50*time.Millisecond) })

		It("finds an upload and lists its parts without drawing on the budget", func(ctx SpecContext) {
			up, _ := uploadWithParts(ctx, 5<<20, 5<<20)
			spend()
			got, err := s.GetUpload(ctx, rec, key, up.ID)
			Expect(err).NotTo(HaveOccurred())
			res, err := s.ListParts(ctx, got, 0, 1000)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Parts).To(HaveLen(2))
			unmoved()
		})

		It("aborts an upload without drawing on the budget", func(ctx SpecContext) {
			up, _ := uploadWithParts(ctx, 5<<20)
			spend()
			Expect(s.Abort(ctx, up)).To(Succeed())
			Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))).To(BeNil())
			unmoved()
		})

		It("completes an upload without drawing on the budget", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			spend()
			res, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Size).To(BeEquivalentTo(10 << 20))
			Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))).To(BeNil())
			unmoved()
		})

		It("retries the meta object's removal after a racing part without drawing on the budget", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			mOID := metaOID(rec, "k", up.ID)
			raced := false
			cl, st, head := c, s, headOID
			cl.BeforeWrite(extraPoolName, "", mOID, func(*cephstate.Object) {
				if !raced && cl.Object(testDataPool, "", head) != nil {
					raced = true
					// The racing part has room of its own, and the budget is
					// spent again before the retry reads the meta object.
					release()
					_, err := st.PutPart(ctx, up, 3, bytes.NewReader(bytes.Repeat([]byte("z"), 5<<20)), op.PutParams{Attrs: partAttrs(), Size: 5 << 20})
					Expect(err).NotTo(HaveOccurred())
					release = st.FillMemoryBudgetForTest()
				}
			})
			spend()
			_, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred())
			Expect(raced).To(BeTrue())
			Expect(c.Object(extraPoolName, "", mOID)).To(BeNil(), "the second removal succeeded")
			unmoved()
		})

		It("makes a part upload wait, and answers it SlowDown", func(ctx SpecContext) {
			up, _ := uploadWithParts(ctx, 5<<20)
			spend()
			_, err := s.PutPart(ctx, up, 2, bytes.NewReader(bytes.Repeat([]byte("z"), 5<<20)), op.PutParams{Attrs: partAttrs(), Size: 5 << 20})
			Expect(err).To(MatchError(op.ErrSlowDown))
		})
	})

	Describe("conditions and refused head writes", func() {
		It("refuses If-None-Match: * over an existing key before writing, leaving every part and its history in place", func(ctx SpecContext) {
			_, err := s.PutObject(ctx, rec, key, strings.NewReader("old"), op.PutParams{Attrs: attrsWithACL(alice), Size: 3, Tag: "t"})
			Expect(err).NotTo(HaveOccurred())
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			s.SetRandForTest(fixedRand(reprefix))
			r, err := s.PutPart(ctx, up, 2, bytes.NewReader(bytes.Repeat([]byte("y"), 5<<20)), op.PutParams{Attrs: partAttrs(), Size: 5 << 20})
			Expect(err).NotTo(HaveOccurred())
			etags[1] = r.ETag
			settle(s)
			up.IfNoneMatch = "*"
			_, err = s.Complete(ctx, up, completeParts(etags))
			Expect(err).To(MatchError(op.ErrPreconditionFailed))
			settle(s)
			Expect(c.Object(testDataPool, "", headOID).Data).To(Equal([]byte("old")))
			partsIntact(up, 1)
			_, ok := c.Entry(rookIndexPool, "", shard, partIndexKey("k."+reprefix, 2))
			Expect(ok).To(BeTrue(), "the re-uploaded part's entry")
			_, ok = c.Entry(rookIndexPool, "", shard, partEntry(up, 2))
			Expect(ok).To(BeTrue(), "the replaced part's entry, which a completion retires")
			Expect(allGCEntries(c)).To(BeEmpty(), "the replaced part is queued only once a head is written, where radosgw queues it first")
			Expect(c.Locks(extraPoolName, "", metaOID(rec, "k", up.ID), "RGWCompleteMultipart")).To(BeEmpty())
			up.IfNoneMatch = ""
			_, err = s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred(), "the upload can still be completed")
		})
		It("keeps every part's index entry when If-None-Match: * loses the race to create the key (tracker #80907)", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			raced := false
			cl, head := c, headOID
			cl.BeforeWrite(testDataPool, "", head, func(o *cephstate.Object) {
				if !raced && o == nil {
					raced = true
					cl.Put(testDataPool, "", head, []byte("racer"))
				}
			})
			up.IfNoneMatch = "*"
			_, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).To(MatchError(op.ErrPreconditionFailed))
			settle(s)
			Expect(raced).To(BeTrue())
			cancels := indexCompletions(c, shard, rgwcls.OpCancel)
			Expect(cancels).To(HaveLen(1))
			Expect(cancels[0].RemoveObjs).To(BeEmpty(), "radosgw's done_cancel sends remove_objs (rgw_rados.cc:3374 at v19.2.6)")
			partsIntact(up, 2)
			Expect(allGCEntries(c)).To(BeEmpty())
			Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID)).Xattrs).NotTo(HaveKey("user.rgw.mp_completion_tag"),
				"a head write that certainly failed takes its record back")
			up.IfNoneMatch = ""
			_, err = s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred(), "so the upload can still be completed")
		})
		It("honors If-None-Match: * on Tentacle", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			s2 := openStore(ctx, denc.Tentacle)
			_, err := s2.PutObject(ctx, rec, key, strings.NewReader("old"), op.PutParams{Attrs: attrsWithACL(alice), Size: 3, Tag: "t"})
			Expect(err).NotTo(HaveOccurred())
			up, etags := uploadOn(ctx, s2, 5<<20)
			up.IfNoneMatch = "*"
			_, err = s2.Complete(ctx, up, completeParts(etags))
			Expect(err).To(MatchError(op.ErrPreconditionFailed))
			Expect(c.Object(testDataPool, "", headOID).Data).To(Equal([]byte("old")))
		})
	})

	Describe("crash safety", func() {
		// leaveMeta completes up with its meta object's removal failing, as a
		// gateway that stops after the head write or a removal that keeps
		// failing leaves it.
		leaveMeta := func(ctx context.Context, up *op.Upload, etags []string) {
			GinkgoHelper()
			failMetaDeleteWith(up, syscall.EIO)
			_, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			mOID := metaOID(rec, "k", up.ID)
			Expect(c.Object(extraPoolName, "", mOID)).NotTo(BeNil(), "the failed removal left the meta object")
			c.BeforeWrite(extraPoolName, "", mOID, nil)
		}
		It("keeps the completion record after a head write that timed out, and refuses the retry, retiring nothing", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			up.WriteTag = "tx-first"
			c.FailNextWrite(testDataPool, "", headOID, syscall.ETIMEDOUT)
			_, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).To(MatchError(op.ErrRequestTimedOut))
			settle(s)
			partsIntact(up, 2)
			Expect(allGCEntries(c)).To(BeEmpty())
			mOID := metaOID(rec, "k", up.ID)
			Expect(c.Locks(extraPoolName, "", mOID, "RGWCompleteMultipart")).To(BeEmpty())
			Expect(c.Object(extraPoolName, "", mOID).Xattrs).To(HaveKeyWithValue("user.rgw.mp_completion_tag", []byte("tx-first\x00")),
				"the head may yet land, so the record stays (ceph/ceph#72103)")
			_, err = s.Complete(ctx, up, completeParts(etags))
			Expect(err).To(MatchError(op.ErrNoSuchUpload), "no head carries the recorded tag")
			Expect(c.Object(testDataPool, "", headOID)).To(BeNil())
			partsIntact(up, 2)
		})
		It("refuses a retry after a crash between the completion record and the head write", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			mOID := metaOID(rec, "k", up.ID)
			c.Edit(extraPoolName, "", mOID, func(obj *cephstate.Object) {
				obj.Xattrs["user.rgw.mp_completion_tag"] = []byte("tx-crashed\x00")
				obj.Xattrs["user.rgw.mp_completion_instance"] = []byte("null")
			})
			c.ResetCounters()
			_, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).To(MatchError(op.ErrNoSuchUpload), "upstream's trade-off: the upload must be aborted")
			Expect(c.Writes(testDataPool, "", headOID)).To(BeZero())
			Expect(execMethods(c.WritesTo(extraPoolName, "", mOID))).To(Equal([]string{"lock", "unlock"}))
			partsIntact(up, 2)
		})
		DescribeTable("refuses a retry once the completed object was replaced, leaving its queued parts unnamed (tracker #80896)",
			func(ctx SpecContext, replace func(ctx context.Context)) {
				up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
				up.WriteTag = "tx-first"
				leaveMeta(ctx, up, etags)
				replace(ctx)
				settle(s)
				queued := chainOIDs(allGCEntries(c))
				Expect(queued).To(ContainElements(partHeadOID("k."+up.ID, 1), partHeadOID("k."+up.ID, 2)), "the replacement queued the parts")
				headWrites := c.Writes(testDataPool, "", headOID)
				up.WriteTag = "tx-retry"
				_, err := s.Complete(ctx, up, completeParts(etags))
				Expect(err).To(MatchError(op.ErrNoSuchUpload))
				Expect(c.Writes(testDataPool, "", headOID)).To(Equal(headWrites), "no head over the queued parts")
				Expect(c.Locks(extraPoolName, "", metaOID(rec, "k", up.ID), "RGWCompleteMultipart")).To(BeEmpty())
			},
			Entry("by an overwrite", func(ctx context.Context) {
				_, err := s.PutObject(ctx, rec, key, strings.NewReader("new"), op.PutParams{Attrs: attrsWithACL(alice), Size: 3, Tag: "t"})
				Expect(err).NotTo(HaveOccurred())
			}),
			Entry("by a delete", func(ctx context.Context) {
				Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{})).Error().To(Succeed())
			}),
			Entry("by another upload of the same bytes, whose head has the same ETag and another tag", func(ctx context.Context) {
				s.SetRandForTest(fixedRand(secondPrefix))
				other, etags := uploadWithParts(ctx, 5<<20, 5<<20)
				other.WriteTag = "tx-other"
				_, err := s.Complete(ctx, other, completeParts(etags))
				Expect(err).NotTo(HaveOccurred())
			}),
		)
		It("finishes an earlier completion that a floor radosgw left without a record", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			up.WriteTag = "tx-first"
			leaveMeta(ctx, up, etags)
			c.Edit(extraPoolName, "", metaOID(rec, "k", up.ID), func(obj *cephstate.Object) {
				delete(obj.Xattrs, "user.rgw.mp_completion_tag")
				delete(obj.Xattrs, "user.rgw.mp_completion_instance")
			})
			headWrites := c.Writes(testDataPool, "", headOID)
			res, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred())
			Expect(res.ETag).To(Equal(mpETag(etags...)))
			Expect(c.Writes(testDataPool, "", headOID)).To(Equal(headWrites+1), "the head's version moves once")
			Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))).To(BeNil())
		})
		It("leaves the parts recoverable when the meta object's removal times out after the head write", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			up.WriteTag = "tx-first"
			failMetaDeleteWith(up, syscall.ETIMEDOUT)
			res, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred(), "radosgw logs the removal's failure and answers the completion")
			settle(s)
			Expect(res.ETag).To(Equal(mpETag(etags...)))
			partsIntact(up, 2)
			Expect(allGCEntries(c)).To(BeEmpty())
			Expect(c.Locks(extraPoolName, "", metaOID(rec, "k", up.ID), "RGWCompleteMultipart")).To(BeEmpty(), "unlocked")
			c.BeforeWrite(extraPoolName, "", metaOID(rec, "k", up.ID), nil)

			head := *c.Object(testDataPool, "", headOID)
			headWrites := c.Writes(testDataPool, "", headOID)
			up.WriteTag = "tx-retry"
			again, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			Expect(again.ETag).To(Equal(res.ETag))
			Expect(c.Writes(testDataPool, "", headOID)).To(Equal(headWrites+1), "the head's version moves once")
			head.Version = c.Object(testDataPool, "", headOID).Version
			Expect(*c.Object(testDataPool, "", headOID)).To(Equal(head), "and nothing else of it (tracker #80896)")
			Expect(c.Object(testDataPool, "", headOID).Xattrs).To(HaveKeyWithValue(meta.AttrIDTag, []byte("tx-first\x00")))
			Expect(allGCEntries(c)).To(BeEmpty(), "nothing of the object goes to the GC")
			Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))).To(BeNil(), "the retry finished the removal")
			for n := 1; n <= 2; n++ {
				_, ok := c.Entry(rookIndexPool, "", shard, partEntry(up, n))
				Expect(ok).To(BeFalse(), "part %d", n)
				Expect(c.Object(testDataPool, "", partHeadOID("k."+up.ID, n))).NotTo(BeNil(), "part %d's data", n)
			}
		})
		// A part registered once the head stands refuses the meta object's
		// removal, and the read that has to follow fails (docs/differences.md, "A
		// version reply that does not decode fails the read").
		DescribeTable("answers 200 and leaves the upload when its meta object cannot be read after a racing part",
			func(ctx SpecContext, instance string, again bool) {
				if instance != "" {
					rec.Info.Flags |= meta.BucketVersioned
					seedRecordInstance(c, rec)
				}
				up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
				up.WriteTag = "tx-first"
				complete := func() (*op.PutResult, error) {
					into := *up
					into.Key.Instance = instance
					return s.Complete(ctx, &into, completeParts(etags))
				}
				mOID := metaOID(rec, "k", up.ID)
				ofMeta := c.At(extraPoolName, "", mOID)
				var failed *cephtap.Arm
				c.On(ofMeta, cephtap.Calls("obj_remove")).Before(func(ctx context.Context, _ cephtap.Op) {
					_, err := s.PutPart(ctx, up, 3, bytes.NewReader(bytes.Repeat([]byte("z"), 5<<20)), op.PutParams{Attrs: partAttrs(), Size: 5 << 20})
					Expect(err).NotTo(HaveOccurred())
					failed = c.On(ofMeta, cephtap.Reads).Refuse(cephtap.EIO)
				}).Send()
				res, err := complete()
				Expect(err).NotTo(HaveOccurred(), "the object is stored")
				Expect(res.ETag).To(Equal(mpETag(etags...)))
				settle(s)
				Expect(failed.Hits()).To(Equal(1))
				listed := func() []op.Upload {
					GinkgoHelper()
					l, lerr := s.ListUploads(ctx, rec, op.ListUploadsParams{MaxUploads: 10})
					Expect(lerr).NotTo(HaveOccurred())
					return l.Uploads
				}
				Expect(listed()).To(HaveLen(1))
				Expect(c.Object(extraPoolName, "", mOID).Xattrs).To(HaveKeyWithValue("user.rgw.mp_completion_tag", []byte("tx-first\x00")))
				Expect(allGCEntries(c)).To(BeEmpty())
				for n := 1; n <= 3; n++ {
					Expect(c.Object(testDataPool, "", partHeadOID("k."+up.ID, n))).NotTo(BeNil(), "part %d's data", n)
					_, ok := c.Entry(rookIndexPool, "", shard, partEntry(up, n))
					Expect(ok).To(BeTrue(), "part %d's entry, as the upload may be completed anew", n)
				}

				if again {
					Expect(complete()).To(HaveField("ETag", res.ETag))
				} else {
					Expect(s.Abort(ctx, up)).To(Succeed())
				}
				settle(s)
				Expect(listed()).To(BeEmpty())
				Expect(c.Object(extraPoolName, "", mOID)).To(BeNil())
				for n := 1; n <= 3; n++ {
					_, ok := c.Entry(rookIndexPool, "", shard, partEntry(up, n))
					Expect(ok).To(BeFalse(), "part %d", n)
				}
				Expect(chainOIDs(allGCEntries(c))).To(ConsistOf(partHeadOID("k."+up.ID, 3), partShadowOID("k."+up.ID, 3, 1)), "the racing part alone")
				st, err := s.StatObject(ctx, rec, key)
				Expect(err).NotTo(HaveOccurred())
				Expect(readBack(ctx, s, st, 0, st.Size)).To(Equal(append(bytes.Repeat([]byte("a"), 5<<20), bytes.Repeat([]byte("b"), 5<<20)...)))
			},
			Entry("which an abort ends", "", false),
			Entry("which the completion sent again ends", "", true),
			Entry("of a version, which an abort ends", "v1", false),
			Entry("of a version, which the completion sent again ends", "v1", true),
		)
		It("does not rewrite or GC a completed object whose meta object a failed removal left (tracker #80896)", func(ctx SpecContext) {
			up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
			up.WriteTag = "tx-first"
			failMetaDeleteWith(up, syscall.EIO)
			_, err := s.Complete(ctx, up, completeParts(etags))
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			mOID := metaOID(rec, "k", up.ID)
			Expect(c.Object(extraPoolName, "", mOID)).NotTo(BeNil(), "the failed removal left the meta object")
			c.BeforeWrite(extraPoolName, "", mOID, nil)

			By("a later part makes the retry's parts differ from the object's")
			r, err := s.PutPart(ctx, up, 3, strings.NewReader("tail"), op.PutParams{Attrs: partAttrs(), Size: 4})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			headWrites := c.Writes(testDataPool, "", headOID)
			_, err = s.Complete(ctx, up, completeParts(append(slices.Clone(etags), r.ETag)))
			Expect(err).To(MatchError(op.ErrNoSuchUpload), "the upload's parts already back the object")
			Expect(c.Writes(testDataPool, "", headOID)).To(Equal(headWrites))
			Expect(allGCEntries(c)).To(BeEmpty())
			Expect(c.Locks(extraPoolName, "", mOID, "RGWCompleteMultipart")).To(BeEmpty())
			for n := 1; n <= 2; n++ {
				Expect(c.Object(testDataPool, "", partHeadOID("k."+up.ID, n))).NotTo(BeNil(), "part %d's data", n)
			}
		})
	})

	It("answers success to a completion that loses its head write's race, and leaks its parts' current objects as radosgw does", func(ctx SpecContext) {
		_, err := s.PutObject(ctx, rec, key, strings.NewReader("old"), op.PutParams{Attrs: attrsWithACL(alice), Size: 3, Tag: "t"})
		Expect(err).NotTo(HaveOccurred())
		up, etags := uploadWithParts(ctx, 5<<20, 5<<20)
		writes := 0
		c.BeforeWrite(testDataPool, "", headOID, func(o *cephstate.Object) {
			writes++
			if writes == 2 { // the guarded pass, after the exclusive create met the head
				o.Mtime = o.Mtime.Add(time.Second)
				for _, name := range []string{meta.AttrIDTag, meta.AttrTailTag, meta.AttrETag} {
					o.Xattrs[name] = []byte("racer\x00")
				}
			}
		})
		res, err := s.Complete(ctx, up, completeParts(etags))
		Expect(err).NotTo(HaveOccurred(), "done_cancel answers a lost race without conditions as success (rgw_rados.cc:3388-3391 at v19.2.6)")
		settle(s)
		Expect(writes).To(Equal(2))
		Expect(res.ETag).To(Equal(mpETag(etags...)))
		Expect([]any{res.Mtime, res.Epoch}).To(Equal([]any{mtime, uint64(0)}), "the time the head would have carried; no version")
		Expect(c.Object(testDataPool, "", headOID).Data).To(Equal([]byte("old")), "the racer's object stands")
		Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))).To(BeNil(), "the upload is gone")
		for n := 1; n <= 2; n++ {
			Expect(c.Object(testDataPool, "", partHeadOID("k."+up.ID, n))).NotTo(BeNil(), "part %d's data leaks", n)
			_, ok := c.Entry(rookIndexPool, "", shard, partEntry(up, n))
			Expect(ok).To(BeFalse(), "part %d's entry went with the upload", n)
		}
		Expect(allGCEntries(c)).To(BeEmpty(), "a racing completion of the same upload may name the parts' current objects, so none goes to the GC; only earlier uploads of a part would, and none was uploaded again here")
	})

	It("merges radosgw-written compressed parts' block maps and refuses a codec change", func(ctx SpecContext) {
		attrs := attrsWithACL(initiator)
		up, err := s.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		target := meta.Obj{Bucket: rec.Info.Bucket, Key: key}
		prefix := "k." + up.ID
		seed := func(n uint32, codec string) string {
			m := meta.NewPartManifest(target, rec.Info.PlacementRule, meta.PlacementRule{Name: "default-placement"}, prefix, n, 4<<20)
			m.SetObjSize(3 << 20)
			etag := md5hex(codec + strconv.Itoa(int(n)))
			info := meta.UploadPartInfo{
				Num: n, Size: 3 << 20, AccountedSize: 5 << 20, ETag: etag, Modified: mtime, Manifest: m,
				Compression: meta.CompressionInfo{Type: codec, OrigSize: 5 << 20, Blocks: []meta.CompressionBlock{{OldOfs: 0, NewOfs: 0, Len: 3 << 20}}},
			}
			c.Edit(extraPoolName, "", metaOID(rec, "k", up.ID), func(o *cephstate.Object) {
				o.Omap[meta.MultipartPartKey(n)] = encodeAt(info, cephlink.Release())
			})
			c.Put(testDataPool, "", partHeadOID(prefix, int(n)), bytes.Repeat([]byte("c"), 3<<20))
			return etag
		}
		e1, e2 := seed(1, "zlib"), seed(2, "zlib")
		res, err := s.Complete(ctx, up, completeParts([]string{e1, e2}))
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Size).To(BeEquivalentTo(6<<20), "the stored sizes")
		head := c.Object(testDataPool, "", headOID)
		ci := meta.DecodeCompressionInfo(denc.NewDecoder(head.Xattrs[meta.AttrCompression]))
		Expect(ci.Type).To(Equal("zlib"))
		Expect(ci.OrigSize).To(BeEquivalentTo(10 << 20))
		Expect(ci.Blocks).To(Equal([]meta.CompressionBlock{{OldOfs: 0, NewOfs: 0, Len: 3 << 20}, {OldOfs: 5 << 20, NewOfs: 3 << 20, Len: 3 << 20}}),
			"rgw_sal_rados.cc:3545-3566 at v19.2.6")
		settle(s)
		en, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect([]uint64{en.Meta.Size, en.Meta.AccountedSize}).To(Equal([]uint64{6 << 20, 10 << 20}))

		By("a codec change between parts")
		s.SetRandForTest(fixedRand(secondPrefix))
		up, err = s.CreateUpload(ctx, rec, key, op.UploadParams{Owner: initiator, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrs})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		prefix = "k." + up.ID
		f1, f2 := seed(1, "zlib"), seed(2, "snappy")
		headWrites := c.Writes(testDataPool, "", headOID)
		_, err = s.Complete(ctx, up, completeParts([]string{f1, f2}))
		Expect(err).To(MatchError(op.ErrInvalidPart), "rgw_sal_rados.cc:3531-3543 at v19.2.6")
		Expect(c.Writes(testDataPool, "", headOID)).To(Equal(headWrites))
		Expect(c.Object(extraPoolName, "", metaOID(rec, "k", up.ID))).NotTo(BeNil())
	})
})
