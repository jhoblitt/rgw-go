package auth_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ s3.Authenticator = (*auth.Verifier)(nil)

const (
	helloSHA256 = "2cf24dba5fb0a30e26e83b2ac5b9e29e1b161e5c1fa7425e73043362938b9824" // sha256("hello")
	emptySHA256 = "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855" // sha256("")

	streamingSigned          = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD"
	streamingSignedTrailer   = "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"
	streamingUnsignedTrailer = "STREAMING-UNSIGNED-PAYLOAD-TRAILER"

	// helloWorldTrailerBody is "hello world" as one unsigned aws-chunked
	// chunk with its CRC32 trailer.
	helloWorldTrailerBody = "b\r\nhello world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n"
)

// newBodyRequest is a server-side request carrying body. The SDK signs
// content-length from req.ContentLength, and net/http's server keeps the
// Content-Length header, which httptest leaves out, so it is set here.
func newBodyRequest(ctx context.Context, method, target, body string) *http.Request {
	req := httptest.NewRequestWithContext(ctx, method, target, strings.NewReader(body))
	req.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return req
}

// withPayloadHash sets x-amz-content-sha256, which signWith then signs over.
func withPayloadHash(req *http.Request, hash string) *http.Request {
	req.Header.Set("X-Amz-Content-Sha256", hash)
	return req
}

// signatureOf is the hex signature in req's SigV4 Authorization header.
func signatureOf(req *http.Request) string {
	_, sig, ok := strings.Cut(req.Header.Get("Authorization"), "Signature=")
	Expect(ok).To(BeTrue(), "Authorization %q", req.Header.Get("Authorization"))
	return sig
}

// signedChunkedPut is a PUT of data to target as aws-chunked chunks of at
// most size bytes, signed as id at t: the request signature seeds the chain
// of chunk signatures, which the reference StreamSigner computes, since its
// event-stream string to sign with empty headers is the S3 chunk's. newReq
// builds the request without a body; the body is attached once the request
// signature is known.
func signedChunkedPut(ctx context.Context, newReq func() *http.Request, id string, data []byte, size int, t time.Time) *http.Request {
	chunks := slices.Collect(slices.Chunk(data, size))
	chunks = append(chunks, nil)
	encoded := 0
	for _, c := range chunks {
		encoded += len(fmt.Sprintf("%x;chunk-signature=%064d\r\n%s\r\n", len(c), 0, c))
	}
	req := newReq()
	req.ContentLength = int64(encoded)
	req.Header.Set("Content-Length", strconv.Itoa(encoded))
	req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(data)))
	signedAt(ctx, withPayloadHash(req, streamingSigned), id, t)
	seed, err := hex.DecodeString(signatureOf(req))
	Expect(err).NotTo(HaveOccurred())
	signer := v4.NewStreamSigner(aws.Credentials{AccessKeyID: accessKeyOf(id), SecretAccessKey: secretOf(id)}, "s3", "us-east-1", seed)
	var stream bytes.Buffer
	for _, c := range chunks {
		sig, err := signer.GetSignature(ctx, nil, c, t)
		Expect(err).NotTo(HaveOccurred())
		fmt.Fprintf(&stream, "%x;chunk-signature=%x\r\n%s\r\n", len(c), sig, c)
	}
	Expect(stream.Len()).To(Equal(encoded))
	req.Body = io.NopCloser(&stream)
	return req
}

// v2Date and v2Expires are a SigV2 request's Date at fixedNow and a
// presigned URL's Expires after it.
const (
	v2Date    = "Sun, 30 Aug 2015 12:36:00 GMT"
	v2Expires = "1441000000"
)

// v2Put is a SigV2 PUT of /b/k carrying hdr, signed for key with secret over
// the string to sign of a copy of b/src that X-Amz-Copy-Source names: on the
// header route at the Date when, or presigned until the Expires when.
func v2Put(ctx context.Context, presigned bool, key, secret, when string, hdr map[string]string) *http.Request {
	h := hmac.New(sha1.New, []byte(secret))
	h.Write([]byte("PUT\n\n\n" + when + "\nx-amz-copy-source:b/src\n/b/k"))
	sig := base64.StdEncoding.EncodeToString(h.Sum(nil))
	target := "http://s3.example.com/b/k"
	if presigned {
		target += "?AWSAccessKeyId=" + key + "&Expires=" + when + "&Signature=" + url.QueryEscape(sig)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, target, nil)
	for k, val := range hdr {
		req.Header.Set(k, val)
	}
	if !presigned {
		req.Header.Set("Date", when)
		req.Header.Set("Authorization", "AWS "+key+":"+sig)
	}
	return req
}

var _ = Describe("Verifier", func() {
	var (
		cfg auth.Config
		v   *auth.Verifier
	)

	BeforeEach(func() {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, nil, nil)
	})

	It("authenticates an unsigned request as anonymous, with an unsigned payload", storeless.Spec, func(ctx SpecContext) {
		req := newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/k", "hello")
		res, err := v.Authenticate(ctx, req, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity).To(Equal(op.Anonymous()))
		Expect(res.PayloadSHA256).To(Equal("UNSIGNED-PAYLOAD"))
		Expect(res.Body).To(BeNil())
		Expect(res.ContentLength).To(BeEquivalentTo(5))
		Expect(res.Route).To(Equal(op.RouteAnonymous))
	})

	It("authenticates an OPTIONS request without a known signature scheme as anonymous", storeless.Spec, func(ctx SpecContext) {
		req := httptest.NewRequestWithContext(ctx, http.MethodOptions, "http://s3.example.com/b/k", nil)
		req.Header.Set("Authorization", "Bearer abc")
		res, err := v.Authenticate(ctx, req, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Anonymous).To(BeTrue())
	})

	It("treats presigned parameters not spelled X-Amz- as an unsigned request, as radosgw does", storeless.Spec, func(ctx SpecContext) {
		req := newGet(ctx, "http://s3.example.com/?X-AMZ-Algorithm=AWS4-HMAC-SHA256&X-AMZ-Credential=AKALICE%2F20150830%2Fus-east-1%2Fs3%2Faws4_request&X-AMZ-Signature=00")
		res, err := v.Authenticate(ctx, req, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Anonymous).To(BeTrue())
	})

	DescribeTable("maps radosgw's engine errors",
		func(ctx SpecContext, mutate func(*http.Request), want error) { expectEngineError(ctx, v, mutate, want) },
		Entry("unknown scheme", storeless.Spec, func(r *http.Request) { r.Header.Set("Authorization", "Bearer abc") }, op.ErrInvalidArgument),
		Entry("v2 header without a colon", storeless.Spec, func(r *http.Request) { r.Header.Set("Authorization", "AWS junk") }, op.ErrInvalidArgument),
		Entry("v4 credential with an empty access key", storeless.Spec, func(r *http.Request) {
			r.Header.Set("Authorization", strings.Replace(r.Header.Get("Authorization"), "Credential=AKALICE/", "Credential=/", 1))
		}, op.ErrInvalidArgument),
		Entry("v4 header with an empty signature", storeless.Spec, func(r *http.Request) {
			a, _, _ := strings.Cut(r.Header.Get("Authorization"), "Signature=")
			r.Header.Set("Authorization", a+"Signature=")
		}, op.ErrInvalidArgument),
		Entry("skewed", storeless.Spec, func(r *http.Request) { r.Header.Set("X-Amz-Date", "20150830T100000Z") }, op.ErrRequestTimeTooSkewed),
		Entry("unsigned x-amz header", storeless.Spec, func(r *http.Request) { r.Header.Set("X-Amz-Meta-Late", "x") }, op.ErrAccessDenied),
	)

	It("denies everything without a backend", storeless.Spec, func(ctx SpecContext) {
		off := cfg
		off.UseRados = false
		none := auth.New(off, nil, nil)
		_, err := none.Authenticate(ctx, newGet(ctx, "http://s3.example.com/"), anyPayload)
		Expect(err).To(MatchError(op.ErrAccessDenied))
		_, err = none.Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice"), anyPayload)
		Expect(err).To(MatchError(op.ErrAccessDenied))
	})

	// AKALICE's key is looked up in no store here, so a request the option
	// passes over is one refused for another reason, before the lookup.
	It("refuses a request whose signature is in its query, or whose query holds a presigned URL's parameter, when presigned URLs are disabled", storeless.Spec, func(ctx SpecContext) {
		noPresign := cfg
		noPresign.DisablePresignedURLs = true
		strict := auth.New(noPresign, nil, nil)
		header := func(authorization string) func(target string) *http.Request {
			return func(target string) *http.Request {
				r := newGet(ctx, "http://s3.example.com/"+target)
				r.Header.Set("Authorization", authorization)
				return r
			}
		}
		none, malformedV4, malformedV2, unknown := header(""), header("AWS4-HMAC-SHA256 x"), header("AWS junk"), header("Bearer abc")
		for _, req := range []*http.Request{
			none("?AWSAccessKeyId=AKALICE&Expires=1441000000&Signature=x"),
			none("?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Signature=00"),
			malformedV4("?X-Amz-Algorithm=AWS4-HMAC-SHA256"),
			malformedV4("?x-amz-algorithm=AWS4-HMAC-SHA256"),
			malformedV4("?prefix=a&X%2dAmz-Algorithm%3DAWS4-HMAC-SHA256"),
			malformedV4("?x-amz-algorithm=other"),
			malformedV4("?x-amz-algorithm="),
			malformedV4("?X-Amz-Algorithm"),
			malformedV2("?X-Amz-Algorithm=AWS4-HMAC-SHA256"),
			unknown("?X-Amz-Algorithm=AWS4-HMAC-SHA256"),
			malformedV4("?X-AMZ-Algorithm=AWS4-HMAC-SHA256"), malformedV4("?X-Amz-Signature=00"),
		} {
			_, err := strict.Authenticate(ctx, req, anyPayload)
			opErr, ok := errors.AsType[*op.Error](err)
			Expect(ok).To(BeTrue(), "%s %s: %v", req.Header.Get("Authorization"), req.URL.RawQuery, err)
			Expect(opErr.Code).To(Equal("AccessDenied"))
			Expect(opErr.Message).To(Equal("Presigned URLs are disabled by admin"))
		}
		for _, req := range []*http.Request{
			malformedV4(""), malformedV2(""), unknown(""),
			// None of these is a SigV4 presigned URL's parameter.
			malformedV4("?prefix=x-amz-algorithm"), malformedV4("?X-Amz-Meta=1"), malformedV2("?AWSAccessKeyId=AKALICE&Signature=x&Expires=1"),
		} {
			_, err := strict.Authenticate(ctx, req, anyPayload)
			Expect(err).To(HaveOccurred(), "%s %s", req.Header.Get("Authorization"), req.URL.RawQuery)
			Expect(err.Error()).NotTo(ContainSubstring("disabled by admin"), "%s %s", req.Header.Get("Authorization"), req.URL.RawQuery)
		}
		res, err := strict.Authenticate(ctx, newGet(ctx, "http://s3.example.com/"), anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Anonymous).To(BeTrue())
	})

	It("passes the expired presigned URL's message through", storeless.Spec, func(ctx SpecContext) {
		req := newGet(ctx, "http://s3.example.com/?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKALICE%2F20150830%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20150830T120000Z&X-Amz-Expires=1&X-Amz-SignedHeaders=host&X-Amz-Signature=00")
		_, err := v.Authenticate(ctx, req, anyPayload)
		opErr, ok := errors.AsType[*op.Error](err)
		Expect(ok).To(BeTrue(), "%v", err)
		Expect(opErr.Code).To(Equal("AccessDenied"))
		Expect(opErr.Message).To(Equal("The pre-signed URL has expired"))
	})

	DescribeTable("refuses a payload form the dispatched op does not take, before the access key is looked up",
		func(ctx SpecContext, hash, body string, forms op.PayloadForms, want error) {
			expectPayloadForm(ctx, v, hash, body, forms, want)
		},
		Entry("a signed single chunk on an op that takes none", storeless.Spec, helloSHA256, "hello", op.PayloadForms(0), op.ErrNotImplemented),
		Entry("aws-chunked on an op that takes a single chunk only", storeless.Spec, streamingSigned,
			"5;chunk-signature="+strings.Repeat("0", 64)+"\r\nhello\r\n", op.PayloadSigned, op.ErrNotImplemented),
		Entry("unsigned aws-chunked with a trailer on an op that takes a single chunk only", storeless.Spec, streamingUnsignedTrailer,
			"5\r\nhello\r\n0\r\n\r\n", op.PayloadSigned, op.ErrNotImplemented),
	)
})

// expectEngineError expects v to answer a request that alice signed, and that
// mutate then changed, with want.
func expectEngineError(ctx context.Context, v *auth.Verifier, mutate func(*http.Request), want error) {
	GinkgoHelper()
	req := signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice")
	mutate(req)
	_, err := v.Authenticate(ctx, req, anyPayload)
	Expect(err).To(MatchError(want))
}

// expectPayloadForm expects v to answer a PUT of body under the payload hash
// given, to an op that takes forms, with want.
//
// The key is unknown: a refused form is answered before the lookup, as
// get_auth_data_v4 throws before LocalEngine runs
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5899-L5969
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L6325-L6329 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6466-L6540
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6896-L6900 at v20.2.4);
// an accepted one reaches it.
func expectPayloadForm(ctx context.Context, v *auth.Verifier, hash, body string, forms op.PayloadForms, want error) {
	GinkgoHelper()
	req := withPayloadHash(newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/plain/k", body), hash)
	if strings.HasPrefix(hash, "STREAMING-") {
		req.Header.Set("X-Amz-Decoded-Content-Length", "5")
	}
	_, err := v.Authenticate(ctx, signWith(ctx, req, "AKNOBODY", "x", fixedNow()), forms)
	Expect(err).To(MatchError(want))
}
