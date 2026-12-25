package op_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cors"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket CORS ops", func() {
	It("stores the configuration under radosgw's RGW_ATTR_CORS", storeless.Spec, func() {
		Expect(op.AttrCORS).To(Equal("user.rgw.cors"), "rgw_common.h:83 at v19.2.7, :88 at v20.2.4")
	})
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketCORS, rgw_op.h:1707-1709 at v19.2.7", &op.GetBucketCORS{}, "get_cors", policy.S3GetBucketCORS, op.OpTypeRead),
		Entry("PutBucketCORS, rgw_op.h:1726-1728 at v19.2.7", &op.PutBucketCORS{}, "put_cors", policy.S3PutBucketCORS, op.OpTypeWrite),
		Entry("DeleteBucketCORS, a write authorized as s3:PutBucketCORS, rgw_op.h:1741-1743 and rgw_op.cc:6116-6117 at v19.2.7",
			&op.DeleteBucketCORS{}, "delete_cors", policy.S3PutBucketCORS, op.OpTypeWrite),
		Entry("OptionsCORS, which IAM never evaluates and which asks for no op mask, where radosgw's asks for read",
			&op.OptionsCORS{}, op.OptionsCORSName, policy.ActionNone, uint32(0)),
	)

	Describe("error order", func() {
		DescribeTable("stops at the first step that fails, in radosgw's order", storeless.Spec,
			func(ctx SpecContext, o op.Op) {
				r := newWriteUsers().req(http.MethodPut, "plain", "")
				r.Identity.Unverified = true
				Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrInternalError), "there is no store to load the bucket from, nor a check to run")
			},
			Entry("GetBucketCORS refuses an identity granted without a signature compare before it loads anything", &op.GetBucketCORS{}),
			Entry("PutBucketCORS refuses an identity granted without a signature compare", &op.PutBucketCORS{}),
			Entry("DeleteBucketCORS refuses an identity granted without a signature compare", &op.DeleteBucketCORS{}),
		)
	})
})

// decodedCORS is c as GetBucketCORS reads it back from its stored form.
func decodedCORS(c *cors.Configuration) *cors.Configuration {
	GinkgoHelper()
	d, err := cors.Decode(c.Encode())
	Expect(err).NotTo(HaveOccurred())
	return d
}
