package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket website ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketWebsite, rgw_op.h:1057-1059 at v19.2.7", &op.GetBucketWebsite{}, "get_bucket_website", policy.S3GetBucketWebsite, op.OpTypeRead),
		Entry("SetBucketWebsite, rgw_op.h:1076-1078 at v19.2.7", &op.SetBucketWebsite{}, "set_bucket_website", policy.S3PutBucketWebsite, op.OpTypeWrite),
		Entry("DeleteBucketWebsite, a write, rgw_op.h:1090-1092 at v19.2.7", &op.DeleteBucketWebsite{}, "delete_bucket_website", policy.S3DeleteBucketWebsite, op.OpTypeWrite),
	)
})
