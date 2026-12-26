package cli_test

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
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

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// countingAuth counts the requests handed to an authenticator.
type countingAuth struct {
	s3.Authenticator
	requests, uploads int
}

func (c *countingAuth) Authenticate(ctx context.Context, r *http.Request, forms op.PayloadForms) (*op.AuthResult, error) {
	c.requests++
	return c.Authenticator.Authenticate(ctx, r, forms)
}

func (c *countingAuth) AuthenticateBrowserUpload(ctx context.Context, creds op.BrowserUploadCredentials) (*op.AuthResult, error) {
	c.uploads++
	return c.Authenticator.AuthenticateBrowserUpload(ctx, creds)
}

const (
	gateKey    = "AKROOT"
	gateSecret = "secret-root"
)

var (
	gateTime = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	// gateRoutes are the ways a request is signed.
	gateRoutes = []string{"SigV4 header", "SigV4 presigned", "SigV2 header", "SigV2 presigned", "anonymous"}
)

// queryGate is the router over both handlers, whose ops only record that they ran.
type queryGate struct {
	h, admin http.Handler
	auth     *countingAuth
	ran      []string // each op dispatched
	query    url.Values
}

// newQueryGate is a gate on env, whose stores the verifier reads. env has none
// for a spec whose requests are not to reach it.
func newQueryGate(env *op.Env) *queryGate {
	cfg := s3.Config{
		DNSNames: []string{"s3.example.com"}, WebsiteNames: []string{"web.example.com"}, Website: true,
	}
	acfg := auth.DefaultConfig()
	acfg.HostNames = cfg.HostNames()
	acfg.Now = func() time.Time { return gateTime }
	g := &queryGate{auth: &countingAuth{Authenticator: auth.New(acfg, env.Users, env.Accounts)}}
	s3h := s3.NewHandler(env, g.auth, cfg)
	for _, name := range []string{"get_obj", "get_acls", "get_obj_tags", "list_bucket", "list_buckets", "post_obj"} {
		s3h.Register(name, func(_ context.Context, w http.ResponseWriter, r *op.Request) error {
			g.ran, g.query = append(g.ran, name), r.Query
			w.WriteHeader(http.StatusNoContent)
			return nil
		})
	}
	adminH := admin.NewHandler(env, g.auth, admin.Config{Prefix: "admin", HostNames: cfg.HostNames()})
	for _, name := range []string{
		"get_info", "remove_user", "remove_access_key", "remove_subuser", "create_user", "add_user_caps",
		"get_bucket_info", "get_policy", "remove_bucket", "remove_object",
	} {
		adminH.Register(name, func(_ context.Context, w http.ResponseWriter, r *op.Request, _ admin.Request) error {
			g.ran, g.query = append(g.ran, name), r.Query
			w.WriteHeader(http.StatusNoContent)
			return nil
		})
	}
	g.admin = adminH
	g.h = cli.NewAdminRouter(s3h, adminH, "/admin", env, cfg, []string{"/swift"})
	return g
}

func gateEnv() *op.Env { return &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}} }

// signGate returns the query and headers the root user's client sends for
// method on path and query, signed by route. The query comes back in front of
// any argument the route adds, so what begins it still does.
func signGate(ctx context.Context, route, method, path, query string) (string, http.Header) {
	req := httptest.NewRequestWithContext(ctx, method, "http://127.0.0.1"+path, nil)
	req.URL.RawQuery = query
	creds := aws.Credentials{AccessKeyID: gateKey, SecretAccessKey: gateSecret}
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
	// The canonical resource holds none of these specs' arguments: none
	// is one SigV2 signs.
	v2 := func(date string) string {
		mac := hmac.New(sha1.New, []byte(gateSecret))
		mac.Write([]byte(method + "\n\n\n" + date + "\n" + path))
		return base64.StdEncoding.EncodeToString(mac.Sum(nil))
	}
	switch route {
	case "SigV4 header":
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		Expect(signer.SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", gateTime)).To(Succeed())
		return query, req.Header
	case "SigV4 presigned":
		req.URL.RawQuery += "&X-Amz-Expires=300"
		signed, _, err := signer.PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", gateTime)
		Expect(err).NotTo(HaveOccurred())
		u, err := url.Parse(signed)
		Expect(err).NotTo(HaveOccurred())
		added := u.Query()
		var b strings.Builder
		b.WriteString(query)
		for _, name := range []string{
			"X-Amz-Algorithm", "X-Amz-Credential", "X-Amz-Date", "X-Amz-Expires", "X-Amz-SignedHeaders", "X-Amz-Signature",
		} {
			b.WriteString("&" + name + "=" + url.QueryEscape(added.Get(name)))
		}
		return b.String(), http.Header{}
	case "SigV2 header":
		date := gateTime.Format(http.TimeFormat)
		return query, http.Header{"Date": {date}, "Authorization": {"AWS " + gateKey + ":" + v2(date)}}
	case "SigV2 presigned":
		expires := strconv.FormatInt(gateTime.Unix()+300, 10)
		return query + "&AWSAccessKeyId=" + gateKey + "&Expires=" + expires + "&Signature=" + url.QueryEscape(v2(expires)), http.Header{}
	}
	return query, http.Header{}
}

// sendGate reads the request as the server does and gives it to h.
func sendGate(h http.Handler, method, host, target string, hdr http.Header) *httptest.ResponseRecorder {
	var b strings.Builder
	b.WriteString(method + " " + target + " HTTP/1.1\r\nHost: " + host + "\r\n")
	Expect(hdr.Write(&b)).To(Succeed())
	b.WriteString("\r\n")
	req, err := http.ReadRequest(bufio.NewReader(strings.NewReader(b.String())))
	Expect(err).NotTo(HaveOccurred(), "net/http reads %q", target)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

// expectRefused checks that rec refuses a request the gate handed to nobody.
func (g *queryGate) expectRefused(rec *httptest.ResponseRecorder, what string) {
	GinkgoHelper()
	Expect(rec.Code).To(Equal(http.StatusBadRequest), what)
	Expect(rec.Body.String()).To(Equal("400 Bad Request"), what)
	Expect(rec.Header().Get("Connection")).To(Equal("close"), what)
	Expect(g.auth.requests).To(BeZero(), "%s: requests authenticated", what)
	Expect(g.auth.uploads).To(BeZero(), "%s: forms authenticated", what)
	Expect(g.ran).To(BeEmpty(), "%s: ops dispatched", what)
}

// The router refuses a query a SigV4 signature and the argument parsers can
// read differently (s3.AmbiguousQuery) before it authenticates or dispatches
// anything. These specs run requests through the router, both handlers and
// the verifier.
var _ = Describe("the router's query gate", func() {
	DescribeTable("refuses, unauthenticated, on every signing route and to both handlers,", storeless.Spec,
		func(ctx SpecContext, query string) {
			for _, path := range []string{"/bucket/key", "/admin/info"} {
				for _, route := range gateRoutes {
					g := newQueryGate(gateEnv())
					sent, hdr := signGate(ctx, route, http.MethodGet, path, query)
					g.expectRefused(sendGate(g.h, http.MethodGet, "127.0.0.1", path+"?"+sent, hdr), path+" "+route)
				}
			}
		},
		Entry("a percent sign ending a value", "x=%"),
		Entry("one hex digit ending a value", "x=%4"),
		Entry("a bad hex digit in a value", "x=%zz"),
		Entry("a presigned URL's names that the arguments lose", "X-Amz-Algorithm%=AWS4-HMAC-SHA256&X-Amz-Expires%=10"),
		Entry("a percent sign ending a name", "x%=1"),
		Entry("one hex digit ending a name", "x%4"),
		Entry("a bad hex digit in a name", "x%4gy=1"),
		Entry("an escaped = before a token's first raw one", "x%3Dy=1"),
		Entry("an escaped = in a token with no raw one", "x%3dy"),
		Entry("a ? that begins the query", "?x=1"),
		Entry("two spellings of an X-Amz- name", "X-Amz-Meta-A=1&x-amz-meta-a=2"),
		Entry("the same two in the other order", "x-amz-meta-a=2&X-Amz-Meta-A=1"),
		Entry("the same two with other tokens between", "X-Amz-Meta-A=1&x=1&&y&x-amz-meta-a=2"),
		Entry("a signature in a case the parsers do not fold", "X-AMZ-SIGNATURE=1"),
		Entry("a value with no name beside an empty token", "=x&&y=1"),
	)

	DescribeTable("stands before", storeless.Spec,
		func(method, host, target string) {
			g := newQueryGate(gateEnv())
			g.expectRefused(sendGate(g.h, method, host, target, http.Header{}), target)
		},
		Entry("the website endpoint", http.MethodGet, "site.web.example.com", "/index.html?x=%zz"),
		Entry("a browser upload's POST", http.MethodPost, "127.0.0.1", "/bucket?x=%zz"),
		Entry("a preflight", http.MethodOptions, "127.0.0.1", "/bucket/key?x=%zz"),
		Entry("an API rgw-go does not serve", http.MethodGet, "127.0.0.1", "/swift/v1?x=%zz"),
		Entry("the query of a target whose path is in its query", http.MethodGet, "127.0.0.1", "http://127.0.0.1?x/bucket/key?x=%zz"),
		Entry("that query when it begins with a ?, which the target's own does not", http.MethodGet, "127.0.0.1", "http://127.0.0.1?x/bucket/key??x=1"),
		Entry("the query an absolute-form target without a path carries", http.MethodGet, "127.0.0.1", "http://127.0.0.1?x=%zz"),
	)
})
