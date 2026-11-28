package jsonspirit_test

import (
	"encoding/json"
	"errors"
	"io"
	"math/big"
	"regexp"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/jsonspirit"
)

// fuzzSeeds are json_spirit's grammar cases: stray commas, C white space,
// raw control and non-UTF-8 bytes, dropped, cut short and non-hex escapes,
// signs, leading zeros and bare dots, each half of a surrogate pair alone,
// the forms Parse refuses, and the lone scalars JSONParser measures.
func fuzzSeeds() []string {
	return []string{
		`{"b": 1, "a": null, "b": true, "c": [1, 2.5, "x", {}]}`,
		`[1,,2,]`, `{"a": 1,, "b": 2,}`, "\f[\v1\t,\r2\n]", "[\"a\x01\x00\xffb\"]",
		`["a\qb"]`, `["\u0g41"]`, `["ab\u12"]`, `["😀"]`, `["\ude00x"]`,
		`[+5, 007, -0, .5, 5., -.5, +1.5e1, 1E+2, 25e-1, 0.3, 1e23]`,
		`[18446744073709551615, -9223372036854775808, 18446744073709551616]`,
		"[1" + strings.Repeat("0", 300) + ".0]", "[" + strings.Repeat("9", 309) + ".0]",
		`["\x41"]`, `["\101"]`, `[1e301]`, `[1e126]`, `[1000000000.0e300]`, "[0." + strings.Repeat("1", 301) + "]",
		`"x"`, `42`, `042`, `true`, `nullx`, "1e3" + strings.Repeat(" ", 15), ``, `{"a" 1}`, `[truex]`,
		"[true] trailing { \xff", strings.Repeat("[", 64) + strings.Repeat("]", 64),
	}
}

// FuzzParse reads arbitrary buffers. A read must not panic and must answer
// the same twice; ok, a root and no error come together; and every node's
// get_data text and children must be there to walk.
func FuzzParse(f *testing.F) {
	for _, seed := range fuzzSeeds() {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, buf string) {
		n, ok, err := jsonspirit.Parse(buf)
		again, ok2, err2 := jsonspirit.Parse(buf)
		if ok != ok2 || (err == nil) != (err2 == nil) || err != nil && err.Error() != err2.Error() {
			t.Fatalf("%q reads as %t, %v and then as %t, %v", buf, ok, err, ok2, err2)
		}
		if ok != (n != nil) || ok && err != nil {
			t.Fatalf("%q reads as %v, %t, %v", buf, n, ok, err)
		}
		if !ok {
			return
		}
		if d, d2 := n.Data(), again.Data(); d != d2 {
			t.Fatalf("%q reads as %q and then as %q", buf, d, d2)
		}
		var walk func(*jsonspirit.Node, int)
		walk = func(n *jsonspirit.Node, depth int) {
			if depth > jsonspirit.MaxDepth {
				t.Fatalf("%q reads deeper than %d", buf, jsonspirit.MaxDepth)
			}
			for _, c := range n.Children() {
				walk(c.Node, depth+1)
			}
		}
		walk(n, 0)
	})
}

// maxFuzzJSON is the longest document FuzzParseJSON feeds.
const maxFuzzJSON = 64 << 10

var (
	// realNumber is a digit before a point or an exponent, which only a
	// real holds; json_spirit builds one with the host's arithmetic, and
	// Parse refuses those it cannot build alike.
	realNumber = regexp.MustCompile(`[0-9][.eE]`)
	// longNumber is a run of digits that may pass a 64-bit integer, which
	// json_spirit's int64_p and uint64_p then both fail on.
	longNumber = regexp.MustCompile(`[0-9]{19}`)
)

// strictValue is a JSON value as encoding/json reads it: a string, a number
// by its text, true, false or null by name, or an array or object with its
// members in document order.
type strictValue struct {
	kind   jsonspirit.Kind
	text   string
	number bool
	names  []string
	elems  []*strictValue
}

// readStrict reads the next value from d.
func readStrict(d *json.Decoder) (*strictValue, error) {
	tok, err := d.Token()
	if err != nil {
		return nil, err
	}
	switch v := tok.(type) {
	case string:
		return &strictValue{kind: jsonspirit.String, text: v}, nil
	case json.Number:
		return &strictValue{kind: jsonspirit.Scalar, text: v.String(), number: true}, nil
	case bool:
		if v {
			return &strictValue{kind: jsonspirit.Scalar, text: "true"}, nil
		}
		return &strictValue{kind: jsonspirit.Scalar, text: "false"}, nil
	case nil:
		return &strictValue{kind: jsonspirit.Scalar, text: "null"}, nil
	case json.Delim:
		out := &strictValue{kind: jsonspirit.Array}
		if v == '{' {
			out.kind = jsonspirit.Object
		}
		for d.More() {
			if out.kind == jsonspirit.Object {
				name, err := d.Token()
				if err != nil {
					return nil, err
				}
				s, ok := name.(string)
				if !ok {
					return nil, errors.New("a member name that is not a string")
				}
				out.names = append(out.names, s)
			}
			e, err := readStrict(d)
			if err != nil {
				return nil, err
			}
			out.elems = append(out.elems, e)
		}
		_, err := d.Token()
		return out, err
	}
	return nil, errors.New("an unknown token")
}

// isASCII reports whether s holds only bytes below 0x80. A string that does
// may read differently: json_spirit keeps a byte as it is and encodes each
// half of a surrogate pair alone, where encoding/json decodes UTF-8.
func isASCII(s string) bool {
	return !strings.ContainsFunc(s, func(r rune) bool { return r >= 0x80 })
}

// FuzzParseJSON reads documents encoding/json takes, each an array or an
// object, which is every well-formed policy, POST policy and admin body.
// Parse must take each one too, refusing only a form its doc names: a real
// it cannot build as json_spirit does, an integer past 64 bits, or nesting
// past MaxDepth. The tree must be encoding/json's: the same arrays, the same
// members under the same names, in JSONObj's order, the same strings where
// they are ASCII, the same integers in decimal, and true, false and null.
func FuzzParseJSON(f *testing.F) {
	for _, seed := range fuzzSeeds() {
		f.Add(seed)
	}
	for _, seed := range []string{
		`{}`, `[]`, ` [ ] `, `{"a":{"b":[1,-2,0,-0,18446744073709551615,-9223372036854775808]}}`,
		`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":{"AWS":["*"]},"Action":"s3:*","Resource":["arn:aws:s3:::b/*"]}]}`,
		`{"expiration":"2030-01-01T00:00:00Z","conditions":[["starts-with","$key",""],{"bucket":"b"},["content-length-range",0,10]]}`,
		`["\"\\\/\b\f\n\r\t","Aé😀","\u0000",""]`, `{"b":1,"a":2,"b":3,"":4}`, `[true,false,null,[[]],{"":{}}]`,
		`[1.5,1e3,-0.0,1E-300,2e301]`, `[9223372036854775807,9223372036854775808,18446744073709551616]`, "[\"é\",\"\x7f\"]",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, buf string) {
		if len(buf) > maxFuzzJSON || !json.Valid([]byte(buf)) {
			return
		}
		if body := strings.TrimLeft(buf, " \t\r\n"); body == "" || (body[0] != '{' && body[0] != '[') {
			return
		}
		n, ok, err := jsonspirit.Parse(buf)
		if err != nil {
			if !realNumber.MatchString(buf) && strings.Count(buf, "[")+strings.Count(buf, "{") < jsonspirit.MaxDepth {
				t.Fatalf("%q: %v, for a document with no real and no deep nesting", buf, err)
			}
			return
		}
		if !ok {
			if !longNumber.MatchString(buf) {
				t.Fatalf("%q: refused, though it is JSON with no integer past 64 bits", buf)
			}
			return
		}
		d := json.NewDecoder(strings.NewReader(buf))
		d.UseNumber()
		want, err := readStrict(d)
		if err != nil && !errors.Is(err, io.EOF) {
			t.Fatalf("%q: encoding/json: %v", buf, err)
		}
		agree(t, buf, n, want)
	})
}

// agree fails unless got holds what want holds, as far as the two readers
// are meant to read alike.
func agree(t *testing.T, buf string, got *jsonspirit.Node, want *strictValue) {
	t.Helper()
	if got.Kind() != want.kind {
		t.Fatalf("%q: a value of kind %d, encoding/json reads kind %d (%q)", buf, got.Kind(), want.kind, want.text)
	}
	switch want.kind {
	case jsonspirit.String:
		if isASCII(want.text) && got.Data() != want.text {
			t.Fatalf("%q: the string %q, encoding/json reads %q", buf, got.Data(), want.text)
		}
	case jsonspirit.Scalar:
		text := want.text
		if want.number {
			v, isInt := new(big.Int).SetString(text, 10)
			if !isInt {
				return
			}
			text = v.String()
		}
		if got.Data() != text {
			t.Fatalf("%q: the scalar %q, encoding/json reads %q", buf, got.Data(), want.text)
		}
	default:
		children := got.Children()
		if len(children) != len(want.elems) {
			t.Fatalf("%q: %d children, encoding/json reads %d", buf, len(children), len(want.elems))
		}
		order := make([]int, len(want.elems))
		for i := range order {
			order[i] = i
		}
		if want.kind == jsonspirit.Object {
			if slices.ContainsFunc(want.names, func(s string) bool { return !isASCII(s) }) {
				return
			}
			slices.SortStableFunc(order, func(a, b int) int { return strings.Compare(want.names[a], want.names[b]) })
		}
		for i, at := range order {
			if want.kind == jsonspirit.Object && children[i].Name != want.names[at] {
				t.Fatalf("%q: member %d is named %q, encoding/json reads %q", buf, i, children[i].Name, want.names[at])
			}
			agree(t, buf, children[i].Node, want.elems[at])
		}
		if want.kind == jsonspirit.Object && len(want.names) > 0 {
			if first := got.Find(want.names[0]); first == nil {
				t.Fatalf("%q: Find(%q) finds no member", buf, want.names[0])
			}
		}
	}
}
