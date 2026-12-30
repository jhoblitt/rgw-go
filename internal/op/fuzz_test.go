package op_test

import (
	"errors"
	"fmt"
	"maps"
	"math"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// namesChecksum are the elements of a Part that name a checksum of it.
var namesChecksum = regexp.MustCompile(`^Checksum(CRC32C?|CRC64NVME|SHA1|SHA256|SHA512|MD5|XXHASH(3|64|128)|XXH3|BLAKE3)$`)

// maxFuzzBody is the longest body the target feeds.
const maxFuzzBody = 64 << 10

// FuzzParseCompleteMultipart reads arbitrary CompleteMultipartUpload
// documents. A refusal must be ErrMalformedXML. The parts read must be what
// the document's own tree holds, read without the parser: the Part children
// of a CompleteMultipartUpload or CompletedMultipartUpload root, each under
// the number C's atoi makes of its first PartNumber with its first ETag as
// written, the last of a repeated number kept, in number order, and with it the
// first of its children that names a checksum and has text, and whether another
// follows. Written back as a document, they must read as the same parts.
func FuzzParseCompleteMultipart(f *testing.F) {
	for _, doc := range []string{
		"", " \n", "hello",
		`<CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Part><PartNumber>2</PartNumber><ETag>"b"</ETag></Part>` +
			`<Part><ETag>"a"</ETag><PartNumber>1</PartNumber></Part><Part><PartNumber>1</PartNumber><ETag>"a2"</ETag></Part></CompleteMultipartUpload>`,
		"<CompletedMultipartUpload>" + xmlPart("1", "x") + "</CompletedMultipartUpload>",
		completeDoc(xmlPart("1", ` "a" `), xmlPart("2", "&quot;b&quot;"), xmlPart("3", "<![CDATA[<c>]]>"), xmlPart("4", "")),
		completeDoc("<Part><PartNumber>1</PartNumber><ETag>a</ETag><PartNumber>2</PartNumber><ETag>b</ETag></Part>"),
		completeDoc("<X>"+xmlPart("9", "z")+"</X>", xmlPart("1", "a")),
		completeDoc(xmlPart("12abc", "x"), xmlPart("zzz", "x"), xmlPart(" \t7", "x"), xmlPart("+3", "x"), xmlPart("-2", "x"), xmlPart("007", "x")),
		completeDoc(xmlPart("4294967297", "x"), xmlPart("99999999999999999999", "y"), xmlPart("-99999999999999999999", "z")),
		completeDoc(xmlPart("9223372036854775807", "x"), xmlPart("-9223372036854775808", "y"), xmlPart("2147483648", "z")),
		"<CompleteMultipartUpload>" + xmlPart("1", "x"),
		completeDoc(xmlPart("1", "x")) + "<a/>",
		"<MultipartUpload>" + xmlPart("1", "x") + "</MultipartUpload>",
		xmlPart("1", "x"),
		completeDoc(),
		completeDoc("<Part><PartNumber>1</PartNumber></Part>"),
		completeDoc(xmlPart("", "x")),
		completeDoc(xmlPart("<n>1</n>", "x")),
		completeDoc("<X><Part/></X>", xmlPart("1", "x")),
		completeDoc("<Part><PartNumber>1</PartNumber><ETag>x</ETag><Part/></Part>"),
		completeDoc(`<Part PartNumber="1"><ETag>x</ETag></Part>`),
		completeDoc(xmlPartWith("1", "<ChecksumCRC32>NhCmhg==</ChecksumCRC32>"), xmlPartWith("2", "<ChecksumSHA1/><ChecksumMD5> x</ChecksumMD5>")),
		completeDoc(xmlPartWith("1", "<ChecksumCRC32>a</ChecksumCRC32><ChecksumXXH3>b</ChecksumXXH3>"), xmlPartWith("1", "<checksumcrc32>c</checksumcrc32>")),
		completeDoc(xmlPartWith("1", "<ChecksumSHA256>a<ChecksumSHA512>b</ChecksumSHA512></ChecksumSHA256><X><ChecksumCRC32C>c</ChecksumCRC32C></X>")),
	} {
		f.Add([]byte(doc))
	}
	f.Fuzz(func(t *testing.T, doc []byte) {
		if len(doc) > maxFuzzBody {
			return
		}
		parts, err := op.ParseCompleteMultipart(doc)
		if err != nil {
			if !errors.Is(err, op.ErrMalformedXML) || parts != nil {
				t.Fatalf("%q: %v, %v", doc, parts, err)
			}
			return
		}
		root, err := xmltext.Parse(doc)
		if err != nil || (root.Name != "CompleteMultipartUpload" && root.Name != "CompletedMultipartUpload") {
			t.Fatalf("%q: read as parts, its tree is %v, %v", doc, root, err)
		}
		byNumber := map[int]op.CompletePart{}
		for p := range root.Find("Part") {
			num, etag := p.FindFirst("PartNumber"), p.FindFirst("ETag")
			if num == nil || num.Text == "" || etag == nil {
				t.Fatalf("%q: read with a Part that lacks a number or an ETag", doc)
			}
			part := op.CompletePart{Number: atoi(num.Text), ETag: etag.Text}
			if sums := slices.DeleteFunc(slices.Clone(p.Children), func(e *xmltext.Element) bool { return e.Text == "" || !namesChecksum.MatchString(e.Name) }); len(sums) > 0 {
				part.Checksum = op.PartChecksum{Element: sums[0].Name, Value: sums[0].Text, Several: len(sums) > 1}
			}
			byNumber[part.Number] = part
		}
		var want []op.CompletePart
		for _, n := range slices.Sorted(maps.Keys(byNumber)) {
			want = append(want, byNumber[n])
		}
		if len(want) == 0 || !slices.Equal(parts, want) {
			t.Fatalf("%q: read as %v, its tree holds %v", doc, parts, want)
		}

		var b strings.Builder
		b.WriteString("<CompleteMultipartUpload>")
		for _, p := range parts {
			b.WriteString("<Part><PartNumber>" + strconv.Itoa(p.Number) + "</PartNumber><ETag>" + xmltext.Escape(p.ETag) + "</ETag>")
			if c := p.Checksum; c.Element != "" {
				b.WriteString("<" + c.Element + ">" + xmltext.Escape(c.Value) + "</" + c.Element + ">")
				if c.Several {
					b.WriteString("<ChecksumCRC32>x</ChecksumCRC32>")
				}
			}
			b.WriteString("</Part>")
		}
		b.WriteString("</CompleteMultipartUpload>")
		again, err := op.ParseCompleteMultipart([]byte(b.String()))
		if err != nil || !slices.Equal(again, parts) {
			t.Fatalf("%q: written back as %q it reads as %v, %v, not %v", doc, b.String(), again, err, parts)
		}
	})
}

// atoi is glibc's atoi with arbitrary precision: C white space, a sign and
// digits, the value held to a 64-bit long's range and then cut to an int's
// 32 bits; 0 without digits.
func atoi(s string) int {
	s = strings.TrimLeft(s, " \t\n\v\f\r")
	neg := strings.HasPrefix(s, "-")
	if neg || strings.HasPrefix(s, "+") {
		s = s[1:]
	}
	digits := s[:len(s)-len(strings.TrimLeft(s, "0123456789"))]
	v, ok := new(big.Int).SetString(digits, 10)
	if !ok {
		return 0
	}
	if neg {
		v.Neg(v)
	}
	switch {
	case v.Cmp(big.NewInt(math.MaxInt64)) > 0:
		v.SetInt64(math.MaxInt64)
	case v.Cmp(big.NewInt(math.MinInt64)) < 0:
		v.SetInt64(math.MinInt64)
	}
	return int(int32(v.Int64())) //nolint:gosec // atoi returns strtol's long as an int
}

var (
	// closedRange, openRange and suffixRange are RFC 7233's three forms of a
	// single byte range, with bounds an off_t holds.
	closedRange = regexp.MustCompile(`^bytes=([0-9]{1,18})-([0-9]{1,18})$`)
	openRange   = regexp.MustCompile(`^bytes=([0-9]{1,18})-$`)
	suffixRange = regexp.MustCompile(`^bytes=-([0-9]{1,18})$`)
)

func mustInt(t *testing.T, s string) int64 {
	t.Helper()
	n, err := strconv.ParseInt(s, 10, 64)
	if err != nil {
		t.Fatalf("%q is no bound: %v", s, err)
	}
	return n
}

// FuzzParseRange reads arbitrary Range values and resolves them against an
// object of the fuzzed size. ParseRange must not panic. A refusal is
// ErrInvalidRange with no range; a value that is no range is the whole
// object; a range has an end of -1 or one at or past its start, and a
// negative start only as a suffix. It reads the value as a C string. A
// single range in one of RFC 7233's three forms reads to that form's bounds,
// a closed one whose end is before its start being refused. RangeToOfs then
// refuses only a start at or past the end of an object that has bytes, and
// otherwise gives a first byte no later than the last, both inside the
// object: the bytes RFC 7233 names for those forms. go test runs the seeds;
// go test -fuzz=FuzzParseRange explores from them.
func FuzzParseRange(f *testing.F) {
	for _, seed := range []string{
		"bytes=0-10", "bytes=4-", "bytes=-7", " bytes=0-1", "items=0-1", "bytesx=0-1", "\t\nbytes\v=7-8", "", "x-bytes=2-3",
		"=0-1", "byt=0-1", "Bytes = 3-4", "bytes=0-1,5-6", "bytes=abc-5", "bytes= +1 - 2", "bytes=-", "bytes=-5-10",
		"bytes=99999999999999999999-", "bytes=-99999999999999999999", "bytes=4-\x009", "bytes=10-5", "bytes=1-x", "bytes=5",
		"bytes=", "bytes=0--1", "bytes=-0", "bytes=0-0", "bytes=9223372036854775807-9223372036854775807",
	} {
		f.Add(seed, uint64(11))
		f.Add(seed, uint64(0))
	}
	f.Fuzz(func(t *testing.T, value string, size uint64) {
		if len(value) > 256 || size > math.MaxInt64 {
			return
		}
		ofs, end, partial, err := op.ParseRange(value)
		cut, _, _ := strings.Cut(value, "\x00")
		cofs, cend, cpartial, cerr := op.ParseRange(cut)
		switch {
		case cofs != ofs || cend != end || cpartial != partial || !errors.Is(cerr, err):
			t.Fatalf("%q reads as %d, %d, %t, %v, and %q as %d, %d, %t, %v", value, ofs, end, partial, err, cut, cofs, cend, cpartial, cerr)
		case err != nil && (!errors.Is(err, op.ErrInvalidRange) || ofs != 0 || end != -1 || partial):
			t.Fatalf("%q is refused with %v, %d, %d, %t", value, err, ofs, end, partial)
		case !partial && (ofs != 0 || end != -1):
			t.Fatalf("%q is no range and reads as %d, %d", value, ofs, end)
		case end < -1 || end >= 0 && end < ofs || ofs < 0 && end != -1:
			t.Fatalf("%q reads as %d, %d", value, ofs, end)
		}
		n := int64(size) //nolint:gosec // size is at most MaxInt64
		// want is the first and last byte RFC 7233 gives the form, and
		// whether it names any byte of the object.
		var (
			wantFirst, wantLast int64
			known, satisfiable  bool
		)
		if m := closedRange.FindStringSubmatch(value); m != nil {
			a, b := mustInt(t, m[1]), mustInt(t, m[2])
			if b < a {
				if !errors.Is(err, op.ErrInvalidRange) {
					t.Fatalf("%q, whose end is before its start, reads as %d, %d, %t, %v", value, ofs, end, partial, err)
				}
				return
			}
			known, satisfiable, wantFirst, wantLast = true, a < n, a, min(b, n-1)
		} else if m := openRange.FindStringSubmatch(value); m != nil {
			known, satisfiable, wantFirst, wantLast = true, mustInt(t, m[1]) < n, mustInt(t, m[1]), n-1
		} else if m := suffixRange.FindStringSubmatch(value); m != nil && mustInt(t, m[1]) > 0 {
			known, satisfiable, wantFirst, wantLast = true, n > 0, max(n-mustInt(t, m[1]), 0), n-1
		}
		if known && (err != nil || !partial) {
			t.Fatalf("%q reads as %d, %d, %t, %v", value, ofs, end, partial, err)
		}
		if err != nil {
			return
		}
		first, last, err := op.RangeToOfs(size, ofs, end)
		switch {
		case err != nil && (!errors.Is(err, op.ErrInvalidRange) || size == 0 || ofs < n):
			t.Fatalf("%q, read as %d, %d, is refused for an object of %d bytes: %v", value, ofs, end, size, err)
		case err == nil && (first > last || size > 0 && last >= size):
			t.Fatalf("%q, read as %d, %d, is bytes %d to %d of an object of %d bytes", value, ofs, end, first, last, size)
		case known && size > 0 && (satisfiable != (err == nil) || err == nil && (first != uint64(wantFirst) || last != uint64(wantLast))): //nolint:gosec // both are inside the object
			t.Fatalf("%q is bytes %d to %d, %v, of an object of %d bytes, where RFC 7233 gives %d to %d, satisfiable %t",
				value, first, last, err, size, wantFirst, wantLast, satisfiable)
		}
	})
}

// copyRange is the form RGWPutObj::init_processing takes for
// x-amz-copy-source-range: "bytes=", digits or none, "-", digits or none.
var copyRange = regexp.MustCompile(`^bytes=([0-9]*)-([0-9]*)$`)

// FuzzParseCopySourceRange reads arbitrary x-amz-copy-source-range values,
// and the value written for a fuzzed pair of bounds. It must not panic, a
// refusal is ErrInvalidArgument or ErrInvalidRange, and a range it accepts
// has a first byte no later than its last, both an off_t. It reads the
// value as a C string, takes exactly the values of the form copyRange, and
// reads their bounds as strtoull does, computed here with big integers: a
// first bound past the last, or either past an off_t, is ErrInvalidRange. go
// test runs the seeds; go test -fuzz=FuzzParseCopySourceRange explores from
// them.
func FuzzParseCopySourceRange(f *testing.F) {
	for _, seed := range []string{
		"bytes=0-10", "bytes=5-", "bytes=-5", "bytes=-", "bytes=10-5", "bytes=0-9223372036854775807", "bytes=0-9223372036854775808",
		"bytes=9223372036854775808-9223372036854775809", "bytes=18446744073709551616-18446744073709551617", "Bytes=0-1", " bytes=0-1",
		"bytes=0-1 ", "bytes=+0-1", "bytes=0-1,2-3", "bytes=0-1\x00x", "bytes=0x1-2", "bytes=0", "",
	} {
		f.Add(seed, uint64(3), uint64(7))
	}
	f.Fuzz(func(t *testing.T, value string, a, b uint64) {
		if len(value) > 256 {
			return
		}
		for _, v := range []string{value, fmt.Sprintf("bytes=%d-%d", a, b)} {
			first, last, err := op.ParseCopySourceRange(v)
			cut, _, _ := strings.Cut(v, "\x00")
			cfirst, clast, cerr := op.ParseCopySourceRange(cut)
			switch {
			case cfirst != first || clast != last || !errors.Is(cerr, err):
				t.Fatalf("%q reads as %d, %d, %v, and %q as %d, %d, %v", v, first, last, err, cut, cfirst, clast, cerr)
			case err != nil && (!errors.Is(err, op.ErrInvalidArgument) && !errors.Is(err, op.ErrInvalidRange) || first != 0 || last != 0):
				t.Fatalf("%q is refused with %v, %d, %d", v, err, first, last)
			case first > last || last > math.MaxInt64:
				t.Fatalf("%q reads as %d, %d", v, first, last)
			}
			m := copyRange.FindStringSubmatch(cut)
			if (m == nil) != errors.Is(err, op.ErrInvalidArgument) {
				t.Fatalf("%q reads as %d, %d, %v", v, first, last, err)
			}
			if m == nil {
				continue
			}
			var bounds [2]*big.Int
			for i, digits := range m[1:] {
				bounds[i] = new(big.Int)
				if digits != "" {
					bounds[i].SetString(digits, 10)
				}
			}
			maxOff := big.NewInt(math.MaxInt64)
			inRange := bounds[0].Cmp(bounds[1]) <= 0 && bounds[1].Cmp(maxOff) <= 0
			if inRange != (err == nil) || err == nil && (first != bounds[0].Uint64() || last != bounds[1].Uint64()) {
				t.Fatalf("%q reads as %d, %d, %v, where its bounds are %s and %s", v, first, last, err, bounds[0], bounds[1])
			}
		}
	})
}

// httpForms are RFC 7231's three HTTP date forms: the layout Go's time
// package reads each with, and the form itself, every field at its full
// width. Go alone reads more than the form: a sign in a two-digit year, a
// one-digit hour, and a fraction after the seconds, all of which glibc's
// strptime refuses, so only a date of the form is compared.
var httpForms = []struct {
	layout string
	form   *regexp.Regexp
}{
	{"Mon, 02 Jan 2006 15:04:05 GMT", regexp.MustCompile(`^(?i:mon|tue|wed|thu|fri|sat|sun), \d{2} (?i:[a-z]{3}) \d{4} \d{2}:\d{2}:\d{2} GMT$`)},
	{"Monday, 02-Jan-06 15:04:05 GMT", regexp.MustCompile(`^(?i:mon|tues|wednes|thurs|fri|satur|sun)(?i:day), \d{2}-(?i:[a-z]{3})-\d{2} \d{2}:\d{2}:\d{2} GMT$`)},
	{"Mon Jan _2 15:04:05 2006", regexp.MustCompile(`^(?i:mon|tue|wed|thu|fri|sat|sun) (?i:[a-z]{3}) [ \d]\d \d{2}:\d{2}:\d{2} \d{4}$`)},
}

// FuzzParseHTTPTime reads arbitrary If-Modified-Since values, and unquotes
// arbitrary ETag conditions. ParseHTTPTime must not panic, a refusal is
// ErrInvalidArgument with the zero time, a time it reads is in UTC with
// seconds that fit 32 bits, and the value is read as a C string. A date Go
// reads in one of HTTP's three forms, from 1970 to 2105, reads to the same
// instant. Unquote must give a part of the value no longer than it, the
// value itself unless it opens with a double quote, and whatever a pair of
// double quotes holds, whatever spaces follow. go test runs the seeds; go
// test -fuzz=FuzzParseHTTPTime explores from them.
func FuzzParseHTTPTime(f *testing.F) {
	for _, seed := range []string{
		"Sat, 29 Oct 2100 19:43:31 GMT", "Sat, 29 Oct 2100 19:43:31 UTC", "Sun, 27 Sep 2026 01:02:03 GMTx", "Sun, 27 Sep 2026 01:02:03GMT",
		"SUNDAY, 27 sEp 2026 01:02:03 GMT", "MonTue, 27 Sep 2026 01:02:03 GMT", "SunMon Oct 29 19:43:31 1994",
		"Sat, 29 Oct 2100 19:43:31 +0100", "Sat, 29 Oct 2100 19:43:31 +01:30", "Sat, 29 Oct 2100 19:43:31 Z",
		"Sun, 31 Feb 2026 01:02:03 GMT", "Sun, 27 Sep 2026 23:59:60 GMT", "Thu, 01 Jan 1960 00:00:00 GMT",
		"Sun, 07 Feb 2106 06:28:16 GMT", "Saturday, 29-Oct-94 19:43:31 GMT", "Saturday, 29-Oct-69 19:43:31 GMT",
		"Sat Oct 29 19:43:31 1994", "Sat Oct  9 19:43:31 1994  ", "2026-09-28T01:02:03Z", "2026-09-28T01:02:03.250Z",
		"2026-09-28 01:02:03", " 2026-09-28T01:02:03 Z", "2026-09-28T01:02:03.-5Z", "2106-02-07T06:28:14.2000000000Z",
		"0000-01-01T00:00:00Z", "Sun, 27 Sep 2026 01:02:03 GMT\x00x", "yesterday", "1700000000", "Sat, 29 Oct 2100 19:43:31",
		`"abc"`, `abc`, `"abc"   `, `"abc`, `"`, `"   `, `""`, `" "  `, `"a"b"`, ` "abc"`, `*`, "",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 256 {
			return
		}
		got, err := op.ParseHTTPTime(s)
		cut, _, _ := strings.Cut(s, "\x00")
		cgot, cerr := op.ParseHTTPTime(cut)
		switch {
		case !cgot.Equal(got) || (cerr == nil) != (err == nil):
			t.Fatalf("%q reads as %s, %v, and %q as %s, %v", s, got, err, cut, cgot, cerr)
		case err != nil && (!errors.Is(err, op.ErrInvalidArgument) || !got.IsZero()):
			t.Fatalf("%q is refused with %v and %s", s, err, got)
		case err == nil && (got.Location() != time.UTC || got.Unix() < 0 || got.Unix() > math.MaxUint32):
			t.Fatalf("%q reads as %s", s, got)
		}
		for _, form := range httpForms {
			want, perr := time.Parse(form.layout, s)
			if perr != nil || want.Year() < 1970 || want.Year() > 2105 || !form.form.MatchString(s) {
				continue
			}
			if err != nil || !got.Equal(want) {
				t.Fatalf("%q reads as %s, %v, where Go's %q reads %s", s, got, err, form.layout, want)
			}
		}

		unquoted := op.Unquote(s)
		switch {
		case len(unquoted) > len(s) || !strings.Contains(s, unquoted):
			t.Fatalf("Unquote(%q) is %q", s, unquoted)
		case !strings.HasPrefix(s, `"`) && unquoted != s:
			t.Fatalf("Unquote(%q) is %q", s, unquoted)
		}
		for _, spaces := range []string{"", " ", "   "} {
			if quoted := `"` + s + `"` + spaces; op.Unquote(quoted) != s {
				t.Fatalf("Unquote(%q) is %q", quoted, op.Unquote(quoted))
			}
		}
	})
}
