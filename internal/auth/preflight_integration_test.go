//go:build integration

package auth_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("Verifier on a signed CORS preflight", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		cfg   auth.Config
		v     *auth.Verifier
	)

	BeforeEach(func(ctx SpecContext) {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
		store = newUncachedStore(ctx)
		store.AddUser(user("alice", nil))
		v = auth.New(cfg, store, store)
	})

	It("takes no rgwx-uid on a system user's preflight", func(ctx SpecContext) {
		store.AddUser(user("carol", func(u *meta.UserInfo) { u.System = 1 }))
		store.AddUser(user("t1$bob", nil))
		store.AddAccount(meta.AccountInfo{ID: "RGW00000000000000001", Tenant: "acct-tenant", Name: "acme"})
		for _, f := range signedRoutes {
			for _, uid := range []string{"t1%24bob", "RGW00000000000000001"} {
				asked := lookups(store)
				req := f.build(ctx, http.MethodOptions, "/plain/k?rgwx-uid="+uid, preflightHeaders(http.MethodGet), accessKeyOf("carol"), wrongSecret)
				res, err := v.Authenticate(ctx, req, 0)
				Expect(err).NotTo(HaveOccurred(), "%s rgwx-uid=%s", f.name, uid)
				Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{ID: "carol"})), "%s rgwx-uid=%s", f.name, uid)
				Expect(res.Identity.Tenant).To(BeEmpty(), "%s rgwx-uid=%s", f.name, uid)
				Expect(objects(asked)).To(Equal([]string{"AKCAROL", "carol"}), "%s rgwx-uid=%s: nobody else is looked up", f.name, uid)
			}
		}
	})

	// A forged request of any other method gets the same refusal, so the
	// preflight tells its sender nothing a forged GET does not.
	DescribeTable("refuses a preflight whose key does not resolve to an active key in its user's record, as a forged request of any method",
		func(ctx SpecContext, change func(*meta.UserInfo), want error) {
			editUser(store, "alice", change)
			for _, f := range signedRoutes {
				for _, m := range []string{http.MethodOptions, http.MethodGet} {
					req := f.build(ctx, m, "/plain/k", preflightHeaders(http.MethodGet), accessKeyOf("alice"), wrongSecret)
					_, err := v.Authenticate(ctx, req, 0)
					Expect(err).To(MatchError(want), "%s %s", f.name, m)
				}
			}
		},
		Entry("a key the index knows but the user's record lost",
			func(u *meta.UserInfo) { u.AccessKeys = nil }, op.ErrAccessDenied),
		Entry("an inactive key the index still names the user of",
			func(u *meta.UserInfo) {
				k := u.AccessKeys[accessKeyOf("alice")]
				k.Active = false
				u.AccessKeys[accessKeyOf("alice")] = k
			}, op.ErrInvalidAccessKeyID),
		Entry("an account user whose account does not load",
			func(u *meta.UserInfo) { u.AccountID = "RGW00000000000000001" }, op.ErrAccessDenied),
	)

	It("grants a preflight for each CORS method whatever its signature, on every signed route", func(ctx SpecContext) {
		for _, f := range signedRoutes {
			for _, m := range []string{http.MethodGet, http.MethodPost, http.MethodPut, http.MethodDelete, http.MethodHead} {
				req := f.build(ctx, http.MethodOptions, "/plain/k", preflightHeaders(m), accessKeyOf("alice"), wrongSecret)
				res, err := v.Authenticate(ctx, req, 0)
				Expect(err).NotTo(HaveOccurred(), "%s asking for %s", f.name, m)
				Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")), "%s asking for %s", f.name, m)
				Expect(res.Identity.User.UserID).To(Equal(meta.UserID{ID: "alice"}), "%s asking for %s", f.name, m)
				Expect(res.Identity.Unverified).To(BeTrue(), "%s asking for %s: granted on the key's id alone", f.name, m)
			}
		}
	})

	It("marks no identity unverified whose signature it compared", func(ctx SpecContext) {
		for _, f := range signedRoutes {
			for _, m := range []string{http.MethodGet, http.MethodHead, http.MethodPut, http.MethodDelete} {
				res, err := v.Authenticate(ctx, f.build(ctx, m, "/plain/k", preflightHeaders(http.MethodGet), accessKeyOf("alice"), secretOf("alice")), anyPayload)
				Expect(err).NotTo(HaveOccurred(), "%s %s", f.name, m)
				Expect(res.Identity.Unverified).To(BeFalse(), "%s %s", f.name, m)
			}
		}
		req := newRequest(ctx, http.MethodOptions, "/plain/k", preflightHeaders(http.MethodGet))
		res, err := v.Authenticate(ctx, req, 0)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Anonymous).To(BeTrue())
		Expect(res.Identity.Unverified).To(BeFalse(), "an anonymous preflight claims no key")
	})

	It("takes the last value of a repeated Access-Control-Request-Method", func(ctx SpecContext) {
		hdr := http.Header{"Origin": {"https://example.org"}, "Access-Control-Request-Method": {http.MethodPatch, http.MethodPut}}
		for _, f := range signedRoutes {
			res, err := v.Authenticate(ctx, f.build(ctx, http.MethodOptions, "/plain/k", hdr, accessKeyOf("alice"), wrongSecret), 0)
			Expect(err).NotTo(HaveOccurred(), f.name)
			Expect(res.Identity.AccessKey).To(Equal(accessKeyOf("alice")), f.name)
		}
	})

	// A forged GET tells an unknown key from a known one too, by
	// InvalidAccessKeyId against SignatureDoesNotMatch.
	It("answers a preflight with an unknown key 403 InvalidAccessKeyId, as a forged GET", func(ctx SpecContext) {
		for _, f := range signedRoutes {
			for _, m := range []string{http.MethodOptions, http.MethodGet} {
				req := f.build(ctx, m, "/plain/k", preflightHeaders(http.MethodGet), "AKNOBODY", wrongSecret)
				_, err := v.Authenticate(ctx, req, 0)
				Expect(err).To(MatchError(op.ErrInvalidAccessKeyID), "%s %s", f.name, m)
			}
		}
	})

	// Every method but OPTIONS has its signature compared, whatever the
	// request says of preflights or of another method.
	DescribeTable("refuses a request that is not an OPTIONS request with a wrong signature",
		func(ctx SpecContext, method, target string, hdr http.Header) {
			for _, f := range signedRoutes {
				req := f.build(ctx, method, target, hdr, accessKeyOf("alice"), wrongSecret)
				_, err := v.Authenticate(ctx, req, 0)
				Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), f.name)
			}
		},
		Entry("a GET with a preflight's headers", http.MethodGet, "/plain/k", preflightHeaders(http.MethodGet)),
		Entry("a HEAD with a preflight's headers", http.MethodHead, "/plain/k", preflightHeaders(http.MethodHead)),
		Entry("a PUT with a preflight's headers", http.MethodPut, "/plain/k", preflightHeaders(http.MethodPut)),
		Entry("a POST with a preflight's headers", http.MethodPost, "/plain?delete", preflightHeaders(http.MethodPost)),
		Entry("a DELETE with a preflight's headers", http.MethodDelete, "/plain/k", preflightHeaders(http.MethodDelete)),
		Entry("the method token options in lower case, which is not OPTIONS", "options", "/plain/k", preflightHeaders(http.MethodGet)),
		Entry("a PUT whose X-HTTP-Method-Override says OPTIONS", http.MethodPut, "/plain/k",
			http.Header{"X-Http-Method-Override": {http.MethodOptions}, "Access-Control-Request-Method": {http.MethodPut}}),
		Entry("a DELETE whose X-HTTP-Method and X-Method-Override say OPTIONS", http.MethodDelete, "/plain/k",
			http.Header{"X-Http-Method": {http.MethodOptions}, "X-Method-Override": {http.MethodOptions}}),
		Entry("a GET whose query asks for OPTIONS", http.MethodGet, "/plain/k?X-HTTP-Method-Override=OPTIONS&_method=OPTIONS&method=OPTIONS",
			preflightHeaders(http.MethodGet)),
		Entry("a PUT on the CORS sub-resource", http.MethodPut, "/plain?cors", preflightHeaders(http.MethodPut)),
	)
})

var _ = Describe("Signed OPTIONS requests through the s3 and admin handlers", cephtest.CheckCluster, func() {
	newHandler := func(ctx context.Context) (*s3.Handler, *cephsite.Store) {
		GinkgoHelper()
		store := cephsite.New(ctx, cephsite.Config{Now: fixedNow})
		store.AddUser(user("alice", nil))
		store.AddUser(user("sue", func(u *meta.UserInfo) { u.Suspended = 1 }))
		store.AddUser(user("carol", func(u *meta.UserInfo) { u.System = 1 }))
		store.AddUser(user("dave", func(u *meta.UserInfo) { u.Admin = 1 }))
		store.AddUser(user("t1$bob", nil))
		store.AddUser(user("frank", func(u *meta.UserInfo) { u.AccountID = "RGW00000000000000001" }))
		store.AddAccount(meta.AccountInfo{ID: "RGW00000000000000001", Tenant: "acct-tenant", Name: "acme"})
		s3cfg := s3.Config{DNSNames: []string{"s3.example.com"}}
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		cfg.HostNames = s3cfg.HostNames()
		env := &op.Env{Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store, Stats: store, Usage: store, Metadata: store, Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}, Now: fixedNow}
		return s3.NewHandler(env, auth.New(cfg, store, store), s3cfg), store
	}
	serve := func(h http.Handler, req *http.Request) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}
	// onHost is req sent to host, as a virtual-hosted request names its
	// bucket.
	onHost := func(req *http.Request, host string) *http.Request {
		req.Host = host
		return req
	}
	// answer is a response less its request id, which every request draws
	// anew.
	type answer struct {
		code   int
		body   string
		header http.Header
	}
	answerTo := func(h http.Handler, req *http.Request) answer {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		hdr := rec.Header().Clone()
		delete(hdr, "x-amz-request-id")
		return answer{rec.Code, requestIDElement.ReplaceAllString(rec.Body.String(), ""), hdr}
	}

	// A forged preflight proves only that its sender knows the key's id, so
	// nothing of the key's user may reach its answer: a forged request of any
	// other method, which radosgw and rgw-go answer SignatureDoesNotMatch
	// whoever the key's user is, tells its sender no more.
	DescribeTable("answers a forged preflight alike for every key that resolves",
		func(ctx SpecContext) {
			h, _ := newHandler(ctx)
			callers := []struct{ name, key, query string }{
				{"a suspended user", accessKeyOf("sue"), ""},
				{"a system user", accessKeyOf("carol"), ""},
				{"a system user naming a user that does not load", accessKeyOf("carol"), "rgwx-uid=nobody"},
				{"a system user naming an account that does not load", accessKeyOf("carol"), "rgwx-uid=RGW99999999999999999"},
				{"a system user naming another tenant's user", accessKeyOf("carol"), "rgwx-uid=t1%24bob"},
				{"an admin", accessKeyOf("dave"), ""},
				{"a tenanted user", accessKeyOf("t1$bob"), ""},
				{"an account user", accessKeyOf("frank"), ""},
			}
			for _, target := range []string{"/plain/k", "/t2:plain/k", "/plain"} {
				for _, f := range signedRoutes {
					for _, c := range callers {
						at := target
						if c.query != "" {
							at = withQuery(target, c.query)
						}
						want := answerTo(h, f.build(ctx, http.MethodOptions, at, preflightHeaders(http.MethodGet), accessKeyOf("alice"), wrongSecret))
						Expect(want.code).To(Equal(http.StatusNotFound), "%s %s, the preflight's NoSuchBucket: %s", f.name, at, want.body)
						got := answerTo(h, f.build(ctx, http.MethodOptions, at, preflightHeaders(http.MethodGet), c.key, wrongSecret))
						Expect(got).To(Equal(want), "%s %s, %s", f.name, at, c.name)

						code, body := serve(h, f.build(ctx, http.MethodGet, at, nil, c.key, wrongSecret))
						Expect(code).To(Equal(http.StatusForbidden), "%s GET %s, %s: %s", f.name, at, c.name, body)
						Expect(body).To(ContainSubstring("<Code>SignatureDoesNotMatch</Code>"), "%s GET %s, %s", f.name, at, c.name)
					}
				}
			}
		},
		Entry("on Squid", cephtest.On(denc.Squid)),
		Entry("on Tentacle", cephtest.On(denc.Tentacle)),
	)

	// A bucket token that ends at its colon names no bucket, so radosgw files
	// the request under its identity's owner; a forged preflight's is
	// accounted as an anonymous request's instead, as is everything else of
	// it, while a forged GET files nothing at all.
	usageCase := func(ctx SpecContext, target, id string) {
		key, owner := accessKeyOf(id), meta.UserOwner(meta.ParseUserID(id))
		if id == "frank" {
			owner = meta.AccountOwner("RGW00000000000000001")
		}
		h, anonStore := newHandler(ctx)
		code, body := serve(h, newRequest(ctx, http.MethodOptions, target, preflightHeaders(http.MethodGet)))
		Expect(code).To(Equal(http.StatusBadRequest), "anonymous: %s", body)
		want := anonStore.Usage()
		Expect(want).To(HaveLen(1), "anonymous")
		Expect(want[0].Owner).To(Equal(meta.UserOwner(meta.UserID{ID: op.AnonymousUserID})), "anonymous")
		for _, f := range signedRoutes {
			h, store := newHandler(ctx)
			serve(h, f.build(ctx, http.MethodGet, target, nil, key, wrongSecret))
			Expect(store.Usage()).To(BeEmpty(), "%s, a forged GET", f.name)

			code, body = serve(h, f.build(ctx, http.MethodOptions, target, preflightHeaders(http.MethodGet), key, wrongSecret))
			Expect(code).To(Equal(http.StatusBadRequest), "%s: %s", f.name, body)
			Expect(body).To(ContainSubstring("<Code>InvalidBucketName</Code>"), f.name)
			got := store.Usage()
			Expect(got).To(Equal(want), "%s", f.name)
			for _, e := range got {
				Expect(e.Owner).NotTo(Equal(owner), "%s files nothing under the key's owner", f.name)
				Expect(e.Payer).NotTo(Equal(owner), "%s charges nothing to the key's owner", f.name)
			}
		}
	}
	usageEntries := func() []TableEntry {
		var entries []TableEntry
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			for _, target := range []string{"/t:", "/t:/k"} {
				for _, id := range []string{"alice", "t1$bob", "frank", "sue"} {
					entries = append(entries, Entry(fmt.Sprintf("%s, OPTIONS %s as %s", rel, target, id), cephtest.On(rel), target, id))
				}
			}
		}
		return entries
	}
	DescribeTable("accounts a forged preflight's usage as an anonymous request's, never under its key's user", usageCase, usageEntries())

	// SigV2 takes Tentacle's method rule on Squid too.
	DescribeTable("answers a signed preflight as radosgw authenticates it, its op answering a bucket that does not exist",
		func(ctx SpecContext) {
			h, _ := newHandler(ctx)
			for _, f := range signedRoutes {
				code, body := serve(h, f.build(ctx, http.MethodOptions, "/plain/k", preflightHeaders(http.MethodGet), accessKeyOf("alice"), wrongSecret))
				Expect(code).To(Equal(http.StatusNotFound), "%s, a wrong signature: %s", f.name, body)
				Expect(body).To(ContainSubstring("<Code>NoSuchBucket</Code>"), f.name)

				code, body = serve(h, f.build(ctx, http.MethodOptions, "/plain/k", noMethod(), accessKeyOf("alice"), secretOf("alice")))
				Expect(code).To(Equal(http.StatusBadRequest), "%s, no method: %s", f.name, body)
				Expect(body).To(ContainSubstring("<Code>InvalidArgument</Code>"), f.name)

				code, body = serve(h, f.build(ctx, http.MethodOptions, "/plain/k", preflightHeaders(http.MethodGet), "AKNOBODY", wrongSecret))
				Expect(code).To(Equal(http.StatusForbidden), "%s, an unknown key: %s", f.name, body)
				Expect(body).To(ContainSubstring("<Code>InvalidAccessKeyId</Code>"), f.name)
			}
		},
		Entry("on Squid", cephtest.On(denc.Squid)),
		Entry("on Tentacle", cephtest.On(denc.Tentacle)),
	)

	// targets are the ways to name a bucket or an object, each with the
	// sub-resources a request can add.
	targets := func() []TableEntry {
		bucket := []string{
			"acl", "cors", "delete", "encryption", "lifecycle", "location", "logging", "mdsearch", "notification",
			"object-lock", "policy", "policyStatus", "publicAccessBlock", "replication", "requestPayment", "tagging",
			"uploads", "versioning", "versions", "website", "list-type=2", "usage",
		}
		object := []string{
			"acl", "attributes", "layout", "legal-hold", "restore", "retention", "select-type=2", "tagging",
			"uploadId=u", "uploads", "partNumber=1&uploadId=u", "versionId=v", "torrent", "append&position=0",
		}
		var entries []TableEntry
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			entries = append(entries,
				Entry(fmt.Sprintf("on %s, a bucket by path", rel), cephtest.On(rel), "s3.example.com", "/plain", bucket),
				Entry(fmt.Sprintf("on %s, a bucket by host", rel), cephtest.On(rel), "plain.s3.example.com", "/", bucket),
				Entry(fmt.Sprintf("on %s, an object by path", rel), cephtest.On(rel), "s3.example.com", "/plain/k", object),
				Entry(fmt.Sprintf("on %s, an object by host", rel), cephtest.On(rel), "plain.s3.example.com", "/k", object))
		}
		return entries
	}
	DescribeTable("runs the preflight and no other op for every OPTIONS request it authenticates",
		func(ctx SpecContext, host, path string, subresources []string) {
			h, _ := newHandler(ctx)
			var ran []string
			h.Register("options_cors", func(_ context.Context, w http.ResponseWriter, r *op.Request) error {
				ran = append(ran, r.Identity.AccessKey)
				w.WriteHeader(http.StatusNoContent)
				return nil
			})
			at := []string{path}
			for _, sub := range subresources {
				at = append(at, path+"?"+sub)
			}
			overrides := []http.Header{
				preflightHeaders(http.MethodGet),
				{"Access-Control-Request-Method": {http.MethodPut}, "X-Http-Method-Override": {http.MethodPut}, "X-Amz-Copy-Source": {"plain/src"}},
			}
			for _, path := range at {
				for _, hdr := range overrides {
					for _, f := range signedRoutes {
						ran = nil
						code, body := serve(h, onHost(f.build(ctx, http.MethodOptions, path, hdr, accessKeyOf("alice"), wrongSecret), host))
						Expect(code).To(Equal(http.StatusNoContent), "%s %s%s %v: %s", f.name, host, path, hdr, body)
						Expect(ran).To(Equal([]string{accessKeyOf("alice")}), "%s %s%s %v", f.name, host, path, hdr)
					}
				}
			}
		},
		targets(),
	)

	// Dispatch refuses these before authentication, so an unknown key is not
	// even looked up.
	DescribeTable("refuses an OPTIONS request no preflight serves before it authenticates",
		func(ctx SpecContext) {
			h, _ := newHandler(ctx)
			for _, t := range []struct{ host, path string }{
				{"s3.example.com", "/"},
				{"s3.example.com", "/?usage"},
				{"s3.example.com", "/plain?uploadId=u"},
				{"s3.example.com", "/plain?partNumber=1"},
				{"s3.example.com", "/plain?versionId=v"},
				{"s3.example.com", "/plain?append"},
				{"s3.example.com", "/plain?torrent"},
				{"plain.s3.example.com", "/?uploadId=u"},
				{"plain.s3.example.com", "/?versionId=v"},
			} {
				for _, f := range signedRoutes {
					code, body := serve(h, onHost(f.build(ctx, http.MethodOptions, t.path, preflightHeaders(http.MethodGet), "AKNOBODY", wrongSecret), t.host))
					Expect(code).To(Equal(http.StatusMethodNotAllowed), "%s %s%s: %s", f.name, t.host, t.path, body)
				}
			}
		},
		Entry("on Squid", cephtest.On(denc.Squid)),
		Entry("on Tentacle", cephtest.On(denc.Tentacle)),
	)

	DescribeTable("refuses an OPTIONS request to the admin API before it authenticates",
		func(ctx SpecContext) {
			store := cephsite.New(ctx, cephsite.Config{Now: fixedNow})
			store.AddUser(user("alice", func(u *meta.UserInfo) { u.Caps = meta.Caps{"users": 3, "buckets": 3, "metadata": 3, "usage": 3} }))
			cfg := auth.DefaultConfig()
			cfg.Now = fixedNow
			env := &op.Env{Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store, Stats: store, Usage: store, Metadata: store, Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
			h := admin.NewHandler(env, auth.New(cfg, store, store), admin.Config{Prefix: "admin"})
			for _, target := range []string{
				"/admin/info", "/admin/config?type=zone", "/admin/user?uid=alice", "/admin/user?key", "/admin/bucket", "/admin/bucket?policy",
				"/admin/metadata/user", "/admin/usage", "/admin/account", "/admin/ratelimit", "/admin/realm", "/admin/realm/period",
			} {
				for _, key := range []string{"AKNOBODY", accessKeyOf("alice")} {
					for _, f := range signedRoutes {
						code, body := serve(h, f.build(ctx, http.MethodOptions, target, preflightHeaders(http.MethodGet), key, wrongSecret))
						Expect(code).To(Equal(http.StatusMethodNotAllowed), "%s %s as %s: %s", f.name, target, key, body)
					}
				}
			}
		},
		Entry("on Squid", cephtest.On(denc.Squid)),
		Entry("on Tentacle", cephtest.On(denc.Tentacle)),
	)
})
