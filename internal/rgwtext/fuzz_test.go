package rgwtext_test

import (
	"fmt"
	"math"
	"math/big"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// maxFuzzText is the longest text the target feeds.
const maxFuzzText = 4 << 10

// cSpace is what isspace takes in the C locale.
const cSpace = " \t\n\v\f\r"

// strto is glibc's base-10 strto* scan of s with arbitrary precision: the
// sign, the digits' value, and the index past the digits, 0 without any.
func strto(s string) (neg bool, mag *big.Int, end int) {
	rest := strings.TrimLeft(s, cSpace)
	if strings.HasPrefix(rest, "-") || strings.HasPrefix(rest, "+") {
		neg, rest = rest[0] == '-', rest[1:]
	}
	digits := rest[:len(rest)-len(strings.TrimLeft(rest, "0123456789"))]
	if digits == "" {
		return false, new(big.Int), 0
	}
	mag, _ = new(big.Int).SetString(digits, 10)
	return neg, mag, len(s) - len(rest) + len(digits)
}

// FuzzText reads arbitrary text with each of the package's readers, and
// holds each to an arbitrary-precision reading of what glibc and radosgw
// document: strtoll and strtoull saturate and set ERANGE exactly past their
// bounds, strtoull negating a signed value modulo 2^64, and each reads back
// the decimal form of every 64-bit number; the string-to-number wrappers
// take a whole C string or nothing; url_decode copies text without an
// escape, undoes a full percent-encoding, never grows its input, and reads a
// well-formed escape as net/url does, a + as a space only in a query.
func FuzzText(f *testing.F) {
	for _, s := range []string{
		"", "0", "-0", "+7", " \t\n\v\f\r12abc", "abc", "-", "+", "--1", "+-1", "9223372036854775807", "9223372036854775808",
		"-9223372036854775808", "-9223372036854775809", "18446744073709551615", "18446744073709551616", "-18446744073709551615",
		"-1", "99999999999999999999999999", "007", "5 ", "5\x00junk", "\x005", "1e3", "0x10", "１２",
		"a%20b", "a+b", "a?b+c", "a%3Fb+c", "%zz", "ab%4", "ab%", "%00", "a%\xc3\xbc", "%4b%4B=%7e", "%25%2B", "100%", "%%41",
	} {
		f.Add(s, int64(0), false)
		f.Add(s, int64(math.MinInt64), true)
	}
	f.Fuzz(func(t *testing.T, s string, x int64, inQuery bool) {
		if len(s) > maxFuzzText {
			return
		}
		checkStrto(t, s)
		checkStrto(t, strconv.FormatInt(x, 10))
		checkStrto(t, strconv.FormatUint(uint64(x), 10)) //nolint:gosec // every 64-bit pattern, as an unsigned number
		if v, end, erange := rgwtext.Strtoll(strconv.FormatInt(x, 10)); v != x || end != len(strconv.FormatInt(x, 10)) || erange {
			t.Fatalf("Strtoll reads %d back as %d, %d, %t", x, v, end, erange)
		}
		checkURLDecode(t, s, inQuery)

		c := rgwtext.CString(s)
		if !strings.HasPrefix(s, c) || strings.Contains(c, "\x00") || (len(c) < len(s) && s[len(c)] != 0) {
			t.Fatalf("CString(%q) is %q", s, c)
		}
	})
}

func checkStrto(t *testing.T, s string) {
	t.Helper()
	neg, mag, wantEnd := strto(s)
	signed := new(big.Int).Set(mag)
	if neg {
		signed.Neg(signed)
	}
	wantV, wantRange := int64(0), false
	switch {
	case signed.Cmp(big.NewInt(math.MaxInt64)) > 0:
		wantV, wantRange = math.MaxInt64, true
	case signed.Cmp(big.NewInt(math.MinInt64)) < 0:
		wantV, wantRange = math.MinInt64, true
	default:
		wantV = signed.Int64()
	}
	v, end, erange := rgwtext.Strtoll(s)
	if v != wantV || end != wantEnd || erange != wantRange {
		t.Fatalf("Strtoll(%q) is %d, %d, %t, not %d, %d, %t", s, v, end, erange, wantV, wantEnd, wantRange)
	}
	if got := rgwtext.Atoll(s); got != wantV {
		t.Fatalf("Atoll(%q) is %d, not %d", s, got, wantV)
	}
	if got, ok := rgwtext.StrictStrtoll(s); ok != (wantEnd != 0 && wantEnd == len(s) && !wantRange) || (ok && got != wantV) || (!ok && got != 0) {
		t.Fatalf("StrictStrtoll(%q) is %d, %t", s, got, ok)
	}
	if got, rest, ok := rgwtext.ScanInt(s); ok != (wantEnd != 0) || (ok && (got != int32(wantV) || rest != s[wantEnd:])) || (!ok && (got != 0 || rest != s)) { //nolint:gosec // %d stores an int
		t.Fatalf("ScanInt(%q) is %d, %q, %t", s, got, rest, ok)
	}

	wantU, wantURange := uint64(0), false
	if mag.IsUint64() {
		wantU = mag.Uint64()
		if neg {
			wantU = -wantU
		}
	} else {
		wantU, wantURange = math.MaxUint64, true
	}
	u, end, erange := rgwtext.Strtoull(s)
	if u != wantU || end != wantEnd || erange != wantURange {
		t.Fatalf("Strtoull(%q) is %d, %d, %t, not %d, %d, %t", s, u, end, erange, wantU, wantEnd, wantURange)
	}

	// The wrappers read s as a C string, and take all of it or nothing.
	c, _, _ := strings.Cut(s, "\x00")
	cNeg, cMag, cEnd := strto(c)
	cSigned := new(big.Int).Set(cMag)
	if cNeg {
		cSigned.Neg(cSigned)
	}
	wantLL := cEnd == len(c) && cSigned.Cmp(big.NewInt(math.MaxInt64)) < 0
	if cSigned.Cmp(big.NewInt(math.MinInt64)) < 0 {
		cSigned.SetInt64(math.MinInt64)
	}
	ll, ok := rgwtext.StringToLL(s)
	if ok != wantLL || (ok && ll != cSigned.Int64()) || (!ok && ll != 0) {
		t.Fatalf("StringToLL(%q) is %d, %t", s, ll, ok)
	}
	if l, lOK := rgwtext.StringToL(s); lOK != wantLL || (lOK && l != int32(cSigned.Int64())) { //nolint:gosec // stringtol casts its long to int32_t
		t.Fatalf("StringToL(%q) is %d, %t", s, l, lOK)
	}
	cU := uint64(math.MaxUint64)
	if cMag.IsUint64() {
		cU = cMag.Uint64()
		if cNeg {
			cU = -cU
		}
	}
	wantULL := cEnd == len(c) && cU != math.MaxUint64
	ull, ok := rgwtext.StringToULL(s)
	if ok != wantULL || (ok && ull != cU) || (!ok && ull != 0) {
		t.Fatalf("StringToULL(%q) is %d, %t", s, ull, ok)
	}
	if ul, ulOK := rgwtext.StringToUL(s); ulOK != wantULL || (ulOK && ul != uint32(cU)) { //nolint:gosec // stringtoul casts its unsigned long to uint32_t
		t.Fatalf("StringToUL(%q) is %d, %t", s, ul, ulOK)
	}
}

func checkURLDecode(t *testing.T, s string, inQuery bool) {
	t.Helper()
	got := rgwtext.URLDecode(s, inQuery)
	if len(got) > len(s) {
		t.Fatalf("URLDecode(%q, %t) grows to %q", s, inQuery, got)
	}
	if !strings.ContainsAny(s, "%+") && got != s {
		t.Fatalf("URLDecode(%q, %t) is %q", s, inQuery, got)
	}
	var escaped strings.Builder
	for i := range len(s) {
		fmt.Fprintf(&escaped, "%%%02x", s[i])
	}
	if back := rgwtext.URLDecode(escaped.String(), inQuery); back != s {
		t.Fatalf("URLDecode(%q, %t) is %q, not %q", escaped.String(), inQuery, back, s)
	}
	// net/url refuses a malformed escape, where url_decode cuts the text or
	// empties it, and knows nothing of a ? that turns the query's rule on.
	if strings.Contains(s, "?") {
		return
	}
	unescape := url.PathUnescape
	if inQuery {
		unescape = url.QueryUnescape
	}
	want, err := unescape(s)
	if err == nil && got != want {
		t.Fatalf("URLDecode(%q, %t) is %q, net/url reads %q", s, inQuery, got, want)
	}
	if text, ok := rgwtext.URLDecodeOK(s, inQuery); text != got || ok != (err == nil) {
		t.Fatalf("URLDecodeOK(%q, %t) is %q, %t; net/url says %v", s, inQuery, text, ok, err)
	}
}
