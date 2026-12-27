//go:build integration

package authz_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// onTag is a bucket policy statement of effect on action, for everyone, under
// operator on the request tag k's value, a JSON text.
func onTag(effect, action, operator, value string) string {
	return stmt(effect, `"*"`, action, "arn:aws:s3:::*", `{"`+operator+`": {"s3:RequestObjectTag/k": `+value+`}}`)
}

// tagHolds is whether a condition on the request tag k holds for a request that
// sets it to 9, to 1 and not at all.
type tagHolds struct{ nine, one, absent bool }

// tagOperator is a condition on the request tag k, and where it holds in a Deny
// and in an Allow.
type tagOperator struct {
	operator, value string
	deny, allow     tagHolds
}

// tagOperators are a condition of each kind. Squid's Null holds on an absent key
// alone, whatever its value: there a Deny holds where that or Amazon S3's answer
// does, and an Allow where both do.
func tagOperators(rel denc.Release) []tagOperator {
	is, isNot, always := tagHolds{nine: true}, tagHolds{one: true, absent: true}, tagHolds{true, true, true}
	same := func(operator, value string, holds tagHolds) tagOperator {
		return tagOperator{operator, value, holds, holds}
	}
	// An Allow's negated condition needs the key, as on radosgw.
	negated := func(operator, value string) tagOperator {
		return tagOperator{operator, value, isNot, tagHolds{one: true}}
	}
	present := same("Null", `"false"`, tagHolds{nine: true, one: true})
	noneOf := tagOperator{"StringNotEquals", `["9", "1"]`, tagHolds{absent: true}, tagHolds{}}
	if rel == denc.Squid {
		present = tagOperator{"Null", `"false"`, always, tagHolds{}}
		// There a negated condition holds where any of its values differs.
		noneOf = tagOperator{"StringNotEquals", `["9", "1"]`, always, tagHolds{nine: true, one: true}}
	}
	return []tagOperator{
		same("StringEquals", `"9"`, is),
		negated("StringNotEquals", `"9"`),
		same("StringEqualsIgnoreCase", `"9"`, is),
		negated("StringNotEqualsIgnoreCase", `"9"`),
		same("StringLike", `"9*"`, is),
		negated("StringNotLike", `"9*"`),
		same("StringEqualsIfExists", `"9"`, tagHolds{nine: true, absent: true}),
		same("StringNotEqualsIfExists", `"9"`, isNot),
		same("ForAnyValue:StringEquals", `"9"`, is),
		same("ForAllValues:StringEquals", `"9"`, tagHolds{nine: true, absent: true}),
		same("ForAllValues:StringLike", `"9*"`, tagHolds{nine: true, absent: true}),
		same("NumericEquals", `"9"`, is),
		negated("NumericNotEquals", `"9"`),
		same("NumericGreaterThan", `"5"`, is),
		same("NumericLessThanIfExists", `"5"`, isNot),
		same("Null", `"true"`, tagHolds{absent: true}),
		present,
		noneOf,
	}
}

var _ = Describe("a CreateMultipartUpload's s3:PutObjectTagging check", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
			)
			BeforeEach(func(ctx SpecContext) {
				f = newSiteFixture(ctx, rel)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
			})
			uploads := func(ctx context.Context, bucket string) []op.Upload {
				GinkgoHelper()
				res, err := f.store.ListUploads(ctx, f.record("", bucket), op.ListUploadsParams{MaxUploads: 1000})
				Expect(err).NotTo(HaveOccurred())
				return res.Uploads
			}
			// create sends a CreateMultipartUpload whose header sets tags, with
			// query beside uploads, and is whether it is served. A refused one
			// leaves no upload, and a served one's is removed.
			create := func(ctx context.Context, bucket, query, tagging string) bool {
				GinkgoHelper()
				code := serve(ctx, h, http.MethodPost, "/"+bucket+"/k?uploads"+query, "", "X-Amz-Tagging", tagging)
				Expect(code).To(BeElementOf(200, 403))
				left := uploads(ctx, bucket)
				if code != 200 {
					Expect(left).To(BeEmpty(), "a refused one leaves no upload")
					return false
				}
				Expect(left).To(HaveLen(1))
				up, err := f.store.GetUpload(ctx, f.record("", bucket), meta.ObjKey{Name: "k"}, left[0].ID)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.store.Abort(ctx, up)).To(Succeed())
				return true
			}
			var queries []string
			BeforeEach(func() { queries = []string{"", "&tagging", "&tagging=", "&acl&tagging=x&retention"} })

			It("carries its header's tags under a Deny, whatever keys its query holds", func(ctx SpecContext) {
				who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:*")))
				for _, c := range tagOperators(rel) {
					f.setPolicy("acctbkt", doc(onTag("Deny", "s3:PutObjectTagging", c.operator, c.value)))
					for _, q := range queries {
						Expect(create(ctx, "acctbkt", q, "k=9")).To(Equal(!c.deny.nine), "%s %s, k=9, query %q", c.operator, c.value, q)
						Expect(create(ctx, "acctbkt", q, "k=1")).To(Equal(!c.deny.one), "%s %s, k=1, query %q", c.operator, c.value, q)
						Expect(create(ctx, "acctbkt", q, "j=9")).To(Equal(!c.deny.absent), "%s %s, j=9, query %q", c.operator, c.value, q)
					}
				}
			})

			It("carries them under an Allow that alone grants the action, whatever keys its query holds", func(ctx SpecContext) {
				for _, c := range tagOperators(rel) {
					// An account's user needs a policy that allows the action.
					who = withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:PutObject"),
						stmt("Allow", "", "s3:PutObjectTagging", "arn:aws:s3:::*", `{"`+c.operator+`": {"s3:RequestObjectTag/k": `+c.value+`}}`)))
					for _, q := range queries {
						Expect(create(ctx, "acctbkt", q, "k=9")).To(Equal(c.allow.nine), "%s %s, k=9, query %q", c.operator, c.value, q)
						Expect(create(ctx, "acctbkt", q, "k=1")).To(Equal(c.allow.one), "%s %s, k=1, query %q", c.operator, c.value, q)
						Expect(create(ctx, "acctbkt", q, "j=9")).To(Equal(c.allow.absent), "%s %s, j=9, query %q", c.operator, c.value, q)
					}
				}
			})
		})
	}
})
