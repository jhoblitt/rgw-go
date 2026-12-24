package auth_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// headerSignedV2 is a SigV2 header-signed request for method and target,
// signed as alice at v2Date over sts.
func headerSignedV2(ctx context.Context, method, target, sts string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, method, "http://s3.example.com"+target, nil)
	req.Header.Set("Date", v2Date)
	mac := hmac.New(sha1.New, []byte(secretOf("alice")))
	mac.Write([]byte(sts))
	req.Header.Set("Authorization", "AWS "+accessKeyOf("alice")+":"+base64.StdEncoding.EncodeToString(mac.Sum(nil)))
	return req
}

// Each forged request below signs the string a legitimate request signs,
// with a separator moved inside a value: refused once the request has
// authenticated, so a request radosgw refuses earlier gets radosgw's error.
var _ = Describe("SigV2 separators inside a signed value", func() {
	var v *auth.Verifier

	BeforeEach(func() {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, nil, nil)
	})

	DescribeTable("refuses a forged separator, with radosgw's error first",
		func(ctx SpecContext, build func(context.Context) *http.Request, want OmegaMatcher) {
			_, err := v.Authenticate(ctx, build(ctx), anyPayload)
			Expect(err).To(want)
		},
		Entry("an expired Expires with a line break", storeless.Spec, func(ctx context.Context) *http.Request {
			return presignedV2(ctx, http.MethodGet, "/b/k", "", nil, accessKeyOf("alice"), secretOf("alice"),
				"1440000000%0Ax-amz-acl:private", "GET\n\n\n1440000000\nx-amz-acl:private\n/b/k")
		}, SatisfyAll(MatchError(op.ErrAccessDenied), MatchError(ContainSubstring("expired")))),
	)
})
