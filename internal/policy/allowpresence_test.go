package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// An Allow's condition on a key radosgw adds empty for a header the request
// does not send holds where radosgw's evaluation of the empty value does and
// the condition also holds on the key's absence, as the IAM User Guide reads
// it.
var _ = Describe("an Allow's condition on a key marked unsent", func() {
	const key = "s3:x-amz-acl"
	marked := func(kv ...string) policy.Env {
		e := envOf(append([]string{key, ""}, kv...)...)
		e.MarkUnsent(key)
		return e
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		sem := policy.SemanticsFor(rel)
		DescribeTable("on "+rel.String(),
			// before is radosgw's answer, which the empty value gives.
			func(c policy.Condition, before, want bool) {
				env := marked("aws:username", "", "aws:Referer", "r")
				Expect(c.Eval(env, sem)).To(Equal(before), "radosgw's evaluation")
				Expect(c.EvalFor(env, sem, policy.Allow)).To(Equal(want), "an Allow's")
				Expect(c.EvalFor(env, sem, policy.Pass)).To(Equal(before), "a Pass's")
			},
			Entry("StringLike *", cond(policy.OpStringLike, key, "*"), true, false),
			Entry("StringEquals the empty string", cond(policy.OpStringEquals, key, ""), true, false),
			Entry("StringEqualsIgnoreCase the empty string", cond(policy.OpStringEqualsIgnoreCase, key, ""), true, false),
			Entry("ForAnyValue:StringLike *", cond(policy.OpForAnyValueStringLike, key, "*"), true, false),
			Entry("ForAnyValue:StringEquals the empty string", cond(policy.OpForAnyValueStringEquals, key, ""), true, false),
			Entry("ForAnyValue:StringEqualsIgnoreCase the empty string", cond(policy.OpForAnyValueStringEqualsIgnoreCase, key, ""), true, false),
			Entry("Bool false", cond(policy.OpBool, key, "false"), true, false),
			Entry("StringLikeIfExists *", ifExists(cond(policy.OpStringLike, key, "*")), true, true),
			Entry("ForAllValues:StringLike *", cond(policy.OpForAllValuesStringLike, key, "*"), true, true),
			Entry("ForAllValues:StringEquals the empty string", cond(policy.OpForAllValuesStringEquals, key, ""), true, true),
			Entry("ForAllValues:StringEqualsIgnoreCase the empty string", cond(policy.OpForAllValuesStringEqualsIgnoreCase, key, ""), true, true),
			Entry("StringNotEquals", cond(policy.OpStringNotEquals, key, "public-read"), true, true),
			Entry("StringNotEqualsIgnoreCase", cond(policy.OpStringNotEqualsIgnoreCase, key, "public-read"), true, true),
			Entry("StringNotLike", cond(policy.OpStringNotLike, key, "public-*"), true, true),
			Entry("ArnNotLike", cond(policy.OpArnNotLike, key, "arn:aws:s3:::b"), true, true),
			Entry("ArnNotEquals", cond(policy.OpArnNotEquals, key, "arn:aws:s3:::b"), true, true),
			Entry("StringNotEquals the empty string, which radosgw refuses", cond(policy.OpStringNotEquals, key, ""), false, false),
			Entry("StringEqualsIfExists another value, which radosgw refuses", ifExists(cond(policy.OpStringEquals, key, "private")), false, false),

			// The key named by a policy variable: with no value for it, the
			// variable matches nothing.
			Entry("StringEquals a variable naming it", runtime(cond(policy.OpStringEquals, "aws:username", "${s3:x-amz-acl}")), true, false),
			Entry("StringNotEquals a variable naming it", runtime(cond(policy.OpStringNotEquals, "aws:Referer", "${s3:x-amz-acl}")), true, false),
			Entry("StringEquals a variable naming another key", runtime(cond(policy.OpStringEquals, "aws:username", "${aws:username}")), true, true),
			Entry("a typed operator, which takes no variable", runtime(cond(policy.OpBool, "aws:Referer", "${s3:x-amz-acl}")), true, false),
		)

		It("needs Null's values to ask for both the key's presence and its absence, which none do, on "+rel.String(), func() {
			for _, vals := range [][]string{{"false"}, {"true"}, {"true", "false"}, {"FALSE"}, {"0"}, {""}, {}} {
				Expect(cond(policy.OpNull, key, vals...).EvalFor(marked(), sem, policy.Allow)).To(BeFalse(), "%q", vals)
			}
		})

		It("holds no operator over an empty value list, for which the guide gives no answer, on "+rel.String(), func() {
			for op := policy.OpStringEquals; op <= policy.OpNull; op++ {
				for _, c := range []policy.Condition{cond(op, key), ifExists(cond(op, key))} {
					Expect(c.EvalFor(marked(), sem, policy.Allow)).To(BeFalse(), "%+v", c)
				}
			}
		})

		It("reads the key under another spelling as absent too, on "+rel.String(), func() {
			for _, c := range []policy.Condition{
				cond(policy.OpNull, "S3:X-Amz-Acl", "true"),
				ifExists(cond(policy.OpStringEquals, "S3:X-Amz-Acl", "private")),
				cond(policy.OpForAllValuesStringEquals, "S3:X-Amz-Acl", "private"),
			} {
				Expect(c.EvalFor(marked(), sem, policy.Allow)).To(BeTrue(), "%+v", c)
			}
			Expect(cond(policy.OpStringNotEquals, "S3:X-Amz-Acl", "public-read").EvalFor(marked(), sem, policy.Allow)).
				To(BeFalse(), "radosgw finds no key, on which a negated operator is false")
		})
	}
})
