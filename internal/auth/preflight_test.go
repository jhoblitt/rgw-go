package auth_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// signedRoute builds a request for method and target, a path and an optional
// query, carrying hdr and signed for key with secret at fixedNow on one of
// the four signed routes. The specs below sign with wrongSecret, so a
// request that passes passed without its signature compared.
type signedRoute struct {
	name  string
	build func(ctx context.Context, method, target string, hdr http.Header, key, secret string) *http.Request
}

const wrongSecret = "not-the-secret"

func withQuery(target, q string) string {
	if strings.Contains(target, "?") {
		return target + "&" + q
	}
	return target + "?" + q
}

func newRequest(ctx context.Context, method, target string, hdr http.Header) *http.Request {
	req := httptest.NewRequestWithContext(ctx, method, "http://s3.example.com"+target, nil)
	maps.Copy(req.Header, hdr)
	return req
}

func v2Signature(secret, sts string) string {
	mac := hmac.New(sha1.New, []byte(secret))
	mac.Write([]byte(sts))
	return base64.StdEncoding.EncodeToString(mac.Sum(nil))
}

var (
	v4Header = signedRoute{"SigV4 header", func(ctx context.Context, method, target string, hdr http.Header, key, secret string) *http.Request {
		return signWith(ctx, newRequest(ctx, method, target, hdr), key, secret, fixedNow())
	}}
	v4Query = signedRoute{"SigV4 presigned", func(ctx context.Context, method, target string, hdr http.Header, key, secret string) *http.Request {
		base := newRequest(ctx, method, withQuery(target, "X-Amz-Expires=300"), hdr)
		creds := aws.Credentials{AccessKeyID: key, SecretAccessKey: secret}
		u, _, err := sdkSigner().PresignHTTP(ctx, creds, base, "UNSIGNED-PAYLOAD", "s3", "us-east-1", fixedNow())
		Expect(err).NotTo(HaveOccurred())
		parsed, err := url.Parse(u)
		Expect(err).NotTo(HaveOccurred())
		return newRequest(ctx, method, parsed.RequestURI(), hdr)
	}}
	v2Header = signedRoute{"SigV2 header", func(ctx context.Context, method, target string, hdr http.Header, key, secret string) *http.Request {
		req := newRequest(ctx, method, target, hdr)
		req.Header.Set("Date", v2Date)
		req.Header.Set("Authorization", "AWS "+key+":"+v2Signature(secret, method+"\n\n\n"+v2Date+"\n"+target))
		return req
	}}
	v2Query = signedRoute{"SigV2 presigned", func(ctx context.Context, method, target string, hdr http.Header, key, secret string) *http.Request {
		sig := v2Signature(secret, method+"\n\n\n"+v2Expires+"\n"+target)
		q := "AWSAccessKeyId=" + key + "&Expires=" + v2Expires + "&Signature=" + url.QueryEscape(sig)
		return newRequest(ctx, method, withQuery(target, q), hdr)
	}}
	signedRoutes = []signedRoute{v4Header, v4Query, v2Header, v2Query}
)

// preflightHeaders are a browser's CORS preflight headers, asking for method.
func preflightHeaders(method string) http.Header {
	return http.Header{"Origin": {"https://example.org"}, "Access-Control-Request-Method": {method}}
}

// noMethod is a preflight's headers without Access-Control-Request-Method.
func noMethod() http.Header { return http.Header{"Origin": {"https://example.org"}} }

// requestIDElement is an error document's RequestId, which every request
// draws anew.
var requestIDElement = regexp.MustCompile(`<RequestId>[^<]*</RequestId>`)

var _ = Describe("Verifier on a signed CORS preflight", func() {
	var (
		cfg auth.Config
		v   *auth.Verifier
	)

	BeforeEach(func() {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, nil, nil)
	})

	DescribeTable("refuses a preflight whose Access-Control-Request-Method names no CORS method with 400 InvalidArgument, before the key is looked up", storeless.Spec,
		func(ctx SpecContext, hdr http.Header) {
			for _, f := range signedRoutes {
				users := &opfakes.FakeUserStore{}
				users.GetUserByAccessKeyReturns(nil, op.ErrNoSuchUser)
				req := f.build(ctx, http.MethodOptions, "/plain/k", hdr, "AKNOBODY", wrongSecret)
				_, err := auth.New(cfg, users, nil).Authenticate(ctx, req, 0)
				Expect(err).To(MatchError(op.ErrInvalidArgument), f.name)
				Expect(users.GetUserByAccessKeyCallCount()).To(BeZero(), f.name)
			}
		},
		Entry("a missing one", noMethod()),
		Entry("an empty one", preflightHeaders("")),
		Entry("a CORS method in lower case, which strcmp tells apart", preflightHeaders("get")),
		Entry("a method no CORS rule can allow", preflightHeaders(http.MethodPatch)),
		Entry("OPTIONS itself", preflightHeaders(http.MethodOptions)),
		Entry("COPY, which a CORS rule's flags have room for but get_cors_method_flags never yields", preflightHeaders("COPY")),
		Entry("a repeated one whose last value names no CORS method, the value radosgw's environment keeps",
			http.Header{"Origin": {"https://example.org"}, "Access-Control-Request-Method": {http.MethodGet, http.MethodPatch}}),
	)

	It("takes no rgwx-uid on a system user's preflight", storeless.Spec, func(ctx SpecContext) {
		rec := &op.UserRecord{Info: user("carol", func(u *meta.UserInfo) { u.System = 1 })}
		users := &opfakes.FakeUserStore{}
		users.GetUserByAccessKeyReturns(rec, nil)
		accounts := &opfakes.FakeAccountStore{}
		for _, f := range signedRoutes {
			for _, uid := range []string{"t1%24bob", "RGW00000000000000001"} {
				req := f.build(ctx, http.MethodOptions, "/plain/k?rgwx-uid="+uid, preflightHeaders(http.MethodGet), accessKeyOf("carol"), wrongSecret)
				res, err := auth.New(cfg, users, accounts).Authenticate(ctx, req, 0)
				Expect(err).NotTo(HaveOccurred(), "%s rgwx-uid=%s", f.name, uid)
				Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{ID: "carol"})), "%s rgwx-uid=%s", f.name, uid)
				Expect(res.Identity.Tenant).To(BeEmpty(), "%s rgwx-uid=%s", f.name, uid)
			}
		}
		Expect(users.GetUserCallCount()).To(BeZero(), "the rgwx-uid user is not looked up")
		Expect(accounts.GetAccountCallCount()).To(BeZero(), "the rgwx-uid account is not looked up")
	})

	// A forged request of any other method gets the same refusal, so the
	// preflight tells its sender nothing a forged GET does not.
	DescribeTable("refuses a preflight whose key does not resolve to an active key in its user's record, as a forged request of any method", storeless.Spec,
		func(ctx SpecContext, mutate func(*op.UserRecord), want error) {
			rec := &op.UserRecord{Info: user("alice", nil)}
			mutate(rec)
			users := &opfakes.FakeUserStore{}
			users.GetUserByAccessKeyReturns(rec, nil)
			for _, f := range signedRoutes {
				for _, m := range []string{http.MethodOptions, http.MethodGet} {
					req := f.build(ctx, m, "/plain/k", preflightHeaders(http.MethodGet), accessKeyOf("alice"), wrongSecret)
					_, err := auth.New(cfg, users, nil).Authenticate(ctx, req, 0)
					Expect(err).To(MatchError(want), "%s %s", f.name, m)
				}
			}
		},
		Entry("a key the index knows but the user's record lost",
			func(rec *op.UserRecord) { rec.Info.AccessKeys = nil }, op.ErrAccessDenied),
		Entry("an inactive key a store returns the user of",
			func(rec *op.UserRecord) {
				k := rec.Info.AccessKeys[accessKeyOf("alice")]
				k.Active = false
				rec.Info.AccessKeys[accessKeyOf("alice")] = k
			}, op.ErrInvalidAccessKeyID),
		Entry("an account user whose account does not load",
			func(rec *op.UserRecord) { rec.Info.AccountID = "RGW00000000000000001" }, op.ErrAccessDenied),
	)

	// radosgw takes the canonical method, and so the refusal, after the
	// credentials and the canonical headers and before the payload checks;
	// on SigV2, after Content-MD5 and the date and before the skew check.
	DescribeTable("refuses a preflight's missing method where radosgw's signing reaches it", storeless.Spec,
		func(ctx SpecContext, build func(context.Context) *http.Request, want error) {
			users := &opfakes.FakeUserStore{}
			users.GetUserByAccessKeyReturns(nil, op.ErrNoSuchUser)
			_, err := auth.New(cfg, users, nil).Authenticate(ctx, build(ctx), 0)
			Expect(err).To(MatchError(want))
			Expect(users.GetUserByAccessKeyCallCount()).To(BeZero())
		},
		Entry("after a SigV4 date's skew", func(ctx context.Context) *http.Request {
			return signWith(ctx, newRequest(ctx, http.MethodOptions, "/plain/k", noMethod()), "AKNOBODY", wrongSecret, fixedNow().Add(-time.Hour))
		}, op.ErrRequestTimeTooSkewed),
		Entry("after an unsigned x-amz- header", func(ctx context.Context) *http.Request {
			req := signWith(ctx, newRequest(ctx, http.MethodOptions, "/plain/k", noMethod()), "AKNOBODY", wrongSecret, fixedNow())
			req.Header.Set("X-Amz-Meta-Late", "1")
			return req
		}, op.ErrAccessDenied),
		Entry("after a presigned SigV4 URL's expiry", func(ctx context.Context) *http.Request {
			return newRequest(ctx, http.MethodOptions, "/plain/k?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKNOBODY%2F20150830%2Fus-east-1%2Fs3%2Faws4_request"+
				"&X-Amz-Date=20150830T100000Z&X-Amz-Expires=1&X-Amz-SignedHeaders=host&X-Amz-Signature=00", noMethod())
		}, op.ErrAccessDenied),
		Entry("before an empty payload's checksum mismatch", func(ctx context.Context) *http.Request {
			return signWith(ctx, withPayloadHash(newRequest(ctx, http.MethodOptions, "/plain/k", noMethod()), helloSHA256), "AKNOBODY", wrongSecret, fixedNow())
		}, op.ErrInvalidArgument),
		Entry("before the refusal of a signed payload the route does not take", func(ctx context.Context) *http.Request {
			req := withPayloadHash(newBodyRequest(ctx, http.MethodOptions, "http://s3.example.com/plain/k", "hello"), helloSHA256)
			req.Header.Set("Origin", "https://example.org")
			return signWith(ctx, req, "AKNOBODY", wrongSecret, fixedNow())
		}, op.ErrInvalidArgument),
		Entry("after a SigV2 Content-MD5 that is not base64", func(ctx context.Context) *http.Request {
			hdr := noMethod()
			hdr.Set("Content-Md5", "!!")
			return v2Header.build(ctx, http.MethodOptions, "/plain/k", hdr, "AKNOBODY", wrongSecret)
		}, op.ErrAccessDenied),
		Entry("after a SigV2 request without a date", func(ctx context.Context) *http.Request {
			req := v2Header.build(ctx, http.MethodOptions, "/plain/k", noMethod(), "AKNOBODY", wrongSecret)
			req.Header.Del("Date")
			return req
		}, op.ErrAccessDenied),
		Entry("before a SigV2 date's skew", func(ctx context.Context) *http.Request {
			req := v2Header.build(ctx, http.MethodOptions, "/plain/k", noMethod(), "AKNOBODY", wrongSecret)
			req.Header.Set("Date", "Sun, 30 Aug 2015 10:36:00 GMT")
			return req
		}, op.ErrInvalidArgument),
		Entry("after a presigned SigV2 URL's expiry", func(ctx context.Context) *http.Request {
			return newRequest(ctx, http.MethodOptions, "/plain/k?AWSAccessKeyId=AKNOBODY&Expires=1&Signature=x", noMethod())
		}, op.ErrAccessDenied),
		Entry("after a presigned SigV2 URL's empty session token", func(ctx context.Context) *http.Request {
			return newRequest(ctx, http.MethodOptions, "/plain/k?AWSAccessKeyId=AKNOBODY&Expires="+v2Expires+"&Signature=x&x-amz-security-token=", noMethod())
		}, op.ErrAccessDenied),
	)

	It("still refuses a skewed SigV2 preflight that names its method", storeless.Spec, func(ctx SpecContext) {
		req := v2Header.build(ctx, http.MethodOptions, "/plain/k", preflightHeaders(http.MethodGet), accessKeyOf("alice"), wrongSecret)
		req.Header.Set("Date", "Sun, 30 Aug 2015 10:36:00 GMT")
		_, err := v.Authenticate(ctx, req, 0)
		Expect(err).To(MatchError(op.ErrRequestTimeTooSkewed))
	})

	It("still refuses a signed payload the preflight does not take, after the method", storeless.Spec, func(ctx SpecContext) {
		req := withPayloadHash(newBodyRequest(ctx, http.MethodOptions, "http://s3.example.com/plain/k", "hello"), helloSHA256)
		req.Header.Set("Access-Control-Request-Method", http.MethodPut)
		_, err := v.Authenticate(ctx, signWith(ctx, req, accessKeyOf("alice"), wrongSecret, fixedNow()), 0)
		Expect(err).To(MatchError(op.ErrNotImplemented))
	})
})
