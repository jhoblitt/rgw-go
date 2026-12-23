package policy_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// radosgw finds a condition's key only as the policy spells it, and Amazon S3
// in any case, so an Allow's condition on a key the request sends in another
// case holds only where radosgw's answer on an absent key and Amazon S3's on
// the key's values both hold.
var _ = Describe("an Allow's condition on a key the request sends in another case", func() {
	const (
		key    = "S3:X-Amz-Acl"
		sent   = "s3:x-amz-acl"
		tagKey = "s3:RequestObjectTag/"
	)
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		sem := policy.SemanticsFor(rel)
		DescribeTable("on "+rel.String(),
			// before is radosgw's answer.
			func(c policy.Condition, before, want bool, kv ...string) {
				env := envOf(append(kv, "aws:username", "alice")...)
				Expect(c.Eval(env, sem)).To(Equal(before), "radosgw's evaluation")
				Expect(c.EvalFor(env, sem, policy.Allow)).To(Equal(want), "an Allow's")
				Expect(c.EvalFor(env, sem, policy.Pass)).To(Equal(before), "a Pass's")
			},
			Entry("Null true", cond(policy.OpNull, key, "true"), true, false, sent, "public-read"),
			Entry("StringEqualsIfExists, its value another", ifExists(cond(policy.OpStringEquals, key, "private")), true, false, sent, "public-read"),
			Entry("StringEqualsIfExists, its value equal", ifExists(cond(policy.OpStringEquals, key, "private")), true, true, sent, "private"),
			Entry("StringEqualsIfExists, the key sent in no case", ifExists(cond(policy.OpStringEquals, key, "private")), true, true),
			Entry("StringNotEqualsIfExists, its value equal", ifExists(cond(policy.OpStringNotEquals, key, "public-read")), true, false, sent, "public-read"),
			Entry("StringNotEqualsIfExists, its value another", ifExists(cond(policy.OpStringNotEquals, key, "public-read")), true, true, sent, "private"),
			Entry("StringLikeIfExists, its value not matching", ifExists(cond(policy.OpStringLike, key, "bucket-*")), true, false, sent, "public-read"),
			Entry("ForAllValues:StringEquals, its value another", cond(policy.OpForAllValuesStringEquals, key, "private"), true, false, sent, "public-read"),
			Entry("ForAllValues:StringEquals, its value equal", cond(policy.OpForAllValuesStringEquals, key, "private"), true, true, sent, "private"),
			Entry("ForAllValues:StringLike, its value not matching", cond(policy.OpForAllValuesStringLike, key, "private"), true, false, sent, "public-read"),
			Entry("NumericLessThanIfExists, its value more", ifExists(cond(policy.OpNumericLessThan, "S3:Max-Keys", "10")), true, false, "s3:max-keys", "50"),
			Entry("NumericLessThanIfExists, its value less", ifExists(cond(policy.OpNumericLessThan, "S3:Max-Keys", "10")), true, true, "s3:max-keys", "5"),
			Entry("NumericLessThanIfExists, its value in no form the guide settles",
				ifExists(cond(policy.OpNumericLessThan, "S3:Max-Keys", "10")), true, false, "s3:max-keys", "0x5"),
			Entry("IpAddressIfExists, its value outside", ifExists(cond(policy.OpIPAddress, "AWS:SourceIP", "10.0.0.0/8")), true, false, "aws:SourceIp", "192.0.2.1"),
			Entry("IpAddressIfExists, its value inside", ifExists(cond(policy.OpIPAddress, "AWS:SourceIP", "10.0.0.0/8")), true, true, "aws:SourceIp", "10.1.1.1"),
			Entry("BoolIfExists, its value the other", ifExists(cond(policy.OpBool, "AWS:SecureTransport", "false")), true, false, "aws:SecureTransport", "true"),
			Entry("ArnLikeIfExists, its value not matching",
				ifExists(cond(policy.OpArnLike, "AWS:SourceArn", "arn:aws:s3:::b/*")), true, false, "aws:SourceArn", "arn:aws:s3:::c/k"),
			// radosgw answers these false on the absent key, whatever Amazon S3's.
			Entry("StringEquals, its value equal", cond(policy.OpStringEquals, key, "private"), false, false, sent, "private"),
			Entry("StringNotEquals, its value another", cond(policy.OpStringNotEquals, key, "public-read"), false, false, sent, "private"),

			// Amazon S3 evaluates one of several spellings, and the guide does
			// not say which.
			Entry("two other spellings, one not equal", ifExists(cond(policy.OpStringEquals, tagKey+"DEPT", "a")), true, false,
				tagKey+"Dept", "a", tagKey+"dept", "b"),
			Entry("two other spellings, each equal", ifExists(cond(policy.OpStringEquals, tagKey+"DEPT", "a")), true, true,
				tagKey+"Dept", "a", tagKey+"dept", "a"),
			Entry("the key as written equal, and another spelling not", cond(policy.OpStringEquals, tagKey+"Dept", "a"), true, false,
				tagKey+"Dept", "a", tagKey+"dept", "b"),
			Entry("the key as written equal, and another spelling too", cond(policy.OpStringEquals, tagKey+"Dept", "a"), true, true,
				tagKey+"Dept", "a", tagKey+"dept", "a"),
			Entry("several values under one other spelling", ifExists(cond(policy.OpStringEquals, tagKey+"Dept", "a")), true, false,
				tagKey+"dept", "a", tagKey+"dept", "a"),

			// The guide does not say how a letter outside ASCII folds.
			Entry("a name that differs in the case of a letter outside ASCII, its value equal",
				ifExists(cond(policy.OpStringEquals, tagKey+"É", "a")), true, false, tagKey+"é", "a"),
			Entry("a name that differs by the Kelvin sign", ifExists(cond(policy.OpStringEquals, tagKey+"\u212a", "a")), true, false, tagKey+"k", "a"),
			Entry("a name simple folding alone makes equal", ifExists(cond(policy.OpStringEquals, tagKey+"\ufb05", "a")), true, false, tagKey+"\ufb06", "a"),
			Entry("a name that differs by a dotless i", ifExists(cond(policy.OpStringEquals, tagKey+"\u0131", "a")), true, false, tagKey+"I", "a"),
			Entry("a name that differs in a letter, not its case", ifExists(cond(policy.OpStringEquals, tagKey+"E", "a")), true, true, tagKey+"é", "b"),
		)

		It("holds under no Null, on "+rel.String(), func() {
			for _, vals := range [][]string{{"true"}, {"false"}, {"true", "false"}, {"1"}, {}} {
				Expect(cond(policy.OpNull, key, vals...).EvalFor(envOf(sent, "private"), sem, policy.Allow)).To(BeFalse(), "%q", vals)
			}
		})
	}

	// BuildEnv marks a key it adds itself, in one spelling. These hold the rule
	// for any environment.
	It("reads a key marked unsent as no spelling the request sends", func() {
		env := envOf("s3:x-amz-acl", "", "S3:X-Amz-Acl", "private")
		env.MarkUnsent("s3:x-amz-acl")
		sem := policy.SemanticsFor(denc.Tentacle)
		Expect(cond(policy.OpStringEquals, "S3:X-Amz-Acl", "private").EvalFor(env, sem, policy.Allow)).To(BeTrue())

		env = envOf("s3:x-amz-acl", "")
		env.MarkUnsent("s3:x-amz-acl")
		c := ifExists(cond(policy.OpStringEquals, "S3:X-Amz-Acl"))
		Expect(c.Eval(env, sem)).To(BeTrue(), "radosgw's evaluation")
		Expect(c.EvalFor(env, sem, policy.Allow)).To(BeFalse(), "the guide reads no empty value list, on an absent key either")
	})

	It("reads as unsent every key marked so", func() {
		env := envOf("s3:x-amz-acl", "", "s3:x-amz-grant-read", ",", "aws:Referer", ",")
		env.MarkUnsent("s3:x-amz-acl")
		env.MarkUnsent("s3:x-amz-grant-read")
		sem := policy.SemanticsFor(denc.Tentacle)
		c := runtime(cond(policy.OpStringEquals, "aws:Referer", "${s3:x-amz-grant-read}"))
		Expect(c.Eval(env, sem)).To(BeTrue(), "radosgw's evaluation")
		Expect(c.EvalFor(env, sem, policy.Allow)).To(BeFalse())
	})

	// Tentacle's negated operators hold over a variable whose key they do not
	// find; Squid's do not.
	DescribeTable("reads a policy variable's key in any case too",
		func(c policy.Condition, want bool, kv ...string) {
			env := envOf(kv...)
			Expect(c.Eval(env, policy.SemanticsFor(denc.Tentacle))).To(BeTrue(), "radosgw's evaluation")
			Expect(c.EvalFor(env, policy.SemanticsFor(denc.Tentacle), policy.Allow)).To(Equal(want), "an Allow's")
			Expect(c.EvalFor(env, policy.SemanticsFor(denc.Squid), policy.Allow)).To(BeFalse(), "an Allow's on Squid")
		},
		Entry("its value the key's", runtime(cond(policy.OpStringNotEquals, "aws:Referer", "${AWS:UserName}")), false, "aws:Referer", "alice", "aws:username", "alice"),
		Entry("its value another", runtime(cond(policy.OpStringNotEquals, "aws:Referer", "${AWS:UserName}")), true, "aws:Referer", "bob", "aws:username", "alice"),
		Entry("its key sent in no case", runtime(cond(policy.OpStringNotEquals, "aws:Referer", "${AWS:UserName}")), true, "aws:Referer", "bob"),
		Entry("its key in the case of a letter outside ASCII, its value another",
			runtime(cond(policy.OpStringNotEquals, "aws:Referer", "${s3:ExistingObjectTag/É}")), false, "aws:Referer", "bob", "s3:ExistingObjectTag/é", "alice"),
		// radosgw reads the last value alone as a variable.
		Entry("named by the last of two values, its value the key's",
			runtime(cond(policy.OpStringNotEquals, "aws:Referer", "zzzz", "${AWS:UserName}")), false, "aws:Referer", "alice", "aws:username", "alice"),
	)

	It("does not hold on a key whose own name folds outside ASCII, whatever the variable's does", func() {
		c := ifExists(runtime(cond(policy.OpStringNotEquals, tagKey+"É", "${AWS:UserName}")))
		env := envOf(tagKey+"é", "bob", "aws:username", "alice")
		sem := policy.SemanticsFor(denc.Tentacle)
		Expect(c.Eval(env, sem)).To(BeTrue(), "radosgw's evaluation")
		Expect(c.EvalFor(env, sem, policy.Allow)).To(BeFalse())
	})

	It("holds an IfExists form on a key sent in no case, whatever the case of the variable's", func() {
		c := ifExists(runtime(cond(policy.OpStringEquals, "aws:Referer", "${AWS:UserName}")))
		Expect(c.EvalFor(envOf("aws:username", "alice"), policy.SemanticsFor(denc.Tentacle), policy.Allow)).To(BeTrue())
	})
})
