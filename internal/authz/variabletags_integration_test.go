//go:build integration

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
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a policy variable that names a tag", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
				own []byte
			)
			user := func(stmts ...string) op.Identity {
				return withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(stmts...))
			}
			BeforeEach(func(ctx SpecContext) {
				f = newSiteFixture(ctx, rel)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
				own = aclAttr(ownerACL(meta.AccountOwner(ownAcct)))
				f.object("acctbkt", "mine", own, encodeTags("owner", "u1"))
				f.object("acctbkt", "theirs", own, encodeTags("owner", "u2"))
				who = user(allowS3)
			})
			on := func(effect, principal, action, operator, value string) string {
				return stmt(effect, principal, action, "arn:aws:s3:::*", `{"`+operator+`": {"aws:username": "`+value+`"}}`)
			}
			const ownerVar = "${s3:ExistingObjectTag/owner}"
			send := func(ctx context.Context, method, target, body string, hdr ...string) int {
				GinkgoHelper()
				return serve(ctx, h, method, target, body, hdr...)
			}

			It("names the object's in a Deny, of a bucket policy and of an identity's, in any case and at any place", func(ctx SpecContext) {
				for _, value := range []string{ownerVar, "${S3:existingobjecttag/OWNER}", "*${s3:ExistingObjectTag/owner}"} {
					operator := "StringEquals"
					if strings.HasPrefix(value, "*") {
						operator = "StringLike"
					}
					f.setPolicy("acctbkt", doc(on("Deny", `"*"`, "s3:GetObject", operator, value)))
					who = user(allowS3)
					Expect(send(ctx, http.MethodGet, "/acctbkt/mine", "")).To(Equal(403), value)
					Expect(send(ctx, http.MethodGet, "/acctbkt/theirs", "")).To(Equal(200), value)
					Expect(send(ctx, http.MethodGet, "/acctbkt/o", "")).To(Equal(200), "%s, untagged", value)
					f.setPolicy("acctbkt", doc())
					who = user(allowS3, on("Deny", "", "s3:GetObject", operator, value))
					Expect(send(ctx, http.MethodGet, "/acctbkt/mine", "")).To(Equal(403), "%s, of the identity's", value)
					Expect(send(ctx, http.MethodGet, "/acctbkt/theirs", "")).To(Equal(200), "%s, of the identity's", value)
				}
			})

			It("is judged so by every op that adds the object's tags, and by no other", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(on("Deny", `"*"`, "s3:*", "StringEquals", ownerVar)))
				for _, c := range []struct{ method, query, body string }{
					{http.MethodGet, "", ""},
					{http.MethodHead, "", ""},
					{http.MethodGet, "?tagging", ""},
					{http.MethodGet, "?acl", ""},
					{http.MethodPut, "?tagging", tagBody("owner", "u2")},
					{http.MethodDelete, "?tagging", ""},
					{http.MethodDelete, "", ""},
				} {
					Expect(send(ctx, c.method, "/acctbkt/mine"+c.query, c.body)).To(Equal(403), "%s %s", c.method, c.query)
					Expect(send(ctx, c.method, "/acctbkt/theirs"+c.query, c.body)).To(BeElementOf(200, 204), "%s %s", c.method, c.query)
				}
				Expect(send(ctx, http.MethodPut, "/acctbkt/k", "", "X-Amz-Copy-Source", "/acctbkt/mine")).To(Equal(403), "a copy's source")
				Expect(send(ctx, http.MethodPut, "/acctbkt/mine", "x")).To(Equal(200), "a PutObject, which adds none of the object's")
			})

			It("is each key's own in a DeleteObjects", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(on("Deny", `"*"`, "s3:DeleteObject", "StringEquals", ownerVar)))
				body := "<Delete><Object><Key>mine</Key></Object><Object><Key>theirs</Key></Object></Delete>"
				rec := serveRec(ctx, h, http.MethodPost, "/acctbkt?delete", body)
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				Expect(rec.Body.String()).To(And(ContainSubstring("<Deleted><Key>theirs</Key>"), ContainSubstring("<Error><Key>mine</Key>")))
			})

			It("leaves a negated Deny to the tag's value, and to radosgw's own answer where that holds", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(on("Deny", `"*"`, "s3:GetObject", "StringNotEquals", ownerVar)))
				Expect(send(ctx, http.MethodGet, "/acctbkt/theirs", "")).To(Equal(403))
				want := 200
				if rel >= denc.Tentacle {
					// Its radosgw's operator holds with the variable absent.
					want = 403
				}
				Expect(send(ctx, http.MethodGet, "/acctbkt/mine", "")).To(Equal(want))
			})

			It("refuses where the tags do not decode, as for a condition's key", func(ctx SpecContext) {
				f.object("acctbkt", "garbled", own, []byte(strings.Repeat("k", 129)))
				Expect(send(ctx, http.MethodGet, "/acctbkt/garbled", "")).To(Equal(200))
				f.setPolicy("acctbkt", doc(on("Deny", `"*"`, "s3:GetObject", "StringEquals", ownerVar)))
				Expect(send(ctx, http.MethodGet, "/acctbkt/garbled", "")).To(Equal(500))
			})

			It("has no value for an object stored with an empty tag header", func(ctx SpecContext) {
				Expect(send(ctx, http.MethodPut, "/acctbkt/empty", "x", "X-Amz-Tagging", "")).To(Equal(200))
				for _, cond := range []string{
					on("Deny", `"*"`, "s3:GetObject", "StringEquals", ownerVar),
					stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::*", `{"StringEquals": {"s3:ExistingObjectTag/owner": "u1"}}`),
				} {
					f.setPolicy("acctbkt", doc(cond))
					Expect(send(ctx, http.MethodGet, "/acctbkt/empty", "")).To(Equal(200), cond)
				}
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::*", `{"Null": {"s3:ExistingObjectTag/owner": "true"}}`)))
				Expect(send(ctx, http.MethodGet, "/acctbkt/empty", "")).To(Equal(403), "a Deny of an object without the tag")
			})

			It("gives an Allow nothing radosgw does not, beside a Deny that has them loaded", func(ctx SpecContext) {
				deny := on("Deny", `"*"`, "s3:GetObject", "StringEquals", "no${s3:ExistingObjectTag/owner}${s3:ResourceTag/owner}")
				for _, value := range []string{ownerVar, "u${s3:ResourceTag/digit}"} {
					f.object("acctbkt", "mine", own, encodeTags("owner", "u1", "digit", "1"))
					who = user(on("Allow", "", "s3:GetObject", "StringEquals", value))
					f.setPolicy("acctbkt", doc())
					Expect(send(ctx, http.MethodGet, "/acctbkt/mine", "")).To(Equal(403), value)
					f.setPolicy("acctbkt", doc(deny))
					Expect(send(ctx, http.MethodGet, "/acctbkt/mine", "")).To(Equal(403), "%s beside the Deny", value)
				}
			})

			It("names the bucket's s3:ResourceTag after other text, and the object's where the op adds those", func(ctx SpecContext) {
				f.object("acctbkt", "digit", own, encodeTags("k", "1"))
				put := func() int { return send(ctx, http.MethodPut, "/acctbkt/new", "x") }
				create := func(key string) int { return send(ctx, http.MethodPost, "/acctbkt/"+key+"?uploads", "") }
				f.setPolicy("acctbkt", doc(on("Deny", `"*"`, "s3:*", "StringEquals", "u${s3:ResourceTag/k}")))
				f.setAttr("", "acctbkt", tags.Attr, encodeTags("k", "1"))
				Expect(put()).To(Equal(403))
				Expect(create("new")).To(Equal(403))
				Expect(send(ctx, http.MethodPost, "/acctbkt/new?uploadId=2~x", "<CompleteMultipartUpload/>")).To(Equal(403))
				Expect(send(ctx, http.MethodGet, "/acctbkt/digit", "")).To(Equal(403), "a GetObject, by the object's")
				Expect(send(ctx, http.MethodGet, "/acctbkt/o", "")).To(Equal(200), "a GetObject, which the bucket's do not reach")
				f.setAttr("", "acctbkt", tags.Attr, encodeTags("k", "2"))
				Expect(put()).To(Equal(200))
				Expect(create("new")).To(Equal(200))
				Expect(create("digit")).To(Equal(403), "an upload's creation, by the object's too")
			})

			It("costs a request no read more where no Deny names one", func(ctx SpecContext) {
				reads := f.site().Site.Record(cephtap.Reads)
				count := func(policy string) int {
					GinkgoHelper()
					f.object("acctbkt", "gone", own, encodeTags("owner", "u2"))
					f.setPolicy("acctbkt", policy)
					reads.Clear()
					Expect(send(ctx, http.MethodDelete, "/acctbkt/gone", "")).To(Equal(204))
					return len(reads.Ops())
				}
				bare := count(doc(on("Deny", `"*"`, "s3:DeleteObject", "StringEquals", "nobody")))
				Expect(count(doc(on("Allow", `"*"`, "s3:DeleteObject", "StringEquals", ownerVar)))).To(Equal(bare), "an Allow's")
				Expect(count(doc(on("Deny", `"*"`, "s3:GetObject", "StringEquals", ownerVar)))).To(Equal(bare), "another action's")
				Expect(count(doc(on("Deny", `"*"`, "s3:DeleteObject", "StringEquals", ownerVar)))).To(BeNumerically(">", bare))
			})
		})
	}
})
