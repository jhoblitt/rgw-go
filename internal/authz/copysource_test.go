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

var _ = Describe("a write's check", storeless.Spec, func() {
	// into is a PUT by id into the bucket b of tenant's, owned by its alice, under
	// a policy.
	into := func(tenant string, id op.Identity, text string, hdr ...string) *op.Request {
		owner := userOwner(tenant, "alice")
		r := envRequest(http.MethodPut, "b", "o", "", hdr...)
		r.Identity, r.Env = id, &op.Env{}
		r.BucketRec = &op.BucketRecord{
			Info:  meta.BucketInfo{Bucket: meta.BucketID{Tenant: tenant, Name: "b"}, Owner: owner},
			Attrs: map[string][]byte{meta.AttrACL: aclAttr(ownerACL(owner)), op.AttrIAMPolicy: []byte(text)},
		}
		return r
	}
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		put := func(ctx SpecContext, r *op.Request) error {
			return authz.New(evalConfig(rel)).VerifyBucket(ctx, r, policy.S3PutObject, acl.PermWrite)
		}

		It("takes a source without a tenant in a policy for the requester's tenant's or the bucket's, on "+rel.String(), func(ctx SpecContext) {
			id := identityOf(meta.UserInfo{UserID: meta.ParseUserID("t2$bob"), DisplayName: "Bob", Type: meta.IdentityRGW})
			id.Tenant = "t2"
			for tenant, want := range map[string]bool{"t1": false, "t2": false, "t3": true} {
				r := into("t1", id, doc(stmt("Allow", `"*"`, "s3:PutObject", "*", ""),
					stmt("Deny", `"*"`, "s3:PutObject", "*", `{"StringEquals": {"s3:x-amz-copy-source": "src/k"}}`)),
					"X-Amz-Copy-Source", "/"+tenant+":src/k")
				r.CopySource = &op.CopySource{Tenant: tenant, Bucket: "src", Key: meta.ObjKey{Name: "k"}}
				err := put(ctx, r)
				if want {
					Expect(err).NotTo(HaveOccurred(), tenant)
				} else {
					Expect(err).To(MatchError(op.ErrAccessDenied), tenant)
				}
			}
		})

		It("holds the keys of a browser upload's tags for a Deny, on "+rel.String(), func(ctx SpecContext) {
			for key, want := range map[string]error{"secret": op.ErrAccessDenied, "open": nil} {
				r := into("", bob(), doc(stmt("Allow", `"*"`, "s3:PutObject", "*", ""),
					stmt("Deny", `"*"`, "s3:PutObject", "*", `{"ForAnyValue:StringEquals": {"s3:RequestObjectTagKeys": "secret"}}`)))
				r.Method = http.MethodPost
				r.PostForm = &op.PostFormConditions{Tags: &tags.Set{Tags: []tags.Tag{{Key: "a", Value: "1"}, {Key: key, Value: "1"}}}}
				if want == nil {
					Expect(put(ctx, r)).To(Succeed(), key)
				} else {
					Expect(put(ctx, r)).To(MatchError(want), key)
				}
			}
		})

		// share is more than half of a request's budget.
		const share = 10
		slow := func(cond string) string {
			return doc(slowStmt("Allow", `"*"`, share), stmt("Deny", `"*"`, "s3:PutObject", "*", cond))
		}

		It("spends nothing of the request's budget on asking whether the tags decide, on "+rel.String(), func(ctx SpecContext) {
			r := into("", bob(), slow(`{"StringEquals": {"s3:RequestObjectTag/k": "9"}}`), "User-Agent", slowAgent)
			r.PolicyBudget = policy.NewBudget()
			reads := 0
			r.Tags = &op.TagConditions{Read: func() (*tags.Set, bool) { reads++; return nil, true }}
			Expect(put(ctx, r)).To(Succeed())
			Expect(reads).To(Equal(1))
			Expect(put(ctx, r)).To(MatchError(op.ErrAccessDenied), "the budget holds one evaluation")
		})

		It("spends nothing of it on a copy judged again once its source's version is known, on "+rel.String(), func(ctx SpecContext) {
			r := into("", bob(), slow(`{"StringEquals": {"s3:x-amz-copy-source": "src/other"}}`), "User-Agent", slowAgent, "X-Amz-Copy-Source", "src/k")
			r.PolicyBudget = policy.NewBudget()
			r.CopySource = &op.CopySource{Bucket: "src", Key: meta.ObjKey{Name: "k"}}
			Expect(put(ctx, r)).To(Succeed())
			Expect(r.CopySource.JudgeAgain).To(BeTrue())
			r.CopySource = &op.CopySource{Bucket: "src", Key: meta.ObjKey{Name: "k", Instance: "v1"}}
			Expect(put(ctx, r)).To(Succeed())
			Expect(r.CopySource.JudgeAgain).To(BeFalse(), "a version the request names")
			Expect(put(ctx, r)).To(MatchError(op.ErrAccessDenied), "the budget holds one evaluation")
		})

		It("is judged once where no policy reads the source, on "+rel.String(), func(ctx SpecContext) {
			r := into("", bob(), doc(stmt("Allow", `"*"`, "s3:PutObject", "*", "")), "X-Amz-Copy-Source", "src/k")
			r.CopySource = &op.CopySource{Bucket: "src", Key: meta.ObjKey{Name: "k"}}
			Expect(put(ctx, r)).To(Succeed())
			Expect(r.CopySource.JudgeAgain).To(BeFalse())
		})
	}
})
