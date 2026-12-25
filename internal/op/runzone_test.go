//go:build integration

package op_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("Run", cephtest.CheckCluster, func() {
	Describe("in a read-only zone", func() {
		var (
			rec *recorder
			req *op.Request
		)
		BeforeEach(func(ctx SpecContext) {
			zone := meta.NewZone()
			zone.ID, zone.Name, zone.ReadOnly = "ro", "ro", true
			rec = &recorder{mask: op.OpTypeRead}
			req = &op.Request{Identity: op.Anonymous(), Env: &op.Env{Zone: cephsite.New(ctx, cephsite.Config{Zone: zone})}}
		})
		It("denies a modifying op on a read-only zone for a non-system identity", func(ctx SpecContext) {
			rec.mask = op.OpTypeDelete
			Expect(op.Run(ctx, rec, req)).To(MatchError(op.ErrAccessDenied))
			Expect(rec.calls).To(Equal([]string{"init", "verify"}))
			req.Identity.System = true
			rec.calls = nil
			Expect(op.Run(ctx, rec, req)).To(Succeed(), "a system identity may write a read-only zone")
		})
		It("lets a read through a read-only zone", func(ctx SpecContext) {
			Expect(op.Run(ctx, rec, req)).To(Succeed())
		})
	})
	It("has every check of a DeleteObjects share its policy budget, the governance bypass's included", func(ctx SpecContext) {
		f, authz := newWriteSite(ctx), &opfakes.FakeAuthorizer{}
		f.setBucketFlags(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled)
		for _, name := range []string{"k", "l"} {
			f.putObject(ctx, meta.ObjKey{Name: name, Instance: "v1"}, []byte(name), map[string][]byte{meta.AttrObjectRetention: retentionBytes("GOVERNANCE", day(3))})
		}
		f.env.Authz, f.env.Now = authz, func() time.Time { return lockNow }
		req := f.multiReq("x")
		m := &multiDelete{}
		o := m.op([]op.DeleteObjectsEntry{{Key: meta.ObjKey{Name: "k", Instance: "v1"}}, {Key: meta.ObjKey{Name: "l", Instance: "v1"}}}, nil)
		o.BypassHeader = true
		Expect(op.Run(ctx, o, req)).To(Succeed())
		Expect(errByKey(m.results)).To(Equal(map[string]error{"k": nil, "l": nil}))

		_, whole, _, _ := authz.VerifyBucketArgsForCall(0)
		budgets := []*policy.Budget{whole.PolicyBudget}
		Expect(authz.VerifyBucketInCallCount()).To(Equal(2), "the keys' permission")
		Expect(authz.VerifyBucketOwnerOrPolicyCallCount()).To(Equal(2), "the keys' bypass")
		for i := range 2 {
			_, key, _, _, _, _ := authz.VerifyBucketInArgsForCall(i)
			_, bypass, _, _ := authz.VerifyBucketOwnerOrPolicyArgsForCall(i)
			budgets = append(budgets, key.PolicyBudget, bypass.PolicyBudget)
		}
		Expect(req.PolicyBudget).NotTo(BeNil())
		Expect(budgets).To(HaveEach(BeIdenticalTo(req.PolicyBudget)))
	})
})
