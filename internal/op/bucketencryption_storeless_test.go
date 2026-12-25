package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/sse"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket encryption ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketEncryption, rgw_op.h:1782-1794 at v19.2.7", &op.GetBucketEncryption{}, "get_bucket_encryption", policy.S3GetBucketEncryption, op.OpTypeRead),
		Entry("PutBucketEncryption, rgw_op.h:1766-1780 at v19.2.7", &op.PutBucketEncryption{}, "put_bucket_encryption", policy.S3PutBucketEncryption, op.OpTypeWrite),
		Entry("DeleteBucketEncryption, a write authorized as s3:PutBucketEncryption, rgw_op.h:1796-1808 and rgw_op.cc:8843-8849 at v19.2.7",
			&op.DeleteBucketEncryption{}, "delete_bucket_encryption", policy.S3PutBucketEncryption, op.OpTypeWrite),
	)
	It("names the key id attr radosgw's SSE-S3 backend writes", storeless.Spec, func() {
		Expect(op.AttrBucketEncryptionKeyID).To(Equal("user.rgw.sse-s3.key-id"), "rgw_common.h:173-175 at v19.2.7")
	})
})

// aesEncryption is aesEncryptionDoc's configuration.
func aesEncryption() sse.BucketEncryptionConfig {
	return sse.BucketEncryptionConfig{Rule: &sse.ServerSideEncryptionConfiguration{
		Apply: sse.ApplyServerSideEncryptionByDefault{SSEAlgorithm: "AES256"},
	}}
}

func encryptionAttr(c sse.BucketEncryptionConfig) []byte {
	e := denc.NewEncoder()
	c.Encode(e, denc.Squid)
	return e.Bytes()
}
