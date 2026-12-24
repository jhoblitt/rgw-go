package auth_test

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/sha1" //nolint:gosec // SigV2 signs with HMAC-SHA1
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// presignedV2 is a presigned SigV2 request for method and path carrying
// query, without its leading '?', and hdr, signed for key with secret over
// sts until expires. The caller spells sts out: it names the x-amz- lines
// in the order the string to sign writes them, the headers' and then the
// query's.
func presignedV2(ctx context.Context, method, path, query string, hdr map[string]string, key, secret, expires, sts string) *http.Request {
	h := hmac.New(sha1.New, []byte(secret))
	h.Write([]byte(sts))
	target := "http://s3.example.com" + path + "?"
	if query != "" {
		target += query + "&"
	}
	target += "AWSAccessKeyId=" + key + "&Expires=" + expires + "&Signature=" + url.QueryEscape(base64.StdEncoding.EncodeToString(h.Sum(nil)))
	var body io.Reader
	if method == http.MethodPut {
		body = strings.NewReader("hello")
	}
	req := httptest.NewRequestWithContext(ctx, method, target, body)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	return req
}

// aliceV2 is presignedV2 for alice, valid at fixedNow.
func aliceV2(ctx context.Context, method, path, query string, hdr map[string]string, sts string) *http.Request {
	return presignedV2(ctx, method, path, query, hdr, accessKeyOf("alice"), secretOf("alice"), v2Expires, sts)
}

// userMeta is the user metadata of attrs, by x-amz- name, its trailing NUL
// cut.
func userMeta(attrs map[string][]byte) map[string]string {
	out := map[string]string{}
	for k, v := range attrs {
		if name, ok := strings.CutPrefix(k, meta.AttrPrefix); ok && strings.HasPrefix(name, "x-amz-meta-") {
			out[name] = strings.TrimSuffix(string(v), "\x00")
		}
	}
	return out
}

// signedAB is the metadata every form below signs, as stored.
var signedAB = map[string]string{"x-amz-meta-a": "1", "x-amz-meta-b": "2"}

var _ = Describe("A presigned SigV2 request's signed meta and session token, wherever its header/query split falls", func() {
	var v *auth.Verifier

	BeforeEach(func() {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, nil, nil)
	})

	// The refusal comes once the request has authenticated, so a request
	// radosgw refuses earlier gets radosgw's error.
	DescribeTable("refuses meta the headers and the query do not make one set of, with radosgw's error first",
		func(ctx SpecContext, build func(context.Context) *http.Request, want OmegaMatcher) {
			_, err := v.Authenticate(ctx, build(ctx), anyPayload)
			Expect(err).To(want)
		},
		Entry("an expired URL", storeless.Spec, func(ctx context.Context) *http.Request {
			return presignedV2(ctx, http.MethodPut, "/b/k", "x-amz-meta-a=2", map[string]string{"X-Amz-Meta-A": "1"},
				accessKeyOf("alice"), secretOf("alice"), "1440000000", "PUT\n\n\n1440000000\nx-amz-meta-a:1\nx-amz-meta-a:2\n/b/k")
		}, SatisfyAll(MatchError(op.ErrAccessDenied), MatchError(ContainSubstring("expired")))),
		Entry("an empty token in the query, refused before the signature as radosgw refuses it", storeless.Spec, func(ctx context.Context) *http.Request {
			return presignedV2(ctx, http.MethodGet, "/b/k", "x-amz-security-token=", nil,
				accessKeyOf("alice"), "not-the-secret", v2Expires, "GET\n\n\n"+v2Expires+"\nx-amz-security-token:\n/b/k")
		}, SatisfyAll(MatchError(op.ErrAccessDenied), MatchError(ContainSubstring("empty security token")))),
	)

	// The refusal relies on this: no header value reaches the string to sign
	// with a CR or LF in it.
	It("gets no CR or LF in a header value through net/http's server", storeless.Spec, func(ctx SpecContext) {
		seen := make(chan string, 1)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			seen <- r.Header.Get("X-Amz-Meta-A")
		}))
		DeferCleanup(srv.Close)
		send := func(header string) string {
			conn, err := (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
			Expect(err).NotTo(HaveOccurred())
			defer func() { Expect(conn.Close()).To(Succeed()) }()
			_, err = io.WriteString(conn, "GET /b/k HTTP/1.1\r\nHost: s3.example.com\r\n"+header+"Connection: close\r\n\r\n")
			Expect(err).NotTo(HaveOccurred())
			resp, err := http.ReadResponse(bufio.NewReader(conn), nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(resp.Body.Close()).To(Succeed())
			return resp.Status
		}
		Expect(send("X-Amz-Meta-A: 1\r\n\tx-amz-meta-b:2\r\n")).To(Equal("200 OK"))
		Expect(seen).To(Receive(Equal("1 x-amz-meta-b:2")), "a continuation line joins with a space")
		Expect(send("X-Amz-Meta-A: 1\rx-amz-meta-b:2\r\n")).To(HavePrefix("400"), "a bare CR")
		Expect(seen).NotTo(Receive())
	})
})
