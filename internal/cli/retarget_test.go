package cli_test

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

const (
	retargetKey     = "AKALICE"
	retargetSecret  = "secret-alice"
	retargetDNSName = "s3.example.com"
)

var (
	retargetTime  = time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	retargetForms = []string{"SigV4 presigned", "SigV2 presigned", "SigV4 header", "SigV2 header"}
)

// served is the route that served a request, and what it was served for.
type served struct{ route, bucket, object string }

// retargetRouter is the router over the S3 handler and the verifier, whose
// routes answer nothing but what they were served for.
type retargetRouter struct {
	h    http.Handler
	seen chan served
}

func newRetargetRouter(env *op.Env) *retargetRouter {
	cfg := s3.Config{DNSNames: []string{retargetDNSName}}
	acfg := auth.DefaultConfig()
	acfg.HostNames = cfg.HostNames()
	acfg.Now = func() time.Time { return retargetTime }
	s3h := s3.NewHandler(env, auth.New(acfg, env.Users, env.Accounts), cfg)
	r := &retargetRouter{seen: make(chan served, 8)}
	for _, route := range []string{"get_obj", "get_acls", "get_obj_tags", "list_buckets", "get_usage", "list_bucket", "get_bucket_policy"} {
		s3h.Register(route, func(_ context.Context, w http.ResponseWriter, req *op.Request) error {
			r.seen <- served{route, req.Bucket, req.Object.Name}
			w.WriteHeader(http.StatusOK)
			return nil
		})
	}
	r.h = cli.NewRouter(s3h, env, cfg, nil)
	return r
}

// signRetargeted returns the query and headers alice's client sends for GET path
// on host, in the given form.
func signRetargeted(ctx context.Context, form, host, path string) (string, http.Header) {
	req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://"+host+path, nil)
	creds := aws.Credentials{AccessKeyID: retargetKey, SecretAccessKey: retargetSecret}
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	resource := path
	if b, ok := strings.CutSuffix(host, "."+retargetDNSName); ok {
		resource = "/" + b + path
	}
	v2 := func(date string) string {
		mac := hmac.New(sha1.New, []byte(retargetSecret))
		mac.Write([]byte("GET\n\n\n" + date + "\n" + resource))
		return base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	switch form {
	case "SigV4 presigned":
		req.URL.RawQuery = "X-Amz-Expires=300"
		u, _, err := signer.PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", retargetTime)
		Expect(err).NotTo(HaveOccurred())
		parsed, err := url.Parse(u)
		Expect(err).NotTo(HaveOccurred())
		return parsed.RawQuery, http.Header{}
	case "SigV2 presigned":
		expires := strconv.FormatInt(retargetTime.Unix()+300, 10)
		return "AWSAccessKeyId=" + retargetKey + "&Expires=" + expires + "&Signature=" + url.QueryEscape(v2(expires)), http.Header{}
	case "SigV4 header":
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		Expect(signer.SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", retargetTime)).To(Succeed())
		return "", req.Header
	case "SigV2 header":
		date := retargetTime.Format(http.TimeFormat)
		return "", http.Header{"Date": {date}, "Authorization": {"AWS " + retargetKey + ":" + v2(date)}}
	}
	Fail("no form " + form)
	return "", nil
}

// send reads the request line and headers as the server does, serves
// them through the router, and returns the route that served them, or
// the status and body when none did.
func (r *retargetRouter) send(target, host string, hdr http.Header) served {
	var b strings.Builder
	fmt.Fprintf(&b, "GET %s HTTP/1.1\r\nHost: %s\r\n", target, host)
	for k, vs := range hdr {
		for _, v := range vs {
			fmt.Fprintf(&b, "%s: %s\r\n", k, v)
		}
	}
	b.WriteString("\r\n")
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(b.String())))
	Expect(err).NotTo(HaveOccurred(), "net/http reads %q", target)
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	select {
	case s := <-r.seen:
		return s
	default:
		return served{route: fmt.Sprintf("%d %s", rec.Code, strings.TrimSpace(rec.Body.String()))}
	}
}

// A signature covers the path and query req_info splits from the target.
// These specs take a request alice signed for GetObject on bucket/key, put
// the same path and query in an absolute-form target whose query holds the
// path, and send it through the router, the S3 handler and the verifier: it
// must be served as that GetObject or refused, never as another op.
var _ = Describe("a signed request moved into an absolute-form target", func() {
	// SigV4 signs a bad hex digit's empty decode as "/", the same as a
	// ListObjects on the bucket, which radosgw would serve as ListBuckets.
	It("is refused when its path holds a bad hex digit", storeless.Spec, func(ctx SpecContext) {
		r := newRetargetRouter(&op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}})
		got, want := map[string]served{}, map[string]served{}
		for _, form := range retargetForms {
			query, hdr := signRetargeted(ctx, form, "bucket.s3.example.com", "/")
			got[form] = r.send("http://bucket.s3.example.com?x/%zz?"+query, "bucket.s3.example.com", hdr)
			want[form] = served{route: "400 400 Bad Request"}
		}
		Expect(got).To(Equal(want))
	})
})
