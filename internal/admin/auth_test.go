//go:build integration

package admin_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// These run the admin handler behind auth's verifier, the one serve hands
// it, so the identity's Admin and System flags come from auth's mapping,
// not from a fake's.
var _ = Describe("admin handler behind the auth verifier", cephtest.CheckCluster, func() {
	var (
		h   *admin.Handler
		now time.Time
	)

	BeforeEach(func(ctx SpecContext) {
		now = time.Date(2026, 10, 5, 12, 0, 0, 0, time.UTC)
		store := cephsite.New(ctx, cephsite.Config{})
		for _, u := range []struct {
			id            string
			admin, system uint8
		}{{"sys", 0, 1}, {"adm", 1, 0}, {"plain", 0, 0}} {
			info := meta.NewUserInfo()
			info.UserID = meta.UserID{ID: u.id}
			info.Admin, info.System = u.admin, u.system
			info.AccessKeys = map[string]meta.AccessKey{"AK" + u.id: {ID: "AK" + u.id, Secret: "SK" + u.id, Active: true}}
			store.AddUser(info)
		}
		cfg := auth.DefaultConfig()
		cfg.Now = func() time.Time { return now }
		env := &op.Env{Zone: store, Users: store, Usage: store, Metrics: op.NopMetrics{}, ClusterID: fsid, HostID: hostID}
		h = admin.NewHandler(env, auth.New(cfg, store, store), admin.Config{Prefix: "admin"})
	})

	get := func(ctx SpecContext, user string) *httptest.ResponseRecorder {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/admin/info", nil)
		if user != "" {
			req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
			creds := aws.Credentials{AccessKeyID: "AK" + user, SecretAccessKey: "SK" + user}
			Expect(v4.NewSigner().SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", now)).To(Succeed())
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	It("lets a system user without the info cap through, as is_admin_of takes admin or system", func(ctx SpecContext) {
		rec := get(ctx, "sys")
		Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
		Expect(rec.Body.String()).To(ContainSubstring(fsid))
	})
	It("lets an admin user without the info cap through", func(ctx SpecContext) {
		Expect(get(ctx, "adm").Code).To(Equal(http.StatusOK))
	})
	It("refuses a signed user who is neither, and an anonymous request", func(ctx SpecContext) {
		rec := get(ctx, "plain")
		Expect(rec.Code).To(Equal(http.StatusForbidden))
		Expect(rec.Body.String()).To(HavePrefix(`{"Code":"AccessDenied",`))
		Expect(get(ctx, "").Code).To(Equal(http.StatusForbidden))
	})

	// sendReordered signs the request with signQuery, then sends sendQuery
	// in its place. One signature covers both, because get_v4_canonical_qs
	// writes the query's pairs in a std::multimap's order, not the query's
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L604-L660 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L610-L666 at v20.2.4;
	// internal/auth/sigv4.go:294), which is why the op must not rest on the
	// order either.
	sendReordered := func(ctx SpecContext, user, path, signQuery, sendQuery string) *httptest.ResponseRecorder {
		GinkgoHelper()
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1"+path+"?"+signQuery, nil)
		req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
		if user != "" {
			creds := aws.Credentials{AccessKeyID: "AK" + user, SecretAccessKey: "SK" + user}
			Expect(v4.NewSigner().SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", now)).To(Succeed())
		}
		req.URL.RawQuery, req.RequestURI = sendQuery, path+"?"+sendQuery
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// The verifier is the one the S3 handler uses, so a signed x-amz- header
	// whose signature folds its white space is refused here too, before an op.
	It("refuses a signed header holding a run of white space, by header and presigned", func(ctx SpecContext) {
		ran := 0
		h.Register("get_info", func(_ context.Context, w http.ResponseWriter, _ *op.Request, _ admin.Request) error {
			ran++
			w.WriteHeader(http.StatusNoContent)
			return nil
		})
		creds := aws.Credentials{AccessKeyID: "AKsys", SecretAccessKey: "SKsys"}
		signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableHeaderHoisting = true })
		for _, presigned := range []bool{false, true} {
			for sent, want := range map[string]int{"a b": http.StatusNoContent, "a  b": http.StatusBadRequest, "a b ": http.StatusBadRequest} {
				req := httptest.NewRequestWithContext(ctx, http.MethodGet, "http://127.0.0.1/admin/info", nil)
				req.Header.Set("X-Amz-Expected-Bucket-Owner", "a b")
				if presigned {
					req.URL.RawQuery = "X-Amz-Expires=300"
					signed, _, err := signer.PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", now)
					Expect(err).NotTo(HaveOccurred())
					req = httptest.NewRequestWithContext(ctx, http.MethodGet, signed, nil)
				} else {
					req.Header.Set("X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD")
					Expect(signer.SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", now)).To(Succeed())
				}
				req.Header.Set("X-Amz-Expected-Bucket-Owner", sent)
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				Expect(rec.Code).To(Equal(want), "%q, presigned %t: %s", sent, presigned, rec.Body.String())
				if want == http.StatusBadRequest {
					Expect(rec.Body.String()).To(HavePrefix(`{"Code":"InvalidArgument",`))
				}
			}
		}
		Expect(ran).To(Equal(2))
	})

	It("runs one op for a request signed in one query order and sent in another", func(ctx SpecContext) {
		var ran []string
		for _, name := range admin.RouteNamesForTest {
			h.Register(name, func(_ context.Context, w http.ResponseWriter, _ *op.Request, _ admin.Request) error {
				ran = append(ran, name)
				w.WriteHeader(http.StatusNoContent)
				return nil
			})
		}
		// key selects nothing for a user GET and quota selects the quota
		// get, so radosgw serves get_user_info for one order of this query
		// and get_quota_info for the other.
		orders := []string{"key&quota&uid=sys", "quota&key&uid=sys", "uid=sys&quota&key"}
		for _, signQuery := range orders {
			for _, sendQuery := range orders {
				rec := sendReordered(ctx, "sys", "/admin/user", signQuery, sendQuery)
				Expect(rec.Code).To(Equal(http.StatusNoContent), "signed %q, sent %q: %s", signQuery, sendQuery, rec.Body.String())
			}
		}
		Expect(ran).To(HaveLen(len(orders) * len(orders)))
		Expect(ran).To(HaveEach("get_quota_info"))
		// Order is all that may change under one signature only while the
		// canonical query and ParseArgs read the query alike, as they do
		// here. The router refuses a query that can part them before it
		// reaches this handler (s3.AmbiguousQuery).
		rec := sendReordered(ctx, "sys", "/admin/user", "key&quota&uid=sys", "key&quota&uid=other")
		Expect(rec.Code).To(Equal(http.StatusForbidden), rec.Body.String())
		Expect(rec.Body.String()).To(HavePrefix(`{"Code":"SignatureDoesNotMatch",`),
			"the canonical query holds this query's names and values, so another uid does not verify")
	})
})
