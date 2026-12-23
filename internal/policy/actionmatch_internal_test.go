package policy

import (
	"math/rand/v2"
	"strings"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
)

var bothReleases = []denc.Release{denc.Squid, denc.Tentacle}

// matchEachName is the reference MatchAction is held to, actpairs' loop as it
// stands in radosgw: the pattern is matched against each name by itself.
func matchEachName(dst *ActionSet, pattern string, r denc.Release) bool {
	matched := false
	first := Action(0)
	for _, all := range []Action{S3All, S3ObjectLambdaAll, IAMAll, STSAll, SNSAll, OrganizationsAll} {
		covered := true
		for a := first; a < all; a++ {
			if !Known(a, r) {
				continue
			}
			if MatchPolicy(pattern, actionNames[a], true) {
				dst.Set(a)
				matched = true
			}
			covered = covered && dst.Has(a)
		}
		if covered {
			dst.Set(all)
		}
		first = all + 1
	}
	return matched
}

// patternGen writes patterns near an action's name, so that many match.
type patternGen struct{ *rand.Rand }

func (g patternGen) pick(vs ...string) string { return vs[g.IntN(len(vs))] }

func (g patternGen) otherCase(c byte) string {
	if g.IntN(4) == 0 {
		return swapASCII(string(c))
	}
	return string(c)
}

func swapASCII(s string) string {
	if u := strings.ToUpper(s); u != s {
		return u
	}
	return strings.ToLower(s)
}

// noise is a piece of a pattern's grammar, whole or broken.
func (g patternGen) noise() string {
	return g.pick("*", "**", "?", "*?", "[", "]", "[]", "[!", "[^", "-", `\`, `\\`, "[:alpha:]", "[:upper:]", "[:lower:]",
		"[:digit:]", "[:nope:]", "[:", ":]", "[:al", "[=", "=]", "[=e=]", "[=E=]", "[=ab=]", "[.", ".]", "[.e.]", "[.E.]", "[.ab.]",
		"a-z", "A-Z", "z-a", "a-", "-z", `a-\z`, "[.a.]-[.z.]", ":", "\x00", "\xff", "e", "t", "G", "3")
}

// class is a bracket expression that often holds c.
func (g patternGen) class(c byte) string {
	var b strings.Builder
	b.WriteString(g.pick("[", "[", "[", "[!", "[^"))
	for range g.IntN(5) {
		b.WriteString(g.noise())
	}
	if g.IntN(4) != 0 {
		b.WriteString(g.otherCase(c))
	}
	for range g.IntN(3) {
		b.WriteString(g.noise())
	}
	if g.IntN(20) == 0 {
		b.WriteString(strings.Repeat(g.noise(), g.IntN(60)))
	}
	if g.IntN(15) != 0 {
		b.WriteByte(']')
	}
	return b.String()
}

func (g patternGen) pattern() string {
	if g.IntN(20) == 0 {
		var b strings.Builder
		for range g.IntN(12) {
			b.WriteString(g.noise())
		}
		return b.String()
	}
	name := actionNames[g.IntN(int(ActionCount))]
	wild := 2 + g.IntN(12)
	var b strings.Builder
	for i := 0; i < len(name); i++ {
		c := name[i]
		if c == ':' && g.IntN(40) != 0 || g.IntN(wild) != 0 {
			b.WriteString(g.otherCase(c))
			continue
		}
		switch g.IntN(8) {
		case 0, 1:
			b.WriteString(strings.Repeat("*", 1+g.IntN(3)))
			i += g.IntN(5)
		case 2:
			b.WriteByte('?')
		case 3:
			b.WriteString(`\` + g.otherCase(c))
		case 4, 5, 6:
			b.WriteString(g.class(c))
		default:
			b.WriteString(g.noise())
		}
	}
	return b.String()
}

// sameMatch holds MatchAction to matchEachName for pattern, starting
// from the actions in held, and returns whether it matched.
func sameMatch(pattern string, held ActionSet, r denc.Release) (matched, same bool) {
	got, want := held, held
	gotOK, wantOK := MatchAction(&got, pattern, r), matchEachName(&want, pattern, r)
	return wantOK, got == want && gotOK == wantOK
}

// FuzzMatchAction holds MatchAction to a match of the pattern against each
// name by itself, on both releases, and the walks an actionMatcher remembers
// to bracket's own answers, for each byte and in either order.
func FuzzMatchAction(f *testing.F) {
	for _, s := range []string{
		"s3:*", "S3:g?t*", "s3:Get[OB]*", "s3:Get[^O]*", `s3:\G*`, "s3:*[[:upper:]]*", "s3:*[[=O=]]*", "s3:*[[.o.]-[.p.]]*",
		"s3:*[xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxt]*", "s3:*[[.[.[.[.[.[.", "s3:*[a-[=]=]b]*",
		"[s-t][3n]*:*", "s3:********G********", "s3:*[", "s3:*[]", "iam:*[!a-z]?*[[:nope:]a]", "a:b:c", "s3", ":", "s3:Get\x00:x", "s3\x00:Get*",
	} {
		f.Add(s, uint16(3))
	}
	g := patternGen{rand.New(rand.NewPCG(30, 30))} //nolint:gosec // generated patterns, not secrets
	for range 200 {
		f.Add(g.pattern(), uint16(g.IntN(1<<16))) //nolint:gosec // below 1<<16
	}
	f.Fuzz(func(t *testing.T, pattern string, held uint16) {
		if len(pattern) > maxFuzzText {
			return
		}
		// Actions held already put a service's All in reach.
		var before ActionSet
		for a := range ActionCount {
			if held&(1<<(a%16)) != 0 {
				before.Set(a)
			}
		}
		for _, r := range bothReleases {
			if _, same := sameMatch(pattern, before, r); !same {
				t.Fatalf("on %s: MatchAction of %q differs from a match of each name", r, pattern)
			}
		}
		w := newPatternWalks()
		for p := 1; p <= min(len(pattern), 64); p++ {
			if pattern[p-1] != '[' {
				continue
			}
			for range 2 {
				for b := range 256 {
					m := fnmatcher{pattern: pattern, input: string([]byte{byte(b)}), fold: true}
					next, ok := m.bracket(p, 0)
					if gotNext, gotOK := w.class(pattern, p, byte(b)); gotOK != ok || ok && gotNext != next {
						t.Fatalf("the class at %d of %q answers %d, %t for %#x, bracket %d, %t", p, pattern, gotNext, gotOK, b, next, ok)
					}
				}
			}
		}
	})
}

var _ = Describe("MatchAction beside a match of each name", func() {
	It("gives the same answer on generated patterns, on both releases", func() {
		g := patternGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 30))} //nolint:gosec // generated patterns, not secrets
		matched, classed := 0, 0
		for range 20000 {
			pattern := g.pattern()
			var held ActionSet
			if g.IntN(2) == 0 {
				held = AllValue()
				for range 1 + g.IntN(3) {
					a := Action(g.IntN(int(ActionCount))) //nolint:gosec // below ActionCount
					held[a/64] &^= 1 << (a % 64)
				}
			}
			for _, r := range bothReleases {
				hit, same := sameMatch(pattern, held, r)
				Expect(same).To(BeTrue(), "on %s, %q", r, pattern)
				if hit {
					matched++
					if strings.Contains(pattern, "[") {
						classed++
					}
				}
			}
		}
		Expect(matched).To(BeNumerically(">", 4000), "patterns that match an action")
		Expect(classed).To(BeNumerically(">", 800), "patterns with a bracket that match an action")
	})

	DescribeTable("gives the same answer where one walk could stand for another",
		func(pattern string, matches bool) {
			for _, r := range bothReleases {
				hit, same := sameMatch(pattern, ActionSet{}, r)
				Expect(same).To(BeTrue(), "on %s", r)
				Expect(hit).To(Equal(matches), "on %s", r)
			}
		},
		Entry("a class at one index in the service and in the name", "s[3]*:*[t]*", true),
		Entry("a letter's two cases in an equivalence class", "s3:*[[=o=]]bject", false),
		Entry("the other of its cases", "s3:*[[=O=]]bject", true),
		Entry("question marks after a run of stars, as many as the longest name has bytes", "iam:**"+strings.Repeat("?", 34), true),
		Entry("one question mark more", "iam:**"+strings.Repeat("?", 35), false),
		Entry("a NUL in each component", "s3\x00x:Get\x00Object", false),
		Entry("a NUL after a pattern that matches", "s3\x00x:Get*\x00x", true),
	)

	It("knows only names of one colon and of ASCII, as its split and its walks need", func() {
		for a, name := range actionNames {
			Expect(strings.Count(name, ":")).To(Equal(1), "action %d", a)
			Expect(strings.IndexFunc(name, func(r rune) bool { return r >= 0x80 || r == 0 })).To(BeNumerically("<", 0), name)
		}
		var names []string
		for _, svc := range actionServices {
			names = append(names, svc.name)
			for a := svc.first; a <= svc.all; a++ {
				Expect(actionNames[a]).To(HavePrefix(svc.name + ":"))
			}
		}
		Expect(names).To(Equal([]string{"s3", "s3-object-lambda", "iam", "sts", "sns", "organizations"}))
	})
})

var _ = Describe("The walks of an action pattern", func() {
	// walked is how many bytes the walks cover in a match of pattern.
	walked := func(pattern string) (covered int, matched ActionSet) {
		am := newActionMatcher()
		for _, w := range []*patternWalks{&am.service, &am.name} {
			class, stars := w.walkClass, w.walkStars
			w.walkClass = func(pattern string, p int, b byte) (int, bool) {
				next, ok := class(pattern, p, b)
				if next == 0 {
					covered += len(pattern) - p
				} else {
					covered += next - p
				}
				return next, ok
			}
			w.walkStars = func(pattern string, p int) int {
				end := stars(pattern, p)
				covered += end - p
				return end
			}
		}
		matched = am.match(pattern)
		return covered, matched
	}

	const long = 1 << 14
	fill := func(s string) string { return strings.Repeat(s, long/len(s)) }
	// Without a memory of them the walks of each of these cover it once for
	// each name, or for each place in each name: 82 times and more.
	DescribeTable("cover a long pattern at most once for each letter of the names",
		func(pattern string, times int, matches bool) {
			covered, matched := walked(pattern)
			Expect(matched.IsZero()).To(Equal(!matches))
			Expect(covered).To(And(BeNumerically(">=", long/2), BeNumerically("<=", times*len(pattern))))
		},
		Entry("a class that ends in a letter", "s3:*["+fill("x")+"t]*", 52, true),
		Entry("a class that negates", "s3:*[^"+fill("x")+"t]*", 52, true),
		Entry("a class of equivalence classes", "s3:*["+fill("[=1=]")+"t]*", 52, true),
		Entry("a class of ranges of collating symbols", "s3:*["+fill("[.1.]-[.2.]")+"t]*", 52, true),
		Entry("a class nothing closes", "s3:*["+fill("x"), 52, false),
		Entry("an unclosed collating symbol", "s3:*["+fill("[."), 52, false),
		Entry("a class in the service", "["+fill("x")+"s]3:Get*", 26, true),
		Entry("a run of stars", "s3:"+fill("*")+"Object", 1, true),
		Entry("runs of stars apart", "s3:"+fill("*")+"G"+fill("*")+"t", 1, true),
		Entry("a run of stars in the service", "s"+fill("*")+"3:Get*", 1, true),
	)

	// A [:name:] holds colons, and an action's name has one.
	It("walk nothing of a pattern whose length is all in letters, escapes, question marks or colons", func() {
		for _, pattern := range []string{"s3:Get" + fill("x"), "s3:*" + fill("?"), "s3:" + fill(`\G`), fill("s") + ":Get*", "s3" + fill(":"), "s3:*[" + fill("[:alpha:]") + "]*"} {
			covered, matched := walked(pattern)
			Expect(covered).To(BeZero())
			Expect(matched.IsZero()).To(BeTrue())
		}
	})
})
