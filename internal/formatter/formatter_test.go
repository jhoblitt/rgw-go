package formatter_test

import (
	"encoding/json"
	"encoding/xml"
	"errors"
	"io"
	"strconv"
	"strings"
	"unicode/utf8"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/formatter"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// xmlParses reads doc to its end, so a spec can assert that a document every
// reader must accept is well-formed.
func xmlParses(doc string) error {
	d := xml.NewDecoder(strings.NewReader(doc))
	for {
		if _, err := d.Token(); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// The byte strings below follow ceph's Formatter.cc (v19.2.6 and v20.2.4
// write the same bytes): JSONFormatter's print_comma, print_name and
// close_section
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L172-L281),
// XMLFormatter
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L377-L654)
// and HTMLFormatter
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/HTMLFormatter.cc#L34-L168).
var _ = Describe("formatter", func() {
	// sample makes the calls dump_user_info's opening makes: an object at the
	// top, scalars of every kind, an array of objects, an empty array and a
	// time through dump_stream.
	sample := func(f formatter.Formatter) {
		f.OpenObjectSection("user_info")
		f.DumpString("tenant", "")
		f.DumpString("user_id", `a"b<c>`)
		f.DumpInt("suspended", -1)
		f.DumpUnsigned("size", 18446744073709551615)
		f.OpenArraySection("keys")
		f.OpenObjectSection("key")
		f.DumpString("access_key", "AK")
		f.DumpBool("active", true)
		f.CloseSection()
		f.CloseSection()
		f.OpenArraySection("caps")
		f.CloseSection()
		f.DumpStream("create_date", "2026-09-29T00:00:00.000000Z")
		f.CloseSection()
	}
	It("writes JSONFormatter's compact form: no name at the top level or inside an array", func() {
		f := formatter.NewJSON(false)
		sample(f)
		Expect(string(f.Bytes())).To(Equal(`{"tenant":"","user_id":"a\"b<c>","suspended":-1,"size":18446744073709551615,"keys":[{"access_key":"AK","active":true}],"caps":[],"create_date":"2026-09-29T00:00:00.000000Z"}`))
	})
	It("writes JSONFormatter's pretty form, the form ceph-dencoder prints", func() {
		f := formatter.NewJSON(true)
		sample(f)
		Expect(string(f.Bytes())).To(Equal("{\n" +
			"    \"tenant\": \"\",\n" +
			"    \"user_id\": \"a\\\"b<c>\",\n" +
			"    \"suspended\": -1,\n" +
			"    \"size\": 18446744073709551615,\n" +
			"    \"keys\": [\n" +
			"        {\n" +
			"            \"access_key\": \"AK\",\n" +
			"            \"active\": true\n" +
			"        }\n" +
			"    ],\n" +
			"    \"caps\": [],\n" +
			"    \"create_date\": \"2026-09-29T00:00:00.000000Z\"\n" +
			"}\n"))
	})
	It("writes XMLFormatter's elements, array entries keeping their names", func() {
		f := formatter.NewXML(false, false)
		sample(f)
		Expect(string(f.Bytes())).To(Equal(`<user_info><tenant></tenant><user_id>a&quot;b&lt;c&gt;</user_id><suspended>-1</suspended><size>18446744073709551615</size><keys><key><access_key>AK</access_key><active>true</active></key></keys><caps></caps><create_date>2026-09-29T00:00:00.000000Z</create_date></user_info>`))
	})
	It("indents a pretty XMLFormatter by one space per open section", func() {
		f := formatter.NewXML(true, false)
		f.OpenObjectSection("a")
		f.DumpString("b", "c")
		f.CloseSection()
		Expect(string(f.Bytes())).To(Equal("<a>\n <b>c</b>\n</a>\n"))
	})
	It("writes HTMLFormatter's scalars as list items inside XML sections", func() {
		f := formatter.NewHTML(false)
		sample(f)
		Expect(string(f.Bytes())).To(Equal(`<user_info><li>tenant: </li><li>user_id: a&quot;b&lt;c&gt;</li><li>suspended: -1</li><li>size: 18446744073709551615</li><keys><key><li>access_key: AK</li><li>active: true</li></key></keys><caps></caps><li>create_date: 2026-09-29T00:00:00.000000Z</li></user_info>`))
	})
	It("writes HTMLFormatter's status page and closes it with output_footer", func() {
		f := formatter.NewHTML(false)
		f.SetStatus(403, "Forbidden")
		f.OutputHeader()
		f.DumpString("Code", "AccessDenied")
		f.OutputFooter()
		Expect(string(f.Bytes())).To(Equal(`<html><head><title>403 Forbidden</title></head><body><h1>403 Forbidden</h1><ul><li>Code: AccessDenied</li></ul></body></html>`))
	})
	It("keeps HTMLFormatter's status name when set_status is given none", func() {
		f := formatter.NewHTML(false)
		f.SetStatus(500, "Internal Server Error")
		f.SetStatus(503, "")
		f.OutputHeader()
		f.OutputFooter()
		Expect(string(f.Bytes())).To(Equal(`<html><head><title>503 Internal Server Error</title></head><body><h1>503 Internal Server Error</h1><ul></ul></body></html>`))
	})
	It("writes the XML declaration once until a reset", func() {
		f := formatter.NewXML(false, false)
		f.OutputHeader()
		f.OutputHeader()
		Expect(string(f.Bytes())).To(Equal(`<?xml version="1.0" encoding="UTF-8"?>`))
		f.Reset()
		f.OutputHeader()
		Expect(string(f.Bytes())).To(Equal(`<?xml version="1.0" encoding="UTF-8"?>`))
		Expect(string(formatter.NewJSON(false).Bytes())).To(BeEmpty(), "JSONFormatter has no header")
	})
	It("escapes a member's name in JSON, where print_name writes it as it stands", func() {
		j := formatter.NewJSON(false)
		j.OpenObjectSection("tagset")
		j.DumpString(`k"1`, "v")
		j.DumpString("k\\2\x00", "v")
		j.CloseSection()
		Expect(string(j.Bytes())).To(Equal(`{"k\"1":"v","k\\2\u0000":"v"}`))
	})
	It("underscores an XML element name and honors lowercased, and skips both for dump_stream", func() {
		x := formatter.NewXML(false, true)
		x.DumpString("Tag Name", "v")
		x.DumpStream("TagName", "v")
		Expect(string(x.Bytes())).To(Equal(`<tag_name>v</tag_name><TagName>v</TagName>`), "dump_stream skips get_xml_name")
	})
	It("keeps an element name that is an XML name, a UTF-8 letter included", func() {
		x := formatter.NewXML(false, false)
		x.DumpString("aé-b.c_d1", "v")
		Expect(string(x.Bytes())).To(Equal(`<aé-b.c_d1>v</aé-b.c_d1>`))
	})
	// The entries below are computed from XML 1.0's fourth edition, Appendix B
	// (https://www.w3.org/TR/2006/REC-xml-20060816/#CharClasses), one pair at
	// each production's boundary, and every rendering was checked against
	// expat with namespace processing on.
	DescribeTable("names an element only with a fourth-edition NCName",
		func(name, want string) {
			x := formatter.NewXML(false, false)
			x.DumpString(name, "v")
			Expect(string(x.Bytes())).To(Equal(want), "name %q", name)
		},
		Entry("BaseChar's first ASCII range", "A", `<A>v</A>`),
		Entry("the byte below it", "@", `<_escaped name="%40">v</_escaped>`),
		Entry("its last", "Z", `<Z>v</Z>`),
		Entry("the byte above it", "[", `<_escaped name="%5B">v</_escaped>`),
		Entry("a Latin-1 BaseChar", "é", `<é>v</é>`),
		Entry("a Latin-1 rune that is no letter", "¿", `<_escaped name="%C2%BF">v</_escaped>`),
		Entry("Ā, a fourth-edition BaseChar", "Ā", `<Ā>v</Ā>`),
		Entry("ș, a fifth-edition letter the fourth omits", "ș", `<_escaped name="%C8%99">v</_escaped>`),
		Entry("ț, likewise", "ț", `<_escaped name="%C8%9B">v</_escaped>`),
		Entry("U+0241, likewise", "Ɂ", `<_escaped name="%C9%81">v</_escaped>`),
		Entry("the replacement character", "�", `<_escaped name="%EF%BF%BD">v</_escaped>`),
		Entry("Ideographic's first", "一", `<一>v</一>`),
		Entry("the rune below it", "䷿", `<_escaped name="%E4%B7%BF">v</_escaped>`),
		Entry("an underscore", "_", `<_>v</_>`),
		Entry("a colon, which Name admits and NCName does not", ":", `<_escaped name="%3A">v</_escaped>`),
		Entry("a digit, which may not start a name", "0", `<_escaped name="0">v</_escaped>`),
		Entry("a hyphen, which may not either", "-", `<_escaped name="-">v</_escaped>`),
		Entry("a full stop, which may not either", ".", `<_escaped name=".">v</_escaped>`),
		Entry("a tilde, which is no NameChar at all", "~", `<_escaped name="~">v</_escaped>`),
		Entry("a word of letters", "Département", `<Département>v</Département>`),
		Entry("a digit after a letter", "a0", `<a0>v</a0>`),
		Entry("a hyphen after a letter", "a-", `<a->v</a->`),
		Entry("a full stop after a letter", "a.", `<a.>v</a.>`),
		Entry("a colon after a letter", "a:", `<_escaped name="a%3A">v</_escaped>`),
		Entry("CombiningChar's first", "à", "<à>v</à>"),
		Entry("the rune below it", "a˿", `<_escaped name="a%CB%BF">v</_escaped>`),
		Entry("Extender's middle dot", "a·", `<a·>v</a·>`),
		Entry("Extender's iteration mark", "a々", "<a々>v</a々>"),
		Entry("Digit's Arabic-Indic zero", "a٠", "<a٠>v</a٠>"),
		Entry("the rune below it", "aٟ", `<_escaped name="a%D9%9F">v</_escaped>`),
		Entry("Extender's tatweel", "aـ", "<aـ>v</aـ>"),
	)
	DescribeTable("escapes every name whose element would be the fallback's own",
		func(lowercased bool, want string) {
			x := formatter.NewXML(false, lowercased)
			x.OpenObjectSection("tagset")
			x.DumpString("_escaped", "1")
			x.DumpString(" escaped", "2")
			x.DumpString("_ESCAPED", "3")
			x.CloseSection()
			Expect(string(x.Bytes())).To(Equal(want))
		},
		Entry("as the formatter the admin API usually selects", false,
			`<tagset><_escaped name="_escaped">1</_escaped><_escaped name="%20escaped">2</_escaped><_ESCAPED>3</_ESCAPED></tagset>`),
		Entry("as the lowercasing one a bulk-delete query selects", true,
			`<tagset><_escaped name="_escaped">1</_escaped><_escaped name="%20escaped">2</_escaped><_escaped name="_ESCAPED">3</_escaped></tagset>`),
	)
	DescribeTable("writes a name no element may be named as an escaped element",
		func(name, want string) {
			x := formatter.NewXML(false, false)
			x.DumpString(name, "v")
			Expect(string(x.Bytes())).To(Equal(want), "name %q", name)
		},
		Entry("markup", `a><b`, `<_escaped name="a%3E%3Cb">v</_escaped>`),
		Entry("a quote", `a"b`, `<_escaped name="a%22b">v</_escaped>`),
		Entry("a backslash", `a\b`, `<_escaped name="a%5Cb">v</_escaped>`),
		Entry("a control byte", "a\x01b", `<_escaped name="a%01b">v</_escaped>`),
		Entry("a NUL", "a\x00b", `<_escaped name="a%00b">v</_escaped>`),
		Entry("a space", "a b", `<a_b>v</a_b>`),
		Entry("an empty name", "", `<_escaped name="">v</_escaped>`),
		Entry("a leading digit", "1a", `<_escaped name="1a">v</_escaped>`),
		Entry("a byte that is not valid UTF-8", "a\xffb", `<_escaped name="a%FFb">v</_escaped>`),
	)
	It("writes a section, a dump_null and a dump_stream of such a name under the same element", func() {
		x := formatter.NewXML(false, false)
		x.OpenObjectSection("a<b")
		x.DumpNull("c&d")
		x.DumpStream("Tag Name", "v")
		x.CloseSection()
		Expect(string(x.Bytes())).To(Equal(`<_escaped name="a%3Cb">` +
			`<_escaped name="c%26d" xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:nil="true" />` +
			`<_escaped name="Tag%20Name">v</_escaped></_escaped>`))
	})
	It("escapes an HTML list item's name, which radosgw writes as it stands", func() {
		h := formatter.NewHTML(false)
		h.DumpString("a<b", "v")
		h.DumpStream("c&d", "v")
		Expect(string(h.Bytes())).To(Equal(`<li>a&lt;b: v</li><li>c&amp;d: v</li>`))
	})
	DescribeTable("keeps two names that differ distinct",
		func(newFormatter func() formatter.Formatter, want string) {
			f := newFormatter()
			f.OpenObjectSection("tagset")
			f.DumpString(`a"b`, "1")
			f.DumpString(`a\"b`, "2")
			f.CloseSection()
			Expect(string(f.Bytes())).To(Equal(want))
		},
		Entry("JSON", func() formatter.Formatter { return formatter.NewJSON(false) },
			`{"a\"b":"1","a\\\"b":"2"}`),
		Entry("XML", func() formatter.Formatter { return formatter.NewXML(false, false) },
			`<tagset><_escaped name="a%22b">1</_escaped><_escaped name="a%5C%22b">2</_escaped></tagset>`),
		Entry("HTML", func() formatter.Formatter { return formatter.NewHTML(false) },
			`<tagset><li>a&quot;b: 1</li><li>a\&quot;b: 2</li></tagset>`),
	)
	It("writes a top-level scalar without a name and dump_null in each form", func() {
		j := formatter.NewJSON(false)
		j.DumpString("ignored", "v")
		Expect(string(j.Bytes())).To(Equal(`"v"`))
		j.Reset()
		j.OpenObjectSection("o")
		j.DumpNull("n")
		j.DumpUnquoted("u", "1.5")
		j.CloseSection()
		Expect(string(j.Bytes())).To(Equal(`{"n":null,"u":1.5}`))
		x := formatter.NewXML(false, false)
		x.DumpNull("n")
		Expect(string(x.Bytes())).To(Equal(`<n xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:nil="true" />`))
		h := formatter.NewHTML(false)
		h.DumpNull("n")
		Expect(string(h.Bytes())).To(Equal(`<n xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:nil="true" />`), "HTMLFormatter keeps XMLFormatter's dump_null")
	})
	It("closes a dump_stream of an empty name, which radosgw leaves open for the next", func() {
		x := formatter.NewXML(false, false)
		x.DumpStream("", "a")
		x.DumpString("k", "v")
		x.DumpStream("t", "b")
		Expect(string(x.Bytes())).To(Equal(`<_escaped name="">a</_escaped><k>v</k><t>b</t>`),
			`radosgw writes "<>", leaves m_pending_string_name empty and carries "a" into the next element`)
	})
	It("cuts an unquoted value at its first NUL, where vsnprintf's %s stops", func() {
		j := formatter.NewJSON(false)
		j.OpenObjectSection("o")
		j.DumpUnquoted("u", "1\x002")
		j.CloseSection()
		Expect(string(j.Bytes())).To(Equal(`{"u":1}`))
		x := formatter.NewXML(false, false)
		x.DumpUnquoted("u", "1\x002")
		Expect(string(x.Bytes())).To(Equal(`<u>1</u>`))
		h := formatter.NewHTML(false)
		h.DumpUnquoted("u", "1\x002")
		Expect(string(h.Bytes())).To(Equal(`<li>u: 1</li>`))
	})
	It("closes every open section in output_footer", func() {
		f := formatter.NewXML(false, false)
		f.OpenObjectSection("a")
		f.OpenArraySection("b")
		f.OutputFooter()
		Expect(string(f.Bytes())).To(Equal(`<a><b></b></a>`))
	})
	It("keeps the first failure until a reset", func() {
		for _, f := range []formatter.Formatter{formatter.NewJSON(false), formatter.NewXML(false, false), formatter.NewHTML(false)} {
			f.Fail(errors.New("first"))
			f.Fail(errors.New("second"))
			Expect(f.Err()).To(MatchError("first"))
			f.Reset()
			Expect(f.Err()).NotTo(HaveOccurred())
		}
	})
	DescribeTable("escapes JSON as json_stream_escaper does",
		func(in, want string) {
			Expect(formatter.EscapeJSON(in)).To(Equal(want))
		},
		Entry("quotes", `"'`, `\"'`),
		Entry("markup", "<&>", "<&>"),
		Entry("backslash", `\`, `\\`),
		Entry("tab and newline", "\t\n", `\t\n`),
		Entry("other control bytes", "\r\x01\x7f", `\u000d\u0001\u007f`),
		Entry("UTF-8 is copied", "é", "é"),
	)
	It("writes XML and HTML text through xml_stream_escaper", func() {
		x := formatter.NewAdminXML(false, false)
		x.DumpString("k", "\"'<&>\t\r\x01\x7f\xff")
		Expect(string(x.Bytes())).To(Equal("<k>&quot;&apos;&lt;&amp;&gt;\t&#x0d;\ufffd01&#x7f;\ufffdFF</k>"),
			"radosgw writes &#x01; and the raw 0xff, which XML forbids")
		h := formatter.NewAdminHTML(false)
		h.DumpString("k", "a<b")
		Expect(string(h.Bytes())).To(Equal("<li>k: a&lt;b</li>"))
	})
	It("marks in an admin value every byte XML cannot carry, which radosgw writes", func() {
		x := formatter.NewAdminXML(false, false)
		x.OpenObjectSection("tagset")
		x.DumpString("k", "a\x00b")
		x.DumpString("m", "c\xffd")
		x.DumpStream("t", "e\x1ff")
		// A value whose first byte is not ASCII: the test for a rune XML
		// cannot carry must not stop at it.
		x.DumpString("u", "\u00e9\x00f")
		x.DumpStream("w", "\u4e00\x1dg")
		// U+FFFE and U+FFFF are valid UTF-8 and hold no byte below 0x20, and
		// Char excludes both: a rule written over bytes keeps them and the
		// document does not parse.
		x.DumpString("y", "a\ufffeb")
		x.DumpString("z", "a\uffffb")
		x.CloseSection()
		doc := string(x.Bytes())
		Expect(doc).To(Equal("<tagset><k>a\ufffd00b</k><m>c\ufffdFFd</m><t>e\ufffd1Ff</t>" +
			"<u>\u00e9\ufffd00f</u><w>\u4e00\ufffd1Dg</w>" +
			"<y>a\ufffdEF\ufffdBF\ufffdBEb</y><z>a\ufffdEF\ufffdBF\ufffdBFb</z></tagset>"))
		Expect(xmlParses(doc)).To(Succeed(), doc)
		h := formatter.NewAdminHTML(false)
		h.DumpString("a\x00b", "c\xffd")
		Expect(string(h.Bytes())).To(Equal("<li>a\ufffd00b: c\ufffdFFd</li>"), "the name is text here too")
	})
	DescribeTable("marks in admin XML and HTML text the bytes XML cannot carry and changes no other",
		func(in, want string) {
			for _, dump := range []func(f formatter.Formatter, name string){
				func(f formatter.Formatter, name string) { f.DumpString(name, in) },
				func(f formatter.Formatter, name string) { f.DumpStream(name, in) },
			} {
				x := formatter.NewAdminXML(false, false)
				dump(x, "k")
				Expect(string(x.Bytes())).To(Equal("<k>" + want + "</k>"))
				Expect(xmlParses(string(x.Bytes()))).To(Succeed())
				h := formatter.NewAdminHTML(false)
				dump(h, in)
				Expect(string(h.Bytes())).To(Equal("<li>"+want+": "+want+"</li>"), "the name is text here too")
				Expect(xmlParses(string(h.Bytes()))).To(Succeed())

				// The S3 forms are radosgw's, whatever the string holds.
				x = formatter.NewXML(false, false)
				dump(x, "k")
				Expect(string(x.Bytes())).To(Equal("<k>" + xmltext.Escape(in) + "</k>"))
				h = formatter.NewHTML(false)
				dump(h, in)
				Expect(string(h.Bytes())).To(Equal("<li>" + xmltext.Escape(in) + ": " + xmltext.Escape(in) + "</li>"))
			}
		},
		Entry("a lone byte", "a\xffb", "a\ufffdFFb"),
		Entry("a surrogate", "\xed\xa0\x80", "\ufffdED\ufffdA0\ufffd80"),
		Entry("an overlong encoding", "\xc0\xaf", "\ufffdC0\ufffdAF"),
		Entry("an overlong encoding of markup", "\xc0\xbc", "\ufffdC0\ufffdBC"),
		Entry("a truncated final rune after a whole one", "é\xc3", "é\ufffdC3"),
		Entry("a truncated rune before markup", "\xe4\xb8<b>", "\ufffdE4\ufffdB8&lt;b&gt;"),
		Entry("a rune past U+10FFFF", "\xf4\x90\x80\x80", "\ufffdF4\ufffd90\ufffd80\ufffd80"),
		Entry("the rest of such a value", "a /%\"\x00\xff\ufffd%", "a /%&quot;\ufffd00\ufffdFF\ufffd%"),
		Entry("a NUL", "a\x00b", "a\ufffd00b"),
		Entry("the last control character", "a\x1fb", "a\ufffd1Fb"),
		Entry("U+FFFE", "a\ufffeb", "a\ufffdEF\ufffdBF\ufffdBEb"),
		Entry("U+FFFF", "a\uffffb", "a\ufffdEF\ufffdBF\ufffdBFb"),
		Entry("a noncharacter XML carries", "\ufdd0\U0001ffff", "\ufdd0\U0001ffff"),
		Entry("the characters below a space XML carries", "\t\n\r", "\t\n&#x0d;"),
		Entry("a DEL and a C1 control, which XML carries", "\x7f\u0080", "&#x7f;\u0080"),
		Entry("a character reference", "&#x00;", "&amp;#x00;"),
		Entry("a percent-encoding", "caf%E9", "caf%E9"),
		Entry("the text of a mark", "a\ufffdFFb", "a\ufffdFFb"),
		Entry("two bytes of UTF-8", "é", "é"),
		Entry("four", "\U0010ffff", "\U0010ffff"),
		Entry("a U+FFFD the value held", "\ufffd", "\ufffd"),
		Entry("nothing", "", ""),
	)
	It("marks an unquoted admin value too, up to its first NUL", func() {
		x := formatter.NewAdminXML(false, false)
		x.DumpUnquoted("k", "a\xff\x01b\x00c")
		Expect(string(x.Bytes())).To(Equal("<k>a\ufffdFF\ufffd01b</k>"))
		h := formatter.NewAdminHTML(false)
		h.DumpUnquoted("k", "a\xff\x01b\x00c")
		Expect(string(h.Bytes())).To(Equal("<li>k: a\ufffdFF\ufffd01b</li>"))
	})
	It("keeps every byte of an S3 value, as radosgw's own formatter does", func() {
		// The S3 responses are radosgw's byte for byte, an ill-formed
		// document included: only an admin formatter marks (NewAdminXML).
		x := formatter.NewXML(false, false)
		x.DumpString("k", "a\x00b")
		x.DumpString("m", "c\xffd")
		Expect(string(x.Bytes())).To(Equal("<k>a&#x00;b</k><m>c\xffd</m>"))
		h := formatter.NewHTML(false)
		h.DumpString("a\x00b", "c\xffd")
		Expect(string(h.Bytes())).To(Equal("<li>a&#x00;b: c\xffd</li>"))
	})
	It("keeps a value's tab, line feed and carriage return, which XML carries", func() {
		x := formatter.NewAdminXML(false, false)
		x.DumpString("k", "a\tb\nc\rd")
		Expect(string(x.Bytes())).To(Equal("<k>a\tb\nc&#x0d;d</k>"))
	})
	It("keeps every rune Char admits, at each of its bounds", func() {
		x := formatter.NewAdminXML(false, false)
		x.OpenObjectSection("s")
		// The ends of Char's ranges, and the replacement character itself,
		// which a value may hold already.
		for i, v := range []string{"\u0020", "\ud7ff", "\ue000", "\ufffd", "\U00010000", "\U0010ffff"} {
			x.DumpInt(string(rune('a'+i)), 0)
			x.DumpString(string(rune('A'+i)), v)
		}
		x.CloseSection()
		doc := string(x.Bytes())
		Expect(doc).To(ContainSubstring("<A> </A>"))
		Expect(doc).To(ContainSubstring("<B>\ud7ff</B>"))
		Expect(doc).To(ContainSubstring("<C>\ue000</C>"))
		Expect(doc).To(ContainSubstring("<D>\ufffd</D>"), "a U+FFFD the value held")
		Expect(doc).To(ContainSubstring("<E>\U00010000</E>"))
		Expect(doc).To(ContainSubstring("<F>\U0010ffff</F>"))
		Expect(xmlParses(doc)).To(Succeed(), doc)
	})
	It("marks each byte of an admin JSON member's name that is not UTF-8, where radosgw copies it", func() {
		j := formatter.NewAdminJSON(false)
		j.OpenObjectSection("tagset")
		for i, name := range []string{"k\xc0\xaf", "k\xed\xa0\x80", "k\xfe", "k\xff", "k\x7f"} {
			j.DumpString(name, strconv.Itoa(i))
		}
		j.CloseSection()
		doc := string(j.Bytes())
		Expect(doc).To(Equal("{\"k\ufffdC0\ufffdAF\":\"0\",\"k\ufffdED\ufffdA0\ufffd80\":\"1\",\"k\ufffdFE\":\"2\",\"k\ufffdFF\":\"3\",\"k\\u007f\":\"4\"}"))
		Expect(utf8.ValidString(doc)).To(BeTrue(), "radosgw's document carries the bytes raw")
		var m map[string]string
		Expect(json.Unmarshal([]byte(doc), &m)).To(Succeed())
		Expect(m).To(HaveLen(5), "five keys, five members: %v", m)
	})
	DescribeTable("marks in an admin JSON value the bytes that are not UTF-8 and changes no other",
		func(in, want string) {
			for _, dump := range []func(f formatter.Formatter){
				func(f formatter.Formatter) { f.DumpString("k", in) },
				func(f formatter.Formatter) { f.DumpStream("k", in) },
			} {
				j := formatter.NewAdminJSON(false)
				j.OpenObjectSection("s")
				dump(j)
				j.CloseSection()
				Expect(string(j.Bytes())).To(Equal(`{"k":"` + want + `"}`))
			}
		},
		Entry("a lone byte", "a\xffb", "a\ufffdFFb"),
		Entry("a surrogate", "\xed\xa0\x80", "\ufffdED\ufffdA0\ufffd80"),
		Entry("an overlong encoding", "\xc0\xaf", "\ufffdC0\ufffdAF"),
		Entry("a truncated final rune after a whole one", "é\xc3", "é\ufffdC3"),
		Entry("a rune past U+10FFFF", "\xf4\x90\x80\x80", "\ufffdF4\ufffd90\ufffd80\ufffd80"),
		Entry("the rest of such a value", "a /%\"\x00\xff\ufffd%", "a /%\\\"\\u0000\ufffdFF\ufffd%"),
		Entry("a percent-encoding", "caf%E9", "caf%E9"),
		Entry("the text of a mark", "a\ufffdFFb", "a\ufffdFFb"),
		Entry("a percent sign", "100%", "100%"),
		Entry("two bytes of UTF-8", "é", "é"),
		Entry("four", "\U0010ffff", "\U0010ffff"),
		Entry("a noncharacter", "\ufffe\uffff", "\ufffe\uffff"),
		Entry("a U+FFFD the value held", "\ufffd", "\ufffd"),
		Entry("a NUL, which JSON escapes", "a\x00b", `a\u0000b`),
		Entry("nothing", "", ""),
	)
	It("keeps every byte of an S3 document's names and values, as radosgw's own formatter does", func() {
		// The S3 responses are radosgw's byte for byte, one that is not UTF-8
		// included: only an admin formatter encodes (NewAdminJSON).
		j := formatter.NewJSON(false)
		j.OpenObjectSection("s")
		j.DumpString("a\xffb", "c\xffd")
		j.DumpStream("a%FFb", "c%FFd")
		j.DumpUnquoted("u", "\xff")
		j.CloseSection()
		Expect(string(j.Bytes())).To(Equal("{\"a\xffb\":\"c\xffd\",\"a%FFb\":\"c%FFd\",\"u\":\xff}"))
	})
	DescribeTable("writes an admin value radosgw leaves bare as a string where it is not JSON",
		func(in, want string) {
			j := formatter.NewAdminJSON(false)
			j.OpenObjectSection("s")
			j.DumpUnquoted("k", in)
			j.CloseSection()
			Expect(string(j.Bytes())).To(Equal(`{"k":` + want + `}`))
		},
		Entry("a number", "1.50", "1.50"),
		Entry("a literal", "true", "true"),
		Entry("text cut at its NUL", "7\x00x", "7"),
		Entry("a number JSON has no form for", "inf", `"inf"`),
		Entry("the largest number a float64 rounds to", "1.7976931348623158e308", "1.7976931348623158e308"),
		Entry("a number past it, which Go refuses", "1e999", `"1e999"`),
		Entry("one below zero", "-1e999", `"-1e999"`),
		Entry("the longest whole number that fits", strings.Repeat("9", 308), strings.Repeat("9", 308)),
		Entry("more digits than Python reads", strings.Repeat("9", 5000), `"`+strings.Repeat("9", 5000)+`"`),
		Entry("a number too small for a float64, which reads as 0", "1e-999", "1e-999"),
		Entry("nothing", "", `""`),
		Entry("bytes that are not UTF-8", "\xff", "\"\ufffdFF\""),
		Entry("such bytes within quotes", "\"\xff\"", "\"\\\"\ufffdFF\\\"\""),
		Entry("structure", `1,"x":2`, `"1,\"x\":2"`),
	)
})
