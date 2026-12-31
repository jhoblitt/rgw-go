package op

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// ChecksumInput is what a write's checksum request is read from: the
// request's headers, or POST object's form fields, through Field; the
// trailers of its aws-chunked payload; and the body they follow.
type ChecksumInput struct {
	// Field returns every value the request gives the field of a lower-case
	// name, in the order they arrived, none for one it does not carry; nil
	// carries none.
	Field func(name string) []string
	// Trailers are the payload's trailers, AuthResult.Trailers; nil when
	// the payload keeps none.
	Trailers Trailers
	// Body is the body the checksum is computed over.
	Body io.Reader
}

// field is a field's value, the last of a repeated one's as radosgw's
// environment keeps it (HeaderValue).
func (in ChecksumInput) field(name string) (string, bool) {
	vs := in.values(name)
	if len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

func (in ChecksumInput) values(name string) []string {
	if in.Field == nil {
		return nil
	}
	return in.Field(name)
}

// The checksum request fields, by the names radosgw reads them under
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L65-L136 at v20.2.4,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4507-L4521 at v20.2.4).
const (
	checksumAlgorithmField    = "x-amz-checksum-algorithm"
	sdkChecksumAlgorithmField = "x-amz-sdk-checksum-algorithm"
	checksumTypeField         = "x-amz-checksum-type"
	trailerField              = "x-amz-trailer"
	checksumValuePrefix       = "x-amz-checksum-"
)

// checksumValueNames are the algorithm names whose x-amz-checksum-<name>
// fields carry a value: every name cksum.ParseName knows, Tentacle's xxh3
// among them, and the three cksum.ForeignName knows, so that a value of
// any type a write refuses is found and refused.
var checksumValueNames = func() []string {
	var names []string
	for t := cksum.CRC32; t.Info().Name != ""; t++ {
		names = append(names, t.Info().Name)
	}
	return append(names, "xxh3", "md5", "xxhash64", "xxhash128")
}()

// checksumType is the type an algorithm name names for a write, and known
// false for a name that names none. A name of a type a v20.2.4 radosgw
// has no id for, main's MD5, XXHASH64 and XXHASH128, and one of a type
// rgw-go does not compute, XXHASH3 and BLAKE3, are ErrInvalidArgument, the
// EINVAL RGWPutObj_Cksum::Factory answers for a name it does not know
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.cc#L40-L73 at v20.2.4,
// caught at
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4601-L4611 at v20.2.4),
// so that no store is asked for a record that gateway cannot read or one
// rgw-go cannot compute.
func checksumType(name string) (t cksum.Type, known bool, err error) {
	if cksum.ForeignName(name) {
		return cksum.None, true, fmt.Errorf("%w: checksum algorithm %q has no Tentacle type", ErrInvalidArgument, name)
	}
	t, known = cksum.ParseName(name)
	if known && !t.Writable() {
		return t, true, fmt.Errorf("%w: rgw-go computes no %s checksum", ErrInvalidArgument, t.Info().Name)
	}
	return t, known, nil
}

// algorithmField is the algorithm field radosgw reads,
// x-amz-checksum-algorithm, else x-amz-sdk-checksum-algorithm, and its
// value
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L65-L82 at v20.2.4).
func algorithmField(in ChecksumInput) (string, bool) {
	for _, name := range [...]string{checksumAlgorithmField, sdkChecksumAlgorithmField} {
		if v, ok := in.field(name); ok {
			return v, true
		}
	}
	return "", false
}

// TrailerNames are the names an x-amz-trailer list names, in the order the
// list writes them: each part of the list split on "," alone, as radosgw
// splits it with that one delimiter (extract_trailing_headers,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth_s3.cc#L1504-L1532 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth_s3.cc#L1459-L1487 at v20.2.4),
// less the spaces and tabs around it, the optional white space HTTP allows
// around a list's members and counts as no part of one. A part that holds
// nothing else names nothing and is dropped, as ceph::split drops an empty
// part, skipping each run of delimiters
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/split.h#L32-L38 at
// v19.2.7 and v20.2.4), so neither reader is ever offered an empty name.
// radosgw keeps that white space in the name and then finds no line bearing
// it (docs/ceph-upstream-bugs.md, "radosgw splits x-amz-trailer on commas
// alone, so a name listed after white space is never found").
//
// What the signature does not fix, this reading must fold away: a SigV4
// signature covers the canonical form of the header, so two raw values with
// one canonical form must give one set of names, or an on-path attacker
// could swap them and change which checksum is compared. The canonical form
// is collapseSpace(trimSpace(v)) (canonicalHeadersV4, internal/auth/sigv4.go;
// internal/auth/encoding.go), and it folds in two ways, each with its own
// half of the rule:
//
//   - trimSpace removes white space from the value's ends, which are also
//     the first and last name's ends, so the trim here must cover every byte
//     trimSpace removes that net/http admits in a header value. trimSpace's
//     set is isSpace, " \t\n\v\f\r"; net/http admits SP, HTAB and the
//     printable bytes, and strips SP and HTAB from a value's ends itself, so
//     the deliverable intersection is exactly " \t". A frontend that
//     admitted "\v", or an isSpace that gained a deliverable byte, would
//     need that byte here too.
//   - collapseSpace folds each inner run of white space to the run's first
//     byte, so a run of spaces and tabs inside the value is foldable too.
//     That is safe only while the run's first byte survives: a name holding
//     interior white space, "x-amz-checksum- crc32", keeps its space in the
//     canonical form and so stays a different signature's from
//     "x-amz-checksum-crc32". A collapseSpace that dropped a run instead
//     would give those two one canonical form and two checksum sets, crc32
//     and none, with isSpace and the trim set untouched. Any change to
//     collapseSpace must keep a run's first byte.
//
// Over the pairs today's fold identifies the names are equal: a run of
// spaces and tabs around a member is trimmed whole, however the fold
// shortens it. An adversarial review searched for a substitution that
// breaks this and found none.
//
// One reader serves the authenticator, which matches each name against the
// trailer section, and the op, which looks for a checksum's name among them,
// so that no name the one keeps the other drops.
//
// values is every instance of the header the request carries, of which
// trailerList takes at most one.
//
// The reading is bounded by the frontend's header limit, 16 KiB by default
// and 64 KiB at most (internal/frontend/spec.go), which net/http enforces
// before the authenticator runs. The term that dominates is not the bytes
// but the slice: a name costs a 16-byte string header, so a list of nothing
// but commas asks for 16 bytes of header per attacker byte, and letting
// append grow the slice copies those headers again as it doubles. The
// capacity is therefore taken at once, one name per "," at most, and an
// empty name is never stored; at the 64 KiB cap that bounds the reading at
// about 1 MB and a millisecond. This runs before any signature is compared
// on the preflight route (internal/auth/payload.go), so it is the cost of an
// access key id alone.
func TrailerNames(values []string) ([]string, error) {
	list, err := trailerList(values)
	if err != nil || list == "" {
		return nil, err
	}
	names := make([]string, 0, strings.Count(list, ",")+1)
	return slices.AppendSeq(names, trailerNames(list)), nil
}

// trailerList is the one list among values, every instance of x-amz-trailer a
// request carries, and "" for none. The arity rule is stated here alone, for
// every route: more than one instance is ErrInvalidArgument. HTTP reads a
// repeated list header as one list, while radosgw's environment keeps the last
// instance alone (one env variable per header field in arrival order,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_client.cc#L36-L66 at v19.2.7
// and v20.2.4). Reading the last here would leave a checksum trailer an earlier
// instance lists uncompared, and reading them as one list would take names from
// an instance that anyone on the path can add to a signed request without
// disturbing its signature.
func trailerList(values []string) (string, error) {
	switch len(values) {
	case 0:
		return "", nil
	case 1:
		return values[0], nil
	}
	return "", fmt.Errorf("%w: %d %s headers, which name one list", ErrInvalidArgument, len(values), trailerField)
}

// trailerNames is TrailerNames of one list, which it does not hold: a form's
// field may be as long as the form.
func trailerNames(list string) iter.Seq[string] {
	return func(yield func(string) bool) {
		for part := range strings.SplitSeq(list, ",") {
			if name := strings.Trim(part, " \t"); name != "" && !yield(name) {
				return
			}
		}
	}
}

// checksumValue is where a request supplies a checksum's value: a field
// x-amz-checksum-<alg>, whose value it holds, or a trailer x-amz-trailer
// names.
type checksumValue struct {
	name    string
	typ     cksum.Type
	value   string
	trailer bool
}

// valueFields are the x-amz-checksum-<alg> fields in carries.
func valueFields(in ChecksumInput) ([]checksumValue, error) {
	var vs []checksumValue
	for _, alg := range checksumValueNames {
		v, ok := in.field(checksumValuePrefix + alg)
		if !ok {
			continue
		}
		t, _, err := checksumType(alg)
		if err != nil {
			return nil, err
		}
		vs = append(vs, checksumValue{name: checksumValuePrefix + alg, typ: t, value: v})
	}
	return vs, nil
}

// trailerValues are the checksum trailers x-amz-trailer names: each name
// TrailerNames reads from the list, as the aws-chunked reader reads it, that
// is x-amz-checksum- in any case followed by an algorithm's name, once
// however often it is listed. Any other name is no checksum's. A request that
// repeats x-amz-trailer is refused (trailerList), which of a SigV4 request the
// authenticator has done before (internal/auth/payload.go).
func trailerValues(in ChecksumInput) ([]checksumValue, error) {
	list, err := trailerList(in.values(trailerField))
	if err != nil {
		return nil, err
	}
	var vs []checksumValue
	for name := range trailerNames(list) {
		if len(name) < len(checksumValuePrefix) || !rgwtext.EqualFold(name[:len(checksumValuePrefix)], checksumValuePrefix) {
			continue
		}
		t, known, err := checksumType(name[len(checksumValuePrefix):])
		if err != nil {
			return nil, err
		}
		if known && !listedTrailer(vs, name) {
			// The write keeps the name, which would keep the list.
			vs = append(vs, checksumValue{name: strings.Clone(name), typ: t, trailer: true})
		}
	}
	return vs, nil
}

func listedTrailer(vs []checksumValue, name string) bool {
	for _, v := range vs {
		if rgwtext.EqualFold(v.name, name) {
			return true
		}
	}
	return false
}

// expected is v's ChecksumRequest.Expected, and the body to hand the store
// with it. A field's value is there from the start. A trailer's is there
// only once the body has returned io.EOF, so the body is wrapped to record
// that Read. Whenever the declared trailer has no value, asked for before
// that Read, never sent, or of a payload that keeps no trailers, Expected
// answers "", which no armored checksum equals, so the store refuses the
// write with BadDigest rather than store the checksum unverified.
func (v checksumValue) expected(in ChecksumInput) (func() (string, bool), io.Reader) {
	if !v.trailer {
		value := v.value
		return func() (string, bool) { return value, true }, in.Body
	}
	body := &endedBody{r: in.Body}
	trailers, name := in.Trailers, v.name
	return func() (string, bool) {
		if body.ended.Load() && trailers != nil {
			if value, ok := trailers.Trailer(name); ok {
				return value, true
			}
		}
		return "", true
	}, body
}

// endedBody records whether its body has returned io.EOF.
type endedBody struct {
	r     io.Reader
	ended atomic.Bool
}

func (e *endedBody) Read(p []byte) (int, error) {
	if e.r == nil {
		e.ended.Store(true)
		return 0, io.EOF
	}
	n, err := e.r.Read(p)
	if errors.Is(err, io.EOF) {
		e.ended.Store(true)
	}
	return n, err
}

// ChecksumForPut is the checksum request of a PutObject, or of POST
// object's form, and the body to hand the store with it: nil and in.Body
// when it names no algorithm. Its type is the first of:
//   - the algorithm field radosgw reads (algorithmField), which must name
//     a type rgw-go computes (checksumType);
//   - the type of the one x-amz-checksum-<alg> field, or of the one checksum
//     trailer x-amz-trailer names, where radosgw computes nothing
//     (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.cc#L40-L73 at v20.2.4)
//     and Amazon S3 verifies it.
//
// A value field or a trailer of a type rgw-go does not compute is
// ErrInvalidArgument, and two values, or a value of another type than the
// algorithm field's, ErrInvalidRequest, so that no value goes unverified.
// The value is the field's, or the trailer's once the body has ended, and a
// declared trailer that brings none is refused (checksumValue.expected). A
// request that names an algorithm and supplies no value has the checksum
// stored unverified, as radosgw stores it
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4757-L4790 at v20.2.4).
// The release plays no part: a single object's checksum is an attr of its
// own, which a Squid cluster keeps.
func ChecksumForPut(in ChecksumInput, _ denc.Release) (*ChecksumRequest, io.Reader, error) {
	return checksumRequest(in, UploadChecksum{})
}

// ChecksumForPart is ChecksumForPut for an UploadPart of an upload of
// checksum type and flags up. On Tentacle a part naming no algorithm takes
// up's type, as radosgw's Factory takes the upload's
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4471-L4472 at v20.2.4),
// and every part takes up's flags. A part naming another type than up's is
// ErrInvalidRequest, which radosgw answers only at completion
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7121-L7131 at v20.2.4),
// and a part of an upload whose type rgw-go does not compute
// ErrNotImplemented, whatever the part names, since no completion of it
// would succeed. A Squid upload has neither type nor flags
// (UploadChecksum), so on Squid up plays no part.
func ChecksumForPart(in ChecksumInput, up UploadChecksum, rel denc.Release) (*ChecksumRequest, io.Reader, error) {
	if rel < denc.Tentacle {
		up = UploadChecksum{}
	}
	if err := computableUpload(up); err != nil {
		return nil, nil, err
	}
	return checksumRequest(in, up)
}

// checksumRequest is ChecksumForPart's request on Tentacle, and
// ChecksumForPut's for the zero up.
func checksumRequest(in ChecksumInput, up UploadChecksum) (*ChecksumRequest, io.Reader, error) {
	t := cksum.None
	if v, ok := algorithmField(in); ok {
		at, known, err := checksumType(v)
		if err != nil {
			return nil, nil, err
		}
		if !known {
			return nil, nil, fmt.Errorf("%w: checksum algorithm %q names no algorithm", ErrInvalidArgument, v)
		}
		t = at
	}
	values, err := valueFields(in)
	if err != nil {
		return nil, nil, err
	}
	trailers, err := trailerValues(in)
	if err != nil {
		return nil, nil, err
	}
	values = append(values, trailers...)
	var src *checksumValue
	switch len(values) {
	case 0:
	case 1:
		src = &values[0]
		if t == cksum.None {
			t = src.typ
		} else if src.typ != t {
			return nil, nil, fmt.Errorf("%w: %s names %s where the algorithm is %s", ErrInvalidRequest, src.name, src.typ.Info().Name, t.Info().Name)
		}
	default:
		return nil, nil, fmt.Errorf("%w: %d checksum values, %s and %s", ErrInvalidRequest, len(values), values[0].name, values[1].name)
	}
	switch {
	case up.Type == cksum.None:
	case t == cksum.None:
		t = up.Type
	case t != up.Type:
		return nil, nil, fmt.Errorf("%w: a %s part of a %s upload", ErrInvalidRequest, t.Info().Name, up.Type.Info().Name)
	}
	if t == cksum.None {
		return nil, in.Body, nil
	}
	req := &ChecksumRequest{Type: t, Flags: up.Flags}
	body := in.Body
	if src != nil {
		req.Expected, body = src.expected(in)
	}
	return req, body, nil
}

// computableUpload refuses with ErrNotImplemented an upload whose stored
// checksum type rgw-go does not compute: xxh3 or blake3, which a Tentacle
// radosgw may have stored, or a type a newer radosgw added.
func computableUpload(uc UploadChecksum) error {
	if uc.Type != cksum.None && !uc.Type.Writable() {
		return fmt.Errorf("%w: the upload's checksum type %d is not one rgw-go computes", ErrNotImplemented, uc.Type)
	}
	return nil
}

// ChecksumForCreate is the checksum type and flags a CreateMultipartUpload
// gives its upload, as RGWInitMultipart_ObjStore_S3::get_params reads them
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4507-L4521 at v20.2.4):
//   - the type is the algorithm field's (algorithmField), none for a name
//     that names no algorithm;
//   - x-amz-checksum-type full_object gives FULL_OBJECT and composite
//     COMPOSITE, in any case, and any other value no flag; without it the
//     flags are cksum.FlagsOf the type
//     (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L138-L154 at v20.2.4);
//   - a pair cksum.Permitted refuses is ErrInvalidRequest.
//
// An algorithm field, value field or checksum trailer of a type rgw-go does
// not compute is ErrInvalidArgument (checksumType), as on PutObject, where
// radosgw keeps a name it does not know as none, or a type it computes,
// and would answer a part of the upload or its completion with its own
// result. A Squid upload keeps neither type nor flags, and Squid's radosgw
// reads neither field, so on Squid nothing is read.
func ChecksumForCreate(in ChecksumInput, rel denc.Release) (UploadChecksum, error) {
	if rel < denc.Tentacle {
		return UploadChecksum{}, nil
	}
	t := cksum.None
	if v, ok := algorithmField(in); ok {
		at, known, err := checksumType(v)
		if err != nil {
			return UploadChecksum{}, err
		}
		if known {
			t = at
		}
	}
	if _, err := valueFields(in); err != nil {
		return UploadChecksum{}, err
	}
	if _, err := trailerValues(in); err != nil {
		return UploadChecksum{}, err
	}
	flags := cksum.FlagsOf(t)
	if v, ok := in.field(checksumTypeField); ok {
		switch {
		case rgwtext.EqualFold(v, "full_object"):
			flags = cksum.FlagFullObject
		case rgwtext.EqualFold(v, "composite"):
			flags = cksum.FlagComposite
		default:
			flags = 0
		}
	}
	if !cksum.Permitted(t, flags) {
		return UploadChecksum{}, fmt.Errorf("%w: checksum type %#x does not suit checksum algorithm %s", ErrInvalidRequest, flags, t.Info().Name)
	}
	return UploadChecksum{Type: t, Flags: flags}, nil
}

// SuppliedForComplete is the combined checksum a CompleteMultipartUpload
// supplies, Upload.SuppliedChecksum: the value of its one
// x-amz-checksum-<alg> field, of every type, where radosgw's scan stops
// short of crc64nvme
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum_pipe.h#L120-L136 at v20.2.4);
// nil for none. Its Type is the field's, and None for a name with no
// Tentacle type, which no combination's equals, so the completion's
// comparison refuses a value of any other type than the upload's with
// BadDigest. Two fields are ErrInvalidRequest, where radosgw compares the
// first it finds.
func SuppliedForComplete(in ChecksumInput) (*ChecksumRequest, error) {
	var found []checksumValue
	for _, alg := range checksumValueNames {
		if v, ok := in.field(checksumValuePrefix + alg); ok {
			t, _ := cksum.ParseName(alg)
			found = append(found, checksumValue{name: checksumValuePrefix + alg, typ: t, value: v})
		}
	}
	switch len(found) {
	case 0:
		return nil, nil
	case 1:
		req := &ChecksumRequest{Type: found[0].typ}
		req.Expected, _ = found[0].expected(in)
		return req, nil
	}
	return nil, fmt.Errorf("%w: %d checksum values, %s and %s", ErrInvalidRequest, len(found), found[0].name, found[1].name)
}

// readUpload is get_info's read of up's upload for its part n, which gives up
// the upload's destination placement, which MultipartStore.PutPart writes
// the part to, whether the upload has a record of the part, and its checksum
// type and flags, for the part's checksum request or for
// MultipartStore.CopyPart to compute. It returns the attrs of
// the upload's meta object, whose crypt mode the part must take
// (UploadPart.refuseEncrypted); they stay out of up, whose Attrs are the
// part's head's.
func readUpload(ctx context.Context, r *Request, up *Upload, n int) (map[string][]byte, error) {
	got, err := r.Env.Multipart.GetUploadForPart(ctx, r.BucketRec, up.Key, up.ID, n)
	if err != nil || got == nil {
		return nil, err
	}
	up.Placement, up.Checksum, up.PartStored = got.Placement, got.Checksum, got.PartStored
	return got.Attrs, nil
}

// completeChecksum is the supplied checksum of a CompleteMultipartUpload of
// up, the upload as read (readCompleteUpload), on Tentacle, once an upload
// whose type rgw-go does not compute is refused with ErrNotImplemented
// (computableUpload). It is nil, with no field read, for an upload without a
// checksum type, every Squid upload's among them, which combines nothing and
// so compares nothing, as radosgw compares a supplied value only with a
// combination
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7295-L7341 at v20.2.4),
// and for an upload GetUpload did not find.
func completeChecksum(r *Request, up *Upload, in ChecksumInput) (*ChecksumRequest, error) {
	if r.Env.Zone.Release() < denc.Tentacle || up == nil || up.Checksum.Type == cksum.None {
		return nil, nil
	}
	if err := computableUpload(up.Checksum); err != nil {
		return nil, err
	}
	return SuppliedForComplete(in)
}
