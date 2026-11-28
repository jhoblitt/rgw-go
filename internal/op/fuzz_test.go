package op_test

import (
	"errors"
	"maps"
	"math"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// maxFuzzBody is the longest body the target feeds.
const maxFuzzBody = 64 << 10

// FuzzParseCompleteMultipart reads arbitrary CompleteMultipartUpload
// documents. A refusal must be ErrMalformedXML. The parts read must be what
// the document's own tree holds, read without the parser: the Part children
// of a CompleteMultipartUpload or CompletedMultipartUpload root, each under
// the number C's atoi makes of its first PartNumber with its first ETag as
// written, the last of a repeated number kept, in number order. Written back
// as a document, they must read as the same parts.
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
		byNumber := map[int]string{}
		for p := range root.Find("Part") {
			num, etag := p.FindFirst("PartNumber"), p.FindFirst("ETag")
			if num == nil || num.Text == "" || etag == nil {
				t.Fatalf("%q: read with a Part that lacks a number or an ETag", doc)
			}
			byNumber[atoi(num.Text)] = etag.Text
		}
		var want []op.CompletePart
		for _, n := range slices.Sorted(maps.Keys(byNumber)) {
			want = append(want, op.CompletePart{Number: n, ETag: byNumber[n]})
		}
		if len(want) == 0 || !slices.Equal(parts, want) {
			t.Fatalf("%q: read as %v, its tree holds %v", doc, parts, want)
		}

		var b strings.Builder
		b.WriteString("<CompleteMultipartUpload>")
		for _, p := range parts {
			b.WriteString("<Part><PartNumber>" + strconv.Itoa(p.Number) + "</PartNumber><ETag>" + xmltext.Escape(p.ETag) + "</ETag></Part>")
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
