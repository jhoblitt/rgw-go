package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

var _ = Describe("a condition on a key whose value names an object", func() {
	const key = "aws:Referer"
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		judge := func(effect, cond string, env policy.Env) policy.Effect {
			GinkgoHelper()
			obj := s3ARN("b/k")
			p := mustParse(`{"Version": "2012-10-17", "Statement": [{"Effect": "`+effect+`", "Principal": "*",`+
				` "Action": "s3:GetObject", "Resource": "arn:aws:s3:::b/*", "Condition": `+cond+`}]}`, parseOpts(rel))
			return p.Eval(env, nil, policy.S3GetObject, &obj, policy.SemanticsFor(rel))
		}
		// both is the effects of a Deny and of an Allow of cond on a request
		// that sends sent for the version v1 of the bucket b's key secret.
		both := func(sent, cond string) []policy.Effect {
			GinkgoHelper()
			env := envOf(key, sent, "aws:username", "alice")
			env.SetSource(policy.Source{Key: key, Sent: sent, Names: []string{":b/secret", "b/secret"}, Version: "v1"})
			got := []policy.Effect{judge("Deny", cond, env), judge("Allow", cond, env)}
			Expect([]policy.Effect{judge("Deny", cond, env.Clone()), judge("Allow", cond, env.Clone())}).To(Equal(got), "a clone")
			return got
		}
		named, notNamed := []policy.Effect{policy.Deny, policy.Allow}, []policy.Effect{policy.Pass, policy.Pass}
		// exempt is a negated condition whose value names the object after a slash,
		// which an Allow compares as radosgw does.
		exempt := []policy.Effect{policy.Pass, policy.Allow}
		// refused is a condition no request meets to its advantage.
		refused := []policy.Effect{policy.Deny, policy.Pass}

		DescribeTable("is judged on the object, on "+rel.String(),
			func(sent, operator, value string, want []policy.Effect) {
				Expect(both(sent, `{"`+operator+`": {"`+key+`": "`+value+`"}}`)).To(Equal(want))
				Expect(both(sent, `{"`+operator+`": {"AWS:referer": "`+value+`"}}`)[0]).To(Equal(want[0]), "a Deny, the key in another case")
			},
			Entry("as sent", "b/secret", "StringEquals", "b/secret", named),
			Entry("in another spelling", "/b/secre%74", "StringEquals", "b/secret", refused),
			Entry("with its tenant", "/b/secret", "StringEquals", ":b/secret", refused),
			Entry("with the version read, which the request does not name", "b/secret", "StringEquals", "b/secret?versionId=v1", refused),
			Entry("with another version", "b/secret", "StringEquals", "b/secret?versionId=v2", notNamed),
			Entry("without the version the request names", "b/secret?versionId=v1", "StringEquals", "b/secret", refused),
			Entry("by a pattern", "b/secret", "StringLike", "b/sec*", named),
			Entry("by a pattern that text beside the name meets", "b/secret?x=.jpg", "StringLike", "b/*.jpg", refused),
			Entry("by a pattern that an escape meets", "b/secre%74", "StringLike", "b/*4", refused),
			Entry("by a pattern that the leading slash meets", "/b/secret", "StringLike", "/*b/*", named),
			Entry("by a pattern that only the version's id meets", "b/secret?versionId=v1", "StringLike", "b/*1", refused),
			Entry("by a pattern that only the parameter meets", "b/secret?versionId=v1", "StringLike", "b/*d=*", refused),
			Entry("by a pattern of versions", "b/secret?versionId=v1", "StringLike", "b/*?versionId=*", named),
			Entry("by the policy's own spelling", "/b/secre%74", "StringEquals", "/b/secre%74", named),
			Entry("by a pattern in the policy's own spelling", "/b/secre%74", "StringLike", "/b/s*%74", named),
			Entry("with a slash the request does not send", "b/secret", "StringEquals", "/b/secret", refused),
			Entry("by a pattern with a slash the request does not send", "b/secret", "StringLike", "/b/s*", refused),
			Entry("by a pattern that a slash meets", "b/secret", "StringLike", "*/b/secret", refused),
			Entry("by a pattern with a slash that only the version's id meets", "b/secret", "StringLike", "/b/*1", refused),
			Entry("with a slash and an escape", "b/secret", "StringEquals", "/b/secre%74", refused),
			Entry("with a slash, of another object", "b/secret", "StringEquals", "/b/other", notNamed),
			Entry("by a malformed escape", "b/secret", "StringEquals", "b/100%", notNamed),
			Entry("by a set operator", "/b/secret", "ForAnyValue:StringLike", "b/s*", refused),
			Entry("by another set operator", "b/secret?x=.jpg", "ForAllValues:StringLike", "b/*.jpg", refused),
			Entry("by a variable", "b/secret", "StringLike", "b/*${aws:username}", notNamed),

			Entry("by a negated operator", "b/secret", "StringNotEquals", "b/secret", notNamed),
			Entry("by a negated operator, of another object", "b/secret", "StringNotEquals", "b/other", named),
			Entry("by a negated operator, without the slash the request sends", "/b/secret", "StringNotEquals", "b/secret", notNamed),
			Entry("by a negated operator, with a slash the request does not send", "b/secret", "StringNotEquals", "/b/secret", exempt),
			Entry("by a negated operator, in another spelling", "b/secre%74", "StringNotEquals", "/b/secret", named),
			Entry("by a negated operator, with a slash and of another object", "b/secret", "StringNotEquals", "/b/other", named),
			Entry("by a negated pattern with a slash", "b/secret", "StringNotLike", "/b/s*", exempt),
			Entry("by a negated pattern that a slash meets", "/b/secret", "StringNotLike", "*/b/secret", notNamed),
			Entry("by a negated operator, in the policy's own", "/b/secre%74", "StringNotEquals", "/b/secre%74", notNamed),
			Entry("by a negated pattern that text beside the name meets", "b/secret?x=.jpg", "StringNotLike", "b/*.jpg", refused),
			Entry("by a negated pattern that text beside the name keeps", "b/secret?x=y", "StringNotLike", "*secret", refused),
			Entry("by a negated pattern that an escape meets", "b/secre%74", "StringNotLike", "b/*4", refused),
			Entry("by a negated pattern that a version's id meets", "b/secret?versionId=v1", "StringNotLike", "b/*1", refused),
			Entry("by a negated operator with the version read", "b/secret", "StringNotEquals", "b/secret?versionId=v1", refused),
			Entry("by a negated operator with the version named", "b/secret?versionId=v1", "StringNotEquals", "b/secret?versionId=v1", notNamed),
			Entry("by a negated operator without regard to case", "B/SECRET", "StringNotEqualsIgnoreCase", "b/secret", notNamed),
			Entry("by its presence", "b/secret", "Null", "false", nullEffects(rel)),
		)

		It("holds of several values where any names the object, and leaves other keys alone, on "+rel.String(), func() {
			Expect(both("b/secret?x=.jpg", `{"StringNotLike": {"`+key+`": ["b/*.jpg", "b/*.png"]}}`)[0]).To(Equal(policy.Deny))
			Expect(both("b/secret", `{"StringNotLike": {"`+key+`": ["b/*.jpg", "b/sec*"]}}`)[0]).To(Equal(negatedList(rel)))
			Expect(both("/b/secret", `{"StringEquals": {"`+key+`": ["b/x", "b/secret"]}}`)).To(Equal(refused))
			Expect(both("/b/secret", `{"StringEquals": {"aws:username": "alice"}}`)).To(Equal(named))
		})

		It("judges a negated condition on another key as the request sends the source, on "+rel.String(), func() {
			// Written with a slash, the source would be the name the condition exempts.
			env := envOf(key, "b/k", "aws:username", "/b/k")
			env.SetSource(policy.Source{Key: key, Sent: "b/k", Names: []string{"b/k"}, Version: "null"})
			Expect(judge("Deny", `{"StringNotEquals": {"aws:username": "${`+key+`}"}}`, env)).To(Equal(policy.Deny))
		})

		It("needs of an Allow that the key the environment lacks holds as sent, on "+rel.String(), func() {
			env := envOf("aws:username", "alice")
			env.SetSource(policy.Source{Key: key, Sent: "/b/k", Names: []string{"b/k"}, Version: "null"})
			Expect(judge("Allow", `{"StringEqualsIfExists": {"`+key+`": "b/other"}}`, env)).To(Equal(policy.Pass))
			Expect(judge("Allow", `{"StringNotEqualsIfExists": {"`+key+`": "b/k"}}`, env)).To(Equal(policy.Pass))
			Expect(judge("Allow", `{"Null": {"`+key+`": "true"}}`, env)).To(Equal(policy.Pass))
			Expect(judge("Allow", `{"StringEquals": {"`+key+`": "/b/k"}}`, env)).To(Equal(policy.Pass), "radosgw has no key")
			Expect(judge("Allow", `{"StringNotEqualsIfExists": {"`+key+`": "b/other"}}`, env)).To(Equal(policy.Allow))
		})
	}
})

// negatedList is a Deny's answer where one of a negated operator's values names
// the object, which Squid's radosgw refuses for the value that does not.
func negatedList(rel denc.Release) policy.Effect {
	if rel == denc.Squid {
		return policy.Deny
	}
	return policy.Pass
}

// nullEffects are a Deny's and an Allow's answers to Null "false" on a key the
// request sends, for which Squid's Null grants nothing.
func nullEffects(rel denc.Release) []policy.Effect {
	if rel == denc.Squid {
		return []policy.Effect{policy.Deny, policy.Pass}
	}
	return []policy.Effect{policy.Deny, policy.Allow}
}
