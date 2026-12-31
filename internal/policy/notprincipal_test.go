package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

var _ = Describe("a statement that names whom it does not apply to", func() {
	const (
		rest   = `, "Action": "s3:GetObject", "Resource": "arn:aws:s3:::b/*"}`
		but    = `"NotPrincipal": {"AWS": "arn:aws:iam:::user/alice"}`
		others = `{"Effect": "Allow", "Principal": "*"` + rest
	)
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		DescribeTable("is refused where it allows and taken where it denies, on "+rel.String(),
			func(before, element, after string) {
				for _, order := range []func(effect string) string{
					func(effect string) string { return `{` + effect + `, ` + element + rest },
					func(effect string) string { return `{` + element + `, ` + effect + rest },
				} {
					text := func(effect string) string {
						return `{"Version": "2012-10-17", "Statement": [` + before + order(`"Effect": "`+effect+`"`) + after + `]}`
					}
					// A stored policy is parsed with its invalid principals dropped.
					for _, reject := range []bool{true, false} {
						opts := policy.ParseOptions{Release: rel, RejectInvalidPrincipals: reject}
						_, err := policy.Parse(text("Allow"), opts)
						Expect(annotationOf(err)).To(Equal("Allow with NotPrincipal is not allowed."), text("Allow"))
						p, err := policy.Parse(text("Deny"), opts)
						Expect(err).NotTo(HaveOccurred(), text("Deny"))
						Expect(p.Statements).To(ContainElement(HaveField("NotPrincipals", HaveLen(1))))
					}
				}
			},
			Entry("alone", "", but, ""),
			Entry("naming everyone", "", `"NotPrincipal": "*"`, ""),
			Entry("naming everyone as an AWS principal", "", `"NotPrincipal": {"AWS": "*"}`, ""),
			Entry("naming its principals in a list", "", `"NotPrincipal": {"AWS": ["arn:aws:iam:::user/alice"]}`, ""),
			Entry("after another statement", others+", ", but, ""),
			Entry("before another statement", "", but, ", "+others),
			Entry("beside a Principal of another type", "", `"Principal": {"Federated": "arn:aws:iam:::oidc-provider/example.com"}, `+but, ""),
			Entry("beside a Principal of everyone", "", `"Principal": "*", `+but, ""),
		)
	}
})
