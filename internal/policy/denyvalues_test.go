package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

var _ = Describe("the values an environment gives a Deny alone", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		judge := func(effect, cond string, env policy.Env) policy.Effect {
			GinkgoHelper()
			obj := s3ARN("b/k")
			p := mustParse(`{"Version": "2012-10-17", "Statement": [{"Effect": "`+effect+`", "Principal": "*",`+
				` "Action": "s3:GetObject", "Resource": "arn:aws:s3:::b/*", "Condition": `+cond+`}]}`, parseOpts(rel))
			return p.Eval(env, nil, policy.S3GetObject, &obj, policy.SemanticsFor(rel))
		}

		DescribeTable("hold every value AddForDeny gives a key, on "+rel.String(),
			func(cond string, deny policy.Effect) {
				env := envOf("aws:username", "alice")
				env.AddForDeny("s3:ExistingObjectTag/k", "bob")
				env.AddForDeny("s3:ExistingObjectTag/k", "alice")
				Expect(judge("Deny", cond, env)).To(Equal(deny))
				kept := env.Clone()
				Expect(judge("Deny", cond, kept)).To(Equal(deny), "a clone")
				Expect(judge("Allow", cond, env)).To(Equal(judge("Allow", cond, envOf("aws:username", "alice"))), "an Allow reads none")
				Expect(env.Lookup("s3:ExistingObjectTag/k")).To(BeNil())
			},
			Entry("the first", `{"StringEquals": {"s3:ExistingObjectTag/k": "bob"}}`, policy.Deny),
			Entry("the second", `{"StringEquals": {"s3:ExistingObjectTag/k": "alice"}}`, policy.Deny),
			Entry("neither", `{"StringEquals": {"s3:ExistingObjectTag/k": "carol"}}`, policy.Pass),
		)
	}
})
