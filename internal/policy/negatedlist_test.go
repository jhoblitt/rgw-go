package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// A negated operator holds when the key's value matches none of the condition's:
// "When multiple values are listed in a policy for negated matching condition
// operators such as StringNotEquals and DateNotEquals, the effective permissions
// work like a logical AND"
// (https://github.com/awsdocs/iam-user-guide/blob/e2b8637a825b9f292bb04af61277d067dfcc5676/doc_source/reference_policies_multi-value-conditions.md?plain=1#L36),
// as radosgw's has since v20.2.3
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L910-L912);
// and Null holds as its value says
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L876-L879).
var _ = Describe("a condition that names what it leaves out", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			expect := func(c policy.Condition, kv []string, allow, deny bool) {
				GinkgoHelper()
				bucket := s3ARN("b")
				for effect, want := range map[policy.Effect]bool{policy.Allow: allow, policy.Deny: deny} {
					s := policy.Statement{
						Effect: effect, Actions: actionSet(policy.S3ListBucket),
						Resources: []policy.ARN{bucket}, Conditions: []policy.Condition{c},
					}
					got := s.Eval(envOf(kv...), nil, policy.S3ListBucket, &bucket, policy.SemanticsFor(rel))
					is := Equal(effect)
					if !want {
						is = Not(is)
					}
					Expect(got).To(is, "%s of %q on %q", c.Op, c.Values, kv)
				}
			}
			for _, n := range negatedOperators {
				It(n.op.String()+" holds only for a value that matches none of its values", func() {
					for _, exists := range []bool{false, true} {
						one, several := n.cond(n.values[0]), n.cond(n.values...)
						one.IfExists, several.IfExists = exists, exists
						expect(one, []string{n.key, n.matching}, false, false)
						expect(one, []string{n.key, n.differing}, true, true)
						expect(several, []string{n.key, n.matching}, false, false)
						expect(several, []string{n.key, n.differing}, true, true)
						expect(several, nil, exists, true)
						reversed := n.cond(n.values[1], n.values[0])
						reversed.IfExists = exists
						expect(reversed, []string{n.key, n.matching}, false, false)
					}
				})
			}

			It("holds for a repeated key in an Allow only where none of its values matches, and in a Deny where one does not", func() {
				c := cond(policy.OpStringNotEquals, "k", "x", "y")
				expect(c, []string{"k", "x", "k", "z"}, false, true)
				expect(c, []string{"k", "x", "k", "y"}, false, false)
				expect(c, []string{"k", "z", "k", "w"}, true, true)
			})

			It("holds for no key value that does not convert, and skips such a value of its own", func() {
				expect(cond(policy.OpNumericNotEquals, "k", "5", "6"), []string{"k", "abc"}, false, false)
				expect(cond(policy.OpNumericNotEquals, "k", "x", "5"), []string{"k", "5"}, false, false)
				expect(cond(policy.OpNumericNotEquals, "k", "x", "5"), []string{"k", "7"}, true, true)
				expect(cond(policy.OpNumericNotEquals, "k", "x"), []string{"k", "5"}, true, true)
				expect(cond(policy.OpDateNotEquals, "k", "2024-01-01T00:00:00Z", "x"), []string{"k", "abc"}, false, false)
			})

			It("holds for a variable the request has no value for in a Deny alone", func() {
				expect(runtime(cond(policy.OpStringNotEquals, "k", "${missing}")), []string{"k", "x"}, false, true)
			})

			It("reads Null's values", func() {
				null := func(vals ...string) policy.Condition { return cond(policy.OpNull, "k", vals...) }
				held := []string{"k", "v"}
				expect(null("true"), nil, true, true)
				expect(null("true"), held, false, false)
				expect(null("false"), nil, false, false)
				expect(null("false"), held, true, true)
				expect(null("false", "false"), nil, false, false)
				expect(null("true", "false"), nil, true, true)
				expect(null("true", "false"), held, true, true)
				expect(null(), nil, false, false)
				expect(ifExists(null("false")), nil, false, false)
				expect(ifExists(null("true")), nil, true, true)
			})
		})
	}
})
