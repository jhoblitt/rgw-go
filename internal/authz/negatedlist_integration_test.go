//go:build integration

package authz_test

import (
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a policy that lists the values it leaves out", cephtest.CheckCluster, func() {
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

			DescribeTable("serves each user a bucket policy means to serve, and refuses the others",
				func(ctx SpecContext, cond string, granted, denied []string) {
					for _, effect := range []string{"Allow", "Deny"} {
						refusedBy := map[bool]int{true: 200, false: 403}
						stmts := []string{stmt(effect, `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", cond)}
						in, out := granted, denied
						if effect == "Deny" {
							stmts = append(stmts, stmt("Allow", `"*"`, "s3:GetObject", "arn:aws:s3:::priv/*", ""))
							in, out = denied, granted
						}
						f.setPolicy("priv", doc(stmts...))
						for served, sent := range map[bool][]string{true: in, false: out} {
							for _, referer := range sent {
								var hdr []string
								if referer != "" {
									hdr = []string{"Referer", referer}
								}
								Expect(code(ctx, bob(), http.MethodGet, "/priv/o", "", hdr...)).To(Equal(refusedBy[served]),
									"%s of %s, the Referer %q", effect, cond, referer)
							}
						}
					}
				},
				Entry("StringNotEquals", `{"StringNotEquals": {"aws:Referer": ["x", "y"]}}`, []string{"z"}, []string{"x", "y"}),
				Entry("StringNotEqualsIfExists", `{"StringNotEqualsIfExists": {"aws:Referer": ["x", "y"]}}`, []string{"z", ""}, []string{"x", "y"}),
				Entry("StringNotLike", `{"StringNotLike": {"aws:Referer": ["x*", "y*"]}}`, []string{"z"}, []string{"x1", "y1"}),
				Entry("Null, for a key that is there", `{"Null": {"aws:Referer": "false"}}`, []string{"x"}, []string{""}),
				Entry("Null, for a key that is not", `{"Null": {"aws:Referer": "true"}}`, []string{""}, []string{"x"}),
			)

			It("grants no write whose encryption, source or tags an Allow lists among those it leaves out", func(ctx SpecContext) {
				user := func(cond string) op.Identity {
					return withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW),
						doc(stmt("Allow", "", "s3:GetObject", "*", ""), stmt("Allow", "", "s3:PutObjectTagging", "*", ""), stmt("Allow", "", "s3:PutObject", "*", cond)))
				}
				encrypted := user(`{"StringNotEquals": {"s3:x-amz-server-side-encryption": ["AES256", "aws:kms"]}}`)
				Expect(code(ctx, encrypted, http.MethodPut, "/acctbkt/k", "", "X-Amz-Copy-Source", "acctbkt/o",
					"X-Amz-Server-Side-Encryption", "AES256")).To(Equal(403), "a copy")
				Expect(code(ctx, encrypted, http.MethodPut, "/acctbkt/k", "x", "X-Amz-Server-Side-Encryption", "AES256")).To(Equal(403), "an upload")
				tagged := user(`{"StringNotEquals": {"s3:RequestObjectTag/class": ["secret", "private"]}}`)
				Expect(code(ctx, tagged, http.MethodPut, "/acctbkt/k", "x", "X-Amz-Tagging", "class=secret")).To(Equal(403))
				Expect(code(ctx, tagged, http.MethodPut, "/acctbkt/k", "x", "X-Amz-Tagging", "class=open")).To(Equal(200))
				source := user(`{"StringNotEqualsIfExists": {"s3:x-amz-copy-source": ["acctbkt/o", "acctbkt/x"]}}`)
				who = source
				rec := serveRec(ctx, h, http.MethodPost, "/acctbkt/mp?uploads", "")
				Expect(rec.Code).To(Equal(200))
				_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
				id, _, _ := strings.Cut(after, "</UploadId>")
				Expect(code(ctx, source, http.MethodPut, "/acctbkt/mp?partNumber=1&uploadId="+id, "",
					"Content-Length", "0", "X-Amz-Copy-Source", "acctbkt/o")).To(Equal(403), "a part copy")
			})
		})
	}
})
