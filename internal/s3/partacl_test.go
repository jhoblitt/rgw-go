//go:build integration

package s3_test

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// partACLMessage is Amazon S3's answer to an UploadPart that sent x-amz-acl
// (https://github.com/aws/aws-cli/issues/1674#issuecomment-163717329).
const partACLMessage = "<Message>The specified header is not valid in this context</Message>"

// partOps are the two operations that send a part, as a request's body and
// its own headers.
var partOps = []struct {
	name, body string
	hdr        []string
}{
	{"UploadPart", "x", nil},
	{"UploadPartCopy", "", []string{"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"}},
}

var _ = Describe("an ACL header on a part", cephtest.CheckCluster, func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		Describe("on "+rel.name, Label(rel.release.String()), func() {
			var (
				w  *writeWorld
				id string
			)
			BeforeEach(func(ctx SpecContext) {
				w = newWriteWorld(ctx, rel.release)
				id = w.initUpload(w.alice, "/plain/k", "X-Amz-Acl", "public-read")
			})
			part := func(id string) string { return "/plain/k?partNumber=1&uploadId=" + id }

			// requesters are alice, whom the bucket's ACL allows, bob and an
			// anonymous requester, whom it refuses.
			requesters := func() map[string]http.Handler {
				return map[string]http.Handler{
					"alice":     w.handler(w.alice),
					"bob":       w.handler(w.bob),
					"anonymous": s3.NewHandler(w.env, s3.AnonymousOnly{}, testConfig(s3.Config{})),
				}
			}
			// sendAdded serves target through h with hdr, a name sent twice kept twice.
			sendAdded := func(ctx SpecContext, h http.Handler, target, body string, hdr ...string) *httptest.ResponseRecorder {
				req := httptest.NewRequestWithContext(ctx, http.MethodPut, target, strings.NewReader(body))
				for i := 0; i+1 < len(hdr); i += 2 {
					req.Header.Add(hdr[i], hdr[i+1])
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				return rec
			}

			DescribeTable("is refused with 400 InvalidArgument for every requester before any check of the upload, storing no part",
				func(ctx SpecContext, hdr ...string) {
					for _, o := range partOps {
						for who, h := range requesters() {
							for _, upload := range []string{id, "2~nope"} {
								var reads storeReads
								w.watch(&reads)
								rec := sendAdded(ctx, h, part(upload), o.body, slices.Concat(hdr, o.hdr)...)
								expectError(rec, http.StatusBadRequest, "InvalidArgument")
								Expect(rec.Body.String()).To(ContainSubstring(partACLMessage), "%s by %s", o.name, who)
								Expect(reads.log).To(ConsistOf("GetBucket plain"), "%s by %s", o.name, who)
							}
						}
					}
					Expect(w.parts(ctx, "k", id)).To(BeEmpty())
				},
				Entry("x-amz-acl: private", "X-Amz-Acl", "private"),
				Entry("x-amz-acl: public-read", "X-Amz-Acl", "public-read"),
				Entry("x-amz-acl: bucket-owner-full-control", "X-Amz-Acl", "bucket-owner-full-control"),
				Entry("x-amz-acl naming no canned ACL", "X-Amz-Acl", "no-such-acl"),
				Entry("x-amz-acl empty", "X-Amz-Acl", ""),
				Entry("x-amz-acl twice, the last empty", "X-Amz-Acl", "private", "X-Amz-Acl", ""),
				Entry("x-amz-grant-read", "X-Amz-Grant-Read", `id="bob"`),
				Entry("x-amz-grant-write", "X-Amz-Grant-Write", `id="bob"`),
				Entry("x-amz-grant-read-acp", "X-Amz-Grant-Read-Acp", `id="bob"`),
				Entry("x-amz-grant-write-acp", "X-Amz-Grant-Write-Acp", `id="bob"`),
				Entry("x-amz-grant-full-control", "X-Amz-Grant-Full-Control", `id="bob"`),
				Entry("a grant header of another name", "X-Amz-Grant-Foo", `id="bob"`),
				Entry("a grant header's prefix without its hyphen", "X-Amz-Grantfoo", `id="bob"`),
				Entry("a grant header's prefix alone", "X-Amz-Grant", `id="bob"`),
				Entry("a grant naming no user", "X-Amz-Grant-Read", `id="nobody"`),
				Entry("a grant that does not parse", "X-Amz-Grant-Read", ","),
				Entry("an empty grant", "X-Amz-Grant-Read", ""),
				Entry("x-amz-acl and a grant", "X-Amz-Acl", "private", "X-Amz-Grant-Read", `id="bob"`),
			)

			It("is refused behind the refusals get_params makes first and ahead of those it makes after", func(ctx SpecContext) {
				h := w.handler(w.bob)
				rec := sendAdded(ctx, h, part(id), "x", "X-Amz-Acl", "private", "X-Amz-Server-Side-Encryption-Customer-Algorithm", "AES256")
				expectError(rec, http.StatusNotImplemented, "NotImplemented")
				rec = sendAdded(ctx, h, part(id), "x", "X-Amz-Acl", "private", "X-Amz-Tagging", "a=b&a=c")
				Expect(rec.Body.String()).To(ContainSubstring(partACLMessage))
				rec = sendAdded(ctx, h, "/plain/k?partNumber=bad&uploadId="+id, "x", "X-Amz-Acl", "private")
				Expect(rec.Body.String()).To(ContainSubstring(partACLMessage))
				rec = sendAdded(ctx, h, strings.Replace(part(id), "/plain/", "/nope/", 1), "x", "X-Amz-Acl", "private")
				expectError(rec, http.StatusNotFound, "NoSuchBucket")
			})

			It("is not read from the query, whose part is served", func(ctx SpecContext) {
				query := "&x-amz-acl=public-read&x-amz-grant-read=id%3Dbob"
				for _, route := range []op.AuthRoute{op.RouteSigV2Query, op.RouteSigV4Query} {
					h := s3.NewHandler(w.env, authAsOn(w.alice, route), testConfig(s3.Config{}))
					for _, o := range partOps {
						rec := sendAdded(ctx, h, part(id)+query, o.body, o.hdr...)
						Expect(rec.Code).To(Equal(http.StatusOK), "%s: %s", o.name, rec.Body.String())
					}
				}
			})

			It("is a PutObject's beside an empty uploadId", func(ctx SpecContext) {
				rec := w.send(w.alice, http.MethodPut, "/plain/put?uploadId=", "x", "X-Amz-Acl", "public-read")
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
				p, err := op.ObjectACLFor(ctx, w.stat(ctx, "put"), w.bucket(ctx))
				Expect(err).NotTo(HaveOccurred())
				Expect(p.IsPublic()).To(BeTrue())
			})

			It("leaves the part without one its requester's private ACL, and the upload and its object the upload's", func(ctx SpecContext) {
				w.setBucketAttrs(ctx, map[string][]byte{op.AttrPublicAccess: encodePublicAccess(acl.PublicAccessBlock{BlockPublicACLs: true})})
				var params []op.PutParams
				w.env.Multipart = capturedParts{MultipartStore: w.store, params: &params}
				up, err := w.upload(ctx, "k", id)
				Expect(err).NotTo(HaveOccurred())
				created := up.Attrs[meta.AttrACL]

				for i, o := range partOps {
					target := strings.Replace(part(id), "partNumber=1", "partNumber="+[]string{"2", "1"}[i], 1)
					expectError(sendAdded(ctx, w.handler(w.alice), target, o.body, append([]string{"X-Amz-Acl", "private"}, o.hdr...)...),
						http.StatusBadRequest, "InvalidArgument")
					rec := sendAdded(ctx, w.handler(w.alice), target, o.body, o.hdr...)
					Expect(rec.Code).To(Equal(http.StatusOK), "%s: %s", o.name, rec.Body.String())
				}
				Expect(w.parts(ctx, "k", id)).To(HaveLen(2))
				Expect(params).To(HaveLen(1), "a copied part carries no attrs of its request")
				Expect(params[0].Attrs).To(HaveKeyWithValue(meta.AttrACL, encodeACL(acl.DefaultPolicy(meta.UserOwner(w.alice.Info.UserID), "Alice"))))

				up, err = w.upload(ctx, "k", id)
				Expect(err).NotTo(HaveOccurred())
				Expect(up.Attrs).To(HaveKeyWithValue(meta.AttrACL, created))
			})

			It("leaves a completed object the ACL its upload was begun with", func(ctx SpecContext) {
				Expect(w.send(w.alice, http.MethodPut, part(id), "x").Code).To(Equal(http.StatusOK))
				rec := w.send(w.alice, http.MethodPost, "/plain/k?uploadId="+id, completion(md5Hex("x")))
				Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
				p, err := op.ObjectACLFor(ctx, w.stat(ctx, "k"), w.bucket(ctx))
				Expect(err).NotTo(HaveOccurred())
				Expect(p.IsPublic()).To(BeTrue())
			})
		})
	}
})
