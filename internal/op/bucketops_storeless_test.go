package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket ops", func() {
	Describe("CreateBucket", func() {
		It("is radosgw's create_bucket, a write authorized as s3:CreateBucket", storeless.Spec, func() {
			o := &op.CreateBucket{}
			Expect(o.Name()).To(Equal("create_bucket"))
			Expect(o.Action()).To(Equal(policy.S3CreateBucket))
			Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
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
