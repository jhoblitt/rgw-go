package xmltext_test

import (
	"bytes"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// maxFuzzBody is the longest body the targets feed. The reader's own bounds
// are reached by wrapping a short body, not by a long one.
const maxFuzzBody = 64 << 10

// fuzzDocs are the documents the specs read and refuse: the declaration,
// DOCTYPE, CDATA, reference, namespace and byte order mark cases of
// reader_test.go, and bodies of the tables the scanner's callers hold.
var fuzzDocs = []string{
	``, `<a/>`, " \t\r\n<a/>\n ", `<!-- c --><?p x?><a/><!-- d --><?p y?>`,
	"\xef\xbb\xbf<a/>", "\xef\xbb\xbf<?xml version=\"1.0\"?><a/>", "\xef\xbb\xbf\xef\xbb\xbf<a/>",
	`<?xml version="1.0" encoding="UTF-8" standalone="yes"?><a/>`, `<?xml version = '1.0' ?><a/>`,
	`<?xml-stylesheet href='x'?><a/>`, `<!DOCTYPE a [<!ELEMENT a EMPTY>]><a/>`, `<!DOCTYPE a SYSTEM "x.dtd" garbage><a/>`,
	`<a xmlns:p="u" p:x="1" x="2"/>`, `<p:a q:x="1"/>`, `<a><![CDATA[ ]]>&#32;&amp;</a>`, `<a x='1'y='2'/>`,
	`x<a/>`, `<a/>x`, `<a/><b/>`, `<![CDATA[ ]]><a/>`, `&#32;<a/>`, `<a/>&#10;`, `<a>`, `</a>`, `<a></b>`,
	`<?xml encoding="UTF-8"?><a/>`, `<?xml?><a/>`, ` <?xml version="1.0"?><a/>`, `<a><?xml version="1.0"?></a>`,
	`<?XML version="1.0"?><a/>`, `<a x="1" x="2"/>`, `<a><!ENTITY x "y"></a>`, `<a>&#xD800;&#13;&#x7f;</a>`,
	"<a b=\"1\t2\r\n3\">\r\n\tt&lt;&gt;&apos;&quot;\x7f</a>", `<a:b:c/>`, `<:a/>`, `<a>&unknown;</a>`,
	`<Doc xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Name>n</Name><List><Item>1</Item><Item>2</Item></List><Flag>true</Flag></Doc>`,
	`<Doc><Name>a</Name><Name>b</Name></Doc>`, `<Doc><Other/>text</Doc>`, `<Doc><Flag>123456789</Flag></Doc>`,
	`<Doc><p:Name xmlns:p="http://s3.amazonaws.com/doc/2006-03-01/"/></Doc>`, `<Doc><Name><x/></Name></Doc>`,
	`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status><MfaDelete>Disabled</MfaDelete></VersioningConfiguration>`,
	`<OwnershipControls><Rule><ObjectOwnership>BucketOwnerEnforced</ObjectOwnership></Rule></OwnershipControls>`,
	`<a><a><b>12345678</b><a><c x="y"/></a></a></a>`,
}

// FuzzParse reads arbitrary documents. Parse must fail only with one of its
// four errors; a tree it returns must lie within MaxElements, MaxDepth and
// MaxStartTag, must be the tree ParseFunc returns after one call of its end
// function per element, children first, must be the tree a byte order mark
// before the document gives, and must be the tree its own rendering through
// Escape parses back to. A read document wrapped in depth more elements, or
// in one whose start tag is pad bytes longer, must then be read or refused
// exactly at the bounds.
func FuzzParse(f *testing.F) {
	for _, d := range fuzzDocs {
		f.Add([]byte(d), uint8(0), uint16(0))
		f.Add([]byte(d), uint8(xmltext.MaxDepth), uint16(xmltext.MaxStartTag))
	}
	f.Fuzz(func(t *testing.T, doc []byte, depth uint8, pad uint16) {
		if len(doc) > maxFuzzBody {
			return
		}
		root, err := xmltext.Parse(doc)
		if err != nil {
			if root != nil {
				t.Fatalf("%q: a root with the error %v", doc, err)
			}
			if !isParseError(err) {
				t.Fatalf("%q: %v is none of Parse's errors", doc, err)
			}
			return
		}
		units, deepest := measure(t, doc, root, 1)

		var ended []*xmltext.Element
		again, err := xmltext.ParseFunc(doc, func(e *xmltext.Element) error {
			ended = append(ended, e)
			return nil
		})
		if err != nil || !reflect.DeepEqual(again, root) {
			t.Fatalf("%q: ParseFunc reads %v, %v where Parse reads %v", doc, again, err, root)
		}
		if want := postOrder(again, nil); !slices.Equal(ended, want) {
			t.Fatalf("%q: the end function saw %d elements, the tree holds %d in another order", doc, len(ended), len(want))
		}
		stop := errors.New("stop")
		if _, stopped := xmltext.ParseFunc(doc, func(*xmltext.Element) error { return stop }); stopped != stop { //nolint:errorlint // the end function's error is returned as it is
			t.Fatalf("%q: ParseFunc returns %v for its end function's error", doc, stopped)
		}

		if !bytes.HasPrefix(doc, []byte("\xef\xbb\xbf")) {
			marked, markedErr := xmltext.Parse(append([]byte("\xef\xbb\xbf"), doc...))
			if markedErr != nil || !reflect.DeepEqual(marked, root) {
				t.Fatalf("%q: behind a byte order mark it reads %v, %v", doc, marked, markedErr)
			}
		}

		rendered := render(root)
		back, err := xmltext.Parse(rendered)
		if err != nil || !reflect.DeepEqual(back, root) {
			t.Fatalf("%q: rendered as %q it reads %v, %v, not %v", doc, rendered, back, err, root)
		}

		// A declaration, a DOCTYPE or a processing instruction may not stand
		// inside an element, so only a document without one is wrapped.
		if bytes.Contains(doc, []byte("<!")) || bytes.Contains(doc, []byte("<?")) || bytes.HasPrefix(doc, []byte("\xef\xbb\xbf")) {
			return
		}
		n := int(depth) % (xmltext.MaxDepth + 8)
		wrapped := []byte(strings.Repeat("<w>", n) + string(doc) + strings.Repeat("</w>", n))
		outer, err := xmltext.Parse(wrapped)
		switch fits := deepest+n <= xmltext.MaxDepth && units+n <= xmltext.MaxElements; {
		case fits && err != nil:
			t.Fatalf("%q in %d elements: %v, within the bounds", doc, n, err)
		case fits:
			inner := outer
			for range n {
				if len(inner.Children) != 1 {
					t.Fatalf("%q in %d elements: a wrapper holds %d children", doc, n, len(inner.Children))
				}
				inner = inner.Children[0]
			}
			if !reflect.DeepEqual(inner, root) {
				t.Fatalf("%q in %d elements reads %v inside, not %v", doc, n, inner, root)
			}
		case !errors.Is(err, xmltext.ErrTooDeep) && !errors.Is(err, xmltext.ErrTooManyElements):
			t.Fatalf("%q in %d elements, %d deep with %d units: %v", doc, n, deepest+n, units+n, err)
		}

		const open, shut = `<w p="`, `">`
		fill := int(pad) % (xmltext.MaxStartTag + 64)
		tagged := []byte(open + strings.Repeat("x", fill) + shut + string(doc) + "</w>")
		_, err = xmltext.Parse(tagged)
		tag := len(open) + fill + len(shut)
		switch {
		case tag > xmltext.MaxStartTag:
			if !errors.Is(err, xmltext.ErrStartTagTooLong) {
				t.Fatalf("%q in a start tag of %d bytes: %v", doc, tag, err)
			}
		case deepest+1 <= xmltext.MaxDepth && units+2 <= xmltext.MaxElements:
			if err != nil {
				t.Fatalf("%q in a start tag of %d bytes: %v", doc, tag, err)
			}
		}
	})
}

func isParseError(err error) bool {
	return errors.Is(err, xmltext.ErrNotWellFormed) || errors.Is(err, xmltext.ErrTooManyElements) ||
		errors.Is(err, xmltext.ErrTooDeep) || errors.Is(err, xmltext.ErrStartTagTooLong)
}

// measure walks e, at depth level, and returns how many elements and
// attributes the tree under it holds and how deep it runs. It fails for an
// element past MaxDepth, a tree past MaxElements, or a start tag that could
// not have been written in MaxStartTag bytes: a name or a value is never
// longer decoded than written.
func measure(t *testing.T, doc []byte, e *xmltext.Element, level int) (units, deepest int) {
	t.Helper()
	if level > xmltext.MaxDepth {
		t.Fatalf("%q: an element %d deep", doc, level)
	}
	if e.Name == "" {
		t.Fatalf("%q: an element without a name", doc)
	}
	tag := len("<") + len(e.Name) + len(">")
	for k, v := range e.Attrs {
		tag += len(" ") + len(k) + len(`=""`) + len(v)
	}
	if tag > xmltext.MaxStartTag {
		t.Fatalf("%q: a start tag of at least %d bytes", doc, tag)
	}
	units, deepest = 1+len(e.Attrs), level
	for _, c := range e.Children {
		u, d := measure(t, doc, c, level+1)
		units, deepest = units+u, max(deepest, d)
	}
	if units > xmltext.MaxElements {
		t.Fatalf("%q: %d elements and attributes", doc, units)
	}
	return units, deepest
}

// postOrder appends e's tree to out, each element after its children.
func postOrder(e *xmltext.Element, out []*xmltext.Element) []*xmltext.Element {
	for _, c := range e.Children {
		out = postOrder(c, out)
	}
	return append(out, e)
}

// render writes e's tree as a document: each element's attributes, then its
// text, then its children, every value through Escape.
func render(e *xmltext.Element) []byte {
	var b bytes.Buffer
	var write func(e *xmltext.Element)
	write = func(e *xmltext.Element) {
		b.WriteString("<" + e.Name)
		for _, k := range slices.Sorted(maps.Keys(e.Attrs)) {
			b.WriteString(" " + k + `="` + xmltext.Escape(e.Attrs[k]) + `"`)
		}
		b.WriteString(">" + xmltext.Escape(e.Text))
		for _, c := range e.Children {
			write(c)
		}
		b.WriteString("</" + e.Name + ">")
	}
	write(e)
	return b.Bytes()
}

// fuzzSchemas are the kinds of table Scan's callers hold: a strict one of
// fields and a repeating list, the same read leniently, a lenient one of two
// fields, a strict chain three deep, and a strict one that holds itself,
// which only the reader's own bounds end.
var fuzzSchemas = []*xmltext.Schema{
	docSchema(false, ""),
	docSchema(true),
	{
		Root:       "VersioningConfiguration",
		Children:   map[string][]xmltext.Child{"VersioningConfiguration": {{Name: "Status"}, {Name: "MfaDelete"}}},
		Namespaces: []string{s3NS},
		Lenient:    true,
	},
	{
		Root: "OwnershipControls",
		Children: map[string][]xmltext.Child{
			"OwnershipControls": {{Name: "Rule"}},
			"Rule":              {{Name: "ObjectOwnership"}},
		},
		Namespaces: []string{s3NS, ""},
	},
	{
		Root:     "a",
		Children: map[string][]xmltext.Child{"a": {{Name: "a", Repeats: true}, {Name: "b", MaxText: 8}, {Name: "c"}}},
	},
}

// maxRefusal is the longest text a refusal may have: the reason, which
// quotes at most a few clipped names and one decoder message of 128 bytes,
// and the offset.
const maxRefusal = 1024

// scanned is an element as Scan's end function saw it.
type scanned struct {
	name string
	text string
	has  []string
}

// FuzzScan scans arbitrary bodies against each kind of table. A refusal must
// be a *ScanError of a known rule, short, at an offset within the body, and
// the same with and without an end function. A body Scan accepts must be one
// Parse reads, or refuses for its bounds alone, and its tree must be the
// table's: the elements Scan ended, in its order, each field with the text
// Parse gives it, each container with the children the table places, none
// twice unless it repeats, no field past its bound, and under a strict table
// no attribute but a namespace declaration it lists.
func FuzzScan(f *testing.F) {
	for _, d := range fuzzDocs {
		for i := range fuzzSchemas {
			f.Add([]byte(d), uint8(i)) //nolint:gosec // five tables
		}
	}
	f.Fuzz(func(t *testing.T, body []byte, which uint8) {
		if len(body) > maxFuzzBody {
			return
		}
		s := fuzzSchemas[int(which)%len(fuzzSchemas)]
		var ended []scanned
		err := xmltext.Scan(body, s, func(c xmltext.Closed) error {
			e := scanned{name: c.Name, text: string(c.Text)}
			for _, ch := range s.Children[c.Name] {
				if c.Has(ch.Name) {
					e.has = append(e.has, ch.Name)
				}
			}
			ended = append(ended, e)
			return nil
		})
		bare := xmltext.Scan(body, s, nil)
		if err != nil {
			se, ok := errors.AsType[*xmltext.ScanError](err)
			if !ok {
				t.Fatalf("%q: %v is not a *ScanError", body, err)
			}
			if se.Refusal < xmltext.RefusedSyntax || se.Refusal > xmltext.RefusedStartTag || se.Refusal == xmltext.RefusedEnd {
				t.Fatalf("%q: refusal %d: %v", body, se.Refusal, err)
			}
			if se.Offset < 0 || se.Offset > int64(len(body)) {
				t.Fatalf("%q: offset %d outside the body: %v", body, se.Offset, err)
			}
			if len(se.Error()) > maxRefusal {
				t.Fatalf("%q: a refusal of %d bytes", body, len(se.Error()))
			}
			be, ok := errors.AsType[*xmltext.ScanError](bare)
			if !ok || be.Refusal != se.Refusal || be.Offset != se.Offset {
				t.Fatalf("%q: %v with an end function, %v without", body, err, bare)
			}
			return
		}
		if bare != nil {
			t.Fatalf("%q: accepted with an end function, %v without", body, bare)
		}
		root, err := xmltext.Parse(body)
		if err != nil {
			if !errors.Is(err, xmltext.ErrTooDeep) && !errors.Is(err, xmltext.ErrTooManyElements) {
				t.Fatalf("%q: Scan accepts what Parse refuses: %v", body, err)
			}
			return
		}
		if root.Name != s.Root {
			t.Fatalf("%q: accepted with the root %q", body, root.Name)
		}
		var want []scanned
		conforms(t, body, s, root, 0, &want)
		if !reflect.DeepEqual(ended, want) {
			t.Fatalf("%q: Scan ended %v, the tree holds %v", body, ended, want)
		}
	})
}

// conforms checks that e, which the table places as a container or reads as
// a field of at most maxText bytes, holds what s lets it hold, and appends
// to out what Scan's end function must have seen for it and its children.
func conforms(t *testing.T, body []byte, s *xmltext.Schema, e *xmltext.Element, maxText int, out *[]scanned) {
	t.Helper()
	for k, v := range e.Attrs {
		declares := k == "xmlns" || s.Lenient && declaresPrefix(k)
		if declares && !slices.Contains(s.Namespaces, v) {
			t.Fatalf("%q: accepted with the namespace %q on %s", body, v, e.Name)
		}
		if !declares && !s.Lenient {
			t.Fatalf("%q: accepted with the attribute %s on %s", body, k, e.Name)
		}
	}
	children, holds := s.Children[e.Name]
	if !holds {
		if len(e.Children) > 0 {
			t.Fatalf("%q: accepted with an element inside the field %s", body, e.Name)
		}
		if maxText > 0 && len(e.Text) > maxText {
			t.Fatalf("%q: accepted with %d bytes in %s, bound %d", body, len(e.Text), e.Name, maxText)
		}
		*out = append(*out, scanned{name: e.Name, text: e.Text})
		return
	}
	if !s.Lenient && strings.Trim(e.Text, " \t\r\n") != "" {
		t.Fatalf("%q: accepted with text %q in %s", body, e.Text, e.Name)
	}
	seen := map[string]bool{}
	for _, c := range e.Children {
		i := slices.IndexFunc(children, func(ch xmltext.Child) bool { return ch.Name == c.Name })
		switch {
		case i < 0 && !s.Lenient:
			t.Fatalf("%q: accepted with %s in %s", body, c.Name, e.Name)
		case i < 0:
			if len(c.Children) > 0 {
				t.Fatalf("%q: accepted with an element inside %s, which the table does not place", body, c.Name)
			}
			*out = append(*out, scanned{name: c.Name, text: c.Text})
			checkLenientAttrs(t, body, s, c)
			continue
		case seen[c.Name] && !children[i].Repeats:
			t.Fatalf("%q: accepted with a second %s in %s", body, c.Name, e.Name)
		}
		seen[c.Name] = true
		conforms(t, body, s, c, children[i].MaxText, out)
	}
	var has []string
	for _, ch := range children {
		if seen[ch.Name] {
			has = append(has, ch.Name)
		}
	}
	*out = append(*out, scanned{name: e.Name, has: has})
}

// checkLenientAttrs checks the namespace declarations of an element a
// lenient table reads without placing it.
func checkLenientAttrs(t *testing.T, body []byte, s *xmltext.Schema, e *xmltext.Element) {
	t.Helper()
	for k, v := range e.Attrs {
		if (k == "xmlns" || declaresPrefix(k)) && !slices.Contains(s.Namespaces, v) {
			t.Fatalf("%q: accepted with the namespace %q on %s", body, v, e.Name)
		}
	}
}

// declaresPrefix reports whether an attribute named k as written declares a
// namespace prefix: xmlns, a colon and a prefix.
func declaresPrefix(k string) bool {
	prefix, ok := strings.CutPrefix(k, "xmlns:")
	return ok && prefix != ""
}
