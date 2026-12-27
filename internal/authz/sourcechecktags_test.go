package authz_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// CopyObject clears the tags it sets before its source's check, so these give the
// evaluator tags no op does.
var _ = Describe("the tags a request sets, in the check of a copy's source", storeless.Spec, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		// verify is the check of a on the source, in alice's bucket under a
		// Deny of a for a request that sets the tag k=9, for alice.
		verify := func(ctx SpecContext, a policy.Action, set *op.TagConditions) error {
			owner := userOwner("t", "alice")
			r := envRequest(http.MethodPut, "b", "o", "", "X-Amz-Copy-Source", "b/s")
			r.Identity, r.Env, r.Tags = identityOf(aliceInfo()), &op.Env{}, set
			source := &op.BucketRecord{
				Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "b"}, Owner: owner},
				Attrs: map[string][]byte{
					meta.AttrACL:     aclAttr(ownerACL(owner)),
					op.AttrIAMPolicy: []byte(doc(stmt("Deny", `"*"`, a.String(), "*", `{"StringEquals": {"s3:RequestObjectTag/k": "9"}}`))),
				},
			}
			r.BucketRec = source
			return authz.New(evalConfig(rel)).VerifyBucketIn(ctx, r, a, acl.PermRead, source, meta.ObjKey{Name: "s"})
		}
		It("are neither read nor held, on "+rel.String(), func(ctx SpecContext) {
			for _, a := range []policy.Action{policy.S3GetObject, policy.S3GetObjectVersion} {
				reads := 0
				nine := &tags.Set{Tags: []tags.Tag{{Key: "k", Value: "9"}}}
				Expect(verify(ctx, a, &op.TagConditions{Read: func() (*tags.Set, bool) { reads++; return nine, true }})).To(Succeed(), a.String())
				Expect(reads).To(BeZero(), a.String())
				Expect(verify(ctx, a, &op.TagConditions{Set: nine})).To(Succeed(), a.String())
				Expect(verify(ctx, a, &op.TagConditions{Unknown: true})).To(Succeed(), "%s, unknown", a)
			}
		})
	}
})
