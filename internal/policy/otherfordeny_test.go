package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// A check may have a second environment for its Denies: a multipart upload's is
// judged on the object's tags beside the bucket's.
var _ = Describe("an environment a Deny is judged on beside its own", func() {
	const prefix = "s3:ResourceTag/"
	statement := func(effect, cond string) string {
		return `{"Version": "2012-10-17", "Statement": [{"Effect": "` + effect + `", "Principal": "*",` +
			` "Action": "s3:PutObject", "Resource": "arn:aws:s3:::b/*", "Condition": ` + cond + `}]}`
	}
	// tagged is an environment of the tags kv, of a request that sends no ACL.
	tagged := func(kv ...string) policy.Env {
		e := envOf("aws:username", "alice", "aws:EpochTime", "2026-12-25T00:00:00Z", "s3:x-amz-acl", "")
		for i := 0; i+1 < len(kv); i += 2 {
			e.Add(prefix+kv[i], kv[i+1])
		}
		e.SetForDeny("aws:EpochTime", "1766600000")
		e.SetForDeny("s3:x-amz-content-sha256", "UNSIGNED-PAYLOAD")
		e.SetForDenyOr("s3:x-amz-content-sha256", "STREAMING")
		e.MarkUnsent("s3:x-amz-acl")
		return e
	}
	// anonymous is tagged for a request without credentials.
	anonymous := func(kv ...string) policy.Env {
		e := tagged(kv...)
		e.Add("aws:PrincipalType", "User")
		e.MarkAbsent("aws:username")
		e.SetAlso("aws:PrincipalType", "Anonymous")
		return e
	}
	beside := func(e, other policy.Env) policy.Env {
		e.SetOtherForDeny(prefix, other)
		return e
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			judge := func(effect, cond string, env policy.Env) policy.Effect {
				GinkgoHelper()
				obj := s3ARN("b/k")
				return mustParse(statement(effect, cond), parseOpts(rel)).Eval(env, nil, policy.S3PutObject, &obj, policy.SemanticsFor(rel))
			}

			DescribeTable("holds a condition that either holds, by every reading a Deny has",
				func(cond string, own, other []string, want policy.Effect) {
					env := beside(tagged(own...), tagged(other...))
					Expect(judge("Deny", cond, env)).To(Equal(want))
					Expect(judge("Deny", cond, env.Clone())).To(Equal(want), "a clone")
				},
				Entry("its own", `{"StringEquals": {"s3:ResourceTag/k": "1"}}`, []string{"k", "1"}, []string{"k", "2"}, policy.Deny),
				Entry("the other", `{"StringEquals": {"s3:ResourceTag/k": "2"}}`, []string{"k", "1"}, []string{"k", "2"}, policy.Deny),
				Entry("neither", `{"StringEquals": {"s3:ResourceTag/k": "3"}}`, []string{"k", "1"}, []string{"k", "2"}, policy.Pass),
				Entry("a key in another case", `{"StringEquals": {"S3:resourcetag/K": "2"}}`, []string{"k", "1"}, []string{"k", "2"}, policy.Deny),
				Entry("a key the other lacks", `{"Null": {"s3:ResourceTag/k": "true"}}`, []string{"k", "1"}, nil, policy.Deny),
				Entry("one condition by each", `{"StringEquals": {"s3:ResourceTag/k": "1", "s3:ResourceTag/j": "2"}}`, []string{"k", "1"}, []string{"j", "2"}, policy.Deny),
				Entry("a variable", `{"StringEquals": {"aws:username": "${s3:ResourceTag/k}"}}`, []string{"k", "bob"}, []string{"k", "alice"}, policy.Deny),
				Entry("a variable within a value", `{"StringEquals": {"aws:username": "al${s3:ResourceTag/k}"}}`, []string{"k", "x"}, []string{"k", "ice"}, policy.Deny),
				Entry("radosgw's value of a key", `{"StringEquals": {"aws:EpochTime": "${s3:ResourceTag/k}"}}`, []string{"k", "1"}, []string{"k", "2026-12-25T00:00:00Z"}, policy.Deny),
				Entry("Amazon S3's value of a key", `{"StringEquals": {"aws:EpochTime": "${s3:ResourceTag/k}"}}`, []string{"k", "1"}, []string{"k", "1766600000"}, policy.Deny),
				Entry("a second reading of a key", `{"StringEquals": {"s3:x-amz-content-sha256": "${s3:ResourceTag/k}"}}`, []string{"k", "1"}, []string{"k", "STREAMING"}, policy.Deny),
				Entry("beside a header the request does not send", `{"Null": {"s3:x-amz-acl": "true"}, "StringEquals": {"s3:ResourceTag/k": "2"}}`,
					[]string{"k", "1"}, []string{"k", "2"}, policy.Deny),
				Entry("without that header", `{"StringEquals": {"s3:ResourceTag/k": "${s3:x-amz-acl, 'none'}"}}`, []string{"k", "1"}, []string{"k", "none"}, policy.Deny),
			)

			DescribeTable("holds a condition by what Amazon S3 gives an anonymous request",
				func(cond string, other []string, want policy.Effect) {
					Expect(judge("Deny", cond, beside(anonymous("k", "1"), anonymous(other...)))).To(Equal(want))
				},
				Entry("its principal's type", `{"StringEquals": {"aws:PrincipalType": "${s3:ResourceTag/k}"}}`, []string{"k", "Anonymous"}, policy.Deny),
				Entry("another type", `{"StringEquals": {"aws:PrincipalType": "${s3:ResourceTag/k}"}}`, []string{"k", "Account"}, policy.Pass),
				Entry("no user's name", `{"StringEquals": {"s3:ResourceTag/k": "${aws:username, 'none'}"}}`, []string{"k", "none"}, policy.Deny),
			)

			It("holds a condition on the other by the id a resource's policy gives the requester", func() {
				env := beside(tagged("k", "1"), tagged("k", "$bob"))
				named := env.ForResource("aws:userid", "$bob")
				Expect(judge("Deny", `{"StringEquals": {"s3:ResourceTag/k": "${aws:userid}"}}`, named)).To(Equal(policy.Deny))
				Expect(judge("Deny", `{"StringEquals": {"s3:ResourceTag/k": "${aws:userid}"}}`, env)).To(Equal(policy.Pass))
			})

			It("grants nothing by the other", func() {
				env := beside(tagged("k", "1"), tagged("k", "2"))
				Expect(judge("Allow", `{"StringEquals": {"s3:ResourceTag/k": "2"}}`, env)).To(Equal(policy.Pass))
				Expect(judge("Allow", `{"StringEquals": {"s3:ResourceTag/k": "1"}}`, env)).To(Equal(policy.Allow))
				Expect(judge("Allow", `{"StringNotEquals": {"s3:ResourceTag/k": "2"}}`, env)).To(Equal(policy.Allow), "nor withholds anything")
			})
		})
	}
})
