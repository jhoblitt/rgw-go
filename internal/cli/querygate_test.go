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
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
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

// The router refuses a query a SigV4 signature and the argument parsers can
// read differently (s3.AmbiguousQuery) before it authenticates or dispatches
// anything. These specs run requests through the router, both handlers and
// the verifier, on both releases.
var _ = Describe("the router's query gate", func() {
	const (
		accessKey = "AKROOT"
		secret    = "secret-root"
	)
	var (
		routes   []string
		releases []denc.Release
		now      time.Time
	)
	BeforeEach(func() {
		routes = []string{"SigV4 header", "SigV4 presigned", "SigV2 header", "SigV2 presigned", "anonymous"}
		releases = []denc.Release{denc.Squid, denc.Tentacle}
		now = time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	})

	type gate struct {
		h, admin http.Handler
		auth     *countingAuth
		ran      []string // each op dispatched
		query    url.Values
	}
	newGate := func(rel denc.Release) *gate {
		env := &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
		if !storeless.Current() {
			store := memstore.New(memstore.Config{Params: meta.ZoneParams{Name: "z1"}, Release: rel})
			info := meta.NewUserInfo()
			info.UserID, info.System = meta.UserID{ID: "root"}, 1
			info.AccessKeys = map[string]meta.AccessKey{accessKey: {ID: accessKey, Secret: secret, Active: true}}
			store.AddUser(info)
			addStore(env, store)
		}
		cfg := s3.Config{
			DNSNames: []string{"s3.example.com"}, WebsiteNames: []string{"web.example.com"}, Website: true,
		}
		acfg := auth.DefaultConfig()
		acfg.HostNames = cfg.HostNames()
		acfg.Now = func() time.Time { return now }
		g := &gate{auth: &countingAuth{Authenticator: auth.New(acfg, env.Users, env.Accounts)}}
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

	// sign returns the query and headers the root user's client sends for
	// method on path and query, signed by route. The query comes back in
	// front of any argument the route adds, so what begins it still does.
	sign := func(ctx context.Context, route, method, path, query string) (string, http.Header) {
		req := httptest.NewRequestWithContext(ctx, method, "http://127.0.0.1"+path, nil)
		req.URL.RawQuery = query
		creds := aws.Credentials{AccessKeyID: accessKey, SecretAccessKey: secret}
		signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping = true })
		// The canonical resource holds none of these specs' arguments: none
		// is one SigV2 signs.
		v2 := func(date string) string {
			mac := hmac.New(sha1.New, []byte(secret))
			mac.Write([]byte(method + "\n\n\n" + date + "\n" + path))
			return base64.StdEncoding.EncodeToString(mac.Sum(nil))
		}
		switch route {
		case "SigV4 header":
			req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
			Expect(signer.SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", now)).To(Succeed())
			return query, req.Header
		case "SigV4 presigned":
			req.URL.RawQuery += "&X-Amz-Expires=300"
			signed, _, err := signer.PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", now)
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
			date := now.Format(http.TimeFormat)
			return query, http.Header{"Date": {date}, "Authorization": {"AWS " + accessKey + ":" + v2(date)}}
		case "SigV2 presigned":
			expires := strconv.FormatInt(now.Unix()+300, 10)
			return query + "&AWSAccessKeyId=" + accessKey + "&Expires=" + expires + "&Signature=" + url.QueryEscape(v2(expires)), http.Header{}
		}
		return query, http.Header{}
	}

	// send reads the request as the server does and gives it to h.
	send := func(h http.Handler, method, host, target string, hdr http.Header) *httptest.ResponseRecorder {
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

	refused := func(g *gate, rec *httptest.ResponseRecorder, what string) {
		GinkgoHelper()
		Expect(rec.Code).To(Equal(http.StatusBadRequest), what)
		Expect(rec.Body.String()).To(Equal("400 Bad Request"), what)
		Expect(rec.Header().Get("Connection")).To(Equal("close"), what)
		Expect(g.auth.requests).To(BeZero(), "%s: requests authenticated", what)
		Expect(g.auth.uploads).To(BeZero(), "%s: forms authenticated", what)
		Expect(g.ran).To(BeEmpty(), "%s: ops dispatched", what)
	}

	DescribeTable("refuses, unauthenticated, on every signing route and to both handlers,", storeless.Spec,
		func(ctx SpecContext, query string) {
			for _, rel := range releases {
				for _, path := range []string{"/bucket/key", "/admin/info"} {
					for _, route := range routes {
						g := newGate(rel)
						sent, hdr := sign(ctx, route, http.MethodGet, path, query)
						refused(g, send(g.h, http.MethodGet, "127.0.0.1", path+"?"+sent, hdr), rel.String()+" "+path+" "+route)
					}
				}
			}
		},
		Entry("a percent sign ending a value", "x=%"),
		Entry("one hex digit ending a value", "x=%4"),
		Entry("a bad hex digit in a value", "x=%zz"),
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

	DescribeTable("serves, on every signing route and from both handlers,",
		func(ctx SpecContext, query, name, value string) {
			for _, rel := range releases {
				for path, op := range map[string]string{"/bucket/key": "get_obj", "/admin/info": "get_info"} {
					for _, route := range routes {
						what := rel.String() + " " + path + " " + route
						g := newGate(rel)
						sent, hdr := sign(ctx, route, http.MethodGet, path, query)
						rec := send(g.h, http.MethodGet, "127.0.0.1", path+"?"+sent, hdr)
						Expect(g.auth.requests).To(Equal(1), what)
						Expect(g.ran).To(Equal([]string{op}), "%s: %d %s", what, rec.Code, rec.Body)
						Expect(g.query).To(HaveKeyWithValue(name, []string{value}), what)
					}
				}
			}
		},
		Entry("a well-formed escape", "x=a%2Fb", "x", "a/b"),
		Entry("an escaped = after a token's first raw one", "x=a%3Db", "x", "a=b"),
		Entry("an escaped &", "x=a%26b", "x", "a&b"),
		Entry("a +", "x=a+b", "x", "a b"),
		Entry("an empty token", "x=1&&y=2", "y", "2"),
		Entry("a name with no =", "y&x", "x", ""),
		Entry("a first name that begins with an escaped ?", "%3Fx=1", "?x", "1"),
		Entry("an X-Amz- name twice in one spelling, for its last value", "X-Amz-Z=1&X-Amz-Z=2", "x-amz-z", "2"),
	)

	// Each request is signed over signed and sent with sent, which has the
	// same canonical query. The admin handler alone grants both and runs two
	// ops, so the signature is good and only the router refuses the second.
	DescribeTable("refuses the second admin op one SigV4 signature reaches",
		func(ctx SpecContext, method, path, signed, sent, op, other string) {
			for _, rel := range releases {
				_, hdr := sign(ctx, "SigV4 header", method, path, signed)
				g := newGate(rel)
				Expect(send(g.h, method, "127.0.0.1", path+"?"+signed, hdr).Code).To(Equal(http.StatusNoContent), rel.String())
				Expect(g.ran).To(Equal([]string{op}), "%s: the router serves the request as signed", rel)

				bare := newGate(rel)
				Expect(send(bare.admin, method, "127.0.0.1", path+"?"+sent, hdr).Code).To(Equal(http.StatusNoContent), rel.String())
				Expect(bare.ran).To(Equal([]string{other}), "%s: the handler behind the router runs another", rel)

				g = newGate(rel)
				refused(g, send(g.h, method, "127.0.0.1", path+"?"+sent, hdr), rel.String())
			}
		},
		Entry("a user DELETE of a key", http.MethodDelete, "/admin/user", "key&uid=u", "key=%zz&uid=u", "remove_access_key", "remove_user"),
		Entry("a user DELETE of a subuser", http.MethodDelete, "/admin/user", "subuser&uid=u", "subuser=%zz&uid=u", "remove_subuser", "remove_user"),
		Entry("a user PUT of caps", http.MethodPut, "/admin/user", "caps&uid=u", "caps=%zz&uid=u", "add_user_caps", "create_user"),
		Entry("a bucket GET of its policy", http.MethodGet, "/admin/bucket", "policy&bucket=b", "policy=%zz&bucket=b", "get_policy", "get_bucket_info"),
		Entry("a bucket DELETE of an object", http.MethodDelete, "/admin/bucket", "object&bucket=b", "object=%zz&bucket=b", "remove_object", "remove_bucket"),
	)

	DescribeTable("stands before", storeless.Spec,
		func(method, host, target string) {
			for _, rel := range releases {
				g := newGate(rel)
				refused(g, send(g.h, method, host, target, http.Header{}), rel.String())
			}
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
