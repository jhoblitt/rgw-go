package formatter_test

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/formatter"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// maxFuzzInput is the longest string the target feeds.
const maxFuzzInput = 4 << 10

// jsonDoc is the document f writes for one member.
func jsonDoc(f formatter.Formatter, name, value string) string {
	f.OpenObjectSection("s")
	f.DumpString(name, value)
	f.CloseSection()
	return string(f.Bytes())
}

// jsonMark and xmlMark are one mark of an admin document's text: U+FFFD and a
// byte as two upper-case hex digits, which JSON writes for a byte past ASCII
// alone.
var (
	jsonMark = regexp.MustCompile("\ufffd[89A-F][0-9A-F]")
	xmlMark  = regexp.MustCompile("\ufffd[0-9A-F][0-9A-F]")
)

// unmarked is s with every mark undone.
func unmarked(t *testing.T, mark *regexp.Regexp, s string) string {
	return mark.ReplaceAllStringFunc(s, func(m string) string {
		c, err := strconv.ParseUint(strings.TrimPrefix(m, "\ufffd"), 16, 8)
		if err != nil {
			t.Fatalf("mark %q: %v", m, err)
		}
		return string([]byte{byte(c)})
	})
}

// FuzzAdminJSON writes one member from arbitrary bytes. The admin document
// must be UTF-8 and JSON: for two strings of valid UTF-8 it must be the S3
// form's, which is radosgw's, byte for byte, and any other string must give
// back its bytes once its marks are undone, unless it held U+FFFD already.
func FuzzAdminJSON(f *testing.F) {
	for _, s := range [][2]string{
		{"", ""},
		{"a\xff", "a%FF"},
		{"a%25FF", "a%FF"},
		{"%FF%2525", "\xff%25"},
		{"%25%FF", "%\xff"},
		{"é", "%C3%A9"},
		{"\ufffd", "\xff"},
		{"\x00", "\uffff"},
		{"%2525252525FF", "%252525252541"},
		{"%", "%2"},
		{"a b/%FF", "a+b%ff"},
		{"\xed\xa0\x80", "\\ud800"},
		{"\ufffdFF\xff", "\ufffd\xff"},
		{"\xc3\xa9\xc3", "\xffFF"},
		{`"\`, "\x7f\t\n"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		if len(a) > maxFuzzInput || len(b) > maxFuzzInput {
			return
		}
		read := func(doc string) (name, value string) {
			if !utf8.ValidString(doc) {
				t.Fatalf("not UTF-8: %q", doc)
			}
			var m map[string]string
			if err := json.Unmarshal([]byte(doc), &m); err != nil {
				t.Fatalf("%q: %v", doc, err)
			}
			if len(m) != 1 {
				t.Fatalf("%q: %d members", doc, len(m))
			}
			for name, value = range m {
			}
			return name, value
		}
		check := func(in, out string) {
			switch {
			case utf8.ValidString(in):
				if out != in {
					t.Fatalf("%q reads back as %q", in, out)
				}
			case out == in:
				t.Fatalf("%q reads back unmarked", in)
			case !strings.Contains(in, "\ufffd") && unmarked(t, jsonMark, out) != in:
				t.Fatalf("%q reads back as %q, whose bytes are %q", in, out, unmarked(t, jsonMark, out))
			}
		}
		admin, raw := jsonDoc(formatter.NewAdminJSON(false), a, b), jsonDoc(formatter.NewJSON(false), a, b)
		name, value := read(admin)
		check(a, name)
		check(b, value)
		if utf8.ValidString(a) && utf8.ValidString(b) && admin != raw {
			t.Fatalf("the admin form of valid strings is %q, not the S3 form's %q", admin, raw)
		}
		if radosgw := `{"` + formatter.EscapeJSON(a) + `":"` + formatter.EscapeJSON(b) + `"}`; raw != radosgw {
			t.Fatalf("the S3 form is %q, not radosgw's %q", raw, radosgw)
		}
	})
}

// xmlText is the attributes of the one element inside doc's root, that
// element's name and its text. A strict reader must take doc, and find nothing
// else in it.
func xmlText(t *testing.T, doc string) (el xml.StartElement, text string) {
	d := xml.NewDecoder(strings.NewReader(doc))
	depth, elements := 0, 0
	for {
		tok, err := d.Token()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			t.Fatalf("%q: %v", doc, err)
		}
		switch v := tok.(type) {
		case xml.StartElement:
			depth++
			elements++
			el = v.Copy()
		case xml.EndElement:
			depth--
		case xml.CharData:
			if depth != 2 {
				t.Fatalf("%q: text outside the member", doc)
			}
			text += string(v)
		default:
			t.Fatalf("%q: a %T", doc, tok)
		}
	}
	if elements != 2 {
		t.Fatalf("%q: %d elements", doc, elements)
	}
	return el, text
}

// xmlCarries says whether XML 1.0 has a form for every character of s, which
// encoding/xml's reader decides.
func xmlCarries(s string) bool {
	return utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return xml.Unmarshal([]byte("<a>"+xmltext.Escape(string(r))+"</a>"), new(string)) != nil
	})
}

// FuzzAdminXML writes one member from arbitrary bytes in XML and in HTML. A
// strict reader must take each admin document and find one member in it. Two
// strings XML can carry must be written as the S3 form writes them, which is
// radosgw's text, and any other string must give back its bytes once its marks
// are undone, unless it held U+FFFD already.
func FuzzAdminXML(f *testing.F) {
	for _, s := range [][2]string{
		{"", ""},
		{"k", "a\xffb"},
		{"a\x00b", "\x01\x1f"},
		{"\ufffe", "\uffff"},
		{"\ufffd", "\xff"},
		{"\ufffd00", "\x00"},
		{"\xed\xa0\x80", "\xc0\xbc"},
		{"</li><b>", "]]>&#x00;<!--"},
		{"\xe4\xb8<", "\xc3&lt;"},
		{"\t\n\r", "\r\n\x7f\u0085"},
		{"_escaped", " escaped"},
		{"\x00FF", "\xffFF"},
		{"é", "\U0010ffff"},
	} {
		f.Add(s[0], s[1])
	}
	f.Fuzz(func(t *testing.T, a, b string) {
		if len(a) > maxFuzzInput || len(b) > maxFuzzInput {
			return
		}
		check := func(in, out string) {
			switch {
			case xmlCarries(in):
				if out != in {
					t.Fatalf("%q reads back as %q", in, out)
				}
			case out == in:
				t.Fatalf("%q reads back unmarked", in)
			case !strings.Contains(in, "\ufffd") && unmarked(t, xmlMark, out) != in:
				t.Fatalf("%q reads back as %q, whose bytes are %q", in, out, unmarked(t, xmlMark, out))
			}
		}
		for _, dump := range []func(f formatter.Formatter){
			func(f formatter.Formatter) { f.DumpString(a, b) },
			func(f formatter.Formatter) { f.DumpStream(a, b) },
		} {
			doc := func(f formatter.Formatter) string {
				f.OpenObjectSection("s")
				dump(f)
				f.CloseSection()
				return string(f.Bytes())
			}
			admin, raw := doc(formatter.NewAdminXML(false, false)), doc(formatter.NewXML(false, false))
			el, text := xmlText(t, admin)
			check(b, text)
			if len(el.Attr) == 1 {
				if name, err := url.PathUnescape(el.Attr[0].Value); err != nil || name != a {
					t.Fatalf("the name %q reads back as %q: %v", a, name, err)
				}
			} else if el.Name.Local != a && el.Name.Local != strings.ReplaceAll(a, " ", "_") {
				t.Fatalf("the name %q reads back as %q", a, el.Name.Local)
			}
			if xmlCarries(b) && admin != raw {
				t.Fatalf("the admin form of a valid value is %q, not the S3 form's %q", admin, raw)
			}
			if !strings.Contains(raw, ">"+xmltext.Escape(b)+"</") {
				t.Fatalf("the S3 form %q does not hold radosgw's text %q", raw, xmltext.Escape(b))
			}

			admin, raw = doc(formatter.NewAdminHTML(false)), doc(formatter.NewHTML(false))
			_, text = xmlText(t, admin)
			check(a+": "+b, text)
			if radosgw := "<s><li>" + xmltext.Escape(a) + ": " + xmltext.Escape(b) + "</li></s>"; raw != radosgw {
				t.Fatalf("the S3 form is %q, not radosgw's text %q", raw, radosgw)
			} else if xmlCarries(a) && xmlCarries(b) && admin != raw {
				t.Fatalf("the admin form of valid strings is %q, not the S3 form's %q", admin, raw)
			}
		}
	})
}
