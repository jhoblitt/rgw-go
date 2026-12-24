package auth_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"io"
	"net/http"
	"net/http/httptest"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// headerV2 is a SigV2 request for method and target, a path and query,
// carrying body and hdr, signed in its Authorization header for alice at
// v2Date over sts.
func headerV2(ctx context.Context, method, target, body string, hdr map[string]string, sts string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, method, "http://s3.example.com"+target, nil)
	if body != "" {
		req = newBodyRequest(ctx, method, "http://s3.example.com"+target, body)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	req.Header.Set("Date", v2Date)
	mac := hmac.New(sha1.New, []byte(secretOf("alice")))
	mac.Write([]byte(sts))
	req.Header.Set("Authorization", "AWS "+accessKeyOf("alice")+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return req
}

// partParams is a multipart store that records the PutParams of each part it
// writes.
type partParams struct {
	op.MultipartStore
	params *[]op.PutParams
}

func (p partParams) PutPart(ctx context.Context, up *op.Upload, n int, body io.Reader, pp op.PutParams) (*op.PartResult, error) {
	*p.params = append(*p.params, pp)
	return p.MultipartStore.PutPart(ctx, up, n, body, pp)
}

var _ = Describe("The query parameters a SigV2 signature does not cover", func() {
	var v *auth.Verifier

	BeforeEach(func() {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, nil, nil)
	})

	DescribeTable("names the route each request authenticated on",
		func(ctx SpecContext, build func(context.Context) *http.Request, want op.AuthRoute) {
			res, err := v.Authenticate(ctx, build(ctx), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Route).To(Equal(want))
		},
		Entry("an anonymous request, which signs nothing", storeless.Spec, func(ctx context.Context) *http.Request {
			return newGet(ctx, "http://s3.example.com/b/k?x-amz-meta-x=1")
		}, op.RouteAnonymous),
	)
})

// presignedV4 is a presigned SigV4 request for method and target, presigned
// for alice at fixedNow, carrying body.
func presignedV4(ctx context.Context, method, target, body string) *http.Request {
	creds := aws.Credentials{AccessKeyID: accessKeyOf("alice"), SecretAccessKey: secretOf("alice")}
	signed, _, err := sdkSigner().PresignHTTP(ctx, creds, httptest.NewRequestWithContext(ctx, method, target, nil),
		"UNSIGNED-PAYLOAD", "s3", "us-east-1", fixedNow())
	Expect(err).NotTo(HaveOccurred())
	if body == "" {
		return httptest.NewRequestWithContext(ctx, method, signed, nil)
	}
	return newBodyRequest(ctx, method, signed, body)
}
