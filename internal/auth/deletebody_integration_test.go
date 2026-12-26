//go:build integration

package auth_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("A DeleteObject sent with a chunked transfer encoding", cephtest.CheckCluster, func() {
	del := func(ctx context.Context, g *uploadGateway, target, hash, body string) *http.Request {
		GinkgoHelper()
		req, err := http.NewRequestWithContext(ctx, http.MethodDelete, g.srv.URL+target, nil)
		Expect(err).NotTo(HaveOccurred())
		signedAt(ctx, withPayloadHash(req, hash), "alice", time.Now())
		// The transport sends the framing of an empty body only when told to.
		req.Body, req.ContentLength, req.TransferEncoding = io.NopCloser(strings.NewReader(body)), -1, []string{"chunked"}
		return req
	}
	exists := func(ctx context.Context, g *uploadGateway) bool {
		GinkgoHelper()
		st, err := g.store.StatObject(ctx, g.plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		return st.Exists
	}

	It("is served when it is signed over the empty body, and deletes nothing when it is signed over another", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
		for name, r := range map[string]struct{ target, hash, body string }{
			"another body, sent":           {"/plain/k", helloSHA256, "hello"},
			"another body, not sent":       {"/plain/k", helloSHA256, ""},
			"the empty hash in upper case": {"/plain/k", strings.ToUpper(emptySHA256), ""},
			"no hash":                      {"/plain/k", "x", ""},
			"another body, a version":      {"/plain/k?versionId=null", helloSHA256, "hello"},
		} {
			code, body := g.send(del(ctx, g, r.target, r.hash, r.body))
			Expect(*g.asked.Load()).To(Equal(framed{chunked: true, hash: r.hash}), name)
			Expect(code).To(Equal(http.StatusBadRequest), "%s: %s", name, body)
			Expect(body).To(ContainSubstring("<Code>XAmzContentSHA256Mismatch</Code>"), name)
			Expect(exists(ctx, g)).To(BeTrue(), name)
		}
		code, body := g.send(del(ctx, g, "/plain/k", emptySHA256, ""))
		Expect(code).To(Equal(http.StatusNoContent), body)
		Expect(exists(ctx, g)).To(BeFalse())
	})

	It("is served when it is signed UNSIGNED-PAYLOAD, which says nothing of a body", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		for _, sent := range []string{"", "hello"} {
			g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
			code, body := g.send(del(ctx, g, "/plain/k", "UNSIGNED-PAYLOAD", sent))
			Expect(code).To(Equal(http.StatusNoContent), "%q: %s", sent, body)
			Expect(exists(ctx, g)).To(BeFalse(), "%q", sent)
		}
	})

	It("is refused as main's radosgw refuses it, after its bucket is found and before its requester is authorized", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		g.store.AddUser(user("bob", nil))
		g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
		code, body := g.send(del(ctx, g, "/missing/k", helloSHA256, "hello"))
		Expect(code).To(Equal(http.StatusNotFound), body)
		code, body = g.send(del(ctx, g, "/plain/k", streamingSigned, "0\r\n\r\n"))
		Expect(code).To(Equal(http.StatusNotImplemented), "aws-chunked: %s", body)
		req := del(ctx, g, "/plain/k", helloSHA256, "hello")
		signedAt(ctx, req, "bob", time.Now())
		code, body = g.send(req)
		Expect(code).To(Equal(http.StatusBadRequest), body)
		Expect(exists(ctx, g)).To(BeTrue())
	})

	It("deletes nothing when anything its signature covers is changed", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
		for name, change := range map[string]func(*http.Request){
			"another body's hash made the empty one's": func(r *http.Request) { r.Header.Set("X-Amz-Content-Sha256", emptySHA256) },
			"the key":     func(r *http.Request) { r.URL.Path = "/plain/k" },
			"a version":   func(r *http.Request) { r.URL.RawQuery = "versionId=null" },
			"a condition": func(r *http.Request) { r.Header.Set("X-Amz-If-Match-Size", "4") },
		} {
			target, hash := "/plain/k", emptySHA256
			switch name {
			case "the key":
				target = "/plain/other"
			case "another body's hash made the empty one's":
				hash = helloSHA256
			}
			req := del(ctx, g, target, hash, "")
			change(req)
			code, body := g.send(req)
			Expect(code).To(Equal(http.StatusForbidden), "%s: %s", name, body)
			Expect(exists(ctx, g)).To(BeTrue(), name)
		}
	})

	It("does not read the body that it is sent over the empty hash", func(ctx SpecContext) {
		g := newUploadGateway(ctx, nil)
		g.store.AddObject(g.plain, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
		read := &counted{r: strings.NewReader("hello")}
		req := httptest.NewRequestWithContext(ctx, http.MethodDelete, "https://s3.example.com/plain/k", read)
		req.ContentLength, req.TransferEncoding = -1, []string{"chunked"}
		signedAt(ctx, withPayloadHash(req, emptySHA256), "alice", time.Now())
		rec := httptest.NewRecorder()
		g.srv.Config.Handler.ServeHTTP(rec, req)
		Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
		Expect(read.n).To(BeZero())
		Expect(exists(ctx, g)).To(BeFalse())
	})
})
