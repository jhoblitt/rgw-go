//go:build integration

package authz_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// radosgw finds a condition's key only as the policy spells it
// (docs/ceph-upstream-bugs.md, "radosgw matches condition key names
// case-sensitively"), so there an Allow on S3:X-Amz-Acl that holds on an absent
// key grants a write whatever ACL it names.
var _ = Describe("a policy whose only grant is an Allow conditioned on S3:X-Amz-Acl", cephtest.CheckCluster, func() {
	const boFC = "bucket-owner-full-control"
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, g := range policyGrants {
			DescribeTable("in a "+g.name+" policy on "+rel.String(), cephtest.On(rel),
				// publicRead, ownerFull and none are the answers to a write that
				// sends public-read, one that sends bucket-owner-full-control
				// and one that sends no ACL. A part and a completion have no
				// ACL key, so they answer as none.
				func(ctx SpecContext, conditions string, publicRead, ownerFull, none int) {
					f := newSiteFixture(ctx, rel)
					part, complete, parts := uploadWithPart(ctx, g.handler(f, ""), g.bucket)
					h := g.handler(f, conditions)
					object, acls := "/"+g.bucket+"/k", map[string]int{"public-read": publicRead, boFC: ownerFull, "": none}
					for canned, want := range acls {
						var hdr []string
						if canned != "" {
							hdr = []string{"X-Amz-Acl", canned}
						}
						copied := append([]string{"Content-Length", "0", "X-Amz-Copy-Source", "/" + g.bucket + "/o"}, hdr...)
						Expect(serve(ctx, h, http.MethodPut, object, "x", hdr...)).To(Equal(want), "PutObject naming %q", canned)
						Expect(serve(ctx, h, http.MethodPut, object, "", copied...)).To(Equal(want), "CopyObject naming %q", canned)
						Expect(serve(ctx, h, http.MethodPost, object+"?uploads", "", hdr...)).To(Equal(want), "CreateMultipartUpload naming %q", canned)
						if canned != "" {
							for _, target := range []string{"/" + g.bucket + "/o?acl", "/" + g.bucket + "?acl"} {
								Expect(serve(ctx, h, http.MethodPut, target, "", append([]string{"Content-Length", "0"}, hdr...)...)).
									To(Equal(want), "PUT %s naming %q", target, canned)
							}
						}
					}
					Expect(serve(ctx, h, http.MethodPut, part, "x")).To(Equal(none), "UploadPart")
					Expect(serve(ctx, h, http.MethodPost, complete, parts)).To(Equal(none), "CompleteMultipartUpload")
				},
				// radosgw grants all three under each of these.
				Entry("Null true", `"Null": {"S3:X-Amz-Acl": "true"}`, 403, 403, 200),
				Entry("StringEqualsIfExists", `"StringEqualsIfExists": {"S3:X-Amz-Acl": "`+boFC+`"}`, 403, 200, 200),
				Entry("StringNotEqualsIfExists", `"StringNotEqualsIfExists": {"S3:X-Amz-Acl": "public-read"}`, 403, 200, 200),
				Entry("StringNotLikeIfExists", `"StringNotLikeIfExists": {"S3:X-Amz-Acl": "public-*"}`, 403, 200, 200),
				Entry("ForAllValues:StringEquals", `"ForAllValues:StringEquals": {"S3:X-Amz-Acl": "`+boFC+`"}`, 403, 200, 200),
				Entry("ForAllValues:StringLike", `"ForAllValues:StringLike": {"S3:X-Amz-Acl": "bucket-*"}`, 403, 200, 200),
				Entry("NumericEqualsIfExists, for which an ACL is no number", `"NumericEqualsIfExists": {"S3:X-Amz-Acl": "1"}`, 403, 403, 200),
				// And none under each of these.
				Entry("StringEquals", `"StringEquals": {"S3:X-Amz-Acl": "`+boFC+`"}`, 403, 403, 403),
				Entry("StringNotEquals", `"StringNotEquals": {"S3:X-Amz-Acl": "public-read"}`, 403, 403, 403),
				Entry("Null false", `"Null": {"S3:X-Amz-Acl": "false"}`, 403, 403, 403),
			)
		}
	}
})
