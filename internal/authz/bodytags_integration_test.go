//go:build integration

package authz_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// countedBody is a request's body that counts the reads made of it.
type countedBody struct {
	io.Reader
	reads int
}

func (b *countedBody) Read(p []byte) (int, error) {
	b.reads++
	return b.Reader.Read(p)
}

// tagBody is the Tagging document of one tag.
func tagBody(key, value string) string {
	return "<Tagging><TagSet><Tag><Key>" + key + "</Key><Value>" + value + "</Value></Tag></TagSet></Tagging>"
}

// taggedVersion is the version whose tags the specs set.
var taggedVersion = meta.ObjKey{Name: "ver", Instance: "v1"}

// errWentAway is what a body that breaks off fails with.
var errWentAway = errors.New("the client went away")

var _ = Describe("PutObjectTagging's check", cephtest.CheckCluster, func() {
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
				who = user(allowS3)
			})
			// put sends body as the tags of target and is the status, the error
			// code and how often the body was read.
			put := func(ctx context.Context, target string, body io.Reader, size int64, hdr ...string) (code int, name string, reads int) {
				GinkgoHelper()
				counted := &countedBody{Reader: body}
				req := httptest.NewRequestWithContext(ctx, http.MethodPut, target, counted)
				req.ContentLength = size
				for i := 0; i+1 < len(hdr); i += 2 {
					req.Header.Add(hdr[i], hdr[i+1])
				}
				rec := httptest.NewRecorder()
				h.ServeHTTP(rec, req)
				if m := errorCodeRE.FindStringSubmatch(rec.Body.String()); m != nil {
					name = m[1]
				}
				return rec.Code, name, counted.reads
			}
			text := func(ctx context.Context, target, body string, hdr ...string) (code int, name string, reads int) {
				GinkgoHelper()
				return put(ctx, target, strings.NewReader(body), int64(len(body)), hdr...)
			}
			stored := func(ctx context.Context, key meta.ObjKey) []byte {
				GinkgoHelper()
				st, err := f.store.StatObject(ctx, f.record("", "acctbkt"), key)
				Expect(err).NotTo(HaveOccurred())
				return st.Attrs[tags.Attr]
			}

			for _, at := range []struct {
				name, action, target string
				key                  meta.ObjKey
			}{
				{"an object", "s3:PutObjectTagging", "/acctbkt/o?tagging", meta.ObjKey{Name: "o"}},
				{"a version", "s3:PutObjectVersionTagging", "/acctbkt/ver?tagging&versionId=v1", taggedVersion},
			} {
				Describe("of "+at.name, func() {
					BeforeEach(func() {
						if at.key == taggedVersion {
							f.update("", "acctbkt", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned })
							f.site().AddObject(f.record("", "acctbkt"), taggedVersion, "x", op.PutParams{Attrs: map[string][]byte{meta.AttrACL: own}})
						}
					})
					// serves sends one tag and is whether it is stored, with
					// the header of a write that sets another.
					serves := func(ctx context.Context, key, value string) bool {
						GinkgoHelper()
						before := stored(ctx, at.key)
						code, _, _ := text(ctx, at.target, tagBody(key, value), "X-Amz-Tagging", "k=9")
						Expect(code).To(BeElementOf(200, 403))
						want := before
						if code == 200 {
							want = encodeTags(key, value)
						}
						Expect(stored(ctx, at.key)).To(Equal(want))
						return code == 200
					}
					It("carries its body's tags in a Deny", func(ctx SpecContext) {
						for _, c := range tagOperators(rel) {
							f.setPolicy("acctbkt", doc(onTag("Deny", at.action, c.operator, c.value)))
							Expect(serves(ctx, "k", "9")).To(Equal(!c.deny.nine), "%s %s, k=9", c.operator, c.value)
							Expect(serves(ctx, "k", "1")).To(Equal(!c.deny.one), "%s %s, k=1", c.operator, c.value)
							Expect(serves(ctx, "j", "9")).To(Equal(!c.deny.absent), "%s %s, j=9", c.operator, c.value)
						}
					})
					It("carries its body's tags in an Allow that alone grants it", func(ctx SpecContext) {
						for _, c := range tagOperators(rel) {
							who = user(stmt("Allow", "", at.action, "arn:aws:s3:::*", `{"`+c.operator+`": {"s3:RequestObjectTag/k": `+c.value+`}}`))
							Expect(serves(ctx, "k", "9")).To(Equal(c.allow.nine), "%s %s, k=9", c.operator, c.value)
							Expect(serves(ctx, "k", "1")).To(Equal(c.allow.one), "%s %s, k=1", c.operator, c.value)
							Expect(serves(ctx, "j", "9")).To(Equal(c.allow.absent), "%s %s, j=9", c.operator, c.value)
						}
					})
				})
			}

			for _, c := range []struct {
				name, code string
				status     int
				body       func() (io.Reader, int64)
			}{
				{"that does not parse", "MalformedXML", 400, func() (io.Reader, int64) { return strings.NewReader("<Tagging>"), 9 }},
				{"that repeats a key", "InvalidTag", 400, func() (io.Reader, int64) {
					doc := strings.Replace(tagBody("k", "1"), "</TagSet>", "<Tag><Key>k</Key><Value>2</Value></Tag></TagSet>", 1)
					return strings.NewReader(doc), int64(len(doc))
				}},
				{"past the bound", "InvalidRange", 416, func() (io.Reader, int64) {
					doc := strings.Repeat(" ", 1<<20+1)
					return strings.NewReader(doc), int64(len(doc))
				}},
				{"that breaks off", "", 0, func() (io.Reader, int64) {
					return io.MultiReader(strings.NewReader("<Tagging>"), &failingReader{errWentAway}), 100
				}},
			} {
				It("takes the tags of a body "+c.name+" for untold: every Deny on one holds and no Allow is granted one", func(ctx SpecContext) {
					before := stored(ctx, meta.ObjKey{Name: "o"})
					try := func() (int, string) {
						GinkgoHelper()
						body, size := c.body()
						code, name, _ := put(ctx, "/acctbkt/o?tagging", body, size)
						Expect(stored(ctx, meta.ObjKey{Name: "o"})).To(Equal(before))
						return code, name
					}
					for _, o := range tagOperators(rel) {
						f.setPolicy("acctbkt", doc(onTag("Deny", "s3:PutObjectTagging", o.operator, o.value)))
						code, name := try()
						Expect([]any{code, name}).To(Equal([]any{403, "AccessDenied"}), "%s %s", o.operator, o.value)
					}
					f.setPolicy("acctbkt", doc())
					who = user(stmt("Allow", "", "s3:PutObjectTagging", "arn:aws:s3:::*", `{"StringEquals": {"s3:RequestObjectTag/k": "1"}}`))
					code, name := try()
					Expect([]any{code, name}).To(Equal([]any{403, "AccessDenied"}), "an Allow of k=1")
					// Its own answer to a requester whom no tag refuses.
					who = user(allowS3)
					f.setPolicy("acctbkt", doc(onTag("Deny", "s3:GetObject", "StringEquals", `"9"`)))
					code, name = try()
					if c.code == "" {
						Expect(code).NotTo(BeElementOf(200, 403), name)
						return
					}
					Expect([]any{code, name}).To(Equal([]any{c.status, c.code}))
				})
			}

			It("reads no body of a request it refuses whatever the tags", func(ctx SpecContext) {
				refused := func(why string, hdr ...string) {
					GinkgoHelper()
					code, name, reads := text(ctx, "/acctbkt/o?tagging", tagBody("k", "1"), hdr...)
					Expect([]any{code, name, reads}).To(Equal([]any{403, "AccessDenied", 0}), why)
				}
				f.setPolicy("acctbkt", doc(onTag("Deny", "s3:PutObjectTagging", "StringEquals", `"9"`)))
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject"))
				refused("no policy allows it")
				who = bob()
				refused("the ACL does not grant it")
				who = anon()
				refused("anonymous")
				who = user(allowS3)
				refused("another expected owner", "X-Amz-Expected-Bucket-Owner", "someone")
				f.setPolicy("acctbkt", doc(onTag("Deny", "s3:PutObjectTagging", "StringEquals", `"9"`),
					stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*", "")))
				refused("another Deny")
				f.setPolicy("acctbkt", doc(stmt("Deny", `"*"`, "s3:PutObjectTagging", "arn:aws:s3:::*",
					`{"StringEquals": {"s3:RequestObjectTag/k": "9"}, "Null": {"aws:username": "true"}}`)))
				who = user(policyStmt("Allow", "Action", "*", "s3:GetObject"),
					stmt("Allow", "", "s3:PutObjectTagging", "arn:aws:s3:::*",
						`{"StringEquals": {"s3:RequestObjectTag/k": "1", "aws:username": "someone"}}`))
				refused("an Allow that another condition keeps from it")
			})

			It("answers a missing object before it reads the body", func(ctx SpecContext) {
				f.setPolicy("acctbkt", doc(onTag("Deny", "s3:PutObjectTagging", "StringEquals", `"9"`)))
				code, name, reads := text(ctx, "/acctbkt/missing?tagging", tagBody("k", "9"))
				Expect([]any{code, name, reads}).To(Equal([]any{404, "NoSuchKey", 0}))
			})
		})
	}
})

// failingReader fails every read.
type failingReader struct{ err error }

func (r *failingReader) Read([]byte) (int, error) { return 0, r.err }
