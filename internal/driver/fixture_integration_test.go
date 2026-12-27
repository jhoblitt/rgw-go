//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"io"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// What the driver's shared fixtures leave on a cluster is what gateways then
// find there.
var _ = Describe("the driver's fixtures on a cluster", cephtest.CheckCluster, func() {
	var (
		c   *site
		rel denc.Release
		// s has written what a spec stages, and other has seen none of it.
		s, other *driver.Store
		rec      *op.BucketRecord
		shard    string
		at       time.Time
		k        meta.ObjKey
	)

	BeforeEach(func(ctx SpecContext) {
		at, k = time.Date(2026, 10, 4, 12, 0, 0, 0, time.UTC), meta.ObjKey{Name: "k"}
		c, rel = newPutSite(ctx), cephlink.Release()
		s = openPutStore(ctx, c, rel, nil, at)
		other = openPutStore(ctx, c, rel, nil, at)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
	})

	put := func(ctx context.Context, key meta.ObjKey, body string) *op.PutResult {
		GinkgoHelper()
		res, err := s.PutObject(ctx, rec, key, strings.NewReader(body), op.PutParams{Attrs: attrsWithACL(alice), Size: int64(len(body)), Mtime: at})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		return res
	}
	// get is what the other gateway serves at key: the body, or "404".
	get := func(ctx context.Context, key meta.ObjKey) string {
		GinkgoHelper()
		st, err := other.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		if !st.Exists || st.DeleteMarker {
			return "404"
		}
		return string(readBack(ctx, other, st, 0, st.Size))
	}

	It("store an object as radosgw would, for another gateway to serve", func(ctx SpecContext) {
		c.ResetCounters()
		res := put(ctx, k, "hello")
		Expect(get(ctx, k)).To(Equal("hello"))

		head := c.Object(testDataPool, "", olhHeadOID(k))
		Expect(head.Data).To(BeEquivalentTo("hello"))
		Expect(head.Version).To(Equal(res.Epoch))
		Expect(head.Mtime).To(BeTemporally("==", at))
		Expect(head.Xattrs).To(HaveKeyWithValue("user.rgw.source_zone", []byte{0x39, 0x30, 0, 0}), "the short id of the period's map")
		en, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect(en.Ver).To(Equal(rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: res.Epoch}))
		Expect(indexCompletions(c, shard, rgwcls.OpAdd)).To(HaveLen(1))
		Expect(execMethods(c.written(rookIndexPool, "", shard))).To(ContainElements("bucket_prepare_op", "bucket_complete_op"))
		Expect(poolObjects(ctx, c, testDataPool, "")).To(ConsistOf(olhHeadOID(k)))
		Expect(allGCEntries(c)).To(BeEmpty())
		expectReadableChecksums(c)
	})

	It("store a bucket, its owner and its entries", func(ctx SpecContext) {
		bob := meta.NewUserInfo()
		bob.UserID, bob.DisplayName, bob.Email = meta.UserID{ID: "bob"}, "Bob", "Bob@example.com"
		bob.AccessKeys = map[string]meta.AccessKey{"BOBKEY": {ID: "BOBKEY", Secret: "secret", Active: true}}
		seedUser(c, bob, nil, meta.ObjVersion{Ver: 1, Tag: "bob"})
		u, err := other.GetUserByAccessKey(ctx, "BOBKEY")
		Expect(err).NotTo(HaveOccurred())
		Expect(u.Info.DisplayName).To(Equal("Bob"))

		rec.Info.Owner = bobOwner
		v := meta.ObjVersion{Ver: 3, Tag: "ep"}
		seedBucket(c, rec.Info, attrsWithACL(bobOwner), v, meta.ObjVersion{Ver: 2, Tag: "instance"})
		Expect(storedVersion(c, rec.Info.Bucket.EntryPointOID())).To(Equal(v))
		got, err := other.GetBucketUncached(ctx, "", rec.Info.Bucket.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Info.Owner).To(Equal(bobOwner))
		Expect(got.Info.Bucket).To(Equal(rec.Info.Bucket))

		for _, name := range []string{"a", "b"} {
			seedIndexEntry(c, rookIndexPool, indexShardOID(rec, name), entry(name, 5))
		}
		res, err := other.ListObjects(ctx, got, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(HaveLen(2))
		stats := map[uint8]rgwcls.CategoryStats{rgwcls.CategoryMain: {TotalSize: 5, NumEntries: 1, ActualSize: 5}}
		seedShardHeader(c, rookIndexPool, indexShardOID(rec, "a"), rgwcls.DirHeader{Stats: stats})
		Expect(c.Header(rookIndexPool, "", indexShardOID(rec, "a")).Stats).To(Equal(stats))
		Expect(c.Object(rookIndexPool, "", indexShardOID(rec, "a")).Omap).To(HaveKey("a"), "a header keeps the entries")
	})

	It("change the zone and its period before a gateway reads them", func(ctx SpecContext) {
		withCompressionClasses(c, compression.Snappy)
		editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			p.PeriodMap.ShortZoneIDs[putZoneID] = 7
		})
		s = openPutStore(ctx, c, rel, nil, at)
		class := compClass(compression.Snappy)
		body := strings.Repeat("squeeze ", 1<<10)
		_, err := s.PutObject(ctx, rec, k, strings.NewReader(body), op.PutParams{
			Attrs: attrsWithACL(alice), Size: int64(len(body)), StorageClass: class,
		})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		head := c.Object(testDataPool, "", olhHeadOID(k))
		Expect(len(head.Data)).To(BeNumerically("<", len(body)))
		Expect(head.Xattrs).To(HaveKeyWithValue("user.rgw.source_zone", []byte{7, 0, 0, 0}))

		removeRoot(ctx, c, meta.ZoneInfoOID(putZoneID))
		Expect(openOn(ctx, c, nil, driver.Options{})).Error().To(HaveOccurred(), "a gateway with no zone")
	})

	It("leave an upload with its parts and its lock", func(ctx SpecContext) {
		const id = "2~upload"
		seedMeta(ctx, c, rec, "k", id, meta.PlacementRule{Name: "default-placement"}, attrsWithACL(alice), nil)
		oid := metaOID(rec, "k", id)
		seedPartInfo(c, oid, "part.00000001", 1, md5hex("one"))
		Expect(storedPart(c, oid, "part.00000001").ETag).To(Equal(md5hex("one")))
		up, err := other.GetUpload(ctx, rec, k, id)
		Expect(err).NotTo(HaveOccurred())
		res, err := other.ListParts(ctx, up, 0, 10)
		Expect(err).NotTo(HaveOccurred())
		Expect(partNumbers(res.Parts)).To(Equal([]int{1}))

		holdLock(ctx, c, oid)
		lockers := c.Locks(extraPoolName, "", oid, "RGWCompleteMultipart")
		Expect(lockers).To(HaveLen(1))
		Expect(lockers[0].Client).To(Equal("client.999"))
		Expect(other.Abort(ctx, up)).NotTo(Succeed(), "another client holds the lock")
		releaseLock(c, oid)
		Expect(c.Locks(extraPoolName, "", oid, "RGWCompleteMultipart")).To(BeEmpty())
		lockedOnce(c, oid)
		Expect(other.Abort(ctx, up)).To(Succeed(), "nobody holds the lock")
		Expect(c.Object(extraPoolName, "", oid)).To(BeNil())
	})

	It("commit a reshard under a gateway's write, and under its read", func(ctx SpecContext) {
		next := commitReshardBefore(c, rec, "k")
		put(ctx, k, "hello")
		Expect(c.Object(rookIndexPool, "", shard)).To(BeNil(), "the reshard took the old shard")
		_, ok := c.Entry(rookIndexPool, "", indexShardOID(next, "k"), "k")
		Expect(ok).To(BeTrue(), "the write went on at the next generation")

		third := commitReshardBeforeRead(c, next, "k")
		c.ResetCounters()
		Expect(s.PutObject(ctx, next, meta.ObjKey{Name: "k", Instance: "v1"}, strings.NewReader("v1"), op.PutParams{
			Attrs: attrsWithACL(alice), Size: 2, Mtime: at,
		})).Error().NotTo(HaveOccurred())
		settle(s)
		_, ok = c.InstanceEntry(rookIndexPool, "", indexShardOID(third, "k"), rgwcls.ObjKey{Name: "k", Instance: "v1"})
		Expect(ok).To(BeTrue(), "the version is linked at the third generation")
	})

	It("rename every version to an instance that holds an underscore", func(ctx SpecContext) {
		rec.Info.Flags |= meta.BucketVersioned
		put(ctx, meta.ObjKey{Name: "k", Instance: writableInstance}, "hello")
		Expect(get(ctx, k)).To(Equal("hello"))
		aliasVersions(c)
		Expect(c.Object(testDataPool, "", instanceHeadOID(aliasedKey))).To(HaveField("Data", []byte("hello")))
		Expect(c.Object(testDataPool, "", instanceHeadOID(meta.ObjKey{Name: "k", Instance: writableInstance}))).To(BeNil())
		olh, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect(olh.Key.Instance).To(Equal(aliasedKey.Instance))
		Expect(get(ctx, aliasedKey)).To(Equal("404"), "the driver serves no version of such a name")
		res, err := other.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(HaveExactElements(HaveField("Key", aliasedKey)))
	})

	It("hold a gateway's writes, refuse them and lose their replies, by the fixture's names", func(ctx SpecContext) {
		c.FailNextWrite(testDataPool, "", olhHeadOID(k), syscall.EIO)
		Expect(s.PutObject(ctx, rec, k, strings.NewReader("lost"), op.PutParams{Attrs: attrsWithACL(alice), Size: 4})).Error().To(HaveOccurred())
		settle(s)
		Expect(get(ctx, k)).To(Equal("404"))

		racer := []byte("tx-racer\x00")
		put(ctx, k, "hello")
		writes := 0
		c.beforeWrite(testDataPool, "", olhHeadOID(k), func(o *stored) {
			// The first is the exclusive create, which finds the object. A racer
			// that left the ETag would be one that set an attribute, and the
			// write would go again.
			if writes++; writes == 2 {
				o.Mtime = o.Mtime.Add(time.Second)
				for _, name := range []string{meta.AttrIDTag, meta.AttrTailTag, meta.AttrETag} {
					o.Xattrs[name] = racer
				}
			}
		})
		put(ctx, k, "second")
		Expect(get(ctx, k)).To(Equal("hello"), "a writer that lost to the racer leaves the head as it is")
		Expect(c.Object(testDataPool, "", olhHeadOID(k)).Xattrs).To(HaveKeyWithValue(meta.AttrIDTag, racer))
	})

	It("refuse a gateway of a release that is not the cluster's", func(ctx SpecContext) {
		wrong := denc.Squid
		if rel == denc.Squid {
			wrong = denc.Tentacle
		}
		Expect(InterceptGomegaFailure(func() {
			_, err := openOn(ctx, c, nil, driver.Options{Release: &wrong})
			Expect(err).NotTo(HaveOccurred())
		})).To(MatchError(ContainSubstring("a gateway on a cluster of another release")))
	})

	// radosgw's write of a version has nine steps, rgwWriter's: up to the
	// seventh, its read of the OLH log, it has not moved the OLH.
	DescribeTable("leave what a radosgw that died writing a version left, for a gateway to take up", func(ctx SpecContext, steps int, served string) {
		rec.Info.Flags |= meta.BucketVersioned
		seedRecordInstance(c, rec)
		w := newRGWWriter(c, s, rec, rel, "v1")
		for _, step := range w.Steps()[:steps] {
			step(ctx)
		}
		_, prepared := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k", Instance: "v1"})
		Expect(prepared).To(Equal(steps >= 1), "the prepare's entry")
		Expect(c.Object(testDataPool, "", instanceHeadOID(w.key)) != nil).To(Equal(steps >= 2), "the version's head")
		olh, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(Equal(steps >= 6), "the link's OLH entry")
		if steps >= 6 && steps < 9 {
			Expect(olh.PendingLog).NotTo(BeEmpty(), "the OLH log")
		} else {
			Expect(olh.PendingLog).To(BeEmpty(), "the OLH log")
		}
		if head := c.Object(testDataPool, "", olhHeadOID(k)); steps >= 5 {
			Expect(head.Xattrs).To(HaveKey(meta.AttrOLHIDTag), "the init's OLH")
			Expect(head.Xattrs[meta.AttrOLHInfo] != nil).To(Equal(steps >= 8), "the replay's target")
		} else {
			Expect(head).To(BeNil())
		}

		Expect(get(ctx, k)).To(Equal(served))
		Expect(get(ctx, k)).To(Equal(served), "and again, once the first read has healed what it does")
		put(ctx, meta.ObjKey{Name: "k", Instance: "v2"}, "the next")
		Expect(get(ctx, k)).To(Equal("the next"))
	},
		Entry("after nothing", 0, "404"),
		Entry("after its prepare", 1, "404"),
		Entry("after the version's head", 2, "404"),
		Entry("after its completion", 3, "404"),
		Entry("after reading the head", 4, "404"),
		Entry("after the OLH's init", 5, "404"),
		Entry("after the link", 6, "data-v1"),
		Entry("after reading the log", 7, "data-v1"),
		Entry("after the replay", 8, "data-v1"),
		Entry("after the trim", 9, "data-v1"),
	)

	// The null writer's third step stores the head, whose data anyone reads.
	DescribeTable("leave what a radosgw that died writing a key with no version left", func(ctx SpecContext, steps int, served string) {
		put(ctx, meta.ObjKey{Name: "other"}, "radosgw's")
		w := &rgwNullWriter{rgwWriter: newRGWWriter(c, s, rec, rel, ""), o: c.stored(testDataPool, "", putBucketID+"_other")}
		for _, step := range w.Steps()[:steps] {
			step(ctx)
		}
		Expect(readAsRadosgw(ctx, w.rgwWriter)).To(Equal(served))
		Expect(get(ctx, k)).To(Equal(served))
		en, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(Equal(steps >= 2))
		Expect(en.Exists).To(Equal(steps >= 4))
		Expect(en.PendingMap).To(HaveLen(map[bool]int{true: 1}[steps == 2 || steps == 3]))
		Expect(w.acked).To(Equal(steps == 4), "a write that links nothing ends with its completion")
	},
		Entry("after its read of the head", 1, "404"),
		Entry("after its prepare", 2, "404"),
		Entry("after its head", 3, "radosgw's"),
		Entry("after its completion", 4, "radosgw's"),
	)

	DescribeTable("leave what a radosgw that died renaming a bucket left", func(ctx SpecContext, writes int) {
		zg := s.ZoneGroup()
		seedOwners(c, aliceOwner, bobOwner)
		owned, err := s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "from", Owner: aliceOwner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Attrs: attrsWithACL(aliceOwner), Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		to := meta.BucketID{Name: "to"}
		stopAfter(radosgwRenameSteps(ctx, c, s, owned, to, bobOwner), writes)

		buckets := func(owner meta.Owner) *cephstate.Object {
			pool, oid := driver.OwnerBucketsObj(s, owner)
			return c.Object(pool.Name, pool.NS, oid)
		}
		if writes >= 1 {
			Expect(buckets(aliceOwner).Omap).NotTo(HaveKey("from"))
		} else {
			Expect(buckets(aliceOwner).Omap).To(HaveKey("from"))
		}
		to.ID, to.Marker = owned.Info.Bucket.ID, owned.Info.Bucket.Marker
		Expect(c.Object(rookMetaPool, rookRoot, to.InstanceOID()) != nil).To(Equal(writes >= newInstanceWritten), "the new instance")
		Expect(buckets(bobOwner) != nil).To(Equal(writes >= 3), "the new owner's bucket")
		Expect(c.Object(rookMetaPool, rookRoot, owned.Info.Bucket.InstanceOID()) != nil).To(Equal(writes < 6), "the old instance")

		_, err = other.GetBucketUncached(ctx, "", "from")
		if writes < oldNameRemoved {
			Expect(err).NotTo(HaveOccurred())
		} else {
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
		}
		got, err := other.GetBucketUncached(ctx, "", "to")
		if writes < newNameWritten {
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			return
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(got.Info.Owner).To(Equal(bobOwner))
	},
		Entry("after none of its writes", 0),
		Entry("after the old owner's unlink", 1),
		Entry("after the new instance", 2),
		Entry("after the new owner's link", 3),
		Entry("after the new entry point", 4),
		Entry("after the old entry point's removal", 5),
		Entry("after the old instance's removal", 6),
	)

	It("queue a removed object's tails for the garbage collector, and count a copy's references", func(ctx SpecContext) {
		body := bytes.Repeat(hexNoise(1<<20), 6)
		_, err := s.PutObject(ctx, rec, k, io.NopCloser(bytes.NewReader(body)), op.PutParams{Attrs: attrsWithACL(alice), Size: int64(len(body)), Mtime: at})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		st, err := s.StatObject(ctx, rec, k)
		Expect(err).NotTo(HaveOccurred())
		Expect(tailHints(c, putPrefix)).NotTo(BeEmpty())
		_, err = s.CopyObject(ctx, st, rec, meta.ObjKey{Name: "copy"}, op.CopyParams{Attrs: attrsWithACL(alice), Mtime: at})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		Expect(refsOf(c, testDataPool, tailOID(putPrefix, 1)).Refs).To(HaveLen(2), "the copy's, beside the source's own, which the class implies")

		seedBucket(c, rec.Info, attrsWithACL(alice), meta.ObjVersion{Ver: 1, Tag: "ep"}, meta.ObjVersion{Ver: 1, Tag: "instance"})
		Expect(purgeBucket(ctx, c, s, rec)).To(Succeed())
		Expect(chainOIDs(allGCEntries(c))).To(ContainElement(tailOID(putPrefix, 1)))
	})

	It("change the zone for the gateways that open after that", func(ctx SpecContext) {
		withCompressionClasses(c, compression.Snappy)
		later, err := openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		classes := func(s *driver.Store) meta.ZoneStorageClasses {
			return s.ZoneParams().PlacementPools["default-placement"].StorageClasses
		}
		Expect(classes(later)).To(HaveKey(compClass(compression.Snappy)))
		Expect(classes(s)).NotTo(HaveKey(compClass(compression.Snappy)))
	})
})
