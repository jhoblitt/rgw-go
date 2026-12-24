//go:build integration

package authz_test

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// aclWriteActions are the actions the writes below need, as a policy lists
// them.
const aclWriteActions = `["s3:PutObject", "s3:PutObjectAcl", "s3:PutBucketAcl"]`

// policyGrant is a policy that alone grants its requester a write: a bucket
// policy on alice's bucket for bob, and an identity policy of an account's
// user on that account's bucket.
type policyGrant struct {
	name, bucket, owner string
	// handler is a handler over f for that requester, whose only grant of
	// aclWriteActions is an Allow under condition, "" for none.
	handler func(f *fixture, condition string) *s3.Handler
}

var policyGrants = []policyGrant{
	{"bucket", "polbkt", "alice", func(f *fixture, condition string) *s3.Handler {
		f.setPolicy("polbkt", doc(readPolbkt, allowWrites(`"Principal": "*", `, condition)))
		return writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: bob()} })
	}},
	{"identity", "acctbkt", ownAcct, func(f *fixture, condition string) *s3.Handler {
		who := withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW),
			doc(`{"Effect": "Allow", "Action": "s3:GetObject", "Resource": "*"}`, allowWrites("", condition)))
		return writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
	}},
}

func allowWrites(principal, condition string) string {
	if condition != "" {
		condition = `, "Condition": {` + condition + `}`
	}
	return `{"Effect": "Allow", ` + principal + `"Action": ` + aclWriteActions + `, "Resource": "*"` + condition + `}`
}

// uploadWithPart begins an upload of k in bucket and stores its part 1, "x",
// and returns the targets of a part and of its completion, and the
// completion's body.
func uploadWithPart(ctx context.Context, h *s3.Handler, bucket string) (part, complete, body string) {
	GinkgoHelper()
	rec := serveRec(ctx, h, http.MethodPost, "/"+bucket+"/k?uploads", "")
	Expect(rec.Code).To(Equal(200), rec.Body.String())
	_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
	id, _, _ := strings.Cut(after, "</UploadId>")
	part = "/" + bucket + "/k?partNumber=1&uploadId=" + id
	Expect(serve(ctx, h, http.MethodPut, part, "x")).To(Equal(200))
	etag := md5.Sum([]byte("x"))
	return part, "/" + bucket + "/k?uploadId=" + id, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>" +
		hex.EncodeToString(etag[:]) + "</ETag></Part></CompleteMultipartUpload>"
}

// radosgw adds s3:x-amz-acl empty to the checks of a PutObject and of the ACL
// operations when the request sends no x-amz-acl, and to no other write's
// (docs/ceph-upstream-bugs.md, "radosgw adds an empty s3:x-amz-acl key to a
// PutObject that sends no x-amz-acl"). An Allow's condition on the key holds
// there only where it holds on the key's absence too, as Amazon S3 reads it.
var _ = Describe("a policy whose only grant is an Allow conditioned on s3:x-amz-acl, for a write that sends no ACL header", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, g := range policyGrants {
			DescribeTable("in a "+g.name+" policy on "+rel.String(), cephtest.On(rel),
				// emptyKey is the answer where radosgw adds the key empty, and
				// noKey where it adds none.
				func(ctx SpecContext, conditions string, emptyKey, noKey int) {
					f := newSiteFixture(ctx, rel)
					part, complete, parts := uploadWithPart(ctx, g.handler(f, ""), g.bucket)
					h := g.handler(f, conditions)
					object := "/" + g.bucket + "/k"
					body := string(aclDoc(g.owner, userGrantXML(g.owner, "FULL_CONTROL")))
					for _, w := range []struct {
						name, method, target, body string
						hdr                        []string
						want                       int
					}{
						{"PutObject", http.MethodPut, object, "x", nil, emptyKey},
						{"PutObject with x-amz-acl empty", http.MethodPut, object, "x", []string{"X-Amz-Acl", ""}, emptyKey},
						{"PutObjectAcl by its body", http.MethodPut, "/" + g.bucket + "/o?acl", body, nil, emptyKey},
						{"PutBucketAcl by its body", http.MethodPut, "/" + g.bucket + "?acl", body, nil, emptyKey},
						{"CopyObject", http.MethodPut, object, "", []string{"Content-Length", "0", "X-Amz-Copy-Source", "/" + g.bucket + "/o"}, noKey},
						{"CreateMultipartUpload", http.MethodPost, object + "?uploads", "", nil, noKey},
						{"UploadPart", http.MethodPut, part, "x", nil, noKey},
						{"CompleteMultipartUpload", http.MethodPost, complete, parts, nil, noKey},
					} {
						Expect(serve(ctx, h, w.method, w.target, w.body, w.hdr...)).To(Equal(w.want), w.name)
					}
				},
				// Each of these granted the write with the empty key before,
				// Null false on Tentacle alone.
				Entry("Null false does not hold", `"Null": {"s3:x-amz-acl": "false"}`, 403, 403),
				Entry("StringLike * does not hold", `"StringLike": {"s3:x-amz-acl": "*"}`, 403, 403),
				Entry("ForAnyValue:StringLike * does not hold", `"ForAnyValue:StringLike": {"s3:x-amz-acl": "*"}`, 403, 403),
				Entry("StringEquals the empty string does not hold", `"StringEquals": {"s3:x-amz-acl": ["", "private"]}`, 403, 403),
				Entry("StringEqualsIgnoreCase the empty string does not hold", `"StringEqualsIgnoreCase": {"s3:x-amz-acl": ""}`, 403, 403),
				Entry("Bool false does not hold", `"Bool": {"s3:x-amz-acl": "false"}`, 403, 403),
				Entry("one that holds beside one that does not grants nothing",
					`"StringNotEquals": {"s3:x-amz-acl": "public-read"}, "StringLike": {"s3:x-amz-acl": "*"}`, 403, 403),

				Entry("StringNotEquals public-read still holds", `"StringNotEquals": {"s3:x-amz-acl": "public-read"}`, 200, 403),
				Entry("StringNotEquals several ACLs still holds", `"StringNotEquals": {"s3:x-amz-acl": ["public-read", "public-read-write"]}`, 200, 403),
				Entry("StringNotLike public-* still holds", `"StringNotLike": {"s3:x-amz-acl": "public-*"}`, 200, 403),
				Entry("StringNotLike ?*, which asks for no ACL, still holds", `"StringNotLike": {"s3:x-amz-acl": "?*"}`, 200, 403),
				Entry("StringNotEqualsIgnoreCase still holds", `"StringNotEqualsIgnoreCase": {"s3:x-amz-acl": "Public-Read"}`, 200, 403),
				Entry("StringNotEqualsIfExists still holds", `"StringNotEqualsIfExists": {"s3:x-amz-acl": "public-read"}`, 200, 200),
				Entry("StringEqualsIfExists with the empty string still holds", `"StringEqualsIfExists": {"s3:x-amz-acl": ["", "private"]}`, 200, 200),
				Entry("ForAllValues:StringLike * still holds", `"ForAllValues:StringLike": {"s3:x-amz-acl": "*"}`, 200, 200),
				Entry("a condition on another key still holds", `"StringEquals": {"aws:PrincipalType": "User"}`, 200, 200),

				// radosgw refuses the write with the empty key under each of
				// these, so it stays refused whatever Amazon S3 answers.
				Entry("StringEquals bucket-owner-full-control does not hold", `"StringEquals": {"s3:x-amz-acl": "bucket-owner-full-control"}`, 403, 403),
				Entry("StringEqualsIfExists bucket-owner-full-control stays refused",
					`"StringEqualsIfExists": {"s3:x-amz-acl": "bucket-owner-full-control"}`, 403, 200),
				Entry("ForAllValues:StringEquals bucket-owner-full-control stays refused",
					`"ForAllValues:StringEquals": {"s3:x-amz-acl": "bucket-owner-full-control"}`, 403, 200),
				Entry("Null true stays refused", `"Null": {"s3:x-amz-acl": "true"}`, 403, 200),
			)

			It("in a "+g.name+" policy judges the ACL a write sends as before, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
				h := g.handler(newSiteFixture(ctx, rel), `"StringLike": {"s3:x-amz-acl": "*"}`)
				Expect(serve(ctx, h, http.MethodPut, "/"+g.bucket+"/k", "x", "X-Amz-Acl", "private")).To(Equal(200))
				Expect(serve(ctx, h, http.MethodPut, "/"+g.bucket+"/k", "x")).To(Equal(403))
			})

			It("in a "+g.name+" policy takes a grant header that names no grantee as unsent, on "+rel.String(), cephtest.On(rel), func(ctx SpecContext) {
				h := g.handler(newSiteFixture(ctx, rel), `"StringLike": {"s3:x-amz-grant-read": "*"}`)
				put := func(grant string) int {
					return serve(ctx, h, http.MethodPut, "/"+g.bucket+"/k", "x", "X-Amz-Grant-Read", grant)
				}
				Expect(put(`id="alice"`)).To(Equal(200))
				Expect(put(",")).To(Equal(403))
				Expect(put("")).To(Equal(403))
			})
		}
	}
})
