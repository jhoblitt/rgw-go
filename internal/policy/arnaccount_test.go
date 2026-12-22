package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// position is one of the four places a statement holds a resource pattern.
type position struct {
	effect, element string
}

// answers are the effects of the four positions for one pattern and resource.
type answers struct {
	allowResource, allowNotResource, denyResource, denyNotResource policy.Effect
}

func (a answers) byPosition() map[position]policy.Effect {
	return map[position]policy.Effect{
		{"Allow", "Resource"}:    a.allowResource,
		{"Allow", "NotResource"}: a.allowNotResource,
		{"Deny", "Resource"}:     a.denyResource,
		{"Deny", "NotResource"}:  a.denyNotResource,
	}
}

var (
	// accountMatches: the pattern matches the account with its case and without.
	accountMatches = answers{policy.Allow, policy.Pass, policy.Deny, policy.Pass}
	// accountDiffers: it matches neither way.
	accountDiffers = answers{policy.Pass, policy.Allow, policy.Pass, policy.Deny}
	// caseDecides: one comparison matches and the other does not, so no Allow
	// applies and every Deny does.
	caseDecides = answers{policy.Pass, policy.Pass, policy.Deny, policy.Deny}
)

var _ = Describe("a statement's comparison of an ARN's account", func() {
	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		// owner is the tenant the policy is parsed for, nil for the policy of an
		// account's user, which may name any account.
		DescribeTable("on "+r.String()+", gives in each position the answer that grants less",
			func(owner *string, resource, tenant string, want answers) {
				bob := policy.UserPrincipal("t", "bob")
				res := policy.ObjectARN(tenant, "b", "k")
				for pos, effect := range want.byPosition() {
					for _, kind := range []struct {
						name, principal string
						id              policy.Identity
					}{
						{name: "an identity policy"},
						{name: "a bucket policy", principal: `"Principal": {"AWS": "arn:aws:iam::t:user/bob"}, `, id: fakeID(bob)},
					} {
						p := mustParse(`{"Version": "2012-10-17", "Statement": [{"Effect": "`+pos.effect+`", `+kind.principal+
							`"Action": "s3:GetObject", "`+pos.element+`": "`+resource+`"}]}`,
							policy.ParseOptions{Tenant: owner, RejectInvalidPrincipals: true, Release: r})
						Expect(p.Eval(policy.Env{}, kind.id, policy.S3GetObject, &res, policy.SemanticsFor(r))).
							To(Equal(effect), "%s, %s %s", kind.name, pos.effect, pos.element)
					}
				}
			},
			Entry("the owner's tenant named, its own resource", new("Acme"), "arn:aws:s3::Acme:b/*", "Acme", accountMatches),
			Entry("the owner's tenant named, a tenant differing in case", new("Acme"), "arn:aws:s3::Acme:b/*", "acme", caseDecides),
			Entry("the owner's tenant named, another tenant", new("Acme"), "arn:aws:s3::Acme:b/*", "other", accountDiffers),
			Entry("no account, the owner's own resource", new("Acme"), "arn:aws:s3:::b/*", "Acme", accountMatches),
			Entry("no account, a tenant differing in case", new("Acme"), "arn:aws:s3:::b/*", "aCME", caseDecides),
			Entry("no account, the default tenant", new("Acme"), "arn:aws:s3:::b/*", "", accountDiffers),
			Entry("account *, the owner's own resource", new("acme"), "arn:aws:s3::*:b/*", "acme", accountMatches),
			Entry("account *, a tenant differing in case", new("acme"), "arn:aws:s3::*:b/*", "ACME", caseDecides),
			Entry("account *, another tenant", new("acme"), "arn:aws:s3::*:b/*", "other", accountDiffers),
			Entry("* alone, a tenant differing in case", new("Acme"), "*", "acme", caseDecides),
			Entry("no account in the default tenant, its own resource", new(""), "arn:aws:s3:::b/*", "", accountMatches),
			Entry("* alone in the default tenant, a named tenant", new(""), "*", "acme", accountDiffers),

			Entry("an account's user, no account, the default tenant", nil, "arn:aws:s3:::b/*", "", accountMatches),
			Entry("an account's user, no account, a named tenant", nil, "arn:aws:s3:::b/*", "acme", accountDiffers),
			Entry("an account's user, account *, any tenant", nil, "arn:aws:s3::*:b/*", "Acme", accountMatches),
			Entry("an account's user, a tenant differing in case", nil, "arn:aws:s3::Acme:b/*", "acme", caseDecides),
			Entry("an account's user, a prefix in the tenant's case", nil, "arn:aws:s3::Ac*:b/*", "Acme", accountMatches),
			Entry("an account's user, a prefix in another case", nil, "arn:aws:s3::Ac*:b/*", "acme", caseDecides),
			Entry("an account's user, a ? beside a letter in another case", nil, "arn:aws:s3::Acm?:b/*", "acme", caseDecides),
			Entry("an account's user, a negated class only the exact comparison matches", nil, "arn:aws:s3::[!a]cme:b/*", "Acme", caseDecides),
			Entry("an account's user, a range only the exact comparison matches", nil, "arn:aws:s3::[A-z]cme:b/*", "_cme", caseDecides),
			Entry("an account's user, a negated class both comparisons match", nil, "arn:aws:s3::[!a]cme:b/*", "bcme", accountMatches),
		)

		// "[!a]zZ" matches AzZ exactly alone and "AZZ" folded alone, so each
		// comparison matches some ARN of the list, and no ARN matches both ways.
		DescribeTable("on "+r.String()+", decides for each ARN of a list by itself",
			func(effect, element string, want policy.Effect) {
				res := policy.ObjectARN("AzZ", "b", "k")
				p := mustParse(`{"Statement": [{"Effect": "`+effect+`", "Action": "s3:GetObject", "`+element+
					`": ["arn:aws:s3::[!a]zZ:b/*", "arn:aws:s3::AZZ:b/*"]}]}`, policy.ParseOptions{Release: r})
				Expect(p.Eval(policy.Env{}, nil, policy.S3GetObject, &res, policy.SemanticsFor(r))).To(Equal(want))
			},
			Entry("an Allow's Resource", "Allow", "Resource", policy.Pass),
			Entry("a Deny's NotResource", "Deny", "NotResource", policy.Deny),
		)

		It("on "+r.String()+", takes a statement with no Effect for a Deny", func() {
			res := policy.ObjectARN("acme", "b", "k")
			p := mustParse(`{"Statement": [{"Action": "s3:GetObject", "Resource": "arn:aws:s3:::b/*"}]}`,
				policy.ParseOptions{Tenant: new("Acme"), Release: r})
			Expect(p.Eval(policy.Env{}, nil, policy.S3GetObject, &res, policy.SemanticsFor(r))).To(Equal(policy.Deny))
		})
	}
})
