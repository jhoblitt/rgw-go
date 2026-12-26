//go:build integration

package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// replayedV4 is presigned, a SigV4 presigned request for its host alone, with
// its signature moved to an Authorization header by one who holds the URL and
// no secret. A Date header stands in for x-amz-date, which the signature does
// not name.
func replayedV4(ctx context.Context, presigned *http.Request) *http.Request {
	GinkgoHelper()
	q := presigned.URL.Query()
	Expect(q.Get("X-Amz-SignedHeaders")).To(Equal("host"))
	target, _, found := strings.Cut(presigned.URL.String(), "&X-Amz-Signature=")
	Expect(found).To(BeTrue())
	if !strings.HasPrefix(target, "http") {
		target = "http://" + presigned.Host + target
	}
	req := httptest.NewRequestWithContext(ctx, presigned.Method, target, nil)
	req.Header.Set("Date", q.Get("X-Amz-Date"))
	req.Header.Set("Authorization", "AWS4-HMAC-SHA256 Credential="+q.Get("X-Amz-Credential")+", SignedHeaders=host, Signature="+q.Get("X-Amz-Signature"))
	return req
}

var _ = Describe("rgw_s3_auth_disable_signature_url", cephtest.CheckCluster, func() {
	const denied = "Presigned URLs are disabled by admin"
	type answer struct {
		code int
		body string
	}
	// handlers are the S3 and the admin API of one site, with the option on
	// and off.
	handlers := func(ctx context.Context) (s3API, adminAPI map[bool]http.Handler) {
		GinkgoHelper()
		store := cephsite.New(ctx, cephsite.Config{Now: fixedNow})
		alice := store.AddUser(user("alice", func(u *meta.UserInfo) { u.Caps = meta.Caps{"users": 3} }))
		rec := store.AddBucket("plain", meta.UserOwner(alice.Info.UserID), nil)
		store.AddObject(rec, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
		env := store.Env()
		env.Authz, env.Metrics = op.OwnerOnly{}, op.NopMetrics{}
		s3API, adminAPI = map[bool]http.Handler{}, map[bool]http.Handler{}
		for _, on := range []bool{true, false} {
			cfg := auth.DefaultConfig()
			cfg.Now, cfg.DisablePresignedURLs = fixedNow, on
			v := auth.New(cfg, store, store)
			s3API[on] = s3.NewHandler(env, v, s3.Config{})
			adminAPI[on] = admin.NewHandler(env, v, admin.Config{Prefix: "admin"})
		}
		return s3API, adminAPI
	}
	ask := func(h http.Handler, req *http.Request) answer {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return answer{rec.Code, rec.Body.String()}
	}

	It("refuses both versions' presigned URLs and serves both versions' header-signed requests", func(ctx SpecContext) {
		s3API, adminAPI := handlers(ctx)
		for _, f := range signedRoutes {
			get := func() *http.Request {
				return f.build(ctx, http.MethodGet, "/plain/k", nil, accessKeyOf("alice"), secretOf("alice"))
			}
			getUser := func() *http.Request {
				return f.build(ctx, http.MethodGet, "/admin/user", nil, accessKeyOf("alice"), secretOf("alice"))
			}
			Expect(ask(s3API[false], get())).To(Equal(answer{http.StatusOK, "data"}), "%s, the option off", f.name)
			// The op refuses a request that names no user; authentication did not.
			open := ask(adminAPI[false], getUser())
			Expect(open.body).NotTo(ContainSubstring("AccessDenied"), "%s, the option off", f.name)

			on, onAdmin := ask(s3API[true], get()), ask(adminAPI[true], getUser())
			if strings.HasSuffix(f.name, "header") {
				Expect(on).To(Equal(answer{http.StatusOK, "data"}), f.name)
				Expect(onAdmin.code).To(Equal(open.code), "%s, the admin API: %s", f.name, onAdmin.body)
				continue
			}
			Expect(on.code).To(Equal(http.StatusForbidden), "%s: %s", f.name, on.body)
			Expect(on.body).To(ContainSubstring("<Code>AccessDenied</Code><Message>"+denied+"</Message>"), f.name)
			Expect(onAdmin.code).To(Equal(http.StatusForbidden), "%s, the admin API: %s", f.name, onAdmin.body)
			Expect(onAdmin.body).To(ContainSubstring(`"Code":"AccessDenied"`), f.name)
		}
	})

	It("refuses a SigV4 presigned URL whose signature is sent in an Authorization header", func(ctx SpecContext) {
		s3API, adminAPI := handlers(ctx)
		replayed := func(target string) *http.Request {
			return replayedV4(ctx, v4Query.build(ctx, http.MethodGet, target, nil, accessKeyOf("alice"), secretOf("alice")))
		}
		off := ask(s3API[false], replayed("/plain/k"))
		Expect(off.code).To(Equal(http.StatusBadRequest), "the option off")
		Expect(off.body).To(ContainSubstring("Only one auth mechanism allowed"), "the option off")
		on := ask(s3API[true], replayed("/plain/k"))
		Expect(on.code).To(Equal(http.StatusForbidden))
		Expect(on.body).To(ContainSubstring(denied))

		offAdmin := ask(adminAPI[false], replayed("/admin/user"))
		Expect(offAdmin.code).To(Equal(http.StatusBadRequest), offAdmin.body)
		onAdmin := ask(adminAPI[true], replayed("/admin/user"))
		Expect(onAdmin.code).To(Equal(http.StatusForbidden), onAdmin.body)

		// Each of the ways to hide the parameter leaves the signature, over
		// the canonical query, or the name as the route's choice reads it.
		for name, change := range map[string]func(query string) string{
			"left out":            func(q string) string { return strings.Replace(q, "X-Amz-Algorithm=AWS4-HMAC-SHA256&", "", 1) },
			"in another case":     func(q string) string { return strings.Replace(q, "X-Amz-Algorithm", "X-AMZ-ALGORITHM", 1) },
			"in lower case":       func(q string) string { return strings.Replace(q, "X-Amz-Algorithm", "x-amz-algorithm", 1) },
			"percent-encoded":     func(q string) string { return strings.Replace(q, "X-Amz-Algorithm", "%58-Amz-Algorithm", 1) },
			"its '-' encoded":     func(q string) string { return strings.Replace(q, "X-Amz-Algorithm", "X%2dAmz%2DAlgorithm", 1) },
			"its '=' encoded":     func(q string) string { return strings.Replace(q, "X-Amz-Algorithm=", "X-Amz-Algorithm%3D", 1) },
			"twice":               func(q string) string { return q + "&X-Amz-Algorithm=AWS4-HMAC-SHA256" },
			"after a second '&'":  func(q string) string { return "&" + q },
			"behind a space":      func(q string) string { return strings.Replace(q, "X-Amz-Algorithm", "+X-Amz-Algorithm", 1) },
			"behind a '?' of its": func(q string) string { return "?" + q },
		} {
			req := replayed("/plain/k")
			req.URL.RawQuery = change(req.URL.RawQuery)
			req.RequestURI = req.URL.RequestURI()
			for option, h := range s3API {
				Expect(ask(h, req).code).To(BeNumerically(">=", 400), "%s, the option %t: %s", name, option, req.URL.RawQuery)
			}
		}
	})

	It("still checks the signature of a header-signed request", func(ctx SpecContext) {
		s3API, adminAPI := handlers(ctx)
		for _, f := range []signedRoute{v4Header, v2Header} {
			forged := f.build(ctx, http.MethodGet, "/plain/k", nil, accessKeyOf("alice"), wrongSecret)
			Expect(ask(s3API[true], forged).body).To(ContainSubstring("<Code>SignatureDoesNotMatch</Code>"), f.name)
			forged = f.build(ctx, http.MethodGet, "/admin/user", nil, accessKeyOf("alice"), wrongSecret)
			Expect(ask(adminAPI[true], forged).body).To(ContainSubstring("SignatureDoesNotMatch"), f.name)
			moved := f.build(ctx, http.MethodGet, "/plain/other", nil, accessKeyOf("alice"), secretOf("alice"))
			moved.URL.Path, moved.RequestURI = "/plain/k", "/plain/k"
			Expect(ask(s3API[true], moved).body).To(ContainSubstring("<Code>SignatureDoesNotMatch</Code>"), f.name)
		}
	})

	It("refuses a SigV2 presigned URL whose signature is sent in an Authorization header, as the option off does", func(ctx SpecContext) {
		s3API, _ := handlers(ctx)
		presigned := v2Query.build(ctx, http.MethodGet, "/plain/k", nil, accessKeyOf("alice"), secretOf("alice"))
		q := presigned.URL.Query()
		for _, date := range []string{q.Get("Expires"), time.Unix(1441000000, 0).UTC().Format(http.TimeFormat), v2Date} {
			req := newGet(ctx, "http://s3.example.com/plain/k?Expires="+url.QueryEscape(q.Get("Expires")))
			req.Header.Set("Date", date)
			req.Header.Set("Authorization", "AWS "+q.Get("AWSAccessKeyId")+":"+q.Get("Signature"))
			for on, h := range s3API {
				Expect(ask(h, req).code).To(Equal(http.StatusForbidden), "Date %q, the option %t", date, on)
			}
		}
	})
})
