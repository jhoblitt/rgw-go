//go:build integration

package s3_test

import (
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a part of an upload radosgw began encrypted", cephtest.CheckCluster, func() {
	// sendPart sends alice's part 1 of upload id of k in plain over origin,
	// copied from plain's src or with a body, carrying hdr.
	sendPart := func(w *writeWorld, origin, id string, copied bool, hdr []string) *httptest.ResponseRecorder {
		target := origin + "/plain/k?uploadId=" + id + "&partNumber=1"
		if copied {
			return w.send(w.alice, http.MethodPut, target, "", append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"}, hdr...)...)
		}
		return w.send(w.alice, http.MethodPut, target, "x", hdr...)
	}

	DescribeTable("is refused on both releases, uploaded or copied, storing no part",
		func(ctx SpecContext, mode, origin string, status int, code string, hdr []string) {
			rel := cephlink.Release()
			w := newWriteWorld(ctx, rel)
			for _, copied := range []bool{false, true} {
				id := w.beganEncrypted(ctx, mode)
				rec := sendPart(w, origin, id, copied, hdr)
				Expect(rec.Code).To(Equal(status), "release %d, copied %t: %s", rel, copied, rec.Body.String())
				Expect(rec.Body.String()).To(ContainSubstring("<Code>"+code+"</Code>"), "release %d, copied %t", rel, copied)
				Expect(w.parts(ctx, "k", id)).To(BeEmpty(), "release %d, copied %t", rel, copied)
			}
		},
		Entry("SSE-C, the request naming no key, as radosgw refuses it", "SSE-C-AES256", overTLS, 400, "InvalidArgument", nil),
		Entry("SSE-C, the request naming its key, with which radosgw encrypts: 501, as every SSE-C write",
			"SSE-C-AES256", overTLS, 501, "NotImplemented", sseCRequest(encryptedUploadKey())),
		Entry("SSE-C over plain HTTP, under rgw_crypt_require_ssl", "SSE-C-AES256", "", 400, "InvalidRequest", nil),
		Entry("SSE-KMS, with no key server", "SSE-KMS", overTLS, 400, "InvalidArgument", nil),
		Entry("SSE-KMS over plain HTTP, under rgw_crypt_require_ssl", "SSE-KMS", "", 400, "InvalidRequest", nil),
		Entry("SSE-S3, with no vault", "AES256", overTLS, 400, "InvalidArgument", nil),
		Entry("RGW-AUTO over plain HTTP, with no default key", "RGW-AUTO", "", 500, "UnknownError", nil),
		Entry("a GCM mode v20.2.5 adds, which rgw-go does not know", "SSE-KMS-GCM", overTLS, 501, "NotImplemented", nil),
	)

	It("refuses an SSE-S3 upload's part over plain HTTP as each release's radosgw does: Squid checks the transport, Tentacle does not", func(ctx SpecContext) {
		rel := cephlink.Release()
		code := map[denc.Release]string{denc.Squid: "InvalidRequest", denc.Tentacle: "InvalidArgument"}[rel]
		w := newWriteWorld(ctx, rel)
		for _, copied := range []bool{false, true} {
			id := w.beganEncrypted(ctx, "AES256")
			rec := sendPart(w, "", id, copied, nil)
			Expect(rec.Code).To(Equal(400), "release %d, copied %t: %s", rel, copied, rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<Code>"+code+"</Code>"), "release %d, copied %t", rel, copied)
			Expect(w.parts(ctx, "k", id)).To(BeEmpty(), "release %d, copied %t", rel, copied)
		}
	})

	It("stores the part of an upload without a crypt mode, on both releases, uploaded or copied", func(ctx SpecContext) {
		rel := cephlink.Release()
		w := newWriteWorld(ctx, rel)
		for _, copied := range []bool{false, true} {
			id := w.initUpload(w.alice, "/plain/k")
			rec := sendPart(w, "", id, copied, nil)
			Expect(rec.Code).To(Equal(200), "release %d, copied %t: %s", rel, copied, rec.Body.String())
			Expect(w.parts(ctx, "k", id)).To(HaveLen(1), "release %d, copied %t", rel, copied)
		}
	})

	It("answers a refused requester 403 before reading the upload", func(ctx SpecContext) {
		w := newWriteWorld(ctx, cephlink.Release())
		id := w.beganEncrypted(ctx, "RGW-AUTO")
		rec := w.send(w.bob, http.MethodPut, overTLS+"/plain/k?uploadId="+id+"&partNumber=1", "x")
		Expect(rec.Code).To(Equal(403), rec.Body.String())
		Expect(rec.Body.String()).To(ContainSubstring("<Code>AccessDenied</Code>"))
	})
})

var _ = Describe("UploadPartCopy of a source radosgw encrypted", cephtest.CheckCluster, func() {
	DescribeTable("is decided as radosgw's get_data decides it, on both releases, storing no part",
		func(ctx SpecContext, mode, origin string, status int, code string, hdr []string) {
			rel := cephlink.Release()
			w := newWriteWorld(ctx, rel)
			w.put(ctx, "enc", "hello", map[string][]byte{meta.AttrCryptMode: []byte(mode), meta.AttrCryptKeyID: []byte("kid")})
			id := w.initUpload(w.alice, "/plain/k")
			rec := w.send(w.alice, http.MethodPut, origin+"/plain/k?uploadId="+id+"&partNumber=1", "",
				append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/plain/enc"}, hdr...)...)
			Expect(rec.Code).To(Equal(status), "release %d: %s", rel, rec.Body.String())
			Expect(rec.Body.String()).To(ContainSubstring("<Code>"+code+"</Code>"), "release %d", rel)
			Expect(w.parts(ctx, "k", id)).To(BeEmpty(), "release %d", rel)
		},
		Entry("SSE-C, the request naming no key", "SSE-C-AES256", overTLS, 400, "InvalidArgument", nil),
		Entry("SSE-C, the request naming a key: 501, as every request naming an SSE-C key",
			"SSE-C-AES256", overTLS, 501, "NotImplemented", []string{"X-Amz-Copy-Source-Server-Side-Encryption-Customer-Algorithm", "AES256"}),
		Entry("SSE-KMS, with no key server", "SSE-KMS", overTLS, 400, "InvalidArgument", nil),
		Entry("SSE-KMS over plain HTTP, under rgw_crypt_require_ssl", "SSE-KMS", "", 400, "InvalidRequest", nil),
		Entry("SSE-S3, with no vault", "AES256", overTLS, 400, "InvalidArgument", nil),
		Entry("RGW-AUTO, with no default key", "RGW-AUTO", overTLS, 500, "UnknownError", nil),
		Entry("a GCM mode v20.2.5 adds", "SSE-KMS-GCM", overTLS, 501, "NotImplemented", nil),
	)

	It("copies a source whose mode is empty, on both releases", func(ctx SpecContext) {
		rel := cephlink.Release()
		w := newWriteWorld(ctx, rel)
		w.put(ctx, "enc", "hello", nil)
		setXattrs(w.store, w.bucket(ctx), meta.ObjKey{Name: "enc"}, map[string][]byte{meta.AttrCryptMode: {}})
		id := w.initUpload(w.alice, "/plain/k")
		rec := w.send(w.alice, http.MethodPut, overTLS+"/plain/k?uploadId="+id+"&partNumber=1", "",
			"Content-Length", "0", "X-Amz-Copy-Source", "/plain/enc")
		Expect(rec.Code).To(Equal(200), "release %d: %s", rel, rec.Body.String())
		Expect(w.parts(ctx, "k", id)).To(HaveLen(1), "release %d", rel)
	})
})
