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
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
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
	It("keeps the 400 a malformed copy source gets before authentication", storeless.Spec, func(ctx SpecContext) {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		h := s3.NewHandler(&op.Env{Metrics: op.NopMetrics{}}, auth.New(cfg, nil, nil), s3.Config{})
		req := httptest.NewRequestWithContext(ctx, http.MethodPut, "http://s3.example.com/b/k", nil)
		req.Header.Set("X-Amz-Copy-Source", "no  slash")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, signedAs(ctx, req, "alice"))
		Expect(rec.Code).To(Equal(http.StatusBadRequest), rec.Body.String())
		Expect(rec.Body.String()).NotTo(ContainSubstring("is signed"))
	})
})
