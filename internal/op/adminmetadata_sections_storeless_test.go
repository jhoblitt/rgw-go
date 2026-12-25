package op_test

import (
	"context"
	"encoding/base64"
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("the admin metadata section tables", func() {
	var (
		ctx context.Context
		env *op.Env
	)
	// open makes store a memstore of release rel holding the user leseb and
	// her bucket test, the instance's key inst, and env over it.
	open := func(rel denc.Release) {
		GinkgoHelper()
		env = &op.Env{Metrics: op.NopMetrics{}}
	}
	BeforeEach(func() {
		ctx = context.Background()
		open(denc.Squid)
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
		It("lists the sections the store names, in std::set order and each once", storeless.Spec, func(sctx SpecContext) {
			fake := new(opfakes.FakeMetadataStore)
			fake.SectionsReturns([]string{"user", "otp", "bucket.instance", "bucket", "user"})
			env.Metadata = fake
			o := &op.ListMetadata{}
			Expect(run(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"bucket", "bucket.instance", "otp", "user"}))
			Expect(o.Truncated).To(BeFalse())
			Expect(fake.ListCallCount()).To(BeZero(), "the top level asks no section for its keys")
		}, SpecTimeout(listTimeout))
		It("pages from the first section not below the marker, over the store's sections", storeless.Spec, func(sctx SpecContext) {
			fake := new(opfakes.FakeMetadataStore)
			fake.SectionsReturns([]string{"user", "otp", "bucket"})
			env.Metadata = fake
			o := &op.ListMetadata{Extended: true, MaxEntries: 1, Marker: base64.StdEncoding.EncodeToString([]byte("c"))}
			Expect(run(sctx, o)).To(Succeed())
			Expect(o.Keys).To(Equal([]string{"otp"}))
			Expect(o.Truncated).To(BeTrue())
			Expect(o.NextMarker).To(Equal("user"))
		}, SpecTimeout(listTimeout))
	})

	Describe("a put's section", func() {
		It("refuses a put to a section the store serves that no put rule names, before it reads the body", storeless.Spec, func() {
			fake := new(opfakes.FakeMetadataStore)
			fake.SectionsReturns([]string{"kittens"})
			env.Metadata = fake
			o, err := put("kittens", "x", op.SyncAlways, []byte(`not json`))
			Expect(err).To(MatchError(op.ErrNoSuchKey))
			Expect(o.OnDisk).To(Equal(meta.ObjVersion{}))
			Expect(fake.GetCallCount()).To(BeZero())
			Expect(fake.PutCallCount()).To(BeZero())
		})
	})

	Describe("a section's put rule", storeless.Spec, func() {
		const section = "rule-test"
		var (
			fake   *opfakes.FakeMetadataStore
			ondisk meta.ObjVersion
		)
		BeforeEach(func() {
			zone := new(opfakes.FakeZoneInfo)
			zone.ReleaseReturns(denc.Tentacle)
			env.Zone = zone
			fake = new(opfakes.FakeMetadataStore)
			ondisk = meta.ObjVersion{Ver: 7, Tag: "_t"}
			fake.GetReturns(op.MetadataEntry{Version: ondisk}, nil)
			env.Metadata = fake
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
				o, err := put(section, "k", sync, envelope(ondisk, json.RawMessage(`{}`)))
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Applied).To(Equal(applied))
				Expect(o.UpdateStatus()).To(Equal("reported"))
				Expect(calls).To(Equal([]call{{applied, denc.Tentacle}}))
			},
			Entry("for an applied put", op.SyncAlways, true),
			Entry("for a put check_versions skips", op.SyncByVersion, false),
		)
		It("reports the zero version for a handler that reads none, and still writes under the version its get read", func() {
			DeferCleanup(op.SetMetadataPutRuleForTest(section, func(bool, denc.Release) string { return "applied" }, true))
			o, err := put(section, "k", op.SyncAlways, envelope(meta.ObjVersion{}, json.RawMessage(`{}`)))
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Applied).To(BeTrue())
			Expect(o.OnDisk).To(Equal(meta.ObjVersion{}), "RGWX_UPDATE_VERSION reports ver:0,tag:")
			Expect(fake.PutCallCount()).To(Equal(1))
			_, _, _, _, opts := fake.PutArgsForCall(0)
			Expect(opts.IfVersion).To(Equal(&ondisk))
		})
	})
})
