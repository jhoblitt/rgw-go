package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

var _ = Describe("a key radosgw adds for a header the request does not send", func() {
	statement := func(effect, cond string) string {
		return `{"Version": "2012-10-17", "Statement": [{"Effect": "` + effect + `", "Principal": "*",` +
			` "Action": "s3:PutObject", "Resource": "arn:aws:s3:::b/*", "Condition": ` + cond + `}]}`
	}
	// unsent is radosgw's environment for a PutObject that sends no
	// x-amz-acl: the key, empty, beside another.
	unsent := func() policy.Env {
		e := envOf("s3:x-amz-acl", "", "aws:username", "alice")
		e.MarkUnsent("s3:x-amz-acl")
		return e
	}
	// sent is the same key unmarked, a value the request sets.
	sent := func() policy.Env { return envOf("s3:x-amz-acl", "", "aws:username", "alice") }

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			var (
				obj policy.ARN
				sem policy.Semantics
			)
			BeforeEach(func() {
				obj = s3ARN("b/k")
				sem = policy.SemanticsFor(rel)
			})
			judge := func(doc string, env policy.Env) policy.Effect {
				GinkgoHelper()
				return mustParse(doc, parseOpts(rel)).Eval(env, nil, policy.S3PutObject, &obj, sem)
			}

			It("judges a Deny without the key too, and refuses where either holds", func() {
				for _, cond := range []string{
					`{"Null": {"s3:x-amz-acl": "true"}}`,
					`{"StringEqualsIfExists": {"s3:x-amz-acl": "public-read"}}`,
				} {
					Expect(judge(statement("Deny", cond), unsent())).To(Equal(policy.Deny), "%s unsent", cond)
					Expect(judge(statement("Deny", cond), sent())).To(Equal(policy.Pass), "%s unmarked", cond)
				}
				Expect(judge(statement("Deny", `{"StringEquals": {"s3:x-amz-acl": ""}}`), unsent())).To(Equal(policy.Deny),
					"with the key, as radosgw judges it")
			})

			It("needs every condition of a Deny to hold on one of the two", func() {
				both := `{"Null": {"s3:x-amz-acl": "true"}, "StringEquals": {"s3:x-amz-acl": ""}}`
				Expect(judge(statement("Deny", both), unsent())).To(Equal(policy.Pass))
			})

			It("judges an Allow with the key and without it, and grants where both hold", func() {
				Expect(judge(statement("Allow", `{"StringNotEquals": {"s3:x-amz-acl": "public-read"}}`), unsent())).
					To(Equal(policy.Allow), "a negated operator, over the empty value and on an absent key")
				Expect(judge(statement("Allow", `{"StringLike": {"s3:x-amz-acl": "*"}}`), unsent())).
					To(Equal(policy.Pass), "a pattern the empty value matches and an absent key does not")
				Expect(judge(statement("Allow", `{"StringLike": {"s3:x-amz-acl": "*"}}`), sent())).To(Equal(policy.Allow), "unmarked")
				Expect(judge(statement("Allow", `{"Null": {"s3:x-amz-acl": "true"}}`), unsent())).
					To(Equal(policy.Pass), "Null true over a present key")
			})
		})
	}
})

// radosgw names an anonymous request's user, and gives it a type, where Amazon
// S3's request context names none and gives another type. A Deny refuses where a
// condition holds on either, and an Allow needs it to hold on both.
var _ = Describe("a key radosgw holds and Amazon S3 does not, beside one the two give different values", func() {
	// ofReader is what the environment radosgw holds for an anonymous write
	// that sends no ACL answers, and a clone of it.
	ofReader := func(rel denc.Release, effect policy.Effect, conditions ...policy.Condition) policy.Effect {
		GinkgoHelper()
		env := envOf("aws:username", "anonymous", "aws:PrincipalType", "User", "s3:x-amz-acl", "")
		env.MarkUnsent("s3:x-amz-acl")
		env.MarkAbsent("aws:username")
		env.SetAlso("aws:PrincipalType", "Anonymous")
		s := policy.Statement{Effect: effect, Conditions: conditions}
		got := s.EvalConditions(env, policy.SemanticsFor(rel))
		Expect(s.EvalConditions(env.Clone(), policy.SemanticsFor(rel))).To(Equal(got), "a clone")
		Expect(env.Lookup("aws:username")).To(Equal([]string{"anonymous"}))
		Expect(env.Lookup("aws:PrincipalType")).To(Equal([]string{"User"}))
		return got
	}
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		DescribeTable("holds on "+rel.String(),
			func(deny, allow policy.Effect, conditions ...policy.Condition) {
				Expect(ofReader(rel, policy.Deny, conditions...)).To(Equal(deny), "in a Deny")
				Expect(ofReader(rel, policy.Allow, conditions...)).To(Equal(allow), "in an Allow")
			},
			Entry("the key's absence, in a Deny alone", policy.Allow, policy.Deny, cond(policy.OpNull, "aws:username", "true")),
			Entry("radosgw's name, in a Deny alone", policy.Allow, policy.Deny, cond(policy.OpStringEquals, "aws:username", "anonymous")),
			Entry("another name negated, in both", policy.Allow, policy.Allow, cond(policy.OpStringNotEquals, "aws:username", "bob")),
			Entry("Amazon S3's type, in a Deny alone", policy.Allow, policy.Deny, cond(policy.OpStringEquals, "aws:PrincipalType", "Anonymous")),
			Entry("radosgw's type, in a Deny alone", policy.Allow, policy.Deny, cond(policy.OpStringEquals, "aws:PrincipalType", "User")),
			Entry("either type, in both", policy.Allow, policy.Allow, cond(policy.OpStringEquals, "aws:PrincipalType", "User", "Anonymous")),
			Entry("a third type, in neither", policy.Deny, policy.Deny, cond(policy.OpStringEquals, "aws:PrincipalType", "Account")),
			Entry("a header's absence beside radosgw's name", policy.Allow, policy.Deny,
				cond(policy.OpNull, "s3:x-amz-acl", "true"), cond(policy.OpStringEquals, "aws:username", "anonymous")),
			Entry("an unsent header in another case, by a variable on the name, in both", policy.Allow, policy.Allow,
				policy.Condition{Op: policy.OpStringEquals, IfExists: true, IsRuntime: true, Key: "S3:x-amz-acl", Values: []string{"${aws:username}"}}),
		)

		It("is judged together with a key whose value Amazon's texts leave open, in a Deny on "+rel.String(), func() {
			env := envOf("aws:username", "anonymous")
			env.MarkAbsent("aws:username")
			env.SetForDeny("k", "first")
			env.SetForDenyOr("k", "other")
			s := policy.Statement{Effect: policy.Deny, Conditions: []policy.Condition{
				{Op: policy.OpStringEquals, IsRuntime: true, Key: "k", Values: []string{"${aws:username, 'other'}"}},
			}}
			Expect(s.EvalConditions(env, policy.SemanticsFor(rel))).To(Equal(policy.Allow))
		})
	}

	It("is judged in an environment that holds no key", func() {
		var env policy.Env
		env.SetAlso("k", "v")
		s := policy.Statement{Effect: policy.Allow, Conditions: []policy.Condition{cond(policy.OpStringEquals, "k", "v")}}
		Expect(s.EvalConditions(env, policy.SemanticsFor(denc.Squid))).To(Equal(policy.Deny))
	})
})
