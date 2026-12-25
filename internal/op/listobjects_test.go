//go:build integration

package op_test

import (
	"context"
	"errors"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("ListObjects", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		env   *op.Env
		alice *op.UserRecord
	)
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		env = &op.Env{Zone: store, Users: store, Buckets: store, Objects: store, Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
		alice = store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll})
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "plain", Owner: meta.UserOwner(alice.Info.UserID)})
		Expect(err).NotTo(HaveOccurred())
		atOnce([]string{"k0", "k1", "k2", "k3", "k4"}, func(key string) {
			store.AddObject(rec, meta.ObjKey{Name: key}, "v", op.PutParams{})
		})
	})
	request := func() *op.Request {
		return &op.Request{
			Env: env, Bucket: "plain",
			Identity: op.Identity{User: &alice.Info, Owner: meta.UserOwner(alice.Info.UserID), OpMask: alice.Info.OpMask},
		}
	}
	// setInfo rewrites the bucket's instance through change.
	setInfo := func(ctx context.Context, change func(*meta.BucketInfo)) {
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		change(&rec.Info)
		Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
	}

	DescribeTable("bounds max-keys as parse_value_and_bound does",
		func(ctx SpecContext, maxKeys string, conf map[string]string, wantMax, wantEntries int, truncated bool) {
			if conf != nil {
				env.Conf = cephconf.NewOptions(cephconf.MapGetter(conf))
			}
			o := &op.ListObjects{MaxKeys: maxKeys}
			Expect(op.Run(ctx, o, request())).To(Succeed())
			Expect(o.Max).To(Equal(wantMax))
			Expect(o.Result.Entries).To(HaveLen(wantEntries))
			Expect(o.Result.Truncated).To(Equal(truncated))
		},
		Entry("absent: the S3 default of 1000", "", nil, 1000, 5, false),
		Entry("zero lists nothing", "0", nil, 0, 0, true),
		Entry("a page", "2", nil, 2, 2, true),
		Entry("above rgw_max_listing_results: capped", "5000", map[string]string{"rgw_max_listing_results": "3"}, 3, 3, true),
		Entry("negative: raised to 0", "-4", nil, 0, 0, true),
	)
	DescribeTable("bounds max-keys by each release's rgw_max_listing_results default",
		func(ctx SpecContext, want int) {
			o := &op.ListObjects{MaxKeys: "25000"}
			Expect(op.Run(ctx, o, request())).To(Succeed())
			Expect(o.Max).To(Equal(want))
		},
		Entry("Squid, 1000: rgw.yaml.in:3428-3435 at v19.2.6", cephtest.On(denc.Squid), 1000),
		Entry("Tentacle, 5000: rgw.yaml.in:3613-3620 at v20.2.4", cephtest.On(denc.Tentacle), 5000),
	)
	It("hands the authorizer its condition keys, max-keys bounded, before it authorizes", func(ctx SpecContext) {
		env.Conf = cephconf.NewOptions(cephconf.MapGetter(map[string]string{"rgw_max_listing_results": "3"}))
		authz := &opfakes.FakeAuthorizer{}
		var seen *op.ListConditions
		authz.VerifyBucketStub = func(_ context.Context, r *op.Request, _ policy.Action, _ acl.Permission) error {
			seen = r.List
			return nil
		}
		env.Authz = authz
		Expect(op.Run(ctx, &op.ListObjects{Prefix: "p/", Delimiter: "/", MaxKeys: "5000"}, request())).To(Succeed())
		Expect(seen).To(Equal(&op.ListConditions{Prefix: "p/", Delimiter: "/", MaxKeys: 3}),
			"rgw_op.cc:3039-3045 at v19.2.6")
	})
	It("answers InvalidArgument for a max-keys that is not a number, before the permission check", func(ctx SpecContext) {
		r := request()
		r.Identity = op.Anonymous()
		err := op.Run(ctx, &op.ListObjects{MaxKeys: "x"}, r)
		Expect(err).To(MatchError(op.ErrInvalidArgument), "get_params runs first in RGWListBucket::verify_permission, rgw_op.cc:3035-3038")
	})
	It("refuses an unordered listing with a delimiter", func(ctx SpecContext) {
		err := op.Run(ctx, &op.ListObjects{AllowUnordered: true, Delimiter: "/"}, request())
		Expect(err).To(MatchError(op.ErrInvalidArgument), "rgw_op.cc:3085-3090")
	})
	It("lists unordered without a delimiter", func(ctx SpecContext) {
		o := &op.ListObjects{AllowUnordered: true}
		Expect(op.Run(ctx, o, request())).To(Succeed())
		Expect(o.Result.Entries).To(HaveLen(5))
	})
	It("passes its marker and its instance, prefix, delimiter and versions to the store", func(ctx SpecContext) {
		setInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		put := func(key, instance string) {
			GinkgoHelper()
			store.AddObject(rec, meta.ObjKey{Name: key, Instance: instance}, "v", op.PutParams{})
		}
		// m has a version over its null one and one under it.
		put("pm", "v1")
		put("pm", "")
		put("pm", "v3")
		for _, key := range []string{"pa", "pn", "po/x", "po/y", "pp", "q"} {
			put(key, "v1")
		}
		// matter expects the op's listing to be the store's by p, and not
		// the store's by p with any of the changes.
		matter := func(o *op.ListObjects, p op.ListObjectsParams, changes ...func(p *op.ListObjectsParams)) {
			GinkgoHelper()
			Expect(op.Run(ctx, o, request())).To(Succeed())
			want, err := store.ListObjects(ctx, rec, p)
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Result).To(Equal(want))
			for i, change := range changes {
				q := p
				change(&q)
				other, err := store.ListObjects(ctx, rec, q)
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Result).NotTo(Equal(other), "change %d of the parameters", i)
			}
		}
		matter(&op.ListObjects{Prefix: "p", Delimiter: "/", Marker: "pm", MarkerInstance: "null", MaxKeys: "100", ListVersions: true},
			op.ListObjectsParams{Prefix: "p", Delimiter: "/", Marker: "pm", MarkerInstance: "null", MaxKeys: 100, ListVersions: true},
			func(p *op.ListObjectsParams) { p.Prefix = "" },
			func(p *op.ListObjectsParams) { p.Delimiter = "" },
			func(p *op.ListObjectsParams) { p.Marker = "" },
			// The null version's version-id-marker reaches the store as null,
			// as https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L1758-L1759
			// passes it to the class.
			func(p *op.ListObjectsParams) { p.MarkerInstance = "" },
			func(p *op.ListObjectsParams) { p.ListVersions = false })
		matter(&op.ListObjects{V2: true, Marker: "pm", RelistMarker: true, MaxKeys: "2", ListVersions: true},
			op.ListObjectsParams{Marker: "pm", RelistMarker: true, MaxKeys: 2, ListVersions: true},
			func(p *op.ListObjectsParams) { p.RelistMarker = false },
			func(p *op.ListObjectsParams) { p.MaxKeys = 1000 })
	})
	It("answers NoSuchBucket for a missing bucket before its parameters", func(ctx SpecContext) {
		r := request()
		r.Bucket = "missing"
		Expect(op.Run(ctx, &op.ListObjects{MaxKeys: "x"}, r)).To(MatchError(op.ErrNoSuchBucket),
			"rgw_build_bucket_policies fails init_permissions, rgw_op.cc:538-541 at v19.2.6")
	})
	It("refuses an indexless bucket on Tentacle with radosgw's message", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		setInfo(ctx, func(i *meta.BucketInfo) { i.Layout.Current.Layout.Type = meta.IndexIndexless })
		err := op.Run(ctx, &op.ListObjects{}, request())
		Expect(err).To(MatchError(op.ErrMethodNotAllowed), "v20.2.4 rgw_op.cc:3319-3324")
		e, ok := errors.AsType[*op.Error](err)
		Expect(ok).To(BeTrue())
		Expect(e.Message).To(Equal("Indexless buckets cannot be listed"))
	})
	It("lists an indexless bucket on Squid", cephtest.On(denc.Squid), func(ctx SpecContext) {
		rec, err := store.GetBucket(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred())
		inFirst := func(key string) bool {
			shard, ok := meta.IndexShard(key, rec.Info.Layout.Current.Layout.Normal.NumShards)
			return ok && shard == 0
		}
		first := "f0"
		for i := 1; !inFirst(first); i++ {
			first = fmt.Sprintf("f%d", i)
		}
		store.AddObject(rec, meta.ObjKey{Name: first}, "v", op.PutParams{})
		var want []string
		for _, key := range []string{first, "k0", "k1", "k2", "k3", "k4"} {
			if inFirst(key) {
				want = append(want, key)
			}
		}
		Expect(len(want)).To(BeNumerically("<", 6), "some keys lie in other shards")
		setInfo(ctx, func(i *meta.BucketInfo) { i.Layout.Current.Layout.Type = meta.IndexIndexless })
		o := &op.ListObjects{}
		Expect(op.Run(ctx, o, request())).To(Succeed())
		// An indexless layout is stored without its shard count, so the listing
		// reads the first shard alone
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_bucket_layout.cc#L109-L134).
		var keys []string
		for _, e := range o.Result.Entries {
			keys = append(keys, e.Key.Name)
		}
		Expect(keys).To(Equal(want))
	})
	It("lists the versions of a bucket whose versioning was never enabled", func(ctx SpecContext) {
		o := &op.ListObjects{ListVersions: true}
		Expect(op.Run(ctx, o, request())).To(Succeed())
		Expect(o.Result.Entries).To(HaveLen(5))
	})
	DescribeTable("lists the versions of a bucket whose versioning was ever enabled",
		func(ctx SpecContext, flags uint32) {
			setInfo(ctx, func(i *meta.BucketInfo) { i.Flags |= flags })
			o := &op.ListObjects{ListVersions: true}
			Expect(op.Run(ctx, o, request())).To(Succeed())
			Expect(o.Result.Entries).To(HaveLen(5))
		},
		Entry("enabled", uint32(meta.BucketVersioned)),
		Entry("suspended", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
	)
})
