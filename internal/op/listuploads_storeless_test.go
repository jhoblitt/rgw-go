package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("ListMultipartUploads", func() {
	It("is radosgw's list_bucket_multiparts, a read of s3:ListBucketMultipartUploads", storeless.Spec, func() {
		o := &op.ListMultipartUploads{}
		Expect(o.Name()).To(Equal("list_bucket_multiparts"))
		Expect(o.Action()).To(Equal(policy.S3ListBucketMultipartUploads))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
	})
})
