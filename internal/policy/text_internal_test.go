package policy

import (
	"math/rand/v2"
	goruntime "runtime"
	"slices"
	"strings"
	"testing"
	"unicode"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// variableOps are the operators that take a policy variable.
var variableOps = func() []Operator {
	var ops []Operator
	for op := range Operator(255) {
		if _, _, ok := variableForm(op); ok {
			ops = append(ops, op)
		}
	}
	return ops
}()

// textKeys are the keys a generated condition's variables name. The request
// holds aws:Two under two spellings and lacks aws:None.
var textKeys = []string{"aws:Referer", "aws:referer", "aws:PrincipalTag/a", "aws:Two", "aws:None"}

// sameAnswers compares c's answers over texts with the ones over whole values.
func sameAnswers(c Condition, env Env) (holds, defined, same bool) {
	defer func(p int) { patience = p }(patience)
	vs := env.Lookup(c.Key)
	wantHolds := wholeHolds(c, env, vs)
	wantAnswer, wantDefined := wholeAnswer(c, env)
	same = true
	for patience = range 2 {
		holds = c.holdsOverVariables(env, vs)
		answer, ok := c.amazonAnswer(env)
		same = same && holds == wantHolds && answer == wantAnswer && ok == wantDefined
	}
	return wantHolds || wantAnswer, wantDefined, same
}

// textGen makes conditions that name variables, and requests near them.
type textGen struct{ *rand.Rand }

func (g textGen) pick(from ...string) string { return from[g.IntN(len(from))] }

func (g textGen) join(n int, from ...string) string {
	var b strings.Builder
	for range n {
		b.WriteString(g.pick(from...))
	}
	return b.String()
}

var textBytes = []string{
	"a", "a", "a", "b", "A", "B", ":", ":", "k", "\u212a", "s", "\u017f", "\u0130", "\u0131", "i", "\xc3", "\xa9", "\u00e9", "\xf0\x9f", "\x98\x80",
	"\U0001f600", "\xff", "\ufffd", "\x00", "$", "{", "}", "-", "!", "^",
}

var textWildcards = []string{"*", "*", "*", "?", "?", "[", "]", "[a", "a]", "[:", ":]", "[:alpha:]", "alp", "ha", "[=a=]", "[.", ".]", `\`, "[!", "-"}

func (g textGen) condition() (Condition, Env) {
	op := variableOps[g.IntN(len(variableOps))]
	from := textBytes
	if g.IntN(2) == 0 {
		from = slices.Concat(textBytes, textWildcards)
	}
	if g.IntN(2) == 0 {
		from = from[:7]
	}
	// Most ARNs have their six components, whose text then holds no colon.
	arn := op.matchesARNs() && g.IntN(4) != 0
	if arn {
		from = slices.DeleteFunc(slices.Clone(from), func(s string) bool { return strings.Contains(s, ":") })
	}
	var env Env
	for _, k := range []string{"aws:Referer", "aws:PrincipalTag/a"} {
		env.Add(k, g.join(g.IntN(5), from...))
	}
	env.Add("aws:Two", "a")
	env.Add("aws:two", "b")
	c := Condition{Op: op, Key: "aws:UserAgent"}
	for range 1 + g.IntN(3) {
		var b strings.Builder
		if arn {
			b.WriteString("a:*:?")
			for range 3 {
				b.WriteString(":" + g.pick("a", "*", "${aws:Referer}", g.join(1, from...)))
			}
		}
		for range g.IntN(5) {
			switch g.IntN(8) {
			case 0, 1, 2, 3:
				b.WriteString("${" + textKeys[g.IntN(3)] + "}")
			case 4:
				b.WriteString("${" + textKeys[g.IntN(len(textKeys))] + ", '" + g.join(g.IntN(3), from...) + "'}")
			case 5:
				b.WriteString(g.pick("*", "?", "${", "${aws:None}", "${aws:Two}", g.join(1, from...)))
			default:
				b.WriteString(g.join(1+g.IntN(3), from...))
			}
		}
		c.Values = append(c.Values, b.String())
	}
	values := valuesByFoldedKey(env)
	for range 1 + g.IntN(2) {
		v := g.join(g.IntN(6), from...)
		if whole, ok := wholeValue(values, c.Values[g.IntN(len(c.Values))]); ok && g.IntN(5) != 0 {
			v = whole
			switch g.IntN(6) {
			case 0:
				v = strings.ToUpper(v)
			case 1:
				v = strings.NewReplacer("*", "ab", "?", g.pick("a", "\u00e9", "\U0001f600")).Replace(v)
			case 2:
				v = strings.ReplaceAll(v, "k", "\u212a")
			case 3:
				if i := g.IntN(len(v) + 1); i < len(v) {
					v = v[:i] + g.pick(from...) + v[i+1:]
				}
			}
		}
		env.Add(c.Key, v)
	}
	return c, env
}

func FuzzTextBesideWholeValue(f *testing.F) {
	f.Add(uint8(0), "x${aws:Referer}${aws:Two, 'd'}", "\xa9*", "x\xa9*d", "[")
	f.Add(uint8(5), "[${aws:Referer}]*${aws:PrincipalTag/a}", "[:alp", "ab", "ha:]")
	f.Add(uint8(9), "a:${aws:Referer}:?:*:c:${aws:PrincipalTag/a}*", "b", "a:b:c:d:e:f", ":\xf0\x9f")
	f.Fuzz(func(t *testing.T, op uint8, d, referer, v, tag string) {
		var env Env
		env.Add("aws:Referer", referer)
		env.Add("aws:PrincipalTag/a", tag)
		env.Add("aws:Two", "a")
		env.Add("aws:two", "b")
		env.Add("aws:UserAgent", v)
		c := Condition{Op: variableOps[int(op)%len(variableOps)], Key: "aws:UserAgent", Values: []string{d, "b" + d}}
		if _, _, same := sameAnswers(c, env); !same {
			t.Fatalf("%s of %q over %q, %q and %q differs from its answer over the whole value", c.Op, d, referer, tag, v)
		}
	})
}

var _ = Describe("A condition value held in parts", func() {
	It("gives the answers of the whole value on generated conditions, for each operator", func() {
		g := textGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 32))} //nolint:gosec // generated conditions, not secrets
		held, unheld := map[Operator]int{}, map[Operator]int{}
		defined := 0
		for range 60000 {
			c, env := g.condition()
			holds, def, same := sameAnswers(c, env)
			Expect(same).To(BeTrue(), "%s of %q over %v", c.Op, c.Values, env.keys)
			if holds {
				held[c.Op]++
			} else {
				unheld[c.Op]++
			}
			if def {
				defined++
			}
		}
		Expect(defined).To(BeNumerically(">", 5000), "conditions with an Amazon S3 answer")
		for _, op := range variableOps {
			Expect(held[op]).To(BeNumerically(">", 100), "%s holding", op)
			Expect(unheld[op]).To(BeNumerically(">", 100), "%s not holding", op)
		}
	})

	It("folds every letter as strings.EqualFold does", func() {
		folded := 0
		for a := range unicode.MaxRune + 1 {
			for b := unicode.SimpleFold(a); b != a; b = unicode.SimpleFold(b) {
				folded++
				Expect(textSimpleFold(string(a), new(plainText(string(b))))).To(BeTrue(), "%U and %U", a, b)
				next := string(b + 1)
				Expect(textSimpleFold(string(a), new(plainText(next)))).To(Equal(strings.EqualFold(string(a), next)), "%U and %q", a, next)
			}
		}
		Expect(folded).To(BeNumerically(">", 2000))
	})

	It("ends a pattern at its first NUL", func() {
		g := textGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 33))} //nolint:gosec // generated patterns, not secrets
		from := slices.Concat(textWildcards, []string{"a", "b", "\x00", "\x00"})
		matched := 0
		for range 60000 {
			pattern, input := g.join(1+g.IntN(8), from...), g.join(g.IntN(4), "a", "b", "[", "-")
			got := MatchWildcards(pattern, input, false)
			Expect(got).To(Equal(MatchWildcards(rgwtext.CString(pattern), input, false)), "%q against %q", pattern, input)
			if got && strings.Contains(pattern, "\x00") {
				matched++
			}
		}
		Expect(matched).To(BeNumerically(">", 1000))
	})

	DescribeTable("reads what spans its parts as the whole value does",
		func(op Operator, d, referer, v string, holds bool) {
			var env Env
			env.Add("aws:Referer", referer)
			env.Add("aws:UserAgent", v)
			c := Condition{Op: op, Key: "aws:UserAgent", Values: []string{d}}
			Expect(c.holdsOverVariables(env, []string{v})).To(Equal(holds))
			_, _, same := sameAnswers(c, env)
			Expect(same).To(BeTrue())
		},
		Entry("a bracket expression opened by the policy and closed by the request", OpStringLike, "[${aws:Referer}", "ab]", "b", true),
		Entry("a class name in three parts", OpStringLike, "[[:al${aws:Referer}:]]", "ph", "x", false),
		Entry("a class name in three parts that is one", OpStringLike, "[[:al${aws:Referer}a:]]", "ph", "x", true),
		Entry("an escape and the byte it escapes", OpStringLike, `\${aws:Referer}`, "*a", "*a", true),
		Entry("an escape, whose star matches no other byte", OpStringLike, `\${aws:Referer}`, "*a", "ba", false),
		Entry("a NUL in the request's value, which ends the pattern", OpStringLike, "a${aws:Referer}b", "\x00", "a", true),
		Entry("a star in the request's value", OpStringLike, "a${aws:Referer}b", "*", "axxb", true),
		Entry("a colon in the request's value", OpArnLike, "a:b:c${aws:Referer}e:f", ":d:", "a:b:c:d:e:f", true),
		Entry("a colon too many", OpArnLike, "a:b:c${aws:Referer}e:f:g", ":d:", "a:b:c:d:e:f", false),
		Entry("a colon too many, in a bracket expression that would match", OpArnLike, "a:b:c:d:e:[f${aws:Referer}g]", ":", "a:b:c:d:e:f", false),
		Entry("the longest class name", OpStringLike, "[[:xdig${aws:Referer}:]]", "it", "a", true),
		Entry("a class name one letter longer", OpStringLike, "[[:xdig${aws:Referer}:]]", "its", "a", false),
		Entry("a value that ends short of the text", OpStringEquals, "a${aws:Referer}", "bc", "ab", false),
		Entry("a value longer than the text", OpStringEquals, "a${aws:Referer}", "b", "abc", false),
		Entry("the text's last byte in another case", OpStringEqualsIgnoreCase, "a${aws:Referer}", "bC", "Abc", true),
		Entry("no text at all", OpStringEquals, "${aws:Referer}", "", "", true),
	)

	It("sets no parts aside for a ${ that nothing closes", func() {
		for _, d := range []string{strings.Repeat("}", 5000) + strings.Repeat("${", 5000), strings.Repeat("${", 5000) + "}"} {
			var t text
			t.set(new(foldedValues), d)
			Expect(cap(t.parts)).To(BeNumerically("<", 5), "%.3s", d)
		}
	})

	It("answers each question of a request's value apart", func() {
		questions := []func(v *requestValue) any{
			func(v *requestValue) any { return v.utf8() },
			func(v *requestValue) any { return v.notStar() },
			func(v *requestValue) any { return v.wildcard() },
			func(v *requestValue) any { return v.nameTail() },
			func(v *requestValue) any { return v.dotClose() },
		}
		for _, c := range []byte{0, ':', '?', '[', ']', 'a'} {
			questions = append(questions, func(v *requestValue) any { return v.indexByte(c) })
		}
		for _, s := range []string{"b\xff", "*:a", "\x00.]", "?ab", "***", "z]", "z["} {
			for i, first := range questions {
				for j, then := range questions {
					v := &requestValue{s: s}
					first(v)
					Expect(then(v)).To(Equal(then(&requestValue{s: s})), "question %d after %d of %q", j, i, s)
				}
			}
		}
	})

	It("keeps no memory of a long pattern for the next", func() {
		w := &matchWork{long: &segment{words: make([]uint64, 0, maxKept+1)}, classes: classReader{stops: make([]int, 0, maxKept+1)}}
		w.reset()
		Expect(w.long).To(BeNil())
		Expect(w.classes.stops).To(BeNil())
	})

	// Joined, the values of each take 400 MB: the policy's 128 KiB times the
	// request's 8000 bytes, over the variable's 14.
	DescribeTable("takes memory of the policy's length, whatever the request's",
		func(op Operator, d string) {
			const size = 128 << 10
			c := Condition{Op: op, Key: "aws:UserAgent", Values: []string{strings.Repeat(d, size/len(d))}}
			many := Condition{Op: op, Key: "aws:UserAgent"}
			for range size / (len(d) + 4) {
				many.Values = append(many.Values, "x"+d)
			}
			for _, name := range []string{"aws:UserAgent", "aws:useragent"} {
				var env Env
				env.Add("aws:Referer", strings.Repeat("a", 8000))
				env.Add(name, "\U0001f600"+strings.Repeat("a", 8000))
				for _, c := range []Condition{c, many} {
					var before, after goruntime.MemStats
					goruntime.ReadMemStats(&before)
					c.EvalFor(env, SemanticsFor(bothReleases[0]), Deny)
					goruntime.ReadMemStats(&after)
					Expect(after.TotalAlloc-before.TotalAlloc).To(BeNumerically("<", 8*size), "%d values, %s", len(c.Values), name)
				}
			}
		},
		func() []TableEntry {
			entries := []TableEntry{Entry("a ${ that nothing closes", OpStringEquals, "${")}
			for _, op := range variableOps {
				entries = append(entries, Entry(op.String(), op, "${aws:Referer}"))
				if op.matchesPatterns() {
					entries = append(entries, Entry(op.String()+" with wildcards", op, "?*${aws:Referer}"))
				}
				if op.matchesARNs() {
					entries = append(entries, Entry(op.String()+" with colons", op, ":${aws:Referer}"))
				}
			}
			return entries
		}(),
	)
})
