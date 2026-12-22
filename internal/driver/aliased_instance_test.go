package driver_test

import (
	"bytes"
	"context"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// aliasedKey is the version a request names, whose instance holds an
// underscore, and aliasedOwner the version whose head its name spells: OID
// joins the instance and the name with "_" and escapes neither, so both name
// "_:x_y_k", which parse_raw_oid reads back as aliasedOwner.
var (
	aliasedKey   = meta.ObjKey{Name: "k", Instance: "x_y"}
	aliasedOwner = meta.ObjKey{Name: "y_k", Instance: "x"}
)

// The driver answers aliasedKey as a version that does not exist and refuses
// to name its head, so no request authorized on "k" reaches aliasedOwner's
// version (docs/differences.md, "A version id holding an underscore names no
// version").
var _ = Describe("a version id holding an underscore", func() {
	var (
		c     *fakerados.Cluster
		s     *driver.Store
		rec   *op.BucketRecord
		logs  *gbytes.Buffer
		mtime time.Time
	)
	shard := func() string { return indexShardOID(rec, aliasedKey.Name) }
	// seedVersion writes v's head and completes its instance entry, as a
	// versioned write leaves them: the head of other is the head aliasedKey
	// names too.
	seedVersion := func(ctx context.Context, v meta.ObjKey) {
		GinkgoHelper()
		x := s.NewIndexOpForTest(rec, v, "idtag-"+v.Instance)
		x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		ver := writeInstanceHead(ctx, c, v)
		Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: ver}, versionMeta(v))).To(Succeed())
		settle(s)
	}
	// seedEntry completes v's instance entry over the head already there,
	// without writing one, as a radosgw's write naming a versionId on a
	// bucket whose versioning is not enabled left an entry
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498 at v20.2.4).
	seedEntry := func(ctx context.Context, v meta.ObjKey) {
		GinkgoHelper()
		x := s.NewIndexOpForTest(rec, v, "idtag-"+v.Instance)
		x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		head := c.Object(testDataPool, "", instanceHeadOID(v))
		Expect(head).NotTo(BeNil(), "the head %s is seeded", instanceHeadOID(v))
		Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: head.Version}, versionMeta(v))).To(Succeed())
		settle(s)
	}
	// tailOIDsOf lists v's stripes past its head, from its manifest.
	tailOIDsOf := func(ctx context.Context, v meta.ObjKey) []string {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, v)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Manifest).NotTo(BeNil(), "%s has a manifest", v)
		stripes, err := st.Manifest.Stripes()
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for _, sp := range stripes {
			if oid := sp.OID(); oid != instanceHeadOID(v) {
				out = append(out, oid)
			}
		}
		Expect(out).NotTo(BeEmpty(), "%s has tails", v)
		return out
	}
	// unseedEntries takes every index entry of name out of its shard,
	// answering how many it removed, so that a head can be left with no entry
	// of its own pair naming it.
	unseedEntries := func(name string) []string {
		GinkgoHelper()
		settle(s)
		obj := c.Object(rookIndexPool, "", indexShardOID(rec, name))
		Expect(obj).NotTo(BeNil(), "the shard of %s", name)
		var out []string
		for k := range obj.Omap {
			if strings.HasPrefix(k, name) {
				delete(obj.Omap, k)
				out = append(out, strconv.Quote(k))
			}
		}
		return out
	}
	// instanceEntries names the two versions whose instance entry the shard of
	// their own name holds.
	instanceEntries := func() []string {
		GinkgoHelper()
		settle(s)
		var out []string
		for _, v := range []meta.ObjKey{aliasedKey, aliasedOwner} {
			if _, ok := c.InstanceEntry(rookIndexPool, "", indexShardOID(rec, v.Name), rgwcls.ObjKey{Name: v.Name, Instance: v.Instance}); ok {
				out = append(out, v.Name+"@"+v.Instance)
			}
		}
		return out
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			BeforeEach(func(ctx SpecContext) {
				mtime = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)
				logs = gbytes.NewBuffer()
				DeferCleanup(driver.CaptureLog(logs))
				c = newPutCluster()
				c.SetClock(func() time.Time { return mtime })
				s = openPutStore(ctx, c, rel, map[string]string{"rgw_cache_enabled": "false"}, mtime)
				DeferCleanup(s.Close)
				rec = testBucket(putBucketID, 11)
				rec.Info.Flags |= meta.BucketVersioned
				seedShards(c, rec)
				seedRecordInstance(c, rec)
			})
			AfterEach(func() { settle(s) })

			It("names one head with the version whose instance holds none", func() {
				Expect(aliasedKey.OID()).To(Equal(aliasedOwner.OID()))
				Expect(instanceHeadOID(aliasedKey)).To(Equal(instanceHeadOID(aliasedOwner)))
			})

			It("reads as a version that does not exist, reading neither that head nor the index", func(ctx SpecContext) {
				seedVersion(ctx, aliasedOwner)
				c.ResetCounters()
				gone := &op.ObjectState{Bucket: rec, Key: aliasedKey}
				st, err := s.StatObject(ctx, rec, aliasedKey)
				Expect(err).NotTo(HaveOccurred())
				Expect(st).To(Equal(gone))
				st, err = s.PrefetchObject(ctx, rec, aliasedKey)
				Expect(err).NotTo(HaveOccurred())
				Expect(st).To(Equal(gone))
				st, err = s.StatForRemoval(ctx, rec, aliasedKey)
				Expect(err).NotTo(HaveOccurred())
				Expect(st).To(Equal(gone))
				Expect(c.Reads(testDataPool, "", instanceHeadOID(aliasedKey))).To(BeZero(), "the head its name spells")
				Expect(c.Reads(rookIndexPool, "", shard())).To(BeZero(), "no entry of it is looked up")

				read, err := s.StatObject(ctx, rec, aliasedOwner)
				Expect(err).NotTo(HaveOccurred())
				Expect(read.Exists).To(BeTrue(), "the version that owns the head still reads")
			})

			It("reads the null version and an instance holding no underscore as before", func(ctx SpecContext) {
				seedVersion(ctx, aliasedOwner)
				plain := meta.ObjKey{Name: "p"}
				body := []byte("p")
				_, err := s.PutObject(ctx, rec, plain, bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "p", Instance: meta.NullInstance})
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue(), "null never reaches a head's name")
				st, err = s.StatObject(ctx, rec, aliasedOwner)
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeTrue())
			})

			It("refuses an attr write of it, writing no attr and no index entry", func(ctx SpecContext) {
				seedVersion(ctx, aliasedOwner)
				before := c.Object(testDataPool, "", instanceHeadOID(aliasedOwner)).Xattrs[meta.AttrETag]
				c.ResetCounters()
				st := &op.ObjectState{Bucket: rec, Key: aliasedKey, Exists: true, Mtime: mtime}
				err := s.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrETag: []byte("stolen")}, nil)
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				Expect(c.Writes(testDataPool, "", instanceHeadOID(aliasedKey))).To(BeZero())
				Expect(c.Writes(rookIndexPool, "", shard())).To(BeZero(), "no entry is prepared for it")
				Expect(c.Object(testDataPool, "", instanceHeadOID(aliasedOwner)).Xattrs[meta.AttrETag]).To(Equal(before))
			})

			It("answers a delete of it as a version that does not exist, leaving the entry and the head", func(ctx SpecContext) {
				seedVersion(ctx, aliasedOwner)
				seedEntry(ctx, aliasedKey)
				Expect(instanceEntries()).To(ConsistOf("k@x_y", "y_k@x"))
				c.ResetCounters()
				res, err := s.DeleteObject(ctx, rec, aliasedKey, op.DeleteParams{})
				Expect(res).To(BeNil())
				Expect(err).To(MatchError(op.ErrNoSuchKey), "the op answers it 204, as it answers a missing version")
				Expect(c.Reads(rookIndexPool, "", shard())).To(BeZero(), "no entry of it is read")
				Expect(c.Writes(rookIndexPool, "", shard())).To(BeZero(), "and none unlinked")
				Expect(c.Writes(testDataPool, "", instanceHeadOID(aliasedKey))).To(BeZero())
				Expect(instanceEntries()).To(ConsistOf("k@x_y", "y_k@x"))
				Expect(c.Object(testDataPool, "", instanceHeadOID(aliasedOwner))).NotTo(BeNil(), "the head its name spells stays")
			})

			It("answers a delete of it on a bucket whose versioning was never enabled the same way", func(ctx SpecContext) {
				rec.Info.Flags &^= meta.BucketVersioned
				writeInstanceHead(ctx, c, aliasedOwner)
				c.ResetCounters()
				_, err := s.DeleteObject(ctx, rec, aliasedKey, op.DeleteParams{})
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				Expect(c.Reads(testDataPool, "", instanceHeadOID(aliasedKey))).To(BeZero())
				Expect(c.Writes(rookIndexPool, "", shard())).To(BeZero())
			})

			It("is listed and not served, and the bypass-gc purge frees the head its name spells and its tails", func(ctx SpecContext) {
				// An entry at the aliased instance in the plain range, and the
				// head it names, holding its data: the head is written as the
				// pair its name also answers for, since the driver refuses a
				// write at the aliased instance, and that pair's own entries
				// are then taken out of the shard, so the aliased entry is the
				// one name for the head.
				//
				// The entry is hand-seeded. A write naming the instance leaves
				// more than this — a version marker, a list entry, an OLH data
				// entry and an OLH head — and that shape can only be written
				// before this change, so it was captured there instead
				// (.superpowers/sdd/reviews/V32-adversarial.md, probes P7 and
				// P8) and measured to free the same head and tail here.
				rec.Info.Flags &^= meta.BucketVersioned
				body := bytes.Repeat([]byte("d"), 6<<20)
				_, err := s.PutObject(ctx, rec, aliasedOwner, bytes.NewReader(body),
					op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				head := c.Object(testDataPool, "", instanceHeadOID(aliasedKey))
				Expect(head).NotTo(BeNil(), "the head both pairs name")
				tails := tailOIDsOf(ctx, aliasedOwner)
				Expect(unseedEntries(aliasedOwner.Name)).NotTo(BeEmpty(), "the owner pair's own entries are taken out")
				Expect(unseedEntries(aliasedOwner.Name)).To(BeEmpty(), "so no entry of its own names that head")
				en := entry(aliasedKey.Name, uint64(len(body)))
				en.Key.Instance = aliasedKey.Instance
				seedIndexEntry(c, rookIndexPool, indexShardOID(rec, aliasedKey.Name), en)

				res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, AllowUnordered: true, MaxKeys: 100})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Entries).To(HaveLen(1))
				Expect(res.Entries[0].Key).To(Equal(aliasedKey), "the listing shows it")
				st, err := s.StatObject(ctx, rec, aliasedKey)
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeFalse(), "and no read serves it")

				Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed(),
					"the purge runs at all: its head read builds the name past the refusal (purgeRef)")
				settle(s)
				Expect(c.Object(testDataPool, "", instanceHeadOID(aliasedKey))).To(BeNil(),
					"and frees the head, which no request can reach")
				for _, oid := range tails {
					Expect(c.Object(testDataPool, "", oid)).To(BeNil(), "the tail %s is released", oid)
				}
				// The entry stays, and with it the bucket: the purge's
				// complete_del acts on the key's instance entry rather than
				// this plain-range one, and checkBucketEmpty runs whether or
				// not the bucket was purged, so no path removes a bucket whose
				// entry stays listed. One the check suggests away is another
				// matter: the spec below removes that bucket.
				// Measured the same before this change
				// (docs/differences.md, "A version id holding an underscore
				// names no version").
				Expect(deletePurged(ctx, s, rec)).To(MatchError(op.ErrBucketNotEmpty))
			})

			It("leaves a listing's check of a pending entry at it to reconcile the entry away", func(ctx SpecContext) {
				// needsDiskCheck's shape: a plain-range entry whose head the
				// listing must read again, here at the aliased instance. The
				// check is a reconciliation, not a request, so it must find no
				// head rather than the refusal, which would fail the listing
				// and with it every purge and every bucket removal, each of
				// which starts with a listing. Whether a gateway's own write
				// can leave this shape in the plain range is unsettled — a
				// prepare keys the bucket-index-prefixed instance entry, which
				// a listing skips — so this pins the path, not a reachable
				// state (.superpowers/sdd/reviews/V32-adversarial.md, F3).
				// This entry has no head. One at such an instance whose head
				// does exist is dropped from the listing too, and then the
				// purge never sees it (`unfollowedHeads.StatObject`;
				// .superpowers/sdd/reviews/V32-rereview.md, P9).
				rec.Info.Flags &^= meta.BucketVersioned
				en := entry(aliasedKey.Name, 7)
				en.Key.Instance = aliasedKey.Instance
				en.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{
					State: rgwcls.PendingModify, Timestamp: indexMtime, Op: uint8(rgwcls.OpAdd),
				}}}
				seedIndexEntry(c, rookIndexPool, indexShardOID(rec, aliasedKey.Name), en)

				ordered, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100})
				Expect(err).NotTo(HaveOccurred(), "the ordered listing")
				Expect(ordered.Entries).To(BeEmpty(), "the check found no head, so the entry is not listed")
				_, err = s.ListObjects(ctx, rec, op.ListObjectsParams{AllowUnordered: true, ListVersions: true, MaxKeys: 100})
				Expect(err).NotTo(HaveOccurred(), "the unordered listing")
				Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
				settle(s)
				Expect(deletePurged(ctx, s, rec)).To(Succeed(),
					"the entry suggested away leaves the bucket empty, as it did before this change")
			})

			It("drops a pending entry at it whose head exists, so the purge leaves that head behind", func(ctx SpecContext) {
				// The spec above with the head present. The check is told
				// there is no head, so the entry is suggested away, the
				// bypass-gc purge lists the same way and never sees it, and
				// the head and its tails are then reclaimed by nothing while
				// the bucket delete succeeds over them.
				//
				// This asserts a COST, not a desired outcome: before the
				// listing's check answered noVersion, that purge freed this
				// head. **V41**, reading the pending-entry disk check's head
				// through purgeRef, is the task that must flip it — it would
				// keep the entry listed and let the purge free it. A failure
				// here means either V41 landed, in which case this spec is what
				// changes, or something else altered that path, in which case
				// it is the tripwire doing its job
				// (.superpowers/sdd/reviews/V32-rereview.md, probe P9;
				// docs/differences.md, "A version id holding an underscore
				// names no version").
				rec.Info.Flags &^= meta.BucketVersioned
				body := bytes.Repeat([]byte("d"), 6<<20)
				_, err := s.PutObject(ctx, rec, aliasedOwner, bytes.NewReader(body),
					op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(c.Object(testDataPool, "", instanceHeadOID(aliasedKey))).NotTo(BeNil(), "the head both pairs name")
				tails := tailOIDsOf(ctx, aliasedOwner)
				Expect(unseedEntries(aliasedOwner.Name)).NotTo(BeEmpty(), "the owner pair's own entries are taken out")
				en := entry(aliasedKey.Name, uint64(len(body)))
				en.Key.Instance = aliasedKey.Instance
				en.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{
					State: rgwcls.PendingModify, Timestamp: indexMtime, Op: uint8(rgwcls.OpAdd),
				}}}
				seedIndexEntry(c, rookIndexPool, indexShardOID(rec, aliasedKey.Name), en)

				listed, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 100})
				Expect(err).NotTo(HaveOccurred())
				Expect(listed.Entries).To(BeEmpty(), "the entry is dropped although its head is there")
				Expect(s.PurgeBypassGC(ctx, heldAs(rec))).To(Succeed())
				settle(s)
				Expect(c.Object(testDataPool, "", instanceHeadOID(aliasedKey))).NotTo(BeNil(),
					"so the purge never reaches the head")
				for _, oid := range tails {
					Expect(c.Object(testDataPool, "", oid)).NotTo(BeNil(), "nor the tail %s", oid)
				}
				Expect(deletePurged(ctx, s, rec)).To(Succeed(), "and the bucket goes over them")
			})
		})
	}
})
