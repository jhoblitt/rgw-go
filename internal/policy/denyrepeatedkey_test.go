package policy_test

import (
	"encoding/json"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// A key that holds several values, as a stored tag set that names a key twice
// gives one: radosgw's typed operators read one value, env.find's, which on
// Squid is the value added last and on Tentacle the first while the
// environment is small, and its negated string and ARN operators read them
// all, by each release's rule. Amazon S3 holds no such key, as it refuses such
// a tag set, so a Deny's typed or negated operator holds where one value alone
// makes it hold, and an Allow's keeps radosgw's reading.
var _ = Describe("a typed or negated operator over a key holding several values", func() {
	const key = "s3:ExistingObjectTag/level"
	var bucket policy.ARN

	BeforeEach(func() { bucket = s3ARN("b") })

	// holds is whether c holds in a statement of effect over bucket's
	// s3:ListBucket, as Statement.Eval answers.
	holds := func(effect policy.Effect, c policy.Condition, env policy.Env, sem policy.Semantics) bool {
		GinkgoHelper()
		s := policy.Statement{
			Effect: effect, Actions: actionSet(policy.S3ListBucket), Resources: []policy.ARN{bucket},
			Conditions: []policy.Condition{c},
		}
		got := s.Eval(env, nil, policy.S3ListBucket, &bucket, sem)
		Expect(got).To(BeElementOf(effect, policy.Pass), "%+v", c)
		return got == effect
	}

	// Each operator with a key value that makes it hold and one that does not.
	DescribeTable("holds in a Deny for either order of a value that makes it hold and one that does not, and in an Allow as the release reads",
		func(c policy.Condition, hold, fail string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				sem := policy.SemanticsFor(rel)
				for _, vals := range [][2]string{{hold, fail}, {fail, hold}} {
					env := envOf(key, vals[0], key, vals[1])
					read := vals[0]
					if rel == denc.Squid {
						read = vals[1]
					}
					Expect(holds(policy.Deny, c, env, sem)).To(BeTrue(), "a Deny on %v over %v", rel, vals)
					Expect(holds(policy.Allow, c, env, sem)).To(Equal(read == hold), "an Allow on %v over %v reads %q", rel, vals, read)
					Expect(c.Eval(env, sem)).To(Equal(read == hold), "radosgw's evaluation on %v over %v", rel, vals)
				}
				both := envOf(key, fail, key, fail)
				Expect(holds(policy.Deny, c, both, sem)).To(BeFalse(), "a Deny on %v where no value makes it hold", rel)
				Expect(holds(policy.Allow, c, both, sem)).To(BeFalse(), "an Allow on %v where no value makes it hold", rel)
			}
		},
		Entry("NumericGreaterThan", cond(policy.OpNumericGreaterThan, key, "5"), "9", "1"),
		Entry("NumericGreaterThanEquals", cond(policy.OpNumericGreaterThanEquals, key, "5"), "5", "4"),
		Entry("NumericLessThan", cond(policy.OpNumericLessThan, key, "5"), "1", "9"),
		Entry("NumericLessThanEquals", cond(policy.OpNumericLessThanEquals, key, "5"), "5", "6"),
		Entry("NumericEquals", cond(policy.OpNumericEquals, key, "5"), "5", "6"),
		Entry("NumericNotEquals", cond(policy.OpNumericNotEquals, key, "5"), "6", "5"),
		Entry("DateGreaterThan", cond(policy.OpDateGreaterThan, key, "2025-01-01T00:00:00Z"), "2026-01-01T00:00:00Z", "2024-01-01T00:00:00Z"),
		Entry("DateGreaterThanEquals", cond(policy.OpDateGreaterThanEquals, key, "2025-01-01T00:00:00Z"), "2025-01-01T00:00:00Z", "2024-01-01T00:00:00Z"),
		Entry("DateLessThan", cond(policy.OpDateLessThan, key, "2025-01-01T00:00:00Z"), "2024-01-01T00:00:00Z", "2026-01-01T00:00:00Z"),
		Entry("DateLessThanEquals", cond(policy.OpDateLessThanEquals, key, "2025-01-01T00:00:00Z"), "2025-01-01T00:00:00Z", "2026-01-01T00:00:00Z"),
		Entry("DateEquals", cond(policy.OpDateEquals, key, "2025-01-01T00:00:00Z"), "2025-01-01T00:00:00Z", "2024-01-01T00:00:00Z"),
		Entry("DateNotEquals", cond(policy.OpDateNotEquals, key, "2025-01-01T00:00:00Z"), "2024-01-01T00:00:00Z", "2025-01-01T00:00:00Z"),
		Entry("Bool", cond(policy.OpBool, key, "true"), "true", "false"),
		Entry("BinaryEquals", cond(policy.OpBinaryEquals, key, "aGk="), "aGk=", "aG8="),
		Entry("IpAddress", cond(policy.OpIPAddress, key, "10.0.0.0/8"), "10.1.1.1", "192.168.1.1"),
		Entry("NotIpAddress", cond(policy.OpNotIPAddress, key, "10.0.0.0/8"), "192.168.1.1", "10.1.1.1"),
		Entry("NumericGreaterThan beside a value that does not convert", cond(policy.OpNumericGreaterThan, key, "5"), "9", "x"),
		Entry("NumericGreaterThanIfExists", ifExists(cond(policy.OpNumericGreaterThan, key, "5")), "9", "1"),
	)

	// A negated string or ARN operator compares every value of the key:
	// Squid's holds where some pair differs, Tentacle's only where no value
	// matches. A Deny holds where one value alone makes it hold.
	DescribeTable("holds a negated string or ARN operator in a Deny for either order of a value that matches and one that does not, and in an Allow as the release does",
		func(c policy.Condition, match, differ string) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				sem := policy.SemanticsFor(rel)
				for _, vals := range [][2]string{{match, differ}, {differ, match}} {
					env := envOf(key, vals[0], key, vals[1])
					Expect(holds(policy.Deny, c, env, sem)).To(BeTrue(), "a Deny on %v over %v", rel, vals)
					Expect(holds(policy.Allow, c, env, sem)).To(Equal(rel == denc.Squid), "an Allow on %v over %v", rel, vals)
					Expect(c.Eval(env, sem)).To(Equal(rel == denc.Squid), "radosgw's evaluation on %v over %v", rel, vals)
				}
				both := envOf(key, match, key, match)
				Expect(holds(policy.Deny, c, both, sem)).To(BeFalse(), "a Deny on %v where every value matches", rel)
				Expect(holds(policy.Allow, c, both, sem)).To(BeFalse(), "an Allow on %v where every value matches", rel)
				neither := envOf(key, differ, key, differ)
				Expect(holds(policy.Deny, c, neither, sem)).To(BeTrue(), "a Deny on %v where no value matches", rel)
				Expect(holds(policy.Allow, c, neither, sem)).To(BeTrue(), "an Allow on %v where no value matches", rel)
			}
		},
		Entry("StringNotEquals", cond(policy.OpStringNotEquals, key, "approved"), "approved", "draft"),
		Entry("StringNotEqualsIgnoreCase", cond(policy.OpStringNotEqualsIgnoreCase, key, "approved"), "APPROVED", "draft"),
		Entry("StringNotLike", cond(policy.OpStringNotLike, key, "appr*"), "approved", "draft"),
		Entry("ArnNotEquals", cond(policy.OpArnNotEquals, key, "arn:aws:s3:::a"), "arn:aws:s3:::a", "arn:aws:s3:::b"),
		Entry("ArnNotLike", cond(policy.OpArnNotLike, key, "arn:aws:s3:::a*"), "arn:aws:s3:::ab", "arn:aws:s3:::b"),
		Entry("StringNotEqualsIfExists", ifExists(cond(policy.OpStringNotEquals, key, "approved")), "approved", "draft"),
	)

	It("holds a negated string operator over two condition values in a Deny only where one value matches neither, but on Squid as radosgw does", func() {
		c := cond(policy.OpStringNotEquals, key, "approved", "released")
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			sem := policy.SemanticsFor(rel)
			squid := rel == denc.Squid
			for _, vals := range [][2]string{{"approved", "draft"}, {"draft", "released"}} {
				env := envOf(key, vals[0], key, vals[1])
				Expect(holds(policy.Deny, c, env, sem)).To(BeTrue(), "a Deny on %v over %v", rel, vals)
				Expect(holds(policy.Allow, c, env, sem)).To(Equal(squid), "an Allow on %v over %v", rel, vals)
			}
			// Each value matches one condition value. Squid's radosgw holds
			// where some pair differs, which a Deny keeps.
			env := envOf(key, "approved", key, "released")
			Expect(holds(policy.Deny, c, env, sem)).To(Equal(squid), "a Deny on %v where each value matches one", rel)
			Expect(holds(policy.Allow, c, env, sem)).To(Equal(squid), "an Allow on %v where each value matches one", rel)
		}
	})

	// A negated operator whose values name a policy variable: a Deny reads
	// Amazon S3's substitution of the variable, one value of the key at a
	// time, as it reads a literal. radosgw's runtime reading takes a key from
	// the last value, which it does not find for the runtime forms (unfound),
	// so Squid's orrible over no value is false and Tentacle's multimap_none
	// true whatever the key holds. The last entry is no runtime form, and
	// radosgw reads its value as a literal pattern, which every value of that
	// entry matches.
	DescribeTable("holds a negated operator naming a policy variable in a Deny for either order of a value that matches and one that does not, and in an Allow as radosgw does for a variable in its key's case",
		func(op string, values []string, match, differ string, unfound bool) {
			const owner = "s3:ExistingObjectTag/owner"
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				sem := policy.SemanticsFor(rel)
				vals, err := json.Marshal(values)
				Expect(err).NotTo(HaveOccurred())
				text := `{"Version": "2012-10-17", "Statement": {"Effect": "Deny", "Principal": "*", "Action": "s3:ListBucket",` +
					` "Resource": "arn:aws:s3:::b", "Condition": {"` + op + `": {"` + owner + `": ` + string(vals) + `}}}}`
				c := mustParse(text, parseOpts(rel)).Statements[0].Conditions[0]
				envFor := func(vs ...string) policy.Env {
					kv := []string{"aws:username", "bob"}
					for _, v := range vs {
						kv = append(kv, owner, v)
					}
					return envOf(kv...)
				}
				radosgw := rel == denc.Tentacle && unfound
				// A variable in another case than its key's needs Amazon S3's
				// answer too, which has none for several values.
				otherCase := strings.Contains(values[0], "AWS:USERNAME")
				for _, vs := range [][]string{{match, differ}, {differ, match}, {differ}} {
					env := envFor(vs...)
					Expect(holds(policy.Deny, c, env, sem)).To(BeTrue(), "a Deny on %v over %v", rel, vs)
					Expect(holds(policy.Allow, c, env, sem)).To(Equal(radosgw && (!otherCase || len(vs) == 1)), "an Allow on %v over %v", rel, vs)
				}
				env := envFor(match)
				Expect(holds(policy.Deny, c, env, sem)).To(Equal(radosgw), "a Deny on %v over the matching value alone", rel)
				Expect(holds(policy.Allow, c, env, sem)).To(Equal(radosgw && !otherCase), "an Allow on %v over the matching value alone", rel)
			}
		},
		Entry("a variable and a literal", "StringNotEquals", []string{"${aws:username}", "admin"}, "bob", "carol", true),
		Entry("a variable and a literal, ignoring case", "StringNotEqualsIgnoreCase", []string{"${aws:username}", "admin"}, "BOB", "carol", true),
		Entry("a variable and a literal, as a pattern", "StringNotLike", []string{"${aws:username}", "admin"}, "bob", "carol", true),
		Entry("the variable in upper case", "StringNotEquals", []string{"${AWS:USERNAME}"}, "bob", "carol", true),
		Entry("the variable in upper case, ignoring case", "StringNotEqualsIgnoreCase", []string{"${AWS:USERNAME}"}, "BOB", "carol", true),
		Entry("the variable in upper case, as a pattern", "StringNotLike", []string{"${AWS:USERNAME}"}, "bob", "carol", true),
		Entry("the variable with a default", "StringNotEquals", []string{"${aws:username, 'nobody'}"}, "bob", "carol", true),
		Entry("a stored value holding the variable's text", "StringNotLike", []string{"*${aws:username}*"},
			"bob${aws:username}", "x${aws:username}", false),
	)

	It("holds in a Deny for a value radosgw's Tentacle reads only once the environment is large", func() {
		tentacle := policy.SemanticsFor(denc.Tentacle)
		c := cond(policy.OpNumericGreaterThan, key, "5")
		// Past 20 pairs Tentacle links a new value before the key's first, so
		// it reads the value added last there.
		env := envOf(append([]string{key, "9"}, fillers(20)...)...)
		env.Add(key, "1")
		Expect(c.Eval(env, tentacle)).To(BeFalse(), "radosgw's Tentacle reads 1")
		Expect(holds(policy.Allow, c, env, tentacle)).To(BeFalse())
		Expect(holds(policy.Deny, c, env, tentacle)).To(BeTrue())
	})

	It("holds in a Deny over the key in another case whatever value either spelling holds", func() {
		c := cond(policy.OpNumericGreaterThan, "s3:ExistingObjectTag/Level", "5")
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			sem := policy.SemanticsFor(rel)
			for _, vals := range [][2]string{{"9", "1"}, {"1", "9"}, {"1", "2"}} {
				env := envOf(key, vals[0], key, vals[1])
				Expect(holds(policy.Deny, c, env, sem)).To(BeTrue(), "a Deny on %v over %v", rel, vals)
				Expect(holds(policy.Allow, c, env, sem)).To(BeFalse(), "an Allow on %v over %v, which radosgw finds no key for", rel, vals)
			}
		}
	})

	It("leaves a key holding one value to radosgw's evaluation in either effect", func() {
		c := cond(policy.OpNumericGreaterThan, key, "5")
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			sem := policy.SemanticsFor(rel)
			for v, want := range map[string]bool{"9": true, "1": false, "x": false} {
				env := envOf(key, v)
				Expect(holds(policy.Deny, c, env, sem)).To(Equal(want), "a Deny on %v over %q", rel, v)
				Expect(holds(policy.Allow, c, env, sem)).To(Equal(want), "an Allow on %v over %q", rel, v)
			}
		}
	})
})
