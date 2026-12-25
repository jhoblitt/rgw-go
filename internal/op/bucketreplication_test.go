//go:build integration

package op_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("GetBucketReplication", cephtest.CheckCluster, func() {
	var (
		f      *writeFixture
		authzr *opfakes.FakeAuthorizer
	)
	BeforeEach(func(ctx SpecContext) {
		f, authzr = newWriteSite(ctx), &opfakes.FakeAuthorizer{}
		f.env.Authz = authzr
	})
	run := func(ctx context.Context, bucket string, mask uint32) error {
		r := f.req(http.MethodGet, bucket, "")
		r.Identity.OpMask = mask
		return op.Run(ctx, &op.GetBucketReplication{}, r)
	}

	It("asks for s3:GetReplicationConfiguration on the bucket, or READ_ACP, before it answers", func(ctx SpecContext) {
		Expect(run(ctx, "plain", op.OpTypeAll)).To(MatchError(op.ErrNoSuchReplication))
		Expect(authzr.VerifyBucketCallCount()).To(Equal(1))
		_, r, a, perm := authzr.VerifyBucketArgsForCall(0)
		Expect(r.BucketRec.Info.Bucket.Name).To(Equal("plain"))
		Expect(a).To(Equal(policy.S3GetReplicationConfiguration))
		Expect(perm).To(Equal(acl.PermReadACP), "rgw_iam_policy.h:273-289 at v19.2.7")
	})
	It("answers a missing bucket before the permission check", func(ctx SpecContext) {
		Expect(run(ctx, "nope", op.OpTypeAll)).To(MatchError(op.ErrNoSuchBucket))
		Expect(authzr.VerifyBucketCallCount()).To(BeZero())
	})
	It("redirects for another zonegroup's bucket before the permission check", func(ctx SpecContext) {
		editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Zonegroup = "zg-2" })
		Expect(run(ctx, "plain", op.OpTypeAll)).To(MatchError(op.ErrPermanentRedirect))
		Expect(authzr.VerifyBucketCallCount()).To(BeZero())
	})
	It("refuses an op mask without read", func(ctx SpecContext) {
		Expect(run(ctx, "plain", op.OpTypeAll&^op.OpTypeRead)).To(MatchError(op.ErrAccessDenied))
	})
})
