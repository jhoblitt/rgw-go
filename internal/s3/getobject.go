package s3

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/textproto"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/cors"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// The object read routes are rgw_rest_s3.cc's RGWGetObj_ObjStore_S3,
// RGWGetObjTags_ObjStore_S3, RGWGetACLs_ObjStore_S3 and, at v20.2.4 only,
// RGWGetObjAttrs_ObjStore_S3.

// responseAttrParams is resp_attr_params
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L128-L141;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L138-L146):
// each response-* query parameter and the header it overrides.
var responseAttrParams = [...]struct{ param, header string }{
	{"response-content-type", "Content-Type"},
	{"response-content-language", "Content-Language"},
	{"response-expires", "Expires"},
	{"response-cache-control", "Cache-Control"},
	{"response-content-disposition", "Content-Disposition"},
	{"response-content-encoding", "Content-Encoding"},
}

// attrHeaders is base_rgw_to_http_attrs
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L98-L112 at v19.2.6
// and v20.2.4): the attrs a GET or HEAD renders as headers of their own.
var attrHeaders = map[string]string{
	meta.AttrContentLang:     "Content-Language",
	meta.AttrExpires:         "Expires",
	meta.AttrCacheControl:    "Cache-Control",
	meta.AttrContentDisp:     "Content-Disposition",
	meta.AttrContentEnc:      "Content-Encoding",
	meta.AttrUserManifest:    "X-Object-Manifest",
	meta.AttrXRobotsTag:      "X-Robots-Tag",
	meta.AttrStorageClass:    "X-Amz-Storage-Class",
	meta.AttrWebsiteRedirect: "x-amz-website-redirect-location",
}

// attrSLOIndicator is RGW_ATTR_SLO_UINDICATOR
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L103 at v19.2.6),
// which sits among the user metadata.
const attrSLOIndicator = meta.AttrMetaPrefix + "static-large-object"

// objectReads serves the object read routes with what radosgw reads once at
// startup: rgw_to_http_attrs, which rgw_rest_init builds from
// rgw_extended_http_attrs
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L185-L209 at v19.2.6).
type objectReads struct {
	attrHeaders map[string]string
}

func newObjectReads(env *op.Env) *objectReads {
	return &objectReads{attrHeaders: attrHeadersFor(env.Conf)}
}

// getObject serves get_obj for GET and HEAD (RGWGetObj_ObjStore_S3). The op
// renders the headers through getObjectSink once every refusal is decided. A
// failure before then is answered with radosgw's error document, or a 304's
// four headers; one after the header went out ends the connection, so the
// short body never passes for a whole one.
func (g *objectReads) getObject(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o, paramErr := getObjectInput(r)
	if err := g.runGetObject(ctx, w, r, o, deferredParams{Op: o, err: paramErr}); err != nil {
		return getObjectFailure(w, o, err)
	}
	return nil
}

// runGetObject runs run, an op whose GetObject is o, for r, with o's
// response rendered to w through getObjectSink, and returns run's error. A
// failure after the header went out ends the connection (abortAfterStart).
func (g *objectReads) runGetObject(ctx context.Context, w http.ResponseWriter, r *op.Request, o *op.GetObject, run op.Op) error {
	sink := &getObjectSink{rw: w, w: sinkOf(w), r: r, o: o, attrHeaders: g.attrHeaders}
	o.Sink = sink
	err := op.Run(ctx, run, r)
	for _, attr := range sink.undecodable {
		slog.WarnContext(ctx, "omitting x-amz-restore: a restore attr does not decode",
			slog.String("bucket", r.Bucket), slog.String("key", r.Object.Name), slog.String("attr", attr))
	}
	for _, attr := range sink.lockOmitted {
		slog.WarnContext(ctx, "omitting an object-lock header: its attr does not decode or holds a control character",
			slog.String("bucket", r.Bucket), slog.String("key", r.Object.Name), slog.String("attr", attr))
	}
	if err != nil && sink.wrote {
		abortAfterStart(ctx, w, r, err)
	}
	return err
}

// abortAfterStart ends a response whose header went out: what was written
// goes out first, as radosgw's has, and the abort then ends the connection
// where the body stopped.
func abortAfterStart(ctx context.Context, w http.ResponseWriter, r *op.Request, err error) {
	slog.WarnContext(ctx, "object read failed after the response started",
		slog.String("bucket", r.Bucket), slog.String("key", r.Object.Name), slog.Any("error", err))
	_ = http.NewResponseController(w).Flush() //nolint:errcheck // the connection is ended either way
	panic(http.ErrAbortHandler)
}

// getObjectFailure answers err, a GetObject's failure before its header went
// out, as send_response_data does: a 304 with its four headers, and a
// compressed block's codec refusal by its errno (decodeFailure).
func getObjectFailure(w http.ResponseWriter, o *op.GetObject, err error) error {
	if errors.Is(err, op.ErrNotModified) {
		setNotModifiedHeaders(w.Header(), o.State)
		return err
	}
	return decodeFailure(err)
}

// getObjectInput is RGWGetObj_ObjStore_S3::get_params
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L291-L322;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L296-L333)
// and RGWGetObj_ObjStore::get_params
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L836-L852 at v19.2.6)
// over r, with the response-* parameters send_response_data reads and the SSE
// inputs rgw_s3_prepare_decrypt reads. Each header is read by its last value,
// as RGWEnv keeps it; the SSE-C algorithm is kept as sent (headerPtr), as
// beast files a header sent with no value as present. x-amz-checksum-mode,
// which only Tentacle's get_params reads, is read on Squid too
// (docs/differences.md, "Squid clusters show the checksums they store"). A
// partNumber strict_strtol refuses is returned with the op, for the op to
// answer where radosgw's execute does.
func getObjectInput(r *op.Request) (*op.GetObject, error) {
	_, sse := op.HeaderValue(r.Header, "x-amz-server-side-encryption")
	o := &op.GetObject{
		GetData:           r.Method != http.MethodHead,
		Versioned:         r.Object.Instance != "",
		Range:             header(r, "Range"),
		IfMatch:           header(r, "If-Match"),
		IfNoneMatch:       header(r, "If-None-Match"),
		IfModifiedSince:   header(r, "If-Modified-Since"),
		IfUnmodifiedSince: header(r, "If-Unmodified-Since"),
		Torrent:           r.Query.Has("torrent"),
		SSEHeader:         sse,
		SSECAlgorithm:     headerPtr(r, "x-amz-server-side-encryption-customer-algorithm"),
		SSECKey:           header(r, "x-amz-server-side-encryption-customer-key"),
		SSECKeyMD5:        header(r, "x-amz-server-side-encryption-customer-key-MD5"),
		Secure:            secure(r),
		ChecksumMode:      header(r, "x-amz-checksum-mode"),
	}
	for _, p := range responseAttrParams {
		if v, ok := arg(r.Query, p.param); ok {
			if o.ResponseOverrides == nil {
				o.ResponseOverrides = map[string]string{}
			}
			o.ResponseOverrides[p.header] = v
		}
	}
	if v, ok := arg(r.Query, "partNumber"); ok {
		n, err := parseInt(rgwtext.CString(v))
		if err != nil {
			return o, op.ErrInvalidPart.WithMessage("Invalid partNumber: " + err.Error())
		}
		o.PartNumber = &n
	}
	return o, nil
}

// header is a request header by its last value, "" when absent.
func header(r *op.Request, name string) string {
	v, _ := op.HeaderValue(r.Header, name)
	return v
}

// secure is rgw_transport_is_secure
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1071-L1093 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1084-L1106 at v20.2.4):
// a TLS connection or, under rgw_trust_forwarded_https, a Forwarded
// header naming proto=https or an X-Forwarded-Proto of exactly https.
func secure(r *op.Request) bool {
	if r.TLS {
		return true
	}
	if !confBool(r, "rgw_trust_forwarded_https") {
		return false
	}
	if v, ok := op.HeaderValue(r.Header, "Forwarded"); ok && strings.Contains(v, "proto=https") {
		return true
	}
	v, ok := op.HeaderValue(r.Header, "X-Forwarded-Proto")
	return ok && v == "https"
}

// deferredParams runs an op whose own parameters failed to parse. radosgw
// parses them in get_params, which RGWGetObj::execute calls first
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2239 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2475 at v20.2.4),
// so the bucket and object loads and the permission check refuse a request
// before its parameters do.
type deferredParams struct {
	op.Op
	err error
}

func (d deferredParams) Execute(ctx context.Context, r *op.Request) error {
	if d.err != nil {
		return d.err
	}
	return d.Op.Execute(ctx, r)
}

// decodeFailure answers a compressed block its codec refuses before any byte
// went out as radosgw's send_response_data does: the decompress return taken
// for an errno, -1 (EPERM) AccessDenied and -2 (ENOENT) NoSuchKey
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L89 and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L97 at v19.2.6).
func decodeFailure(err error) error {
	de, ok := errors.AsType[*compression.DecodeError](err)
	if !ok {
		return err
	}
	switch de.Ret {
	case -1:
		return fmt.Errorf("%w: %w", op.ErrAccessDenied, err)
	case -2:
		return fmt.Errorf("%w: %w", op.ErrNoSuchKey, err)
	}
	return fmt.Errorf("%w: %w", op.ErrUnknown, err)
}

// setNotModifiedHeaders is send_response_data's 304 branch
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L623-L638;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L740-L755):
// Last-Modified, the ETag, and the stored Cache-Control and Expires, with
// no body and no type.
func setNotModifiedHeaders(h http.Header, st *op.ObjectState) {
	if st == nil {
		return
	}
	h.Set("Last-Modified", httpDate(st.Mtime))
	setETag(h, st.Attrs)
	if v, ok := st.Attrs[meta.AttrCacheControl]; ok {
		SetHeader(h, "Cache-Control", sanitizedHdrval(v))
	}
	if v, ok := st.Attrs[meta.AttrExpires]; ok {
		SetHeader(h, "Expires", sanitizedHdrval(v))
	}
}

// getObjectSink is the op.Sink getObject hands the op: it renders radosgw's
// response headers from the op's results on the first Write or WriteHeader
// (send_response_data's sent_header path), then streams the bytes.
type getObjectSink struct {
	rw          http.ResponseWriter
	w           op.Sink
	r           *op.Request
	o           *op.GetObject
	attrHeaders map[string]string
	wrote       bool
	// undecodable names the restore attrs the headers left out.
	undecodable []string
	// lockOmitted names the object-lock attrs the headers left out
	// (setObjectLockHeaders).
	lockOmitted []string
}

// endHeaderNames are the headers end_header sends after
// send_response_data's own
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L589-L655 at v19.2.7),
// which the handler has already set on the writer: the CORS headers among
// them, which an attr rgw_extended_http_attrs maps can share a name with.
var endHeaderNames = append([]string{"x-amz-request-id", "x-amz-request-charged", "Server"}, cors.HeaderNames()...)

// WriteHeader is the op's headers-only path: a HEAD or nothing to read. A
// name an object's attr shares with end_header's headers carries the attr's
// value first, as radosgw sends both.
func (s *getObjectSink) WriteHeader(status int, _ http.Header) {
	if s.wrote {
		return
	}
	s.wrote = true
	SetCommonHeaders(s.rw, s.r)
	h := s.headers()
	for _, name := range endHeaderNames {
		if v := s.rw.Header()[name]; len(v) > 0 && len(h[name]) > 0 {
			h[name] = append(h[name], v...)
		}
	}
	s.w.WriteHeader(status, h)
}

func (s *getObjectSink) Write(p []byte) (int, error) {
	s.WriteHeader(s.o.Status, nil)
	return s.w.Write(p)
}

func (s *getObjectSink) Flush() error { return s.w.Flush() }

// headers renders send_response_data's success headers
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L406-L644;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L417-L760)
// for the op's results, adding them in the order radosgw dumps them: the
// range, the length, the dates and version, the object type, replication,
// the parts count, the ETag, the stored checksum (setReadChecksum),
// Tentacle's restore state, the object lock (setObjectLockHeaders), the user
// metadata and tagging count, then
// response_attrs, the response-* overrides and the mapped attrs in its
// std::map's order, and last end_header's content type.
// net/http writes the lines sorted by name ("Header lines go out sorted by
// name", docs/differences.md), so only the values under one name keep
// radosgw's order. A mapped attr never sets the response's framing headers
// (docs/differences.md).
func (s *getObjectSink) headers() http.Header {
	o, r, st := s.o, s.r, s.o.State
	h := http.Header{}
	if o.Range != "" || o.PartRange != nil {
		h.Add("Content-Range", contentRange(o))
	}
	SetContentLength(h, o.Length)
	h.Add("Last-Modified", httpDate(st.Mtime))
	if o.VersionID != "" {
		addHeader(h, "x-amz-version-id", o.VersionID)
	}
	setReadExpiration(h, r, o)
	if _, ok := st.Attrs[meta.AttrAppendPartNum]; ok {
		addHeader(h, "x-rgw-object-type", "Appendable")
		addHeader(h, "x-rgw-next-append-position", strconv.FormatUint(o.ObjSize, 10))
	} else {
		addHeader(h, "x-rgw-object-type", "Normal")
	}
	setReplicationHeaders(h, st.Attrs)
	if o.PartsCount != nil {
		addHeader(h, "x-amz-mp-parts-count", strconv.Itoa(*o.PartsCount))
	}
	setETag(h, st.Attrs)
	setReadChecksum(h, o.Checksum)
	attrs := st.Attrs
	if r.Env.Zone.Release() >= denc.Tentacle {
		attrs = s.setRestoreHeader(h, attrs)
	}
	s.lockOmitted = setObjectLockHeaders(h, o, o.CondState.Attrs)
	contentType, typed := o.ResponseOverrides["Content-Type"]
	// responseAttrs is send_response_data's response_attrs: the first value
	// set under a name stays, an override's ahead of any attr's.
	responseAttrs := map[string]string{}
	for name, v := range o.ResponseOverrides {
		if name != "Content-Type" {
			responseAttrs[name] = v
		}
	}
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		v := attrs[name]
		switch hdr := s.attrHeaders[name]; {
		case hdr != "":
			if _, set := responseAttrs[hdr]; set {
				continue
			}
			val := string(bytes.TrimRight(v, "\x00"))
			if name == meta.AttrContentEnc {
				val = withoutAWSChunked(val)
				if val == "" {
					continue
				}
			}
			responseAttrs[hdr] = val
		case name == meta.AttrContentType:
			// end_header sends the type as a C string, so to its first NUL
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L633-L635 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L638-L640 at v20.2.4).
			if !typed {
				contentType, typed = rgwtext.CString(string(v)), true
			}
		case name == attrSLOIndicator:
			h.Add("X-Object-Meta-Static-Large-Object", "True")
		case strings.HasPrefix(name, meta.AttrMetaPrefix):
			addHeader(h, strings.TrimPrefix(name, meta.AttrPrefix), sanitizedHdrval(v))
		case name == tags.Attr:
			addHeader(h, "x-amz-tagging-count", strconv.Itoa(taggingCount(v)))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(responseAttrs)) {
		if !framingHeaders[textproto.CanonicalMIMEHeaderKey(name)] {
			addHeader(h, name, responseAttrs[name])
		}
	}
	if !typed {
		contentType = "binary/octet-stream"
	}
	addHeader(h, "Content-Type", contentType)
	return h
}

// framingHeaders are the framing and hop-by-hop headers, which net/http
// reads from the handler's headers to frame the response, a Trailer
// declaring trailers among them; a mapped attr may not set them.
var framingHeaders = map[string]bool{
	"Content-Length": true, "Transfer-Encoding": true, "Connection": true, "Trailer": true,
	"Keep-Alive": true, "Upgrade": true, "Te": true, "Proxy-Connection": true,
}

// setRestoreHeader is Tentacle's x-amz-restore
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L588-L628):
// a restore in progress, or a temporary copy's expiry, for which the object
// reports the cloud tier's storage class. It returns attrs with that class in
// place. radosgw decodes the three attrs with nothing to catch a failure,
// which ends the gateway (docs/ceph-upstream-bugs.md); rgw-go omits the
// header instead.
func (s *getObjectSink) setRestoreHeader(h http.Header, attrs map[string][]byte) map[string][]byte {
	status, ok := attrs[meta.AttrRestoreStatus]
	if !ok {
		return attrs
	}
	if len(status) == 0 {
		s.restoreUndecodable(meta.AttrRestoreStatus)
		return attrs
	}
	if meta.RestoreStatus(status[0]) == meta.RestoreAlreadyInProgress {
		addHeader(h, "x-amz-restore", `ongoing-request="true"`)
		return attrs
	}
	typ, ok := attrs[meta.AttrRestoreType]
	if !ok {
		return attrs
	}
	if len(typ) == 0 {
		s.restoreUndecodable(meta.AttrRestoreType)
		return attrs
	}
	if typ[0] != restoreTemporary {
		return attrs
	}
	var expiry time.Time
	if b, found := attrs[meta.AttrRestoreExpiryDate]; found {
		d := denc.NewDecoder(b)
		expiry = d.Time()
		if d.Err() != nil {
			s.restoreUndecodable(meta.AttrRestoreExpiryDate)
			return attrs
		}
	}
	addHeader(h, "x-amz-restore", `ongoing-request="false", expiry-date="`+httpDate(expiry)+`"`)
	class, ok := attrs[meta.AttrCloudTierStorageClass]
	if !ok {
		return attrs
	}
	attrs = maps.Clone(attrs)
	attrs[meta.AttrStorageClass] = class
	return attrs
}

// restoreTemporary is rgw::sal::RGWRestoreType::Temporary
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_sal.h#L178-L182).
const restoreTemporary = 1

func (s *getObjectSink) restoreUndecodable(attr string) {
	s.undecodable = append(s.undecodable, attr)
}

// contentRange is dump_range
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L757-L778 at v19.2.6):
// the bytes served of the size the range resolved against, or for a read by
// partNumber their place in the whole object.
func contentRange(o *op.GetObject) string {
	if p := o.PartRange; p != nil {
		return fmt.Sprintf("bytes %d-%d/%d", p.Offset, p.Offset+o.Length-1, p.ObjSize)
	}
	if o.ObjSize == 0 {
		return "bytes */0"
	}
	return fmt.Sprintf("bytes %d-%d/%d", o.Offset, o.Offset+o.Length-1, o.ObjSize)
}

// httpDate is dump_time_header_impl
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L445-L459 at v19.2.6):
// whole seconds under gmtime. The zero time is radosgw's unset real_time, the
// epoch.
func httpDate(t time.Time) string {
	if t.IsZero() {
		t = time.Unix(0, 0)
	}
	return t.UTC().Format(http.TimeFormat)
}

// setETag is dump_etag over the ETag attr
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L413-L426 at v19.2.6):
// quoted, up to its first NUL as dump_header_quoted's snprintf copies it, and
// absent for an empty attr.
func setETag(h http.Header, attrs map[string][]byte) {
	v, ok := attrs[meta.AttrETag]
	if !ok || len(v) == 0 {
		return
	}
	addHeader(h, "ETag", `"`+rgwtext.CString(string(v))+`"`)
}

// sanitizedHdrval is rgw_sanitized_hdrval
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.h#L29-L47 at v19.2.6),
// what dump_header sends for an attr: its bytes less one trailing NUL.
func sanitizedHdrval(v []byte) string {
	return string(bytes.TrimSuffix(v, []byte{0}))
}

// withoutAWSChunked is content_encoding_without_aws_chunked
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L361-L378;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L372-L389):
// the parts other than aws-chunked, joined with ", ". ceph::split takes ", "
// as a set of delimiters and skips empty parts
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/split.h#L32-L38 at v19.2.6
// and v20.2.4).
func withoutAWSChunked(v string) string {
	var kept []string
	for _, part := range strings.FieldsFunc(v, func(r rune) bool { return r == ',' || r == ' ' }) {
		if part != "aws-chunked" {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, ", ")
}

// setReplicationHeaders is send_response_data's replication block
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L470-L493;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L505-L528):
// the status as stored, each zone of a trace that decodes, and the
// replication time when it decodes.
func setReplicationHeaders(h http.Header, attrs map[string][]byte) {
	if v, ok := attrs[meta.AttrReplicationStatus]; ok {
		addHeader(h, "x-amz-replication-status", sanitizedHdrval(v))
	}
	if v, ok := attrs[meta.AttrReplicationTrace]; ok {
		// rgw_zone_set_entry encodes as the string to_str gives, which
		// from_str and to_str carry through unchanged
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.cc#L14-L47).
		d := denc.NewDecoder(v)
		zones := denc.DecodeSlice(d, func(d *denc.Decoder) string { return d.String() })
		if d.Err() == nil {
			for _, z := range zones {
				addHeader(h, "x-rgw-replicated-from", z)
			}
		}
	}
	if v, ok := attrs[meta.AttrReplicatedAt]; ok {
		d := denc.NewDecoder(v)
		t := d.Time()
		if d.Err() == nil {
			addHeader(h, "x-rgw-replicated-at", httpDate(t))
		}
	}
}

// taggingCount is the x-amz-tagging-count send_response_data writes
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L586-L594;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L703-L711):
// RGWObjTags::count after decode, whose failure it ignores. When the binary
// form fails, decode reads the attr as the text older objects store and keeps
// every tag it added before the text failed
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_tag.h#L32-L62,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_tag.cc#L36-L57).
func taggingCount(b []byte) int {
	d := denc.NewDecoder(b)
	if set := tags.Decode(d); d.Err() == nil {
		return set.Len()
	}
	text := string(bytes.TrimRight(b, "\x00"))
	if text == "" {
		return 0
	}
	// set_from_string stops at the first item check_and_add_tag refuses, and
	// it refuses every item past MaxObjectTags tags.
	items := strings.Split(text, "&")
	n := 0
	for k := 1; k <= min(len(items), tags.MaxObjectTags+1); k++ {
		set, err := tags.ParseHeader(strings.Join(items[:k], "&"), tags.MaxObjectTags)
		if err != nil {
			break
		}
		n = set.Len()
	}
	return n
}

// attrHeadersFor is rgw_to_http_attrs as rgw_rest_init builds it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L185-L209 at v19.2.6):
// attrHeaders, plus each name rgw_extended_http_attrs lists, its
// attr lowercased with dashes as underscores and its header
// camel-cased with underscores as dashes.
func attrHeadersFor(conf *cephconf.Options) map[string]string {
	if conf == nil {
		return attrHeaders
	}
	names, err := conf.List("rgw_extended_http_attrs")
	if err != nil || len(names) == 0 {
		return attrHeaders
	}
	m := maps.Clone(attrHeaders)
	for _, n := range names {
		m[meta.AttrPrefix+lowercaseUnderscore(n)] = camelcaseDash(n)
	}
	return m
}

// lowercaseUnderscore is lowercase_underscore_http_attr
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L141-L157 at v19.2.6).
func lowercaseUnderscore(s string) string {
	b := []byte(s)
	for i, c := range b {
		if c == '-' {
			b[i] = '_'
		} else {
			b[i] = lowerASCII(c)
		}
	}
	return string(b)
}

// camelcaseDash is camelcase_dash_http_attr with convert2dash
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L2226-L2251 at v19.2.6):
// each separator a dash, and each word capitalized.
func camelcaseDash(s string) string {
	b := []byte(s)
	sep := true
	for i, c := range b {
		switch {
		case c == '_' || c == '-':
			b[i], sep = '-', true
		case sep:
			b[i], sep = upperASCII(c), false
		default:
			b[i] = lowerASCII(c)
		}
	}
	return string(b)
}

func upperASCII(c byte) byte {
	if 'a' <= c && c <= 'z' {
		return c - 'a' + 'A'
	}
	return c
}

// parseInt is strict_strtol
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/strtol.cc#L42-L73 at v19.2.6
// and v20.2.4) in base 10 with radosgw's messages: strict_strtoll's checks,
// a conversion that stops short of the end before an ERANGE, then the int
// range. rgwtext.StrictStrtoll makes the same checks but does not say which
// failed, which the messages need.
func parseInt(s string) (int, error) {
	v, end, erange := rgwtext.Strtoll(s)
	switch {
	case end == 0 || end != len(s):
		return 0, fmt.Errorf("Expected option value to be integer, got '%s'", s) //nolint:staticcheck // radosgw's message
	case erange || v < math.MinInt32 || v > math.MaxInt32:
		return 0, fmt.Errorf("The option value '%s' seems to be invalid", s) //nolint:staticcheck // radosgw's message
	}
	return int(v), nil
}
