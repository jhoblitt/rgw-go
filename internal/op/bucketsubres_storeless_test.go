package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket subresource ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketACL", &op.GetBucketACL{}, "get_acls", policy.S3GetBucketAcl, op.OpTypeRead),
		Entry("PutBucketACL", &op.PutBucketACL{}, "put_acls", policy.S3PutBucketAcl, op.OpTypeWrite),
		Entry("GetBucketPolicy", &op.GetBucketPolicy{}, "get_bucket_policy", policy.S3GetBucketPolicy, op.OpTypeRead),
		Entry("PutBucketPolicy", &op.PutBucketPolicy{}, "put_bucket_policy", policy.S3PutBucketPolicy, op.OpTypeWrite),
		Entry("DeleteBucketPolicy, a write", &op.DeleteBucketPolicy{}, "delete_bucket_policy", policy.S3DeleteBucketPolicy, op.OpTypeWrite),
		Entry("GetBucketTagging", &op.GetBucketTagging{}, "get_bucket_tags", policy.S3GetBucketTagging, op.OpTypeRead),
		Entry("PutBucketTagging", &op.PutBucketTagging{}, "put_bucket_tags", policy.S3PutBucketTagging, op.OpTypeWrite),
		Entry("DeleteBucketTagging, a delete authorized as s3:PutBucketTagging", &op.DeleteBucketTagging{}, "delete_bucket_tags", policy.S3PutBucketTagging, op.OpTypeDelete),
	)
})
