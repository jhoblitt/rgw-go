package op_test

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("ListBuckets", func() {
	var (
		env   *op.Env
		alice *op.UserRecord
	)
	BeforeEach(func(ctx SpecContext) {
		env = &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
		alice = &op.UserRecord{Info: meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}}
	})
	identity := func(rec *op.UserRecord) op.Identity {
		return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask}
	}
	// run executes o and returns its Begin and Page calls in order: "begin",
	// then each page as its comma-joined bucket names.
	run := func(ctx context.Context, o *op.ListBuckets, r *op.Request) ([]string, error) {
		var calls []string
		o.Begin = func() error {
			calls = append(calls, "begin")
			return nil
		}
		o.Page = func(page []meta.BucketEnt) error {
			names := make([]string, 0, len(page))
			for _, b := range page {
				names = append(names, b.Bucket.Name)
			}
			calls = append(calls, strings.Join(names, ","))
			return nil
		}
		err := op.Run(ctx, o, r)
		return calls, err
	}
	It("is radosgw's list_buckets, a read authorized as s3:ListAllMyBuckets", storeless.Spec, func() {
		o := &op.ListBuckets{}
		Expect(o.Name()).To(Equal("list_buckets"))
		Expect(o.Action()).To(Equal(policy.S3ListAllMyBuckets))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
	})
	It("denies an identity whose op mask lacks read", storeless.Spec, func(ctx SpecContext) {
		id := identity(alice)
		id.OpMask = op.OpTypeWrite
		_, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: id})
		Expect(err).To(MatchError(op.ErrAccessDenied))
	})
	Describe("an admin identity", func() {
		var authz *opfakes.FakeAuthorizer
		BeforeEach(func() {
			authz = &opfakes.FakeAuthorizer{}
			env.Authz = authz
		})
		admin := func() op.Identity {
			id := identity(alice)
			id.Admin = true
			return id
		}
		It("gets any other error from the authorizer", storeless.Spec, func(ctx SpecContext) {
			authz.VerifyUserReturns(op.ErrInternalError)
			calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: admin()})
			Expect(err).To(MatchError(op.ErrInternalError))
			Expect(calls).To(BeEmpty())
		})
	})
})
