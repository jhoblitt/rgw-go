package acl

import (
	"errors"
	"fmt"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// Ownership is S3 Object Ownership, v21's rgw::s3::ObjectOwnership
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.h#L29-L33 at v21.1.2):
// whether a bucket's ACLs apply and who owns an object written to it. Neither
// floor, v19.2.7 nor v20.2.4, has the setting, so it is stored as v21 stores
// it, the form a zone's radosgw reads once upgraded to v21.
type Ownership uint8

// The three settings, in v21's order, which their stored byte follows.
const (
	// BucketOwnerEnforced disables ACLs: the bucket owner owns every object.
	BucketOwnerEnforced Ownership = iota
	// BucketOwnerPreferred gives the bucket owner an object written with the
	// bucket-owner-full-control canned ACL.
	BucketOwnerPreferred
	// ObjectWriter leaves an object to its writer, as radosgw did before the
	// setting existed; it is a bucket's setting when it has none stored.
	ObjectWriter
)

// AttrOwnershipControls is RGW_ATTR_OWNERSHIP_CONTROLS
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_common.h#L125 at v21.1.2),
// the bucket attr holding its Ownership.
const AttrOwnershipControls = meta.AttrPrefix + "ownership-controls"

// String is to_string
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L22-L34 at v21.1.2):
// the setting's name, or invalid for a byte outside the three, which
// DecodeOwnership keeps as stored.
func (o Ownership) String() string {
	switch o {
	case BucketOwnerEnforced:
		return "BucketOwnerEnforced"
	case BucketOwnerPreferred:
		return "BucketOwnerPreferred"
	case ObjectWriter:
		return "ObjectWriter"
	}
	return "invalid"
}

// Encode mirrors encode(const OwnershipControls&): the setting's byte inside
// ENCODE_START(1, 1)
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L77-L82 at v21.1.2).
func (o Ownership) Encode(e *denc.Encoder, _ denc.Release) {
	f := e.BeginStruct(1, 1)
	e.U8(uint8(o))
	e.EndStruct(f)
}

// DecodeOwnership mirrors decode(OwnershipControls&), DECODE_START(1)
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L84-L89 at v21.1.2).
// The byte is kept as stored, as the enum's denc copies it unchecked
// (https://github.com/ceph/ceph/blob/v21.1.2/src/include/denc.h#L306-L333 at v21.1.2).
// When d records a failure it is BucketOwnerEnforced, so a caller that misses
// the failure lets no ACL decide.
func DecodeOwnership(d *denc.Decoder) Ownership {
	h := d.BeginStruct(1)
	o := Ownership(d.U8())
	d.EndStruct(h)
	if d.Err() != nil {
		return BucketOwnerEnforced
	}
	return o
}

// OwnershipOf is get_object_ownership
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L91-L106 at v21.1.2):
// the Ownership a bucket's attrs hold, and ObjectWriter when they hold none.
// Bytes after the encoding are not looked at, as decode does not look at them.
// One that cannot be read, because it does not decode or its byte is outside
// the three, is BucketOwnerEnforced, so that no ACL grants what the bucket's
// owner may have disabled, as a public-access block that does not decode
// refuses. v21 lets the ACLs decide: it takes one that does not decode for
// ObjectWriter, and returns a byte outside the three as stored, which each of
// its readers tests only for BucketOwnerEnforced or BucketOwnerPreferred
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_acl_s3.cc#L678-L706,
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_common.cc#L1631,
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_op.cc#L6868 and
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_bucket.cc#L148-L149 at v21.1.2;
// docs/differences.md, "rgw-go stores and enforces ownership controls a floor
// radosgw ignores").
func OwnershipOf(attrs map[string][]byte) Ownership {
	b, ok := attrs[AttrOwnershipControls]
	if !ok {
		return ObjectWriter
	}
	o := DecodeOwnership(denc.NewDecoder(b))
	if o > ObjectWriter {
		return BucketOwnerEnforced
	}
	return o
}

// CannedFor is v21's create_canned_acl
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_acl_s3.cc#L678-L707 at v21.1.2):
// the policy of a new object, or of the upload that becomes one, that owner
// writes with the canned ACL canned, "" for none, into a bucket whose setting
// is own and whose ACL names bucketOwner:
//   - under BucketOwnerEnforced only no canned ACL and
//     bucket-owner-full-control are taken, and bucketOwner owns the object.
//     Any other name, private and one radosgw does not know included, is
//     ACLsDisabled's error;
//   - under BucketOwnerPreferred bucketOwner owns an object written with
//     bucket-owner-full-control;
//   - every other write is Canned's, the writer's own.
//
// A policy bucketOwner owns by its setting gives it FULL_CONTROL and nobody
// else anything. v21 gives the writer FULL_CONTROL as well, which Amazon S3
// does not: "the bucket owner has full control access, and the object writer
// no longer has full control access"
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/about-object-ownership.html;
// docs/differences.md, "rgw-go stores and enforces ownership controls a floor
// radosgw ignores").
//
// It is not for CreateBucket or PutBucketAcl, whose policy is a bucket's, nor
// for PutObjectAcl, which leaves an object its owner.
func CannedFor(owner, bucketOwner Owner, own Ownership, canned string) (Policy, error) {
	switch own {
	case BucketOwnerEnforced:
		if canned != "" && canned != bucketOwnerFullControl {
			return Policy{}, ACLsDisabled()
		}
		owner = bucketOwner
	case BucketOwnerPreferred:
		if canned == bucketOwnerFullControl {
			owner = bucketOwner
		}
	case ObjectWriter:
	}
	return Canned(owner, bucketOwner, canned)
}

// MsgACLsDisabled is the message v21 sets for an ACL a bucket under
// BucketOwnerEnforced does not take, on a write and in PutACLs
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_acl_s3.cc#L694-L697 and
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_op.cc#L6868-L6872 at v21.1.2).
const MsgACLsDisabled = "Cannot set ACLs when ObjectOwnership is BucketOwnerEnforced."

// ACLsDisabled refuses a write that names an ACL a bucket under
// BucketOwnerEnforced does not take: a *ParseError around ErrNotSupported with
// MsgACLsDisabled.
func ACLsDisabled() error { return &ParseError{Message: MsgACLsDisabled, Err: ErrNotSupported} }

// MaxOwnershipXML is the longest body ParseOwnershipXML reads: 1 MiB,
// rgw_max_put_param_size's default
// (https://github.com/ceph/ceph/blob/v21.1.2/src/common/options/rgw.yaml.in#L164-L171 at v21.1.2),
// the limit PutBucketOwnershipControls reads the body under
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4555-L4557 at v21.1.2).
// It holds when an operator raises the option, so a parse costs at most that.
const MaxOwnershipXML = 1 << 20

// The messages v21 sets in s->err.message for a body it refuses
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4570-L4574 and
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L36-L69 at v21.1.2).
const (
	msgNoOwnershipControls = "Missing required element OwnershipControls"
	msgNoRule              = "Missing required element Rule"
	msgNoObjectOwnership   = "Missing required element ObjectOwnership"
	msgBadObjectOwnership  = "ObjectOwnership must be one of BucketOwnerEnforced | BucketOwnerPreferred | ObjectWriter"
)

// ownershipPath is the document's one chain of elements, OwnershipControls
// holding Rule holding ObjectOwnership, each at the depth of its index.
var ownershipPath = [...]string{"OwnershipControls", "Rule", "ObjectOwnership"}

// ownershipSchema is ownershipPath as a table: each element holding the next
// once, ObjectOwnership holding text alone, in S3's namespace or none.
var ownershipSchema = &xmltext.Schema{
	Root: ownershipPath[0],
	Children: map[string][]xmltext.Child{
		ownershipPath[0]: {{Name: ownershipPath[1]}},
		ownershipPath[1]: {{Name: ownershipPath[2]}},
	},
	Namespaces: []string{s3XMLNS, ""},
}

// ParseOwnershipXML reads a PutBucketOwnershipControls body as v21 does
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4553-L4579 at v21.1.2):
// it parses the body with expat and refuses one expat refuses; then it looks
// up the OwnershipControls root, its first Rule and that Rule's first
// ObjectOwnership, whose text, untrimmed, ParseOwnership must read
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L56-L69 at v21.1.2).
// Every refusal is a *ParseError whose Err wraps ErrMalformedXML, all of
// which radosgw answers 400 MalformedXML. Message is v21's text for a missing
// root, Rule or ObjectOwnership, or for another name. It is empty where v21
// sets none, and also where the scan refuses the body first, even when
// v21 would refuse it with a message: an unknown element standing where Rule
// or ObjectOwnership belongs carries none. The Ownership returned with a
// refusal is ObjectWriter.
//
// Past that, v21 reads the body leniently: it ignores an element it does not
// look up, attributes, namespaces among them, and text between the elements;
// it reads the first of a repeated Rule or ObjectOwnership; and it expands
// the entities a document type declaration declares. rgw-go refuses instead,
// with no Message: a document type declaration or any other declaration; under
// the root, an element other than Rule, under Rule one other than
// ObjectOwnership, and any element inside ObjectOwnership; a repeated Rule or
// ObjectOwnership; a prefixed name, even one bound to S3's namespace; an
// attribute other than xmlns naming S3's namespace or none; text other than
// XML whitespace outside ObjectOwnership; and a body longer than
// MaxOwnershipXML. Names are read as written, as radosgw reads them.
// docs/differences.md, "A PutBucketOwnershipControls document is held to S3's
// schema", lists each case.
//
// The body is first read with xmltext.Scan against ownershipSchema, which
// refuses it at the first token that breaks one of those rules, so a hostile
// document costs no more than its offending prefix, and only then is it read
// with xmltext.Parse, the reader every S3 XML request body shares, which
// refuses what expat refuses. The missing elements and the name are judged
// last, as v21 judges them once expat has read the whole body, so a body
// that is not well-formed carries no message. The one exception is a root
// other than an unprefixed OwnershipControls: the scan refuses it at its
// start tag, xmltext.RefusedRoot, with v21's message, without reading the
// rest, so the message is sent once Go's decoder has read that tag, even
// when expat would refuse the body. A malformation the decoder meets first,
// before or on that tag, is refused with no message, as v21 refuses it.
// Client-chosen text in a refusal is cut by bytes before it is quoted, so a
// refusal's text stays small however its runes quote.
func ParseOwnershipXML(body []byte) (Ownership, error) {
	if len(body) > MaxOwnershipXML {
		return ObjectWriter, &ParseError{Err: fmt.Errorf("%w: a %d-byte body exceeds %d bytes", ErrMalformedXML, len(body), MaxOwnershipXML)}
	}
	if err := xmltext.Scan(body, ownershipSchema, nil); err != nil {
		pe := &ParseError{Err: fmt.Errorf("%w: %w", ErrMalformedXML, err)}
		if se, ok := errors.AsType[*xmltext.ScanError](err); ok && se.Refusal == xmltext.RefusedRoot {
			pe.Message = msgNoOwnershipControls
		}
		return ObjectWriter, pe
	}
	root, err := xmltext.Parse(body)
	if err != nil {
		return ObjectWriter, &ParseError{Err: fmt.Errorf("%w: %s", ErrMalformedXML, xmltext.Clip(err.Error(), 128))}
	}
	rule := root.FindFirst(ownershipPath[1])
	if rule == nil {
		return ObjectWriter, &ParseError{Message: msgNoRule, Err: ErrMalformedXML}
	}
	value := rule.FindFirst(ownershipPath[2])
	if value == nil {
		return ObjectWriter, &ParseError{Message: msgNoObjectOwnership, Err: ErrMalformedXML}
	}
	o, err := ParseOwnership(value.Text)
	if err != nil {
		return ObjectWriter, &ParseError{Message: msgBadObjectOwnership, Err: fmt.Errorf("%w: ObjectOwnership is %s", ErrMalformedXML, xmltext.Quote(value.Text))}
	}
	return o, nil
}

// ParseOwnership is parse
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L36-L54 at v21.1.2):
// the setting whose name is s exactly. Any other s is a *ParseError with
// v21's message whose Err wraps ErrInvalid, radosgw's -EINVAL, which
// CreateBucket answers 400 InvalidArgument for its x-amz-object-ownership
// header
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L2809-L2816 at v21.1.2);
// the Ownership returned with it is ObjectWriter. ParseOwnershipXML refuses
// the same name in a body as MalformedXML, with the same message.
func ParseOwnership(s string) (Ownership, error) {
	for o := range ObjectWriter + 1 {
		if s == o.String() {
			return o, nil
		}
	}
	return ObjectWriter, &ParseError{Message: msgBadObjectOwnership, Err: fmt.Errorf("%w: ObjectOwnership is %s", ErrInvalid, xmltext.Quote(s))}
}

// MarshalS3XML is the body GetBucketOwnershipControls writes
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4590-L4607 at v21.1.2)
// without the XML declaration the op writes before it: the OwnershipControls
// section in the S3 namespace, then dump_xml's Rule holding the setting's
// name, invalid for a byte outside the three
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L71-L75 at v21.1.2).
func (o Ownership) MarshalS3XML() []byte {
	return []byte(`<OwnershipControls xmlns="` + s3XMLNS + `"><Rule><ObjectOwnership>` +
		o.String() + `</ObjectOwnership></Rule></OwnershipControls>`)
}
