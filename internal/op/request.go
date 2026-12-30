package op

import (
	"cmp"
	"context"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// Scope is the resource level a request addresses.
type Scope uint8

// The scopes, from the URL: no bucket, a bucket, a bucket and an object; and
// the two FromRADOS distinguishes for metadata ops.
const (
	ScopeService Scope = iota
	ScopeBucket
	ScopeObject
	ScopeUser
	ScopeUpload
)

// Request is the protocol-neutral request the ops see. The protocol layer
// fills everything above Identity from the HTTP request, auth fills Identity
// and AuthRoute, and the ops fill the rest.
type Request struct {
	// ID is radosgw's transaction id, the x-amz-request-id.
	ID   string
	Time time.Time

	Method string
	// Host is the Host header without its port, lowercased; "" when absent.
	Host string
	// HTTPHost is the Host header as the client sent it, its case and port
	// kept, radosgw's HTTP_HOST; nil for a request that sent none.
	HTTPHost *string
	// Domain is the configured name the Host matched, as cut from the Host,
	// "" when it matched none: what RGWREST::preprocess sets s->info.domain
	// to before it falls back to rgw_dns_name. With s3website enabled, a
	// website name the Host is in takes the place of an S3 name.
	Domain string
	// Website is preprocess's RGW_REST_WEBSITE flag, with which S3's handler
	// serves the request as the website endpoint
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5290-L5307 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5820-L5837 at v20.2.4).
	Website bool
	// WebsiteErrorDoc marks the read of a website's error document, which
	// serve_errordoc makes for the request's own error without
	// verify_cors_match
	// (https://github.com/ceph/ceph/blob/292995374d9/src/rgw/rgw_rest_s3.cc#L6366-L6438 at 292995374d9),
	// so Run's CORS origin check passes it.
	WebsiteErrorDoc bool
	// Path is the request path decoded once; RawPath is as the client sent it,
	// which SigV4 canonicalizes.
	Path    string
	RawPath string
	// Query holds the decoded query; a key containing "X-Amz-" is lowercased
	// except for its dashes, as RGWHTTPArgs::parse does.
	Query    url.Values
	RawQuery string
	Header   http.Header
	// Body is the request body; auth may replace it with a chunk-verifying reader.
	Body io.Reader
	// Trailers are the trailers of the aws-chunked payload Body reads, which
	// auth sets with Body (AuthResult.Trailers); nil for a payload that keeps
	// none.
	Trailers Trailers
	// BodySHA256 is AuthResult.BodySHA256, for RefuseUnreadBody.
	BodySHA256 *string
	// ContentLength is the declared length, -1 when unknown. For an aws-chunked
	// payload it is what the payload decodes to, by its
	// x-amz-decoded-content-length.
	ContentLength int64
	// NoLength is that the request was sent with neither a Content-Length nor
	// a chunked Transfer-Encoding, whatever its payload says it decodes to.
	NoLength bool
	// RemoteAddr is the client's address as net/http gives it, host and port.
	// radosgw's REMOTE_ADDR is the address alone
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_client.cc#L92 at v19.2.6
	// and v20.2.4), so consumers take the address through one shared helper
	// that strips the port, never from this string directly.
	RemoteAddr string
	Referer    string
	TLS        bool
	// TLSVersion is the version the connection negotiated, crypto/tls's
	// constant for it, 0 without TLS.
	TLSVersion uint16

	// Tenant is the bucket's tenant: explicit from "tenant:bucket" in the URL,
	// otherwise the identity's tenant once auth has run. "" is the default tenant.
	Tenant string
	// Bucket is "" for service scope.
	Bucket string
	// Object has an empty Name for service and bucket scope; Instance carries
	// the versionId query parameter.
	Object meta.ObjKey
	// SrcTenant and SrcBucket are radosgw's src_tenant_name and
	// src_bucket_name: the bucket of the x-amz-copy-source that
	// RGWHandler_REST_S3::init parses, which postauth_init resolves under
	// the identity's tenant once auth has run. SrcBucket is "" when the
	// request names none.
	SrcTenant, SrcBucket string

	Identity Identity
	// MFAVerified is radosgw's s->mfa_verified
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1376 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L1420 at v20.2.4):
	// that the request's x-amz-mfa named a device of the requester and its
	// current code
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5026-L5029 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5556-L5559 at v20.2.4).
	// The S3 handler's PostAuthInit sets it through Env.MFA.
	MFAVerified bool
	// MFAPresent is that the request carried x-amz-mfa, whether or not it
	// verified, as postauth_init finds it in the request's env. The S3
	// handler's PostAuthInit sets it.
	MFAPresent bool
	// AuthRoute is AuthResult.Route, which says what of the query a read
	// may take.
	AuthRoute AuthRoute
	// FormSigV4 is AuthResult.FormSigV4: a browser upload's form signed by
	// Signature Version 4.
	FormSigV4 bool
	// SignedAt is AuthResult.SignedAt, which s3:signatureAge counts from. A
	// POST object clears it for a form whose signed policy does not fix the
	// time, so that a form without one has an age that cannot be told.
	SignedAt *time.Time
	Env      *Env

	// BucketRec and ObjState are loaded by the op's Init.
	BucketRec *BucketRecord
	ObjState  *ObjectState
	// List is set by a bucket listing once it has read its parameters, before
	// it authorizes; nil for every other request.
	List *ListConditions
	// Lock is set by a request that sets an object lock, from the parse
	// whose result it stores, before it authorizes; nil for every other
	// request and for one whose lock did not parse.
	Lock *LockConditions
	// ReadCreate reads a CreateBucket's document for the s3:CreateBucket check,
	// nil for one that does not read or parse, whose location constraint cannot
	// be told. The authorizer calls it only where a policy asks for the
	// constraint, so that any other refusal is answered with the body unread, as
	// radosgw answers it, and keeps the answer in Create.
	ReadCreate func() *CreateConditions
	Create     *CreateConditions
	// CryptAttrs is radosgw's crypt_attribute_map as it stands when
	// verify_permission reads it, each x-amz-server-side-encryption name with
	// its value: the settings the write takes from its request and, for a
	// PutObject, whose get_params runs before the check, those its bucket's
	// default fills (Encryption.CryptAttrs). A part's get_params fills them
	// too, and rgw-go leaves them out, as a part takes no encryption from the
	// default (docs/differences.md, "A part's encryption condition keys leave
	// out the bucket's default encryption"). The IAM environment's encryption
	// keys are taken from it, and from the request's headers and query when it
	// is nil, as it is for a write that names nothing and for those that do not
	// set it.
	CryptAttrs map[string]string
	// PostForm is set by a POST object once it has read its form, before it
	// authorizes; nil for every other request.
	PostForm *PostFormConditions
	// Tags is set, before it authorizes, by an op whose request sets tags
	// elsewhere than in its x-amz-tagging header or its form, or sets none
	// whatever they hold; nil for every other request.
	Tags *TagConditions
	// CopySource is set by a CopyObject and an UploadPartCopy before they
	// authorize, the source they read; nil for every other request.
	CopySource *CopySource
	// Redirect is s->redirect
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1291 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L1334 at v20.2.4):
	// the Location a website request's redirect answers with, "" for every
	// other request. radosgw sets it in three places: retarget, where the
	// bucket's website configuration redirects the request
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5428 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5954 at v20.2.4);
	// the website GetObject's send_response_data, from the object's
	// x-amz-website-redirect-location
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L279 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L276 at v20.2.4);
	// and the website error handler, where a routing rule matches the error
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5559-L5560 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6085-L6086 at v20.2.4).
	Redirect string
	// cors is BucketCORS's last decode.
	cors corsDecode
	// TagWarnings bounds the warnings the authorizer logs for this request's
	// checks whose tags cannot be read; nil bounds none. DeleteObjects, which
	// makes a check for each key of its body, sets it.
	TagWarnings *WarnLimit
	// StatForTags, when set, reads the version whose tags a check of a delete
	// evaluates, in place of the authorizer's own stat of the key. The
	// authorizer calls it at most once a check, and only when a policy in play
	// names an object's tag, so a delete that sets it, on the copy of the
	// request it checks (deleteCheck), learns from the call that tags decide.
	StatForTags func(context.Context) (*ObjectState, error)
	// PolicyBudget is what matching the request's policies may cost, which all
	// the authorizer's checks for the request share, those of copies of it too.
	// Run sets it.
	PolicyBudget *policy.Budget
	// parsed are the policies the checks of the op Run is driving have parsed,
	// which copies of the request share. Run sets it anew for each op.
	parsed *parsedPolicies
	// heads are the states the op read with PrefetchObject, whose Head Run
	// gives back once the op is over (prefetchObject).
	heads []*ObjectState

	// Status and the byte counters are filled by the protocol layer as the
	// response goes out, for Complete, metrics and the usage log.
	Status   int
	BytesIn  int64
	BytesOut int64
}

// WarnLimit lets a request's first few warnings of one kind through and
// counts the rest. It is safe for concurrent use.
type WarnLimit struct {
	limit int64
	seen  atomic.Int64
}

// NewWarnLimit returns a WarnLimit that lets limit warnings through.
func NewWarnLimit(limit int) *WarnLimit { return &WarnLimit{limit: int64(limit)} }

// Allow counts a warning and reports whether to log it; a nil l always does.
func (l *WarnLimit) Allow() bool { return l == nil || l.seen.Add(1) <= l.limit }

// Refused is how many warnings Allow has not let through, none for a nil l.
func (l *WarnLimit) Refused() int {
	if l == nil {
		return 0
	}
	return int(max(l.seen.Load()-l.limit, 0))
}

// ListConditions are the listing parameters RGWListBucket::verify_permission
// adds to the IAM environment once get_params has read them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3033-L3045 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3267-L3279 at v20.2.4):
// s3:prefix and s3:delimiter when not empty, and s3:max-keys always, the
// count the listing returns at most, after parse_value_and_bound has bounded
// it.
type ListConditions struct {
	Prefix    string
	Delimiter string
	MaxKeys   int
}

// CreateConditions are what a CreateBucket's document asks for that the IAM
// environment holds for a Deny (docs/differences.md, "A Deny reads the
// condition keys Amazon S3 sets").
type CreateConditions struct {
	// LocationConstraint is CreateBucket.LocationConstraint, the zonegroup the
	// document names, "" for none.
	LocationConstraint string
}

// LockConditions are the object lock a request sets, which the IAM
// environment's object-lock keys are taken from: a write's object-lock
// headers, or PutObjectRetention's or PutObjectLegalHold's document. radosgw
// adds none of those keys (docs/ceph-upstream-bugs.md, "radosgw sets none of
// the object-lock condition keys").
type LockConditions struct {
	// Retention is the retention the request sets, nil for none.
	Retention *meta.ObjectRetention
	// LegalHold is the legal hold the request sets, nil for none.
	LegalHold *meta.ObjectLegalHold
}

// PostFormConditions are what a POST object's form sets of the object, which
// the IAM environment's keys for the ACL, the tags and the storage class are
// taken from. A form's write is judged by these alone: the headers and the
// query string that carry the same settings for another write set nothing
// here, and no signature covers them.
type PostFormConditions struct {
	// CannedACL is the acl field, "" for none.
	CannedACL string
	// StorageClass is the x-amz-storage-class field, "" for none.
	StorageClass string
	// Tags is the tagging field's tag set, nil without the field.
	Tags *tags.Set
}

// CopySource is a copy's source as the copy decodes it: Tenant is the
// requester's where x-amz-copy-source names none, and Key.Instance is the version
// it names, "" for none.
type CopySource struct {
	Tenant, Bucket string
	Key            meta.ObjKey
	// JudgeAgain is set by the authorizer where a policy reads the source and the
	// request names no version of it: the version read decides, so the op has the
	// destination authorized again once it has read the source (found).
	JudgeAgain bool
	// version is the version the op found, "" before.
	version string
}

// ReadVersion is the version the copy reads, "null" for one without an id: the one
// the request names, or the current one once the op has found it, "" until then.
func (s *CopySource) ReadVersion() string { return cmp.Or(s.Key.Instance, s.version) }

// found records st, the source as the op read it, and returns whether the
// destination is to be authorized again.
func (s *CopySource) found(st *ObjectState) bool {
	s.version = cmp.Or(st.Key.Instance, "null")
	return s.JudgeAgain
}

// TagConditions are the tags a request sets, which the IAM environment's
// s3:RequestObjectTag keys are taken from.
type TagConditions struct {
	// Set is the tags, nil for none.
	Set *tags.Set
	// Unknown is that the request sets tags that cannot be told, as those of a
	// document that does not parse. A Deny on any of them holds.
	Unknown bool
	// Read, when set, finds the tags, and whether they can be told. The
	// authorizer calls it at most once, in
	// place of taking Set as it is, and only where the tags decide a check: a
	// policy asks for them, and one set of them or another would have the
	// request allowed. So a request that is refused whatever its tags are is
	// refused before they are looked for.
	Read func() (set *tags.Set, known bool)
}

// HeaderValue is a request header as radosgw's RGWEnv holds it: beast sets
// one variable per header field in arrival order, so the last of a repeated
// header is the one radosgw sees
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_client.cc#L36-L65,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_env.cc#L22-L25 at v19.2.6
// and v20.2.4). A header present with an empty value is present.
func HeaderValue(h http.Header, name string) (string, bool) {
	vs := h.Values(name)
	if len(vs) == 0 {
		return "", false
	}
	return vs[len(vs)-1], true
}

// CopySourceBucket is the bucket RGWCopyObj::parse_copy_location reads from
// an x-amz-copy-source value
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5329-L5374 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5895-L5940 at v20.2.4):
// the value up to its first "?", less one leading "/", decoded, then split
// at its first "/". It is false where parse_copy_location fails, an empty
// value or a missing or empty key, which init answers with 400 before
// authentication.
func CopySourceBucket(v string) (string, bool) {
	name, _, _ := strings.Cut(v, "?")
	if name == "" {
		return "", false
	}
	bucket, key, ok := strings.Cut(rgwtext.URLDecode(strings.TrimPrefix(name, "/"), false), "/")
	if !ok || key == "" {
		return "", false
	}
	return bucket, true
}

// CopyTaggingDirective reads a CopyObject's x-amz-tagging-directive, which
// radosgw does not read (docs/ceph-upstream-bugs.md, "radosgw's CopyObject
// ignores x-amz-tagging-directive"): replace is REPLACE, which has the copy
// store its x-amz-tagging header's tags, and an absent header is COPY, which
// keeps its source's. A value is read as get_params reads
// x-amz-metadata-directive, up to a NUL and in any case
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3555-L3567 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3805-L3817 at v20.2.4),
// and valid is false for any other value. The copy and its authorization
// both read the directive here, so that the tags its checks judge are the
// tags it stores.
func CopyTaggingDirective(h http.Header) (replace, valid bool) {
	d, ok := HeaderValue(h, "X-Amz-Tagging-Directive")
	if !ok {
		return false, true
	}
	switch d = rgwtext.CString(d); {
	case strings.EqualFold(d, "COPY"):
		return false, true
	case strings.EqualFold(d, "REPLACE"):
		return true, true
	}
	return false, false
}

// Scope reports the resource level the request addresses.
func (r *Request) Scope() Scope {
	switch {
	case r.Bucket == "":
		return ScopeService
	case r.Object.Name == "":
		return ScopeBucket
	default:
		return ScopeObject
	}
}
