//go:build integration

package authz_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// v19.2.7 takes the pair with 204 and grants every requester it does not name;
// v20.2.4 refuses it, at the put and in a stored policy.
var _ = Describe("a bucket policy that allows everyone but those it names", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
			)
			BeforeEach(func(ctx SpecContext) {
				f = newSiteFixture(ctx, rel)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
			})
			code := func(ctx context.Context, id op.Identity, method, target, body string, hdr ...string) int {
				GinkgoHelper()
				who = id
				return serve(ctx, h, method, target, body, hdr...)
			}
			butBob := func(effect string) string {
				return `{"Effect": "` + effect + `", "NotPrincipal": ` + awsPrincipal("arn:aws:iam:::user/bob") +
					`, "Action": "s3:GetObject", "Resource": "arn:aws:s3:::priv/*"}`
			}
			allowAll := func() string { return doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", "")) }

			It("is refused before it is stored, over no policy and over one that stands", func(ctx SpecContext) {
				for _, text := range []string{
					doc(butBob("Allow")),
					doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", ""), butBob("Allow")),
				} {
					who = alice()
					rec := serveRec(ctx, h, http.MethodPut, "/priv?policy", text)
					Expect(rec.Code).To(Equal(400), rec.Body.String())
					Expect(rec.Body.String()).To(And(ContainSubstring("<Code>InvalidArgument</Code>"), ContainSubstring("Allow with NotPrincipal is not allowed.")))
					Expect(code(ctx, alice(), http.MethodGet, "/priv?policy", "")).To(Equal(404), "nothing is stored")
					Expect(code(ctx, op.Anonymous(), http.MethodGet, "/priv/o", "")).To(Equal(403), "nobody is let in")
				}
				Expect(code(ctx, alice(), http.MethodPut, "/priv?policy", allowAll())).To(Equal(204))
				Expect(code(ctx, alice(), http.MethodPut, "/priv?policy", doc(butBob("Allow")))).To(Equal(400))
				who = alice()
				Expect(serveRec(ctx, h, http.MethodGet, "/priv?policy", "").Body.String()).To(Equal(allowAll()))
				Expect(code(ctx, bob(), http.MethodGet, "/priv/o", "")).To(Equal(200), "the policy that stood grants on")
			})

			It("is taken with Deny, which refuses all but those it names", func(ctx SpecContext) {
				Expect(code(ctx, alice(), http.MethodPut, "/priv?policy",
					doc(stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", ""), butBob("Deny")))).To(Equal(204))
				Expect(code(ctx, bob(), http.MethodGet, "/priv/o", "")).To(Equal(200), "bob")
				Expect(code(ctx, op.Anonymous(), http.MethodGet, "/priv/o", "")).To(Equal(403), "the anonymous requester")
			})

			It("refuses every request but an administrator's where it was stored, until one removes it", func(ctx SpecContext) {
				f.setPolicy("priv", doc(butBob("Allow")))
				for name, id := range map[string]op.Identity{"the owner": alice(), "bob": bob(), "one it means to let in": userIdentity("", "carol"), "the anonymous requester": op.Anonymous()} {
					Expect(code(ctx, id, http.MethodGet, "/priv/o", "")).To(Equal(403), "%s, a read", name)
					Expect(code(ctx, id, http.MethodGet, "/priv", "")).To(Equal(403), "%s, a listing", name)
					Expect(code(ctx, id, http.MethodDelete, "/priv?policy", "")).To(Equal(403), "%s, the policy's removal", name)
				}
				admin := adminOf(userIdentity("", "root"))
				Expect(code(ctx, admin, http.MethodGet, "/priv/o", "")).To(Equal(200), "an administrator's read")
				copyOf := []string{"X-Amz-Copy-Source", "/priv/o"}
				for name, id := range map[string]op.Identity{"bob": bob(), "an administrator": admin} {
					Expect(code(ctx, id, http.MethodPut, "/bobbkt/copy", "", copyOf...)).To(Equal(403), "%s, a copy from it", name)
				}
				Expect(code(ctx, bob(), http.MethodPut, "/bobbkt/k", "x")).To(Equal(200), "a request after the copies")

				Expect(code(ctx, admin, http.MethodDelete, "/priv?policy", "")).To(Equal(204), "an administrator removes it")
				Expect(code(ctx, alice(), http.MethodGet, "/priv/o", "")).To(Equal(200), "the owner reads again")
				Expect(code(ctx, op.Anonymous(), http.MethodGet, "/priv/o", "")).To(Equal(403), "and the anonymous requester does not")
			})
		})
	}
})
