package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

var _ = Describe("a condition on a key no radosgw sets", func() {
	const key = policy.RequestObjectTagKeys
	judge := func(rel denc.Release, effect, cond string, env policy.Env) policy.Effect {
		GinkgoHelper()
		obj := s3ARN("b/k")
		p := mustParse(`{"Version": "2012-10-17", "Statement": [{"Effect": "`+effect+`", "Principal": "*",`+
			` "Action": "s3:GetObject", "Resource": "arn:aws:s3:::b/*", "Condition": `+cond+`}]}`, parseOpts(rel))
		return p.Eval(env, nil, policy.S3GetObject, &obj, policy.SemanticsFor(rel))
	}
	// value is the key's, "" where the request has none.
	DescribeTable("has Amazon S3's answer on both releases",
		func(value, cond string, denies, allows bool) {
			env := envOf("aws:username", "alice", "s3:x-amz-acl", "")
			if value != "" {
				env.Add(key, value)
			}
			env.MarkUnsent("s3:x-amz-acl")
			of := func(holds bool, effect policy.Effect) policy.Effect {
				if holds {
					return effect
				}
				return policy.Pass
			}
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				for name, env := range map[string]policy.Env{"as built": env, "a clone": env.Clone()} {
					Expect(judge(rel, "Deny", cond, env)).To(Equal(of(denies, policy.Deny)), "a Deny on %s, %s", rel, name)
					Expect(judge(rel, "Allow", cond, env)).To(Equal(of(allows, policy.Allow)), "an Allow on %s, %s", rel, name)
				}
			}
		},
		Entry("a negated operator, the first value", "a", `{"StringNotEquals": {"`+key+`": ["a", "b"]}}`, false, false),
		Entry("a negated operator, the last value", "b", `{"StringNotEquals": {"`+key+`": ["a", "b"]}}`, false, false),
		Entry("a negated operator, no value", "c", `{"StringNotEquals": {"`+key+`": ["a", "b"]}}`, true, true),
		Entry("a negated operator without the key", "", `{"StringNotEquals": {"`+key+`": ["a", "b"]}}`, true, false),
		Entry("a negated operator, its key in another case", "a", `{"StringNotEquals": {"S3:requestObjectTagkeys": ["a", "b"]}}`, false, false),
		Entry("a negated pattern", "ab", `{"StringNotLike": {"`+key+`": ["b*", "a*"]}}`, false, false),
		Entry("a negated number", "2", `{"NumericNotEquals": {"`+key+`": ["1", "2"]}}`, false, false),
		Entry("a value beside a variable the guide gives no meaning", "c", `{"StringNotEquals": {"`+key+`": ["a", "${*}"]}}`, true, false),
		Entry("a listed value beside a variable", "a", `{"StringNotEquals": {"`+key+`": ["a", "${aws:username}"]}}`, true, false),
		Entry("a value beside a variable, neither", "c", `{"StringNotEquals": {"`+key+`": ["a", "${aws:username}"]}}`, true, true),
		Entry("Null of a key that is there", "a", `{"Null": {"`+key+`": "false"}}`, true, true),
		Entry("Null of a key that is not", "", `{"Null": {"`+key+`": "false"}}`, false, false),
		Entry("Null of a key that is there, its name in another case", "a", `{"Null": {"S3:requestObjectTagkeys": "false"}}`, true, false),
		Entry("Null of a key that is not, its name in another case", "", `{"Null": {"S3:requestObjectTagkeys": "false"}}`, false, false),
		Entry("Null for absence, of a key that is there", "a", `{"Null": {"`+key+`": "true"}}`, false, false),
		Entry("Null for absence, of a key that is not", "", `{"Null": {"`+key+`": "true"}}`, true, true),
	)

	It("leaves the keys radosgw sets on some request to the release", func() {
		for _, key := range []string{"aws:username", "s3:RequestObjectTag/k", "s3:x-amz-server-side-encryption", "s3:x-amz-copy-source"} {
			env := envOf(key, "a")
			cond := `{"StringNotEquals": {"` + key + `": ["a", "b"]}}`
			Expect(judge(denc.Squid, "Allow", cond, env)).To(Equal(policy.Allow), key)
			Expect(judge(denc.Tentacle, "Allow", cond, env)).To(Equal(policy.Pass), key)
			cond = `{"Null": {"` + key + `": "false"}}`
			Expect(judge(denc.Squid, "Allow", cond, env)).To(Equal(policy.Pass), key)
			Expect(judge(denc.Tentacle, "Allow", cond, env)).To(Equal(policy.Allow), key)
			Expect(judge(denc.Squid, "Deny", cond, policy.Env{})).To(Equal(policy.Deny), "%s, which the request lacks", key)
			Expect(judge(denc.Tentacle, "Deny", cond, policy.Env{})).To(Equal(policy.Pass), "%s, which the request lacks", key)
		}
	})
})
