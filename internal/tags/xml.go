package tags

import (
	"bytes"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// ErrMalformedXML is radosgw's -ERR_MALFORMED_XML: a Tagging document
// xmltext.Parse refuses, or one that is not as S3's schema has it.
var ErrMalformedXML = errors.New("tags: malformed xml")

// ParseXML is RGWObjTagging_S3::decode_xml then rebuild
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_tag_s3.cc#L14-L17,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_tag_s3.cc#L32-L57), as the
// tagging ops' get_params run them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L776-L815
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L868-L913 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L858-L897
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L950-L995 at v20.2.4):
// <Tagging><TagSet><Tag><Key/><Value/></Tag>...</TagSet></Tagging>.
//
// The document is read with xmltext.Parse, the reader every S3 XML request
// body shares. It reads as radosgw's expat-based RGWXMLParser does where Go's
// decoder allows, and docs/differences.md records the bodies the two read
// differently. Element names are matched as written, prefix included, because
// expat runs without namespace processing, so the xmlns attribute plays no
// part. A Key's or a Value's text is its character data, untrimmed.
//
// A root other than Tagging is refused, as Ceph's main refuses it
// (https://github.com/ceph/ceph/blob/2eb25b53f82b1e2b3d0840ff48cfc9a88fcec0fa/src/rgw/rgw_rest_s3.cc#L1026-L1033);
// v19.2.7 and v20.2.4 look it up as an optional field and read the empty set,
// which clears the tags (docs/differences.md). Under it stands one TagSet, which
// may be empty, in it Tags alone, and in each Tag one Key and one Value, in
// either order, with nothing but text in them. Every other element, a repeated
// one and any text but white space elsewhere is refused, as S3's schema has it,
// where radosgw drops what its lookups do not find, and so clears the tags for a
// misspelled Tag (docs/differences.md, "A tagging document with anything S3 does
// not define is refused"). A document xmltext.Parse refuses, or one that is not
// so, is ErrMalformedXML. Every Tag is read before any is checked, so what is
// wrong with the document's form anywhere wins over a limit; the tags are then
// added in multimap order through Add with limit, ErrInvalidTag on the first it
// refuses.
func ParseXML(doc []byte, limit int) (Set, error) {
	root, err := xmltext.Parse(doc)
	if err != nil {
		return Set{}, fmt.Errorf("%w: %w", ErrMalformedXML, err)
	}
	if root.Name != "Tagging" {
		return Set{}, fmt.Errorf("%w: missing mandatory field Tagging", ErrMalformedXML)
	}
	tagSet, err := oneEach(root, "TagSet")
	if err != nil {
		return Set{}, err
	}
	if err := onlyHolds(tagSet[0], "Tag"); err != nil {
		return Set{}, err
	}
	parsed := make([]Tag, 0, len(tagSet[0].Children))
	for _, tag := range tagSet[0].Children {
		pair, err := oneEach(tag, "Key", "Value")
		if err != nil {
			return Set{}, err
		}
		for _, e := range pair {
			if len(e.Children) > 0 {
				return Set{}, fmt.Errorf("%w: an element %s in %s", ErrMalformedXML, xmltext.Quote(e.Children[0].Name), e.Name)
			}
		}
		parsed = append(parsed, Tag{Key: pair[0].Text, Value: pair[1].Text})
	}
	multimapOrder(parsed)
	var s Set
	for _, t := range parsed {
		if err := s.Add(t.Key, t.Value, limit); err != nil {
			return Set{}, err
		}
	}
	return s, nil
}

// onlyHolds refuses an e that holds an element none of names names, or text other
// than white space.
func onlyHolds(e *xmltext.Element, names ...string) error {
	if text := strings.Trim(e.Text, " \t\r\n"); text != "" {
		return fmt.Errorf("%w: text %s in %s", ErrMalformedXML, xmltext.Quote(text), e.Name)
	}
	for _, c := range e.Children {
		if !slices.Contains(names, c.Name) {
			return fmt.Errorf("%w: an element %s in %s", ErrMalformedXML, xmltext.Quote(c.Name), e.Name)
		}
	}
	return nil
}

// oneEach returns the element of each of names that e holds, and refuses an e
// that holds none or several of one, or anything else (onlyHolds).
func oneEach(e *xmltext.Element, names ...string) ([]*xmltext.Element, error) {
	if err := onlyHolds(e, names...); err != nil {
		return nil, err
	}
	found := make([]*xmltext.Element, len(names))
	for _, c := range e.Children {
		i := slices.Index(names, c.Name)
		if found[i] != nil {
			return nil, fmt.Errorf("%w: %s holds more than one %s", ErrMalformedXML, e.Name, c.Name)
		}
		found[i] = c
	}
	if i := slices.Index(found, nil); i >= 0 {
		return nil, fmt.Errorf("%w: %s: missing mandatory field %s", ErrMalformedXML, e.Name, names[i])
	}
	return found, nil
}

const xmlnsS3 = "http://s3.amazonaws.com/doc/2006-03-01/"

// MarshalS3XML is the body RGWGetObjTags_ObjStore_S3::send_response_data and
// RGWGetBucketTags_ObjStore_S3::send_response_data write
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L754-L772
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L847-L865 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L837-L855
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L929-L947 at v20.2.4)
// without the XML declaration the op writes before it: the Tagging section in
// the S3 namespace, the TagSet section, and one Tag per tag in multimap order
// (RGWObjTagSet_S3::dump_xml,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_tag_s3.cc#L59-L65).
// Key and Value go through xmltext.Escape, because encode_xml writes a string
// with the formatter's dump_string
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_xml.cc#L448-L451).
// XMLFormatter closes a section with an end tag, never as an empty element, so
// the empty set is <TagSet></TagSet>.
func (s Set) MarshalS3XML() []byte {
	var b bytes.Buffer
	b.WriteString(`<Tagging xmlns="` + xmlnsS3 + `"><TagSet>`)
	for _, t := range s.ordered() {
		b.WriteString("<Tag><Key>")
		b.WriteString(xmltext.Escape(t.Key))
		b.WriteString("</Key><Value>")
		b.WriteString(xmltext.Escape(t.Value))
		b.WriteString("</Value></Tag>")
	}
	b.WriteString("</TagSet></Tagging>")
	return b.Bytes()
}
