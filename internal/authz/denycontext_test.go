package authz_test

import (
	"crypto/tls"
	"net/http"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// contextRequest is a request on priv/o for action a, authenticated on
// route, over TLS when secure, with query and header name, value pairs, sent
// with method, GET when empty. A check on in, when set, is on that key of
// priv, as a copy's source or a DeleteObjects key is, rather than on priv/o.
type contextRequest struct {
	a      policy.Action
	route  op.AuthRoute
	secure bool
	// version is the TLS version a secure request's connection negotiated, 0
	// for one not told, and proxied has a trusted proxy, whose connection the
	// two are then, forward the request as one that came over https.
	version uint16
	proxied bool
	query   string
	hdr     []string
	method  string
	in      *meta.ObjKey
	// onState, when set, has the check on priv/o's state read at
	// stateInstance, as a copy's or UploadPartCopy's source object check is.
	onState       bool
	stateInstance string
	// formSigV4 marks a browser upload's form signed by Signature Version 4.
	formSigV4 bool
	// signed is the request's signing time from the clock's, nil for none.
	signed *time.Duration
}

// contextClock is the clock these specs' evaluators read, 1795176000 seconds.
var contextClock = time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)

// The aws-chunked forms of x-amz-content-sha256 whose chunks carry no
// signature and whose chunks are signed.
const (
	streamingUnsigned = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"
	streamingSigned   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
)

// A bucket policy's Deny reads the keys Amazon S3's request context holds
// where radosgw's holds none or another value, and refuses where its
// condition holds on either; an Allow reads radosgw's alone
// (docs/differences.md, "A Deny reads the condition keys Amazon S3 sets"). Both
// read the request's time as Amazon S3 defines its two keys.
var _ = Describe("a policy on the keys Amazon S3's request context sets", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), func() {
			var f *fixture

			BeforeEach(func() {
				f = newLoadedFixture(rel)
				cfg := evalConfig(rel)
				cfg.Now = func() time.Time { return contextClock }
				f.eval = authz.New(cfg)
				f.env.Authz = f.eval
			})

			// send checks q for id, as the op for its action does.
			send := func(id op.Identity, q contextRequest) error {
				GinkgoHelper()
				eval := f.eval
				r := f.req(id, "priv", "o", q.hdr...)
				r.AuthRoute, r.TLS, r.TLSVersion, r.FormSigV4 = q.route, q.secure, q.version, q.formSigV4
				if q.proxied {
					cfg := evalConfig(rel)
					cfg.Now = func() time.Time { return contextClock }
					cfg.TrustForwardedHTTPS = true
					eval = authz.New(cfg)
					r.Header.Set("X-Forwarded-Proto", "https")
				}
				if q.signed != nil {
					r.SignedAt = new(contextClock.Add(*q.signed))
				}
				vals, err := url.ParseQuery(q.query)
				Expect(err).NotTo(HaveOccurred())
				r.Query = vals
				if q.method != "" {
					r.Method = q.method
				}
				switch {
				case q.in != nil:
					return eval.VerifyBucketIn(f.ctx, r, q.a, acl.PermFor(q.a), r.BucketRec, *q.in)
				case q.onState:
					st := f.state(r.BucketRec, "o")
					st.Key.Instance = q.stateInstance
					return eval.VerifyObjectIn(f.ctx, r, q.a, acl.PermFor(q.a), r.BucketRec, st)
				case q.a == policy.S3PutObject:
					r.Method = http.MethodPut
					return eval.VerifyBucket(f.ctx, r, q.a, acl.PermWrite)
				}
				return eval.VerifyObject(f.ctx, r, q.a, acl.PermRead)
			}

			// Alice owns priv, and its ACL lets her in unless the Deny
			// refuses her; nothing but the Allow lets bob in.
			DescribeTable("refuses where Amazon S3's request context or radosgw's meets the Deny, and grants where radosgw's meets the Allow",
				func(cond string, q contextRequest, refused, granted bool) {
					on := `"arn:aws:s3:::priv/*"`
					deny := `{"Effect": "Deny", "Principal": "*", "Action": "` + q.a.String() + `", "Resource": ` + on +
						`, "Condition": ` + cond + `}`
					f.setPolicy("priv", doc(deny))
					if refused {
						Expect(send(alice(), q)).To(MatchError(op.ErrAccessDenied), "under the Deny")
					} else {
						Expect(send(alice(), q)).To(Succeed(), "under the Deny")
					}
					allow := `{"Effect": "Allow", "Principal": {"AWS": "arn:aws:iam:::user/bob"}, "Action": "` +
						q.a.String() + `", "Resource": ` + on + `, "Condition": ` + cond + `}`
					f.setPolicy("priv", doc(allow))
					if granted {
						Expect(send(bob(), q)).To(Succeed(), "under the Allow")
					} else {
						Expect(send(bob(), q)).To(MatchError(op.ErrAccessDenied), "under the Allow")
					}
				},
				Entry("aws:SecureTransport false, on a plain request",
					`{"Bool": {"aws:SecureTransport": "false"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, false),
				Entry("aws:SecureTransport false, on a secure request",
					`{"Bool": {"aws:SecureTransport": "false"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true}, false, false),
				Entry("aws:SecureTransport true, on a plain request",
					`{"Bool": {"aws:SecureTransport": "true"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("aws:SecureTransport true, on a secure request",
					`{"Bool": {"aws:SecureTransport": "true"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true}, true, true),

				Entry("s3:TlsVersion below 1.2, over TLS 1.2",
					`{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS12}, false, false),
				Entry("s3:TlsVersion below 1.2, over TLS 1.3",
					`{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS13}, false, false),
				Entry("s3:TlsVersion below 1.2, on a plain request",
					`{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("s3:TlsVersion below 1.2, on a trusted proxy's request",
					`{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, proxied: true}, true, false),
				Entry("s3:TlsVersion below 1.2, on a trusted proxy's request over TLS 1.2 of its own",
					`{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, proxied: true, secure: true, version: tls.VersionTLS12}, true, false),
				Entry("s3:TlsVersion below 1.2, over TLS of a version not told",
					`{"NumericLessThan": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true}, true, false),
				Entry("s3:TlsVersion below 1.3, over TLS 1.2",
					`{"NumericLessThan": {"s3:TlsVersion": "1.3"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS12}, true, false),
				Entry("s3:TlsVersion below 1.3, over TLS 1.3",
					`{"NumericLessThan": {"s3:TlsVersion": "1.3"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS13}, false, false),
				Entry("s3:TlsVersion below 1.3, on a plain request",
					`{"NumericLessThan": {"s3:TlsVersion": "1.3"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("s3:TlsVersion other than 1.3, over TLS 1.2",
					`{"NumericNotEquals": {"s3:TlsVersion": "1.3"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS12}, true, false),
				Entry("s3:TlsVersion other than 1.3, over TLS 1.3",
					`{"NumericNotEquals": {"s3:TlsVersion": "1.3"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS13}, false, false),
				Entry("s3:TlsVersion other than 1.3, on a plain request",
					`{"NumericNotEquals": {"s3:TlsVersion": "1.3"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, false),
				Entry("s3:TlsVersion other than 1.3, on a trusted proxy's request",
					`{"NumericNotEquals": {"s3:TlsVersion": "1.3"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, proxied: true}, true, false),
				Entry("s3:TlsVersion above 1.1, over TLS 1.2",
					`{"NumericGreaterThan": {"s3:TlsVersion": "1.1"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS12}, true, false),
				Entry("s3:TlsVersion above 1.1, over TLS 1.3",
					`{"NumericGreaterThan": {"s3:TlsVersion": "1.1"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS13}, true, false),
				Entry("s3:TlsVersion above 1.1, on a plain request",
					`{"NumericGreaterThan": {"s3:TlsVersion": "1.1"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("s3:TlsVersion below 1.2 in the IfExists form, which radosgw holds on the absent key",
					`{"NumericLessThanIfExists": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS13}, true, true),
				Entry("s3:TlsVersion of 1.2 in the ForAllValues form, which radosgw holds on the absent key",
					`{"ForAllValues:StringEquals": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS13}, true, true),
				Entry("s3:TlsVersion of 1.2 in the ForAnyValue form, over TLS 1.3",
					`{"ForAnyValue:StringEquals": {"s3:TlsVersion": "1.2"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header, secure: true, version: tls.VersionTLS13}, false, false),

				Entry("a Numeric operator on aws:EpochTime that the request's seconds meet",
					`{"NumericGreaterThan": {"aws:EpochTime": "1700000000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("a Numeric operator on aws:EpochTime that the request's seconds fail",
					`{"NumericLessThan": {"aws:EpochTime": "1700000000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("NumericEquals on aws:EpochTime of the request's seconds",
					`{"NumericEquals": {"aws:EpochTime": "1795176000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("NumericNotEquals on aws:EpochTime of the request's seconds",
					`{"NumericNotEquals": {"aws:EpochTime": "1795176000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("a Numeric operator on aws:CurrentTime, which is no number",
					`{"NumericGreaterThan": {"aws:CurrentTime": "1700000000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("a Date operator on aws:CurrentTime that the request's time meets",
					`{"DateGreaterThan": {"aws:CurrentTime": "2026-01-01T00:00:00Z"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("a Date operator on aws:CurrentTime that the request's time fails",
					`{"DateLessThan": {"aws:CurrentTime": "2026-01-01T00:00:00Z"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("DateEquals on aws:CurrentTime of the request's second",
					`{"DateEquals": {"aws:CurrentTime": "2026-11-20T12:00:00Z"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("a Date operator on aws:EpochTime that the request's time meets",
					`{"DateGreaterThan": {"aws:EpochTime": "2026-01-01T00:00:00Z"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("a Date operator on aws:EpochTime that the request's time fails",
					`{"DateLessThan": {"aws:EpochTime": "2026-01-01T00:00:00Z"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("a Date operator on aws:EpochTime of seconds that the request's time meets",
					`{"DateGreaterThan": {"aws:EpochTime": "1700000000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("a pattern on aws:CurrentTime that the request's date meets",
					`{"StringLike": {"aws:CurrentTime": "2026-11-20T*"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("a pattern on aws:CurrentTime of radosgw's seconds",
					`{"StringLike": {"aws:CurrentTime": "17*"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("StringNotLike on aws:CurrentTime of the request's date",
					`{"StringNotLike": {"aws:CurrentTime": "2026-11-20T*"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("StringEquals on aws:EpochTime of the request's seconds",
					`{"StringEquals": {"aws:EpochTime": "1795176000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, true),
				Entry("a pattern on aws:EpochTime of radosgw's date and time",
					`{"StringLike": {"aws:EpochTime": "2026-11-20T*"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),

				Entry("a negated operator on s3:authType, on the route it names",
					`{"StringNotEquals": {"s3:authType": "REST-HEADER"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("a negated operator on s3:authType, on another route",
					`{"StringNotEquals": {"s3:authType": "REST-HEADER"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query}, true, false),
				Entry("a plain operator on s3:authType, on the route it names",
					`{"StringEquals": {"s3:authType": "REST-QUERY-STRING"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Query}, true, false),
				Entry("a plain operator on s3:authType, on another route",
					`{"StringEquals": {"s3:authType": "REST-QUERY-STRING"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Header}, false, false),

				Entry("a plain operator on the unsigned payload, for a header-signed upload that does not sign it",
					`{"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD"}},
					true, false),
				Entry("a plain operator on the unsigned payload, for an upload whose hash holds it among other text",
					`{"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "XUNSIGNED-PAYLOAD"}},
					true, false),
				Entry("a plain operator on the unsigned payload, for a presigned upload",
					`{"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Query}, true, false),
				Entry("a plain operator on the unsigned payload, for an aws-chunked upload with unsigned chunks",
					`{"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{
						a: policy.S3PutObject, route: op.RouteSigV4Header,
						hdr: []string{"X-Amz-Content-Sha256", "STREAMING-UNSIGNED-PAYLOAD-TRAILER"},
					}, true, false),
				Entry("a plain operator on the unsigned payload, for an aws-chunked upload with signed chunks",
					`{"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{
						a: policy.S3PutObject, route: op.RouteSigV4Header,
						hdr: []string{"X-Amz-Content-Sha256", "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"},
					}, false, false),
				Entry("a plain operator on the unsigned payload, for a signed one",
					`{"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "e3b0c442"}},
					false, false),
				Entry("a negated operator on the unsigned payload, for a signed one",
					`{"StringNotEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "e3b0c442"}},
					true, false),
				Entry("a negated operator on the unsigned payload, for a header-signed upload that does not sign it",
					`{"StringNotEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "UNSIGNED-PAYLOAD"}},
					false, false),
				Entry("a negated operator on the unsigned payload, for a presigned upload, read without the key too",
					`{"StringNotEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Query}, true, false),
				Entry("a negated operator on the payload hash, for a SigV2 upload, which has none",
					`{"StringNotEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV2Header}, true, false),

				// The open readings: a presigned upload's payload hash is
				// UNSIGNED-PAYLOAD or absent, and an unsigned form's other than
				// UNSIGNED-PAYLOAD is UNSIGNED-PAYLOAD or as sent.
				Entry("a negated operator on the unsigned payload, for an aws-chunked upload with unsigned chunks, read as sent too",
					`{"StringNotEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", streamingUnsigned}},
					true, false),
				Entry("a negated operator on the unsigned payload, for an aws-chunked upload with signed chunks",
					`{"StringNotEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", streamingSigned}},
					true, false),
				Entry("a negated operator on the unsigned payload, for a header-signed upload whose hash holds it among other text",
					`{"StringNotEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "XUNSIGNED-PAYLOAD"}},
					true, false),
				Entry("a plain operator on the unsigned aws-chunked form, for an upload sending it",
					`{"StringEquals": {"s3:x-amz-content-sha256": "STREAMING-UNSIGNED-PAYLOAD-TRAILER"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", streamingUnsigned}},
					true, false),
				Entry("a plain operator on the unsigned aws-chunked form, for a presigned upload sending it",
					`{"StringEquals": {"s3:x-amz-content-sha256": "STREAMING-UNSIGNED-PAYLOAD-TRAILER"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Query, hdr: []string{"X-Amz-Content-Sha256", streamingUnsigned}},
					true, false),
				Entry("a plain operator on the unsigned aws-chunked form, for a presigned upload sending no payload hash",
					`{"StringEquals": {"s3:x-amz-content-sha256": "STREAMING-UNSIGNED-PAYLOAD-TRAILER"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Query}, false, false),
				Entry("a plain operator on the unsigned aws-chunked form, for an aws-chunked upload with signed chunks",
					`{"StringEquals": {"s3:x-amz-content-sha256": "STREAMING-UNSIGNED-PAYLOAD-TRAILER"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", streamingSigned}},
					false, false),
				Entry("a plain operator on a prefixed spelling, for an upload sending it",
					`{"StringEquals": {"s3:x-amz-content-sha256": "XUNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "XUNSIGNED-PAYLOAD"}},
					true, false),
				Entry("a pattern on every aws-chunked form, for an upload with unsigned chunks",
					`{"StringLike": {"s3:x-amz-content-sha256": "STREAMING-*"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", streamingUnsigned}},
					true, false),
				Entry("a pattern on every aws-chunked form, for an upload with signed chunks",
					`{"StringLike": {"s3:x-amz-content-sha256": "STREAMING-*"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", streamingSigned}},
					true, false),
				Entry("a pattern on every aws-chunked form, for a presigned upload sending no payload hash",
					`{"StringLike": {"s3:x-amz-content-sha256": "STREAMING-*"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Query}, false, false),
				Entry("a plain operator on UNSIGNED-PAYLOAD, for a presigned upload whose header holds the body's hash",
					`{"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Query, hdr: []string{"X-Amz-Content-Sha256", "e3b0c442"}},
					false, false),

				Entry("a plain operator on the storage class, for an upload asking for it",
					`{"StringEquals": {"s3:x-amz-storage-class": "STANDARD_IA"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Storage-Class", "STANDARD_IA"}},
					true, false),
				Entry("a plain operator on the storage class, for an upload asking for another",
					`{"StringEquals": {"s3:x-amz-storage-class": "STANDARD_IA"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Storage-Class", "STANDARD"}},
					false, false),
				Entry("a negated operator on the storage class, for an upload asking for it",
					`{"StringNotEquals": {"s3:x-amz-storage-class": "STANDARD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Storage-Class", "STANDARD"}},
					false, false),
				Entry("a negated operator on the storage class, for an upload asking for another",
					`{"StringNotEquals": {"s3:x-amz-storage-class": "STANDARD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Storage-Class", "STANDARD_IA"}},
					true, false),
				Entry("a negated operator on the storage class, for an upload asking for none",
					`{"StringNotEquals": {"s3:x-amz-storage-class": "STANDARD"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header}, true, false),

				Entry("a plain operator on the version, for the version it names",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, query: "versionId=v1"}, true, false),
				Entry("a plain operator on the version, for another",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, query: "versionId=v2"}, false, false),
				Entry("a negated operator on the version, for the version it names",
					`{"StringNotEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, query: "versionId=v1"}, false, false),
				Entry("a negated operator on the version, for another",
					`{"StringNotEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, query: "versionId=v2"}, true, false),
				Entry("a plain operator on the version, for a GET naming it beside a copy source header it has no use for",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, query: "versionId=v1",
						hdr: []string{"X-Amz-Copy-Source", "/priv/o"},
					}, true, false),
				Entry("a plain operator on the version, for a HEAD naming it beside a copy source header it has no use for",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, query: "versionId=v1", method: http.MethodHead,
						hdr: []string{"X-Amz-Copy-Source", "/priv/o"},
					}, true, false),
				Entry("a plain operator on the version, for a tagging PUT naming it beside a copy source header it has no use for",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3PutObjectVersionTagging, route: op.RouteSigV4Header, query: "tagging&versionId=v1", method: http.MethodPut,
						hdr: []string{"X-Amz-Copy-Source", "/priv/o"},
					}, true, false),
				Entry("a plain operator on the version, for a copy of it",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, method: http.MethodPut,
						hdr: []string{"X-Amz-Copy-Source", "/priv/o?versionId=v1"}, in: &meta.ObjKey{Name: "o", Instance: "v1"},
					}, true, false),
				Entry("a plain operator on the version, for a copy of another, whatever version the query names",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, method: http.MethodPut, query: "versionId=v1",
						hdr: []string{"X-Amz-Copy-Source", "/priv/o?versionId=v2"}, in: &meta.ObjKey{Name: "o", Instance: "v2"},
					}, false, false),
				Entry("a negated operator on the version, for a copy of another, whatever version the query names",
					`{"StringNotEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, method: http.MethodPut, query: "versionId=v1",
						hdr: []string{"X-Amz-Copy-Source", "/priv/o?versionId=v2"}, in: &meta.ObjKey{Name: "o", Instance: "v2"},
					}, true, false),
				Entry("a plain operator on the version, for a copy source's state read at it",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, method: http.MethodPut,
						hdr: []string{"X-Amz-Copy-Source", "/priv/o?versionId=v1"}, onState: true, stateInstance: "v1",
					}, true, false),
				Entry("a plain operator on the null version, for a copy source's state read at it, whose id is empty",
					`{"StringEquals": {"s3:VersionId": "null"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, method: http.MethodPut,
						hdr: []string{"X-Amz-Copy-Source", "/priv/o?versionId=null"}, onState: true,
					}, true, false),
				Entry("a plain operator on the version, for a copy source's state read at another",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3GetObjectVersion, route: op.RouteSigV4Header, method: http.MethodPut, query: "versionId=v1",
						hdr: []string{"X-Amz-Copy-Source", "/priv/o?versionId=v2"}, onState: true, stateInstance: "v2",
					}, false, false),
				Entry("a plain operator on the version, for a DeleteObjects key naming it",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3DeleteObjectVersion, route: op.RouteSigV4Header, method: http.MethodPost, query: "delete",
						in: &meta.ObjKey{Name: "o", Instance: "v1"},
					}, true, false),
				Entry("a plain operator on the version, for a DeleteObjects key naming another, whatever version the query names",
					`{"StringEquals": {"s3:VersionId": "v1"}}`,
					contextRequest{
						a: policy.S3DeleteObjectVersion, route: op.RouteSigV4Header, method: http.MethodPost, query: "delete&versionId=v1",
						in: &meta.ObjKey{Name: "o", Instance: "v2"},
					}, false, false),

				Entry("a plain operator on s3:signatureversion, for SigV2",
					`{"StringEquals": {"s3:signatureversion": "AWS"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Header}, true, false),
				Entry("a plain operator on s3:signatureversion, for SigV4",
					`{"StringEquals": {"s3:signatureversion": "AWS"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("a negated operator on s3:signatureversion, for a SigV2 presigned URL",
					`{"StringNotEquals": {"s3:signatureversion": "AWS4-HMAC-SHA256"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Query}, true, false),
				Entry("a negated operator on s3:signatureversion, for a SigV4 presigned URL",
					`{"StringNotEquals": {"s3:signatureversion": "AWS4-HMAC-SHA256"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query}, false, false),
				Entry("a plain operator on s3:signatureversion, for a browser upload whose form SigV2 signs",
					`{"StringEquals": {"s3:signatureversion": "AWS"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload}, true, false),
				Entry("a plain operator on s3:signatureversion, for a browser upload whose form SigV4 signs",
					`{"StringEquals": {"s3:signatureversion": "AWS"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload, formSigV4: true}, false, false),
				Entry("a negated operator on s3:signatureversion, for a browser upload whose form SigV4 signs",
					`{"StringNotEquals": {"s3:signatureversion": "AWS4-HMAC-SHA256"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload, formSigV4: true}, false, false),
				Entry("a negated operator on s3:signatureversion, for a browser upload whose form SigV2 signs",
					`{"StringNotEquals": {"s3:signatureversion": "AWS4-HMAC-SHA256"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload}, true, false),
				Entry("a negated operator on s3:signatureversion, for an anonymous request, which has none",
					`{"StringNotEquals": {"s3:signatureversion": "AWS4-HMAC-SHA256"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteAnonymous}, true, false),

				Entry("a plain operator on s3:authType, for a browser upload",
					`{"StringEquals": {"s3:authType": "POST"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload}, true, false),
				Entry("a negated operator on s3:authType, for a browser upload",
					`{"StringNotEquals": {"s3:authType": "POST"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload}, false, false),

				Entry("a negated operator on s3:authType over two values, for a route it names",
					`{"StringNotEquals": {"s3:authType": ["REST-HEADER", "REST-QUERY-STRING"]}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("a negated operator on s3:authType over two values, for the other route it names",
					`{"StringNotEquals": {"s3:authType": ["REST-HEADER", "REST-QUERY-STRING"]}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Query}, false, false),
				Entry("a negated operator on s3:authType over two values, for a route it does not name",
					`{"StringNotEquals": {"s3:authType": ["REST-HEADER", "REST-QUERY-STRING"]}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload}, true, false),
				Entry("a negated operator on the storage class over two values, for one it names",
					`{"StringNotEquals": {"s3:x-amz-storage-class": ["STANDARD", "STANDARD_IA"]}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Storage-Class", "STANDARD"}},
					false, false),
				Entry("a negated operator on the storage class over two values, for one it does not name",
					`{"StringNotEquals": {"s3:x-amz-storage-class": ["STANDARD", "STANDARD_IA"]}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Storage-Class", "GLACIER"}},
					true, false),

				Entry("a bound on s3:signatureAge, for a presigned URL past it",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(-11 * time.Minute)}, true, false),
				Entry("a bound on s3:signatureAge, for a presigned URL at it",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(-10 * time.Minute)}, false, false),
				Entry("a bound on s3:signatureAge, for a presigned URL a millisecond past it",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(-10*time.Minute - time.Millisecond)}, true, false),
				Entry("a bound on s3:signatureAge, for a presigned URL of now",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(time.Duration(0))}, false, false),
				Entry("a bound on s3:signatureAge, for a presigned URL dated ahead within it",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(9 * time.Minute)}, false, false),
				Entry("a bound on s3:signatureAge, for a presigned URL dated further ahead",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(11 * time.Minute)}, true, false),
				Entry("a bound on s3:signatureAge of a second, for a presigned URL 1.5 s old",
					`{"NumericGreaterThan": {"s3:signatureAge": "1000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(-1500 * time.Millisecond)}, true, false),
				Entry("a bound on s3:signatureAge of two seconds, for a presigned URL 1.5 s old",
					`{"NumericGreaterThan": {"s3:signatureAge": "2000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(-1500 * time.Millisecond)}, false, false),
				// radosgw's context has no such key, so what holds on its
				// absence grants, and refuses, whatever the age.
				Entry("a bound on s3:signatureAge under IfExists, for a presigned URL of now",
					`{"NumericGreaterThanIfExists": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(time.Duration(0))}, true, true),
				Entry("s3:signatureAge null, for a presigned URL",
					`{"Null": {"s3:signatureAge": "true"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(time.Duration(0))}, true, true),
				Entry("s3:signatureAge not null, for a presigned URL",
					`{"Null": {"s3:signatureAge": "false"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(time.Duration(0))}, true, false),
				Entry("a bound on s3:signatureAge written in another case, for a presigned URL past it",
					`{"NumericGreaterThan": {"S3:SIGNATUREAGE": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query, signed: new(-11 * time.Minute)}, true, false),
				Entry("a bound on s3:signatureAge, for a SigV4 form past it",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload, formSigV4: true, signed: new(-11 * time.Minute)}, true, false),
				// A signing time that is not known meets every Deny on it.
				Entry("a bound on s3:signatureAge, for a SigV4 form whose time is not known",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload, formSigV4: true}, true, false),
				Entry("a least s3:signatureAge, for a SigV4 form whose time is not known",
					`{"NumericLessThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload, formSigV4: true}, true, false),
				Entry("s3:signatureAge zero, for a SigV4 form whose time is not known",
					`{"NumericEquals": {"s3:signatureAge": "0"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload, formSigV4: true}, true, false),
				Entry("a bound on s3:signatureAge, for a SigV4 presigned URL whose time is not known",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Query}, true, false),
				Entry("a bound on s3:signatureAge, for a request on no known route",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteUnknown}, true, false),
				Entry("another key's condition, for a SigV4 form whose signing time is not known",
					`{"StringEquals": {"s3:authType": "REST-HEADER"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload, formSigV4: true}, false, false),
				Entry("a bound on s3:signatureAge, for a SigV2 presigned URL",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Query}, false, false),
				Entry("a bound on s3:signatureAge, for a SigV2 header-signed request",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Header}, false, false),
				Entry("a bound on s3:signatureAge, for a SigV4 header-signed request",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("a bound on s3:signatureAge, for an anonymous request",
					`{"NumericGreaterThan": {"s3:signatureAge": "600000"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteAnonymous}, false, false),
				Entry("s3:signatureAge zero, for a SigV2 presigned URL",
					`{"NumericEquals": {"s3:signatureAge": "0"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Query}, true, false),
				Entry("s3:signatureAge zero, for a SigV2 form",
					`{"NumericEquals": {"s3:signatureAge": "0"}}`,
					contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload}, true, false),
				Entry("s3:signatureAge zero, for a header-signed request, which has none",
					`{"NumericEquals": {"s3:signatureAge": "0"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, false, false),
				Entry("s3:signatureAge not zero, for a SigV2 presigned URL",
					`{"NumericNotEquals": {"s3:signatureAge": "0"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV2Query}, false, false),
				Entry("s3:signatureAge not zero, for a header-signed request, which has none",
					`{"NumericNotEquals": {"s3:signatureAge": "0"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteSigV4Header}, true, false),
				Entry("s3:signatureAge not zero, for an anonymous request, which has none",
					`{"NumericNotEquals": {"s3:signatureAge": "0"}}`,
					contextRequest{a: policy.S3GetObject, route: op.RouteAnonymous}, true, false),
			)

			// The unsigned-payload Deny reaches every SigV4 upload whose payload
			// no signature covers, presigned ones included; a browser upload has
			// no payload hash, and needs a Deny on POST beside it.
			It("refuses presigned uploads under the unsigned-payload Deny, and browser uploads only with a Deny on POST beside it", func() {
				unsigned := `{"Effect": "Deny", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::priv/*",` +
					` "Condition": {"StringEquals": {"s3:x-amz-content-sha256": "UNSIGNED-PAYLOAD"}}}`
				byForm := `{"Effect": "Deny", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::priv/*",` +
					` "Condition": {"StringEquals": {"s3:authType": "POST"}}}`
				presigned := contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Query}
				browser := contextRequest{a: policy.S3PutObject, route: op.RouteBrowserUpload}
				signed := contextRequest{a: policy.S3PutObject, route: op.RouteSigV4Header, hdr: []string{"X-Amz-Content-Sha256", "e3b0c442"}}
				f.setPolicy("priv", doc(unsigned))
				Expect(send(alice(), presigned)).To(MatchError(op.ErrAccessDenied), "a presigned upload under the payload's Deny alone")
				Expect(send(alice(), browser)).To(Succeed(), "a browser upload under the payload's Deny alone")
				f.setPolicy("priv", doc(unsigned, byForm))
				Expect(send(alice(), browser)).To(MatchError(op.ErrAccessDenied), "a browser upload")
				Expect(send(alice(), signed)).To(Succeed(), "an upload signed in the header with its payload")
			})
		})
	}
})
