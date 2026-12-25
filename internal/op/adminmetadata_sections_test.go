//go:build integration

package op_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// putRecorder is a metadata store that records its puts' options.
type putRecorder struct {
	op.MetadataStore
	opts []op.PutMetadataOptions
}

func (p *putRecorder) Put(ctx context.Context, section, key string, e op.MetadataEntry, opts op.PutMetadataOptions) error {
	p.opts = append(p.opts, opts)
	return p.MetadataStore.Put(ctx, section, key, e, opts)
}

var _ = Describe("the admin metadata section tables", cephtest.CheckCluster, func() {
	var (
		ctx   context.Context
		clock time.Time
		store *cephsite.Store
		env   *op.Env
		inst  string
	)
	// open makes store a site holding the user leseb and
	// the user's bucket test, the instance's key inst, and env over it.
	open := func() {
		GinkgoHelper()
		store = cephsite.New(ctx, cephsite.Config{
			Now: func() time.Time { return clock },
			Params: meta.ZoneParams{
				Name: "z1", PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": meta.NewZonePlacementInfo()},
			},
		})
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: "leseb"}
		info.DisplayName = "leseb"
		store.AddUser(info)
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{
			Name: "test", Owner: meta.UserOwner(info.UserID), Placement: meta.PlacementRule{Name: "default-placement"},
		})
		Expect(err).NotTo(HaveOccurred())
		inst = "test:" + rec.Info.Bucket.ID
		env = &op.Env{
			Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store,
			Stats: store, BucketAdmin: store, Metadata: store, Usage: store, Metrics: op.NopMetrics{},
		}
	}
	BeforeEach(func() {
		ctx = context.Background()
		clock = time.Date(2026, 10, 19, 12, 0, 0, 0, time.UTC)
		open()
	})
	run := func(c context.Context, o op.Op) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = meta.Caps{"metadata": meta.CapAll}
		return op.Run(c, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: u.Caps,
		}})
	}
	put := func(section, key string, sync op.SyncType, body []byte) (*op.PutMetadata, error) {
		o := &op.PutMetadata{Section: section, Key: key, Sync: sync, Body: body}
		return o, run(ctx, o)
	}
	// envelope is a put's document carrying ver and data.
	envelope := func(ver meta.ObjVersion, data json.RawMessage) []byte {
		GinkgoHelper()
		b, err := json.Marshal(map[string]any{"ver": ver, "data": data})
		Expect(err).NotTo(HaveOccurred())
		return b
	}

	Describe("the top-level listing", func() {
		It("lists the store's four sections", func(sctx SpecContext) {
			Expect(store.Sections()).To(ConsistOf("bucket", "bucket.instance", "otp", "user"))
			o := &op.ListMetadata{}
			Expect(run(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"bucket", "bucket.instance", "otp", "user"}))
		}, SpecTimeout(listTimeout))
		It("pages from the first section not below the marker, over the store's sections", func(sctx SpecContext) {
			o := &op.ListMetadata{Extended: true, MaxEntries: 1, Marker: base64.StdEncoding.EncodeToString([]byte("c"))}
			Expect(run(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"otp"}))
			Expect(o.Truncated).To(BeTrue())
			Expect(o.NextMarker).To(Equal("user"))
		}, SpecTimeout(listTimeout))
	})

	Describe("a put's section", func() {
		It("takes a put to every section the store serves, reading its body", func() {
			for _, section := range store.Sections() {
				_, err := put(section, "x", op.SyncAlways, []byte(`not json`))
				Expect(err).To(MatchError(op.ErrInvalidArgument), "section %s", section)
			}
		})
	})

	Describe("a section's put rule", func() {
		const section, key = "user", "leseb"
		var got op.MetadataEntry
		BeforeEach(func() {
			g := &op.GetMetadata{Section: section, Key: key}
			Expect(run(ctx, g)).To(Succeed())
			got = g.Result
		})
		DescribeTable("is given whether the put applied and the zone's release",
			func(sync op.SyncType, applied bool) {
				type call struct {
					applied bool
					rel     denc.Release
				}
				var calls []call
				DeferCleanup(op.SetMetadataPutRuleForTest(section, func(applied bool, rel denc.Release) string {
					calls = append(calls, call{applied, rel})
					return "reported"
				}, false))
				o, err := put(section, key, sync, envelope(got.Version, got.Data))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Applied).To(Equal(applied))
				Expect(o.UpdateStatus()).To(Equal("reported"))
				Expect(calls).To(Equal([]call{{applied, store.Release()}}))
			},
			Entry("for an applied put", op.SyncAlways, true),
			Entry("for a put check_versions skips", op.SyncByVersion, false),
		)
		It("reports the zero version for a handler that reads none, and still writes under the version its get read", func() {
			DeferCleanup(op.SetMetadataPutRuleForTest(section, func(bool, denc.Release) string { return "applied" }, true))
			puts := &putRecorder{MetadataStore: store}
			env.Metadata = puts
			o, err := put(section, key, op.SyncAlways, envelope(meta.ObjVersion{}, got.Data))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(BeTrue())
			Expect(o.OnDisk).To(Equal(meta.ObjVersion{}), "RGWX_UPDATE_VERSION reports ver:0,tag:")
			Expect(puts.opts).To(HaveExactElements(HaveField("IfVersion", Equal(&got.Version))))
		})
	})

	DescribeTable("reports each section's update status and the version read, on both releases",
		func(section string, key func() string, sync op.SyncType, applied bool, status string) {
			g := &op.GetMetadata{Section: section, Key: key()}
			Expect(run(ctx, g)).To(Succeed())
			o, err := put(section, key(), sync, envelope(g.Result.Version, g.Result.Data))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(Equal(applied))
			Expect(o.UpdateStatus()).To(Equal(status))
			want := meta.ObjVersion{}
			if applied {
				want = g.Result.Version
			}
			Expect(o.OnDisk).To(Equal(want))
		},
		Entry("an applied user", "user", func() string { return "leseb" }, op.SyncAlways, true, "applied"),
		Entry("a user check_versions skips", "user", func() string { return "leseb" }, op.SyncByVersion, false, "skipped"),
		Entry("an applied entry point, whose handler answers 0", "bucket", func() string { return "test" }, op.SyncAlways, true, ""),
		Entry("an entry point check_versions skips", "bucket", func() string { return "test" }, op.SyncByVersion, false, "skipped"),
		Entry("an applied bucket instance", "bucket.instance", func() string { return inst }, op.SyncAlways, true, "applied"),
		Entry("a bucket instance check_versions skips", "bucket.instance", func() string { return inst }, op.SyncByVersion, false, "skipped"),
	)

	DescribeTable("reports the otp section's status by release and the zero version, whatever the version stored",
		func(sync op.SyncType, ver meta.ObjVersion, applied bool, status string) {
			data := json.RawMessage(`{"devices":[{"type":2,"id":"phone","seed":"GEZDGNBV","seed_type":"base32","step_size":30,"window":2}]}`)
			_, err := put("otp", "user:leseb", op.SyncAlways, envelope(meta.ObjVersion{Ver: 5, Tag: "t"}, data))
			Expect(err).NotTo(HaveOccurred())
			o, err := put("otp", "user:leseb", sync, envelope(ver, data))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(Equal(applied))
			Expect(o.UpdateStatus()).To(Equal(status))
			Expect(o.OnDisk).To(Equal(meta.ObjVersion{}), "RGWX_UPDATE_VERSION reports ver:0,tag:")
		},
		Entry("an applied put on Squid", cephtest.On(denc.Squid), op.SyncAlways, meta.ObjVersion{Ver: 6, Tag: "t"}, true, "applied"),
		Entry("an applied put on Tentacle, which answers 200", cephtest.On(denc.Tentacle), op.SyncAlways, meta.ObjVersion{Ver: 6, Tag: "t"}, true, ""),
		Entry("a put check_versions skips on Squid", cephtest.On(denc.Squid), op.SyncByVersion, meta.ObjVersion{Ver: 4, Tag: "t"}, false, "skipped"),
		Entry("a put check_versions skips on Tentacle", cephtest.On(denc.Tentacle), op.SyncByVersion, meta.ObjVersion{Ver: 4, Tag: "t"}, false, "skipped"),
	)
})
