//go:build integration

package s3_test

import (
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

const copyResultOpen = `<?xml version="1.0" encoding="UTF-8"?><CopyObjectResult xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`

var _ = Describe("copy_obj", cephtest.CheckCluster, func() {
	var w *writeWorld
	BeforeEach(func(ctx SpecContext) {
		w = newWriteWorld(ctx, cephlink.Release())
		w.put(ctx, "meta", "data", map[string][]byte{meta.AttrMetaPrefix + "old": []byte("v\x00")})
	})
	copyFrom := func(src string, hdr ...string) []string { return append([]string{"X-Amz-Copy-Source", src}, hdr...) }

	It("copies and answers CopyObjectResult as application/xml without a length", func(ctx SpecContext) {
		rec := w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src")...)
		Expect(rec.Code).To(Equal(200), rec.Body.String())
		Expect(rec.Header().Get("Content-Type")).To(Equal("application/xml"))
		Expect(rec.Header()).NotTo(HaveKey("Content-Length"))
		Expect(rec.Header()).NotTo(HaveKey("Accept-Ranges"))
		Expect(rec.Body.String()).To(Equal(copyResultOpen+"<LastModified>2026-09-28T12:00:00.000Z</LastModified><ETag>&quot;"+
			md5Hex("hello")+"&quot;</ETag></CopyObjectResult>"), "dump_format escapes the quotes it adds, rgw_rest_s3.cc:3598")
		Expect(w.stat(ctx, "dst").ETag).To(Equal(md5Hex("hello")))
	})
	for _, c := range []struct {
		rel  denc.Release
		want string
	}{{denc.Squid, "2026-09-28T12:00:00.456Z"}, {denc.Tentacle, "2026-09-28T12:00:00.000Z"}} {
		It("renders LastModified as "+c.rel.String()+" does", Label(c.rel.String()), func(ctx SpecContext) {
			w = newWriteWorldAt(ctx, c.rel, writeMtime.Add(456*time.Millisecond))
			rec := w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src")...)
			Expect(rec.Body.String()).To(ContainSubstring("<LastModified>"+c.want+"</LastModified>"),
				"dump_time on Squid, dump_time_exact_seconds on Tentacle (v20.2.4 rgw_rest_s3.cc:3879)")
		})
	}
	It("keeps the source's metadata, and takes the request's with REPLACE in any case", func(ctx SpecContext) {
		Expect(w.send(w.alice, http.MethodPut, "/plain/kept", "", copyFrom("plain/meta", "X-Amz-Meta-New", "n")...).Code).To(Equal(200))
		Expect(w.stat(ctx, "kept").Attrs).To(HaveKeyWithValue(meta.AttrMetaPrefix+"old", []byte("v\x00")))
		Expect(w.send(w.alice, http.MethodPut, "/plain/replaced", "", copyFrom("plain/meta", "X-Amz-Meta-New", "n", "X-Amz-Metadata-Directive", "replace")...).Code).To(Equal(200))
		st := w.stat(ctx, "replaced")
		Expect(st.Attrs).To(HaveKeyWithValue(meta.AttrMetaPrefix+"new", []byte("n\x00")))
		Expect(st.Attrs).NotTo(HaveKey(meta.AttrMetaPrefix + "old"))
	})
	It("gives the copy the request's ACL", func(ctx SpecContext) {
		Expect(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Acl", "public-read")...).Code).To(Equal(200))
		p, err := op.ObjectACLFor(ctx, w.stat(ctx, "dst"), w.bucket(ctx))
		Expect(err).NotTo(HaveOccurred())
		Expect(p.IsPublic()).To(BeTrue())
	})
	It("refuses an unknown metadata directive with radosgw's message", func() {
		rec := w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Metadata-Directive", "FOO")...)
		expectError(rec, 400, "InvalidArgument")
		Expect(rec.Body.String()).To(ContainSubstring("<Message>Unknown metadata directive.</Message>"))
	})
	It("refuses a copy onto itself that changes nothing, and allows one with REPLACE", func(ctx SpecContext) {
		rec := w.send(w.alice, http.MethodPut, "/plain/src", "", copyFrom("/plain/src")...)
		expectError(rec, 400, "InvalidRequest")
		Expect(rec.Body.String()).To(ContainSubstring("trying to copy an object to itself"))
		Expect(w.send(w.alice, http.MethodPut, "/plain/src", "", copyFrom("/plain/src", "X-Amz-Metadata-Directive", "REPLACE")...).Code).To(Equal(200))
	})
	It("applies the copy-source conditions, a header sent empty among them", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Copy-Source-If-Match", `"wrong"`)...), 412, "PreconditionFailed")
		expectError(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Copy-Source-If-Match", "")...), 412, "PreconditionFailed")
		Expect(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Copy-Source-If-Match", md5Hex("hello"))...).Code).To(Equal(200))
	})
	DescribeTable("applies If-Match and If-None-Match to the destination, and none of them to the source",
		func(ctx SpecContext, dst, name, value string, status int, code string) {
			was := w.stat(ctx, dst).ETag
			rec := w.send(w.alice, http.MethodPut, "/plain/"+dst, "", copyFrom("/plain/src", name, value)...)
			if code == "" {
				Expect(rec.Code).To(Equal(status), rec.Body.String())
				Expect(w.stat(ctx, dst).ETag).To(Equal(md5Hex("hello")))
				return
			}
			expectError(rec, status, code)
			Expect(w.stat(ctx, dst).ETag).To(Equal(was), "the destination as it was")
		},
		Entry("If-None-Match: * over an object", "meta", "If-None-Match", "*", 412, "PreconditionFailed"),
		Entry("If-None-Match: * over none", "dst", "If-None-Match", "*", 200, ""),
		Entry("If-None-Match with its ETag", "meta", "If-None-Match", `"`+md5Hex("data")+`"`, 501, "NotImplemented"),
		Entry("If-None-Match with the source's", "meta", "If-None-Match", `"`+md5Hex("hello")+`"`, 501, "NotImplemented"),
		Entry("If-None-Match with an ETag over none", "dst", "If-None-Match", `"`+md5Hex("data")+`"`, 501, "NotImplemented"),
		Entry("If-None-Match with a list", "meta", "If-None-Match", `"`+md5Hex("hello")+`", "`+md5Hex("data")+`"`, 501, "NotImplemented"),
		Entry("If-None-Match with no value", "meta", "If-None-Match", "", 501, "NotImplemented"),
		Entry("If-Match with its ETag", "meta", "If-Match", `"`+md5Hex("data")+`"`, 200, ""),
		Entry("If-Match with the source's", "meta", "If-Match", `"`+md5Hex("hello")+`"`, 412, "PreconditionFailed"),
		Entry("If-Match with a list whose first is its ETag", "meta", "If-Match", `"`+md5Hex("data")+`", "`+md5Hex("hello")+`"`, 200, ""),
		Entry("If-Match with a list whose last is its ETag", "meta", "If-Match", `"`+md5Hex("hello")+`", "`+md5Hex("data")+`"`, 412, "PreconditionFailed"),
		Entry("If-Match with no value", "meta", "If-Match", "", 412, "PreconditionFailed"),
		Entry("If-Match over none", "dst", "If-Match", "*", 404, "NoSuchKey"),
	)
	It("resolves an explicit tenant in the source", func(ctx SpecContext) {
		Expect(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom(":plain/src")...).Code).To(Equal(200), "the legacy tenant, named explicitly")
		expectError(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("other:plain/src")...), 404, "NoSuchBucket")
	})
	It("answers a missing source key 404 NoSuchKey and a missing source bucket 404 NoSuchBucket, with the error document", func() {
		rec := w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/missing")...)
		expectError(rec, 404, "NoSuchKey")
		Expect(rec.Header().Get("Content-Length")).NotTo(BeEmpty())
		expectError(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/nope/src")...), 404, "NoSuchBucket")
	})
	It("reads the source version the source names", func() {
		expectError(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src?versionId=v1")...), 404, "NoSuchKey")
	})
	It("refuses the object-lock headers as get_params does, with its messages, and a retention or legal hold on a bucket without object lock", func() {
		rec := w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Object-Lock-Legal-Hold", "maybe")...)
		expectError(rec, 400, "InvalidArgument")
		Expect(rec.Body.String()).To(ContainSubstring("<Message>invalid x-amz-object-lock-legal-hold value</Message>"))
		rec = w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Object-Lock-Mode", "GOVERNANCE")...)
		Expect(rec.Body.String()).To(ContainSubstring("<Message>need both x-amz-object-lock-mode and x-amz-object-lock-retain-until-date </Message>"))
		expectError(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", "X-Amz-Object-Lock-Legal-Hold", "ON")...), 400, "InvalidRequest")
	})
	DescribeTable("refuses a copy that names a customer's key with NotImplemented",
		func(ctx SpecContext, target string, hdr ...string) {
			expectError(w.send(w.alice, http.MethodPut, target, "", copyFrom("/plain/src", hdr...)...), 501, "NotImplemented")
			Expect(w.stat(ctx, "dst").Exists).To(BeFalse())
		},
		customerKeyEntries("/plain/dst"),
	)
	DescribeTable("copies a request naming encryption under another meta prefix, an ordinary header, and stores no attr of it",
		func(ctx SpecContext, prefix string) {
			hdr := []string{
				prefix + "Server-Side-Encryption", "aws:kms", prefix + "Server-Side-Encryption-Aws-Kms-Key-Id", "key",
				prefix + "Server-Side-Encryption-Customer-Algorithm", "AES256",
				prefix + "Server-Side-Encryption-Customer-Key", "a2V5", prefix + "Server-Side-Encryption-Customer-Key-Md5", "bWQ1",
				prefix + "Copy-Source-Server-Side-Encryption-Customer-Key", "a2V5",
			}
			rec := w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src", append(hdr, "X-Amz-Metadata-Directive", "REPLACE")...)...)
			Expect(rec.Code).To(Equal(200), rec.Body.String())
			st := w.stat(ctx, "dst")
			Expect(st.Exists).To(BeTrue())
			Expect(st.Attrs).NotTo(HaveKey(HavePrefix(meta.AttrPrefix+"x-amz-server-side-")), "the request's attrs under REPLACE")
			Expect(st.Attrs).NotTo(HaveKey(HavePrefix(meta.AttrPrefix + "x-amz-copy-source-server-side-")))
		},
		Entry("under X-Goog-", "X-Goog-"),
		Entry("under X-Dho-", "X-Dho-"),
		Entry("under X-Rgw-", "X-Rgw-"),
		Entry("under X-Object-", "X-Object-"),
		Entry("under X-Container-", "X-Container-"),
		Entry("under X-Account-", "X-Account-"),
	)
	It("refuses a copy into a bucket whose default encryption does not decode once the requester is authorized", func(ctx SpecContext) {
		w.setBucketAttrs(ctx, map[string][]byte{op.AttrBucketEncryption: {1}})
		Expect(answered(w.send(w.alice, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src")...))).To(Equal(badArgument(msgUndecodable)))
		expectError(w.send(w.bob, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src")...), 403, "AccessDenied")
		Expect(w.stat(ctx, "dst").Exists).To(BeFalse())
	})
	It("refuses a requester the destination refuses and copies nothing", func(ctx SpecContext) {
		expectError(w.send(w.bob, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src")...), 403, "AccessDenied")
		Expect(w.stat(ctx, "dst").Exists).To(BeFalse())
	})
	It("lets a requester the source refuses read nothing", func(ctx SpecContext) {
		w.grantBob(ctx, acl.PermWrite)
		expectError(w.send(w.bob, http.MethodPut, "/plain/dst", "", copyFrom("/plain/src")...), 403, "AccessDenied")
		Expect(w.stat(ctx, "dst").Exists).To(BeFalse())
	})
})
