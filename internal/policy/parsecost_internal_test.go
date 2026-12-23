package policy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"log/slog"
	"math/rand/v2"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
)

// scanPrincipal and scanResource are the reference the statement's sets are
// held to: each compares an entry with every entry its list holds.
func scanPrincipal(ps []Principal, pr Principal) []Principal {
	same := func(q Principal) bool {
		return q.Kind == pr.Kind && q.Account == pr.Account && (q.Kind == PrincipalService || q.ID == pr.ID)
	}
	if slices.ContainsFunc(ps, same) {
		return ps
	}
	return append(ps, pr)
}

func scanResource(as []ARN, a ARN) []ARN {
	if slices.Contains(as, a) {
		return as
	}
	return append(as, a)
}

// parsed is the policy p reads, which must parse.
func parsed(p *parser) *Policy {
	GinkgoHelper()
	pol, err := p.parse()
	Expect(err).NotTo(HaveOccurred())
	return pol
}

func quoted(values []string) string {
	return `["` + strings.Join(values, `","`) + `"]`
}

// numbered is n values, format's with the numbers from 0 modulo distinct.
func numbered(format string, n, distinct int) []string {
	vs := make([]string, n)
	for i := range vs {
		vs[i] = fmt.Sprintf(format, i%distinct)
	}
	return vs
}

// counted is how many keys the sets of a statement take to parse text: one
// for each entry added and one for each entry it is compared with.
func counted(text string, r denc.Release) int {
	GinkgoHelper()
	p := newParser(text, ParseOptions{Tenant: new("t"), Release: r})
	n := 0
	for _, d := range []*distinct[Principal]{&p.principals, &p.notPrincipals} {
		key := d.key
		d.key = func(pr Principal) Principal { n++; return key(pr) }
	}
	for _, d := range []*distinct[ARN]{&p.resources, &p.notResources} {
		key := d.key
		d.key = func(a ARN) ARN { n++; return key(a) }
	}
	parsed(p)
	return n
}

var _ = Describe("Parse's sets of a statement's principals and resources", func() {
	const (
		account  = "%05x"
		resource = "arn:aws:s3:::%05x"
	)
	inStatement := func(members string) string {
		return `{"Statement":[{"Effect":"Deny",` + members + `}]}`
	}
	DescribeTable("compare an entry with a bounded number of others, however many there are",
		func(format string, distinct int, document func(values []string) string) {
			const n = 2000
			for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
				small := counted(document(numbered(format, n, distinct)), r)
				large := counted(document(numbered(format, 2*n, distinct)), r)
				Expect(small).To(BeNumerically(">=", n), "on %s: the count covers every entry", r)
				Expect(large-small).To(BeNumerically("<=", (scannedList+1)*n),
					"on %s: %d entries take %d keys and %d take %d", r, n, small, 2*n, large)
			}
		},
		Entry("distinct principals", account, 1<<20, func(vs []string) string {
			return inStatement(`"Principal":{"AWS":` + quoted(vs) + `}`)
		}),
		Entry("distinct principals excepted", account, 1<<20, func(vs []string) string {
			return inStatement(`"NotPrincipal":{"AWS":` + quoted(vs) + `}`)
		}),
		Entry("distinct principals excepted in an object each", account, 1<<20, func(vs []string) string {
			return inStatement(`"NotPrincipal":[{"AWS":"` + strings.Join(vs, `"},{"AWS":"`) + `"}]`)
		}),
		Entry("distinct resources", resource, 1<<20, func(vs []string) string {
			return inStatement(`"Resource":` + quoted(vs))
		}),
		Entry("distinct resources excepted", resource, 1<<20, func(vs []string) string {
			return inStatement(`"NotResource":` + quoted(vs))
		}),
		Entry("as many repeats as a list scanned holds", resource, scannedList, func(vs []string) string {
			return inStatement(`"Resource":` + quoted(vs))
		}),
		Entry("repeats past the list scanned", account, scannedList+1, func(vs []string) string {
			return inStatement(`"Principal":{"AWS":` + quoted(vs) + `}`)
		}),
	)

	// Clearing a set costs its capacity, so one long statement would make
	// each statement after it as costly.
	It("keep nothing of a long statement for the next", func() {
		principals, resources := quoted(numbered(account, 100, 100)), quoted(numbered(resource, 100, 100))
		// A statement names a principal type once, until an object in an
		// array closes: hence NotPrincipal's array.
		long := `"NotPrincipal":[{"AWS":` + principals + `}],"Principal":{"AWS":` + principals +
			`},"Resource":` + resources + `,"NotResource":` + resources
		p := newParser(`{"Statement":[{`+long+`}]}`, ParseOptions{Release: denc.Tentacle})
		parsed(p)
		Expect(p.principals.held).To(HaveLen(100))

		p = newParser(`{"Statement":[{`+long+`},{}]}`, ParseOptions{Release: denc.Tentacle})
		parsed(p)
		Expect(p.principals.held).To(BeNil())
		Expect(p.notPrincipals.held).To(BeNil())
		Expect(p.resources.held).To(BeNil())
		Expect(p.notResources.held).To(BeNil())
	})

	DescribeTable("hold what a scan of the list holds", func(ctx SpecContext, r denc.Release, tenant *string) {
		// Dropped principals log a warning each; keep them out of the output.
		oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
		slog.SetDefault(slog.New(slog.DiscardHandler))
		DeferCleanup(func() {
			slog.SetDefault(oldLogger)
			log.SetOutput(oldWriter)
			log.SetFlags(oldFlags)
		})
		rng := rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 22)) //nolint:gosec // generated documents, not secrets
		// name is one or two of three letters, so names differ in case alone,
		// and two fields run together may read as two others do.
		name := func() string {
			const letters = "abA"
			b := make([]byte, 1+rng.IntN(2))
			for i := range b {
				b[i] = letters[rng.IntN(len(letters))]
			}
			return string(b)
		}
		type entry struct{ typ, value string }
		// pick is up to 40 entries, each under one of formats with a name for
		// each "#", so a list falls on either side of scannedList and holds
		// repeats.
		pick := func(formats []entry) []entry {
			es := make([]entry, rng.IntN(40))
			for i := range es {
				f := formats[rng.IntN(len(formats))]
				for strings.Contains(f.value, "#") {
					f.value = strings.Replace(f.value, "#", name(), 1)
				}
				es[i] = f
			}
			return es
		}
		types := []entry{
			{"AWS", "#"},
			{"AWS", "*"},
			{"AWS", "arn:aws:iam::#:root"},
			{"AWS", "arn:aws:iam::#:user/#"},
			{"AWS", "arn:aws:iam::#:role/#"},
			{"AWS", "arn:aws:sts::#:assumed-role/#/#"},
			{"AWS", "a/b"},
			{"Federated", "arn:aws:iam::a:oidc-provider/#"},
			{"Federated", "arn:aws:iam::a:oidc-provider/*"},
			{"Service", "#"},
			{"Service", "?"},
			{"CanonicalUser", "#"},
		}
		arns := []entry{
			{"", "arn:aws:s3:::#"},
			{"", "arn:aws:s3::*:#"},
			{"", "arn:aws:s3:#::#"},
			{"", "arn:aws:sns:::#"},
			{"", "arn:*:s3:::#"},
			{"", "*"},
		}
		if tenant == nil {
			// A policy with a tenant may name no other account.
			arns = append(arns, entry{"", "arn:aws:s3::#:#"}, entry{"", "arn:aws:s3:#:#:#"})
		} else {
			arns = append(arns, entry{"", "arn:aws:s3::" + *tenant + ":#"})
		}
		opts := ParseOptions{Tenant: tenant, Release: r, Context: ctx}
		// alone is the statement a document of these members parses to.
		alone := func(members string) *Statement {
			return parsed(newParser(inStatement(members), opts)).Statements[0]
		}
		for range 200 {
			var text strings.Builder
			var want []*Statement
			for range 3 {
				w := &Statement{Effect: Deny}
				// Principal takes a type once, so its entries are grouped.
				named := pick(types)
				slices.SortStableFunc(named, func(a, b entry) int { return strings.Compare(a.typ, b.typ) })
				var principal []string
				for _, typ := range []string{"AWS", "CanonicalUser", "Federated", "Service"} {
					var vs []string
					for _, e := range named {
						if e.typ != typ {
							continue
						}
						vs = append(vs, e.value)
						for _, pr := range alone(`"Principal":{"` + typ + `":"` + e.value + `"}`).Principals {
							held := len(w.Principals)
							w.Principals = scanPrincipal(w.Principals, pr)
							w.droppedOpenPrincipal = w.droppedOpenPrincipal || len(w.Principals) == held && countsAsEveryone(pr)
						}
					}
					if len(vs) > 0 {
						principal = append(principal, `"`+typ+`":`+quoted(vs))
					}
				}
				var excepted []string
				for _, e := range pick(types) {
					object := `{"` + e.typ + `":"` + e.value + `"}`
					excepted = append(excepted, object)
					for _, pr := range alone(`"NotPrincipal":` + object).NotPrincipals {
						w.NotPrincipals = scanPrincipal(w.NotPrincipals, pr)
					}
				}
				var resources, notResources []string
				for _, e := range pick(arns) {
					resources = append(resources, `"`+e.value+`"`)
					w.Resources = scanResource(w.Resources, alone(`"Resource":"` + e.value + `"`).Resources[0])
				}
				for _, e := range pick(arns) {
					notResources = append(notResources, `"`+e.value+`"`)
					w.NotResources = scanResource(w.NotResources, alone(`"Resource":"` + e.value + `"`).Resources[0])
				}
				if len(want) > 0 {
					text.WriteByte(',')
				}
				fmt.Fprintf(&text, `{"Effect":"Deny","NotPrincipal":[%s],"Principal":{%s},"Resource":[%s],"NotResource":[%s]}`,
					strings.Join(excepted, ","), strings.Join(principal, ","), strings.Join(resources, ","), strings.Join(notResources, ","))
				want = append(want, w)
			}
			doc := `{"Statement":[` + text.String() + `]}`
			Expect(parsed(newParser(doc, opts)).Statements).To(Equal(want), "on %s, of %s", r, doc)
		}
	},
		Entry("on Squid, for a tenant", denc.Squid, new("t")),
		Entry("on Squid, for no tenant", denc.Squid, nil),
		Entry("on Tentacle, for a tenant", denc.Tentacle, new("t")),
		Entry("on Tentacle, for no tenant", denc.Tentacle, nil),
	)
})

// logged is the default logger's lines of level WARN and up while the spec
// runs, through a JSON handler as rgw-go logs, or a text one.
func logged(text bool) *bytes.Buffer {
	var buf bytes.Buffer
	oldLogger, oldWriter, oldFlags := slog.Default(), log.Writer(), log.Flags()
	var h slog.Handler = slog.NewJSONHandler(&buf, nil)
	if text {
		h = slog.NewTextHandler(&buf, nil)
	}
	slog.SetDefault(slog.New(h))
	DeferCleanup(func() {
		slog.SetDefault(oldLogger)
		log.SetOutput(oldWriter)
		log.SetFlags(oldFlags)
	})
	return &buf
}

var _ = Describe("Parse's cost for each byte of a document", func() {
	It("matches an action pattern once, however often the document repeats it", func(ctx SpecContext) {
		patterns := []string{"s3:Ge*", "s3:Put*", "S3:Ge*", "iam:*"}
		repeated := quoted(slices.Repeat(patterns, 500))
		doc := `{"Statement":[{"Action":` + repeated + `,"NotAction":` + repeated + `},{"Action":` + repeated + `}]}`
		for _, r := range bothReleases {
			p := newParser(doc, ParseOptions{Release: r, Context: ctx})
			var matched []string
			match := p.actions.match
			p.actions.match = func(pattern string) ActionSet {
				matched = append(matched, pattern)
				return match(pattern)
			}
			var want ActionSet
			for _, pattern := range patterns {
				Expect(matchEachName(&want, pattern, r)).To(BeTrue())
			}
			Expect(parsed(p).Statements).To(Equal([]*Statement{{Actions: want, NotActions: want}, {Actions: want}}), "on %s", r)
			Expect(matched).To(Equal(patterns), "on %s", r)
		}
	})

	It("holds an action list as a match of each name does, and refuses the first pattern that names none", func(ctx SpecContext) {
		g := patternGen{rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 31))} //nolint:gosec // generated documents, not secrets
		accepted, refused := 0, 0
		for range 3000 {
			r := bothReleases[g.IntN(2)]
			// A few patterns, repeated; those that name nothing are rarer.
			pool := make([]string, 1+g.IntN(6))
			for i := range pool {
				for range 1 + g.IntN(20) {
					pool[i] = strings.Map(func(c rune) rune {
						if c == 0xfffd || c < ' ' || c == '"' {
							return 'x'
						}
						return c
					}, g.pattern())
					var s ActionSet
					if pool[i] != "" && (pool[i][0] == '*' || matchEachName(&s, pool[i], r)) {
						break
					}
				}
			}
			var doc strings.Builder
			var want []*Statement
			wantErr, wantAt := "", 0
			doc.WriteString(`{"Statement":[`)
			for i := range 1 + g.IntN(3) {
				if i > 0 {
					doc.WriteByte(',')
				}
				st := &Statement{}
				want = append(want, st)
				doc.WriteByte('{')
				for j, dst := range []*ActionSet{&st.Actions, &st.NotActions} {
					doc.WriteString([]string{`"Action":[`, `,"NotAction":[`}[j])
					for k := range g.IntN(8) {
						if k > 0 {
							doc.WriteByte(',')
						}
						pattern := pool[g.IntN(len(pool))]
						doc.WriteString(`"` + strings.ReplaceAll(pattern, `\`, `\\`) + `"`)
						switch {
						case wantErr != "":
						case strings.HasPrefix(pattern, "*"):
							*dst = AllValue()
						case !matchEachName(dst, pattern, r):
							wantErr, wantAt = "`"+pattern+"` is not a valid action.", doc.Len()
						}
					}
					doc.WriteByte(']')
				}
				doc.WriteByte('}')
			}
			doc.WriteString(`]}`)
			pol, err := Parse(doc.String(), ParseOptions{Release: r, Context: ctx})
			if wantErr != "" {
				refused++
				Expect(err).To(Equal(&ParseError{Offset: int64(wantAt), Annotation: wantErr}), "on %s, of %s", r, doc.String())
				continue
			}
			accepted++
			Expect(err).NotTo(HaveOccurred(), "on %s, of %s", r, doc.String())
			Expect(pol.Statements).To(Equal(want), "on %s, of %s", r, doc.String())
		}
		Expect(accepted).To(BeNumerically(">", 300))
		Expect(refused).To(BeNumerically(">", 300))
	})

	It("holds nothing for a statement that sets nothing but its place", func(ctx SpecContext) {
		for _, r := range bothReleases {
			pol := parsed(newParser(`{"Statement":[`+strings.Repeat(`{},`, 1000)+`{"Condition":{}},{"Principal":{}}]}`,
				ParseOptions{Release: r, Context: ctx}))
			Expect(pol.Statements).To(HaveLen(1002))
			for _, st := range pol.Statements {
				Expect(st).To(BeIdenticalTo(emptyStatement))
			}
		}
	})

	It("never writes to the statement the empty ones share", func(ctx SpecContext) {
		for _, member := range []string{
			`"Sid":"a"`, `"Effect":"Allow"`, `"Principal":"*"`, `"NotPrincipal":"*"`, `"Principal":{"AWS":"a"}`,
			`"NotPrincipal":{"AWS":"a"}`, `"Principal":{"CanonicalUser":"a"}`, `"Action":"s3:*"`, `"NotAction":["*"]`,
			`"Resource":"*"`, `"NotResource":"*"`, `"Condition":{"Bool":{"k":[]}}`, `"Condition":{"NumericEquals":{"k":1}}`,
			`"Condition":{"Null":{"k":["${a}","b"]}}`,
		} {
			for _, r := range bothReleases {
				logged(false)
				alone := parsed(newParser(`{"Statement":{`+member+`}}`, ParseOptions{Release: r, Context: ctx})).Statements[0]
				Expect(alone).NotTo(BeIdenticalTo(emptyStatement), member)
				pol := parsed(newParser(`{"Statement":[{},{`+member+`},{}]}`, ParseOptions{Release: r, Context: ctx}))
				Expect(pol.Statements).To(Equal([]*Statement{{}, alone, {}}), "%s on %s", member, r)
				Expect(*emptyStatement).To(Equal(Statement{}), member)
			}
		}
	})

	DescribeTable("logs a bounded number of the principals it drops, and how many more there were",
		func(ctx SpecContext, dropped, lines int, last, end string, refused bool) {
			for _, r := range bothReleases {
				buf := logged(false)
				_, err := Parse(`{"Statement":[{"Principal":{"CanonicalUser":`+quoted(numbered("%d", dropped, 1<<20))+end,
					ParseOptions{Release: r, Context: ctx})
				Expect(err != nil).To(Equal(refused))
				got := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
				Expect(got).To(HaveLen(lines), "on %s", r)
				for i, line := range got[:min(lines, maxDroppedLogged)] {
					Expect(line).To(ContainSubstring(fmt.Sprintf(
						`"msg":"ignored policy principal","principal":"%d","reason":"RGW does not support canonical users."}`, i)))
				}
				Expect(got[lines-1]).To(ContainSubstring(last))
			}
		},
		Entry("one", 1, 1, `"principal":"0"`, `}}]}`, false),
		Entry("as many as are logged one by one", 10, 10, `"principal":"9"`, `}}]}`, false),
		Entry("one more", 11, 11, `"msg":"ignored more policy principals","more":1}`, `}}]}`, false),
		Entry("many", 5000, 11, `"msg":"ignored more policy principals","more":4990}`, `}}]}`, false),
		Entry("many, in a document refused after them", 5000, 11, `"msg":"ignored more policy principals","more":4990}`, `},"x"`, true),
	)

	DescribeTable("logs a bounded part of a principal it drops",
		func(ctx SpecContext, principal, shown string, clipped bool) {
			buf := logged(false)
			pol := parsed(newParser(`{"Statement":{"Principal":{"AWS":"`+principal+`"}}}`, ParseOptions{Release: denc.Squid, Context: ctx}))
			Expect(pol.Statements[0].Principals).To(BeEmpty())
			var line struct {
				Principal, Reason string
				Bytes             int `json:"principal_bytes"`
			}
			Expect(json.Unmarshal(buf.Bytes(), &line)).To(Succeed())
			Expect(line.Principal).To(Equal(shown))
			Expect(line.Reason).To(Equal("`" + shown + "`" + unsupportedARN))
			if clipped {
				Expect(line.Bytes).To(Equal(len(principal)))
			} else {
				Expect(buf.String()).NotTo(ContainSubstring("principal_bytes"))
			}
		},
		Entry("whole at the bound", strings.Repeat("/", 256), strings.Repeat("/", 256), false),
		Entry("its start past the bound", strings.Repeat("/", 1<<20), strings.Repeat("/", 256), true),
		Entry("its start, less a character the bound would cut", strings.Repeat("/", 254)+"\U0001F600", strings.Repeat("/", 254), true),
	)

	It("refuses a long principal with a message that holds all of it", func(ctx SpecContext) {
		const before = `{"Statement":{"Principal":{"AWS":`
		long := strings.Repeat("/", 2*maxPrincipalLogged)
		for _, r := range bothReleases {
			_, err := Parse(before+`"`+long+`"}}}`,
				ParseOptions{RejectInvalidPrincipals: true, Release: r, Context: ctx})
			Expect(err).To(Equal(&ParseError{Offset: int64(len(before + long + `""`)), Annotation: "`" + long + "`" + unsupportedARN}), "on %s", r)
		}
	})

	// A line is one record: what a document holds is only ever a value in it.
	DescribeTable("keeps a dropped principal within its own log line", func(ctx SpecContext, text bool) {
		buf := logged(text)
		forged := `{"level":"ERROR","msg":"forged"}`
		p := newParser("", ParseOptions{Release: denc.Squid, Context: ctx})
		for _, s := range []string{
			"/\n" + forged + "\n", "/\r\n" + forged, "/\" msg=forged x=\"", "/\u2028" + forged, "/\x1b[2K\x00\xff\\", strings.Repeat("\n", 1000) + "/",
		} {
			_, why, ok := p.principal(keywords["AWS"], s)
			Expect(ok).To(BeFalse())
			p.dropped.add(s, why)
		}
		lines := strings.Split(strings.TrimSuffix(buf.String(), "\n"), "\n")
		Expect(lines).To(HaveLen(6))
		for _, line := range lines {
			Expect(strings.IndexFunc(line, func(r rune) bool { return r < ' ' || r == 0x2028 })).To(BeNumerically("<", 0), "%q", line)
			if text {
				Expect(line).To(MatchRegexp(`^time=\S+ level=WARN msg="ignored policy principal" principal="(?:[^"\\]|\\.)*" reason="(?:[^"\\]|\\.)*"(?: principal_bytes=\d+)?$`))
				continue
			}
			var record map[string]any
			Expect(json.Unmarshal([]byte(line), &record)).To(Succeed())
			Expect(record).To(And(HaveKeyWithValue("level", "WARN"), HaveKeyWithValue("msg", "ignored policy principal")))
		}
	},
		Entry("as JSON", false),
		Entry("as text", true),
	)
})
