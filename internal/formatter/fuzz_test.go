package formatter_test

import (
	"encoding/json"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/formatter"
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

// marked is one mark of an admin JSON text: U+FFFD and a byte past ASCII as two
// upper-case hex digits.
var marked = regexp.MustCompile("\ufffd[89A-F][0-9A-F]")

// unmarked is s with every mark undone.
func unmarked(t *testing.T, s string) string {
	return marked.ReplaceAllStringFunc(s, func(m string) string {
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
			case !strings.Contains(in, "\ufffd") && unmarked(t, out) != in:
				t.Fatalf("%q reads back as %q, whose bytes are %q", in, out, unmarked(t, out))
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
