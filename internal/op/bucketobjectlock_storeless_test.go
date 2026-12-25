package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket object-lock ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetObjectLockConfiguration, rgw_op.h:2454-2463 at v19.2.7", &op.GetObjectLockConfiguration{}, "get_bucket_object_lock",
			policy.S3GetBucketObjectLockConfiguration, op.OpTypeRead),
		Entry("PutObjectLockConfiguration, rgw_op.h:2436-2452 at v19.2.7", &op.PutObjectLockConfiguration{}, "put_bucket_object_lock",
			policy.S3PutBucketObjectLockConfiguration, op.OpTypeWrite),
	)
})
