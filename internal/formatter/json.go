package formatter

import (
	"bytes"
	"encoding/json"
	"strconv"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// jsonSection is json_formatter_stack_entry_d.
type jsonSection struct {
	size    int
	isArray bool
}

type jsonFormatter struct {
	failure
	pretty bool
	// admin says this formatter writes the admin API's documents, whose names
	// and values are always UTF-8 (text, adminJSONText). The S3 responses keep
	// radosgw's bytes, so any other formatter leaves this false
	// (docs/differences.md, "An admin JSON document is always UTF-8").
	admin bool
	buf   bytes.Buffer
	stack []jsonSection
}

// NewJSON is JSONFormatter(pretty)
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L153-L375 at v19.2.6).
func NewJSON(pretty bool) Formatter { return &jsonFormatter{pretty: pretty} }

// NewAdminJSON is NewJSON for a document the admin API serves, which parses
// whatever bytes its names and values hold. Only internal/admin may call it,
// for the reason NewAdminXML gives.
func NewAdminJSON(pretty bool) Formatter { return &jsonFormatter{pretty: pretty, admin: true} }

// text is what this formatter writes between the quotes of a name or a
// string: radosgw's json_stream_escaper, and for an admin document
// adminJSONText.
func (j *jsonFormatter) text(s string) string {
	if j.admin {
		return adminJSONText(s)
	}
	return EscapeJSON(s)
}

// indent writes four spaces for each open section after the first.
func (j *jsonFormatter) indent() {
	for range max(len(j.stack)-1, 0) {
		j.buf.WriteString("    ")
	}
}

// printComma is print_comma
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L172-L190).
func (j *jsonFormatter) printComma(s *jsonSection) {
	switch {
	case s.size > 0 && j.pretty:
		j.buf.WriteString(",\n")
		j.indent()
	case s.size > 0:
		j.buf.WriteByte(',')
	case j.pretty:
		j.buf.WriteByte('\n')
		j.indent()
	}
	if j.pretty && s.isArray {
		j.buf.WriteString("    ")
	}
}

// printName is print_name
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L198-L217):
// nothing at the top level, and no name inside an array. radosgw writes the
// name between the quotes as it stands, where rgw-go escapes it as it escapes
// a string value (docs/differences.md, "A member's name is escaped in JSON and
// an element's is an XML name").
func (j *jsonFormatter) printName(name string) {
	if len(j.stack) == 0 {
		return
	}
	s := &j.stack[len(j.stack)-1]
	j.printComma(s)
	if !s.isArray {
		if j.pretty {
			j.buf.WriteString("    ")
		}
		j.buf.WriteByte('"')
		j.buf.WriteString(j.text(name))
		j.buf.WriteByte('"')
		if j.pretty {
			j.buf.WriteString(": ")
		} else {
			j.buf.WriteByte(':')
		}
	}
	s.size++
}

// open is open_section
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L219-L240).
func (j *jsonFormatter) open(name string, isArray bool) {
	j.printName(name)
	if isArray {
		j.buf.WriteByte('[')
	} else {
		j.buf.WriteByte('{')
	}
	j.stack = append(j.stack, jsonSection{isArray: isArray})
}

func (j *jsonFormatter) OpenObjectSection(name string) { j.open(name, false) }
func (j *jsonFormatter) OpenArraySection(name string)  { j.open(name, true) }

// CloseSection is close_section
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L262-L281).
func (j *jsonFormatter) CloseSection() {
	s := j.stack[len(j.stack)-1]
	if j.pretty && s.size > 0 {
		j.buf.WriteByte('\n')
		j.indent()
	}
	if s.isArray {
		j.buf.WriteByte(']')
	} else {
		j.buf.WriteByte('}')
	}
	j.stack = j.stack[:len(j.stack)-1]
	if j.pretty && len(j.stack) == 0 {
		j.buf.WriteByte('\n')
	}
}

// value is add_value(name, val, quoted=false)
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L301-L313).
func (j *jsonFormatter) value(name, v string) {
	j.printName(name)
	j.buf.WriteString(v)
}

// quoted is add_value(name, val, quoted=true) with print_quoted_string
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/Formatter.cc#L192-L196).
func (j *jsonFormatter) quoted(name, v string) {
	j.printName(name)
	j.buf.WriteByte('"')
	j.buf.WriteString(j.text(v))
	j.buf.WriteByte('"')
}

func (j *jsonFormatter) DumpString(name, s string) { j.quoted(name, s) }
func (j *jsonFormatter) DumpStream(name, s string) { j.quoted(name, s) }

// DumpUnquoted writes s bare, as radosgw does, but in an admin document only
// where s is JSON a reader takes: any other text is written as a string, a
// number past a float64's range included (bareJSON).
func (j *jsonFormatter) DumpUnquoted(name, s string) {
	s = rgwtext.CString(s)
	if j.admin && !bareJSON(s) {
		j.quoted(name, s)
		return
	}
	j.value(name, s)
}

// bareJSON says whether s may stand bare in an admin document: it is UTF-8 and
// JSON, and encoding/json reads it into an any, which it does with no number
// whose size rounds past the largest float64. Every whole number Python
// refuses, one of more than 4300 digits, is such a number too.
func bareJSON(s string) bool {
	var v any
	return utf8.ValidString(s) && json.Unmarshal([]byte(s), &v) == nil
}

func (j *jsonFormatter) DumpInt(name string, v int64) { j.value(name, strconv.FormatInt(v, 10)) }

func (j *jsonFormatter) DumpUnsigned(name string, v uint64) { j.value(name, strconv.FormatUint(v, 10)) }
func (j *jsonFormatter) DumpBool(name string, v bool)       { j.value(name, strconv.FormatBool(v)) }
func (j *jsonFormatter) DumpNull(name string)               { j.value(name, "null") }
func (j *jsonFormatter) SetStatus(int, string)              {}
func (j *jsonFormatter) OutputHeader()                      {}
func (j *jsonFormatter) OutputFooter()                      {}
func (j *jsonFormatter) Bytes() []byte                      { return j.buf.Bytes() }

// Flush is flush(ostream): the output taken from the formatter, the stack
// left alone.
func (j *jsonFormatter) Flush() []byte {
	out := bytes.Clone(j.buf.Bytes())
	j.buf.Reset()
	return out
}

func (j *jsonFormatter) Reset() {
	j.buf.Reset()
	j.stack = j.stack[:0]
	j.err = nil
}
