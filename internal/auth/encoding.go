package auth

import (
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/iso8601"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/strptime"
)

// isSpace is isspace in the C locale, which radosgw never leaves.
func isSpace(c byte) bool {
	return c == ' ' || c == '\t' || c == '\n' || c == '\v' || c == '\f' || c == '\r'
}

func isDigit(c byte) bool { return c >= '0' && c <= '9' }

func isAlnum(c byte) bool {
	return isDigit(c) || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// asciiLower is ::tolower over every byte, which in the C locale changes
// only A to Z.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		b[i] = lowerASCII(c)
	}
	return string(b)
}

const upperHex = "0123456789ABCDEF"

// aws4URIEncode is aws4_uri_encode
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth_s3.h#L555-L590 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.h#L558-L593 at v20.2.4):
// alphanumerics, '-', '_', '.', '~' and, unless encodeSlash, '/' pass;
// every other byte is rgw_uri_escape_char's %XX in upper case.
func aws4URIEncode(s string, encodeSlash bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		c := s[i]
		switch {
		case isAlnum(c), c == '-', c == '_', c == '.', c == '~', c == '/' && !encodeSlash:
			b.WriteByte(c)
		default:
			b.WriteByte('%')
			b.WriteByte(upperHex[c>>4])
			b.WriteByte(upperHex[c&0xf])
		}
	}
	return b.String()
}

// aws4Recode is aws4_uri_recode: url_decode outside query mode, then
// aws4_uri_encode.
func aws4Recode(s string, encodeSlash bool) string {
	return aws4URIEncode(rgwtext.URLDecode(s, false), encodeSlash)
}

// trimSpace is rgw_trim_whitespace.
func trimSpace(s string) string {
	for s != "" && isSpace(s[0]) {
		s = s[1:]
	}
	for s != "" && isSpace(s[len(s)-1]) {
		s = s[:len(s)-1]
	}
	return s
}

// collapseSpace is boost::trim_all: trimSpace, then each inner run of
// whitespace becomes the run's first character, since boost formats each run
// with head_finder(1), not with a space; "a\t b" keeps its tab.
func collapseSpace(s string) string {
	s = trimSpace(s)
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		b.WriteByte(s[i])
		if isSpace(s[i]) {
			for i+1 < len(s) && isSpace(s[i+1]) {
				i++
			}
		}
	}
	return b.String()
}

// decidingHeaders are the headers outside x-amz- held to foldedInSignature's
// rule: a run of white space has a handler or the authorizer decide otherwise,
// or a space at the end would, had the frontend not trimmed it
// (internal/frontend/headerend.go).
var decidingHeaders = map[string]bool{
	// "*" with a space after it is no wildcard, and a date's fraction is
	// scaled by the white space in it.
	"if-match": true, "if-none-match": true, "if-modified-since": true, "if-unmodified-since": true,
	// An open range's end, once a space follows it, is byte 0.
	"range": true,
	// A CORS rule compares each whole.
	"origin": true, "access-control-request-method": true,
	// aws:SecureTransport is a comparison with "https", and aws:SourceIp
	// takes no address with a space after it.
	"x-forwarded-proto": true, "x-forwarded-for": true,
	// A StringEquals on aws:Referer, a Deny's included, matches one value and
	// not the other, and a URI holds no raw space.
	"referer": true,
}

// foldedInSignature reports whether a signature over the header name, in
// lower case, covers another value of it than v, the one its reader is given:
// collapseSpace writes v otherwise in the canonical headers, and name is an
// x-amz- header that is not exempt or one of decidingHeaders. SigV4 leaves
// every other header to the client to sign or not, and one a client did sign
// is served as sent; docs/differences.md lists what that leaves open.
func foldedInSignature(name, v string) bool {
	return (strings.HasPrefix(name, "x-amz-") || decidingHeaders[name]) && collapseSpace(v) != v && !foldExempt(name, v)
}

// foldExempt lists the headers of foldedInSignature's rule served with white
// space their signature folds. A header is exempt only where no answer
// depends on the fold; an x-amz- header added to rgw-go later is held to the
// rule until it is listed here.
func foldExempt(name, v string) bool {
	switch name {
	case "if-modified-since", "if-unmodified-since",
		"x-amz-copy-source-if-modified-since", "x-amz-copy-source-if-unmodified-since", "x-amz-if-match-last-modified-time":
		// asctime's form puts two spaces before a one-digit day, and
		// op.ParseHTTPTime takes any run for one in each form that begins
		// with a day's name. Its ISO 8601 form scales a fraction by its
		// length, white space included, so a value in it is not exempt.
		return v != "" && isAlnum(v[0]) && !isDigit(v[0])
	case trailerListHeader:
		// op.TrailerNames gives one list of names for a value and its fold,
		// but for a run inside a name, which is then no checksum's.
		return true
	}
	// User metadata is stored and returned, and chooses nothing. A run in it
	// is text its client means to keep, so its length is left unsigned, as
	// radosgw leaves it (docs/differences.md).
	return strings.HasPrefix(name, "x-amz-meta-")
}

// isBase64Charset is is_base64_for_content_md5 over every byte: an
// alphanumeric, whitespace, '+', '/' or '='.
func isBase64Charset(s string) bool {
	for i := range len(s) {
		c := s[i]
		if !isAlnum(c) && !isSpace(c) && c != '+' && c != '/' && c != '=' {
			return false
		}
	}
	return true
}

// checkStrEnd is check_str_end: only whitespace remains.
func checkStrEnd(rest string) bool { return trimSpace(rest) == "" }

// checkGMTEnd is check_gmt_end: something remains, and past any whitespace
// it starts with GMT or UTC; what follows is never read.
func checkGMTEnd(rest string) bool {
	if rest == "" {
		return false
	}
	for rest != "" && isSpace(rest[0]) {
		rest = rest[1:]
	}
	return strings.HasPrefix(rest, "GMT") || strings.HasPrefix(rest, "UTC")
}

// parseISO8601Basic is the instant internal_timegm makes of what
// iso8601.ParseBasic, radosgw's parse_iso8601 without the extended format,
// reads. The fraction is dropped: radosgw's auth paths pass no pns, or build
// the header time from whole seconds.
func parseISO8601Basic(s string) (time.Time, bool) {
	t, _, ok := iso8601BasicDate(s)
	return t, ok
}

// iso8601BasicDate is parseISO8601Basic that also returns the year as
// strptime read it, before internal_timegm carries a second 60 into the next
// year.
func iso8601BasicDate(s string) (t time.Time, year int, ok bool) {
	fields, _, ok := iso8601.ParseBasic(s)
	if !ok {
		return time.Time{}, 0, false
	}
	return fields.Timegm(), fields.Year, true
}

// rfc2616Forms are parse_rfc2616's attempts in its order, each with the
// check it makes of what strptime leaves
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L566-L597 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L579-L610 at v20.2.4).
var rfc2616Forms = []struct {
	format string
	end    func(string) bool
}{
	{"%A, %d-%b-%y %H:%M:%S ", checkGMTEnd},   // RFC 850
	{"%a %b %d %H:%M:%S %Y", checkStrEnd},     // asctime
	{"%a, %d %b %Y %H:%M:%S ", checkGMTEnd},   // RFC 1123
	{"%a, %d %b %Y %H:%M:%S %z", checkStrEnd}, // RFC 1123 with a numeric zone
}

// parseRFC2616 is parse_rfc2616
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L594-L597 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L607-L610 at v20.2.4).
// The numeric zone is applied, as rgw_create_s3_canonical_header subtracts
// tm_gmtoff from the header time
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth_s3.cc#L241-L242 at v19.2.6).
func parseRFC2616(s string) (time.Time, bool) {
	t, _, ok := rfc2616Date(s)
	return t, ok
}

// rfc2616Date is parseRFC2616 that also returns the year as strptime read it,
// before internal_timegm's carries and the zone offset move the instant.
func rfc2616Date(s string) (t time.Time, year int, ok bool) {
	s = rgwtext.CString(s)
	for _, form := range rfc2616Forms {
		if fields, rest, parsed := strptime.Parse(strptime.Tm{}, s, form.format); parsed && form.end(rest) {
			return fields.Timegm().Add(-time.Duration(fields.Gmtoff) * time.Second), fields.Year, true
		}
	}
	return time.Time{}, 0, false
}
