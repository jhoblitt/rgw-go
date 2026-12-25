package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("ListObjects", func() {
	It("is radosgw's list_bucket for both versions, a read authorized as s3:ListBucket", storeless.Spec, func() {
		o := &op.ListObjects{V2: true}
		Expect(o.Name()).To(Equal("list_bucket"), "RGWListBucket::name, rgw_op.h:970 at v19.2.6, which the v2 handler inherits")
		Expect(o.Action()).To(Equal(policy.S3ListBucket))
		Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		Expect((&op.ListObjects{ListVersions: true}).Action()).To(Equal(policy.S3ListBucketVersions), "rgw_op.cc:3054-3057")
	})
})
