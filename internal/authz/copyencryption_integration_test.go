//go:build integration

package authz_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the encryption a copy asks for", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			const (
				sse = "X-Amz-Server-Side-Encryption"
				key = "s3:x-amz-server-side-encryption"
			)
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
			)
			user := func(stmts ...string) op.Identity {
				return withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(stmts...))
			}
			BeforeEach(func(ctx SpecContext) {
				f = newSiteFixture(ctx, rel)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
				who = user(policyStmt("Allow", "Action", "*", "s3:*"))
			})
			// refused copies acctbkt's o to k, or puts k where source is empty,
			// and is whether the policies refuse it. One that asks for an
			// encryption is refused with 400 once they let it through, as rgw-go
			// has no key server, and none stores k.
			refused := func(ctx context.Context, source string, hdr ...string) bool {
				GinkgoHelper()
				body := "x"
				if source != "" {
					body = ""
					hdr = append(hdr, "X-Amz-Copy-Source", source)
				}
				rec := serveRec(ctx, h, http.MethodPut, "/acctbkt/k", body, hdr...)
				st, err := f.store.StatObject(ctx, f.record("", "acctbkt"), meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				if rec.Code == http.StatusOK {
					Expect(st.Exists).To(BeTrue())
					Expect(f.store.DeleteObject(ctx, f.record("", "acctbkt"), meta.ObjKey{Name: "k"}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
					return false
				}
				Expect(st.Exists).To(BeFalse())
				Expect(rec.Code).To(BeElementOf(400, 403), rec.Body.String())
				return rec.Code == http.StatusForbidden
			}
			type holds map[string]bool
			var (
				// asks are what a copy can ask for, by its headers.
				asks map[string][]string
				// conditions are each with the asks it holds for in a Deny and
				// in an Allow.
				conditions []struct {
					cond        string
					deny, allow holds
				}
			)
			BeforeEach(func() {
				asks = map[string][]string{
					"none":   nil,
					"AES256": {sse, "AES256"},
					"kms":    {sse, "aws:kms", sse + "-Aws-Kms-Key-Id", "id"},
				}
				// Squid's rules for a list of values and for Null's are those of
				// an upload's keys, by which a Deny that asks for the key's presence
				// refuses a copy without it.
				all, sent := holds{"none": true, "AES256": true, "kms": true}, holds{"AES256": true, "kms": true}
				noneDeny, noneAllow, presentDeny, presentAllow := holds{"none": true}, holds{}, sent, sent
				if rel == denc.Squid {
					noneDeny, noneAllow, presentDeny, presentAllow = all, sent, all, holds{}
				}
				conditions = []struct {
					cond        string
					deny, allow holds
				}{
					{`{"Null": {"` + key + `": "true"}}`, holds{"none": true}, holds{"none": true}},
					{`{"StringEquals": {"` + key + `": "AES256"}}`, holds{"AES256": true}, holds{"AES256": true}},
					{`{"StringNotEquals": {"` + key + `": "AES256"}}`, holds{"none": true, "kms": true}, holds{"kms": true}},
					{`{"StringNotEquals": {"` + key + `": ["AES256", "aws:kms"]}}`, noneDeny, noneAllow},
					{`{"Null": {"` + key + `": "false"}}`, presentDeny, presentAllow},
					{`{"StringEqualsIfExists": {"` + key + `": "AES256"}}`, holds{"none": true, "AES256": true}, holds{"none": true, "AES256": true}},
					{`{"ForAllValues:StringLike": {"` + key + `": "aws:*"}}`, holds{"none": true, "kms": true}, holds{"none": true, "kms": true}},
					{`{"StringEquals": {"` + key + `-aws-kms-key-id": "id"}}`, holds{"kms": true}, holds{"kms": true}},
				}
			})
			for _, check := range []struct{ name, action, rest string }{
				{"destination's s3:PutObject", "s3:PutObject", "s3:GetObject"},
				{"source's s3:GetObject", "s3:GetObject", "s3:PutObject"},
			} {
				It("is a condition key of its "+check.name, func(ctx SpecContext) {
					for _, c := range conditions {
						f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, check.action, "arn:aws:s3:::*", c.cond)))
						for name, hdr := range asks {
							Expect(refused(ctx, "/acctbkt/o", hdr...)).To(Equal(c.deny[name]), "a Deny of %s, asking for %s", c.cond, name)
						}
					}
					f.setPolicy("acctbkt", doc())
					for _, c := range conditions {
						who = user(policyStmt("Allow", "Action", "*", check.rest),
							stmt("Allow", "", check.action, "arn:aws:s3:::*", c.cond))
						for name, hdr := range asks {
							Expect(refused(ctx, "/acctbkt/o", hdr...)).To(Equal(!c.allow[name]), "an Allow of %s, asking for %s", c.cond, name)
						}
					}
				})
			}

			It("judges a PutObject and a copy alike", func(ctx SpecContext) {
				for _, c := range conditions {
					f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObject", "arn:aws:s3:::*", c.cond)))
					for name, hdr := range asks {
						Expect(refused(ctx, "", hdr...)).To(Equal(refused(ctx, "/acctbkt/o", hdr...)), "a Deny of %s, asking for %s", c.cond, name)
					}
				}
			})

			It("is no key of a read that sends a copy's headers", func(ctx SpecContext) {
				// denied is whether the policies refuse the read. One they let
				// through is 400 for an encryption header a read does not take.
				denied := func(method string, hdr ...string) bool {
					GinkgoHelper()
					code := serve(ctx, h, method, "/acctbkt/o", "", append([]string{"X-Amz-Copy-Source", "/acctbkt/o"}, hdr...)...)
					Expect(code).To(BeElementOf(200, 400, 403))
					return code == 403
				}
				all := []string{sse, "aws:kms", sse + "-Aws-Kms-Key-Id", "id", sse + "-Customer-Algorithm", "AES256"}
				names := map[string]string{key: "aws:kms", key + "-aws-kms-key-id": "id", key + "-customer-algorithm": "AES256"}
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					for name, value := range names {
						equals := `{"StringEquals": {"` + name + `": "` + value + `"}}`
						absent := `{"Null": {"` + name + `": "true"}}`
						who = user(policyStmt("Allow", "Action", "*", "s3:*"))
						f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::*", equals)))
						Expect(denied(method, all...)).To(BeFalse(), "%s under a Deny of %s", method, equals)
						f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::*", absent)))
						Expect(denied(method, all...)).To(BeTrue(), "%s under a Deny of %s", method, absent)
						f.setPolicy("acctbkt", doc())
						who = user(stmt("Allow", "", "s3:GetObject", "arn:aws:s3:::*", equals))
						Expect(denied(method, all...)).To(BeTrue(), "%s under an Allow of %s", method, equals)
						who = user(stmt("Allow", "", "s3:GetObject", "arn:aws:s3:::*", absent))
						Expect(denied(method, all...)).To(BeFalse(), "%s under an Allow of %s", method, absent)
					}
				}
			})

			It("is not the destination's default, which a PutObject's key is", func(ctx SpecContext) {
				xml := `<ServerSideEncryptionConfiguration><Rule><ApplyServerSideEncryptionByDefault><SSEAlgorithm>AES256</SSEAlgorithm>` +
					`</ApplyServerSideEncryptionByDefault></Rule></ServerSideEncryptionConfiguration>`
				rec := serveRec(ctx, h, http.MethodPut, "/acctbkt?encryption", xml)
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				for _, action := range []string{"s3:PutObject", "s3:GetObject"} {
					f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, action, "arn:aws:s3:::*", `{"Null": {"`+key+`": "true"}}`)))
					Expect(refused(ctx, "/acctbkt/o")).To(BeTrue(), "a copy that sends no header, under a Deny of %s", action)
					Expect(refused(ctx, "/acctbkt/o", asks["AES256"]...)).To(BeFalse(), "one that does, under a Deny of %s", action)
					Expect(refused(ctx, "")).To(BeFalse(), "a PutObject, under a Deny of %s", action)
				}
			})
		})
	}
})
