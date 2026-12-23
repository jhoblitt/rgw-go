package policy

import (
	"bytes"
	"encoding/base64"
	"math"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// maxFuzzText is the longest pattern, input or value the targets feed.
const maxFuzzText = 4 << 10

// glob reports whether pattern matches input, each a sequence of units: star
// matches any run of units, one any single unit, and every other unit
// itself. It is the textbook table, which no matcher here shares code with.
func glob[T comparable](input, pattern []T, star, one T) bool {
	held := make([]bool, len(input)+1)
	held[0] = true
	for _, p := range pattern {
		next := make([]bool, len(input)+1)
		next[0] = p == star && held[0]
		for i := 1; i <= len(input); i++ {
			switch p {
			case star:
				next[i] = held[i] || next[i-1]
			case one, input[i-1]:
				next[i] = held[i-1]
			}
		}
		held = next
	}
	return held[len(input)]
}

// foldASCII is s with its ASCII capitals in lower case, when fold is set.
func foldASCII(s string, fold bool) []byte {
	b := []byte(s)
	if fold {
		for i, c := range b {
			if 'A' <= c && c <= 'Z' {
				b[i] = c + 'a' - 'A'
			}
		}
	}
	return b
}

// FuzzMatch matches an arbitrary input against an arbitrary pattern with
// each matcher: fnmatch's, which radosgw's operators and ARNs use, and the
// two readings of Amazon S3's StringLike. Each must answer the same twice.
// A pattern of *, ? and ordinary bytes alone must match as the textbook
// table matches it: fnmatch's by bytes, folding ASCII when asked;
// amazonLike by code points and amazonLikeUnits by UTF-16 units, which must
// agree within the Basic Multilingual Plane; and all three together on
// ASCII. A pattern of each input byte escaped must match that input, "*"
// must match everything, and MatchPolicy must be MatchWildcards over the
// colon-delimited components.
func FuzzMatch(f *testing.F) {
	for _, seed := range [][2]string{
		{"", ""},
		{"abc", "abC"},
		{"?bc", "abc"},
		{"a?c?e", "abcde"},
		{"*", ""},
		{"*a", ""},
		{"a*c*e", "abBce"},
		{"http://example.com/*/*.jpg", "http://example.com/fun/smiley.jpg"},
		{"a*c", "abcc"},
		{"a*bc", "abcbc"},
		{"[ab]c", "bc"},
		{"[!a]c", "bc"},
		{"[^a]c", "ac"},
		{"[a-c]", "b"},
		{`\*`, "*"},
		{"[A-Z]", "q"},
		{"[[:upper:]]", "a"},
		{"[[=a=]]", "A"},
		{"\xc3\x89", "\xc3\xa9"},
		{"[]a]", "]"},
		{"[a-]", "-"},
		{`[a-\z]`, "m"},
		{"[\x80-\xff]", "\xc3"},
		{"[z-a]", "m"},
		{"[a", "[a"},
		{"[[", "[["},
		{"[a-", "[a-"},
		{"[[:alpha:]]", "q"},
		{"[![:foo:]]", "a"},
		{"[[:alpha]", ":"},
		{"[[.a.]]", "a"},
		{`[a[:alpha:]\]x]`, "ax]"},
		{`[a[=b=]\]x]`, "a"},
		{`[a[.b.]\]x]`, "a"},
		{`a\`, `a\`},
		{`\\`, `\`},
		{"*?", ""},
		{"*[a", "x[a"},
		{"abc\x00def", "abc"},
		{"abc", "abc\x00xyz"},
		{"a:*:e", "a:bcd:e"},
		{"a:*", "a:b:c"},
		{"S3:getobject", "s3:GetObject"},
		{"arn:aws:s3:::bucket/*/x", "arn:aws:s3:::bucket/abc/x"},
		{`x:a\:y`, "x:a:y"},
		{"?", "é"},
		{"??", "é"},
		{"?", "\U0001F600"},
		{"??", "\U0001F600"},
		{"?*?", "\U0001F600"},
		{"a\xffb", "a\xffb"},
		{"a\xfeb", "a\xffb"},
		{"[" + strings.Repeat("[:alpha:]", 8) + "]", "q"},
		{strings.Repeat("*a", 16), strings.Repeat("a", 40)},
	} {
		f.Add(seed[0], seed[1], false)
		f.Add(seed[0], seed[1], true)
	}
	f.Fuzz(func(t *testing.T, pattern, input string, fold bool) {
		if len(pattern) > maxFuzzText || len(input) > maxFuzzText {
			return
		}
		got := MatchWildcards(pattern, input, fold)
		if MatchWildcards(pattern, input, fold) != got {
			t.Fatalf("MatchWildcards(%q, %q, %t) answers both ways", pattern, input, fold)
		}
		like, units := amazonLike(input, new(plainText(pattern))), amazonLikeUnits(input, new(plainText(pattern)))
		if amazonLike(input, new(plainText(pattern))) != like || amazonLikeUnits(input, new(plainText(pattern))) != units {
			t.Fatalf("amazonLike(%q, %q) answers both ways", input, pattern)
		}
		small := len(pattern)*len(input) <= 1<<16
		cPattern, cInput := rgwtext.CString(pattern), rgwtext.CString(input)

		if !strings.ContainsAny(cPattern, `[\`) && small {
			if want := glob(foldASCII(cInput, fold), foldASCII(cPattern, fold), '*', '?'); got != want {
				t.Fatalf("MatchWildcards(%q, %q, %t) is %t, the table says %t", pattern, input, fold, got, want)
			}
		}
		if utf8.ValidString(pattern) && utf8.ValidString(input) && small {
			if want := glob([]rune(input), []rune(pattern), '*', '?'); like != want {
				t.Fatalf("amazonLike(%q, %q) is %t, the table says %t", input, pattern, like, want)
			}
			if want := glob(utf16.Encode([]rune(input)), utf16.Encode([]rune(pattern)), '*', '?'); units != want {
				t.Fatalf("amazonLikeUnits(%q, %q) is %t, the table says %t", input, pattern, units, want)
			}
			bmp := func(r rune) bool { return r > 0xFFFF }
			if !strings.ContainsFunc(pattern, bmp) && !strings.ContainsFunc(input, bmp) && like != units {
				t.Fatalf("amazonLike(%q, %q) is %t and amazonLikeUnits %t within the Basic Multilingual Plane", input, pattern, like, units)
			}
		}
		ascii := func(s string) bool {
			return !strings.ContainsFunc(s, func(r rune) bool { return r == 0 || r >= utf8.RuneSelf })
		}
		if ascii(pattern) && ascii(input) && !strings.ContainsAny(pattern, `[\`) && !fold && got != like {
			t.Fatalf("MatchWildcards(%q, %q) is %t and amazonLike %t", pattern, input, got, like)
		}

		var escaped strings.Builder
		for i := range len(cInput) {
			escaped.WriteByte('\\')
			escaped.WriteByte(cInput[i])
		}
		if !MatchWildcards(escaped.String(), input, fold) || !MatchWildcards("*", input, fold) || !amazonLike(input, new(plainText("*"))) {
			t.Fatalf("%q does not match itself escaped, or a lone *", input)
		}

		byComponent := true
		pParts, iParts := strings.Split(pattern, ":"), strings.Split(input, ":")
		if len(pParts) != len(iParts) {
			byComponent = false
		}
		for i := 0; byComponent && i < len(pParts); i++ {
			byComponent = MatchWildcards(pParts[i], iParts[i], fold)
		}
		if MatchPolicy(pattern, input, fold) != byComponent {
			t.Fatalf("MatchPolicy(%q, %q, %t) is %t, its components say %t", pattern, input, fold, !byComponent, byComponent)
		}
	})
}

var (
	// decimalFloat is a decimal floating-point number as strtod and
	// strconv.ParseFloat both read one, after strtod's white space.
	decimalFloat = regexp.MustCompile(`\A[ \t\n\v\f\r]*([+-]?(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:[eE][+-]?[0-9]+)?)\z`)
	// strtodForm is every form strtod converts whole: a decimal or hex
	// float, an infinity, or a NaN with or without a payload.
	strtodForm = regexp.MustCompile(`(?i)\A[ \t\n\v\f\r]*[+-]?(?:(?:[0-9]+\.?[0-9]*|\.[0-9]+)(?:e[+-]?[0-9]+)?|` +
		`0x(?:[0-9a-f]+\.?[0-9a-f]*|\.[0-9a-f]+)(?:p[+-]?[0-9]+)?|inf(?:inity)?|nan(?:\([0-9a-z_]*\))?)\z`)
	// utcInstant is an RFC 3339 instant in UTC as as_date reads one: every
	// field at its full width, and up to nine digits of a second's fraction.
	utcInstant = regexp.MustCompile(`\A[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(?:\.[0-9]{1,9})?Z\z`)
)

// FuzzConvert converts an arbitrary condition value with each of
// Condition's conversions. A decimal number must convert to the double
// strconv.ParseFloat rounds it to, and nothing but one of strtod's forms may
// convert at all. An address without a prefix must convert exactly when
// net/netip reads it without a zone, to the same bytes; with a prefix the
// same address must convert up to its family's width and no further; and a
// MaskedIP's own text must convert back to it. Padded standard base64 must
// decode to its bytes, in either alphabet. An RFC 3339 instant in UTC must
// convert to that instant. An ARN that parses must render as its own text,
// and one that parses without wildcards must parse the same with them
// unless its resource holds a colon.
func FuzzConvert(f *testing.F) {
	for _, s := range []string{
		"", "0", "-0", "1.5", " \t12", "1e3", "1E+3", ".5", "5.", "+.5e-3", "0x1p3", "0X.8", "0x1.8p-1", "0x", "inf", "-Infinity", "nan", "NaN(abc_1)",
		"nan(", "1e309", "1e-400", "4.9e-324", "2.2250738585072011e-308", "1 ", "1x", "--1", "1_000", "0b11", "1e", "1e+",
		"1.2.3.4", "1.2.3.4/24", "1.2.3.4/33", "1.2.3.4/", "1.2.3.4/ +8", "1.2.3.4/-4294967288", "01.2.3.4", "1.2.3", "1.2.3.4.5", "256.1.1.1",
		"::", "::1", "::1/128", "::1/129", "1:2:3:4:5:6:7:8", "1:2:3:4:5:6:7::", "1:2:3:4:5:6:7:8::", "::ffff:1.2.3.4", "1:2:3:4:5:6:1.2.3.4",
		"fe80::1%eth0", "1::2::3", ":1", "1:", "12345::", "::g", "1.2.3.4\x00junk", "::1\x00/200", "2001:DB8::/32",
		"aGVsbG8=", "aGVsbG8", "aGVs\nbG8=", "a===", "-_-_", "+/+/", "YQ==", "YWI=", "=AAA", "aGVsbG8=junk",
		"2024", "2024-01", "2024-01-02", "2024-01-02T03Z", "2024-01-02T03:04Z", "2024-01-02T03:04:05Z", "2024-01-02T03:04:05.123456789Z",
		"1969-12-31T23:59:59Z", "2600-01-01T00:00:00Z", "2024-13-45T25:61:61Z", "2024-01-02T03:04:05Z ", "-0.5", "1e19", "nan",
		"2000-01-01T0:00:00Z", "2000-01-01T00:00:00,5Z", "2000-01-01T00:00:00.1234567890Z", "2000-02-29T23:59:59.999999999Z",
		"*", "arn:aws:s3:::bucket/key", "arn:aws:s3::tenant:bucket", "arn:*:*:*:*:*", "arn:aws:iam::acct:user/name", "arn:aws-cn:s3:::b",
		"arn:aws:s3:::a:b", "arn:aws:s3:::a\nb", "arn:aws:nope:::b", "arn:aws:s3", "ARN:aws:s3:::b", "arn:aws:s3:r*:a:b",
	} {
		f.Add(s, uint8(24))
	}
	f.Fuzz(func(t *testing.T, s string, n uint8) {
		if len(s) > maxFuzzText {
			return
		}
		checkNumber(t, s)
		checkNetwork(t, s, uint(n))
		checkBinary(t, s)
		checkDate(t, s)
		checkARN(t, s)
		AsBool(s)
	})
}

func checkNumber(t *testing.T, s string) {
	t.Helper()
	got, ok := AsNumber(s)
	if ok && !strtodForm.MatchString(s) {
		t.Fatalf("AsNumber(%q) converts what is none of strtod's forms, to %v", s, got)
	}
	m := decimalFloat.FindStringSubmatch(s)
	if m == nil {
		return
	}
	want, err := strconv.ParseFloat(m[1], 64)
	switch {
	case err != nil:
		if ok {
			t.Fatalf("AsNumber(%q) is %v, which strconv refuses: %v", s, got, err)
		}
	case ok:
		if math.Float64bits(got) != math.Float64bits(want) {
			t.Fatalf("AsNumber(%q) is %v, strconv reads %v", s, got, want)
		}
	case math.Abs(want) > 0x1p-1022:
		t.Fatalf("AsNumber(%q) refuses %v, a normal double", s, want)
	}
}

func checkNetwork(t *testing.T, s string, n uint) {
	t.Helper()
	m, ok := ParseMaskedIP(s)
	if ok {
		if m.Prefix > m.width() || m.V6 != strings.Contains(s, ":") || !m.Equal(m) {
			t.Fatalf("ParseMaskedIP(%q) is %+v", s, m)
		}
		back, backOK := ParseMaskedIP(m.String())
		if !backOK || back != m {
			t.Fatalf("ParseMaskedIP(%q) is %+v, whose text %q reads as %+v, %t", s, m, m.String(), back, backOK)
		}
	}
	if strings.ContainsAny(s, "/\x00") {
		return
	}
	addr, err := netip.ParseAddr(s)
	want := err == nil && addr.Zone() == ""
	if ok != want {
		t.Fatalf("ParseMaskedIP(%q) is %t, net/netip says %t (%v)", s, ok, want, err)
	}
	if !ok {
		return
	}
	var bytes16 [16]byte
	if addr.Is4() {
		a4 := addr.As4()
		copy(bytes16[12:], a4[:])
	} else {
		bytes16 = addr.As16()
	}
	if m.Addr != bytes16 || m.V6 == addr.Is4() || m.Prefix != m.width() {
		t.Fatalf("ParseMaskedIP(%q) is %+v, net/netip reads %v", s, m, addr)
	}
	n %= 140
	ranged, rangedOK := ParseMaskedIP(s + "/" + strconv.FormatUint(uint64(n), 10))
	if rangedOK != (n <= m.width()) || (rangedOK && (ranged.Addr != m.Addr || ranged.V6 != m.V6 || ranged.Prefix != n)) {
		t.Fatalf("ParseMaskedIP(%q/%d) is %+v, %t", s, n, ranged, rangedOK)
	}
}

func checkBinary(t *testing.T, s string) {
	t.Helper()
	got, ok := AsBinary(s)
	if want, err := base64.StdEncoding.Strict().DecodeString(s); err == nil && !strings.ContainsAny(s, "\r\n") {
		if !ok || !bytes.Equal(got, want) {
			t.Fatalf("AsBinary(%q) is %q, %t; it is base64 for %q", s, got, ok, want)
		}
	}
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.URLEncoding} {
		text := enc.EncodeToString([]byte(s))
		if back, backOK := AsBinary(text); !backOK || string(back) != s {
			t.Fatalf("AsBinary(%q) is %q, %t, not %q", text, back, backOK, s)
		}
	}
}

func checkDate(t *testing.T, s string) {
	t.Helper()
	got, ok := AsDate(s)
	if ok && got.Location() != time.UTC {
		t.Fatalf("AsDate(%q) is %v, not in UTC", s, got)
	}
	// time.Parse reads more than as_date does: an hour of one digit, and a
	// fraction of any length behind a point or a comma. The form is held
	// first, so that only the calendar is left to time.Parse.
	if !utcInstant.MatchString(s) {
		return
	}
	want, err := time.Parse("2006-01-02T15:04:05Z", s)
	if err != nil || want.Year() < 1970 || want.Year() > 2500 {
		return
	}
	if !ok || !got.Equal(want) {
		t.Fatalf("AsDate(%q) is %v, %t; it is the instant %v", s, got, ok, want)
	}
}

func checkARN(t *testing.T, s string) {
	t.Helper()
	for _, wildcards := range []bool{false, true} {
		a, ok := ParseARN(s, wildcards)
		if !ok {
			if a != (ARN{}) {
				t.Fatalf("ParseARN(%q, %t) refuses with %+v", s, wildcards, a)
			}
			continue
		}
		text := a.String()
		if text != s && (!wildcards || s != "*") {
			t.Fatalf("ParseARN(%q, %t) is %+v, which renders as %q", s, wildcards, a, text)
		}
		if back, backOK := ParseARN(text, wildcards); !backOK || back != a {
			t.Fatalf("ParseARN(%q, %t) is %+v, whose text %q reads as %+v, %t", s, wildcards, a, text, back, backOK)
		}
		if !wildcards && !strings.Contains(a.Resource, ":") {
			if wide, wideOK := ParseARN(s, true); !wideOK || wide != a {
				t.Fatalf("ParseARN(%q) is %+v without wildcards and %+v, %t with them", s, a, wide, wideOK)
			}
		}
	}
}
