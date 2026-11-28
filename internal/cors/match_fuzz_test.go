package cors_test

import (
	"math/bits"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/cors"
)

// The bounds on what FuzzMatch feeds: the bytes of each text, and the rules
// and members a configuration is built with.
const (
	maxFuzzText    = 2 << 10
	maxFuzzRules   = 8
	maxFuzzMembers = 48
)

// fuzzMembers is line split at each comma, up to maxFuzzMembers members.
func fuzzMembers(line string) []string {
	if line == "" {
		return nil
	}
	members := strings.Split(line, ",")
	return members[:min(len(members), maxFuzzMembers)]
}

// fuzzConfiguration builds a configuration of one rule per line of origins:
// its AllowedOrigins the line's members, its AllowedHeaders and its
// ExposeHeaders the members of the same line of headers, and its methods
// those of methods turned by the rule's index.
func fuzzConfiguration(origins, headers string, methods uint8) *cors.Configuration {
	originLines, headerLines := strings.Split(origins, "\n"), strings.Split(headers, "\n")
	c := &cors.Configuration{}
	for i, line := range originLines[:min(len(originLines), maxFuzzRules)] {
		r := cors.Rule{
			MaxAge:         uint32(i),                                    //nolint:gosec // at most maxFuzzRules
			Methods:        cors.Methods(bits.RotateLeft8(methods, i%8)), //nolint:gosec // a stored rule holds any bits
			AllowedOrigins: fuzzMembers(line),
		}
		if i < len(headerLines) {
			r.AllowedHeaders = fuzzMembers(headerLines[i])
			r.ExposeHeaders = r.AllowedHeaders
		}
		c.Rules = append(c.Rules, r)
	}
	return c
}

// lowerASCII is s with its ASCII capitals in lower case.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// covers reports whether member, a stored name, allows s: s itself, or, for
// a member holding exactly one *, any s that begins with what precedes the *
// and, once that is cut, ends with what follows it.
func covers(member, s string) bool {
	if member == s {
		return true
	}
	if strings.Count(member, "*") != 1 {
		return false
	}
	prefix, suffix, _ := strings.Cut(member, "*")
	rest, ok := strings.CutPrefix(s, prefix)
	return ok && strings.HasSuffix(rest, suffix)
}

// coveredBy reports whether some member of set covers s.
func coveredBy(set []string, s string) bool {
	return slices.ContainsFunc(set, func(m string) bool { return covers(m, s) })
}

// methodFlags are the methods a request may name, each with its flag.
var methodFlags = map[string]cors.Methods{
	"GET": cors.MethodGet, "POST": cors.MethodPost, "PUT": cors.MethodPut, "DELETE": cors.MethodDelete, "HEAD": cors.MethodHead,
}

// ruleIndex is the index in c of the rule r points at, or -1 for nil.
func ruleIndex(c *cors.Configuration, r *cors.Rule) int {
	return slices.IndexFunc(c.Rules, func(x cors.Rule) bool { return r != nil && x.MaxAge == r.MaxAge })
}

// FuzzMatch answers an arbitrary request, its Origin, its method and its
// Access-Control-Request-Headers, against an arbitrary stored configuration.
// The header value must split into pieces that hold no separator and lose
// nothing else. Match must name the rule a plain reading of its doc names:
// the first, in stored order, that holds the method's flag, an origin member
// that covers the origin, and for each requested name, lower-cased, a header
// member that covers it; none for an empty origin, another method, or more
// than MaxRequestHeaders distinct names. It must name the same rule once the
// configuration is stored and read back, which sorts each set, and must try
// no more one-* members than the rules hold for each name asked. Each rule's
// response headers must be the origin as sent, or * for an unauthorized
// request to a rule holding *, the method, the requested names the rule
// covers as sent, and expose headers without a control byte.
func FuzzMatch(f *testing.F) {
	for _, s := range []struct {
		origins, headers, origin, method, asked string
		methods                                 uint8
	}{
		{"*suffix\nstart*end\nprefix*\n*.put", "", "foo.suffix", "GET", "", 0x01},
		{"*suffix\nstart*end\nprefix*\n*.put", "", "startend", "GET", "", 0x01},
		{"*suffix\nstart*end\nprefix*\n*.put", "", "0start12end", "GET", "", 0x01},
		{"*suffix\nstart*end\nprefix*\n*.put", "", "foo.put", "PUT", "", 0x41},
		{"*", "x-amz-meta-header1", "example.origin", "GET", "x-amz-meta-header2", 0x01},
		{"https://app.example\nhttps://app.example", "content-type\n*", "https://app.example", "GET", "authorization", 0x03},
		{"https://app.example\nhttps://app.example", "content-type\n*", "https://app.example", "GET", "Content-Type", 0x03},
		{"https://app.example,*", "x-amz-*,X-Custom-*-End,a*b*c,exact", "https://app.example", "PUT", "X-Amz-Date, x-custom-1-end;A*B*C=Exact\tx-amz-date", 0xff},
		{"ab*ba", "ab*ba", "aba", "GET", "aba", 0xff},
		{"*", "a\rb\nc\x00d\x7f\te", "o", "HEAD", "", 0xff},
		{"*", "*", "o", "COPY", "", 0xff},
		{"*", "*", "", "GET", "", 0xff},
		{"*", "z*,q", "o", "DELETE", strings.Join(headerNames(cors.MaxRequestHeaders), ","), 0xff},
		{"*", "z*,q", "o", "POST", strings.Join(headerNames(cors.MaxRequestHeaders+1), ","), 0xff},
		{"**,a**", "**", "**", "GET", "**", 0xff},
	} {
		f.Add(s.origins, s.headers, s.origin, s.method, s.asked, s.methods, false)
		f.Add(s.origins, s.headers, s.origin, s.method, s.asked, s.methods, true)
	}
	f.Fuzz(func(t *testing.T, origins, headers, origin, method, asked string, methods uint8, authorized bool) {
		for _, s := range []string{origins, headers, origin, method, asked} {
			if len(s) > maxFuzzText {
				return
			}
		}
		c := fuzzConfiguration(origins, headers, methods)
		stored, err := cors.Decode(c.Encode())
		if err != nil || len(stored.Rules) != len(c.Rules) {
			t.Fatalf("%+v does not store: %+v, %v", c, stored, err)
		}

		pieces := cors.ParseRequestHeaders(asked)
		for _, p := range pieces {
			if p == "" || strings.ContainsAny(p, ";,= \t") {
				t.Fatalf("ParseRequestHeaders(%q) holds the piece %q", asked, p)
			}
		}
		if kept := strings.NewReplacer(";", "", ",", "", "=", "", " ", "", "\t", "").Replace(asked); strings.Join(pieces, "") != kept {
			t.Fatalf("ParseRequestHeaders(%q) is %q, which is not %q split", asked, pieces, kept)
		}
		var names []string
		for _, p := range pieces {
			if n := lowerASCII(p); !slices.Contains(names, n) {
				names = append(names, n)
			}
		}

		allows := func(r *cors.Rule, name string) bool {
			return slices.ContainsFunc(r.AllowedHeaders, func(m string) bool { return covers(lowerASCII(m), name) })
		}
		want := -1
		if flag, known := methodFlags[method]; known && origin != "" && len(names) <= cors.MaxRequestHeaders {
			want = slices.IndexFunc(c.Rules, func(r cors.Rule) bool {
				return r.Methods&flag != 0 && coveredBy(r.AllowedOrigins, origin) &&
					!slices.ContainsFunc(names, func(n string) bool { return !allows(&r, n) })
			})
		}
		got, tries := cors.MatchTries(c, origin, method, pieces)
		if i := ruleIndex(c, got); i != want {
			t.Fatalf("%+v matches %q %q asking %q with rule %d, a plain reading with rule %d", c.Rules, origin, method, pieces, i, want)
		}
		if i := ruleIndex(stored, stored.Match(origin, method, pieces)); i != want {
			t.Fatalf("%+v, stored and read back, matches %q %q asking %q with rule %d, not %d", c.Rules, origin, method, pieces, i, want)
		}
		oneStar := 0
		for _, r := range c.Rules {
			for _, m := range r.AllowedHeaders {
				if strings.Count(m, "*") == 1 {
					oneStar++
				}
			}
		}
		if tries > len(names)*oneStar {
			t.Fatalf("%+v tried %d members for %d names against %d one-* members", c.Rules, tries, len(names), oneStar)
		}

		for i := range c.Rules {
			r := &c.Rules[i]
			h := r.ResponseHeaders(origin, method, pieces, authorized)
			wantOrigin := origin
			if !authorized && slices.Contains(r.AllowedOrigins, "*") {
				wantOrigin = "*"
			}
			var covered []string
			if len(names) <= cors.MaxRequestHeaders {
				for _, p := range pieces {
					if allows(r, lowerASCII(p)) {
						covered = append(covered, p)
					}
				}
			}
			if h.AllowOrigin != wantOrigin || h.AllowMethods != method || h.MaxAge != r.MaxAge || h.AllowHeaders != strings.Join(covered, ",") {
				t.Fatalf("rule %+v answers %q %q asking %q with %+v; the headers it covers are %q", r, origin, method, pieces, h, covered)
			}
			if strings.ContainsFunc(h.ExposeHeaders, func(b rune) bool { return (b < 0x20 && b != '\t') || b == 0x7f }) {
				t.Fatalf("rule %+v exposes %q, which holds a control byte", r, h.ExposeHeaders)
			}
			var sent []string
			for name := range h.All() {
				sent = append(sent, name)
			}
			at := -1
			for _, name := range sent {
				next := slices.Index(cors.HeaderNames(), name)
				if next <= at {
					t.Fatalf("rule %+v sends %q, out of HeaderNames' order", r, sent)
				}
				at = next
			}
			if (len(sent) == 0) != (h.AllowOrigin == "") {
				t.Fatalf("rule %+v sends %q for the origin %q", r, sent, h.AllowOrigin)
			}
		}
	})
}
