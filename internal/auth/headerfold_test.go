package auth_test

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// presignedURL is the URL that presigns req for the user id over every header
// it carries, none of them moved into the query.
func presignedURL(ctx context.Context, req *http.Request, id string) string {
	GinkgoHelper()
	q := req.URL.Query()
	q.Set("X-Amz-Expires", "300")
	req.URL.RawQuery = q.Encode()
	creds := aws.Credentials{AccessKeyID: accessKeyOf(id), SecretAccessKey: secretOf(id)}
	signer := v4.NewSigner(func(o *v4.SignerOptions) { o.DisableURIPathEscaping, o.DisableHeaderHoisting = true, true })
	u, _, err := signer.PresignHTTP(ctx, creds, req, "UNSIGNED-PAYLOAD", "s3", "us-east-1", fixedNow())
	Expect(err).NotTo(HaveOccurred())
	return u
}

// sentPut is a PUT of target as alice whose signature, by header or
// presigned, is over name: signed, and which carries the values sent under
// name instead, in order.
func sentPut(ctx context.Context, presigned bool, target, body, name, signed string, sent ...string) *http.Request {
	req := newBodyRequest(ctx, http.MethodPut, "http://s3.example.com"+target, body)
	req.Header.Set(name, signed)
	if presigned {
		req = newBodyRequest(ctx, http.MethodPut, presignedURL(ctx, req, "alice"), body)
	} else {
		signedAs(ctx, req, "alice")
	}
	req.Header.Del(name)
	for _, v := range sent {
		req.Header.Add(name, v)
	}
	return req
}

// signedTrailerPut is a PUT of data to target as alice in one signed
// aws-chunked chunk whose trailer section is lines, under a trailer signature
// over the text canonical. list is its x-amz-trailer.
func signedTrailerPut(ctx context.Context, target, data, list, canonical, lines string) *http.Request {
	mac := func(key []byte, text string) []byte {
		h := hmac.New(sha256.New, key)
		h.Write([]byte(text))
		return h.Sum(nil)
	}
	req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com"+target, nil)
	req.Header.Set("X-Amz-Decoded-Content-Length", strconv.Itoa(len(data)))
	req.Header.Set("X-Amz-Trailer", list)
	signedAs(ctx, withPayloadHash(req, "STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER"), "alice")
	seed, err := hex.DecodeString(signatureOf(req))
	Expect(err).NotTo(HaveOccurred())
	signer := v4.NewStreamSigner(aws.Credentials{AccessKeyID: accessKeyOf("alice"), SecretAccessKey: secretOf("alice")}, "s3", "us-east-1", seed)
	var body strings.Builder
	var sig []byte
	for _, chunk := range []string{data, ""} {
		sig, err = signer.GetSignature(ctx, nil, []byte(chunk), fixedNow())
		Expect(err).NotTo(HaveOccurred())
		fmt.Fprintf(&body, "%x;chunk-signature=%x\r\n%s", len(chunk), sig, chunk)
		if chunk != "" {
			body.WriteString("\r\n")
		}
	}
	day := fixedNow().UTC().Format("20060102")
	key := []byte("AWS4" + secretOf("alice"))
	for _, part := range []string{day, "us-east-1", "s3", "aws4_request"} {
		key = mac(key, part)
	}
	sum := sha256.Sum256([]byte(canonical))
	trailer := mac(key, strings.Join([]string{
		"AWS4-HMAC-SHA256-TRAILER", fixedNow().UTC().Format("20060102T150405Z"), day + "/us-east-1/s3/aws4_request",
		hex.EncodeToString(sig), hex.EncodeToString(sum[:]),
	}, "\n"))
	fmt.Fprintf(&body, "%sx-amz-trailer-signature:%x\r\n\r\n", lines, trailer)
	req.Body, req.ContentLength = io.NopCloser(strings.NewReader(body.String())), int64(body.Len())
	req.Header.Set("Content-Length", strconv.Itoa(body.Len()))
	return req
}

var _ = Describe("a signed header whose signature folds its white space", func() {
	type gateway struct {
		rel   denc.Release
		store *memstore.Store
		env   *op.Env
		h     *s3.Handler
		ran   []string // the value each stubbed op's request holds under want
		want  string
	}
	var gateways []*gateway

	BeforeEach(func(ctx SpecContext) {
		gateways = nil
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			cfg := auth.DefaultConfig()
			cfg.Now = fixedNow
			if storeless.Current() {
				env := &op.Env{Metrics: op.NopMetrics{}}
				gateways = append(gateways, &gateway{rel: rel, env: env, h: s3.NewHandler(env, auth.New(cfg, nil, nil), s3.Config{})})
				continue
			}
			g := &gateway{rel: rel, store: memstore.New(memstore.Config{Release: rel, Now: fixedNow})}
			alice := g.store.AddUser(user("alice", nil))
			_, err := g.store.CreateBucket(ctx, op.CreateBucketParams{Name: "b", Owner: meta.UserOwner(alice.Info.UserID)})
			Expect(err).NotTo(HaveOccurred())
			g.env = &op.Env{
				Zone: g.store, Users: g.store, Accounts: g.store, Buckets: g.store, Objects: g.store, Multipart: g.store,
				Stats: g.store, Usage: g.store, Metadata: g.store, Authz: &opfakes.FakeAuthorizer{}, Metrics: op.NopMetrics{},
			}
			g.h = s3.NewHandler(g.env, auth.New(cfg, g.store, g.store), s3.Config{})
			gateways = append(gateways, g)
		}
	})

	// stub has g's object writes record the value they are given and do
	// nothing else.
	stub := func(g *gateway, name string) {
		g.want = name
		for _, route := range []string{"put_obj", "copy_obj", "post_obj"} {
			g.h.Register(route, func(_ context.Context, w http.ResponseWriter, r *op.Request) error {
				v, _ := op.HeaderValue(r.Header, g.want)
				g.ran = append(g.ran, v)
				w.WriteHeader(http.StatusNoContent)
				return nil
			})
		}
	}
	serve := func(g *gateway, req *http.Request) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		g.h.ServeHTTP(rec, req)
		return rec
	}
	expectRefused := func(rec *httptest.ResponseRecorder, name, what string) {
		GinkgoHelper()
		Expect(rec.Code).To(Equal(http.StatusBadRequest), "%s: %s", what, rec.Body.String())
		Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"), what)
		Expect(rec.Body.String()).To(ContainSubstring("<Message>"+strings.ToLower(name)+" is signed"), what)
		Expect(rec.Body.String()).NotTo(ContainSubstring("c-a-n-a-r-y"), "%s: the refusal holds the value", what)
	}

	DescribeTable("is refused before any op, by header and presigned, and served with single spaces",
		func(ctx SpecContext, name, single string) {
			double := strings.ReplaceAll(single, " ", "  ")
			Expect(double).NotTo(Equal(single))
			for _, g := range gateways {
				stub(g, name)
				for _, presigned := range []bool{false, true} {
					what := fmt.Sprintf("%s, presigned %t", g.rel, presigned)
					for _, signed := range []string{single, double} {
						g.ran = nil
						expectRefused(serve(g, sentPut(ctx, presigned, "/b/k", "x", name, signed, double)), name, what)
						expectRefused(serve(g, sentPut(ctx, presigned, "/b/k", "x", name, signed, strings.ReplaceAll(single, " ", " \t"))), name, what)
						expectRefused(serve(g, sentPut(ctx, presigned, "/b/k", "x", name, signed, single+" ")), name, what)
						Expect(g.ran).To(BeEmpty(), what)
						rec := serve(g, sentPut(ctx, presigned, "/b/k", "x", name, signed, single))
						Expect(rec.Code).To(Equal(http.StatusNoContent), "%s: %s", what, rec.Body.String())
						Expect(g.ran).To(Equal([]string{single}), what)
					}
				}
			}
		},
		Entry("the copy source", "X-Amz-Copy-Source", "/b/c-a-n-a-r-y b"),
		Entry("the tag set", "X-Amz-Tagging", "k=c-a-n-a-r-y b"),
		Entry("the expected owner", "X-Amz-Expected-Bucket-Owner", "c-a-n-a-r-y b"),
		Entry("the storage class", "X-Amz-Storage-Class", "c-a-n-a-r-y b"),
		Entry("the read grant", "X-Amz-Grant-Read", "id=c-a-n-a-r-y b"),
		Entry("the write grant", "X-Amz-Grant-Write", "id=c-a-n-a-r-y b"),
		Entry("the read ACP grant", "X-Amz-Grant-Read-Acp", "id=c-a-n-a-r-y b"),
		Entry("the write ACP grant", "X-Amz-Grant-Write-Acp", "id=c-a-n-a-r-y b"),
		Entry("the full control grant", "X-Amz-Grant-Full-Control", "id=c-a-n-a-r-y b"),
		Entry("the KMS key id", "X-Amz-Server-Side-Encryption-Aws-Kms-Key-Id", "c-a-n-a-r-y b"),
		Entry("the website redirect", "X-Amz-Website-Redirect-Location", "/c-a-n-a-r-y b"),
		Entry("the MFA serial and code", "X-Amz-Mfa", "c-a-n-a-r-y 123456"),
		Entry("a header rgw-go does not know", "X-Amz-Added-Later", "c-a-n-a-r-y b"),
		Entry("If-Match", "If-Match", `"c-a-n-a-r-y", "b"`),
		Entry("If-None-Match", "If-None-Match", `"c-a-n-a-r-y", "b"`),
		Entry("If-Modified-Since in ISO 8601 form", "If-Modified-Since", "1994-11-06T08:49:37. 5Z"),
		Entry("If-Unmodified-Since in ISO 8601 form", "If-Unmodified-Since", "1994-11-06T08:49:37. 5Z"),
		Entry("the range", "Range", "bytes=0-1, 3-4"),
		Entry("the origin", "Origin", "c-a-n-a-r-y b"),
		Entry("the method a CORS rule judges", "Access-Control-Request-Method", "c-a-n-a-r-y b"),
		Entry("the referer", "Referer", "c-a-n-a-r-y b"),
		Entry("the scheme a proxy forwards", "X-Forwarded-Proto", "c-a-n-a-r-y b"),
		Entry("the address a proxy forwards", "X-Forwarded-For", "192.0.2.1, 192.0.2.2"),
	)

	It("is judged by its last value, the one the canonical headers and the handlers take", func(ctx SpecContext) {
		for _, g := range gateways {
			stub(g, "X-Amz-Tagging")
			for _, presigned := range []bool{false, true} {
				rec := serve(g, sentPut(ctx, presigned, "/b/k", "x", "X-Amz-Tagging", "a=1 2", "a=1  2", "a=1 2"))
				Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
				expectRefused(serve(g, sentPut(ctx, presigned, "/b/k", "x", "X-Amz-Tagging", "a=1 2", "a=1 2", "a=1  2")), "x-amz-tagging", "last")
				rec = serve(g, sentPut(ctx, presigned, "/b/k", "x", "X-Amz-Tagging", "a=1 2", "a=1 2", ""))
				Expect(rec.Code).To(Equal(http.StatusForbidden), "an empty value has a canonical line of its own: %s", rec.Body.String())
			}
			Expect(g.ran).To(Equal([]string{"a=1 2", "a=1 2"}))
		}
	})

	It("is refused of an aws-chunked upload, whose seed signature covers the header", func(ctx SpecContext) {
		for _, g := range gateways {
			stub(g, "X-Amz-Tagging")
			for _, sent := range []string{"a=1 2", "a=1  2"} {
				req := signedChunkedPut(ctx, func() *http.Request {
					req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
					req.Header.Set("X-Amz-Tagging", "a=1 2")
					return req
				}, "alice", []byte("hello"), 5, fixedNow())
				req.Header.Set("X-Amz-Tagging", sent)
				rec := serve(g, req)
				if sent == "a=1 2" {
					Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
					continue
				}
				expectRefused(rec, "x-amz-tagging", "aws-chunked")
			}
			Expect(g.ran).To(Equal([]string{"a=1 2"}))
		}
	})

	It("is answered 403 when it is not signed, with a run or without", func(ctx SpecContext) {
		for _, g := range gateways {
			stub(g, "X-Amz-Tagging")
			for _, sent := range []string{"a=1 2", "a=1  2"} {
				req := signedAs(ctx, newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/k", "x"), "alice")
				req.Header.Set("X-Amz-Tagging", sent)
				rec := serve(g, req)
				Expect(rec.Code).To(Equal(http.StatusForbidden), rec.Body.String())
				Expect(rec.Body.String()).To(ContainSubstring("<Code>AccessDenied</Code>"))
			}
			Expect(g.ran).To(BeEmpty())
		}
	})

	It("keeps the 400 a malformed copy source gets before authentication", storeless.Spec, func(ctx SpecContext) {
		for _, g := range gateways {
			req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
			req.Header.Set("X-Amz-Copy-Source", "no  slash")
			rec := serve(g, signedAs(ctx, req, "alice"))
			Expect(rec.Code).To(Equal(http.StatusBadRequest), rec.Body.String())
			Expect(rec.Body.String()).NotTo(ContainSubstring("is signed"))
		}
	})

	It("copies the key and stores the tags whose spaces are percent-encoded", func(ctx SpecContext) {
		for _, g := range gateways {
			for path, body := range map[string]string{"/b/a%20b": "one", "/b/a%20%20b": "two"} {
				rec := serve(g, signedAs(ctx, newBodyRequest(ctx, http.MethodPut, "http://s3.example.com"+path, body), "alice"))
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
			}
			for _, presigned := range []bool{false, true} {
				rec := serve(g, sentPut(ctx, presigned, "/b/dst", "", "X-Amz-Copy-Source", "/b/a%20%20b", "/b/a%20%20b"))
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
				got := serve(g, signedAs(ctx, newGet(ctx, "http://s3.example.com/b/dst"), "alice"))
				Expect(got.Body.String()).To(Equal("two"), "%s", g.rel)

				rec = serve(g, sentPut(ctx, presigned, "/b/tagged", "x", "X-Amz-Tagging", "a=1%20%202", "a=1%20%202"))
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
				b, err := g.store.GetBucket(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				st, err := g.store.StatObject(ctx, b, meta.ObjKey{Name: "tagged"})
				Expect(err).NotTo(HaveOccurred())
				Expect(tags.Decode(denc.NewDecoder(st.Attrs[tags.Attr])).Tags).To(Equal([]tags.Tag{{Key: "a", Value: "1  2"}}))
			}
		}
	})

	It("is served as sent in user metadata, whose run its client means to keep", func(ctx SpecContext) {
		for _, g := range gateways {
			for _, presigned := range []bool{false, true} {
				rec := serve(g, sentPut(ctx, presigned, "/b/m", "x", "X-Amz-Meta-Note", "a  b", "a  b"))
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
				b, err := g.store.GetBucket(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				st, err := g.store.StatObject(ctx, b, meta.ObjKey{Name: "m"})
				Expect(err).NotTo(HaveOccurred())
				Expect(userMeta(st.Attrs)).To(Equal(map[string]string{"x-amz-meta-note": "a  b"}))
			}
		}
	})

	It("is taken in a date condition of asctime's form", func(ctx SpecContext) {
		for _, g := range gateways {
			rec := serve(g, signedAs(ctx, newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/src", "x"), "alice"))
			Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
			for _, c := range []struct {
				name, date string
				code       int
			}{
				{"X-Amz-Copy-Source-If-Unmodified-Since", "Thu Aug  6 08:49:37 2015", http.StatusPreconditionFailed},
				{"X-Amz-Copy-Source-If-Unmodified-Since", "Sun Sep  6 08:49:37 2015", http.StatusOK},
				{"X-Amz-Copy-Source-If-Modified-Since", "Thu Aug  6 08:49:37 2015", http.StatusOK},
			} {
				req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/dst", nil)
				req.Header.Set("X-Amz-Copy-Source", "/b/src")
				req.Header.Set(c.name, c.date)
				rec := serve(g, signedAs(ctx, req, "alice"))
				Expect(rec.Code).To(Equal(c.code), "%s: %s: %s", c.name, c.date, rec.Body.String())
			}
		}
	})

	It("is served in a trailer list", func(ctx SpecContext) {
		for _, g := range gateways {
			stub(g, "X-Amz-Trailer")
			rec := serve(g, sentPut(ctx, false, "/b/k", "x", "X-Amz-Trailer", "x-amz-meta-a,  x-amz-meta-b", "x-amz-meta-a,  x-amz-meta-b"))
			Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
		}
	})

	It("is served to a SigV2 request, which signs the value as sent, and to an anonymous one", func(ctx SpecContext) {
		const sent = "a=1  2"
		for _, g := range gateways {
			stub(g, "X-Amz-Tagging")
			hdr := map[string]string{"X-Amz-Tagging": sent}
			header := headerV2(ctx, http.MethodPut, "/b/k", "x", hdr, "PUT\n\n\n"+v2Date+"\nx-amz-tagging:"+sent+"\n/b/k")
			presigned := aliceV2(ctx, http.MethodPut, "/b/k", "", hdr, "PUT\n\n\n"+v2Expires+"\nx-amz-tagging:"+sent+"\n/b/k")
			anonymous := newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/k", "x")
			anonymous.Header.Set("X-Amz-Tagging", sent)
			for _, req := range []*http.Request{header, presigned, anonymous} {
				rec := serve(g, req)
				Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
			}
			Expect(g.ran).To(Equal([]string{sent, sent, sent}))

			folded := headerV2(ctx, http.MethodPut, "/b/k", "x", map[string]string{"X-Amz-Tagging": "a=1 2"},
				"PUT\n\n\n"+v2Date+"\nx-amz-tagging:"+sent+"\n/b/k")
			rec := serve(g, folded)
			Expect(rec.Code).To(Equal(http.StatusForbidden), "another value is another SigV2 signature's: %s", rec.Body.String())
		}
	})

	// docs/differences.md states what these leave open.
	DescribeTable("is served outside x-amz-, signed, with the value as sent, where no decision rests on it or it is a policy key",
		func(ctx SpecContext, name, signed, sent string) {
			for _, g := range gateways {
				stub(g, name)
				for _, presigned := range []bool{false, true} {
					g.ran = nil
					rec := serve(g, sentPut(ctx, presigned, "/b/k", "x", name, signed, sent))
					Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
					Expect(g.ran).To(Equal([]string{sent}))
				}
			}
		},
		Entry("a header a write stores", "Cache-Control", "no-cache, private", "no-cache,  private"),
		Entry("a type", "Content-Type", "text/plain; charset=utf-8", "text/plain;  charset=utf-8"),
		Entry("the user agent", "User-Agent", "a b", "a  b"),
		Entry("a date that begins with a day's name", "If-Modified-Since", "Sun Nov 6 08:49:37 1994", "Sun Nov  6 08:49:37 1994"),
	)

	// The frontend trims the space before the verifier has the value, so this
	// one refusal stands behind that trim.
	It("replaces no object where a signed If-None-Match of * reaches the verifier with a space after it", func(ctx SpecContext) {
		for _, g := range gateways {
			for _, c := range []struct {
				sent string
				code int
			}{{"*", http.StatusOK}, {"*", http.StatusPreconditionFailed}, {"* ", http.StatusBadRequest}} {
				body := "one"
				if c.code != http.StatusOK {
					body = "two"
				}
				rec := serve(g, sentPut(ctx, false, "/b/once", body, "If-None-Match", "*", c.sent))
				Expect(rec.Code).To(Equal(c.code), "%s %q: %s", g.rel, c.sent, rec.Body.String())
			}
			got := serve(g, signedAs(ctx, newGet(ctx, "http://s3.example.com/b/once"), "alice"))
			Expect(got.Body.String()).To(Equal("one"), "%s", g.rel)
		}
	})

	It("is served as sent in a condition the request does not sign", func(ctx SpecContext) {
		for _, g := range gateways {
			for name, sent := range map[string]string{"If-None-Match": `"a",  "b"`, "Range": "bytes=0-1,  3-4", "Origin": "a  b"} {
				stub(g, name)
				g.ran = nil
				req := signedAs(ctx, newBodyRequest(ctx, http.MethodPut, "http://s3.example.com/b/k", "x"), "alice")
				req.Header.Set(name, sent)
				rec := serve(g, req)
				Expect(rec.Code).To(Equal(http.StatusNoContent), "%s: %s", name, rec.Body.String())
				Expect(g.ran).To(Equal([]string{sent}))
			}
		}
	})

	// The canonical trailers hold a value as sent, and only CRLF ends a
	// section's line, so a value holding a bare LF spells the next line of the
	// text its signature covers.
	It("has a trailer whose bare LF spells two canonical lines answered BadDigest, with nothing stored", func(ctx SpecContext) {
		const crc = "x-amz-checksum-crc32:NhCmhg==" // of hello
		for _, g := range gateways {
			for _, c := range []struct{ list, canonical, lines, code string }{
				{"x-amz-checksum-crc32,x-amz-meta-a", crc + "\nx-amz-meta-a:v\n", crc + "\r\nx-amz-meta-a:v\r\n", ""},
				{"x-amz-checksum-crc32,x-amz-aaa", "x-amz-aaa:v\n" + crc + "\n", "x-amz-aaa:v\r\n" + crc + "\r\n", ""},
				// The checksum's value takes in the next line.
				{"x-amz-checksum-crc32,x-amz-meta-a", crc + "\nx-amz-meta-a:v\n", crc + "\nx-amz-meta-a:v\r\n", "BadDigest"},
				// The line before takes in the checksum, which is then absent.
				{"x-amz-checksum-crc32,x-amz-aaa", "x-amz-aaa:v\n" + crc + "\n", "x-amz-aaa:v\n" + crc + "\r\n", "BadDigest"},
			} {
				what := fmt.Sprintf("%s %q", g.rel, c.lines)
				rec := serve(g, signedTrailerPut(ctx, "/b/lf", "hello", c.list, c.canonical, c.lines))
				b, err := g.store.GetBucket(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				if c.code == "" {
					Expect(rec.Code).To(Equal(http.StatusOK), "%s: %s", what, rec.Body.String())
					st, serr := g.store.StatObject(ctx, b, meta.ObjKey{Name: "lf"})
					Expect(serr).NotTo(HaveOccurred(), what)
					Expect(st.Exists).To(BeTrue(), what)
					_, err = g.store.DeleteObject(ctx, b, meta.ObjKey{Name: "lf"}, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred(), what)
					continue
				}
				Expect(rec.Code).To(Equal(http.StatusBadRequest), "%s: %s", what, rec.Body.String())
				Expect(rec.Body.String()).To(ContainSubstring("<Code>"+c.code+"</Code>"), what)
				st, err := g.store.StatObject(ctx, b, meta.ObjKey{Name: "lf"})
				Expect(err).NotTo(HaveOccurred(), what)
				Expect(st.Exists).To(BeFalse(), what)
			}
		}
	})

	// The frontend trims a value's ends, whatever lines it was sent on, and
	// net/http joins two lines with one space, a blank line between them with
	// one more.
	It("is refused where continuation lines give it a run, and served trimmed where they end it in white space", func(ctx SpecContext) {
		for _, g := range gateways {
			stub(g, "X-Amz-Copy-Source")
			c := throughFrontend(ctx, g.h)
			served := 0
			for lines, want := range map[string]int{
				"/b/a b":                http.StatusNoContent,
				" \t/b/a b \t":          http.StatusNoContent,
				"/b/a\r\n b":            http.StatusNoContent,
				"/b/a b\r\n ":           http.StatusNoContent,
				"/b/a b\r\n\t\r\n ":     http.StatusNoContent,
				"/b/a\r\n b\r\n \t":     http.StatusNoContent,
				"/b/a\r\n \r\n b":       http.StatusBadRequest,
				"/b/a\r\n \r\n b\r\n ":  http.StatusBadRequest,
				"/b/a  b\r\n ":          http.StatusBadRequest,
				"/b/a \t\r\n b\r\n\t c": http.StatusForbidden,
			} {
				req := sentPut(ctx, false, "/b/k", "", "X-Amz-Copy-Source", "/b/a b", "/b/a b")
				code, body := c.send(ctx, req, map[string]string{"X-Amz-Copy-Source": lines})
				Expect(code).To(Equal(want), "%s %q: %s", g.rel, lines, body)
				if want == http.StatusNoContent {
					served++
				}
			}
			Expect(g.ran).To(HaveEach("/b/a b"))
			Expect(g.ran).To(HaveLen(served))
		}
	})

	It("reaches a browser upload, whose policy signs no header", func(ctx SpecContext) {
		for _, g := range gateways {
			stub(g, "X-Amz-Added-Later")
			req := newBodyRequest(ctx, http.MethodPost, "http://s3.example.com/b", "--X--\r\n")
			req.Header.Set("Content-Type", "multipart/form-data; boundary=X")
			req.Header.Set("X-Amz-Added-Later", "a  b")
			rec := serve(g, req)
			Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
			Expect(g.ran).To(Equal([]string{"a  b"}))
		}
	})
})
