package op_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("the admin metadata section tables", func() {
	var env *op.Env
	BeforeEach(func() { env = &op.Env{Metrics: op.NopMetrics{}} })
	run := func(c context.Context, o op.Op) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = meta.Caps{"metadata": meta.CapAll}
		return op.Run(c, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: u.Caps,
		}})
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
	})
})
