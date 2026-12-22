package s3

import (
	"context"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/vhost"
)

// Config is what the handler needs from Ceph configuration.
type Config struct {
	// DNSNames are rgw_dns_name's entries plus the zonegroup's hostnames;
	// empty, with WebsiteNames, means path-style addressing only.
	DNSNames []string
	// WebsiteNames are rgw_dns_s3website_name, taken whole, plus the
	// zonegroup's hostnames_s3website (vhost.Names.Website).
	WebsiteNames []string
	// Website and WebsiteFirst are cephconf.APIs's: s3website enabled, and
	// ranked above s3. WebsiteFirst counts only with Website, as preprocess
	// checks both.
	Website      bool
	WebsiteFirst bool
	// MaxConcurrent is rgw_max_concurrent_requests; 0 means unlimited.
	MaxConcurrent int
	// InFlight is the count of requests MaxConcurrent caps, which the admin
	// handler shares, as radosgw's frontend throttles every request through
	// one scheduler; nil gives the handler a count of its own.
	InFlight *atomic.Int64
	// TransIDSuffix is op.TransIDSuffix(instance id, zone name).
	TransIDSuffix string
	// ServerHeader is the Server header value, "Ceph Object Gateway (<release>)".
	ServerHeader string
}

// Parsed is a request after Host, path and query are parsed, before auth.
type Parsed struct {
	Req *op.Request
	// ExplicitTenant is set when the URL named "tenant:bucket"; otherwise the
	// tenant is the identity's once auth has run.
	ExplicitTenant bool
}

// maxObjectNameLen is RGWHandler_REST's MAX_OBJ_NAME_LEN
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.h#L556 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.h#L568 at v20.2.4).
const maxObjectNameLen = 1024

// ParseRequest parses Host, path and query once, in RGWREST::preprocess and
// RGWHandler_REST_S3::init_from_header's order. The path and query are the
// request target as vhost.RequestTarget splits it, the split SigV2 and SigV4
// sign, never net/http's parse of it. Errors are op.Error values,
// the two radosgw answers before authentication: InvalidRequest for a NUL in
// the path and MethodNotAllowed for a method no S3 op serves. The tenant,
// bucket and object names are PostAuthInit's to check. A bucket token with
// nothing after its first colon names no bucket; it stays whole in
// Req.Bucket, unsplit, so the request keeps the scope radosgw dispatches it
// at, and PostAuthInit rejects it.
func ParseRequest(req *http.Request, cfg Config, now time.Time) (Parsed, error) {
	host := vhost.Hostname(req.Host)
	target := vhost.Resolve(host, cfg.HostNames())
	// With s3website enabled and ranked above s3 every request is a website
	// one, as at v20.2.4
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2162-L2168
	// and
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2193-L2198);
	// v19.2.7 flags only one with a Host
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L2150-L2156),
	// and rgw-go takes v20.2.4's rule on both releases (docs/differences.md,
	// "On Squid, a request with no Host is a website request when s3website
	// outranks s3").
	website := target.Website || cfg.Website && cfg.WebsiteFirst
	rawPath, rawQuery := vhost.RequestTarget(req)
	uri := DecodedURI(req, cfg.HostNames())
	if strings.IndexByte(uri, 0) >= 0 {
		return Parsed{}, op.ErrInvalidRequest // ERR_ZERO_IN_URL
	}
	if !knownMethod(req.Method) {
		return Parsed{}, op.ErrMethodNotAllowed
	}

	query := parseArgs(rawQuery)
	r := &op.Request{
		Time:          now,
		Method:        req.Method,
		Host:          strings.ToLower(host),
		HTTPHost:      httpHost(req),
		Domain:        target.Domain,
		Website:       website,
		Path:          rgwtext.URLDecode(rawPath, false),
		RawPath:       rawPath,
		Query:         query,
		RawQuery:      rawQuery,
		Header:        req.Header,
		Body:          req.Body,
		ContentLength: req.ContentLength,
		RemoteAddr:    req.RemoteAddr,
		Referer:       req.Referer(),
		TLS:           req.TLS != nil,
	}
	p := Parsed{Req: r}

	token, object := splitURI(uri)
	if token == "" {
		return p, nil
	}
	r.Bucket = token
	// rgw_parse_url_bucket: "tenant:bucket" splits at the first colon, and
	// ":bucket" names the legacy tenant explicitly.
	if tenant, bucket, ok := strings.Cut(token, ":"); ok && bucket != "" {
		r.Tenant, r.Bucket = tenant, bucket
		p.ExplicitTenant = true
	}
	if object != "" {
		r.Object = meta.ObjKey{Name: object, Instance: query.Get("versionId")}
	}
	return p, nil
}

// httpHost is the Host header beast files as HTTP_HOST, nil when the request
// sent none. net/http refuses an HTTP/1.1 request without one, so an empty
// Host is one sent empty there, and on HTTP/1.0 is taken for none.
func httpHost(req *http.Request) *string {
	if req.Host == "" && !req.ProtoAtLeast(1, 1) {
		return nil
	}
	return &req.Host
}

// DecodedURI is decoded_uri, the path radosgw picks a request's API and
// bucket by: url_decode of request_uri as preprocess leaves it, the target's
// path with a bucket the Host names under names in front
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L2154-L2161
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L2182 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2171-L2178
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2204 at v20.2.4).
// The path is the one SigV2 and SigV4 sign, so a request is routed on the
// path it is authenticated for. It is not net/http's URL path for an
// absolute-form target: get_abs_path takes the path from the first '/' after
// the authority, in the query if that is where it lies, and keeps a target
// of another scheme whole, which names no bucket.
func DecodedURI(req *http.Request, names vhost.Names) string {
	return rgwtext.URLDecode(hostedURI(req, names), false)
}

// MalformedPath reports whether the URI DecodedURI decodes, the target's
// path with a bucket the Host names in front, holds a '%' without two hex
// digits after it. net/http refuses one with 400 in an origin-form or
// absolute-form path, but checks neither a path radosgw takes from the
// query or keeps whole, as in `http://h?x=/b/%zz`, nor the Host. At a bad
// hex digit url_decode would empty the whole URI, the Host's bucket
// included, while SigV4 signs that bucket in the Host and the path as "/",
// the bucket's root; a malformed escape in the bucket itself serves another
// bucket or none (docs/differences.md).
func MalformedPath(req *http.Request, names vhost.Names) bool {
	_, err := url.PathUnescape(hostedURI(req, names))
	return err != nil
}

// AmbiguousQuery reports whether SigV4's canonical query and the argument
// parsers can read raw, a query as vhost.RequestTarget splits it, as different
// arguments. The canonical query splits a token at its first '=' and decodes
// the name and the value apart; the parsers decode the token whole and split
// what that gives. A signature would then cover other arguments than the ones
// served, so the router refuses such a query before either reads it
// (docs/differences.md). The forms are:
//
//   - a '%' without two hex digits after it, which cuts or empties the name
//     or the value for the one reader and the whole token for the other;
//   - an escaped '=' in a token's name, where the parsers alone split;
//   - a '?' that begins the query, which the parsers alone drop;
//   - two spellings of one name the parsers fold (argName), whose order picks
//     the value and is not in the canonical query, sorted by spelling;
//   - an X-Amz-Signature in a case the parsers keep as another name, which a
//     presigned request's canonical query leaves out in every case;
//   - a value with no name beside an empty token, which the canonical query
//     skips and the parsers file as the empty name's empty value;
//   - raw white space, which the canonical query alone trims. No request line
//     carries it, so it is refused for a caller net/http does not stand
//     before.
func AmbiguousQuery(raw string) bool {
	if strings.HasPrefix(raw, "?") || strings.ContainsAny(raw, " \t\n\v\f\r") {
		return true
	}
	if _, err := url.PathUnescape(raw); err != nil {
		return true
	}
	emptyToken, unnamedValue := false, false
	var spelt map[string]string
	for token := range strings.SplitSeq(raw, "&") {
		key, val, _ := strings.Cut(token, "=")
		if key == "" {
			emptyToken = emptyToken || token == ""
			unnamedValue = unnamedValue || val != ""
			continue
		}
		name := rgwtext.URLDecode(key, true)
		if strings.Contains(name, "=") {
			return true
		}
		if !strings.Contains(lowerASCIIString(name), "x-amz-") {
			continue // argName keeps it, and folds no other name into it
		}
		arg := argName(name)
		if lowerASCIIString(key) == signatureArg && arg != signatureArg {
			return true
		}
		if first, seen := spelt[arg]; seen && first != name {
			return true
		}
		if spelt == nil {
			spelt = map[string]string{}
		}
		spelt[arg] = name
	}
	return emptyToken && unnamedValue
}

// signatureArg is the argument that holds a presigned SigV4 request's
// signature.
const signatureArg = "x-amz-signature"

// requestURI is hostedURI under cfg's hostnames.
func requestURI(req *http.Request, cfg Config) string {
	return hostedURI(req, cfg.HostNames())
}

// hostedURI is req_info.request_uri as RGWREST::preprocess leaves it: the
// target's path as the client sent it (vhost.RequestTarget), with a bucket
// the Host names under names put in front of it.
func hostedURI(req *http.Request, names vhost.Names) string {
	path, _ := vhost.RequestTarget(req)
	if b := vhost.Resolve(vhost.Hostname(req.Host), names).Bucket; b != "" {
		return withHostBucket(b, path)
	}
	return path
}

// HostNames are the hostnames RGWREST::preprocess finds a Host in. preprocess
// reads the Host once, into the request_uri that routing, the admin API's
// manager lookup and SigV2's canonical resource all read, so every reader of
// a request's Host takes these names to name the bucket radosgw names.
func (c Config) HostNames() vhost.Names {
	return vhost.Names{S3: c.DNSNames, Website: c.WebsiteNames, WebsiteAPI: c.Website}
}

// withHostBucket is preprocess's "/" and bucket b in front of uri, with a
// "/" between them unless uri starts with one.
func withHostBucket(b, uri string) string {
	sep := "/"
	if strings.HasPrefix(uri, "/") {
		sep = ""
	}
	return "/" + b + sep + uri
}

// PostAuthInit finishes parsing once the request is authenticated, as
// RGWHandler_REST_S3::postauth_init does, which radosgw runs after get_op's
// MethodNotAllowed and verify_requester
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_process.cc#L325-L365 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L327-L367 at v20.2.4).
// It gives p.Req.Tenant the authenticated identity's tenant,
// p.Req.Identity.Tenant, unless the URL named a tenant. It returns
// postauth_init's errors in that function's order
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4961-L5002 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5521-L5562 at v20.2.4):
// InvalidBucketName for a bucket token with nothing after its first colon,
// InvalidTenantName for a tenant of anything but letters, digits and
// underscores, InvalidObjectName for an object name over 1024 bytes or not
// valid UTF-8, then the bucket and tenant checks again for the copy source
// RGWHandler_REST_S3::init parsed, whatever the method, whose tenant and
// bucket it gives to p.Req.SrcTenant and p.Req.SrcBucket. radosgw makes none
// of these checks earlier: init's own tenant and object checks read what
// postauth_init has not yet set, so they pass.
//
// Once they pass it checks x-amz-mfa, as postauth_init does last, whatever
// the op
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L5026-L5031 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5556-L5561 at v20.2.4),
// and sets p.Req.MFAVerified when the verifier in p.Req.Env verifies it
// (verifyMFA), and p.Req.MFAPresent when the request carries it at all.
// Nothing about MFA fails the request: an op that needs a verified code
// refuses one without it.
func PostAuthInit(ctx context.Context, p Parsed) error {
	r := p.Req
	authTenant := r.Identity.Tenant
	if !p.ExplicitTenant {
		// rgw_parse_url_bucket on the token ParseRequest left unsplit.
		r.Tenant = authTenant
		if tenant, bucket, ok := strings.Cut(r.Bucket, ":"); ok {
			if bucket == "" {
				return op.ErrInvalidBucketName
			}
			r.Tenant, r.Bucket = tenant, bucket
		}
	}
	if !validTenantName(r.Tenant) {
		return op.ErrInvalidTenantName
	}
	if r.Bucket != "" && r.Object.Name != "" && !validObjectName(r.Object.Name) {
		return op.ErrInvalidObjectName
	}
	if v, ok := copySource(r); ok {
		if src, parsed := op.CopySourceBucket(v); parsed && src != "" {
			tenant, bucket := authTenant, src
			if t, b, found := strings.Cut(src, ":"); found {
				if b == "" {
					return op.ErrInvalidBucketName
				}
				tenant, bucket = t, b
			}
			if !validTenantName(tenant) {
				return op.ErrInvalidTenantName
			}
			r.SrcTenant, r.SrcBucket = tenant, bucket
		}
	}
	verifyMFA(ctx, r)
	return nil
}

// verifyMFA sets r.MFAPresent when r carries x-amz-mfa, whatever its value,
// and r.MFAVerified when that value names one of the requester's devices
// and its current code, as r.Env.MFA checks them. The
// value splits as RadosUser::verify_mfa splits it, get_str_vec(mfa_str, " ",
// params), at runs of spaces alone, so a tab is part of a field and no field
// is empty
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L287-L296 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L304-L313 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.7/src/include/str_list.h#L15-L24 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/include/str_list.h#L14-L23 at v20.2.4).
// Only a value of exactly two fields, the serial and the code, reaches the
// verifier, as verify_mfa answers any other EINVAL before it checks: a
// field handed on as the code would count toward the device's checks.
//
// No code is checked for an identity granted on its key's id alone
// (op.Identity.Unverified). Its sender has shown nothing of the key's
// secret, yet each check counts against the key user's device, which takes
// five in a step before it refuses every code, and uses up a good code;
// radosgw checks it (docs/differences.md, "A preflight's x-amz-mfa is not
// checked").
//
// Nothing holding the value is logged: its code verifies until a check
// uses it or its window passes. A check that could not run leaves the
// request unverified and is logged by the verifier's error, which names the
// device and not the code, at warn, or at debug once the request's context
// has ended.
func verifyMFA(ctx context.Context, r *op.Request) {
	v, ok := op.HeaderValue(r.Header, "X-Amz-Mfa")
	r.MFAPresent = ok
	if !ok || r.Identity.Unverified || r.Env == nil || r.Env.MFA == nil {
		return
	}
	serial, pin, ok := mfaFields(v)
	if !ok {
		slog.DebugContext(ctx, "x-amz-mfa not checked: it is not a serial and a code")
		return
	}
	verified, err := r.Env.MFA.VerifyMFA(ctx, r.Identity.User, serial, pin)
	if err != nil {
		// A client that goes away ends its check, and a warning then would be
		// one any client could make at will.
		level := slog.LevelWarn
		if ctx.Err() != nil {
			level = slog.LevelDebug
		}
		slog.Log(ctx, level, "x-amz-mfa check failed", slog.Any("error", err))
		return
	}
	r.MFAVerified = verified
}

// mfaFields is the serial and the code get_str_vec(v, " ") splits v into,
// and false when it does not split into exactly two fields.
func mfaFields(v string) (serial, pin string, ok bool) {
	var f [2]string
	n := 0
	for field := range strings.FieldsFuncSeq(v, func(c rune) bool { return c == ' ' }) {
		if n == len(f) {
			return "", "", false
		}
		f[n] = field
		n++
	}
	return f[0], f[1], n == len(f)
}

// validObjectName is RGWHandler_REST::validate_object_name
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1846-L1859 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1850-L1863 at v20.2.4):
// at most 1024 bytes, of UTF-8 as check_utf8 accepts it, which is what
// utf8.ValidString accepts.
func validObjectName(name string) bool {
	return len(name) <= maxObjectNameLen && utf8.ValidString(name)
}

// copySource is the x-amz-copy-source value RGWHandler_REST_S3::init parses
// into init_state.src_bucket: the last such header, as RGWEnv::set keeps the
// last, when neither x-amz-copy-source-range nor uploadId is present
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5026-L5041 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5586-L5601 at v20.2.4).
func copySource(r *op.Request) (string, bool) {
	v, ok := op.HeaderValue(r.Header, "X-Amz-Copy-Source")
	if _, ranged := op.HeaderValue(r.Header, "X-Amz-Copy-Source-Range"); !ok || ranged || r.Query.Has("uploadId") {
		return "", false
	}
	return v, true
}

// nameArgs are the query arguments whose value becomes part of a RADOS
// object name: an object's instance and a multipart upload's id.
var nameArgs = []string{"versionId", "uploadId"}

// refuseNUL is ErrInvalidArgument for a NUL in what of r becomes part of a
// RADOS object or xattr name, which go-ceph hands librados as a C string
// that ends at the NUL: any query argument's name, as an x-amz-meta-* one
// names an xattr; nameArgs' values; and the tenant, bucket, key or versionId
// of the copy source the ops read, as either parser reads it. radosgw checks
// only the path for a NUL and keeps one anywhere else in the name, which
// librados's C++ API takes whole (docs/differences.md).
func refuseNUL(r *op.Request) error {
	for name := range r.Query {
		if strings.IndexByte(name, 0) >= 0 {
			return fmt.Errorf("%w: a NUL in a query argument's name", op.ErrInvalidArgument)
		}
	}
	for _, name := range nameArgs {
		if strings.IndexByte(r.Query.Get(name), 0) >= 0 {
			return fmt.Errorf("%w: a NUL in %s", op.ErrInvalidArgument, name)
		}
	}
	v, ok := op.HeaderValue(r.Header, "X-Amz-Copy-Source")
	if !ok {
		return nil
	}
	for _, parse := range []func(v, defaultTenant string) (string, string, meta.ObjKey, bool){parseCopySource, partCopySource} {
		tenant, bucket, key, _ := parse(v, "")
		if strings.IndexByte(tenant+bucket+key.Name+key.Instance, 0) >= 0 {
			return fmt.Errorf("%w: a NUL in x-amz-copy-source", op.ErrInvalidArgument)
		}
	}
	return nil
}

// knownMethod reports whether op_from_method maps method to an op the S3
// handlers serve. COPY maps to one only Swift's handlers serve.
func knownMethod(method string) bool {
	switch method {
	case http.MethodGet, http.MethodPut, http.MethodDelete, http.MethodHead,
		http.MethodPost, http.MethodOptions:
		return true
	default:
		return false
	}
}

// splitURI is init_from_header's split of the decoded URI: the first segment
// is the bucket token and the rest, slashes included, the object name. A URI
// without a leading slash or with an empty first segment names no bucket.
func splitURI(uri string) (token, object string) {
	rest, ok := strings.CutPrefix(uri, "/")
	if !ok {
		return "", ""
	}
	token, object, _ = strings.Cut(rest, "/")
	return token, object
}

// validTenantName is rgw_validate_tenant_name: letters, digits and
// underscores, as isalnum reads them in the C locale.
func validTenantName(tenant string) bool {
	for i := range len(tenant) {
		c := tenant[i]
		if c != '_' && !isASCIIAlnum(c) {
			return false
		}
	}
	return true
}

func isASCIIAlnum(c byte) bool {
	return '0' <= c && c <= '9' || 'a' <= c && c <= 'z' || 'A' <= c && c <= 'Z'
}

func lowerASCII(c byte) byte {
	if 'A' <= c && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}

// parseArgs is RGWHTTPArgs::parse over argPairs: a repeated name keeps its
// last value, as radosgw's val_map does, so every key holds one value.
func parseArgs(raw string) url.Values {
	args := url.Values{}
	for name, val := range argPairs(raw) {
		args[name] = []string{val}
	}
	return args
}

// argPairs is each pair of the query string raw as RGWHTTPArgs::parse reads
// it, in order: each "&"-separated pair is decoded whole and then split at
// its first "=", so an escaped "=" separates; a malformed escape empties the
// pair rather than failing the request; and a name containing "X-Amz-" has
// its ASCII letters lowercased. A repeated name yields each of its pairs.
func argPairs(raw string) iter.Seq2[string, string] {
	return func(yield func(string, string) bool) {
		if raw == "" {
			return
		}
		for pair := range strings.SplitSeq(strings.TrimPrefix(raw, "?"), "&") {
			name, val, _ := strings.Cut(rgwtext.URLDecode(pair, true), "=")
			if !yield(argName(name), val) {
				return
			}
		}
	}
}

// argName is the name RGWHTTPArgs::parse files the decoded name under: one
// holding "X-Amz-", in that case, has its ASCII letters lowered.
func argName(name string) string {
	if strings.Contains(name, "X-Amz-") {
		return lowerASCIIString(name)
	}
	return name
}

func lowerASCIIString(s string) string {
	b := []byte(s)
	for i, c := range b {
		b[i] = lowerASCII(c)
	}
	return string(b)
}
