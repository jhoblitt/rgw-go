package policy

import (
	"fmt"
	"math"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// longTag is the name of a tag's key but for its end.
var longTag = "s3:RequestObjectTag/" + strings.Repeat("k", 100)

// valuesDoc is a policy of one statement with one condition, whose values are d
// as many times as size bytes hold.
func valuesDoc(effect string, op Operator, key, d string, size int) string {
	return fmt.Sprintf(`{"Statement":[{"Effect":%q,"Principal":"*","Action":"s3:*","Resource":"*","Condition":{%q:{%q:[%s]}}}]}`,
		effect, op, key, strings.TrimSuffix(strings.Repeat(`"`+d+`",`, size/(len(d)+3)), ","))
}

// resourcesDoc is a policy of one statement whose Resource is a list of size
// bytes, each entry d with its number in place of its %05d.
func resourcesDoc(effect, d string, size int) string {
	var list strings.Builder
	for i := 0; list.Len() < size; i++ {
		fmt.Fprintf(&list, `,"arn:aws:s3:::b/`+d+`"`, i)
	}
	return fmt.Sprintf(`{"Statement":[{"Effect":%q,"Principal":"*","Action":"s3:*","Resource":[%s]}]}`, effect, list.String()[1:])
}

func policyFrom(doc string) *Policy {
	GinkgoHelper()
	p, err := Parse(doc, ParseOptions{Release: bothReleases[0], Context: GinkgoT().Context()})
	Expect(err).NotTo(HaveOccurred())
	return p
}

// evalWithin is p's answer for an unnamed requester of key within b.
func evalWithin(b *Budget, p *Policy, env Env, key string) Effect {
	env.SetBudget(b)
	return p.Eval(env, nil, S3GetObject, new(ObjectARN("", "b", key)), SemanticsFor(bothReleases[0]))
}

var _ = Describe("The budget of a request's matching", func() {
	const kib = 1 << 10

	// No value of any of the conditions matches agent.
	DescribeTable("refuses an evaluation that would take more",
		func(doc func(effect string) string, referer, agent, key string, effects ...string) {
			const steps = 1 << 17
			for _, effect := range effects {
				p := policyFrom(doc(effect))
				var env Env
				env.Add("aws:Referer", referer)
				env.Add("aws:UserAgent", agent)
				b := newBudget(steps)
				Expect(evalWithin(b, p, env, key)).To(Equal(Deny), effect)
				Expect(b.left.Load()).To(BeNumerically(">", -steps), "what %s took past the budget", effect)
				Expect(b.Refused()).To(BeTrue(), effect)
				Expect(b.Refused()).To(BeFalse(), "once for %s", effect)
			}
		},
		func() []TableEntry {
			var entries []TableEntry
			values := func(name string, op Operator, key, d, referer, agent string, effects ...any) {
				doc := func(effect string) string { return valuesDoc(effect, op, key, d, 64*kib) }
				entries = append(entries, Entry(name, slices.Concat([]any{doc, referer, agent, "k"}, effects)...))
			}
			resources := func(name, d string) {
				doc := func(effect string) string { return resourcesDoc(effect, d, 64*kib) }
				entries = append(entries, Entry(name, doc, "", "", strings.Repeat("a", 16000), "Allow", "Deny"))
			}
			a := strings.Repeat("a", 8000)
			const key, other = "aws:UserAgent", "aws:useragent"
			values("a '?' between two stars", OpStringLike, key, "*a?N*", "", a, "Allow", "Deny")
			values("a bracket expression between two stars", OpStringLike, key, "*[a]N*", "", a, "Allow", "Deny")
			values("literals between two stars", OpStringLike, key, "*aN*", "", a, "Allow", "Deny")
			values("an ARN", OpArnLike, key, "a:a:a:a:a:*a?N*", "", "a:a:a:a:a:"+a, "Allow", "Deny")
			resources("resources with a '?' between two stars", "*a?N%05d*")
			resources("resources with a bracket expression between two stars", "*[a]N%05d*")
			resources("resources with literals between two stars", "*aN%05d*")
			entries = append(entries, Entry("a NotResource", func(effect string) string {
				return strings.Replace(resourcesDoc(effect, "*a?N%05d*", 64*kib), `"Resource"`, `"NotResource"`, 1)
			}, "", "", strings.Repeat("a", 16000), "Allow", "Deny"))
			// An Allow does not read a key in another case, nor a variable in a longer
			// value, and a negated operator holds for it at the first value.
			values("a '?' between two stars, the key in another case", OpStringLike, other, "*a?N*", "", a, "Deny")
			values("a '?' that may be half a character", OpStringLike, other, "*a?N*", "", a+"\U0001f600", "Deny")
			values("a '?' between two stars, for a negated operator", OpStringNotLike, key, "*a?N*", "", a, "Deny")
			values("a variable between two stars", OpStringLike, key, "*${aws:Referer}?N*", a[:4000], a, "Deny")
			values("a variable between two stars, the key in another case", OpStringLike, other, "*${aws:Referer}?N*", a[:4000], a, "Deny")
			values("a bracket expression of a variable", OpStringLike, key, "*[${aws:Referer}]N*", a, a, "Deny")
			values("a bracket expression of a variable that never closes", OpStringLike, key, "*[${aws:Referer}", a, a, "Deny")
			values("an ARN, the key in another case", OpArnLike, other, "a:a:a:a:a:*a?N*", "", "a:a:a:a:a:"+a, "Deny")
			values("equality without regard to case", OpStringEqualsIgnoreCase, key, "a${aws:Referer}x", a, a+"ay", "Deny")
			values("equality without regard to case, the key in another", OpStringEqualsIgnoreCase, other, "a${aws:Referer}x", a, a+"ay", "Deny")
			values("equality without regard to case outside ASCII", OpStringEqualsIgnoreCase, other, "\u00e9${aws:Referer}x",
				strings.Repeat("\u00e9", 4000), strings.Repeat("\u00e9", 4001)+"y", "Deny")
			return entries
		}(),
	)

	// The costs are of a value of 64 KiB, or of the 4000 bytes that are compared.
	DescribeTable("counts what a match costs besides its tries",
		func(op Operator, key, d, agent string, least int, referer ...string) {
			pairs := min(100, max(5, 500000/least))
			p := policyFrom(valuesDoc("Deny", op, key, d, pairs*(len(d)+3)))
			p.Text = "" // no steps of its own
			var env Env
			env.Add("aws:Referer", strings.Join(append(referer, "N")[:1], ""))
			env.Add("aws:UserAgent", agent)
			b := newBudget(1 << 40)
			Expect(evalWithin(b, p, env, "k")).To(Equal(Pass))
			Expect(1<<40 - b.left.Load()).To(BeNumerically(">=", pairs*least))
		},
		Entry("the value's end", OpStringLike, "aws:UserAgent", "x", strings.Repeat("a", 64*kib), 1000),
		Entry("the value's end, for a variable", OpStringLike, "aws:UserAgent", "x${aws:Referer}", strings.Repeat("a", 64*kib), 1500),
		Entry("an ARN's colons", OpArnLike, "aws:UserAgent", "x", strings.Repeat("a", 64*kib), 1000),
		Entry("a byte to search for", OpStringLike, "aws:UserAgent", "*N*", strings.Repeat("a", 64*kib), 2000),
		Entry("literals to search for", OpStringLike, "aws:UserAgent", "*"+strings.Repeat("a", 40)+"N*", strings.Repeat("a", 64*kib), 32000),
		Entry("literals to search for, the key in another case", OpStringLike, "aws:useragent", "*"+strings.Repeat("a", 40)+"N*",
			strings.Repeat("a", 64*kib), 16000),
		Entry("a bracket expression to read", OpStringLike, "aws:UserAgent", "*"+strings.Repeat("a", 10)+"b["+strings.Repeat("x", 5000)+"]N*",
			"b"+strings.Repeat("a", 600), 10000),
		Entry("a class name to read", OpStringLike, "aws:UserAgent", "*"+strings.Repeat("a", 10)+"b["+strings.Repeat("[:"+strings.Repeat("a", 2040), 3)+"]N*",
			"b"+strings.Repeat("a", 600), 150000),
		Entry("equality without regard to case", OpStringEqualsIgnoreCase, "aws:UserAgent", strings.Repeat("a", 3999)+"N",
			strings.Repeat("a", 4000), 2000),
		Entry("equality without regard to case outside ASCII", OpStringEqualsIgnoreCase, "aws:useragent", strings.Repeat("\u00e9", 1999)+"N",
			strings.Repeat("\u00e9", 1999)+"y", 16000),
		Entry("characters whose other case is outside ASCII", OpStringEqualsIgnoreCase, "aws:useragent", strings.Repeat("\u00c9", 4000)+"b",
			strings.Repeat("\u00e9", 4000)+"y", 64000),
		Entry("a byte that is found", OpStringLike, "aws:UserAgent", "*Nz*", strings.Repeat("a", 64*kib)+"N", 2000),
		Entry("literals that are found", OpStringLike, "aws:UserAgent", "*"+strings.Repeat("a", 40)+"N*x", strings.Repeat("a", 64*kib)+"N", 32000),
		Entry("literals that are found, the key in another case", OpStringLike, "aws:useragent", "*"+strings.Repeat("a", 40)+"N*x",
			strings.Repeat("a", 64*kib)+"N", 16000),
		Entry("the policy's value itself", OpStringLike, "aws:useragent", strings.Repeat("b", 2000), "a", 300),
		Entry("variables the request has no value for", OpStringLike, "aws:useragent", strings.Repeat("${s3:x}", 50), "a", 800),
		Entry("a variable's value to its end", OpStringLike, "aws:UserAgent", "${aws:Referer}", "a", 800, strings.Repeat("a", 60000)),
		Entry("a variable's value of stars", OpStringLike, "aws:UserAgent", "${aws:Referer}", "a", 8000, strings.Repeat("*", 8000)+"b"),
		Entry("stars beside a variable", OpStringLike, "aws:UserAgent", "*b${aws:Referer}"+strings.Repeat("*", 2000)+"N", "ba", 8000, "a"),
		Entry("an ARN's colons in a variable's value", OpArnLike, "aws:useragent", "*${aws:Referer}N", strings.Repeat("[[:a", 2000), 1010,
			strings.Repeat("[[:a", 2000)),
		Entry("a variable's values made one string", OpStringLike, "aws:UserAgent", "*[${aws:Referer}]?${aws:Referer}N*", strings.Repeat("a", 200), 5140,
			strings.Repeat("]", 8000)),
		Entry("a segment to measure", OpStringLike, "aws:UserAgent", "*${aws:Referer}", strings.Repeat("a", 200), 245, strings.Repeat("a", 8000)),
		Entry("a segment to measure, the key in another case", OpStringLike, "aws:useragent", "*[[.a.][=b=]]N*", strings.Repeat("a", 200), 167),
		Entry("a segment to measure in UTF-16 units", OpStringLike, "aws:useragent", "*?"+strings.Repeat("b", 100)+"*", strings.Repeat("a", 100)+"\U0001f600", 484),
		Entry("stars after the value's end, the key in another case", OpStringLike, "aws:useragent", "?"+strings.Repeat("*", 2000)+"N", "a", 1400),
		Entry("stars after the value's last UTF-16 unit", OpStringLike, "aws:useragent", "??"+strings.Repeat("*", 2000)+"N", "\U0001f600", 1400),
		Entry("tries in UTF-16 units", OpStringLike, "aws:useragent", "*"+strings.Repeat("a?", 100)+"N*", strings.Repeat("a", 8000)+"\U0001f600", 200000),
		Entry("tries of characters", OpStringLike, "aws:useragent", "*"+strings.Repeat("a?", 100)+"N*", strings.Repeat("a", 64*kib), 400000),
		Entry("bracket expressions to read for a pass", OpStringLike, "aws:UserAgent", "*"+strings.Repeat("[a]", 50)+"N*", strings.Repeat("a", 200), 10700),
		Entry("a value to read for a pass", OpStringLike, "aws:UserAgent", "*[a]N*", strings.Repeat("\U0001f600", 2000), 20700),
		Entry("characters to read for a pass", OpStringLike, "aws:useragent", "*?"+strings.Repeat("a", 300)+"b*", strings.Repeat("a", 800), 19500),
		Entry("UTF-16 units to read for a pass", OpStringLike, "aws:useragent", "*?"+strings.Repeat("a", 300)+"b*",
			strings.Repeat("a", 800)+"\U0001f600", 87000),
	)

	It("counts a search without regard to case", func() {
		b := newBudget(1 << 40)
		m := &meter{budget: b}
		Expect(m.wildcards("*N", strings.Repeat("a", 64*kib), true)).To(BeFalse())
		m.close()
		Expect(1<<40 - b.left.Load() - int64(m.steps)).To(BeNumerically(">=", 64*kib))
	})

	// What a condition costs is what it reads of the request, in whichever way its
	// operator reads it and however little of the policy names it.
	DescribeTable("counts what each condition reads of the request",
		func(op Operator, key, d, agent string, least int, effects ...string) {
			conditions := 100
			if least >= 100000 {
				conditions = 3
			}
			for _, effect := range effects {
				doc := fmt.Sprintf(`{"Statement":[{"Effect":%q,"Principal":"*","Action":"s3:*","Resource":"*","Condition":{%q:{%s}}}]}`,
					effect, op, strings.TrimSuffix(strings.Repeat(fmt.Sprintf("%q:%q,", key, d), conditions), ","))
				p := policyFrom(doc)
				Expect(p.Statements[0].Conditions).To(HaveLen(conditions))
				p.Text = "" // no steps of its own
				var env Env
				env.Add("aws:UserAgent", agent)
				for i := range 20 {
					env.Add(fmt.Sprintf("%s%02d", longTag, i), "")
				}
				b := newBudget(1 << 40)
				// Unless every condition holds, few are judged.
				evalWithin(b, p, env, "k")
				Expect(1<<40-b.left.Load()).To(BeNumerically(">=", conditions*least), effect)
			}
		},
		func() []TableEntry {
			const n = 16000
			const key, other = "aws:UserAgent", "aws:useragent"
			number, a := "1."+strings.Repeat("1", n), strings.Repeat("a", n)
			entry := func(name string, op Operator, d, agent string, least int) []TableEntry {
				return []TableEntry{
					Entry(name, op, key, d, agent, least, "Allow", "Deny"),
					Entry(name+", the key in another case", op, other, d, agent, least, "Deny"),
				}
			}
			return slices.Concat(
				entry("a number", OpNumericNotEquals, "2", number, n),
				// An Allow's stops at the first condition: the number is no date.
				[]TableEntry{
					Entry("a date", OpDateNotEquals, key, "2020", number, n, "Deny"),
					Entry("a date, the key in another case", OpDateNotEquals, other, "2020", number, n, "Deny"),
				},
				entry("binary data", OpBinaryEquals, "YWFh", "YWFh", 128),
				entry("a truth value", OpBool, "true", "true", 128),
				entry("an address", OpNotIPAddress, "10.0.0.0/8", "11.1.1.1", 128),
				entry("a string", OpStringNotEquals, "b", a, n/16),
				entry("a pattern", OpStringNotLike, "b", a, n/16),
				entry("an ARN", OpArnNotLike, "a:a:a:a:a:b", "a:a:a:a:a:"+a, n/16),
				[]TableEntry{
					Entry("whether the key is there", OpNull, key, "false", a, n/16, "Deny"),
					Entry("whether the key is there, the key in another case", OpNull, other, "true", a, 128, "Deny"),
					Entry("characters of two UTF-16 units", OpStringLike, other, "?*", a, n, "Deny"),
					Entry("characters read as two UTF-16 units", OpStringLike, other, strings.Repeat("?", 8000), strings.Repeat("\U0001f600", 4000), 3*n, "Deny"),
					Entry("characters to make UTF-16 units of", OpStringNotLike, other, "*"+strings.Repeat("a?", 8)+"N*", a+"\U0001f600", 200000, "Deny"),
					Entry("a value of one byte", OpStringNotEquals, key, "b", "a", 70, "Deny"),
					Entry("a letter outside ASCII", OpStringNotEqualsIgnoreCase, other, "b", a, n/16, "Deny"),
					Entry("a variable", OpStringNotLike, key, "b${aws:UserAgent}", a, askedCount*n/16, "Deny"),
					Entry("the names a variable may have", OpStringNotLike, key, "b${s3:x}", "a", 20*keySteps, "Deny"),
					Entry("the names the key may have in another case", OpForAllValuesStringEquals, longTag+"zz", "b", "a", 2*20*len(longTag), "Allow"),
					Entry("the names the key may have in ASCII's other case", OpStringNotEquals, longTag+"zz", "b", "a", 20*foldSteps(longTag), "Deny"),
				},
			)
		}(),
	)

	// A loop over bytes of the policy or the request that spends no steps shows
	// here as time that no step accounts for. A try's steps set how long one may
	// take, so that the build weighs on both, and each evaluation is timed until it
	// ran undisturbed.
	It("takes no longer for each step than a try does, by an order of magnitude", func() {
		const size, header, order = kib, 15000, 16
		perStep := func(p *Policy, agent, referer string, enough float64) float64 {
			var env Env
			env.Add("aws:UserAgent", agent)
			env.Add("aws:Referer", referer)
			least := math.Inf(1)
			for range 100 {
				b := newBudget(0)
				began := time.Now()
				evalWithin(b, p, env, "k")
				took := time.Since(began)
				// What an evaluation takes before it matches is not counted.
				least = min(least, float64(took)/float64(5000+freeSteps-b.free.Load()))
				if least < enough {
					break
				}
			}
			return least
		}
		fill := func(s string) string { return strings.Repeat(s, header/len(s)) }
		most := order * perStep(policyFrom(valuesDoc("Deny", OpStringLike, "aws:UserAgent", "*a?N*", size)), fill("a"), "", 0)
		long := strings.Repeat("x", 300)
		patterns := []string{
			"${aws:Referer}", "b${aws:Referer}", "?${aws:Referer}", "*${aws:Referer}", "*${aws:Referer}?N*", "*[${aws:Referer}", "*[!${aws:Referer}]N*",
			"[" + long, "*[" + long, "*[" + long + "]?N*", "[.a${aws:Referer}", "*[:${aws:Referer}", "*${aws:Referer}*[", "a:a:a:a:a:*${aws:Referer}N",
			"*a*N", "*a?*N*", "*aaN*", "*?\u00e9N*", "b",
		}
		headers := []string{"a", "*", "?", "[", "[a", "[:", "[[:a", "]", ":", "aaaaaaab", "\\", "1", "\u00e9", "\U0001f600", "YWFh"}
		for op, values := range map[Operator][]string{
			OpStringLike: patterns, OpStringEqualsIgnoreCase: patterns, OpArnLike: patterns,
			OpNumericNotEquals: {"1"}, OpDateNotEquals: {"1", "2020-01-02"}, OpBinaryEquals: {"YWFh"}, OpBool: {"1"}, OpNotIPAddress: {"1.1.1.1"},
		} {
			for _, d := range values {
				for _, key := range []string{"aws:UserAgent", "aws:useragent"} {
					p := policyFrom(valuesDoc("Deny", op, key, d, size))
					for i, a := range headers {
						for _, r := range []string{a, headers[(i+1)%len(headers)]} {
							Expect(perStep(p, fill(a), fill(r), most)).To(BeNumerically("<", most), "%s of %s on %q, with a Referer of %q", op, d, a, r)
						}
					}
				}
			}
		}
	})

	It("counts the look for a key among a condition's variables", func() {
		const conditions, colons = 100, 2000
		one := fmt.Sprintf(`"aws:UserAgent":"b${aws:UserAgent}%s",`, strings.Repeat(":", colons))
		p := policyFrom(`{"Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:*","Resource":"*","Condition":{"StringNotLike":{` +
			strings.TrimSuffix(strings.Repeat(one, conditions), ",") + `}}}]}`)
		p.Text = ""
		var env Env
		env.Add("aws:UserAgent", "a")
		env.MarkAbsent("aws:username")
		b := newBudget(1 << 40)
		Expect(evalWithin(b, p, env, "k")).To(Equal(Allow))
		Expect(1<<40 - b.left.Load()).To(BeNumerically(">=", conditions*colons))
	})

	DescribeTable("counts the principals a statement names",
		func(element string) {
			const names = 1000
			var ids strings.Builder
			for i := range names {
				fmt.Fprintf(&ids, `,"%d"`, i)
			}
			p := policyFrom(fmt.Sprintf(`{"Statement":[{"Effect":"Deny",%q:{"AWS":[%s]},"Action":"s3:*","Resource":"*"}]}`, element, ids.String()[1:]))
			p.Text = ""
			b := newBudget(1 << 40)
			Expect(evalWithin(b, p, Env{}, "k")).To(Equal(Deny))
			Expect(1<<40 - b.left.Load()).To(BeNumerically(">=", names*principalSteps))
		},
		Entry("Principal", "Principal"),
		Entry("NotPrincipal", "NotPrincipal"),
	)

	// The account is compared with regard to case and without.
	DescribeTable("counts the match of an ARN's region and account",
		func(element, region, account string, least int) {
			const arns, stars = 100, 2000
			fill := strings.NewReplacer("*", strings.Repeat("*", stars))
			var list strings.Builder
			for i := range arns {
				fmt.Fprintf(&list, `,"arn:aws:s3:%s:%s:x%d"`, fill.Replace(region), fill.Replace(account), i)
			}
			p := policyFrom(fmt.Sprintf(`{"Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:*",%q:[%s]}]}`, element, list.String()[1:]))
			p.Text = ""
			b := newBudget(1 << 40)
			evalWithin(b, p, Env{}, "k")
			Expect(1<<40 - b.left.Load()).To(BeNumerically(">=", arns*least*stars))
		},
		Entry("the region", "Resource", "*x", "", 1),
		Entry("an account that either comparison may match", "Resource", "", "*x", 2),
		Entry("an account that both must match", "NotResource", "", "*", 2),
	)

	It("gives a request's evaluations steps of their own for 192 of the largest policy", func() {
		b := NewBudget()
		for i := range 192 {
			m := meter{budget: b}
			m.open(1 << 20)
			Expect(m.steps).To(Equal(16<<20), "evaluation %d", i)
		}
		m := meter{budget: b}
		m.open(1 << 20)
		Expect(m.steps).To(BeZero())
	})

	It("counts the statements a policy names", func() {
		const names = 1000
		p := policyFrom(`{"Statement":[` + strings.TrimSuffix(strings.Repeat(`{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"*"},`, names), ",") + `]}`)
		p.Text = ""
		b := newBudget(1 << 40)
		var env Env
		env.SetBudget(b)
		// A statement on resources goes no further for a request that names none.
		Expect(p.Eval(env, nil, S3GetObject, nil, SemanticsFor(bothReleases[0]))).To(Equal(Pass))
		Expect(1<<40 - b.left.Load()).To(BeNumerically(">=", names*statementSteps))
	})

	DescribeTable("takes little more once it has refused an evaluation",
		func(op Operator, d, agent string, inOne bool) {
			doc := valuesDoc("Deny", op, "aws:UserAgent", d, 256*kib)
			if !inOne {
				doc = fmt.Sprintf(`{"Statement":[{"Effect":"Deny","Principal":"*","Action":"s3:*","Resource":"*","Condition":{%q:{%s}}}]}`,
					op, strings.TrimSuffix(strings.Repeat(fmt.Sprintf(`"aws:UserAgent":%q,`, d), 10000), ","))
			}
			p := policyFrom(doc)
			p.Text = ""
			var env Env
			env.Add("aws:UserAgent", agent)
			b := newBudget(100000)
			Expect(evalWithin(b, p, env, "k")).To(Equal(Deny))
			Expect(-b.left.Load()).To(BeNumerically("<", 100000))
		},
		Entry("in a list of texts", OpStringLike, "*a?N*", strings.Repeat("a", 8000), true),
		Entry("in conditions on texts", OpStringNotLike, "*a?N*", strings.Repeat("a", 8000), false),
		Entry("in conditions on numbers", OpNumericNotEquals, "2", "1."+strings.Repeat("1", 8000), false),
	)

	DescribeTable("bounds the steps of their own that a request's evaluations take together",
		func(effect, resource string, want Effect) {
			p := policyFrom(resourcesDoc(effect, "dir%05d/*", 20*kib))
			p.Statements[0].Resources = append(p.Statements[0].Resources, ObjectARN("", "b", resource))
			var env Env
			b := newBudget(0)
			Expect(evalWithin(b, p, env, "dir")).To(Equal(want))
			took := freeSteps - b.free.Load()
			Expect(took).To(BeNumerically(">", len(p.Text)/8))
			Expect(took).To(BeNumerically("<", 3*len(p.Text)), "for 1000 keys under 1 MiB")

			const evaluations = 40
			b.free.Store(evaluations * took)
			for range evaluations {
				Expect(evalWithin(b, p, env, "dir")).To(Equal(want))
			}
			Expect(b.Refused()).To(BeFalse())
			for range 3 {
				Expect(evalWithin(b, p, env, "dir")).To(Equal(Deny))
			}
			Expect(b.Refused()).To(BeTrue())
			Expect(b.free.Load()).To(BeZero())
		},
		Entry("an Allow", "Allow", "*", Allow),
		Entry("a Deny of another name", "Deny", "x", Pass),
	)

	// Each takes nothing of what the request's evaluations share.
	DescribeTable("takes nothing for an ordinary policy, whatever its size",
		func(doc func(effect string, size int) string, agent, key string, holds bool) {
			for _, size := range []int{4 * kib, 40 * kib} {
				for effect, want := range map[string]Effect{"Allow": Allow, "Deny": Deny} {
					if !holds {
						want = Pass
					}
					var env Env
					env.Add("aws:UserAgent", agent)
					env.Add("aws:username", "anonymous")
					b := newBudget(0)
					Expect(evalWithin(b, policyFrom(doc(effect, size)), env, key)).To(Equal(want), "%s of %d bytes", effect, size)
					Expect(b.Refused()).To(BeFalse(), "%s of %d bytes", effect, size)
					Expect(b.left.Load()).To(BeZero(), "%s of %d bytes", effect, size)
				}
			}
		},
		func() []TableEntry {
			var entries []TableEntry
			values := func(op Operator, d, agent string, holds bool) {
				doc := func(effect string, size int) string { return valuesDoc(effect, op, "aws:UserAgent", d, size) }
				entries = append(entries, Entry(op.String()+" "+d, doc, agent, "k", holds))
			}
			resources := func(d, key string) {
				doc := func(effect string, size int) string { return resourcesDoc(effect, d, size) }
				entries = append(entries, Entry("Resource "+d, doc, "", key, false))
			}
			path := strings.Repeat("some/other/path/", 60)
			browser := strings.Repeat("Mozilla/5.0 (X11; Linux x86_64) ", 31)
			values(OpStringLike, "https://www.example.com/some/path/*", "https://www.example.com/"+path, false)
			values(OpStringLike, "*.example.com/*", "https://www.example.org/"+path, false)
			values(OpStringLike, "https://*.example.com/*", "https://www.example.org/"+path, false)
			values(OpStringNotLike, "https://*.example.com/*", strings.Repeat("https://a.example.org/", 45), true)
			values(OpStringLike, "*Mozilla/5.? (*bot*", browser, false)
			values(OpStringLike, strings.Repeat("a", 60)+"N*", strings.Repeat("a", 1000), false)
			values(OpStringEquals, "home/${aws:username}/x", "home/anonymous/y", false)
			values(OpStringEqualsIgnoreCase, "Home/x", "home/y", false)
			resources("home/user%05d/*", "home/user/"+strings.Repeat("a", 1000))
			resources("*/logs/%05d/*.gz", strings.Repeat("home/logs/", 100))
			return entries
		}(),
	)

	It("answers an ordinary policy of 1 MiB for a value as long as the headers may be by default", func() {
		// A part of the policy has the same part of the steps.
		const part = 32
		for d, agent := range map[string]string{
			"*.example.com/*": "https://www.example.org/", "https://*.example.com/*": "https://www.example.org/",
			"*Mozilla/5.? (*bot*": "Mozilla/5.0 (X11; Linux x86_64) ",
		} {
			var env Env
			env.Add("aws:UserAgent", strings.Repeat(agent, 16000/len(agent)))
			b := newBudget(requestSteps / part)
			Expect(evalWithin(b, policyFrom(valuesDoc("Allow", OpStringLike, "aws:UserAgent", d, 1<<20/part)), env, "k")).To(Equal(Pass), d)
			Expect(b.Refused()).To(BeFalse(), d)
		}
	})

	It("is the answer without it, or a refusal, on generated policies", func() {
		g := matchGen{textGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 37))}} //nolint:gosec // generated policies, not secrets
		var action ActionSet
		action.Set(S3GetObject)
		refused, answers := 0, map[Effect]int{}
		for range 2000 {
			// Eval gives the policy steps for the length of its text alone.
			p := &Policy{Text: strings.Repeat(" ", g.IntN(12))}
			var env Env
			for range 1 + g.IntN(3) {
				c, e := g.condition()
				env = e
				p.Statements = append(p.Statements, &Statement{
					Effect: []Effect{Allow, Deny}[g.IntN(2)], Actions: action, Conditions: []Condition{c},
					Resources: []ARN{ObjectARN("", "b", g.pattern()), ObjectARN("", "b", g.pick("*", "k", "x"))},
				})
			}
			key := g.pick("k", "aab", strings.Repeat("ab", 200))
			want := evalWithin(nil, p, env, key)
			for _, steps := range []int64{0, int64(g.IntN(8 * drawnSteps)), requestSteps} {
				b := newBudget(steps)
				got := evalWithin(b, p, env, key)
				if b.Refused() {
					refused++
					Expect(got).To(Equal(Deny), "%d steps", steps)
					continue
				}
				Expect(got).To(Equal(want), "%d steps", steps)
				answers[got]++
			}
		}
		Expect(refused).To(BeNumerically(">", 100))
		for _, e := range []Effect{Allow, Deny, Pass} {
			Expect(answers[e]).To(BeNumerically(">", 100), "%v", e)
		}
	})

	DescribeTable("is not outrun by evaluations at once",
		func(key, post string) {
			const steps = 1 << 20
			p := policyFrom(valuesDoc("Deny", OpStringLike, key, "*"+strings.Repeat("a?", 16*kib)+"N*", 33*kib))
			var env Env
			env.Add("aws:UserAgent", strings.Repeat("a", 64*kib)+post)
			b := newBudget(steps)
			var wg sync.WaitGroup
			for range 4 {
				wg.Go(func() {
					defer GinkgoRecover()
					Expect(evalWithin(b, p, env, "k")).To(Equal(Deny))
				})
			}
			wg.Wait()
			Expect(b.left.Load()).To(BeNumerically(">", -steps/2))
		},
		Entry("as fnmatch matches", "aws:UserAgent", ""),
		Entry("as Amazon S3 matches", "aws:useragent", ""),
		Entry("as Amazon S3 matches UTF-16 units", "aws:useragent", "\U0001f600"),
	)

	It("affords one of the evaluations at once what it holds once", func() {
		b := newBudget(1)
		var (
			wg    sync.WaitGroup
			held  atomic.Int64
			twice atomic.Bool
		)
		for range 8 {
			wg.Go(func() {
				for range 40000 {
					if m := (&meter{budget: b}); m.affords(1) {
						if held.Add(1) > 1 {
							twice.Store(true)
						}
						held.Add(-1)
						b.left.Add(1)
					}
				}
			})
		}
		wg.Wait()
		Expect(twice.Load()).To(BeFalse())
	})

	It("is one for the readings with and without a header that was not sent", func() {
		var env Env
		env.Add("s3:x-amz-acl", "")
		env.MarkUnsent("s3:x-amz-acl")
		env.Add("aws:UserAgent", strings.Repeat("a", 8000))
		r := newReadings(env)
		Expect(r.bare()).NotTo(BeNil())
		Expect(r.bare().budget).To(BeIdenticalTo(r.budget))
	})

	It("is one for the readings of a source with and without its leading slash", func() {
		env := Env{}
		env.SetSource(Source{Key: "s3:x-amz-copy-source", Sent: "b/k", Names: []string{"b/k"}})
		r := newReadings(env)
		Expect(r.respelled().budget).To(BeIdenticalTo(r.budget))
	})

	It("is one for an environment and the other a Deny reads", func() {
		var env Env
		env.SetOtherForDeny("s3:ResourceTag/", env.Clone())
		r := newReadings(env)
		Expect(r.other().budget).To(BeIdenticalTo(r.budget))
	})

	It("is spent on the other environment a Deny reads by a condition that reads its keys alone", func() {
		cost := func(cond Condition, with bool) int64 {
			var env Env
			env.Add("aws:username", "alice")
			env.Add("s3:ResourceTag/k", "1")
			if with {
				other := env.Clone()
				other.Remove("s3:ResourceTag/k", "1")
				other.Add("s3:ResourceTag/k", "2")
				env.SetOtherForDeny("s3:ResourceTag/", other)
			}
			b := newBudget(1 << 20)
			env.SetBudget(b)
			s := Statement{Effect: Deny, Conditions: []Condition{cond}}
			Expect(s.EvalConditions(env, Semantics{})).To(Equal(Deny), "the condition does not hold")
			return 1<<20 - b.left.Load()
		}
		// Long enough to draw on the budget more than once.
		value := strings.Repeat("a", 1<<18)
		unread := Condition{Op: OpStringEquals, Key: "aws:username", Values: []string{value}}
		read := Condition{Op: OpStringEquals, Key: "s3:ResourceTag/k", Values: []string{value}}
		Expect(cost(unread, true)).To(Equal(cost(unread, false)))
		Expect(cost(read, true)).To(BeNumerically(">", cost(read, false)))
	})

	It("is shared by a copy of the environment", func() {
		var env Env
		b := newBudget(1)
		env.SetBudget(b)
		c := env.Clone()
		Expect(newReadings(c).budget.budget).To(BeIdenticalTo(b))
	})

	Describe("a pass over a value, which nothing stops once it runs", func() {
		It("is not made for a long key of a DeleteObjects that costs more than is left", func() {
			// The pass would walk 800 MiB.
			b, work := newBudget(1<<22), new(matchWork)
			m := fnmatcher{
				pattern: "*" + strings.Repeat("a?", 100*kib) + "N*", input: strings.Repeat("a", 256*kib),
				budget: &meter{budget: b}, work: work,
			}
			Expect(m.match()).To(BeFalse())
			Expect(b.Refused()).To(BeTrue())
			Expect(work.walked).To(BeNumerically("<", 1<<20))
		})

		It("is not made where its price, once the segment is read, is more than is left, and leaves that to others", func() {
			// Each expression goes on at a place that depends on the byte.
			patience = 0
			DeferCleanup(func() { patience = 1 })
			b, work := newBudget(1<<22), new(matchWork)
			m := fnmatcher{
				pattern: "*" + strings.Repeat("[t+-[=x=]]", 200) + "N*", input: strings.Repeat("tx+]", 16*kib),
				budget: &meter{budget: b}, work: work,
			}
			Expect(m.match()).To(BeFalse())
			Expect(b.Refused()).To(BeTrue())
			Expect(work.walked).To(BeNumerically("<", 64*kib))
			Expect(b.left.Load()).To(BeNumerically(">", 1<<21))
		})

		It("is made after the tries, which leave it what it costs", func() {
			const n, size = 16 * kib, 8000
			pattern := "*" + strings.Repeat("[ab]", size) + "N*"
			least := passSteps(n, size)*17/16 + readCost*len(pattern) + 100000
			for steps := least; steps < 2*passSteps(n, size); steps += 150000 {
				b := newBudget(int64(steps))
				m := fnmatcher{pattern: pattern, input: strings.Repeat("a", n), budget: &meter{budget: b}, work: new(matchWork)}
				Expect(m.match()).To(BeFalse())
				Expect(b.Refused()).To(BeFalse(), "%d steps", steps)
				Expect(b.left.Load()).To(BeNumerically("<", passSteps(n, size)), "what the tries and the pass took")
			}
		})

		// The longest value the headers may hold is 64 KiB, and the longest key of a
		// URL 1024 bytes. A pass costs the product of the value's length and the
		// segment's, so that a quarter of each has a sixteenth of the steps.
		DescribeTable("is made for any one value of the headers or the URL",
			func(like func(v string, d *text) bool, unit string, size int) {
				const part, steps = 4, requestSteps / 16
				patience = 0
				DeferCleanup(func() { patience = 1 })
				b := newBudget(steps)
				d := new(plainText("*" + strings.Repeat(unit, size/part/len(unit)) + "N*"))
				d.workspace().budget = &meter{budget: b}
				Expect(like(strings.Repeat("a", 64*kib/part), d)).To(BeFalse())
				Expect(b.Refused()).To(BeFalse())
				Expect(b.left.Load()).To(BeNumerically("<", steps-steps/32), "what the pass took")
			},
			Entry("'?' as fnmatch reads it", textLike, "a?", 60*kib),
			Entry("bracket expressions", textLike, "[ab]", 240*kib),
			Entry("'?' as a character", amazonLike, "a?", 60*kib),
			Entry("'?' as a UTF-16 unit", amazonLikeUnits, "a?", 60*kib),
		)

		It("is made for the longest value of the headers after the tries in UTF-16 units, which cost more", func() {
			price := func(n, size int) int { return passSteps(unitBytes*n, unitBytes*size) * 17 / 16 }
			Expect(price(64*kib, 60*kib)).To(BeNumerically("<", requestSteps))
			const n, size = 6000, 2400
			b := newBudget(int64(price(n, size)) + 1<<17)
			d := new(plainText("*" + strings.Repeat("a?", size/2) + "N*"))
			d.workspace().budget = &meter{budget: b}
			Expect(amazonLikeUnits(strings.Repeat("a", n), d)).To(BeFalse())
			Expect(b.Refused()).To(BeFalse())
			Expect(b.left.Load()).To(BeNumerically("<", price(n, size)*3/4), "what the tries and the pass took")
		})
	})
})
