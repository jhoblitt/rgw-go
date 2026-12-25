package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("public access block ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetPublicAccessBlock, rgw_op.h:2610-2621 at v19.2.7", &op.GetPublicAccessBlock{},
			"get_bucket_public_access_block", policy.S3GetBucketPublicAccessBlock, op.OpTypeRead),
		Entry("PutPublicAccessBlock, rgw_op.h:2596-2608 at v19.2.7", &op.PutPublicAccessBlock{},
			"put_bucket_public_access_block", policy.S3PutBucketPublicAccessBlock, op.OpTypeWrite),
		Entry("DeletePublicAccessBlock, a write authorized as s3:PutBucketPublicAccessBlock, rgw_op.h:2623-2635 and rgw_op.cc:8733 at v19.2.7",
			&op.DeletePublicAccessBlock{}, "delete_bucket_public_access_block", policy.S3PutBucketPublicAccessBlock, op.OpTypeWrite),
	)
})
