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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a policy on s3:x-amz-copy-source", cephtest.CheckCluster, func() {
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
			// spellings name acctbkt's o, and part is an upload's first part.
			var (
				spellings []string
				part      string
			)
			BeforeEach(func(ctx SpecContext) {
				spellings = []string{
					"acctbkt/o", "/acctbkt/o", "acctbkt/%6f", "/acctbkt/%6F", "acctbkt%2fo", "%61cctbkt/o", ":acctbkt/o", "/:acctbkt/o",
					"acctbkt/o?versionId=null", "/acctbkt/o?versionId=null", "acctbkt/%6f?", "acctbkt/o?x=y",
				}
				f = newSiteFixture(ctx, rel)
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: who} })
				who = user(allowS3)
				own := aclAttr(ownerACL(meta.AccountOwner(ownAcct)))
				f.object("acctbkt", "another", own, nil)
				f.update("", "acctbkt", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
				for _, instance := range []string{"v0", "v1"} {
					f.site().AddObject(f.record("", "acctbkt"), meta.ObjKey{Name: "ver", Instance: instance}, "x",
						op.PutParams{Attrs: map[string][]byte{meta.AttrACL: own}})
				}
				rec := serveRec(ctx, h, http.MethodPost, "/acctbkt/mp?uploads", "")
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
				id, _, _ := strings.Cut(after, "</UploadId>")
				part = "/acctbkt/mp?partNumber=1&uploadId=" + id
			})
			on := func(effect, operator, value string) string {
				return stmt(effect, `"*"`, "s3:PutObject", "arn:aws:s3:::*", `{"`+operator+`": {"s3:x-amz-copy-source": "`+value+`"}}`)
			}
			served := func(ctx context.Context, source string) bool {
				GinkgoHelper()
				code := serve(ctx, h, http.MethodPut, "/acctbkt/k", "", "X-Amz-Copy-Source", source)
				Expect(code).To(BeElementOf(200, 403), source)
				return code == 200
			}
			partServed := func(ctx context.Context, source string) bool {
				GinkgoHelper()
				code := serve(ctx, h, http.MethodPut, part, "", "Content-Length", "0", "X-Amz-Copy-Source", source)
				Expect(code).To(BeElementOf(200, 403), source)
				return code == 200
			}

			It("denies the source it names, however the request spells it", func(ctx SpecContext) {
				for _, deny := range [][2]string{
					{"StringEquals", "acctbkt/o"},
					{"StringEquals", ":acctbkt/o"},
					{"StringEquals", "/acctbkt/%6f"},
					{"StringLike", "acctbkt/o*"},
					{"StringEqualsIgnoreCase", "ACCTBKT/O"},
					{"ForAnyValue:StringEquals", "acctbkt/o"},
					{"ForAllValues:StringEquals", "acctbkt/o"},
					{"StringEqualsIfExists", "acctbkt/o"},
				} {
					f.setPolicy("acctbkt", doc(on("Deny", deny[0], deny[1])))
					for _, s := range spellings {
						Expect(served(ctx, s)).To(BeFalse(), "%q under a Deny of %q", s, deny)
					}
					for _, s := range []string{"acctbkt/another", "/acctbkt/an%6fther"} {
						Expect(served(ctx, s)).To(BeTrue(), "%q under a Deny of %q", s, deny)
					}
				}
			})

			It("denies the version it names, however the request spells it", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(on("Deny", "StringEquals", "acctbkt/ver?versionId=v1")))
				for _, s := range []string{
					"acctbkt/ver?versionId=v1", "/acctbkt/ver?versionId=v1", "acctbkt/v%65r?versionId=v1", "acctbkt/ver?versionId=v%31",
					"acctbkt/ver?x=y&versionId=v1",
				} {
					Expect(served(ctx, s)).To(BeFalse(), s)
				}
				Expect(served(ctx, "acctbkt/o")).To(BeTrue())
			})

			It("holds for the version the copy reads, whether the request names it or not", func(ctx SpecContext) {
				for name, copied := range map[string]func(context.Context, string) bool{"CopyObject": served, "UploadPartCopy": partServed} {
					f.setPolicy("acctbkt", doc(on("Deny", "StringEquals", "acctbkt/ver?versionId=v1")))
					Expect(copied(ctx, "acctbkt/ver?versionId=v1")).To(BeFalse(), name)
					Expect(copied(ctx, "acctbkt/ver")).To(BeFalse(), "%s of the current version", name)
					Expect(copied(ctx, "acctbkt/ver?versionId=v0")).To(BeTrue(), "%s of another version", name)
					Expect(copied(ctx, "acctbkt/o")).To(BeTrue(), "%s of another object", name)
					f.setPolicy("acctbkt", doc(on("Deny", "StringEquals", "acctbkt/ver?versionId=v0")))
					Expect(copied(ctx, "acctbkt/ver")).To(BeTrue(), "%s of the current version, under a Deny of the other", name)
					f.setPolicy("acctbkt", doc(on("Deny", "StringEquals", "acctbkt/o?versionId=null")))
					Expect(copied(ctx, "acctbkt/o")).To(BeFalse(), "%s of the null version", name)
					f.setPolicy("acctbkt", doc(on("Deny", "StringEquals", "acctbkt/ver")))
					for _, s := range []string{"acctbkt/ver", "acctbkt/ver?versionId=v0", "acctbkt/ver?versionId=v1"} {
						Expect(copied(ctx, s)).To(BeFalse(), "%s of %s, under a Deny that names no version", name, s)
					}
				}
			})

			It("grants no copy an Allow leaves out by the version it reads", func(ctx SpecContext) {
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject", "s3:GetObjectVersion"),
					stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringNotEquals": {"s3:x-amz-copy-source": "acctbkt/ver?versionId=v1"}}`))
				Expect(served(ctx, "acctbkt/ver")).To(BeFalse())
				Expect(served(ctx, "acctbkt/ver?versionId=v1")).To(BeFalse())
				Expect(served(ctx, "acctbkt/ver?versionId=v0")).To(BeTrue())
			})

			It("is met by no text that is not the source's", func(ctx SpecContext) {
				f.object("acctbkt", "a.jpg", aclAttr(ownerACL(meta.AccountOwner(ownAcct))), nil)
				beside := []string{"acctbkt/o?x=.jpg", "acctbkt/o?.jpg", "acctbkt/o?x=/a.jpg", "acctbkt/o?versionId=null&x=.jpg"}
				f.setPolicy("acctbkt", doc(on("Deny", "StringNotLike", "acctbkt/*.jpg")))
				for _, s := range beside {
					Expect(served(ctx, s)).To(BeFalse(), s)
				}
				Expect(served(ctx, "acctbkt/a.jpg")).To(BeTrue())
				Expect(partServed(ctx, "acctbkt/a.jpg")).To(BeTrue(), "UploadPartCopy")
				Expect(partServed(ctx, "acctbkt/o")).To(BeFalse(), "UploadPartCopy")
				f.setPolicy("acctbkt", doc(on("Deny", "StringNotLike", "acctbkt/*f")))
				Expect(served(ctx, "acctbkt/%6f")).To(BeFalse(), "an escape")
				f.setPolicy("acctbkt", doc(on("Deny", "StringNotLike", "*d=*")))
				Expect(served(ctx, "acctbkt/ver?versionId=v1")).To(BeFalse(), "the version's parameter")
				f.setPolicy("acctbkt", doc())
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject", "s3:GetObjectVersion"),
					stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringLike": {"s3:x-amz-copy-source": "acctbkt/*.jpg"}}`))
				for _, s := range beside {
					Expect(served(ctx, s)).To(BeFalse(), "%s, under an Allow", s)
				}
				Expect(served(ctx, "acctbkt/a.jpg")).To(BeTrue(), "under an Allow")
			})

			It("denies a part copy's source, however the request spells it, and gives an Allow of one nothing", func(ctx SpecContext) {
				f.object("acctbkt", "another", aclAttr(ownerACL(meta.AccountOwner(ownAcct))), nil)
				f.setPolicy("acctbkt", doc(on("Deny", "StringLike", "acctbkt/o*")))
				for _, s := range []string{"acctbkt/o", "/acctbkt/o", "acctbkt/%6f", "acctbkt%2fo", ":acctbkt/o", "acctbkt/o?versionId=null", "acctbkt/o%3FversionId=null"} {
					Expect(partServed(ctx, s)).To(BeFalse(), s)
				}
				Expect(partServed(ctx, "acctbkt/another")).To(BeTrue())
				Expect(serve(ctx, h, http.MethodPut, part, "x", "Content-Length", "1")).To(Equal(200), "a part with a body")
				f.setPolicy("acctbkt", doc())
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject"),
					stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringEquals": {"s3:x-amz-copy-source": "acctbkt/o"}}`))
				Expect(partServed(ctx, "acctbkt/o")).To(BeFalse(), "radosgw gives an Allow no key")
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject"),
					stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringNotEqualsIfExists": {"s3:x-amz-copy-source": "acctbkt/o"}}`))
				Expect(partServed(ctx, "/acctbkt/o")).To(BeFalse())
				Expect(partServed(ctx, "acctbkt/another")).To(BeTrue())
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject"),
					stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringNotEqualsIfExists": {"s3:x-amz-copy-source": ["acctbkt/o", "acctbkt/x"]}}`))
				// Squid's negated operators hold where any value differs.
				Expect(partServed(ctx, "acctbkt/o")).To(Equal(rel == denc.Squid), "one of several")
				Expect(served(ctx, "acctbkt/o")).To(Equal(rel == denc.Squid), "one of several, a CopyObject")
				Expect(partServed(ctx, "acctbkt/another")).To(BeTrue(), "none of several")
			})

			It("exempts from a Deny each source a negated list names, of a CopyObject by the release's rule", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObject", "arn:aws:s3:::*",
					`{"StringNotEquals": {"s3:x-amz-copy-source": ["acctbkt/o", "acctbkt/another"]}}`)))
				for _, s := range []string{"acctbkt/o", "acctbkt/another"} {
					Expect(partServed(ctx, s)).To(BeTrue(), "%s, a part", s)
					// Squid's negated operators hold where any value differs.
					Expect(served(ctx, s)).To(Equal(rel != denc.Squid), "%s, a CopyObject", s)
				}
				Expect(partServed(ctx, "acctbkt/ver")).To(BeFalse(), "a part of another source")
				Expect(served(ctx, "acctbkt/ver")).To(BeFalse(), "a CopyObject of another source")
			})

			It("is there for a Deny's Null of every copy, and of no part with a body", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObject", "arn:aws:s3:::*", `{"Null": {"s3:x-amz-copy-source": "false"}}`)))
				Expect(served(ctx, "acctbkt/o")).To(BeFalse())
				Expect(partServed(ctx, "acctbkt/o")).To(BeFalse())
				// Squid's Null holds on an absent key whatever its value.
				want := 200
				if rel == denc.Squid {
					want = 403
				}
				Expect(serve(ctx, h, http.MethodPut, part, "x", "Content-Length", "1")).To(Equal(want))
				Expect(serve(ctx, h, http.MethodPut, "/acctbkt/k", "x")).To(Equal(want), "a PutObject")
			})

			It("is no key of the copy's s3:PutObjectTagging", func(ctx SpecContext) {
				f.object("acctbkt", "tagged", aclAttr(ownerACL(meta.AccountOwner(ownAcct))), encodeTags("k", "1"))
				const named = `{"StringLike": {"s3:x-amz-copy-source": "acctbkt/tag*"}}`
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*", named)))
				Expect(served(ctx, "acctbkt/tagged")).To(BeTrue())
				f.setPolicy("acctbkt", doc())
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject", "s3:PutObject"),
					stmt("Allow", "", "s3:PutObjectTagging", "arn:aws:s3:::*", named))
				Expect(served(ctx, "acctbkt/tagged")).To(BeFalse())
			})

			It("reads a Deny's value with or without a leading slash alike", func(ctx SpecContext) {
				for _, slash := range []string{"", "/"} {
					for _, c := range []struct {
						operator, value string
						named           bool
					}{
						{"StringEquals", "acctbkt/o", false},
						{"StringLike", "acctbkt/o*", false},
						{"StringNotEquals", "acctbkt/o", true},
						{"StringNotLike", "acctbkt/o*", true},
					} {
						f.setPolicy("acctbkt", doc(on("Deny", c.operator, slash+c.value)))
						for _, sent := range []string{"", "/"} {
							for name, copied := range map[string]func(context.Context, string) bool{"CopyObject": served, "UploadPartCopy": partServed} {
								Expect(copied(ctx, sent+"acctbkt/o")).To(Equal(c.named), "%s of %q under a Deny of %s %q", name, sent+"acctbkt/o", c.operator, slash+c.value)
								Expect(copied(ctx, sent+"acctbkt/another")).To(Equal(!c.named), "%s of %q under a Deny of %s %q", name, sent+"acctbkt/another", c.operator, slash+c.value)
							}
						}
					}
				}
			})

			It("exempts from a negated Deny the source only as the policy spells it, but for a leading slash", func(ctx SpecContext) {
				for _, operator := range []string{"StringNotEquals", "StringNotLike", "StringNotEqualsIgnoreCase", "StringNotEqualsIfExists"} {
					for _, named := range spellings[:3] {
						f.setPolicy("acctbkt", doc(on("Deny", operator, named)))
						for _, s := range spellings {
							plain, want := strings.TrimPrefix(s, "/"), strings.TrimPrefix(named, "/")
							same := plain == want || operator == "StringNotEqualsIgnoreCase" && strings.EqualFold(plain, want)
							Expect(served(ctx, s)).To(Equal(same), "%q under a Deny of %s %q", s, operator, named)
						}
					}
				}
			})

			It("allows the source only as the policy spells it, as radosgw does", func(ctx SpecContext) {
				for _, named := range spellings[:3] {
					who = user(policyStmt("Allow", "Action", "*", "s3:GetObject", "s3:GetObjectVersion"),
						stmt("Allow", "", "s3:PutObject", "arn:aws:s3:::*", `{"StringEquals": {"s3:x-amz-copy-source": "`+named+`"}}`))
					for _, s := range spellings {
						Expect(served(ctx, s)).To(Equal(s == named), "%q under an Allow of %q", s, named)
					}
				}
			})
		})
	}
})
