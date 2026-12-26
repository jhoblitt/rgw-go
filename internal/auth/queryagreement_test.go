package auth

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// queryFragments are what the generators build queries of: the query's
// syntax, whole, truncated and bad escapes, escapes of the syntax and of an
// escape, white space, control and high bytes, and the names the parsers
// treat apart, in several cases.
var queryFragments = []string{
	"a", "B", "=", "&", "?", "+", ";", "/", " ", "\t", "\x00", "\x01", "\x7f", "\xff",
	"%", "%4", "%zz", "%3D", "%3d", "%26", "%3F", "%25", "%2", "%253D", "%61", "%20", "%09", "%2B", "%00", "%FF",
	"X-Amz-", "x-amz-", "X-AMZ-", "X%2DAmz-", "Signature", "SIGNATURE", "rgwx-", "policy",
}

// queryTokens is every token of a name and a value from short lists, the name
// alone included, for the forms it takes several tokens to spell: a repeated
// name, an order, a fold.
func queryTokens() []string {
	tokens := []string{""}
	for _, name := range []string{
		"", "a", "A", "?a", "a%3D1", "a%", "a%26b", "rgwx-a", "a+",
		"X-Amz-A", "x-amz-a", "X-AMZ-a", "X%2DAmz-A", "zX-Amz-A", "X-Amz-Signature", "x-amz-Signature",
	} {
		for _, value := range []string{"", "=", "=1", "=2%zz"} {
			tokens = append(tokens, name+value)
		}
	}
	return tokens
}

// readings is query as each of the three argument parsers reads it: SigV4's
// and SigV2's, the S3 handler's and the admin handler's. An empty name with an
// empty value is left out, since that is what each files for an empty token,
// which the canonical query skips and which names nothing.
func readings(query string) map[string]url.Values {
	rv := &requestView{rawQuery: query, params: map[string]string{}, sysParams: map[string]string{}, subres: map[string]string{}}
	rv.parseQuery()
	own := url.Values{}
	for _, m := range []map[string]string{rv.params, rv.sysParams} {
		for name, val := range m {
			own[name] = []string{val}
		}
	}
	p, err := s3.ParseRequest(&http.Request{Method: http.MethodGet, RequestURI: "/?" + query, Header: http.Header{}}, s3.Config{}, signingTime)
	Expect(err).NotTo(HaveOccurred(), "%q", query)
	all := map[string]url.Values{"auth": own, "s3": p.Req.Query, "admin": admin.ParseArgs(query).Values()}
	for _, args := range all {
		if args.Get("") == "" {
			delete(args, "")
		}
	}
	return all
}

// spelling is args as text two queries' readings compare by, without the
// signature argument of a presigned request: its canonical query cannot hold
// the signature over itself, and the verifier compares the value.
func spelling(args url.Values, presigned bool) string {
	var b strings.Builder
	for _, name := range slices.Sorted(maps.Keys(args)) {
		if !presigned || name != "x-amz-signature" {
			fmt.Fprintf(&b, "%q=%q ", name, args[name])
		}
	}
	return b.String()
}

// adminOps is the op the admin handler chooses for query, or its refusal, for
// each method, each resource that chooses by the query, and each release.
func adminOps(query string) []string {
	var ops []string
	for _, resource := range []string{"user", "bucket", "metadata", "account", "realm", "config"} {
		q, err := admin.ParseRequest("/admin/"+resource, "admin", query)
		if err != nil {
			Fail(fmt.Sprintf("%s?%q: %v", resource, query, err))
		}
		for _, method := range []string{http.MethodGet, http.MethodPut, http.MethodPost, http.MethodDelete} {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				route, err := admin.Dispatch(method, q, rel)
				if err != nil {
					route.Name = err.Error()
				}
				ops = append(ops, route.Name)
			}
		}
	}
	return ops
}

// agreement holds the admitted queries it is shown to one reading, in every
// parser, and one choice of admin op, for all that share a canonical query,
// header-signed or presigned.
type agreement struct {
	first   map[string]string // canonical query to the first query with it
	reading map[string]string // canonical query to that query's reading
	// admitted counts the queries the gate let through, and matched the
	// readings compared with an earlier query's.
	admitted, matched int
}

func newAgreement() *agreement {
	return &agreement{first: map[string]string{}, reading: map[string]string{}}
}

func (a *agreement) show(query string) {
	if s3.AmbiguousQuery(query) {
		return
	}
	a.admitted++
	all := readings(query)
	for _, presigned := range []bool{false, true} {
		got := spelling(all["auth"], presigned)
		for _, parser := range []string{"s3", "admin"} {
			if other := spelling(all[parser], presigned); other != got {
				Fail(fmt.Sprintf("%q is read by auth as %s and by %s as %s", query, got, parser, other))
			}
		}
		class := fmt.Sprintf("%t %s", presigned, canonicalQueryV4(query, presigned))
		first, seen := a.first[class]
		if !seen {
			a.first[class], a.reading[class] = query, got
			continue
		}
		if first != query {
			a.matched++
		}
		if want := a.reading[class]; got != want {
			Fail(fmt.Sprintf("one signature covers %q and %q (presigned and canonical query %q), read as %s and as %s", first, query, class, want, got))
		}
		if first == query {
			continue
		}
		if ops, want := adminOps(query), adminOps(first); !slices.Equal(ops, want) {
			Fail(fmt.Sprintf("one signature covers %q and %q (presigned and canonical query %q), which choose the admin ops %q and %q", first, query, class, want, ops))
		}
	}
}

// sequences calls f with every string of up to n of parts, each two of them
// joined by sep.
func sequences(parts []string, sep string, n int, f func(string)) {
	var grow func(prefix string, left int)
	grow = func(prefix string, left int) {
		f(prefix)
		if left == 0 {
			return
		}
		for _, p := range parts {
			if left < n {
				p = sep + p
			}
			grow(prefix+p, left-1)
		}
	}
	grow("", n)
}

// respell is query changed in ways a canonical query may not show: its tokens
// reordered, bytes escaped, unescaped or changed in case, and fragments put in
// at random, one of which may change what it says.
func respell(rng *rand.Rand, query string) string {
	tokens := strings.Split(query, "&")
	if rng.IntN(2) == 0 {
		rng.Shuffle(len(tokens), func(i, j int) { tokens[i], tokens[j] = tokens[j], tokens[i] })
	}
	query = strings.Join(tokens, "&")
	var b strings.Builder
	for i := 0; i < len(query); i++ {
		switch c := query[i]; rng.IntN(12) {
		case 0:
			fmt.Fprintf(&b, "%%%02X", c)
		case 1:
			fmt.Fprintf(&b, "%%%02x", c)
		case 2:
			if c == '%' && i+3 <= len(query) {
				b.WriteString(rgwtext.URLDecode(query[i:i+3], false))
				i += 2
				continue
			}
			b.WriteByte(c)
		case 3:
			if isAlnum(c) && !isDigit(c) {
				c ^= 'a' - 'A'
			}
			b.WriteByte(c)
		case 4:
			b.WriteByte(c)
			if rng.IntN(4) == 0 {
				b.WriteString(queryFragments[rng.IntN(len(queryFragments))])
			}
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// The router refuses the queries AmbiguousQuery reports, on every route, so
// that a signature binds the arguments served. These specs look for a pair of
// admitted queries one SigV4 signature covers and any of the three parsers
// reads differently, and take no list of forms to look for.
var _ = Describe("SigV4's canonical query and the argument parsers", func() {
	It("read every admitted query of a few syntax bytes alike", func() {
		a := newAgreement()
		sequences([]string{"%", "3", "D", "=", "&", "?", "+", "a"}, "", 5, a.show)
		Expect(a.admitted).To(BeNumerically(">", 9000), "admitted queries")
		Expect(a.matched).To(BeNumerically(">", 2000), "readings compared")
	})
	It("read every admitted query of a few fragments alike", func() {
		a := newAgreement()
		sequences(queryFragments, "", 3, a.show)
		Expect(a.admitted).To(BeNumerically(">", 20000), "admitted queries")
		Expect(a.matched).To(BeNumerically(">", 5000), "readings compared")
	})
	It("read every admitted query of a few tokens alike", func() {
		a := newAgreement()
		sequences(queryTokens(), "&", 3, a.show)
		Expect(a.admitted).To(BeNumerically(">", 20000), "admitted queries")
		Expect(a.matched).To(BeNumerically(">", 20000), "readings compared")
	})
	// The admin handler chooses by which of these names the query holds, so
	// tokens of them alone, in every order, exercise the choice.
	It("choose one admin op for every admitted order of a few admin names", func() {
		a := newAgreement()
		sequences([]string{
			"", "subuser", "key", "k%65y=1", "caps=", "index", "policy", "quota", "list", "object=o", "object=%zz", "sync", "myself", "type=zone", "type=x",
		}, "&", 3, a.show)
		Expect(a.admitted).To(BeNumerically(">", 2000), "admitted queries")
		Expect(a.matched).To(BeNumerically(">", 2000), "readings compared")
	})
	It("read admitted queries of many tokens and fragments alike, and their respellings", func() {
		seed := GinkgoRandomSeed()
		rng := rand.New(rand.NewPCG(uint64(seed), 21)) //nolint:gosec // a generator replayed from the suite's seed
		a := newAgreement()
		tokens := queryTokens()
		for i := range 4000 {
			var b strings.Builder
			for range 1 + rng.IntN(8) {
				if i%2 == 0 {
					b.WriteString("&" + tokens[rng.IntN(len(tokens))])
				}
				b.WriteString(queryFragments[rng.IntN(len(queryFragments))])
			}
			a.show(b.String())
			for range 12 {
				a.show(respell(rng, b.String()))
			}
		}
		Expect(a.admitted).To(BeNumerically(">", 3000), "admitted queries")
		Expect(a.matched).To(BeNumerically(">", 1000), "readings compared")
	})
})

// A holder of a presigned URL sends any query whose canonical query is the one
// the URL signed, and an Authorization header. No router stands before the
// verifier here, so the queries it refuses are shown too.
var _ = Describe("presignedForm", func() {
	const presigned = "X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AK%2F20150830%2Fus-east-1%2Fs3%2Faws4_request" +
		"&X-Amz-Date=20150830T123600Z&X-Amz-Expires=10&X-Amz-SignedHeaders=host"
	known := func(query string) bool {
		rv := newRequestView(&http.Request{Method: http.MethodGet, RequestURI: "/k?" + query, Header: http.Header{}})
		return presignedForm(rv, routeHeaders)
	}

	It("knows every spelling of a presigned URL's query that keeps its signature good", func() {
		want := canonicalQueryV4(presigned, false)
		seed := GinkgoRandomSeed()
		rng := rand.New(rand.NewPCG(uint64(seed), 46)) //nolint:gosec // a generator replayed from the suite's seed
		good := 0
		for range 40000 {
			tokens := strings.Split(presigned, "&")
			// Every token takes the same change, so that no name is left as it was.
			ends := []string{"", "%", "%4", "%zz", "+", "%00", " ", "\t"}
			afterName, afterValue := ends[rng.IntN(len(ends))], ends[rng.IntN(len(ends))]
			// The signature trims raw white space off a name, and not a '+'.
			starts := []string{"", " ", "\t", "+"}
			beforeName := starts[rng.IntN(len(starts))]
			for i, tok := range tokens {
				name, value, _ := strings.Cut(tok, "=")
				if j := rng.IntN(len(name)); rng.IntN(2) == 0 {
					name = name[:j] + fmt.Sprintf("%%%02x", name[j]) + name[j+1:]
				}
				tokens[i] = beforeName + name + afterName + "=" + value + afterValue
			}
			if rng.IntN(4) == 0 {
				tokens = append(tokens, "")
			}
			rng.Shuffle(len(tokens), func(i, j int) { tokens[i], tokens[j] = tokens[j], tokens[i] })
			query := strings.Join(tokens, "&")
			if canonicalQueryV4(query, false) != want {
				continue
			}
			good++
			Expect(known(query)).To(BeTrue(), "%q", query)
		}
		Expect(good).To(BeNumerically(">", 1000), "queries the signature covers")
	})
})
