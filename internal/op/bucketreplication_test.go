package op_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("GetBucketReplication", storeless.Spec, func() {
	var (
		f       *writeFixture
		buckets *opfakes.FakeBucketStore
		authzr  *opfakes.FakeAuthorizer
	)
	BeforeEach(func(ctx SpecContext) {
		f = newWriteFixture(ctx, denc.Squid)
		buckets, authzr = &opfakes.FakeBucketStore{}, &opfakes.FakeAuthorizer{}
		buckets.GetBucketReturns(&op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "plain"}, Owner: f.alice.Owner}}, nil)
		f.env.Buckets, f.env.Authz, f.env.Zone = buckets, authzr, &opfakes.FakeZoneInfo{}
	})
	run := func(ctx context.Context, mask uint32) error {
		r := f.req(http.MethodGet, "plain", "")
		r.Identity.OpMask = mask
		return op.Run(ctx, &op.GetBucketReplication{}, r)
	}

	It("is radosgw's op", func() {
		o := &op.GetBucketReplication{}
		Expect(o.Name()).To(Equal("get_bucket_replication"), "rgw_op.h:591 at v19.2.7")
		Expect(o.Action()).To(Equal(policy.S3GetReplicationConfiguration), "rgw_op.cc:1251 at v19.2.7")
		Expect(o.OpMask()).To(Equal(op.OpTypeRead), "rgw_op.h:592 at v19.2.7")
	})
	It("asks for s3:GetReplicationConfiguration on the bucket, or READ_ACP, before it answers", func(ctx SpecContext) {
		Expect(run(ctx, op.OpTypeAll)).To(MatchError(op.ErrNoSuchReplication))
		Expect(authzr.VerifyBucketCallCount()).To(Equal(1))
		_, r, a, perm := authzr.VerifyBucketArgsForCall(0)
		Expect(r.BucketRec.Info.Bucket.Name).To(Equal("plain"))
		Expect(a).To(Equal(policy.S3GetReplicationConfiguration))
		Expect(perm).To(Equal(acl.PermReadACP), "rgw_iam_policy.h:273-289 at v19.2.7")
	})
	It("answers a missing bucket before the permission check", func(ctx SpecContext) {
		buckets.GetBucketReturns(nil, op.ErrNoSuchBucket)
		Expect(run(ctx, op.OpTypeAll)).To(MatchError(op.ErrNoSuchBucket))
		Expect(authzr.VerifyBucketCallCount()).To(BeZero())
	})
	It("redirects for another zonegroup's bucket before the permission check", func(ctx SpecContext) {
		buckets.GetBucketReturns(&op.BucketRecord{Info: meta.BucketInfo{
			Bucket: meta.BucketID{Name: "plain"}, Owner: f.alice.Owner, Zonegroup: "zg-2",
		}}, nil)
		Expect(run(ctx, op.OpTypeAll)).To(MatchError(op.ErrPermanentRedirect))
		Expect(authzr.VerifyBucketCallCount()).To(BeZero())
	})
	It("refuses an op mask without read", func(ctx SpecContext) {
		Expect(run(ctx, op.OpTypeAll&^op.OpTypeRead)).To(MatchError(op.ErrAccessDenied))
	})
	It("answers with an error that is no row of radosgw's table", func() {
		Expect(op.Errors()).NotTo(ContainElement(op.ErrNoSuchReplication))
	})
})
