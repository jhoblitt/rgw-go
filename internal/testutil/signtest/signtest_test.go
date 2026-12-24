package signtest_test

import (
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/signtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

const (
	accessKey       = "AKALICE"
	secretKey       = "secret-alice"
	unsignedPayload = "UNSIGNED-PAYLOAD"
)

var _ = Describe("Sign", func() {
	DescribeTable("refuses a query its signature would not cover, and leaves the request unsigned", storeless.Spec,
		func(ctx SpecContext, query, reason string) {
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://s3.example.com/b?"+query, http.NoBody)
			Expect(err).NotTo(HaveOccurred())
			req.Header.Set("X-Amz-Content-Sha256", unsignedPayload)
			creds := aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secretKey}
			Expect(signtest.Sign(ctx, req, creds, unsignedPayload, "us-east-1")).To(MatchError(ContainSubstring(reason)))
			Expect(req.Header).NotTo(HaveKey("Authorization"))
			Expect(req.URL.RawQuery).To(Equal(query))
		},
		Entry("a bad escape", "prefix=%zz&versions", `invalid URL escape "%zz"`),
		Entry("a semicolon", "versions;max-keys=1", "invalid semicolon separator"),
		Entry("a repeated name whose values are out of order", "tag=2&tag=1", `the values of "tag" are out of order`),
		Entry("a repeated name whose values are out of order only once encoded", "tag=a-b&tag=a/b", `the values of "tag" are out of order`),
	)
})
