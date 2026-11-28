package cors_test

import (
	"bytes"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/cors"
)

// maxFuzzBody is the longest body the target feeds, a sixteenth of
// rgw_max_put_param_size.
const maxFuzzBody = 64 << 10

// fuzzBodies are the documents the specs parse and refuse.
func fuzzBodies(f *testing.F) [][]byte {
	vector, err := os.ReadFile("testdata/vectors/two-rules.xml")
	if err != nil {
		f.Fatal(err)
	}
	all := el("AllowedMethod", "gEt") + el("AllowedMethod", "put") + el("AllowedMethod", "Head") +
		el("AllowedMethod", "POST") + el("AllowedMethod", "delete") + el("AllowedMethod", "copy")
	return [][]byte{
		nil,
		vector,
		doc(),
		doc(rule(origin)),
		doc(rule(origin, all, el("ID", strings.Repeat("i", 255)), el("ID", strings.Repeat("j", 300)))),
		doc(rule(el("AllowedOrigin", "b"), el("AllowedOrigin", "a*"), el("AllowedOrigin", "b"),
			el("AllowedHeader", "Z"), el("AllowedHeader", "a"), el("AllowedHeader", "Z"),
			el("ExposeHeader", "z"), el("ExposeHeader", ""), el("ExposeHeader", "a&#13;b\r\nc"), el("ExposeHeader", "z"))),
		doc(rule(el("AllowedOrigin", " http://a "), el("ID", "\tid\n"), el("MaxAgeSeconds", "3000"))),
		doc(rule(el("Other", rule(el("AllowedOrigin", "inner"))), el("AllowedOrigin", "outer"))),
		doc(rule(origin), rule(origin, el("MaxAgeSeconds", ""))),
		doc(rule(origin, el("MaxAgeSeconds", " -1"))),
		doc(rule(origin, el("MaxAgeSeconds", "4294967295"))),
		doc(rule(origin, el("MaxAgeSeconds", "4294967296"))),
		doc(rule(origin, el("MaxAgeSeconds", "99999999999999999999"))),
		doc(rule(origin, el("MaxAgeSeconds", "1 "))),
		doc(rule(origin, el("AllowedMethod", "PATCH"))),
		doc(rule(origin, el("ID", strings.Repeat("i", 256)))),
		doc(rule(el("AllowedOrigin", "*a*"))),
		doc(rule(el("AllowedOrigin", ""))),
		doc(rule(origin, el("AllowedHeader", "**"))),
		doc(rule()),
		[]byte("<CORSConfiguration><CORSRule>"),
		[]byte("<Other>" + rule(origin) + "</Other>"),
		[]byte("<CORSRule>" + el("AllowedOrigin", "*") + "</CORSRule>"),
	}
}

// FuzzParseXML parses arbitrary bodies. A refusal must be ErrMalformedXML. A
// configuration ParseXML returns must hold a rule, each with an ID of at
// most 255 bytes, methods radosgw names, and origins and headers as a
// std::set holds valid names; it must be the configuration its own
// MarshalS3XML parses back to, and the one its Encode decodes to, whose
// bytes Encode writes again.
func FuzzParseXML(f *testing.F) {
	for _, b := range fuzzBodies(f) {
		f.Add(b)
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > maxFuzzBody {
			return
		}
		c, err := cors.ParseXML(body)
		if err != nil {
			if !errors.Is(err, cors.ErrMalformedXML) || c != nil {
				t.Fatalf("%q: %v, %v", body, c, err)
			}
			return
		}
		if len(c.Rules) == 0 {
			t.Fatalf("%q: accepted without a rule", body)
		}
		const named = cors.MethodGet | cors.MethodPut | cors.MethodHead | cors.MethodPost | cors.MethodDelete | cors.MethodCopy
		for i, r := range c.Rules {
			if len(r.ID) > 255 || r.Methods&^named != 0 || len(r.AllowedOrigins) == 0 {
				t.Fatalf("%q: rule %d is %+v", body, i, r)
			}
			for _, names := range [][]string{r.AllowedOrigins, r.AllowedHeaders} {
				for j, n := range names {
					if n == "" || strings.Count(n, "*") > 1 || (j > 0 && names[j-1] >= n) {
						t.Fatalf("%q: rule %d holds the names %q", body, i, names)
					}
				}
			}
		}

		dumped := c.MarshalS3XML()
		back, err := cors.ParseXML(dumped)
		if err != nil || !reflect.DeepEqual(normalize(back), normalize(c)) {
			t.Fatalf("%q: stored as %+v, its dump %q parses as %+v, %v", body, c, dumped, back, err)
		}
		stored := c.Encode()
		read, err := cors.Decode(stored)
		if err != nil || !reflect.DeepEqual(normalize(read), normalize(c)) {
			t.Fatalf("%q: stored as %+v, read back as %+v, %v", body, c, read, err)
		}
		if !bytes.Equal(read.Encode(), stored) {
			t.Fatalf("%q: the configuration read back encodes as other bytes", body)
		}
		if got := read.MarshalS3XML(); !bytes.Equal(got, dumped) {
			t.Fatalf("%q: read back it dumps as %q, not %q", body, got, dumped)
		}
	})
}

// normalize is c's rules with every empty slice nil, as reflect.DeepEqual
// tells them apart and the decoder need not.
func normalize(c *cors.Configuration) []cors.Rule {
	if c == nil {
		return nil
	}
	rules := slices.Clone(c.Rules)
	for i := range rules {
		r := &rules[i]
		for _, s := range []*[]string{&r.AllowedOrigins, &r.AllowedHeaders, &r.ExposeHeaders} {
			if len(*s) == 0 {
				*s = nil
			}
		}
	}
	return rules
}
