package formatter

import (
	"fmt"
	"strings"
)

// Formatter is the part of ceph::Formatter (src/common/Formatter.h) that
// radosgw's admin handlers call. String values are escaped, as the C++ escapes
// them, and so is a name, which the C++ writes as it stands: a name that needs
// no escaping keeps radosgw's bytes, and one that does not is never the
// document's structure (docs/differences.md, "A member's name is escaped in
// JSON and an element's is an XML name").
type Formatter interface {
	OpenObjectSection(name string)
	OpenArraySection(name string)
	CloseSection()
	DumpString(name, s string)
	// DumpStream is dump_stream(name) << s, which the C++ uses for times and
	// the index type: a string, except that XMLFormatter writes the element
	// name without get_xml_name
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L536-L542).
	DumpStream(name, s string)
	// DumpUnquoted is dump_format_unquoted(name, "%s", s): bare in JSON, and
	// cut at its first NUL, where vsnprintf's "%s" stops.
	DumpUnquoted(name, s string)
	DumpInt(name string, v int64)
	DumpUnsigned(name string, v uint64)
	// DumpBool is Formatter::dump_bool, dump_format_unquoted of "true" or
	// "false".
	DumpBool(name string, v bool)
	DumpNull(name string)
	// SetStatus, OutputHeader and OutputFooter are the calls radosgw's REST
	// layer makes around a body
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L289-L314,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L571-L577 at v19.2.6).
	// Only HTMLFormatter uses the status.
	SetStatus(code int, name string)
	OutputHeader()
	OutputFooter()
	// Fail records that a value cannot be rendered and Err returns the first
	// such failure; ceph's Formatter has no counterpart.
	Fail(err error)
	Err() error
	// Bytes is what has been written since the last Reset or Flush: what flush
	// writes, without the line break a pretty XMLFormatter adds
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L388-L401).
	Bytes() []byte
	// Flush is Bytes, taken from the formatter and the caller's, with the open
	// sections kept, as flush(ostream) leaves the formatter
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/Formatter.cc#L154-L162 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/common/Formatter.cc#L162-L170 at v20.2.4).
	// It is what rgw_flush_formatter sends between the records of a listing,
	// where rgw_flush_formatter_and_reset ends one
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L316-L324 at v19.2.7
	// and v20.2.4).
	Flush() []byte
	// Reset is reset: the output, the open sections, XMLFormatter's header
	// flag and HTMLFormatter's status are cleared, and so is the failure.
	Reset()
}

// EscapeJSON is json_stream_escaper
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/escape.cc#L254-L286 at v19.2.6):
// '"', '\\', tab and newline take their short escapes; other bytes below
// 0x20 and 0x7f become \u00xx in lower-case hex; every other byte, UTF-8
// included, is copied. XML and HTML text goes through xmltext.Escape,
// xml_stream_escaper.
func EscapeJSON(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := range len(s) {
		switch c := s[i]; {
		case c == '"':
			b.WriteString(`\"`)
		case c == '\\':
			b.WriteString(`\\`)
		case c == '\t':
			b.WriteString(`\t`)
		case c == '\n':
			b.WriteString(`\n`)
		case c < 0x20 || c == 0x7f:
			fmt.Fprintf(&b, `\u%04x`, c)
		default:
			b.WriteByte(c)
		}
	}
	return b.String()
}

// failure is the Fail and Err half every formatter shares.
type failure struct{ err error }

func (f *failure) Fail(err error) {
	if f.err == nil {
		f.err = err
	}
}

func (f *failure) Err() error { return f.err }
