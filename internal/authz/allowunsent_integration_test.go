//go:build integration

package authz_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The requests come over plain HTTP, sent by bob's own key and by a subuser's.
var _ = Describe("an Allow on something the request does not send", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		DescribeTable("grants no request for lacking it, on "+rel.String(), cephtest.On(rel),
			func(ctx SpecContext, cond string, own, subuser, emptyReferer, referer int) {
				f := newSiteFixture(ctx, rel)
				as := bob()
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: as} })
				expect := func(kind string) {
					GinkgoHelper()
					sub := as.SubUser
					get := func(hdr ...string) int { return serve(ctx, h, http.MethodGet, "/priv/o", "", hdr...) }
					Expect(get()).To(Equal(own), "%s, bob's key", kind)
					Expect(get("Referer", "")).To(Equal(emptyReferer), "%s, an empty Referer", kind)
					Expect(get("Referer", "http://a/")).To(Equal(referer), "%s, a Referer", kind)
					as.SubUser = "app"
					Expect(get()).To(Equal(subuser), "%s, a subuser's key", kind)
					as.SubUser = sub
				}
				f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", cond)))
				expect("a bucket policy")
				f.setPolicy("priv", doc())
				as = withUserPolicy(bob(), doc(stmt("Allow", "", "s3:GetObject", "arn:aws:s3:::priv/*", cond)))
				expect("a user policy")
			},
			Entry("a request over TLS", `{"BoolIfExists": {"aws:SecureTransport": "true"}}`, 403, 403, 403, 403),
			Entry("one that is not", `{"BoolIfExists": {"aws:SecureTransport": "false"}}`, 200, 200, 200, 200),
			Entry("a subuser", `{"StringLike": {"rgw:subuser": "*"}}`, 403, 200, 403, 403),
			Entry("a subuser, by its presence", `{"Null": {"rgw:subuser": "false"}}`, 403, 200, 403, 403),
			Entry("any subuser but one", `{"StringNotEquals": {"rgw:subuser": "app"}}`, 200, 403, 200, 200),
			Entry("a Referer", `{"StringLike": {"aws:Referer": "*"}}`, 403, 403, 403, 200),
			Entry("any Referer but one", `{"StringNotLikeIfExists": {"aws:Referer": "http://b/*"}}`, 200, 200, 200, 200),
		)
	}
})
