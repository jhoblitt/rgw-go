//go:build integration

package authz_test

import (
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// allowS3 is a user policy's Allow of every S3 action.
var allowS3 = policyStmt("Allow", "Action", "*", "s3:*")

var _ = Describe("the tags a copy is judged by", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
			)
			user := func(stmts ...string) op.Identity {
				return withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(stmts...))
			}
			BeforeEach(func(ctx SpecContext) {
				f = newSiteFixture(ctx, rel)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
				own := aclAttr(ownerACL(meta.AccountOwner(ownAcct)))
				f.atOnce(
					func() { f.object("acctbkt", "nine", own, encodeTags("k", "9")) },
					func() { f.object("acctbkt", "one", own, encodeTags("k", "1")) },
					func() { f.object("acctbkt", "other", own, encodeTags("j", "9")) },
					func() { f.object("acctbkt", "none", own, encodeTags()) },
					func() { f.object("acctbkt", "sentempty", own, []byte{0}) },
					func() { f.object("acctbkt", "garbled", own, []byte(strings.Repeat("k", 129))) },
				)
				who = user(allowS3)
			})
			const directive = "X-Amz-Tagging-Directive"
			// answer copies source to acctbkt's k and is the answer's status
			// and error code.
			answer := func(ctx context.Context, source string, hdr ...string) (int, string) {
				GinkgoHelper()
				rec := serveRec(ctx, h, http.MethodPut, "/acctbkt/k", "", append([]string{"X-Amz-Copy-Source", source}, hdr...)...)
				if m := errorCodeRE.FindStringSubmatch(rec.Body.String()); m != nil {
					return rec.Code, m[1]
				}
				return rec.Code, ""
			}
			// served copies acctbkt's key to k and is whether it was. A refused
			// copy leaves no k, and a served one's is removed.
			served := func(ctx context.Context, key string, hdr ...string) bool {
				GinkgoHelper()
				code, _ := answer(ctx, "/acctbkt/"+key, hdr...)
				Expect(code).To(BeElementOf(200, 403))
				rec, k := f.record("", "acctbkt"), meta.ObjKey{Name: "k"}
				st, err := f.store.StatObject(ctx, rec, k)
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(Equal(code == 200))
				if st.Exists {
					Expect(f.store.DeleteObject(ctx, rec, k, op.DeleteParams{})).Error().NotTo(HaveOccurred())
				}
				return code == 200
			}
			// ways are how a copy comes by the tag k=9, k=1 and none: from its
			// source, whatever its header says, or from its header, whatever
			// its source's are.
			var ways []struct {
				name            string
				nine, one, none func(context.Context) bool
			}
			BeforeEach(func() {
				ways = []struct {
					name            string
					nine, one, none func(context.Context) bool
				}{
					{
						"kept",
						func(ctx context.Context) bool { return served(ctx, "nine", "X-Amz-Tagging", "k=1") },
						func(ctx context.Context) bool { return served(ctx, "one", directive, "COPY", "X-Amz-Tagging", "k=9") },
						func(ctx context.Context) bool { return served(ctx, "other", "X-Amz-Tagging", "k=9") },
					},
					{
						"replaced",
						func(ctx context.Context) bool {
							return served(ctx, "one", directive, "REPLACE", "X-Amz-Tagging", "k=9")
						},
						func(ctx context.Context) bool {
							return served(ctx, "nine", directive, "REPLACE", "X-Amz-Tagging", "k=1")
						},
						func(ctx context.Context) bool { return served(ctx, "nine", directive, "REPLACE") },
					},
				}
			})

			for _, action := range []string{"s3:PutObject", "s3:PutObjectTagging"} {
				It("are those it stores, in a Deny of "+action, func(ctx SpecContext) {
					for _, c := range tagOperators(rel) {
						f.setPolicy("acctbkt", doc(onTag("Deny", action, c.operator, c.value)))
						for _, w := range ways {
							Expect(w.nine(ctx)).To(Equal(!c.deny.nine), "%s %s, k=9 %s", c.operator, c.value, w.name)
							Expect(w.one(ctx)).To(Equal(!c.deny.one), "%s %s, k=1 %s", c.operator, c.value, w.name)
							Expect(w.none(ctx)).To(Equal(!c.deny.absent), "%s %s, no k %s", c.operator, c.value, w.name)
						}
					}
				})
				It("are those it stores, in an Allow that alone grants "+action, func(ctx SpecContext) {
					rest := []string{"s3:PutObjectTagging", "s3:GetObject"}
					if action == "s3:PutObjectTagging" {
						rest[0] = "s3:PutObject"
					}
					for _, c := range tagOperators(rel) {
						who = user(policyStmt("Allow", "Action", "*", rest...),
							stmt("Allow", "", action, "arn:aws:s3:::*", `{"`+c.operator+`": {"s3:RequestObjectTag/k": `+c.value+`}}`))
						for _, w := range ways {
							Expect(w.nine(ctx)).To(Equal(c.allow.nine), "%s %s, k=9 %s", c.operator, c.value, w.name)
							Expect(w.one(ctx)).To(Equal(c.allow.one), "%s %s, k=1 %s", c.operator, c.value, w.name)
							Expect(w.none(ctx)).To(Equal(c.allow.absent), "%s %s, no k %s", c.operator, c.value, w.name)
						}
					}
				})
			}

			It("ask for s3:PutObjectTagging where the copy stores a tag set or clears one", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*", "")))
				Expect(served(ctx, "o")).To(BeTrue(), "a source without a tag set")
				Expect(served(ctx, "o", directive, "COPY", "X-Amz-Tagging", "k=1")).To(BeTrue(), "nor is its header one")
				Expect(served(ctx, "none")).To(BeFalse(), "a source with an empty tag set")
				Expect(served(ctx, "sentempty")).To(BeFalse(), "a source written with an empty tag header")
				Expect(served(ctx, "nine")).To(BeFalse())
				Expect(served(ctx, "o", directive, "REPLACE")).To(BeFalse(), "clearing a source's without any")
				Expect(served(ctx, "nine", directive, "REPLACE")).To(BeFalse())
				Expect(served(ctx, "o", directive, "REPLACE", "X-Amz-Tagging", "")).To(BeFalse())
			})

			It("need of a requester outside an account an Allow of s3:PutObjectTagging, or WRITE on the bucket", func(ctx SpecContext) {
				everyone := func(actions ...string) string {
					var stmts []string
					for _, a := range actions {
						stmts = append(stmts, stmt("Allow", `"*"`, a, "arn:aws:s3:::*", ""))
					}
					return doc(stmts...)
				}
				copied := func(source string, hdr ...string) int {
					GinkgoHelper()
					return serve(ctx, h, http.MethodPut, "/priv/k", "", append([]string{"X-Amz-Copy-Source", source}, hdr...)...)
				}
				for name, id := range map[string]op.Identity{"bob": bob(), "anonymous": anon()} {
					who = id
					f.setPolicy("priv", everyone("s3:PutObject", "s3:GetObject"))
					Expect(copied("/priv/tagged")).To(Equal(403), "%s, the source's tags", name)
					Expect(copied("/priv/o", directive, "REPLACE", "X-Amz-Tagging", "a=b")).To(Equal(403), "%s, its own", name)
					Expect(copied("/priv/tagged", directive, "REPLACE")).To(Equal(403), "%s, clearing them", name)
					Expect(copied("/priv/o")).To(Equal(200), "%s, no tags", name)
					f.setPolicy("priv", everyone("s3:PutObject", "s3:GetObject", "s3:PutObjectTagging"))
					Expect(copied("/priv/tagged")).To(Equal(200), "%s, allowed", name)
				}
				who = bob()
				f.setPolicy("priv", everyone("s3:PutObject", "s3:GetObject"))
				f.setAttr("", "priv", meta.AttrACL, aclAttr(withGrant(ownerACL(userOwner("", "alice")), userGrant("bob", acl.PermWrite))))
				Expect(copied("/priv/tagged")).To(Equal(200), "WRITE on the bucket")
				who = alice()
				f.setPolicy("priv", doc())
				Expect(copied("/priv/tagged")).To(Equal(200), "the bucket's owner")
			})

			It("are no key of its source's check, whose refusal stands", func(ctx SpecContext) {
				const onTag = `{"StringEquals": {"s3:RequestObjectTag/k": "9"}}`
				who = user(policyStmt("Allow", "Action", "*", "s3:PutObject", "s3:PutObjectTagging"),
					stmt("Allow", "", "s3:GetObject", "arn:aws:s3:::*", onTag))
				for _, hdr := range [][]string{nil, {"X-Amz-Tagging", "k=9"}, {directive, "REPLACE", "X-Amz-Tagging", "k=9"}} {
					Expect(served(ctx, "nine", hdr...)).To(BeFalse(), "%q", hdr)
				}
				who = user(allowS3)
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:GetObject", "arn:aws:s3:::*", `{"Null": {"s3:RequestObjectTag/k": "true"}}`)))
				Expect(served(ctx, "nine")).To(BeFalse())
				Expect(served(ctx, "nine", directive, "REPLACE", "X-Amz-Tagging", "k=9")).To(BeFalse())
			})

			It("are of the version the copy reads", func(ctx SpecContext) {
				f.update("", "acctbkt", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
				own := aclAttr(ownerACL(meta.AccountOwner(ownAcct)))
				for id, value := range map[string]string{"v1": "9", "v2": "1"} {
					f.site().AddObject(f.record("", "acctbkt"), meta.ObjKey{Name: "ver", Instance: id}, "x",
						op.PutParams{Attrs: map[string][]byte{meta.AttrACL: own, tags.Attr: encodeTags("k", value)}})
				}
				f.setPolicy("acctbkt", doc(onTag("Deny", "s3:PutObject", "StringEquals", `"9"`)))
				code, _ := answer(ctx, "/acctbkt/ver?versionId=v1")
				Expect(code).To(Equal(403))
				code, _ = answer(ctx, "/acctbkt/ver?versionId=v2")
				Expect(code).To(Equal(200))
			})

			It("are none for a source written with an empty tag header, and a fault for one whose tag set does not decode", func(ctx SpecContext) {
				Expect(serve(ctx, h, http.MethodPut, "/acctbkt/byheader", "x", "X-Amz-Tagging", "")).To(Equal(200))
				for _, source := range []string{"sentempty", "byheader"} {
					Expect(served(ctx, source)).To(BeTrue(), source)
				}
				Expect(served(ctx, "garbled", directive, "REPLACE", "X-Amz-Tagging", "k=1")).To(BeTrue(), "its source's are not read")
				code, name := answer(ctx, "/acctbkt/garbled")
				Expect([]any{code, name}).To(Equal([]any{500, "UnknownError"}))
				who = user(policyStmt("Allow", "Action", "*", "s3:PutObject"))
				code, name = answer(ctx, "/acctbkt/garbled")
				Expect([]any{code, name}).To(Equal([]any{403, "AccessDenied"}), "to a requester the source refuses")
			})

			It("are looked for only where they decide, and tell a requester the destination refuses nothing of the source", func(ctx SpecContext) {
				sources := []string{"/acctbkt/nine", "/acctbkt/one", "/acctbkt/o", "/acctbkt/garbled", "/acctbkt/missing", "/nosuchbkt/x", "/priv/o"}
				reads := f.site().Site.Record(cephtap.Reads)
				count := func(source string, hdr ...string) int {
					GinkgoHelper()
					reads.Clear()
					code, name := answer(ctx, source, hdr...)
					Expect([]any{code, name}).To(Equal([]any{403, "AccessDenied"}), source)
					return len(reads.Ops())
				}
				// Nothing grants the write, whatever the tags.
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject"))
				bare := count("/acctbkt/nine")
				f.setPolicy("acctbkt", doc(onTag("Deny", "s3:PutObject", "StringEquals", `"9"`)))
				for _, source := range sources {
					Expect(count(source)).To(Equal(bare), "%s: the source unread", source)
				}
				// A tag the source has not grants it, so the source is read,
				// and every answer is the destination's.
				f.setPolicy("acctbkt", doc())
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject"),
					stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringEquals": {"s3:RequestObjectTag/k": "8"}}`))
				for _, source := range sources {
					count(source)
				}
				Expect(count("/acctbkt/nine")).To(BeNumerically(">", bare))
				count("/acctbkt/nine", "X-Amz-Storage-Class", "NOSUCH")
			})

			It("keep a refusal of the request itself until the destination allows it", func(ctx SpecContext) {
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject", "s3:PutObjectTagging"),
					stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringEquals": {"s3:RequestObjectTag/k": "9"}}`))
				code, _ := answer(ctx, "/acctbkt/nine")
				Expect(code).To(Equal(200))
				code, name := answer(ctx, "/acctbkt/nine", "X-Amz-Storage-Class", "NOSUCH")
				Expect(code).To(Equal(400), name)
				code, _ = answer(ctx, "/acctbkt/one", "X-Amz-Storage-Class", "NOSUCH")
				Expect(code).To(Equal(403))
			})

			It("let an admin through a refusal, as any other", func(ctx SpecContext) {
				who = adminOf(user())
				f.setPolicy("acctbkt", doc(onTag("Deny", "s3:*", "StringEquals", `"9"`)))
				Expect(served(ctx, "nine")).To(BeTrue())
				code, name := answer(ctx, "/acctbkt/missing")
				Expect([]any{code, name}).To(Equal([]any{404, "NoSuchKey"}))
			})
		})
	}
})
