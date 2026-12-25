package formatter

import (
	"strings"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// escapedElement is the element the XML and HTML formatters write in place of
// a name no element may be named, with the name's own bytes percent-encoded in
// its "name" attribute. radosgw writes such a name as the element's name,
// where the bytes of a computed name become the document's structure
// (docs/differences.md, "A member's name is escaped in JSON and an element's
// is an XML name").
const escapedElement = "_escaped"

// xmlTags is the start tag's body and the end tag's name for the element
// radosgw names e, whose name's bytes are name's: e itself where e may name an
// element, else escapedElement carrying name. Percent-encoding, and not
// xmltext.Escape, carries the name, because a byte below 0x20 has no text
// form: the escaper writes a character reference such as &#x00;, which XML
// forbids, so a document holding one would not parse.
//
// A name whose own transform is escapedElement takes the escaped form too,
// although it is an XML name: without that, the keys "_escaped", " escaped",
// whose space the transform maps to '_', and, under the formatter that
// lowercases, every case variant would all be written as the bare element
// <_escaped>, where an escaped name always carries its attribute, and names
// that differ would share an element.
func xmlTags(e, name string) (start, end string) {
	if e != escapedElement && isXMLName(e) {
		return e, e
	}
	return escapedElement + ` name="` + percentEncode(name) + `"`, escapedElement
}

const hexDigits = "0123456789ABCDEF"

// adminJSONText is EscapeJSON over text a JSON document can carry: each byte
// that is not part of valid UTF-8, which JSON text must be (RFC 8259, section
// 8.1) and json_stream_escaper copies, is marked (markBytes). Everything else
// keeps radosgw's bytes (docs/differences.md, "An admin JSON document is
// always UTF-8").
func adminJSONText(s string) string {
	if utf8.ValidString(s) {
		return EscapeJSON(s)
	}
	return EscapeJSON(markBytes(s, func(rune) bool { return true }))
}

// markBytes is s with each byte that is not part of valid UTF-8, and each byte
// of a rune carries refuses, written as U+FFFD and the byte's two upper-case
// hex digits, so "a\xffb" is written "a", U+FFFD, "FFb". Undoing the marks
// gives s back, so two strings are written alike only where one of them holds
// U+FFFD already.
//
// The mark is not percent-encoding, which the admin API's arguments decode,
// some of them twice: a text sent back would name another string's user or
// bucket. U+FFFD decodes to itself, so the text names nothing but a string
// that holds U+FFFD and those digits.
func markBytes(s string, carries func(rune) bool) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		r, n := utf8.DecodeRuneInString(s[i:])
		if (r != utf8.RuneError || n > 1) && carries(r) {
			b.WriteString(s[i : i+n])
		} else {
			for _, c := range []byte(s[i : i+n]) {
				b.WriteRune(utf8.RuneError)
				b.WriteByte(hexDigits[c>>4])
				b.WriteByte(hexDigits[c&0x0f])
			}
		}
		i += n
	}
	return b.String()
}

// xmlCharData is text an XML 1.0 document can carry: xmltext.Escape, with each
// byte that is not part of valid UTF-8, and each byte of a rune outside the
// Char production, marked (markBytes). The rule is the production and nothing
// else, so a character of this kind needs no case of its own: a C0 control
// other than tab, line feed and carriage return, for which xml_stream_escaper
// writes a character reference such as &#x00;, and U+FFFE and U+FFFF, which it
// copies, are all outside Char. radosgw writes each of them, so a tag whose
// value holds one makes its admin document ill-formed where rgw-go's parses
// (docs/differences.md, "A member's name is escaped in JSON and an element's
// is an XML name").
func xmlCharData(s string) string {
	if !needsMark(s) {
		return xmltext.Escape(s)
	}
	return xmltext.Escape(markBytes(s, isXMLChar))
}

// needsMark says whether s holds anything xmlCharData marks, so that text
// holding nothing is escaped without a copy: a rune outside Char, or a byte
// that is not part of valid UTF-8, which a range decode cannot tell from a
// U+FFFD the string holds already.
func needsMark(s string) bool {
	return !utf8.ValidString(s) || strings.ContainsFunc(s, func(r rune) bool { return !isXMLChar(r) })
}

// isXMLChar is XML 1.0's Char production
// (https://www.w3.org/TR/2006/REC-xml-20060816/#NT-Char):
// #x9 | #xA | #xD | [#x20-#xD7FF] | [#xE000-#xFFFD] | [#x10000-#x10FFFF].
// A rune a Go range decode yields is never a surrogate and never above
// #x10FFFF, which the production excludes too.
func isXMLChar(r rune) bool {
	return r == 0x9 || r == 0xA || r == 0xD ||
		(0x20 <= r && r <= 0xD7FF) ||
		(0xE000 <= r && r <= 0xFFFD) ||
		(0x10000 <= r && r <= 0x10FFFF)
}

// percentEncode is RFC 3986 percent-encoding over every byte outside the
// unreserved set, so that distinct names stay distinct and every byte, a NUL
// and an invalid UTF-8 byte included, has a form an attribute value carries
// without escaping.
func percentEncode(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		if c := s[i]; isUnreserved(c) {
			b.WriteByte(c)
		} else {
			b.WriteByte('%')
			b.WriteByte(hexDigits[c>>4])
			b.WriteByte(hexDigits[c&0x0f])
		}
	}
	return b.String()
}

// isUnreserved is RFC 3986's unreserved set, ALPHA / DIGIT / "-" / "." / "_" /
// "~".
func isUnreserved(c byte) bool {
	return ('A' <= c && c <= 'Z') || ('a' <= c && c <= 'z') || ('0' <= c && c <= '9') ||
		c == '-' || c == '.' || c == '_' || c == '~'
}
