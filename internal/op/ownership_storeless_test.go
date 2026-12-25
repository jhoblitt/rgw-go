package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket ownership controls ops", func() {
	DescribeTable("is v21.1.2's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketOwnershipControls, rgw_op.h:2012-2021 at v21.1.2", &op.GetBucketOwnershipControls{},
			"get_bucket_ownership_controls", policy.S3GetBucketOwnershipControls, op.OpTypeRead),
		Entry("PutBucketOwnershipControls, rgw_op.h:1999-2010 at v21.1.2", &op.PutBucketOwnershipControls{},
			"put_bucket_ownership_controls", policy.S3PutBucketOwnershipControls, op.OpTypeWrite),
		Entry("DeleteBucketOwnershipControls, a write authorized as s3:PutBucketOwnershipControls, rgw_op.h:2023-2030 and rgw_op.cc:10336-10342 at v21.1.2",
			&op.DeleteBucketOwnershipControls{}, "delete_bucket_ownership_controls", policy.S3PutBucketOwnershipControls, op.OpTypeWrite),
	)
})
