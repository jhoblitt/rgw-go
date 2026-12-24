//go:build integration

package authz_test

import (
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A part's s3:PutObject check holds no ACL key, as a completion's holds none,
// so a policy on the canned ACL answers every part alike; one that names an
// ACL is refused before the policy is read.
var _ = Describe("a part under a bucket policy on the canned ACL", cephtest.CheckCluster, func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		DescribeTable("on "+rel.name, Label(rel.release.String()),
			// bucket is acctbkt, whose requester its account's policy allows
			// too, or polbkt, whose policy alone allows bob.
			func(ctx SpecContext, bucket, effect, operator, value string, want int) {
				f := newSiteFixture(ctx, rel.release)
				who := bob()
				if bucket == "acctbkt" {
					who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:*")))
				}
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
				read := strings.ReplaceAll(readPolbkt, "polbkt", bucket)
				f.setPolicy(bucket, doc(read, `{"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::`+bucket+`/*"}`))
				rec := serveRec(ctx, h, http.MethodPost, "/"+bucket+"/k?uploads", "", "X-Amz-Acl", "bucket-owner-full-control")
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
				id, _, _ := strings.Cut(after, "</UploadId>")

				f.setPolicy(bucket, doc(read, `{"Effect": "`+effect+`", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::`+bucket+
					`/*", "Condition": {"`+operator+`": {"s3:x-amz-acl": "`+value+`"}}}`))
				target := "/" + bucket + "/k?partNumber=1&uploadId=" + id
				for name, o := range map[string]struct {
					body string
					hdr  []string
				}{
					"UploadPart":     {"x", nil},
					"UploadPartCopy": {"", []string{"Content-Length", "0", "X-Amz-Copy-Source", "/" + bucket + "/o"}},
				} {
					Expect(serveRec(ctx, h, http.MethodPut, target, o.body, o.hdr...).Code).To(Equal(want), "%s without the header", name)
					for _, named := range []string{"bucket-owner-full-control", "public-read", ""} {
						Expect(serveRec(ctx, h, http.MethodPut, target, o.body, append([]string{"X-Amz-Acl", named}, o.hdr...)...).Code).
							To(Equal(400), "%s naming %q", name, named)
					}
				}
			},
			Entry("a Deny for the key's absence refuses it", "acctbkt", "Deny", "Null", "true", 403),
			Entry("a Deny unless bucket-owner-full-control refuses it", "acctbkt", "Deny", "StringNotEquals", "bucket-owner-full-control", 403),
			Entry("a Deny of public-read if the key exists refuses it", "acctbkt", "Deny", "StringEqualsIfExists", "public-read", 403),
			Entry("a Deny of public-read leaves it allowed", "acctbkt", "Deny", "StringEquals", "public-read", 200),
			Entry("a Deny of any value leaves it allowed", "acctbkt", "Deny", "StringLike", "*", 200),
			Entry("a Deny of the empty value leaves it allowed", "acctbkt", "Deny", "StringEquals", "", 200),
			Entry("an Allow on bucket-owner-full-control does not allow it", "polbkt", "Allow", "StringEquals", "bucket-owner-full-control", 403),
			Entry("an Allow on bucket-owner-full-control if the key exists allows it", "polbkt", "Allow", "StringEqualsIfExists", "bucket-owner-full-control", 200),
			Entry("an Allow on every value being bucket-owner-full-control allows it", "polbkt", "Allow", "ForAllValues:StringEquals", "bucket-owner-full-control", 200),
			Entry("an Allow for the key's absence allows it", "polbkt", "Allow", "Null", "true", 200),
			Entry("an Allow for the key's presence does not allow it", "polbkt", "Allow", "Null", "false", 403),
			Entry("an Allow unless public-read does not allow it", "polbkt", "Allow", "StringNotEquals", "public-read", 403),
			Entry("an Allow on any value does not allow it", "polbkt", "Allow", "StringLike", "*", 403),
		)

		It("grants no step of an upload that names no ACL under an Allow for the key's presence as the only grant, on "+rel.name, Label(rel.release.String()), func(ctx SpecContext) {
			for _, conditions := range []string{
				`"Null": {"s3:x-amz-acl": "false"}`,
				`"Null": {"s3:x-amz-acl": "false"}, "StringEqualsIfExists": {"s3:x-amz-acl": "bucket-owner-full-control"}`,
			} {
				f := newSiteFixture(ctx, rel.release)
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: bob()} })
				allow := `{"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::polbkt/*"`
				f.setPolicy("polbkt", doc(allow+"}"))
				rec := serveRec(ctx, h, http.MethodPost, "/polbkt/k?uploads", "")
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
				id, _, _ := strings.Cut(after, "</UploadId>")
				part := "/polbkt/k?partNumber=1&uploadId=" + id
				Expect(serveRec(ctx, h, http.MethodPut, part, "x").Code).To(Equal(200))

				f.setPolicy("polbkt", doc(allow+`, "Condition": {`+conditions+`}}`))
				Expect(serveRec(ctx, h, http.MethodPut, "/polbkt/p", "x").Code).To(Equal(403), "PutObject, %s", conditions)
				Expect(serveRec(ctx, h, http.MethodPost, "/polbkt/j?uploads", "").Code).To(Equal(403), "CreateMultipartUpload, %s", conditions)
				Expect(serveRec(ctx, h, http.MethodPut, part, "x").Code).To(Equal(403), "UploadPart, %s", conditions)
				etag := md5.Sum([]byte("x"))
				Expect(serveRec(ctx, h, http.MethodPost, "/polbkt/k?uploadId="+id, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+
					hex.EncodeToString(etag[:])+"</ETag></Part></CompleteMultipartUpload>").Code).To(Equal(403), "CompleteMultipartUpload, %s", conditions)
			}
		})

		It("judges a PUT with an empty uploadId by the ACL headers it sends, as the PutObject it is, on "+rel.name, Label(rel.release.String()), func(ctx SpecContext) {
			f := newSiteFixture(ctx, rel.release)
			who := withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:*")))
			h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
			f.setPolicy("acctbkt", doc(`{"Effect": "Deny", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::acctbkt/*",`+
				` "Condition": {"StringEquals": {"s3:x-amz-acl": "public-read"}}}`))
			const target = "/acctbkt/k?partNumber=1&uploadId="
			Expect(serveRec(ctx, h, http.MethodPut, target, "x", "X-Amz-Acl", "public-read").Code).To(Equal(403))
			Expect(serveRec(ctx, h, http.MethodPut, target, "x", "X-Amz-Acl", "private").Code).To(Equal(200))
		})
	}
})
