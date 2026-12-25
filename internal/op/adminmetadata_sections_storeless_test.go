package op_test

import (
	"context"
	"encoding/base64"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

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
	BeforeEach(func() {
		ctx = context.Background()
		env = &op.Env{Metrics: op.NopMetrics{}}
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
})
