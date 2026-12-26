package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket ops", func() {
	var (
		env *op.Env
		bob *op.UserRecord
	)
	BeforeEach(func() {
		f := newWriteUsers()
		env, bob = f.env, &op.UserRecord{Info: *f.bob.User}
		env.Zone = &opfakes.FakeZoneInfo{}
	})
	identity := func(rec *op.UserRecord) op.Identity {
		return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask}
	}
	request := func(who *op.UserRecord, bucket string) *op.Request {
		return &op.Request{Env: env, Bucket: bucket, Identity: identity(who)}
	}

	Describe("CreateBucket", func() {
		It("is radosgw's create_bucket, a write authorized as s3:CreateBucket", storeless.Spec, func() {
			o := &op.CreateBucket{}
			Expect(o.Name()).To(Equal("create_bucket"))
			Expect(o.Action()).To(Equal(policy.S3CreateBucket))
			Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
		})
	})

	Describe("DeleteBucket", func() {
		It("answers success when the store lost an entry-point race", func(ctx SpecContext) {
			buckets := &opfakes.FakeBucketStore{}
			buckets.GetBucketReturns(&op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "plain"}, Owner: meta.UserOwner(bob.Info.UserID)}}, nil)
			buckets.DeleteBucketAuthorizedReturns(op.ErrConcurrentModification)
			env.Buckets = buckets
			Expect(op.Run(ctx, &op.DeleteBucket{}, request(bob, "plain"))).To(Succeed(), "rgw_op.cc:3792-3797")
		})
	})

	Describe("GetBucketLocation", func() {
		It("is radosgw's get_bucket_location, a read authorized as s3:GetBucketLocation", storeless.Spec, func() {
			o := &op.GetBucketLocation{}
			Expect(o.Name()).To(Equal("get_bucket_location"))
			Expect(o.Action()).To(Equal(policy.S3GetBucketLocation))
			Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		})
	})
})
