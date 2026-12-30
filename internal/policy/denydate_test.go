package policy_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

var denyDateNow = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// denyDateOperators are the Date operators; holds takes the sign of the request's
// time against the policy's.
var denyDateOperators = []struct {
	op    policy.Operator
	holds func(sign int) bool
}{
	{policy.OpDateEquals, func(sign int) bool { return sign == 0 }},
	{policy.OpDateNotEquals, func(sign int) bool { return sign != 0 }},
	{policy.OpDateLessThan, func(sign int) bool { return sign < 0 }},
	{policy.OpDateLessThanEquals, func(sign int) bool { return sign <= 0 }},
	{policy.OpDateGreaterThan, func(sign int) bool { return sign > 0 }},
	{policy.OpDateGreaterThanEquals, func(sign int) bool { return sign >= 0 }},
}

// radosgw converts a time that ends in an upper-case Z alone, and skips any
// other (docs/ceph-upstream-bugs.md, "radosgw's date conditions read no UTC
// offset"), so a Deny written with an offset never held.
var _ = Describe("a Date condition", func() {
	// written is t in each W3C form of a date and time; +14:00's clock face is
	// ahead of now for an instant hours behind it.
	written := func(t time.Time) []string {
		var forms []string
		for _, layout := range []string{"2006-01-02T15:04Z07:00", "2006-01-02T15:04:05Z07:00", "2006-01-02T15:04:05.00Z07:00"} {
			for _, hours := range []int{-5, 14} {
				forms = append(forms, t.In(time.FixedZone("", hours*3600)).Format(layout))
			}
			utc := t.UTC().Format(layout)
			forms = append(forms, utc, utc[:len(utc)-1]+"+00:00")
		}
		return forms
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		sem := policy.SemanticsFor(rel)
		// expect is that c holds in a Deny where deny is set, and in an Allow where
		// radosgw's evaluation and Amazon S3's both hold: amazon is Amazon S3's.
		expect := func(c policy.Condition, env policy.Env, deny, amazon bool) {
			GinkgoHelper()
			Expect(c.EvalFor(env, sem, policy.Deny)).To(Equal(deny), "%s %s %q of %q, a Deny", c.Op, c.Key, c.Values, env.Lookup(c.Key))
			Expect(c.EvalFor(env, sem, policy.Allow)).To(Equal(amazon && c.Eval(env, sem)), "%s %s %q of %q, an Allow", c.Op, c.Key, c.Values, env.Lookup(c.Key))
		}

		It("reads a time in every W3C form, on "+rel.String(), func() {
			for key, sent := range map[string]string{
				"aws:CurrentTime": "2026-11-20T12:00:00Z", "aws:EpochTime": "1795176000",
				"s3:RequestObjectTag/when": "2026-11-20T12:00:00Z",
			} {
				env := envOf(key, sent)
				for _, o := range denyDateOperators {
					for sign, t := range map[int]time.Time{1: denyDateNow.Add(-3 * time.Hour), 0: denyDateNow, -1: denyDateNow.Add(3 * time.Hour)} {
						for _, value := range written(t) {
							// radosgw holds DateNotEquals over a value it skips.
							skipped := o.op == policy.OpDateNotEquals && value[len(value)-1] != 'Z'
							expect(cond(o.op, key, value), env, o.holds(sign) || skipped, o.holds(sign))
						}
					}
				}
			}
		})

		It("reads a key's value written with an offset, on "+rel.String(), func() {
			const key = "s3:RequestObjectTag/when"
			for _, o := range denyDateOperators {
				for sign, t := range map[int]time.Time{1: denyDateNow.Add(3 * time.Hour), 0: denyDateNow, -1: denyDateNow.Add(-3 * time.Hour)} {
					for _, sent := range written(t) {
						expect(cond(o.op, key, "2026-11-20T12:00:00Z"), envOf(key, sent), o.holds(sign), o.holds(sign))
						// The key in another case, which was so before.
						expect(cond(o.op, "S3:RequestObjectTag/When", "2026-11-20T12:00:00Z"), envOf(key, sent), o.holds(sign), o.holds(sign))
					}
				}
			}
		})

		It("holds in an Allow under DateNotEquals at every instant but the one an offset names, on "+rel.String(), func() {
			for _, value := range written(denyDateNow) {
				c := cond(policy.OpDateNotEquals, "aws:CurrentTime", value)
				for sent, holds := range map[string]bool{"2026-11-20T12:00:00Z": false, "2026-11-20T12:00:01Z": true, "2026-11-20T11:59:59Z": true} {
					Expect(c.EvalFor(envOf("aws:CurrentTime", sent), sem, policy.Allow)).To(Equal(holds), "%s at %s", value, sent)
				}
			}
		})

		It("holds in a Deny by one value that can be read, wherever others that cannot stand, on "+rel.String(), func() {
			env := envOf("aws:CurrentTime", "2026-11-20T12:00:00Z")
			for op, value := range map[policy.Operator]string{
				policy.OpDateEquals:            "2026-11-20T21:00:00+09:00",
				policy.OpDateLessThan:          "2026-11-20T12:00:01+00:00",
				policy.OpDateLessThanEquals:    "2026-11-20T12:00:00+00:00",
				policy.OpDateGreaterThan:       "2026-11-20T11:59:59+00:00",
				policy.OpDateGreaterThanEquals: "2026-11-20T12:00:00+00:00",
			} {
				for _, values := range [][]string{{"garbage", value}, {value, "garbage"}, {"", value, "2026-01-01T00:00:00z"}} {
					expect(cond(op, "aws:CurrentTime", values...), env, true, true)
				}
				expect(cond(op, "aws:CurrentTime", "garbage", ""), env, false, false)
			}
		})

		It("holds in a Deny on a key in another case where one value cannot be read and none that can holds, on "+rel.String(), func() {
			for _, c := range []policy.Condition{
				cond(policy.OpDateGreaterThan, "AWS:currenttime", "garbage", "2027-01-01T00:00:00Z"),
				cond(policy.OpDateNotEquals, "AWS:currenttime", "2026-11-20T12:00:00Z", "garbage"),
			} {
				Expect(c.EvalFor(envOf("aws:CurrentTime", "2026-11-20T12:00:00Z"), sem, policy.Deny)).To(BeTrue(), "%s", c.Op)
			}
		})

		It("grants by a value both gateways read, whatever stands beside it, on "+rel.String(), func() {
			c := cond(policy.OpDateGreaterThan, "aws:CurrentTime", "garbage", "2026-01-01T00:00:00Z")
			Expect(c.EvalFor(envOf("aws:CurrentTime", "2026-11-20T12:00:00Z"), sem, policy.Allow)).To(BeTrue())
		})

		It("is settled without its values where the request lacks the key, on "+rel.String(), func() {
			for _, op := range []policy.Operator{policy.OpDateEquals, policy.OpDateNotEquals, policy.OpDateLessThan} {
				c := cond(op, "aws:CurrentTime", "garbage")
				Expect(c.EvalFor(envOf(), sem, policy.Allow)).To(BeFalse(), op.String())
				c.IfExists = true
				Expect(c.EvalFor(envOf(), sem, policy.Allow)).To(BeTrue(), op.String())
			}
		})

		DescribeTable("leaves a Deny to radosgw where no Amazon text settles it, and holds in no Allow there, on "+rel.String(),
			func(op policy.Operator, sent string, values ...string) {
				env := envOf("aws:CurrentTime", sent)
				c := cond(op, "aws:CurrentTime", values...)
				expect(c, env, c.Eval(env, sem), false)
			},
			Entry("a lower-case t", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", "2026-01-01t00:00:00Z"),
			Entry("a lower-case z", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", "2026-01-01T00:00:00z"),
			Entry("a lower-case t in the key's value", policy.OpDateLessThan, "2026-11-20t12:00:00Z", "2027-01-01T00:00:00Z"),
			Entry("no value", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z"),
			Entry("a value in no form under DateNotEquals", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", "x"),
			Entry("a lower-case z under DateNotEquals", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", "2026-01-01T00:00:00z"),
			Entry("a value in no form under DateNotEquals, beside another instant", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", "2026-01-01T00:00:00Z", "x"),
			Entry("a value in no form under DateNotEquals, beside the instant with an offset", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", "x", "2026-11-20T12:00:00+00:00"),
			Entry("a day that does not exist, which radosgw rolls over", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", "2026-02-30T00:00:00Z"),
			Entry("a day that does not exist, in the key's value", policy.OpDateGreaterThan, "2026-02-30T00:00:00Z", "2026-01-01T00:00:00Z"),
		)

		// radosgw is radosgw's own answer for an Allow, and allow the answer.
		DescribeTable("holds in an Allow by the kind of each date, on "+rel.String(),
			func(operator policy.Operator, sent string, values []string, radosgw, allow bool) {
				env := envOf("aws:CurrentTime", sent)
				c := cond(operator, "aws:CurrentTime", values...)
				Expect(c.Eval(env, sem)).To(Equal(radosgw), "radosgw's")
				Expect(c.EvalFor(env, sem, policy.Allow)).To(Equal(allow))
			},
			// One instant: both readings.
			Entry("Z, before", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"2026-11-20T11:59:59Z"}, true, true),
			Entry("Z, another instant, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11-20T11:59:59Z"}, true, true),
			Entry("Z, the instant, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11-20T12:00:00Z"}, false, false),
			Entry("an offset, which radosgw skips", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"2026-01-01T00:00:00+00:00"}, false, false),
			Entry("an offset, another instant, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11-20T12:00:00+09:00"}, true, true),
			Entry("an offset, the instant, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11-20T21:00:00+09:00"}, true, false),
			Entry("an offset, the instant, negated, beside another", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11-20T21:00:00+09:00", "2026-01-01T00:00:00Z"}, true, false),
			Entry("epoch seconds", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"1700000000"}, true, true),
			Entry("epoch seconds, the instant, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"1795176000"}, false, false),
			Entry("a year that radosgw wraps", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"2600-01-01T00:00:00Z"}, true, false),
			Entry("a year that radosgw wraps, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2600-01-01T00:00:00Z"}, true, true),
			Entry("a year that radosgw wraps, in the key's value", policy.OpDateLessThan, "2600-01-01T00:00:00Z", []string{"2026-11-20T12:00:00Z"}, true, false),
			// Nothing Amazon S3 reads: no grant.
			Entry("30 February", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"2026-02-30T00:00:00Z"}, true, false),
			Entry("30 February, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-02-30T00:00:00Z"}, true, false),
			Entry("second 60", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"2026-11-20T11:58:60Z"}, true, false),
			Entry("second 60, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11-20T11:58:60Z"}, true, false),
			Entry("no zone, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-01-01T00:00:00"}, true, false),
			Entry("a lower-case z, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-01-01T00:00:00z"}, true, false),
			Entry("garbage", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"garbage"}, false, false),
			Entry("garbage, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"garbage"}, true, false),
			Entry("the empty string, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{""}, true, false),
			Entry("a count of seconds in another notation", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"1e9"}, true, false),
			// A date without a time: radosgw's reading alone, its first instant.
			Entry("the date of the request", policy.OpDateGreaterThan, "2026-11-20T00:00:01Z", []string{"2026-11-20"}, true, true),
			Entry("the date after the request's", policy.OpDateLessThan, "2026-11-20T23:59:59Z", []string{"2026-11-21"}, true, true),
			Entry("the date of the request, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11-20"}, true, true),
			Entry("the first instant of a date, negated", policy.OpDateNotEquals, "2026-11-20T00:00:00Z", []string{"2026-11-20"}, false, false),
			Entry("the month of the request", policy.OpDateGreaterThanEquals, "2026-11-01T00:00:00Z", []string{"2026-11"}, true, true),
			Entry("the month of the request, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-11"}, true, true),
			// Four digits: a count of seconds and a year, both.
			Entry("a year beside a date both read", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"2027", "2026-11-19"}, true, true),
			Entry("this year beside another, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2025", "2026"}, true, false),
			Entry("a coming year, whose count has passed, beside a value radosgw alone reads", policy.OpDateLessThan, "2026-11-20T12:00:00Z", []string{"2027", "1e10"}, true, false),
			Entry("the end of a year in the last zone", policy.OpDateGreaterThan, "2026-01-01T11:59:59Z", []string{"2025"}, true, false),
			Entry("past a year in every zone", policy.OpDateGreaterThan, "2026-01-01T14:00:00Z", []string{"2025"}, true, true),
			Entry("a year in the key's value, its own instant", policy.OpDateLessThan, "2026", []string{"2026-11-20T12:00:00Z"}, true, false),
			Entry("a year in the key's value, a later one", policy.OpDateLessThan, "2025", []string{"2026-11-20T12:00:00Z"}, true, true),
			Entry("a year in both", policy.OpDateEquals, "2026", []string{"2026"}, true, false),
			Entry("the year before in both, negated, which some zone shares", policy.OpDateNotEquals, "2026", []string{"2025"}, true, false),
			Entry("two years in both, negated", policy.OpDateNotEquals, "2026", []string{"2024"}, true, true),
			Entry("a date in the key's value", policy.OpDateLessThan, "2026-11-20", []string{"2026-11-20T00:00:01Z"}, true, true),
			Entry("a date beside garbage", policy.OpDateGreaterThan, "2026-11-20T12:00:00Z", []string{"garbage", "2026-11-20"}, true, true),
			Entry("a date beside garbage, negated", policy.OpDateNotEquals, "2026-11-20T12:00:00Z", []string{"2026-01-01", "garbage"}, true, false),
		)

		DescribeTable("holds in an Allow on four digits alone as a count of seconds and as a year, on "+rel.String(),
			// radosgw is its own answer, the count's, for each of the years.
			func(operator policy.Operator, radosgw, past, this, future bool) {
				env := envOf("aws:CurrentTime", "2026-11-20T12:00:00Z")
				for year, allow := range map[string]bool{"2025": past, "2026": this, "2027": future} {
					c := cond(operator, "aws:CurrentTime", year)
					for _, exists := range []bool{false, true} {
						c.IfExists = exists
						Expect(c.Eval(env, sem)).To(Equal(radosgw), "radosgw's, %s, IfExists %t", year, exists)
						Expect(c.EvalFor(env, sem, policy.Allow)).To(Equal(allow), "%s, IfExists %t", year, exists)
						Expect(c.EvalFor(envOf(), sem, policy.Allow)).To(Equal(exists), "without the key, %s, IfExists %t", year, exists)
					}
				}
			},
			Entry("DateGreaterThan", policy.OpDateGreaterThan, true, true, false, false),
			Entry("DateGreaterThanEquals", policy.OpDateGreaterThanEquals, true, true, false, false),
			Entry("DateLessThan", policy.OpDateLessThan, false, false, false, false),
			Entry("DateLessThanEquals", policy.OpDateLessThanEquals, false, false, false, false),
			Entry("DateEquals", policy.OpDateEquals, false, false, false, false),
			Entry("DateNotEquals", policy.OpDateNotEquals, true, true, false, true),
		)

		It("grants nothing by a list Amazon S3 does not read whole, for a key the request sends in another case, on "+rel.String(), func() {
			c := cond(policy.OpDateGreaterThan, "AWS:currenttime", "2026-01-01T00:00:00Z", "garbage")
			c.IfExists = true
			env := envOf("aws:CurrentTime", "2026-11-20T12:00:00Z")
			Expect(c.EvalFor(env, sem, policy.Allow)).To(BeFalse())
			c.Values = c.Values[:1]
			Expect(c.EvalFor(env, sem, policy.Allow)).To(BeTrue())
		})

		It("reads epoch seconds and a date long past in both effects, on "+rel.String(), func() {
			for _, value := range []string{"1700000000", "2020-01-01"} {
				expect(cond(policy.OpDateGreaterThan, "aws:CurrentTime", value), envOf("aws:CurrentTime", "2026-11-20T12:00:00Z"), true, true)
			}
		})

		It("holds on no lower-case t or z, on "+rel.String(), func() {
			for _, value := range []string{"2026-01-01t00:00:00Z", "2026-01-01T00:00:00z", "2026-01-01t00:00:00z"} {
				expect(cond(policy.OpDateGreaterThan, "aws:CurrentTime", value), envOf("aws:CurrentTime", "2026-11-20T12:00:00Z"), false, false)
			}
		})

		It("leaves a key of several values to radosgw, on "+rel.String(), func() {
			const key = "s3:RequestObjectTag/when"
			expect(cond(policy.OpDateGreaterThan, key, "2026-01-01T00:00:00+00:00"),
				envOf(key, "2026-11-20T12:00:00Z", key, "2027-11-20T12:00:00Z"), false, false)
		})
	}
})
