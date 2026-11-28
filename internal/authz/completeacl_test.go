package authz_test

import (
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
)

// A CompleteMultipartUpload checks s3:PutObject without the ACL keys of the
// upload it completes and of the ACL headers it sends, since it sets no ACL:
// RGWCompleteMultipart::verify_permission adds only the tag and encryption
// keys
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6348-L6363 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7021-L7036 at v20.2.4).
// A Deny's negated operator holds on that absent key, where radosgw's
// does not, so under a Deny unless the canned ACL is
// bucket-owner-full-control no upload completes, where radosgw completes
// every one.
var _ = Describe("a CompleteMultipartUpload under a bucket policy on the canned ACL", func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		Describe("on "+rel.name, func() {
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
			)
			BeforeEach(func() {
				f = newFixture(rel.release)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
			})

			const setACL = "X-Amz-Acl"
			// naming is the header that names the canned ACL acl.
			naming := func(acl string) []string { return []string{setACL, acl} }
			// upload is one begun of a key, and the document that completes it.
			type upload struct{ key, id, parts string }
			// start begins an upload of bucket's key with hdr and sends its one
			// part with partHdr.
			start := func(ctx context.Context, bucket, key string, hdr []string, partHdr ...string) upload {
				GinkgoHelper()
				rec := serveRec(ctx, h, http.MethodPost, "/"+bucket+"/"+key+"?uploads", "", hdr...)
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				_, after, ok := strings.Cut(rec.Body.String(), "<UploadId>")
				Expect(ok).To(BeTrue(), rec.Body.String())
				id, _, _ := strings.Cut(after, "</UploadId>")
				rec = serveRec(ctx, h, http.MethodPut, "/"+bucket+"/"+key+"?partNumber=1&uploadId="+id, "x", partHdr...)
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				// The handler sends the header as radosgw spells it, which
				// Header.Get does not find.
				var etag string
				for name, vs := range rec.Header() {
					if name == "ETag" && len(vs) == 1 {
						etag = vs[0]
					}
				}
				Expect(etag).NotTo(BeEmpty(), "the part's ETag in %v", rec.Header())
				return upload{key, id, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" +
					etag + "</ETag></Part></CompleteMultipartUpload>"}
			}
			// complete sends u's completion into bucket with hdr.
			complete := func(ctx context.Context, bucket string, u upload, hdr ...string) int {
				return serveRec(ctx, h, http.MethodPost, "/"+bucket+"/"+u.key+"?uploadId="+u.id, u.parts, hdr...).Code
			}
			// head is the status of a HEAD of bucket's key.
			head := func(ctx context.Context, bucket, key string) int {
				return serveRec(ctx, h, http.MethodHead, "/"+bucket+"/"+key, "").Code
			}
			// readAcctbkt lets everyone read acctbkt's objects: a policy that
			// conditions no write.
			const readAcctbkt = `{"Effect": "Allow", "Principal": "*", "Action": "s3:GetObject", "Resource": "arn:aws:s3:::acctbkt/*"}`
			// startThree begins, as the account's user before acctbkt has a
			// policy on writes, an upload naming bucket-owner-full-control, one
			// naming public-read and one naming no canned ACL.
			startThree := func(ctx context.Context) []upload {
				who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:*")))
				f.setPolicy("acctbkt", doc(readAcctbkt))
				return []upload{
					start(ctx, "acctbkt", "owner-full-control", naming("bucket-owner-full-control")),
					start(ctx, "acctbkt", "public-read", naming("public-read")),
					start(ctx, "acctbkt", "no-acl", nil),
				}
			}

			DescribeTable("judges a completion without the canned ACL its upload was begun with",
				func(ctx SpecContext, deny string, want []int) {
					ups := startThree(ctx)
					f.setPolicy("acctbkt", doc(deny))
					got := make([]int, len(ups))
					for i, u := range ups {
						got[i] = complete(ctx, "acctbkt", u)
					}
					Expect(got).To(Equal(want), "the completions of the uploads begun with bucket-owner-full-control, public-read and none")
				},
				Entry("refusing all under a Deny unless it is bucket-owner-full-control",
					condition("Deny", "StringNotEquals", "s3:x-amz-acl", "bucket-owner-full-control"), []int{403, 403, 403}),
				Entry("refusing none under a Deny of public-read",
					condition("Deny", "StringEquals", "s3:x-amz-acl", "public-read"), []int{200, 200, 200}),
			)

			It("refuses only the completion under a Deny unless the canned ACL is bucket-owner-full-control, and leaves its upload to complete later", func(ctx SpecContext) {
				ups := startThree(ctx)
				f.setPolicy("acctbkt", doc(condition("Deny", "StringNotEquals", "s3:x-amz-acl", "bucket-owner-full-control")))
				Expect(serveRec(ctx, h, http.MethodPut, "/acctbkt/put", "x", naming("bucket-owner-full-control")...).Code).
					To(Equal(200), "a PutObject naming it")
				// Its part repeats the header, which an UploadPart is judged by.
				ups = append(ups, start(ctx, "acctbkt", "begun-under-the-deny",
					naming("bucket-owner-full-control"), naming("bucket-owner-full-control")...))
				for _, u := range ups {
					Expect(complete(ctx, "acctbkt", u)).To(Equal(403), u.key)
					Expect(head(ctx, "acctbkt", u.key)).To(Equal(404), "%s, refused", u.key)
				}
				f.setPolicy("acctbkt", doc(readAcctbkt))
				for _, u := range ups {
					Expect(complete(ctx, "acctbkt", u)).To(Equal(200), "%s, once the Deny is gone", u.key)
					Expect(head(ctx, "acctbkt", u.key)).To(Equal(200), "%s, completed", u.key)
				}
			})

			It("judges a completion that sends ACL headers as one that sends none", func(ctx SpecContext) {
				const allUsers = `uri="http://acs.amazonaws.com/groups/global/AllUsers"`
				ups := startThree(ctx)
				f.setPolicy("acctbkt", doc(condition("Deny", "StringNotEquals", "s3:x-amz-acl", "bucket-owner-full-control")))
				Expect(complete(ctx, "acctbkt", ups[2], naming("bucket-owner-full-control")...)).To(Equal(403),
					"naming bucket-owner-full-control under a Deny unless it does")
				f.setPolicy("acctbkt", doc(condition("Deny", "StringEquals", "s3:x-amz-acl", "public-read"),
					condition("Deny", "StringEquals", "s3:x-amz-grant-read", allUsers)))
				Expect(complete(ctx, "acctbkt", ups[0], naming("public-read")...)).To(Equal(200), "naming public-read under a Deny of it")
				Expect(complete(ctx, "acctbkt", ups[1], "X-Amz-Grant-Read", allUsers)).To(Equal(200), "granting a read under a Deny of that grant")
			})

			It("still judges a completion with the encryption header it sends", func(ctx SpecContext) {
				ups := startThree(ctx)
				f.setPolicy("acctbkt", doc(condition("Deny", "StringEquals", "s3:x-amz-server-side-encryption", "AES256")))
				Expect(complete(ctx, "acctbkt", ups[0], "X-Amz-Server-Side-Encryption", "AES256")).To(Equal(403), "sending the header the Deny names")
				Expect(complete(ctx, "acctbkt", ups[1])).To(Equal(200), "sending none")
				f.setPolicy("acctbkt", doc(readAcctbkt))
				Expect(complete(ctx, "acctbkt", ups[0], "X-Amz-Server-Side-Encryption", "AES256")).To(Equal(501),
					"sending it once the Deny is gone, a completion that asks for encryption rgw-go does not serve")
			})

			// bob is no account's, so polbkt's policy alone lets him write.
			It("refuses every completion under an Allow on bucket-owner-full-control as the only grant", func(ctx SpecContext) {
				const writePolbkt = `{"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::polbkt/*"}`
				who = bob()
				f.setPolicy("polbkt", doc(readPolbkt, writePolbkt))
				ups := []upload{
					start(ctx, "polbkt", "owner-full-control", naming("bucket-owner-full-control")),
					start(ctx, "polbkt", "public-read", naming("public-read")),
					start(ctx, "polbkt", "no-acl", nil),
				}
				f.setPolicy("polbkt", doc(readPolbkt, condition("Allow", "StringEquals", "s3:x-amz-acl", "bucket-owner-full-control")))
				Expect(serveRec(ctx, h, http.MethodPut, "/polbkt/put", "x", naming("bucket-owner-full-control")...).Code).
					To(Equal(200), "a PutObject naming it")
				ups = append(ups, start(ctx, "polbkt", "begun-under-the-allow",
					naming("bucket-owner-full-control"), naming("bucket-owner-full-control")...))
				for _, u := range ups {
					Expect(complete(ctx, "polbkt", u)).To(Equal(403), u.key)
					Expect(complete(ctx, "polbkt", u, naming("bucket-owner-full-control")...)).To(Equal(403), "%s, naming it", u.key)
				}
				f.setPolicy("polbkt", doc(readPolbkt, writePolbkt))
				Expect(complete(ctx, "polbkt", ups[0])).To(Equal(200), "%s, under an Allow without the condition", ups[0].key)
				Expect(head(ctx, "polbkt", ups[0].key)).To(Equal(200), "%s, completed", ups[0].key)
			})
		})
	}
})
