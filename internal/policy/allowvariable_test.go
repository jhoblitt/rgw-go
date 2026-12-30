package policy_test

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// radosgw compares the key with the values of the variable its last value
// names, in place of every value of the condition, and reads no variable inside
// a longer text or with a default.
var _ = Describe("a condition that lists a policy variable", func() {
	DescribeTable("holds in an Allow only where Amazon S3 reads it so, and in a Deny where either does, on both releases",
		func(op string, values, sent []string, deny, allow bool) {
			vals, err := json.Marshal(values)
			Expect(err).NotTo(HaveOccurred())
			obj := s3ARN("b/k")
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				for effect, holds := range map[policy.Effect]bool{policy.Deny: deny, policy.Allow: allow} {
					p := mustParse(`{"Version": "2012-10-17", "Statement": [{"Effect": "`+effect.String()+`", "Principal": "*", "Action": "s3:GetObject",`+
						` "Resource": "arn:aws:s3:::b/*", "Condition": {"`+op+`": {"k": `+string(vals)+`}}}]}`, parseOpts(rel))
					want := policy.Pass
					if holds {
						want = effect
					}
					Expect(p.Eval(envOf(sent...), nil, policy.S3GetObject, &obj, policy.SemanticsFor(rel))).To(Equal(want), "%s on %s", effect, rel)
				}
			}
		},
		Entry("a literal it names, beside the variable", "StringNotEquals", []string{"admin", "${v}"}, []string{"k", "admin", "v", "bob"}, true, false),
		Entry("the variable's value, beside a literal", "StringNotEquals", []string{"admin", "${v}"}, []string{"k", "bob", "v", "bob"}, false, false),
		Entry("neither", "StringNotEquals", []string{"admin", "${v}"}, []string{"k", "carol", "v", "bob"}, true, true),
		Entry("the variable's value, the variable first", "StringNotEquals", []string{"${v}", "admin"}, []string{"k", "bob", "v", "bob"}, true, false),
		Entry("the last literal, the variable first", "StringNotEquals", []string{"${v}", "admin"}, []string{"k", "admin", "v", "bob"}, true, false),
		Entry("neither, the variable first", "StringNotEquals", []string{"${v}", "admin"}, []string{"k", "carol", "v", "bob"}, true, true),
		Entry("the first of two variables", "StringNotEquals", []string{"${v}", "${w}"}, []string{"k", "bob", "v", "bob", "w", "dan"}, true, false),
		Entry("a literal, ignoring case", "StringNotEqualsIgnoreCase", []string{"Admin", "${v}"}, []string{"k", "aDMIN", "v", "bob"}, true, false),
		Entry("a literal pattern", "StringNotLike", []string{"adm*", "${v}"}, []string{"k", "admin", "v", "bob"}, true, false),
		Entry("a literal ARN", "ArnNotLike", []string{"arn:aws:s3:::a*", "${v}"}, []string{"k", "arn:aws:s3:::ab", "v", "arn:aws:s3:::b"}, true, false),
		Entry("neither ARN", "ArnNotEquals", []string{"arn:aws:s3:::a", "${v}"}, []string{"k", "arn:aws:s3:::c", "v", "arn:aws:s3:::b"}, true, true),
		Entry("a literal, IfExists", "StringNotEqualsIfExists", []string{"admin", "${v}"}, []string{"k", "admin", "v", "bob"}, true, false),
		Entry("no key, IfExists", "StringNotEqualsIfExists", []string{"admin", "${v}"}, nil, true, true),

		Entry("a literal, the variable without a value", "StringNotEquals", []string{"admin", "${v}"}, []string{"k", "admin"}, true, false),
		Entry("another value, the variable without a value", "StringNotEquals", []string{"admin", "${v}"}, []string{"k", "carol"}, true, false),
		Entry("a variable without a value, alone", "StringNotEquals", []string{"${v}"}, []string{"k", "carol"}, true, false),
		Entry("a variable of two values", "StringNotEquals", []string{"${v}"}, []string{"k", "carol", "v", "a", "v", "b"}, true, false),

		Entry("the default of a variable without a value", "StringNotEquals", []string{"${aws:Referer, 'admin'}"}, []string{"k", "admin"}, true, false),
		Entry("another value than the default", "StringNotEquals", []string{"${aws:Referer, 'admin'}"}, []string{"k", "carol"}, true, true),
		Entry("the value of a variable with a default", "StringNotEquals", []string{"${aws:Referer, 'admin'}"}, []string{"k", "bob", "aws:Referer", "bob"}, true, false),
		Entry("the default of a variable with a value", "StringNotEquals", []string{"${aws:Referer, 'admin'}"}, []string{"k", "admin", "aws:Referer", "bob"}, true, true),

		Entry("a default inside a pattern that Amazon S3 may have a value for", "StringLike", []string{"*${aws:PrincipalAccount, 'x'}*"},
			[]string{"k", "*${aws:PrincipalAccount, 'x'}*"}, true, false),

		Entry("the text a variable stands in", "StringNotLike", []string{"home/${v}/*"}, []string{"k", "home/bob/x", "v", "bob"}, true, false),
		Entry("another text than a variable stands in", "StringNotLike", []string{"home/${v}/*"}, []string{"k", "home/carol/x", "v", "bob"}, true, true),
		Entry("a text whose variable has no value", "StringNotLike", []string{"home/${v}/*"}, []string{"k", "home/carol/x"}, true, false),
		Entry("a character the guide escapes", "StringNotLike", []string{"a${*}"}, []string{"k", "b"}, true, false),
		Entry("a ${ that nothing closes", "StringNotEquals", []string{"a${v"}, []string{"k", "b"}, true, true),

		Entry("the variable's value under a positive operator", "StringEquals", []string{"admin", "${v}"}, []string{"k", "bob", "v", "bob"}, true, true),
		Entry("a literal under a positive operator, which radosgw does not compare", "StringEquals", []string{"admin", "${v}"}, []string{"k", "admin", "v", "bob"}, true, false),
		Entry("a pattern the variable's value holds", "StringLike", []string{"${v}"}, []string{"k", "admin", "v", "*"}, true, false),
		Entry("a pattern the variable's value holds, ForAnyValue", "ForAnyValue:StringLike", []string{"${v}"}, []string{"k", "admin", "v", "*"}, true, false),
		Entry("a pattern the variable's value holds, ForAllValues", "ForAllValues:StringLike", []string{"${v}"}, []string{"k", "admin", "v", "*"}, true, false),
		Entry("an ARN pattern the variable's value holds", "ArnLike", []string{"${v}"}, []string{"k", "arn:aws:s3:::ab", "v", "arn:aws:s3:::*"}, true, false),
		Entry("ForAllValues without the key", "ForAllValues:StringEquals", []string{"${v}"}, nil, true, true),
		Entry("ForAllValues, the variable's value", "ForAllValues:StringEquals", []string{"${v}"}, []string{"k", "bob", "v", "bob"}, true, true),

		Entry("a typed negated operator, which takes no variable", "NumericNotEquals", []string{"1", "${v}"}, []string{"k", "2", "v", "2"}, true, false),
		Entry("a typed operator, which takes no variable", "NumericEquals", []string{"2", "${v}"}, []string{"k", "2"}, true, false),
		Entry("a variable whose key differs by a letter that ASCII does not fold", "StringNotEquals", []string{"${aws:source}"},
			[]string{"k", "s", "aws:source", "x", "aws:\u017fource", "s"}, true, false),
		Entry("Null, which takes no variable", "Null", []string{"${v}"}, nil, true, false),
	)

	DescribeTable("takes a default in an Allow only for a key Amazon S3 is known to have no value for, on both releases",
		func(known bool, keys ...string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				holds := func(env policy.Env, effect policy.Effect, key, operator, value string) bool {
					GinkgoHelper()
					obj := s3ARN("b/k")
					vals, err := json.Marshal(value)
					Expect(err).NotTo(HaveOccurred())
					p := mustParse(`{"Version": "2012-10-17", "Statement": [{"Effect": "`+effect.String()+`", "Principal": "*", "Action": "s3:GetObject",`+
						` "Resource": "arn:aws:s3:::b/*", "Condition": {"`+operator+`": {"`+key+`": `+string(vals)+`}}}]}`, parseOpts(rel))
					return p.Eval(env, nil, policy.S3GetObject, &obj, policy.SemanticsFor(rel)) == effect
				}
				for _, key := range keys {
					for _, operator := range []string{"StringNotEquals", "StringNotLike", "StringNotEqualsIgnoreCase", "StringNotEqualsIfExists"} {
						value := "${" + key + ", 'none'}"
						Expect(holds(envOf("k", "x"), policy.Allow, "k", operator, value)).To(Equal(known), "%s %s on %s", operator, value, rel)
						Expect(holds(envOf("k", "x"), policy.Deny, "k", operator, value)).To(BeTrue(), "a Deny, %s %s on %s", operator, value, rel)
						Expect(holds(envOf("k", "none"), policy.Allow, "k", operator, value)).To(BeFalse(), "the default, %s %s on %s", operator, value, rel)
						Expect(holds(envOf("k", "x", key, "y"), policy.Allow, "k", operator, value)).To(BeTrue(), "a value, %s %s on %s", operator, value, rel)
					}
					Expect(holds(envOf("k", "x"), policy.Allow, "k", "StringNotEquals", "${"+key+"}")).To(BeFalse(), "%s without a default on %s", key, rel)
					Expect(holds(envOf("k", "x"), policy.Allow, "K", "StringNotEqualsIfExists", "${"+key+", 'none'}")).To(Equal(known), "%s, the key in another case on %s", key, rel)
				}
				// A key the request holds empty for a header it does not send is absent.
				env := envOf("k", "x", "s3:x-amz-acl", "")
				env.MarkUnsent("s3:x-amz-acl")
				Expect(holds(env, policy.Allow, "k", "StringNotEquals", "${s3:x-amz-acl, 'none'}")).To(BeTrue(), "s3:x-amz-acl on %s", rel)
			}
		},
		Entry("the request's and the requester's own", true, "aws:Referer", "AWS:referer", "aws:UserAgent", "aws:username", "rgw:subuser", "aws:PrincipalTag/team",
			"aws:principaltag/x", "s3:prefix", "s3:delimiter"),
		Entry("those Amazon S3 may set", false, "aws:PrincipalAccount", "AWS:principalaccount", "aws:PrincipalArn", "aws:ResourceAccount", "aws:RequestedRegion",
			"aws:PrincipalOrgID", "aws:PrincipalIsAWSService", "aws:ViaAWSService", "aws:SourceIp", "aws:userid", "aws:PrincipalTag", "aws:PrincipalTag/", "s3:authType",
			"s3:signatureversion", "s3:TlsVersion", "s3:VersionId", "s3:x-amz-acl", "s3:ExistingObjectTag/x", "s3:RequestObjectTag/x", "aws:refererx"),
	)

	It("takes no other key's default in an Allow for a write that names no ACL, on both releases", func() {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			for value, holds := range map[string]bool{
				"${aws:PrincipalAccount, 'x'}": false, "${s3:x-amz-grant-read, 'x'}": false, "${s3:x-amz-acl, 'x'}": true, "${aws:Referer, 'x'}": true,
			} {
				env := envOf("k", "y", "s3:x-amz-acl", "")
				env.MarkUnsent("s3:x-amz-acl")
				c := parsedCondition("StringNotEquals", "k", value)
				Expect(c.EvalFor(env, policy.SemanticsFor(rel), policy.Allow)).To(Equal(holds), "%s on %s", value, rel)
			}
		}
	})

	It("asks for each variable of a value, and of each value, whether its default counts in an Allow, on both releases", func() {
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			for _, values := range [][]string{
				{"${aws:username}${aws:PrincipalAccount, 'x'}"},
				{"${aws:Referer, 'x'}/${aws:PrincipalAccount, 'x'}"},
				{"${aws:Referer, 'x'}", "${aws:PrincipalAccount, 'x'}"},
				{"${aws:PrincipalAccount, 'x'}", "${aws:username}"},
			} {
				env := envOf("k", "y", "aws:username", "bob")
				Expect(parsedCondition("StringNotEquals", "k", values...).EvalFor(env, policy.SemanticsFor(rel), policy.Allow)).To(BeFalse(), "%q on %s", values, rel)
			}
			env := envOf("k", "y", "aws:username", "bob")
			c := parsedCondition("StringNotEquals", "k", "${aws:username}/${aws:Referer, 'x'}")
			Expect(c.EvalFor(env, policy.SemanticsFor(rel), policy.Allow)).To(BeTrue(), rel.String())
		}
	})
})
