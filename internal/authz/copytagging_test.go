//go:build integration

package authz_test

import (
	"context"
	"net/http"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A copy stores its x-amz-tagging header's tags under
// x-amz-tagging-directive REPLACE alone, whatever its
// x-amz-metadata-directive says, and keeps its source's tags otherwise. The
// tags its checks judge are the tags it stores: its s3:PutObject check carries
// the s3:RequestObjectTag keys of the header's under REPLACE and of the source's
// otherwise, and it needs s3:PutObjectTagging where it stores a tag set or
// clears one. Its tag header is validated before it is authorized exactly under
// REPLACE.
var _ = Describe("a copy's tags behind the S3 handler, by its tagging directive", cephtest.CheckCluster, func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		Describe("on "+rel.name, cephtest.On(rel.release), func() {
			var (
				f   *fixture
				who op.Identity
				h   *s3.Handler
				// source is tagsrc's tags attr.
				source []byte
			)
			BeforeEach(func(ctx SpecContext) {
				source = encodeTags("project", "src")
				f = newSiteFixture(ctx, rel.release)
				f.object("acctbkt", "tagsrc", aclAttr(ownerACL(meta.AccountOwner(ownAcct))), encodeTags("project", "src"))
				f.object("polbkt", "tagsrc", aclAttr(ownerACL(userOwner("", "alice"))), encodeTags("project", "src"))
				env := &op.Env{
					Zone: f.store, Users: f.store, Accounts: f.store, Buckets: f.store, Objects: f.store, Multipart: f.store,
					Stats: f.store, Usage: f.store, Metadata: f.store, Metrics: op.NopMetrics{},
					Authz: f.eval,
					Now:   func() time.Time { return time.Unix(0x68d7a1b2, 0) }, HostID: "4155-z-zg",
				}
				as := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
					return &op.AuthResult{Identity: who}, nil
				})
				h = s3.NewHandler(env, as, s3.Config{TransIDSuffix: "-4155-z", ServerHeader: "Ceph Object Gateway"})
			})

			const (
				setTags = "X-Amz-Tagging"
				md      = "X-Amz-Metadata-Directive"
				td      = "X-Amz-Tagging-Directive"
			)
			// copyTo copies bucket's tagsrc, tagged project=src, to its key k.
			copyTo := func(ctx context.Context, bucket string, hdr ...string) int {
				return serve(ctx, h, http.MethodPut, "/"+bucket+"/k", "", append(hdr, "X-Amz-Copy-Source", "/"+bucket+"/tagsrc")...)
			}
			// stored is k's tags attr in bucket, nil when k has none, and
			// whether k exists.
			stored := func(ctx context.Context, bucket string) ([]byte, bool) {
				st, err := f.store.StatObject(ctx, f.record("", bucket), meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				if !st.Exists {
					return nil, false
				}
				return st.Attrs[tags.Attr], true
			}
			// reset removes bucket's k.
			reset := func(ctx context.Context, bucket string) {
				rec := f.record("", bucket)
				if st, err := f.store.StatObject(ctx, rec, meta.ObjKey{Name: "k"}); err == nil && st.Exists {
					_, err := f.store.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}
			}
			condition := func(effect, operator, key, value string) string {
				return `{"Effect": "` + effect + `", "Principal": "*", "Action": "s3:PutObject",` +
					` "Resource": "arn:aws:s3:::*", "Condition": {"` + operator + `": {` + strconv.Quote(key) + `: ` + strconv.Quote(value) + `}}}`
			}
			type copyCase struct {
				name string
				hdr  []string
				want int
				// tags is what k stores once served: the encoded set, or nil
				// for none.
				tags []byte
			}
			// expectCases runs every case into bucket, from an empty k each
			// time, and checks the status and what it stored: nothing when
			// refused.
			expectCases := func(ctx context.Context, bucket string, cases []copyCase) {
				GinkgoHelper()
				for _, c := range cases {
					reset(ctx, bucket)
					Expect(copyTo(ctx, bucket, c.hdr...)).To(Equal(c.want), c.name)
					got, exists := stored(ctx, bucket)
					if c.want != 200 {
						Expect(exists).To(BeFalse(), "%s: refused, so nothing stored", c.name)
						continue
					}
					Expect(exists).To(BeTrue(), c.name)
					Expect(got).To(Equal(c.tags), "%s: the tags the checks judged", c.name)
				}
			}
			allowAll := func() op.Identity {
				return withUserPolicy(accountIdentity(ownAcct, "u1", meta.IdentityRGW), doc(policyStmt("Allow", "Action", "*", "s3:*")))
			}

			It("needs s3:PutObjectTagging under either tagging directive, for a source with tags, under either metadata directive", func(ctx SpecContext) {
				who = allowAll()
				f.setPolicy("acctbkt", doc(`{"Effect": "Deny", "Principal": "*", "Action": "s3:PutObjectTagging", "Resource": "arn:aws:s3:::acctbkt/*"}`))
				for _, m := range []string{"", "COPY", "REPLACE"} {
					with := func(hdr ...string) []string {
						if m == "" {
							return hdr
						}
						return append([]string{md, m}, hdr...)
					}
					in := " under metadata directive " + strconv.Quote(m)
					expectCases(ctx, "acctbkt", []copyCase{
						{"REPLACE with tags" + in, with(td, "REPLACE", setTags, "project=a"), 403, nil},
						{"REPLACE with an empty tag header" + in, with(td, "REPLACE", setTags, ""), 403, nil},
						{"REPLACE without a tag header" + in, with(td, "REPLACE"), 403, nil},
						{"COPY with a tag header" + in, with(td, "COPY", setTags, "project=a"), 403, nil},
						{"no tagging directive with a tag header" + in, with(setTags, "project=a"), 403, nil},
					})
				}
			})

			It("asks an account's user for a policy that allows s3:PutObjectTagging, under either tagging directive", func(ctx SpecContext) {
				user := accountIdentity(ownAcct, "u1", meta.IdentityRGW)
				directives := []copyCase{
					{"the default directive", nil, 200, source},
					{"COPY named", []string{td, "COPY"}, 200, source},
					{"COPY under metadata REPLACE", []string{md, "REPLACE", td, "COPY"}, 200, source},
					{"REPLACE with tags", []string{td, "REPLACE", setTags, "project=a"}, 200, encodeTags("project", "a")},
					{"REPLACE without tags, which clears them", []string{td, "REPLACE"}, 200, nil},
				}
				who = withUserPolicy(user, doc(policyStmt("Allow", "Action", "*", "s3:PutObject", "s3:GetObject", "s3:PutObjectTagging")))
				expectCases(ctx, "acctbkt", directives)
				who = withUserPolicy(user, doc(policyStmt("Allow", "Action", "*", "s3:PutObject", "s3:GetObject")))
				for i := range directives {
					directives[i].want, directives[i].tags = 403, nil
				}
				expectCases(ctx, "acctbkt", directives)
			})

			Describe("mixed directives under a bucket policy conditioning s3:PutObject on a request tag", func() {
				It("judges a Deny on the tags the tagging directive alone has the copy store", func(ctx SpecContext) {
					who = allowAll()
					f.setPolicy("acctbkt", doc(condition("Deny", "StringEquals", "s3:RequestObjectTag/classified", "yes")))
					expectCases(ctx, "acctbkt", []copyCase{
						{"metadata COPY, tagging REPLACE, the tag denied", []string{md, "COPY", td, "REPLACE", setTags, "classified=yes"}, 403, nil},
						{"metadata COPY, tagging REPLACE, another tag", []string{md, "COPY", td, "REPLACE", setTags, "other=1"}, 200, encodeTags("other", "1")},
						{"metadata REPLACE, tagging COPY, the tag denied", []string{md, "REPLACE", td, "COPY", setTags, "classified=yes"}, 200, source},
						{"metadata REPLACE, no tagging directive, the tag denied", []string{md, "REPLACE", setTags, "classified=yes"}, 200, source},
					})
					f.setPolicy("acctbkt", doc(condition("Deny", "StringNotEquals", "s3:RequestObjectTag/project", "a")))
					expectCases(ctx, "acctbkt", []copyCase{
						{"metadata COPY, tagging REPLACE, the one value served", []string{md, "COPY", td, "REPLACE", setTags, "project=a"}, 200, encodeTags("project", "a")},
						{"metadata COPY, tagging REPLACE, another value", []string{md, "COPY", td, "REPLACE", setTags, "project=b"}, 403, nil},
						{"metadata REPLACE, tagging COPY, which stores its source's value", []string{md, "REPLACE", td, "COPY", setTags, "project=a"}, 403, nil},
					})
				})

				It("grants by an Allow, as the only grant, the copy that stores the tag it names, and no other", func(ctx SpecContext) {
					who = bob()
					f.setPolicy("polbkt", doc(readPolbkt, stmt("Allow", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::polbkt/*", ""),
						condition("Allow", "StringEquals", "s3:RequestObjectTag/project", "a")))
					expectCases(ctx, "polbkt", []copyCase{
						{"metadata COPY, tagging REPLACE, the tag allowed", []string{md, "COPY", td, "REPLACE", setTags, "project=a"}, 200, encodeTags("project", "a")},
						{"metadata COPY, tagging REPLACE, another value", []string{md, "COPY", td, "REPLACE", setTags, "project=b"}, 403, nil},
						{"metadata REPLACE, tagging COPY, the tag allowed", []string{md, "REPLACE", td, "COPY", setTags, "project=a"}, 403, nil},
						{"metadata REPLACE, no tagging directive, the tag allowed", []string{md, "REPLACE", setTags, "project=a"}, 403, nil},
					})
				})

				It("refuses 400 a tag header REPLACE would store that the copy refuses, by the tagging directive alone", func(ctx SpecContext) {
					for _, bad := range []string{"classified=yes&", "project=a&z=1\t2", "project=a&z=\xff"} {
						who = allowAll()
						f.setPolicy("acctbkt", doc(condition("Deny", "StringEquals", "s3:RequestObjectTag/classified", "yes")))
						expectCases(ctx, "acctbkt", []copyCase{
							{"metadata COPY, tagging REPLACE, under the Deny " + strconv.Quote(bad), []string{md, "COPY", td, "REPLACE", setTags, bad}, 400, nil},
							{"metadata REPLACE, tagging COPY, under the Deny " + strconv.Quote(bad), []string{md, "REPLACE", td, "COPY", setTags, bad}, 200, source},
						})
						who = bob()
						f.setPolicy("polbkt", doc(readPolbkt, condition("Allow", "StringEquals", "s3:RequestObjectTag/project", "a")))
						expectCases(ctx, "polbkt", []copyCase{
							{"metadata COPY, tagging REPLACE, under the Allow " + strconv.Quote(bad), []string{md, "COPY", td, "REPLACE", setTags, bad}, 400, nil},
							{"metadata REPLACE, tagging COPY, under the Allow " + strconv.Quote(bad), []string{md, "REPLACE", td, "COPY", setTags, bad}, 403, nil},
						})
						f.setPolicy("acctbkt", doc(readPolbkt))
						expectCases(ctx, "acctbkt", []copyCase{
							{"tagging REPLACE, by a requester nothing allows " + strconv.Quote(bad), []string{td, "REPLACE", setTags, bad}, 400, nil},
							{"tagging COPY, by a requester nothing allows " + strconv.Quote(bad), []string{td, "COPY", setTags, bad}, 403, nil},
						})
					}
				})
			})
		})
	}
})
