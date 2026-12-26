//go:build integration

package auth_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/credentials"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/smithy-go"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("Verifier", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		cfg   auth.Config
		v     *auth.Verifier
	)

	BeforeEach(func(ctx SpecContext) {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
		store = cephsite.New(ctx, cephsite.Config{Now: fixedNow})
		store.AddUser(user("alice", nil))
		v = auth.New(cfg, store, store)
	})

	DescribeTable("maps radosgw's engine errors",
		func(ctx SpecContext, mutate func(*http.Request), want error) { expectEngineError(ctx, v, mutate, want) },
		Entry("wrong signature", func(r *http.Request) {
			a := r.Header.Get("Authorization")
			r.Header.Set("Authorization", a[:len(a)-1]+map[bool]string{true: "0", false: "1"}[a[len(a)-1] != '0'])
		}, op.ErrSignatureDoesNotMatch),
	)

	It("authenticates a SigV4 request carrying an unsigned header under another meta prefix, which is an ordinary header", func(ctx SpecContext) {
		req := signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice")
		req.Header.Set("X-Goog-Meta-Late", "x")
		res, err := v.Authenticate(ctx, req, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"))
	})

	It("authenticates rgw-cache's authentication subrequest, an unsigned X-Rgw-Auth, as its signer, and a write carrying one", func(ctx SpecContext) {
		req := signedAs(ctx, newGet(ctx, "http://s3.example.com/b/k"), "alice")
		req.Header.Set("X-Rgw-Auth", "yes")
		res, err := v.Authenticate(ctx, req, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"))

		put := signedAs(ctx, newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/k", ""), "alice")
		put.Header.Set("X-Rgw-Auth", "yes")
		res, err = v.Authenticate(ctx, put, anyPayload)
		Expect(err).NotTo(HaveOccurred(), "on a PUT")
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"), "on a PUT")
	})

	It("verifies a SigV2 header and a SigV2 presigned request", func(ctx SpecContext) {
		req := newGet(ctx, "http://s3.example.com/b/k")
		req.Header.Set("Date", "Sun, 30 Aug 2015 12:36:00 GMT")
		h := hmac.New(sha1.New, []byte("secret-alice"))
		h.Write([]byte("GET\n\n\nSun, 30 Aug 2015 12:36:00 GMT\n/b/k"))
		req.Header.Set("Authorization", "AWS AKALICE:"+base64.StdEncoding.EncodeToString(h.Sum(nil)))
		res, err := v.Authenticate(ctx, req, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"))
		Expect(res.Route).To(Equal(op.RouteSigV2Header))
		Expect(res.PayloadSHA256).To(Equal("UNSIGNED-PAYLOAD"))
		Expect(res.Body).To(BeNil())

		h = hmac.New(sha1.New, []byte("secret-alice"))
		h.Write([]byte("GET\n\n\n1441000000\n/b/k"))
		pre := newGet(ctx, "http://s3.example.com/b/k?AWSAccessKeyId=AKALICE&Expires=1441000000&Signature="+url.QueryEscape(base64.StdEncoding.EncodeToString(h.Sum(nil))))
		res, err = v.Authenticate(ctx, pre, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"))
		Expect(res.Route).To(Equal(op.RouteSigV2Query))

		h = hmac.New(sha1.New, []byte("not-the-secret"))
		h.Write([]byte("GET\n\n\n1441000000\n/b/k"))
		bad := newGet(ctx, "http://s3.example.com/b/k?AWSAccessKeyId=AKALICE&Expires=1441000000&Signature="+url.QueryEscape(base64.StdEncoding.EncodeToString(h.Sum(nil))))
		_, err = v.Authenticate(ctx, bad, anyPayload)
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
	})

	It("answers a SigV2 request InvalidArgument when its key's secret is empty, as get_v2_signature refuses one", func(ctx SpecContext) {
		store.AddUser(user("ivan", func(u *meta.UserInfo) {
			k := u.AccessKeys["AKIVAN"]
			k.Secret = ""
			u.AccessKeys["AKIVAN"] = k
		}))
		req := newGet(ctx, "http://s3.example.com/b/k")
		req.Header.Set("Date", "Sun, 30 Aug 2015 12:36:00 GMT")
		req.Header.Set("Authorization", "AWS AKIVAN:c2lnbmF0dXJl")
		_, err := v.Authenticate(ctx, req, anyPayload)
		Expect(err).To(MatchError(op.ErrInvalidArgument))
	})

	// radosgw signs a header under another meta prefix under its x-amz- name,
	// so a copy's signature survives its copy source's move there.
	DescribeTable("answers SignatureDoesNotMatch to a SigV2 copy whose signed copy source is resent under another meta prefix, on both routes",
		func(ctx SpecContext, prefix string) {
			moved := map[string]string{prefix + "Copy-Source": "b/src"}
			for _, req := range []*http.Request{
				v2Put(ctx, false, "AKALICE", "secret-alice", v2Date, moved),
				v2Put(ctx, true, "AKALICE", "secret-alice", v2Expires, moved),
			} {
				_, err := v.Authenticate(ctx, req, anyPayload)
				Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), "%s", req.URL)
			}
		},
		Entry("X-Goog-", "X-Goog-"),
		Entry("X-Dho-", "X-Dho-"),
		Entry("X-Rgw-", "X-Rgw-"),
		Entry("X-Object-", "X-Object-"),
		Entry("X-Container-", "X-Container-"),
		Entry("X-Account-", "X-Account-"),
	)

	It("authenticates the same SigV2 requests with the copy source under X-Amz-, beside unsigned directives under another meta prefix, on both routes", func(ctx SpecContext) {
		for _, hdr := range []map[string]string{
			{"X-Amz-Copy-Source": "b/src"},
			{"X-Amz-Copy-Source": "b/src", "X-Goog-Copy-Source": "b/other", "X-Account-Acl": "public-read", "X-Rgw-Tagging": "k=v"},
		} {
			for _, req := range []*http.Request{
				v2Put(ctx, false, "AKALICE", "secret-alice", v2Date, hdr),
				v2Put(ctx, true, "AKALICE", "secret-alice", v2Expires, hdr),
			} {
				res, err := v.Authenticate(ctx, req, anyPayload)
				Expect(err).NotTo(HaveOccurred(), "%s %v", req.URL, hdr)
				Expect(res.Identity.AccessKey).To(Equal("AKALICE"))
			}
		}
	})

	It("authenticates the request go-ceph's admin client sends", func(ctx SpecContext) {
		req := newGet(ctx, "http://s3.example.com/admin/user?uid=alice&format=json")
		creds := aws.Credentials{AccessKeyID: "AKALICE", SecretAccessKey: "secret-alice"}
		Expect(v4.NewSigner().SignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "default", time.Now())).To(Succeed())
		Expect(req.Header).NotTo(HaveKey("X-Amz-Content-Sha256"), "go-ceph's SignHTTP call never sends it")
		live := cfg
		live.Now = nil
		res, err := auth.New(live, store, store).Authenticate(ctx, req, anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"))
		Expect(res.PayloadSHA256).To(Equal("UNSIGNED-PAYLOAD"))
	})

	DescribeTable("refuses a payload form the dispatched op does not take, before the access key is looked up",
		func(ctx SpecContext, hash, body string, forms op.PayloadForms, want error) {
			expectPayloadForm(ctx, v, hash, body, forms, want)
		},
		Entry("a signed single chunk on an op in the whitelist", helloSHA256, "hello", op.PayloadSigned, op.ErrInvalidAccessKeyID),
		Entry("aws-chunked on put_obj", streamingSigned,
			"5;chunk-signature="+strings.Repeat("0", 64)+"\r\nhello\r\n", anyPayload, op.ErrInvalidAccessKeyID),
		Entry("UNSIGNED-PAYLOAD with a body needs no completer", "UNSIGNED-PAYLOAD", "hello", op.PayloadForms(0), op.ErrInvalidAccessKeyID),
		Entry("the empty hash on an empty body needs no completer", emptySHA256, "", op.PayloadForms(0), op.ErrInvalidAccessKeyID),
	)

	Describe("the body it hands the op", func() {
		unsignedPut := func(ctx context.Context, hash, body string) *http.Request {
			return withPayloadHash(newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/k", body), hash)
		}
		put := func(ctx context.Context, hash, body string) *http.Request {
			return signedAs(ctx, unsignedPut(ctx, hash, body), "alice")
		}

		It("verifies a single chunk as it is read, with the request's length", func(ctx SpecContext) {
			res, err := v.Authenticate(ctx, put(ctx, helloSHA256, "hello"), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.PayloadSHA256).To(Equal(helloSHA256))
			Expect(res.Body).NotTo(BeNil())
			Expect(res.ContentLength).To(BeEquivalentTo(5))
			Expect(io.ReadAll(res.Body)).To(Equal([]byte("hello")))

			res, err = v.Authenticate(ctx, put(ctx, helloSHA256, "jello"), anyPayload)
			Expect(err).NotTo(HaveOccurred(), "the signature covers the hash, not the body")
			_, err = io.ReadAll(res.Body)
			Expect(err).To(MatchError(op.ErrContentSHA256Mismatch))
		})

		It("holds the body to an x-amz-content-sha256 the request does not sign", func(ctx SpecContext) {
			creds := aws.Credentials{AccessKeyID: accessKeyOf("alice"), SecretAccessKey: secretOf("alice")}
			overHello := func(body string, sent ...string) *http.Request {
				req := newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/k", body)
				return auth.SignOverHashForTest(ctx, req, creds, fixedNow(), helloSHA256, sent...)
			}
			res, err := v.Authenticate(ctx, overHello("hello", helloSHA256), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.PayloadSHA256).To(Equal(helloSHA256))
			Expect(io.ReadAll(res.Body)).To(Equal([]byte("hello")))

			res, err = v.Authenticate(ctx, overHello("jello", helloSHA256), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			_, err = io.ReadAll(res.Body)
			Expect(err).To(MatchError(op.ErrContentSHA256Mismatch), "a body other than the one the signed hash names")

			// A captured request with UNSIGNED-PAYLOAD prepended: the last
			// value is the one read, so the substituted body is still checked.
			res, err = v.Authenticate(ctx, overHello("jello", "UNSIGNED-PAYLOAD", helloSHA256), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.PayloadSHA256).To(Equal(helloSHA256))
			Expect(res.Body).NotTo(BeNil(), "a body the signed hash names is verified")
			_, err = io.ReadAll(res.Body)
			Expect(err).To(MatchError(op.ErrContentSHA256Mismatch), "a prepended UNSIGNED-PAYLOAD skips nothing")

			jello := sha256.Sum256([]byte("jello"))
			for _, sent := range [][]string{
				{hex.EncodeToString(jello[:])}, {"UNSIGNED-PAYLOAD"}, {streamingUnsignedTrailer}, {helloSHA256, "UNSIGNED-PAYLOAD"},
			} {
				_, err = v.Authenticate(ctx, overHello("jello", sent...), anyPayload)
				Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch), "x-amz-content-sha256 %q under a signature over hello's hash", sent)
			}
		})

		It("decodes an aws-chunked payload, with its decoded length", func(ctx SpecContext) {
			req := unsignedPut(ctx, streamingUnsignedTrailer, helloWorldTrailerBody)
			req.Header.Set("X-Amz-Decoded-Content-Length", "11")
			res, err := v.Authenticate(ctx, signedAs(ctx, req, "alice"), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.PayloadSHA256).To(Equal(streamingUnsignedTrailer))
			Expect(res.ContentLength).To(BeEquivalentTo(11))
			Expect(io.ReadAll(res.Body)).To(Equal([]byte("hello world")))

			signed := signedChunkedPut(ctx, func() *http.Request {
				return httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
			}, "alice", []byte("hello world"), 4, fixedNow())
			res, err = v.Authenticate(ctx, signed, anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.ContentLength).To(BeEquivalentTo(11))
			Expect(io.ReadAll(res.Body)).To(Equal([]byte("hello world")))
		})

		It("offers an aws-chunked trailer payload's CRC32 trailer once its body has ended, and no trailers for other payloads", func(ctx SpecContext) {
			crc32 := func(t op.Trailers) string {
				v, ok := t.Trailer("x-amz-checksum-crc32")
				return fmt.Sprintf("%q %t", v, ok)
			}
			req := unsignedPut(ctx, streamingUnsignedTrailer, helloWorldTrailerBody)
			req.Header.Set("X-Amz-Decoded-Content-Length", "11")
			req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
			res, err := v.Authenticate(ctx, signedAs(ctx, req, "alice"), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Trailers).NotTo(BeNil())
			Expect(crc32(res.Trailers)).To(Equal(`"" false`), "before the body has ended")
			Expect(io.ReadAll(res.Body)).To(Equal([]byte("hello world")))
			Expect(crc32(res.Trailers)).To(Equal(`"DUoRhQ==" true`), "once the body has ended")

			signed := signedChunkedPut(ctx, func() *http.Request {
				return httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
			}, "alice", []byte("hello world"), 4, fixedNow())
			res, err = v.Authenticate(ctx, signed, anyPayload)
			Expect(err).NotTo(HaveOccurred())
			// BeNil passes a typed nil; an untyped nil interface prints as <nil>.
			Expect(fmt.Sprintf("%T", res.Trailers)).To(Equal("<nil>"), "plain aws-chunked")
			res, err = v.Authenticate(ctx, put(ctx, helloSHA256, "hello"), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(fmt.Sprintf("%T", res.Trailers)).To(Equal("<nil>"), "a signed single chunk")
		})

		// The trailer list as HTTP writes one: the white space around a
		// member is no part of the name (docs/ceph-upstream-bugs.md,
		// "radosgw splits x-amz-trailer on commas alone, so a name listed
		// after white space is never found").
		DescribeTable("offers a trailer the list names with white space around the name",
			func(ctx SpecContext, listed string) {
				req := unsignedPut(ctx, streamingUnsignedTrailer, helloWorldTrailerBody)
				req.Header.Set("X-Amz-Decoded-Content-Length", "11")
				req.Header.Set("X-Amz-Trailer", listed)
				res, err := v.Authenticate(ctx, signedAs(ctx, req, "alice"), anyPayload)
				Expect(err).NotTo(HaveOccurred())
				Expect(io.ReadAll(res.Body)).To(Equal([]byte("hello world")))
				got, ok := res.Trailers.Trailer("x-amz-checksum-crc32")
				Expect([]any{got, ok}).To(Equal([]any{"DUoRhQ==", true}))
			},
			Entry("after a comma and a space", "x-amz-meta-note, x-amz-checksum-crc32"),
			Entry("after a comma and a tab", "x-amz-meta-note,\tx-amz-checksum-crc32"),
			Entry("before a space and the comma", "x-amz-checksum-crc32 ,x-amz-meta-note"),
		)

		// Prepending the instance after the request is signed leaves the
		// signature valid, since the canonical request covers the last
		// instance alone; the authenticator refuses the repetition rather
		// than read names from an instance no signature fixed.
		It("refuses a request that carries x-amz-trailer twice, which HTTP reads as one list", func(ctx SpecContext) {
			trailerPut := func() *http.Request {
				req := unsignedPut(ctx, streamingUnsignedTrailer, helloWorldTrailerBody)
				req.Header.Set("X-Amz-Decoded-Content-Length", "11")
				req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
				return signedAs(ctx, req, "alice")
			}
			res, err := v.Authenticate(ctx, trailerPut(), anyPayload)
			Expect(err).NotTo(HaveOccurred(), "the one-instance request authenticates")
			Expect(res.Trailers).NotTo(BeNil())

			repeated := trailerPut()
			repeated.Header["X-Amz-Trailer"] = append([]string{"x-amz-checksum-sha256"}, repeated.Header["X-Amz-Trailer"]...)
			_, err = v.Authenticate(ctx, repeated, anyPayload)
			Expect(err).To(MatchError(op.ErrInvalidArgument))

			// The refusal holds for a payload that carries no trailer at all.
			plain := unsignedPut(ctx, helloSHA256, "hello")
			plain.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
			single := signedAs(ctx, plain, "alice")
			single.Header["X-Amz-Trailer"] = append([]string{"x-amz-checksum-sha256"}, single.Header["X-Amz-Trailer"]...)
			_, err = v.Authenticate(ctx, single, anyPayload)
			Expect(err).To(MatchError(op.ErrInvalidArgument))
		})

		It("hands over no body for an unsigned payload", func(ctx SpecContext) {
			res, err := v.Authenticate(ctx, put(ctx, "UNSIGNED-PAYLOAD", "hello"), anyPayload)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Body).To(BeNil())
			Expect(res.PayloadSHA256).To(Equal("UNSIGNED-PAYLOAD"))
		})

		It("reports a missing x-amz-decoded-content-length only once the signature has verified", func(ctx SpecContext) {
			_, err := v.Authenticate(ctx, put(ctx, streamingUnsignedTrailer, helloWorldTrailerBody), anyPayload)
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			req := unsignedPut(ctx, streamingUnsignedTrailer, helloWorldTrailerBody)
			_, err = v.Authenticate(ctx, signWith(ctx, req, "AKALICE", "not-the-secret", fixedNow()), anyPayload)
			Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
		})
	})
})

// opView is what a registered route saw of its request.
type opView struct {
	body          string
	contentLength int64
	payloadHash   string
	err           error
}

var _ = Describe("Verifier through the s3 handler", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		h     *s3.Handler
		srv   *httptest.Server
		seen  chan opView
	)

	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		store.AddUser(user("alice", nil))
		store.AddUser(user("sue", func(u *meta.UserInfo) { u.Suspended = 1 }))
		env := &op.Env{Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store, Stats: store, Usage: store, Metadata: store, Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
		h = s3.NewHandler(env, auth.New(auth.DefaultConfig(), store, store), s3.Config{})
		seen = make(chan opView, 4)
		// record reads the body to its end, where the verdict arrives, and
		// returns the verdict as the op would.
		record := func(_ context.Context, w http.ResponseWriter, r *op.Request) error {
			body, err := io.ReadAll(r.Body)
			seen <- opView{body: string(body), contentLength: r.ContentLength, payloadHash: r.Header.Get("X-Amz-Content-Sha256"), err: err}
			if err != nil {
				return err
			}
			w.WriteHeader(http.StatusOK)
			return nil
		}
		h.Register("put_obj", record)
		h.Register("multi_object_delete", record)
		srv = httptest.NewTLSServer(h)
		DeferCleanup(srv.Close)
	})

	// client is the SDK's S3 client as config.LoadDefaultConfig configures
	// it, which computes a request checksum whenever the operation supports
	// one; over TLS it sends that checksum as an aws-chunked trailer.
	client := func(secret string) *awss3.Client {
		return awss3.New(awss3.Options{
			Region:                     "us-east-1",
			BaseEndpoint:               aws.String(srv.URL),
			UsePathStyle:               true,
			Credentials:                credentials.NewStaticCredentialsProvider("AKALICE", secret, ""),
			HTTPClient:                 srv.Client(),
			RetryMaxAttempts:           1,
			RequestChecksumCalculation: aws.RequestChecksumCalculationWhenSupported,
		})
	}
	newClientRequest := func(ctx context.Context, method, path, body string) *http.Request {
		req, err := http.NewRequestWithContext(ctx, method, srv.URL+path, strings.NewReader(body))
		Expect(err).NotTo(HaveOccurred())
		return req
	}
	send := func(req *http.Request) (int, string) {
		resp, err := srv.Client().Do(req)
		Expect(err).NotTo(HaveOccurred())
		defer func() { Expect(resp.Body.Close()).To(Succeed()) }()
		body, err := io.ReadAll(resp.Body)
		Expect(err).NotTo(HaveOccurred())
		return resp.StatusCode, string(body)
	}
	serve := func(req *http.Request) (int, string) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec.Code, rec.Body.String()
	}

	It("serves ListBuckets to the reference client and refuses a wrong secret with radosgw's error document", func(ctx SpecContext) {
		out, err := client("secret-alice").ListBuckets(ctx, &awss3.ListBucketsInput{})
		Expect(err).NotTo(HaveOccurred())
		Expect(aws.ToString(out.Owner.ID)).To(Equal("alice"))

		_, err = client("wrong").ListBuckets(ctx, &awss3.ListBucketsInput{})
		apiErr, ok := errors.AsType[smithy.APIError](err)
		Expect(ok).To(BeTrue(), "%v", err)
		Expect(apiErr.ErrorCode()).To(Equal("SignatureDoesNotMatch"))
	})

	It("decodes the aws-chunked trailer upload the reference client sends and hands the op the decoded length", func(ctx SpecContext) {
		_, err := client("secret-alice").PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String("plain"), Key: aws.String("k"), Body: strings.NewReader("hello world"), ContentLength: aws.Int64(11)})
		Expect(err).NotTo(HaveOccurred())
		var got opView
		Expect(seen).To(Receive(&got))
		Expect(got).To(Equal(opView{body: "hello world", contentLength: 11, payloadHash: streamingUnsignedTrailer}))

		req := newClientRequest(ctx, http.MethodPut, "/plain/k2", helloWorldTrailerBody)
		req.Header.Set("X-Amz-Decoded-Content-Length", "11")
		req.Header.Set("X-Amz-Trailer", "x-amz-checksum-crc32")
		code, body := send(signedAt(ctx, withPayloadHash(req, streamingUnsignedTrailer), "alice", time.Now()))
		Expect(code).To(Equal(http.StatusOK), body)
		Expect(seen).To(Receive(&got))
		Expect(got).To(Equal(opView{body: "hello world", contentLength: 11, payloadHash: streamingUnsignedTrailer}))
	})

	// One op of each payload form: what the op reads is the verifying body,
	// and its verdict arrives with the read that ends the payload.
	It("hands a signed aws-chunked payload's verdict to the op that reads it", func(ctx SpecContext) {
		newReq := func() *http.Request { return newClientRequest(ctx, http.MethodPut, "/plain/k", "") }
		code, body := send(signedChunkedPut(ctx, newReq, "alice", []byte("hello world"), 4, time.Now()))
		Expect(code).To(Equal(http.StatusOK), body)
		var got opView
		Expect(seen).To(Receive(&got))
		Expect(got).To(Equal(opView{body: "hello world", contentLength: 11, payloadHash: streamingSigned}))

		req := signedChunkedPut(ctx, newReq, "alice", []byte("hello world"), 4, time.Now())
		stream, err := io.ReadAll(req.Body)
		Expect(err).NotTo(HaveOccurred())
		// The first chunk's signature: the chunk after it is pending, so the
		// mismatch is found mid-payload.
		i := bytes.Index(stream, []byte(";chunk-signature=")) + len(";chunk-signature=")
		stream[i] = map[bool]byte{true: '1', false: '0'}[stream[i] == '0']
		req.Body = io.NopCloser(bytes.NewReader(stream))
		code, body = send(req)
		Expect(code).To(Equal(http.StatusForbidden))
		Expect(body).To(ContainSubstring("<Code>SignatureDoesNotMatch</Code>"))
		Expect(seen).To(Receive(&got))
		Expect(got.err).To(MatchError(op.ErrSignatureDoesNotMatch))
	})

	It("hands a signed single chunk's verdict to the op that reads it", func(ctx SpecContext) {
		const del = `<Delete><Object><Key>k</Key></Object></Delete>`
		digest := sha256.Sum256([]byte(del))
		sum := hex.EncodeToString(digest[:])
		code, body := send(signedAt(ctx, withPayloadHash(newClientRequest(ctx, http.MethodPost, "/plain?delete", del), sum), "alice", time.Now()))
		Expect(code).To(Equal(http.StatusOK), body)
		var got opView
		Expect(seen).To(Receive(&got))
		Expect(got).To(Equal(opView{body: del, contentLength: int64(len(del)), payloadHash: sum}))

		tampered := strings.Replace(del, "<Key>k</Key>", "<Key>K</Key>", 1)
		req := signedAt(ctx, withPayloadHash(newClientRequest(ctx, http.MethodPost, "/plain?delete", del), sum), "alice", time.Now())
		req.Body = io.NopCloser(strings.NewReader(tampered))
		code, body = send(req)
		Expect(code).To(Equal(http.StatusBadRequest))
		Expect(body).To(ContainSubstring("<Code>XAmzContentSHA256Mismatch</Code>"))
		Expect(seen).To(Receive(&got))
		Expect(got.body).To(Equal(tampered), "the op reads every byte before the verdict")
		Expect(got.err).To(MatchError(op.ErrContentSHA256Mismatch))
	})

	It("renders auth failures and a suspended user as radosgw's error documents", func(ctx SpecContext) {
		code, body := serve(signedAt(ctx, newGet(ctx, "http://s3.example.com/"), "sue", time.Now()))
		Expect(code).To(Equal(http.StatusForbidden))
		Expect(body).To(ContainSubstring("<Code>UserSuspended</Code>"))
		req := signedAt(ctx, newGet(ctx, "http://s3.example.com/"), "alice", time.Now())
		req.Header.Set("X-Amz-Date", "20150830T100000Z")
		code, body = serve(req)
		Expect(code).To(Equal(http.StatusForbidden))
		Expect(body).To(ContainSubstring("<Code>RequestTimeTooSkewed</Code>"))
		code, body = serve(newGet(ctx, "http://s3.example.com/?X-Amz-Algorithm=AWS4-HMAC-SHA256&X-Amz-Credential=AKALICE%2F20150830%2Fus-east-1%2Fs3%2Faws4_request&X-Amz-Date=20150830T123600Z&X-Amz-Expires=1&X-Amz-SignedHeaders=host&X-Amz-Signature=00"))
		Expect(code).To(Equal(http.StatusForbidden))
		Expect(body).To(ContainSubstring("<Code>AccessDenied</Code><Message>The pre-signed URL has expired</Message>"))
	})

	// The key is unknown: a form the route refuses is 501 from authentication,
	// a form it takes goes on to the key lookup and is 403 InvalidAccessKeyId,
	// so the status shows which side of the whitelist the route sits on at
	// that release
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5899-L5969 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L6466-L6540 at v20.2.4).
	DescribeTable("answers the dispatched route's payload forms at the cluster's release",
		func(ctx SpecContext, rel denc.Release, method, target, hash string, wantStatus int, wantCode string) {
			Expect(cephlink.Release()).To(Equal(rel), "a spec of one release carries its label")
			rs := cephsite.New(ctx, cephsite.Config{})
			env := &op.Env{Zone: rs, Users: rs, Accounts: rs, Buckets: rs, Objects: rs, Multipart: rs, Stats: rs, Usage: rs, Metadata: rs, Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
			// Dispatch refuses ?website before authentication while the website API is off.
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_enable_static_website": "true"})
			rh := s3.NewHandler(env, auth.New(auth.DefaultConfig(), rs, rs), s3.Config{})
			req := withPayloadHash(newBodyRequest(ctx, method, "http://s3.example.com"+target, "hello"), hash)
			if strings.HasPrefix(hash, "STREAMING-") {
				req.Header.Set("X-Amz-Decoded-Content-Length", "5")
			}
			rec := httptest.NewRecorder()
			rh.ServeHTTP(rec, signWith(ctx, req, "AKNOBODY", "x", time.Now()))
			Expect(rec.Code).To(Equal(wantStatus), rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<Code>" + wantCode + "</Code>"))
		},
		Entry("DELETE object takes a signed body on Squid", cephtest.On(denc.Squid), denc.Squid, http.MethodDelete, "/plain/k", helloSHA256, 403, "InvalidAccessKeyId"),
		Entry("DELETE object takes no aws-chunked body on Squid", cephtest.On(denc.Squid), denc.Squid, http.MethodDelete, "/plain/k", streamingSigned, 501, "NotImplemented"),
		Entry("DELETE object takes a signed body on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, http.MethodDelete, "/plain/k", helloSHA256, 403, "InvalidAccessKeyId"),
		Entry("DELETE object takes no aws-chunked body on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, http.MethodDelete, "/plain/k", streamingSigned, 501, "NotImplemented"),
		Entry("GET ?logging takes no signed body on Squid", cephtest.On(denc.Squid), denc.Squid, http.MethodGet, "/plain?logging", helloSHA256, 501, "NotImplemented"),
		Entry("GET ?logging takes one on Tentacle", cephtest.On(denc.Tentacle), denc.Tentacle, http.MethodGet, "/plain?logging", helloSHA256, 403, "InvalidAccessKeyId"),
		Entry("POST ?restore is a form upload on Squid and takes no signed body", cephtest.On(denc.Squid), denc.Squid, http.MethodPost, "/plain/k?restore", helloSHA256, 501, "NotImplemented"),
		Entry("POST ?restore is restore_obj on Tentacle and takes one", cephtest.On(denc.Tentacle), denc.Tentacle, http.MethodPost, "/plain/k?restore", helloSHA256, 403, "InvalidAccessKeyId"),
		Entry("DELETE ?website takes one, radosgw typing it as SET_BUCKET_WEBSITE", cephtest.On(denc.Squid), denc.Squid, http.MethodDelete, "/plain?website", helloSHA256, 403, "InvalidAccessKeyId"),
		Entry("POST ?delete takes one", cephtest.On(denc.Squid), denc.Squid, http.MethodPost, "/plain?delete", helloSHA256, 403, "InvalidAccessKeyId"),
		Entry("CompleteMultipartUpload takes no aws-chunked body", cephtest.On(denc.Squid), denc.Squid, http.MethodPost, "/plain/k?uploadId=u", streamingSigned, 501, "NotImplemented"),
		Entry("UploadPart takes an aws-chunked body", cephtest.On(denc.Tentacle), denc.Tentacle, http.MethodPut, "/plain/k?uploadId=u&partNumber=1", streamingSigned, 403, "InvalidAccessKeyId"),
	)
})
