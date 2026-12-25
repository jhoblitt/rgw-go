//go:build integration

package op_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("admin bucket index check", cephtest.CheckCluster, func() {
	var (
		store  *cephsite.Store
		env    *op.Env
		lister *listingRecorder
		admin  *adminRecorder
	)
	create := func(ctx context.Context, g *cephsite.Store) {
		GinkgoHelper()
		_, err := g.CreateBucket(ctx, op.CreateBucketParams{
			Name: "test", Owner: meta.UserOwner(meta.UserID{ID: "admin"}), Zonegroup: store.ZoneGroup().ID,
			Placement: meta.PlacementRule{Name: "default-placement"},
		})
		Expect(err).NotTo(HaveOccurred())
	}
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		lister = &listingRecorder{BucketStore: store}
		admin = &adminRecorder{BucketAdminStore: store}
		env = &op.Env{
			Zone: store, Users: store, Accounts: store, Buckets: lister, Objects: store, Multipart: store,
			Stats: store, BucketAdmin: admin, Metadata: store, Usage: store, Metrics: op.NopMetrics{},
		}
		store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "admin"}, DisplayName: "admin"})
		create(ctx, store)
	})

	bucket := func(ctx context.Context) *op.BucketRecord {
		GinkgoHelper()
		rec, err := store.GetBucket(ctx, "", "test")
		Expect(err).NotTo(HaveOccurred())
		return rec
	}
	// setShards makes the bucket again with n shards. One shard has the entry
	// of a part that put stores where a gateway files a real one: by its
	// object's name.
	setShards := func(ctx context.Context, n uint32) {
		GinkgoHelper()
		Expect(store.DeleteBucket(ctx, bucket(ctx))).To(Succeed())
		create(ctx, store.Site.Gateway(ctx, map[string]string{
			"rgw_override_bucket_index_max_shards": strconv.FormatUint(uint64(n), 10),
		}, driver.Options{}).Store)
		Expect(bucket(ctx).Info.Layout.Current.Layout.Normal.NumShards).To(Equal(n))
	}
	put := func(ctx context.Context, key meta.ObjKey) {
		GinkgoHelper()
		store.AddObject(bucket(ctx), key, "x", op.PutParams{})
	}
	mp := func(name string) meta.ObjKey { return meta.ObjKey{Name: name, NS: meta.NSMultipart} }
	multipartNames := func(ctx context.Context) []string {
		GinkgoHelper()
		res, err := store.ListObjects(ctx, bucket(ctx), op.ListObjectsParams{NS: meta.NSMultipart, MaxKeys: 5000})
		Expect(err).NotTo(HaveOccurred())
		names := []string{}
		for _, e := range res.Entries {
			names = append(names, e.Key.Name)
		}
		return names
	}
	runWith := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}})
	}
	check := func(ctx context.Context, fix, objects bool) (*op.CheckBucketIndex, error) {
		o := op.NewCheckBucketIndex()
		o.Bucket, o.Fix, o.CheckObjects = "test", fix, objects
		return o, runWith(ctx, o, meta.Caps{"buckets": meta.CapWrite})
	}
	// seedUpload is an upload's meta entry and two parts, and an orphan part
	// whose upload has no meta entry.
	seedUpload := func(ctx context.Context) {
		GinkgoHelper()
		for _, n := range []string{"obj.2~abc.meta", "obj.2~abc.1", "obj.2~abc.2", "orph.2~zzz.1"} {
			put(ctx, mp(n))
		}
	}

	It("mends the index the bucket has, not the one a stale cache names", func(ctx SpecContext) {
		setShards(ctx, 1)
		seedUpload(ctx)
		// The bucket moves to a new generation of its index, as a reshard
		// moves it, and the gateway's cache does not hear of it.
		rec := bucket(ctx)
		g := staleGateway(ctx, store, "test", func(b *op.BucketRecord) {
			pool, ns, from := store.Shard(b, "obj")
			b.Info.Layout.Current.Gen++
			_, _, to := store.Shard(b, "obj")
			Expect(to).NotTo(Equal(from))
			store.Site.CopyShard(pool, ns, from, to)
		})
		lister.BucketStore, admin.BucketAdminStore = g, g
		_, err := check(ctx, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(admin.rebuilt.Info.Layout.Current.Gen).To(Equal(rec.Info.Layout.Current.Gen + 1))
		Expect(multipartNames(ctx)).NotTo(ContainElement("orph.2~zzz.1"), "gone from the index the bucket has")

		// The bucket goes, and the gateway's cache does not hear of that either.
		for _, n := range multipartNames(ctx) {
			_, derr := store.DeleteObject(ctx, bucket(ctx), mp(n), op.DeleteParams{})
			Expect(derr).NotTo(HaveOccurred())
		}
		store.Site.On(cephtap.Is(cephtap.KindNotify)).Every().Refuse(cephtap.ETIMEDOUT)
		Expect(store.DeleteBucket(ctx, bucket(ctx))).To(Succeed())
		_, err = g.GetBucket(ctx, "", "test")
		Expect(err).NotTo(HaveOccurred(), "the gateway's cache still has the bucket")
		_, err = check(ctx, true, false)
		Expect(err).To(MatchError(op.ErrNoSuchKey))
		Expect(admin.rebuilds).To(Equal(1))
	}, SpecTimeout(indexCheckTimeout))

	It("reports a part whose upload has no meta entry by its index key, removing it only with fix", func(ctx SpecContext) {
		setShards(ctx, 1)
		seedUpload(ctx)
		o, err := check(ctx, false, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.InvalidMultipart).To(Equal([]string{"_multipart_orph.2~zzz.1"}))
		Expect(o.Objects).To(BeNil(), "no object check without check-objects")
		Expect(multipartNames(ctx)).To(ContainElement("orph.2~zzz.1"), "untouched without fix")
		Expect(admin.removed).To(BeEmpty())
		Expect(admin.rebuilds).To(BeZero())
		Expect(o.Existing).To(HaveKey("rgw.main"))
		Expect(o.Calculated).To(HaveKey("rgw.main"))

		o, err = check(ctx, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.InvalidMultipart).To(Equal([]string{"_multipart_orph.2~zzz.1"}), "the entries fixed are the ones reported")
		Expect(multipartNames(ctx)).To(Equal([]string{"obj.2~abc.1", "obj.2~abc.2", "obj.2~abc.meta"}))
		Expect(admin.rebuilds).To(Equal(1), "fix rebuilds the headers")

		o, err = check(ctx, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.InvalidMultipart).To(BeEmpty())
	}, SpecTimeout(indexCheckTimeout))

	It("lists the multipart namespace with versions, a thousand entries a page", func(ctx SpecContext) {
		setShards(ctx, 1)
		rec, names := bucket(ctx), make([]string, 1001)
		for i := range names {
			names[i] = fmt.Sprintf("orph%04d.2~zzz.1", i)
		}
		atOnce(names, func(n string) {
			_, err := store.PutObject(ctx, rec, mp(n), strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
		})
		store.Settle(rec)
		o, err := check(ctx, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.InvalidMultipart).To(HaveLen(1001))
		Expect(o.InvalidMultipart[0]).To(Equal("_multipart_orph0000.2~zzz.1"))
		var pages []op.ListObjectsParams
		for _, p := range lister.listings() {
			if p.NS == meta.NSMultipart && p.Prefix == "" {
				pages = append(pages, p)
			}
		}
		Expect(len(pages)).To(BeNumerically(">=", 2))
		Expect(pages[0]).To(Equal(op.ListObjectsParams{NS: meta.NSMultipart, ListVersions: true, MaxKeys: 1000}))
		Expect(pages[1].Marker).To(Equal("orph0999.2~zzz.1"), "the second page starts after the first")
		Expect(admin.removed).To(HaveLen(2), "removals go a thousand at a time")
		Expect(admin.removed[0]).To(HaveLen(1000))
		Expect(admin.removed[1]).To(Equal([]meta.ObjKey{mp("orph1000.2~zzz.1")}))
		Expect(multipartNames(ctx)).To(BeEmpty())
	}, SpecTimeout(indexCheckTimeout))

	It("fails a listing that stops moving rather than looping", func(ctx SpecContext) {
		// A page and one more of damaged entries, each naming its object as the
		// namespace alone: a page of them ends at the marker it began at.
		rec, es := bucket(ctx), map[string][]byte{}
		en := rgwcls.NewDirEntry()
		en.Key.Name, en.Exists = "_multipart_", true
		e := denc.NewEncoder()
		en.Encode(e, store.Release())
		for i := range 1001 {
			es[fmt.Sprintf("_multipart_orph%04d.2~zzz.1", i)] = e.Bytes()
		}
		pool, ns, oid := store.Shard(rec, "orph")
		store.Site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, _ denc.Release) { w.OmapSet(es) })
		short, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		_, err := check(short, true, false)
		Expect(err).To(MatchError(op.ErrInternalError))
		Expect(err).To(MatchError(ContainSubstring("made no progress")))
		Expect(admin.removed).To(BeEmpty())
	}, SpecTimeout(indexCheckTimeout))

	Describe("a live upload", func() {
		// reupload is the head of a part sent twice: the second upload of
		// the part takes "<key>.<32 random characters>" for its prefix
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L414-L439 at v19.2.6).
		const reupload = "obj.0123456789abcdefghijABCDEFGHIJ.1"

		It("has a re-uploaded part reported as radosgw reports it, and kept by fix", func(ctx SpecContext) {
			setShards(ctx, 1)
			seedUpload(ctx)
			put(ctx, mp(reupload))
			o, err := check(ctx, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.InvalidMultipart).To(Equal([]string{"_multipart_" + reupload, "_multipart_orph.2~zzz.1"}))
			Expect(multipartNames(ctx)).To(ContainElement(reupload), "an entry of an object with a live upload stays")
			Expect(multipartNames(ctx)).NotTo(ContainElement("orph.2~zzz.1"), "an orphan of an object without one goes")
			for _, batch := range admin.removed {
				Expect(batch).NotTo(ContainElement(mp(reupload)))
			}
		}, SpecTimeout(indexCheckTimeout))

		It("is found by a listing after the check's own, so an upload begun as the check ran keeps its part", func(ctx SpecContext) {
			setShards(ctx, 1)
			put(ctx, mp(reupload))
			once := sync.Once{}
			lister.after = func(p op.ListObjectsParams) {
				if p.NS == meta.NSMultipart && p.Prefix == "" {
					once.Do(func() { put(ctx, mp("obj.2~late.meta")) })
				}
			}
			o, err := check(ctx, true, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.InvalidMultipart).To(Equal([]string{"_multipart_" + reupload}))
			Expect(multipartNames(ctx)).To(ContainElement(reupload))
		}, SpecTimeout(indexCheckTimeout))
	})

	Describe("the report's order", func() {
		// againstOrder are two object names whose shards of 11 run against
		// their names' order.
		againstOrder := func() (first, second string) {
			GinkgoHelper()
			names := []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel"}
			for i := range names {
				for j := i + 1; j < len(names); j++ {
					a, _ := meta.IndexShard(names[i], 11)
					b, _ := meta.IndexShard(names[j], 11)
					if a > b {
						return names[i], names[j]
					}
				}
			}
			Fail("no two names hash against their order")
			return "", ""
		}
		seed := func(ctx context.Context) (first, second string) {
			GinkgoHelper()
			first, second = againstOrder()
			setShards(ctx, 11)
			for _, n := range []string{first + ".2~a.1", first + ".2~a.2", second + ".2~b.1"} {
				put(ctx, mp(n))
			}
			return first, second
		}
		It("is key order on Squid, all_objs being a map", cephtest.On(denc.Squid), func(ctx SpecContext) {
			first, second := seed(ctx)
			o, err := check(ctx, false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.InvalidMultipart).To(Equal([]string{
				"_multipart_" + first + ".2~a.1", "_multipart_" + first + ".2~a.2", "_multipart_" + second + ".2~b.1",
			}))
		}, SpecTimeout(indexCheckTimeout))
		It("is shard by shard on Tentacle, key order within a shard", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
			first, second := seed(ctx)
			o, err := check(ctx, false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.InvalidMultipart).To(Equal([]string{
				"_multipart_" + second + ".2~b.1", "_multipart_" + first + ".2~a.1", "_multipart_" + first + ".2~a.2",
			}))
		}, SpecTimeout(indexCheckTimeout))
	})

	DescribeTable("finds what each release's check finds",
		func(ctx SpecContext, names, want []string) {
			setShards(ctx, 1)
			for _, n := range names {
				put(ctx, mp(n))
			}
			o, err := check(ctx, false, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.InvalidMultipart).To(Equal(want))
		},
		Entry("Squid reports a name without a dot unless <name>.meta is there", cephtest.On(denc.Squid),
			[]string{"nodot", "kept", "kept.meta"}, []string{"_multipart_nodot"}),
		Entry("Tentacle skips a name without a dot", cephtest.On(denc.Tentacle),
			[]string{"nodot", "kept", "kept.meta"}, []string{}),
		Entry("Squid takes a part whose meta entry is anywhere as valid", cephtest.On(denc.Squid),
			[]string{"a.2~x.1", "a.2~x.1.2~y.1", "a.2~x.1.2~y.meta", "a.2~x.meta"}, []string{}),
		Entry("Tentacle reports parts another upload's meta entry follows", cephtest.On(denc.Tentacle),
			[]string{"x.2~a.1", "x.2~a.2", "y.2~b.meta"}, []string{"_multipart_x.2~a.1", "_multipart_x.2~a.2"}),
		Entry("Tentacle reports a part another upload's entries separate from its meta entry on the shard",
			cephtest.On(denc.Tentacle),
			[]string{"a.2~x.1", "a.2~x.1.2~y.1", "a.2~x.1.2~y.meta", "a.2~x.meta"}, []string{"_multipart_a.2~x.1"}),
	)

	It("keeps on Tentacle a part it reports whose object has a live upload", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		setShards(ctx, 1)
		for _, n := range []string{"a.2~x.1", "a.2~x.1.2~y.1", "a.2~x.1.2~y.meta", "a.2~x.meta"} {
			put(ctx, mp(n))
		}
		o, err := check(ctx, true, false)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.InvalidMultipart).To(Equal([]string{"_multipart_a.2~x.1"}))
		Expect(multipartNames(ctx)).To(ContainElement("a.2~x.1"))
	}, SpecTimeout(indexCheckTimeout))

	It("refuses an indexless bucket on Tentacle, whose multipart check reads shards", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		rec := bucket(ctx)
		rec.Info.Layout.Current.Layout.Type = meta.IndexIndexless
		Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
		_, err := check(ctx, true, false)
		Expect(err).To(MatchError(op.ErrInvalidArgument))
		Expect(admin.rebuilds).To(BeZero())
	}, SpecTimeout(indexCheckTimeout))

	It("refuses check-objects without fix, removing nothing", func(ctx SpecContext) {
		seedUpload(ctx)
		_, err := check(ctx, false, true)
		Expect(err).To(MatchError(op.ErrInvalidArgument))
		Expect(multipartNames(ctx)).To(ContainElement("orph.2~zzz.1"))
		Expect(admin.rebuilds).To(BeZero())
	}, SpecTimeout(indexCheckTimeout))

	It("lists the objects with check-objects and fix, without versions, a name each", func(ctx SpecContext) {
		put(ctx, meta.ObjKey{Name: "b"})
		put(ctx, meta.ObjKey{Name: "a"})
		seedUpload(ctx)
		o, err := check(ctx, true, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(o.Objects).To(Equal([]string{"a", "b"}))
		var plain []op.ListObjectsParams
		for _, p := range lister.listings() {
			if p.NS == "" {
				plain = append(plain, p)
			}
		}
		Expect(plain).To(Equal([]op.ListObjectsParams{{MaxKeys: 1000}}))
	}, SpecTimeout(indexCheckTimeout))

	It("answers a bucket that does not exist NoSuchKey, and no bucket InvalidArgument", func(ctx SpecContext) {
		o := op.NewCheckBucketIndex()
		o.Bucket = "foo"
		Expect(runWith(ctx, o, meta.Caps{"buckets": meta.CapWrite})).To(MatchError(op.ErrNoSuchKey))
		o = op.NewCheckBucketIndex()
		Expect(runWith(ctx, o, meta.Caps{"buckets": meta.CapWrite})).To(MatchError(op.ErrInvalidArgument))
	}, SpecTimeout(indexCheckTimeout))
})
