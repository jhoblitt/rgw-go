package policy

import (
	"fmt"
	"iter"
	"math/rand/v2"
	"slices"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// matchGen makes patterns of fnmatch's, and inputs near them.
type matchGen struct{ textGen }

var classBytes = []string{
	"[", "[", "[", "]", "]", "[!", "[^", "a", "a", "b", "z", "A", "Z", "-", "-", `\`, "=", ".", ":", "[=a=]", "[=[=]", "[=]=]", "[=", "=]",
	"[.a.]", "[.].]", "[.-.]", "[.", ".]", "[:alpha:]", "[:upper:]", "[:alphas:]", "[:", ":]", "a-z", "+-[", "a-[", "*", "?", "\x00", "\xff", "t",
	"[t+-[=x=]]", "[a+-[=b=]]", "[b+-[=]=]]", "+", "x",
}

// splitBytes are characters, and parts of them.
var splitBytes = []string{"a", "?", "?", "*", "\u00e9", "\U0001f600", "\U0001f600", "\xf0\x9f", "\x98\x80", "\x98", "\xc3", "\xa9"}

func (g matchGen) pattern() string {
	from := classBytes
	switch g.IntN(4) {
	case 0:
		from = []string{"a", "b", "?", "*", "[a", "]", "-"}
	case 1:
		// Few pieces, so that an expression is long and its pieces repeat.
		from = []string{g.pick(classBytes...), g.pick(classBytes...), g.pick(classBytes...), "[", "]"}
	case 2:
		from = splitBytes
	}
	return g.join(1+g.IntN(12), from...)
}

func (g matchGen) input(pattern string) string {
	s := g.join(g.IntN(6), "a", "b", "z", "A", "[", "]", "-", ":", ".", "=", "\xff", "t", "+", "x")
	if g.IntN(4) == 0 {
		s = g.join(g.IntN(6), splitBytes...)
	}
	if g.IntN(3) == 0 {
		s = strings.NewReplacer("*", g.pick("", "ab"), "?", "a", "[", g.pick("", "["), "]", "").Replace(pattern)
	}
	return s
}

// inParts is s as a text of a request's value v, which it holds more than once,
// and what stands between.
func inParts(s, v string) *text {
	value := &requestValue{s: v}
	t := new(text)
	for s != "" {
		before, after, found := strings.Cut(s, v)
		t.add(before, nil)
		if found {
			t.add(v, value)
		}
		s = after
	}
	if len(t.parts) > 0 {
		t.cur = t.parts[0].s
	}
	return t
}

// matchLongText is matchText, each segment of the pattern matched by matchLong.
func matchLongText(pattern *text, input string, caseInsensitive bool) bool {
	r := newClassReader(pattern, caseInsensitive)
	p, n, once := pattern.lo, 0, true
	for {
		ok, star, end := r.matchLong(input, p, n, once)
		if !ok || star < 0 {
			return ok
		}
		p, n, once = star, end, false
		for ; ; p++ {
			c := r.at(p)
			if c == '*' {
				p = pattern.afterStars(p) - 1
				continue
			}
			if c != '?' {
				if c == 0 {
					return true
				}
				break
			}
			n++
			if n > len(input) {
				return false
			}
		}
	}
}

// likeInSegments is amazonLike of "*" and d, each of whose segments likeLong
// matches.
func likeInSegments(v, d string) bool {
	t, p, n := plainText(d), 0, 0
	for {
		ok, star, end := likeLong(v, &t, p, n)
		if !ok || star < 0 {
			return ok
		}
		p, n = star+1, end
	}
}

func unitsInSegments(v, d string) bool {
	in, t := plainText(v), plainText(d)
	var p, from unitAt
	for {
		ok, more, star, end := likeUnitsLong(&in, &t, p, from)
		if !ok || !more {
			return ok
		}
		p, from = star, end
	}
}

// product is every sequence of n of the pieces.
func product(pieces []string, n int) iter.Seq[[]string] {
	return func(yield func([]string) bool) {
		if n == 0 {
			yield(nil)
			return
		}
		for head := range product(pieces, n-1) {
			for _, p := range pieces {
				if !yield(append(slices.Clone(head), p)) {
					return
				}
			}
		}
	}
}

// checkClass holds what r says of the expression whose '[' is just before p to
// what the tries say of it, for every byte.
func checkClass(r *classReader, pattern string, p int) {
	GinkgoHelper()
	ends := r.class(nil, p)
	for b := range 256 {
		m := triedMatcher{pattern: pattern, input: string([]byte{byte(b)}), fold: r.fold}
		next, ok := m.bracket(p, 0)
		i := slices.IndexFunc(ends, func(e classEnd) bool { return e.set.has(byte(b)) })
		if ok != (i >= 0) || ok && ends[i].to != next {
			Fail(fmt.Sprintf("%#x at %d of %q", b, p, pattern))
		}
	}
}

func checkLong(pattern, input string) (matched bool, wrong string) {
	for _, fold := range []bool{false, true} {
		want := glibcMatch(pattern, input, fold)
		matched = matched || want
		switch {
		case MatchWildcards(pattern, input, fold) != want:
			return matched, "MatchWildcards"
		case matchLongText(new(plainText(pattern)), glibcInput(input), fold) != want:
			return matched, "matchLongText"
		}
		for size := 1; size <= min(3, len(pattern)); size++ {
			if matchLongText(inParts(pattern, pattern[len(pattern)-size:]), glibcInput(input), fold) != want {
				return matched, "matchLongText in parts"
			}
		}
	}
	for _, d := range []*text{new(plainText(pattern)), inParts(pattern, pattern[len(pattern)-min(2, len(pattern)):])} {
		switch {
		case amazonLike(input, d) != wholeLike(input, pattern):
			return matched, "amazonLike"
		case amazonLikeUnits(input, d) != wholeLikeUnits(input, pattern):
			return matched, "amazonLikeUnits"
		}
	}
	switch {
	case likeInSegments(input, pattern) != wholeLike(input, "*"+pattern):
		return matched, "likeLong"
	case unitsInSegments(input, pattern) != wholeLikeUnits(input, "*"+pattern):
		return matched, "likeUnitsLong"
	}
	return matched, ""
}

func glibcInput(s string) string {
	s, _, _ = strings.Cut(s, "\x00")
	return s
}

func FuzzLongMatch(f *testing.F) {
	for _, s := range [][2]string{
		{"*[t+-[=x=]]*b", "atb"}, {"[a-[a-[a-[", "[a-["}, {"*[!a-[=[=]=]]]", "q]"}, {"*?\u00e9*\xa9", "a\u00e9\xa9"}, {"[[:alpha:]-z]*", "b"},
	} {
		f.Add(s[0], s[1], uint8(3))
	}
	f.Fuzz(func(t *testing.T, pattern, input string, times uint8) {
		if len(pattern) > 1<<10 || len(input) > 1<<8 {
			t.Skip()
		}
		if _, wrong := checkLong(pattern, input); wrong != "" {
			t.Fatalf("%s of %q against %q", wrong, pattern, input)
		}
		// Repeated, the pattern outruns the budget of the tries.
		pattern = "*" + strings.Repeat(pattern, int(times%40))
		input = strings.Repeat(input, int(times%40))
		if _, wrong := checkLong(pattern, input); wrong != "" {
			t.Fatalf("%s of %q against %q", wrong, pattern, input)
		}
	})
}

var _ = Describe("The matching of a long pattern", func() {
	BeforeEach(func() {
		patience = 0
		DeferCleanup(func() { patience = 1 })
	})

	It("is that of a try at each place, on generated patterns", func() {
		g := matchGen{textGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 34))}} //nolint:gosec // generated patterns, not secrets
		matched, classes := 0, 0
		for range 1000 {
			pattern := g.pattern()
			input := g.input(pattern)
			if g.IntN(8) == 0 {
				n := 1 + g.IntN(60)
				pattern, input = "*"+strings.Repeat(pattern, n), strings.Repeat(input, n)
			}
			ok, wrong := checkLong(pattern, input)
			Expect(wrong).To(BeEmpty(), "%q against %q", pattern, input)
			if ok {
				matched++
				if strings.Contains(pattern, "[") {
					classes++
				}
			}
		}
		Expect(matched).To(BeNumerically(">", 40))
		Expect(classes).To(BeNumerically(">", 3))
	})

	It("goes on from an element as far as the shortest way to it allows", func() {
		// The first ']' leads to the second 't' of the pattern in two bytes.
		_, wrong := checkLong("+]*[t+-[=x=]]b*", "+]tb")
		Expect(wrong).To(BeEmpty())
	})

	It("tries the next place after one from which the value ends too soon", func() {
		// A '0' ends the expression at its second ']', and a ']' at its fourth,
		// so that the match from the second place is ahead of the first's.
		matched, wrong := checkLong(`*[]+-[=x=]\]]]`, "0]]")
		Expect(wrong).To(BeEmpty())
		Expect(matched).To(BeTrue())
	})

	It("goes on from the end of the literals it found", func() {
		// What follows them in the pattern is in the value before them alone.
		matched, wrong := checkLong("*ab*cd*", "zzcd"+strings.Repeat("z", 2*fewPlaces)+"ab")
		Expect(wrong).To(BeEmpty())
		Expect(matched).To(BeFalse())
	})

	It("finds literals in any case where case does not count", func() {
		matched, wrong := checkLong("*aab*", "aAb")
		Expect(wrong).To(BeEmpty())
		Expect(matched).To(BeTrue())
	})

	It("is Amazon S3's on every short pattern of characters and parts of them, each a part of the text", func() {
		pieces := []string{"?", "*", "\U0001f600", "\xf0\x9f", "\x98\x80", "a"}
		var inputs []string
		for n := range 4 {
			for in := range product(pieces[2:], n) {
				inputs = append(inputs, strings.Join(in, ""))
			}
		}
		for n := range 5 {
			for ps := range product(pieces, n) {
				d := new(text)
				for _, p := range ps {
					d.add(p, nil)
				}
				if n > 0 {
					d.cur = d.parts[0].s
				}
				whole := strings.Join(ps, "")
				for _, v := range inputs {
					Expect(amazonLike(v, d)).To(Equal(wholeLike(v, whole)), "%q in parts against %q", whole, v)
					Expect(amazonLikeUnits(v, d)).To(Equal(wholeLikeUnits(v, whole)), "%q in parts against %q, by units", whole, v)
				}
			}
		}
	})

	It("does not give the last segment what the one before it matched", func() {
		for _, v := range []string{"aébéé", "aébbéé"} {
			_, wrong := checkLong("*é*?b??", v)
			Expect(wrong).To(BeEmpty(), "%q", v)
		}
	})

	It("is that of the whole value, for values that hold a variable many times", func() {
		g := matchGen{textGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 36))}} //nolint:gosec // generated patterns, not secrets
		held := 0
		for range 1000 {
			small := []string{g.pick("a", "b", "[", "*"), g.pick("a", "?", "]", "-", `\`), g.pick(classBytes...), g.pick("a", "*", "b", "\u00e9", "\U0001f600", ":")}
			repeat := func(n int) string {
				unit := g.join(1+g.IntN(5), small...)
				return strings.Repeat(unit, 1+g.IntN(n)/len(unit))
			}
			// Both are often long enough to remember the walks of.
			env := Env{}
			referer, user := repeat(300)+g.pick("", "]", "b"), repeat(150)
			env.Add("aws:Referer", referer)
			env.Add("aws:username", user)
			op := variableOps[g.IntN(len(variableOps))]
			var d strings.Builder
			if op.matchesARNs() {
				d.WriteString("a:b:c:d:e:")
			}
			for range 1 + g.IntN(7) {
				d.WriteString(g.pick("*", "*[", "*", "]", "?", "${aws:Referer}", "${aws:referer}", "${aws:Referer}${aws:Referer}", "${aws:username}", repeat(4), repeat(1000)))
			}
			v := repeat(1500)
			if g.IntN(2) == 0 {
				v = strings.NewReplacer("${aws:Referer}", referer, "${aws:referer}", referer, "${aws:username}", user).Replace(d.String())
				v = strings.NewReplacer("*", g.pick("", "ab"), "?", "a", `\`, "", "[", "", "]", "").Replace(v)
			}
			if op.matchesARNs() && !strings.HasPrefix(v, "a:b:c:d:e:") {
				v = "a:b:c:d:e:" + v
			}
			env.Add("aws:UserAgent", v)
			if op.forSet() {
				env.Add("aws:UserAgent", repeat(1500))
			}
			c := Condition{Op: op, Key: "aws:UserAgent", Values: []string{d.String(), "*N${aws:Referer}", "*?N*"}}
			holds, _, same := sameAnswers(c, env)
			Expect(same).To(BeTrue(), "%v %q, referer %q, user %q, value %q", op, d.String(), referer, user, v)
			if holds {
				held++
			}
		}
		Expect(held).To(BeNumerically(">", 150))
	})

	It("is fnmatch's on every short pattern", func() {
		inputs := []string{""}
		for n := 1; n <= 4; n++ {
			for in := range product([]string{"a", "b", "["}, n) {
				inputs = append(inputs, strings.Join(in, ""))
			}
		}
		short := 1 + 3 + 9 + 27
		turn := 0
		for n := range 6 {
			for ps := range product([]string{"*", "?", "a", "b", "[a]", "[b"}, n) {
				pattern := strings.Join(ps, "")
				against := inputs[:short]
				if n > 3 {
					// Each of the many longer ones takes its turn at an input.
					turn = (turn + 1) % len(inputs)
					against = inputs[turn : turn+1]
				}
				for _, v := range against {
					want := glibcMatch(pattern, v, false)
					if MatchWildcards(pattern, v, false) != want || matchLongText(new(plainText(pattern)), v, false) != want {
						Fail(fmt.Sprintf("%q against %q", pattern, v))
					}
				}
			}
		}
	})

	It("reads a repeated value again where what follows it counts", func() {
		tails := []string{"", "[", "[:", "[:al", "[=", "[=a", "[=a=", "[.", "[.a", "[.a.", `\`, "a-", "a-[", "a-[.", "a-[.b", `a-\`, "a"}
		follow := []string{"", "x", "]", "-z", ":]", "pha:]", "=]", "a=]", ".]", "b.]", ":alpha:]", "[.a.]"}
		for _, tail := range tails {
			v := strings.Repeat("0", minReplay) + tail
			for _, first := range follow {
				for _, second := range follow {
					for _, start := range []string{"[!", "[0"} {
						pattern := start + v + first + v + second + "]k]"
						r := newClassReader(inParts(pattern, v), false)
						checkClass(r, pattern, 1)
					}
				}
			}
		}
	})

	It("walks a bracket expression that fails past the tries' limit once", func() {
		patience = 1
		m := fnmatcher{pattern: "*[b[." + strings.Repeat("a", 4000), input: strings.Repeat("a", fewPlaces) + "b"}
		Expect(m.match()).To(BeFalse())
		Expect(m.steps).To(BeNumerically("<", 5000))
	})

	It("goes on past a place a walk that matched every byte ended at", func() {
		pattern := "[[:cntrl:][x\x01-\xffab]"
		r := newClassReader(new(plainText(pattern)), false)
		r.every = 1
		checkClass(r, pattern, 1)
		checkClass(r, pattern, strings.Index(pattern, "[x")+1)
	})

	It("leaves an expression at the end of the member that matched", func() {
		// One member's rest goes past the place after another's.
		pattern := "[[=a[=a-[a-a-[].[.:"
		for every := range 5 {
			for p := range strings.Count(pattern, "") - 1 {
				r := newClassReader(new(plainText(pattern)), false)
				r.every = every + 1
				checkClass(r, pattern, 1)
				if pattern[p] == '[' {
					checkClass(r, pattern, p+1)
				}
			}
		}
	})

	It("does not answer from what it read of another pattern", func() {
		r := new(classReader)
		for _, pattern := range []string{"[" + strings.Repeat("x", 3*checkEvery) + "]", "[" + strings.Repeat("y", 4*checkEvery) + "]"} {
			r.set(new(plainText(pattern)), false)
			checkClass(r, pattern, 1)
		}
	})

	It("reads each bracket expression as fnmatcher.bracket does, for every byte", func() {
		g := matchGen{textGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 35))}} //nolint:gosec // generated patterns, not secrets
		for range 400 {
			pattern := g.pattern()
			if g.IntN(20) == 0 {
				pattern = strings.Repeat(pattern, 1+3000/len(pattern))
			}
			pattern = "[" + pattern
			whole := glibcInput(pattern)
			every := 1 + g.IntN(5)
			v := pattern[len(pattern)-min(len(pattern), 1+g.IntN(80)):]
			for _, t := range []*text{new(plainText(pattern)), inParts(pattern, v)} {
				for _, fold := range []bool{false, true} {
					r := newClassReader(t, fold)
					r.every = every
					at := []int{1}
					for i := range len(whole) {
						if i > 0 && whole[i] == '[' && len(at) < 6 {
							at = append(at, i+1)
						}
					}
					for _, p := range at {
						checkClass(r, whole, p)
					}
				}
			}
		}
	})

	It("ends a collating symbol past the '.' that opens it, though an earlier one ends there", func() {
		pattern := "[a[.q[.]b.]k]"
		r := newClassReader(new(plainText(pattern)), false)
		for p := range len(pattern) {
			if pattern[p] == '[' {
				checkClass(r, pattern, p+1)
			}
		}
	})

	It("tells a class's name from one that it begins", func() {
		for _, name := range []string{"xdigit", "xdigits", "xdigitss", "digits", "alphaa"} {
			pattern := "[[:" + name + ":]b]"
			checkClass(newClassReader(new(plainText(pattern)), false), pattern, 1)
		}
	})

	It("reads a class name to glibc's limit, however the request's values hold it", func() {
		for name := charClassMaxLength - 3; name < charClassMaxLength+3; name++ {
			for _, held := range []int{0, 1, 700, name} {
				for _, end := range []string{":]b]", "z]", ":b]", "]", ""} {
					v := "[:" + strings.Repeat("a", held)
					pattern := "[b" + v + strings.Repeat("a", name-held) + end
					for _, t := range []*text{inParts(pattern, v), inParts(pattern, strings.Repeat("a", 700))} {
						checkClass(newClassReader(t, false), pattern, 1)
					}
				}
			}
		}
	})
})

var _ = Describe("The cost of matching a condition's values", func() {
	// Each document takes the place of one that cost the policy's length, or
	// the variables' lengths together, at each place of the request's value.
	DescribeTable("is not the product of the policy's length and the request's",
		func(op Operator, d, referer, v string, most int) {
			const size, header = 32 << 10, 2048
			// What stands between two % fills one value; without them d is
			// each value of a list.
			values := slices.Repeat([]string{d}, size/(len(d)+3))
			if parts := strings.Split(d, "%"); len(parts) == 3 {
				values = []string{parts[0] + strings.Repeat(parts[1], size/len(parts[1])) + parts[2]}
			}
			var env Env
			env.Add("aws:Referer", strings.Repeat(referer, header/len(referer)))
			ds := newConditionTexts(env, values, nil)
			defer ds.release()
			match, _, _ := variableForm(op)
			v = strings.Repeat(v, header/len(v))
			Expect(anyText([]string{v}, ds, match)).To(BeFalse())
			Expect(ds.work.walked).To(BeNumerically("<", most*size))
		},
		Entry("a bracket expression", OpStringLike, "*[%x%]", "a", "a", 20),
		Entry("a bracket expression of a repeated variable", OpStringLike, "*[!a%${aws:Referer}%]", "b", "a", 20),
		Entry("a bracket expression of variables that end in a class", OpStringLike, "*[!a%${aws:Referer}%]", "b[:alpha:]", "a", 20),
		Entry("a bracket expression of variables that end in a class name left open", OpStringLike, "*[%${aws:Referer}%]N",
			"[:"+strings.Repeat("a", 2040), "a", 20),
		Entry("a bracket expression that never closes, in each of a list", OpStringLike, "*[${aws:Referer}", "b", "a", 200),
		Entry("expressions that never close, each in the one before", OpStringLike, "*[!a%a-[%", "a", "[a-", 32),
		Entry("expressions that never close, before any star", OpStringLike, "%[a-%*", "a", "[a-", 24),
		Entry("expressions that never close, after the last star", OpStringLike, "*"+strings.Repeat("[", 2000), "a", "[", 100),
		Entry("a repeated variable after an expression that matched every byte before its end", OpStringLike,
			"*[[:cntrl:] -`b-${aws:Referer}][b-%${aws:Referer}b-%]N", "\xff"+strings.Repeat("a", 7999), "a", 20),
		Entry("a repeated variable after an expression that one of its bytes left", OpStringLike,
			"*[b${aws:Referer}][%${aws:Referer}%]N", "a"+strings.Repeat("x", 7999), "a", 20),
		Entry("literals after the last star", OpStringLike, "*"+strings.Repeat("a", 4000)+"N", "a", "a", 20),
		Entry("question marks after the last star", OpStringLike, "*a"+strings.Repeat("?", 4000)+"N", "a", "a", 20),
		Entry("bracket expressions between stars", OpStringLike, "*"+strings.Repeat("[a]", 300)+"N*", "a", "a", 130),
	)

	DescribeTable("counts what it reads of a pattern before a try goes on",
		func(d, referer, v string) {
			var env Env
			env.Add("aws:Referer", referer)
			ds := newConditionTexts(env, []string{d}, nil)
			defer ds.release()
			Expect(anyText([]string{v}, ds, textLike)).To(BeFalse())
			Expect(ds.work.walked).To(BeNumerically(">=", 4000))
		},
		Entry("the stars of a variable", "${aws:Referer}", strings.Repeat("*", 4000)+"b", "a"),
		Entry("an expression that never closes", "*["+strings.Repeat("x", 4000), "", "["),
	)

	It("tries a long expression at a few places without reading it for every byte", func() {
		var env Env
		env.Add("aws:Referer", "b"+strings.Repeat("a", 7999))
		d := "*[a${aws:Referer}][" + strings.Repeat("[.a.][:", 40000) + "]N"
		ds := newConditionTexts(env, []string{d}, nil)
		defer ds.release()
		Expect(anyText([]string{"ab"}, ds, textLike)).To(BeFalse())
		// A pass after the tries would read a third of it again.
		Expect(ds.work.walked).To(BeNumerically("<", (len(d)+8000)*11/10))
	})

	It("tries each of a list at one place without a pass, up to the longest class name", func() {
		var env Env
		env.Add("aws:Referer", "[:"+strings.Repeat("a", charClassMaxLength-8))
		ds := newConditionTexts(env, slices.Repeat([]string{"*[${aws:Referer}]N"}, 100), nil)
		defer ds.release()
		Expect(anyText([]string{"a"}, ds, textLike)).To(BeFalse())
		Expect(ds.work.passed).To(BeZero())
	})

	It("tries each of a list at a few places, though the request's value takes a pass of its own", func() {
		var env Env
		env.Add("aws:Referer", "*[!"+strings.Repeat("a", 4000))
		ds := newConditionTexts(env, slices.Repeat([]string{"?${aws:Referer}"}, 100), nil)
		defer ds.release()
		Expect(anyText([]string{"bb"}, ds, textLike)).To(BeFalse())
		// A pass for each is over 400,000 steps.
		Expect(ds.work.passed).To(BeNumerically("<", 62500))
	})

	It("tries the segments of one pattern for no longer than one reading of the request", func() {
		var env Env
		env.Add("aws:Referer", strings.Repeat("a", 8000))
		d := strings.Repeat("*[b"+strings.Repeat("${aws:Referer}", 24)+"]N", 12) + "x"
		ds := newConditionTexts(env, []string{d}, nil)
		defer ds.release()
		Expect(anyText([]string{strings.Repeat("bN", 12)}, ds, textLike)).To(BeFalse())
		Expect(ds.work.walked).To(BeNumerically("<", 120*(len(d)+8000)))
	})

	It("reads a value that a pattern names many times once for a few places too", func() {
		d := "*[" + strings.Repeat("${aws:Referer}", 300)
		env := Env{}
		env.Add("aws:Referer", strings.Repeat("a", 8000))
		ds := newConditionTexts(env, []string{d}, nil)
		defer ds.release()
		Expect(anyText([]string{strings.Repeat("b", fewPlaces)}, ds, textLike)).To(BeFalse())
		Expect(ds.work.walked).To(BeNumerically("<", 40*(len(d)+8000)))
	})

	DescribeTable("tries the patterns of a list for no longer than one reading of the request and what their passes take",
		func(size, places int, referer string, list ...string) {
			env := Env{}
			env.Add("aws:Referer", referer)
			n := 0
			for _, d := range list {
				n += len(d) + 3
			}
			patterns := slices.Repeat(list, max(1, size/n))
			ds := newConditionTexts(env, patterns, nil)
			defer ds.release()
			Expect(anyText([]string{strings.Repeat("b", places)}, ds, textLike)).To(BeFalse())
			w := ds.work
			Expect(w.walked).To(BeNumerically("<", 90*(size+len(referer))+fewSteps*len(patterns)+(1+fewPlaces)*w.passed))
			if strings.HasPrefix(referer, "a") {
				// A pass remembers what the expression does in the header.
				Expect(w.walked).To(BeNumerically("<", 200*(size+len(referer))))
			}
		},
		func() []TableEntry {
			// A header longer than the steps any segment may take.
			const most, small, header = 1 << 12, 1 << 9, 4100
			literal := strings.Repeat("a", header)
			open, not, stars := "*["+literal[2:], "*[!"+literal[3:], strings.Repeat("*", header)
			const alone, inside = "${aws:Referer}", "*[${aws:Referer}"
			return []TableEntry{
				Entry("fewer places than a pass costs", most, readCost-1, literal, inside),
				Entry("as many places as are tried first", most, fewPlaces, literal, inside),
				Entry("expressions between stars", small, 200, literal, strings.Repeat("*[!${aws:Referer}]", 50)+"*N"),
				Entry("the variable alone", small, fewPlaces, open, alone),
				Entry("the variable alone, for a value of two bytes", small, 2, open, alone),
				Entry("the variable alone and in an expression", small, fewPlaces, open, alone, inside),
				Entry("the variable after a '?'", small, fewPlaces, not, "?"+alone),
				Entry("the variable alone, with no bracket expression", small, fewPlaces, "*b?"+literal[3:], alone),
				Entry("a variable of stars", small, fewPlaces, stars, alone+"N"),
			}
		}(),
	)

	It("reads no further than a short value reaches", func() {
		var env Env
		env.Add("aws:Referer", strings.Repeat("x", 8000))
		for _, d := range []string{"*${aws:Referer}N", "*${aws:Referer}N*", "?${aws:Referer}*", "*b${aws:Referer}?*"} {
			ds := newConditionTexts(env, []string{strings.Replace(d, "$", strings.Repeat("${aws:Referer}", 7)+"$", 1)}, nil)
			ds.work.joined = nil
			Expect(anyText([]string{"bb"}, ds, textLike)).To(BeFalse(), d)
			Expect(ds.work.joined).To(BeNil(), d)
			Expect(anyText([]string{"bb"}, ds, func(_ string, d *text) bool {
				s, _ := newLikeSegment(d, 1, 2)
				// A value that holds no wildcard is read at once.
				return s.last || s.size > 8001
			})).To(BeFalse(), d)
			ds.release()
		}
		m := fnmatcher{pattern: strings.Repeat("a", 1000)}
		Expect(m.segmentSize(0, 10)).To(Equal(segmentSize{least: 11, about: 11, more: true}))
	})

	It("remembers a bracket expression's walks in about two bytes for each of the policy's", func() {
		const size, starts = 32 << 10, 40
		for _, unit := range []string{"a-[", "x", "[:alpha:]", "${v}a-[", "${v}"} {
			ends := []string{""}
			if unit == "a-[" || unit == "${v}a-[" {
				ends = []string{"", "]", "\xff"}
			}
			for _, end := range ends {
				// Each '[' starts an expression.
				d := "[!" + strings.Repeat("a-[", starts) + strings.Repeat(unit, size/len(unit)) + end
				v := &requestValue{s: strings.Repeat("a-[", starts)}
				if unit == "${v}" {
					// Each copy leaves a class name open.
					v.s = "[:" + strings.Repeat("a", 2040)
				}
				t := new(text)
				for i, part := range strings.Split(d, "${v}") {
					if i > 0 {
						t.add(v.s, v)
					}
					t.add(part, nil)
				}
				t.cur = t.parts[0].s
				r := newClassReader(t, false)
				for i := range starts {
					r.class(nil, 1+3*i)
				}
				Expect(len(r.tables)).To(BeNumerically("<=", len(d)/checkEvery+1), "%s %s", unit, end)
				Expect(len(r.skips)).To(BeNumerically("<=", len(d)/checkEvery+1), "%s %s", unit, end)
				Expect(t.work.walked).To(BeNumerically("<", 25*size), "%s %s", unit, end)
			}
		}
	})

	It("remembers a request's value from few of its places, though an expression starts at many", func() {
		v := strings.Repeat("a-[", 300)
		t := inParts("[!"+strings.Repeat(v, 4), v)
		r := newClassReader(t, false)
		for i := range 300 {
			r.class(nil, 2+3*i+3)
		}
		Expect(len(t.parts[1].v.replays)).To(BeNumerically("<", 10))
	})

	It("does not depend on the value matched before", func() {
		d := plainText("*?" + strings.Repeat("a", 40) + "b*")
		for range 2 {
			for _, tail := range []string{"b", "c"} {
				v := "\U0001f600" + strings.Repeat("a", 3000) + tail
				Expect(amazonLikeUnits(v, &d)).To(Equal(tail == "b"))
				Expect(amazonLike(v, &d)).To(Equal(tail == "b"))
				Expect(matchText(&d, v, false)).To(Equal(tail == "b"))
			}
		}
	})

	It("does not depend on the values a pool's earlier texts were matched for", func() {
		for _, referer := range []string{"b", "c"} {
			var env Env
			env.Add("aws:Referer", strings.Repeat(referer, 100))
			ds := newConditionTexts(env, []string{"*[${aws:Referer}]*"}, nil)
			Expect(anyText([]string{strings.Repeat("a", 9000) + "b"}, ds, textLike)).To(Equal(referer == "b"))
			ds.release()
			Expect(ds.t).To(BeZero())
			Expect(ds.values.byKey).To(BeEmpty())
			Expect(ds.values.one.leaves).To(BeEmpty())
			ds.values.one.leaves = nil
			Expect(ds.values.one).To(BeZero())
			Expect(ds.work.long.of).To(BeEmpty())
			Expect(ds.work.long.present).To(BeZero())
		}
	})
})
