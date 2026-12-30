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

// radosgw compares the key with the variable's value alone, and with nothing
// where the request has no value for it, so it grants the requests such an
// Allow lists.
var _ = Describe("an Allow that lists a policy variable beside other values", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		DescribeTable("grants no request it leaves out, on "+rel.String(), cephtest.On(rel),
			func(ctx SpecContext, cond string, granted, refused []string) {
				f := newSiteFixture(ctx, rel)
				who := bob()
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
				expect := func(kind string) {
					GinkgoHelper()
					for want, referers := range map[int][]string{200: granted, 403: refused} {
						for _, referer := range referers {
							Expect(serve(ctx, h, http.MethodGet, "/priv/o", "", "Referer", referer)).To(Equal(want), "%s, the Referer %q", kind, referer)
						}
					}
				}
				f.setPolicy("priv", doc(stmt("Allow", awsPrincipal("arn:aws:iam:::user/bob"), "s3:GetObject", "arn:aws:s3:::priv/*", cond)))
				expect("a bucket policy")
				f.setPolicy("priv", doc())
				who = withUserPolicy(bob(), doc(stmt("Allow", "", "s3:GetObject", "arn:aws:s3:::priv/*", cond)))
				expect("a user policy")
			},
			Entry("a literal and the user's name", `{"StringNotEquals": {"aws:Referer": ["admin", "${aws:username}"]}}`,
				[]string{"carol"}, []string{"admin", "bob"}),
			Entry("the user's name and a literal", `{"StringNotEquals": {"aws:Referer": ["${aws:username}", "admin"]}}`,
				[]string{"carol"}, []string{"admin", "bob"}),
			Entry("a literal and a variable without a value", `{"StringNotEquals": {"aws:Referer": ["admin", "${aws:PrincipalTag/x}"]}}`,
				nil, []string{"admin", "carol"}),
			Entry("a variable with a default", `{"StringNotEquals": {"aws:Referer": "${aws:PrincipalTag/x, 'admin'}"}}`,
				[]string{"carol"}, []string{"admin"}),
			Entry("a variable with a default that Amazon S3 always has a value for", `{"StringNotEquals": {"aws:Referer": "${aws:PrincipalAccount, 'none'}"}}`,
				nil, []string{"none", "carol"}),
			Entry("a variable inside a pattern", `{"StringNotLike": {"aws:Referer": "http://${aws:username}/*"}}`,
				[]string{"http://carol/x"}, []string{"http://bob/x"}),
			Entry("a header that is its own pattern", `{"StringLike": {"aws:UserAgent": "${aws:Referer}"}}`,
				nil, []string{"*"}),
		)
	}
})
