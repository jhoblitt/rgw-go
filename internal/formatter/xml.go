package formatter

import (
	"bytes"
	"strconv"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// xmlDeclaration is XMLFormatter::XML_1_DTD
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L377-L378 at v19.2.6).
const xmlDeclaration = `<?xml version="1.0" encoding="UTF-8"?>`

type xmlFormatter struct {
	failure
	pretty, lowercased bool
	// admin says this formatter writes the admin API's documents, whose text
	// drops the bytes XML cannot carry (text, xmlCharData). The S3 responses
	// keep radosgw's bytes, so the website error page's formatter and any
	// other outside the admin handler leaves this false
	// (docs/differences.md, "A member's name is escaped in JSON and an
	// element's is an XML name").
	admin      bool
	buf        bytes.Buffer
	sections   []string
	headerDone bool
	// pendingName and pending are m_pending_string_name and
	// m_pending_string: a dump_stream's value, written with its closing tag
	// by the next call that finishes it.
	pendingName string
	pending     strings.Builder
}

// NewXML is XMLFormatter(pretty, lowercased, underscored=true)
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L377-L654 at v19.2.6);
// radosgw never builds one that keeps spaces in element names
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1796).
func NewXML(pretty, lowercased bool) Formatter {
	return &xmlFormatter{pretty: pretty, lowercased: lowercased}
}

// NewAdminXML is NewXML for a document the admin API serves, whose text drops
// the runes XML cannot carry. Every other caller takes NewXML, which keeps
// radosgw's bytes.
//
// Only internal/admin may call this. Nothing mechanical enforces it, and
// nothing needs to today: internal/admin imports internal/s3, so internal/s3
// cannot import internal/admin, and no other package renders an admin
// document. A package that calls it from outside the admin handler would put
// U+FFFD into a response that is radosgw's byte for byte.
func NewAdminXML(pretty, lowercased bool) Formatter {
	return &xmlFormatter{pretty: pretty, lowercased: lowercased, admin: true}
}

// text is the escaping this formatter gives a string it writes as character
// data: radosgw's xml_stream_escaper, and for an admin document xmlCharData,
// which XML can carry whatever the string holds.
func (x *xmlFormatter) text(s string) string {
	if x.admin {
		return xmlCharData(s)
	}
	return xmltext.Escape(s)
}

// elementName is get_xml_name
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L461-L467,
// https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L646-L654):
// a space becomes '_', and with lowercased every A-Z byte is lowered, as
// tolower does in the C locale.
func (x *xmlFormatter) elementName(name string) string {
	b := []byte(name)
	for i, c := range b {
		switch {
		case c == ' ':
			b[i] = '_'
		case x.lowercased && 'A' <= c && c <= 'Z':
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// tags are the start tag's body and the end tag's name of an element named
// name: get_xml_name's result, which radosgw writes whatever it holds, where
// that result may name an element, and escapedElement where it may not.
func (x *xmlFormatter) tags(name string) (start, end string) {
	return xmlTags(x.elementName(name), name)
}

// streamTags are tags for dump_stream, whose name skips get_xml_name.
func (x *xmlFormatter) streamTags(name string) (start, end string) {
	return xmlTags(name, name)
}

// printSpaces is print_spaces
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L637-L644),
// which first finishes a pending dump_stream.
func (x *xmlFormatter) printSpaces() {
	x.finishPending()
	if x.pretty {
		x.buf.WriteString(strings.Repeat(" ", len(x.sections)))
	}
}

func (x *xmlFormatter) newline() {
	if x.pretty {
		x.buf.WriteByte('\n')
	}
}

// open is open_section_in_ns
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L603-L622);
// arrays and objects are alike.
func (x *xmlFormatter) open(name string) {
	start, _ := x.tags(name)
	x.printSpaces()
	x.buf.WriteString("<" + start + ">")
	x.newline()
	x.sections = append(x.sections, name)
}

func (x *xmlFormatter) OpenObjectSection(name string) { x.open(name) }
func (x *xmlFormatter) OpenArraySection(name string)  { x.open(name) }

// CloseSection is close_section
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L469-L480).
func (x *xmlFormatter) CloseSection() {
	x.finishPending()
	_, end := x.tags(x.sections[len(x.sections)-1])
	x.sections = x.sections[:len(x.sections)-1]
	x.printSpaces()
	x.buf.WriteString("</" + end + ">")
	x.newline()
}

// element is the shape of every XMLFormatter scalar
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L482-L523,
// https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L544-L571).
func (x *xmlFormatter) element(name, text string) {
	start, end := x.tags(name)
	x.printSpaces()
	x.buf.WriteString("<" + start + ">" + text + "</" + end + ">")
	x.newline()
}

func (x *xmlFormatter) DumpString(name, s string) { x.element(name, x.text(s)) }
func (x *xmlFormatter) DumpUnquoted(name, s string) {
	x.element(name, x.text(rgwtext.CString(s)))
}
func (x *xmlFormatter) DumpInt(name string, v int64) { x.element(name, strconv.FormatInt(v, 10)) }
func (x *xmlFormatter) DumpUnsigned(name string, v uint64) {
	x.element(name, strconv.FormatUint(v, 10))
}
func (x *xmlFormatter) DumpBool(name string, v bool) { x.element(name, strconv.FormatBool(v)) }

// DumpStream is dump_stream
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L536-L542):
// the opening tag, its name written as given, now, and the value pending
// until finishPending. radosgw writes an empty name as "<>" and keeps the
// value for the next dump_stream, which an escaped name cannot do.
func (x *xmlFormatter) DumpStream(name, s string) {
	start, end := x.streamTags(name)
	x.printSpaces()
	x.buf.WriteString("<" + start + ">")
	x.pendingName = end
	x.pending.WriteString(s)
}

// finishPending is finish_pending_string
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L624-L635):
// the pending value, escaped, and the closing tag. An empty pendingName is
// the sentinel for nothing pending, which no dump_stream leaves, since the
// end tag of a name that cannot name an element is escapedElement.
func (x *xmlFormatter) finishPending() {
	if x.pendingName == "" {
		return
	}
	x.buf.WriteString(x.text(x.pending.String()) + "</" + x.pendingName + ">")
	x.pendingName = ""
	x.pending.Reset()
	x.newline()
}

// DumpNull is dump_null
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L493-L499).
func (x *xmlFormatter) DumpNull(name string) {
	start, _ := x.tags(name)
	x.printSpaces()
	x.buf.WriteString("<" + start + ` xmlns:xsi="http://www.w3.org/2001/XMLSchema-instance" xsi:nil="true" />`)
	x.newline()
}

func (x *xmlFormatter) SetStatus(int, string) {}

// OutputHeader is output_header
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L414-L422):
// the declaration, once.
func (x *xmlFormatter) OutputHeader() {
	if x.headerDone {
		return
	}
	x.headerDone = true
	x.buf.WriteString(xmlDeclaration)
	x.newline()
}

// OutputFooter is output_footer
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L424-L429):
// every open section closed.
func (x *xmlFormatter) OutputFooter() {
	for len(x.sections) > 0 {
		x.CloseSection()
	}
}

// Bytes finishes a pending dump_stream first, as flush does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L388-L401).
func (x *xmlFormatter) Bytes() []byte {
	x.finishPending()
	return x.buf.Bytes()
}

// Flush is flush(ostream): the output taken from the formatter, the open
// sections and the header flag left alone. HTMLFormatter shares it, as it
// shares the buffer.
func (x *xmlFormatter) Flush() []byte {
	x.finishPending()
	out := bytes.Clone(x.buf.Bytes())
	x.buf.Reset()
	return out
}

// Reset is reset
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L403-L412),
// which also clears the header flag.
func (x *xmlFormatter) Reset() {
	x.buf.Reset()
	x.sections = x.sections[:0]
	x.headerDone = false
	x.pendingName = ""
	x.pending.Reset()
	x.err = nil
}
