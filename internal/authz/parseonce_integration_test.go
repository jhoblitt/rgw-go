//go:build integration

package authz_test

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Bob's requests on alice's buckets, which their policies alone let him make.
var _ = Describe("the parses of an S3 request's policies", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context("on "+rel.String(), cephtest.On(rel), func() {
			var (
				f      *fixture
				h      *s3.Handler
				parses *parseLog
			)
			bobOn := func(effect, actions, resource string) string {
				return stmt(effect, awsPrincipal("arn:aws:iam:::user/bob"), actions, "arn:aws:s3:::"+resource, "")
			}
			BeforeEach(func(ctx SpecContext) {
				f = newSiteFixture(ctx, rel)
				id := withUserPolicy(bob(), marked("user"))
				h = writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: id} })
				parses = countParses()
			})
			// deleteKeys is a DeleteObjects in priv of each of names.
			deleteKeys := func(ctx SpecContext, names []string, hdr ...string) *httptest.ResponseRecorder {
				GinkgoHelper()
				var keys strings.Builder
				for _, name := range names {
					fmt.Fprintf(&keys, "<Object><Key>%s</Key></Object>", name)
				}
				rec := serveRec(ctx, h, http.MethodPost, "/priv?delete", "<Delete>"+keys.String()+"</Delete>", hdr...)
				Expect(rec.Code).To(Equal(http.StatusOK))
				return rec
			}

			It("are one of each for all the keys of a DeleteObjects", func(ctx SpecContext) {
				f.setPolicy("priv", marked("bucket", bobOn("Allow", "s3:DeleteObject", "priv/*"), bobOn("Deny", "s3:DeleteObject", "priv/kept*")))
				var names []string
				for i := range 60 {
					names = append(names, fmt.Sprintf("gone%d", i), fmt.Sprintf("kept%d", i))
				}
				for i := range 2 {
					body := deleteKeys(ctx, names).Body.String()
					Expect(strings.Count(body, "<Deleted><Key>gone")).To(Equal(60))
					Expect(strings.Count(body, "<Error><Key>kept")).To(Equal(60))
					Expect(parses.since()).To(Equal(map[string]int{"bucket": 1, "user": 1}), "request %d", i)
				}
			})

			It("are of the policy as the request finds it", func(ctx SpecContext) {
				f.setPolicy("priv", marked("before", bobOn("Allow", "s3:DeleteObject", "priv/*")))
				Expect(deleteKeys(ctx, []string{"a", "b"}).Body.String()).To(ContainSubstring("<Deleted><Key>a</Key>"))
				f.setPolicy("priv", marked("after", bobOn("Deny", "s3:DeleteObject", "priv/*")))
				Expect(deleteKeys(ctx, []string{"a", "b"}).Body.String()).To(ContainSubstring("<Error><Key>a</Key>"))
				Expect(parses.since()).To(Equal(map[string]int{"before": 1, "after": 1, "user": 2}))
			})

			It("are shared by a delete's check, its governance bypass and the checks made again", func(ctx SpecContext) {
				f.update("", "priv", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled })
				f.setPolicy("priv", marked("bucket", bobOn("Allow", "s3:*", "priv/*"),
					stmt("Deny", `"*"`, "s3:DeleteObject*", "arn:aws:s3:::priv/*", `{"StringEquals": {"s3:ExistingObjectTag/protected": "true"}}`)))
				until := meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: time.Now().Add(time.Hour)}
				locked := meta.ObjKey{Name: "locked", Instance: "v1"}
				f.site().AddObject(f.record("", "priv"), locked, "x", op.PutParams{Attrs: map[string][]byte{
					meta.AttrObjectRetention: encoded(func(e *denc.Encoder) { until.Encode(e, rel) }),
				}})
				body := serveRec(ctx, h, http.MethodPost, "/priv?delete", "<Delete><Object><Key>locked</Key><VersionId>v1</VersionId></Object>"+
					"<Object><Key>o</Key></Object></Delete>", "X-Amz-Bypass-Governance-Retention", "true").Body.String()
				Expect(body).To(ContainSubstring("<Deleted><Key>locked</Key>"))
				Expect(body).NotTo(ContainSubstring("<Error>"))
				Expect(parses.since()).To(Equal(map[string]int{"bucket": 1, "user": 1}))
			})

			It("are one for a GET, whose lock headers have checks of their own", func(ctx SpecContext) {
				f.update("", "priv", func(i *meta.BucketInfo) { i.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled })
				f.setPolicy("priv", marked("bucket", bobOn("Allow", "s3:GetObject*", "priv/*")))
				Expect(serveRec(ctx, h, http.MethodGet, "/priv/o", "").Code).To(Equal(http.StatusOK))
				Expect(parses.since()).To(Equal(map[string]int{"bucket": 1, "user": 1}))
			})

			Describe("of a copy", func() {
				copied := func(ctx SpecContext, from, to string) int {
					GinkgoHelper()
					return serveRec(ctx, h, http.MethodPut, "/"+to, "", "X-Amz-Copy-Source", from).Code
				}
				It("are one for each of the two buckets, which judge their own objects", func(ctx SpecContext) {
					allow := bobOn("Allow", "s3:*", "*")
					f.setPolicy("polbkt", marked("source", allow))
					f.setPolicy("priv", marked("dest", allow))
					Expect(copied(ctx, "/polbkt/o", "priv/new")).To(Equal(http.StatusOK))
					Expect(parses.since()).To(Equal(map[string]int{"source": 1, "dest": 1, "user": 1}))

					f.setPolicy("polbkt", marked("source", bobOn("Deny", "s3:GetObject", "*")))
					Expect(copied(ctx, "/polbkt/o", "priv/new")).To(Equal(http.StatusForbidden))
					Expect(copied(ctx, "/priv/o", "polbkt/new")).To(Equal(http.StatusForbidden), "nothing lets bob write there")
				})
				It("are one for each record of a bucket it copies within, the destination's and the source's", func(ctx SpecContext) {
					f.setPolicy("priv", marked("bucket", bobOn("Allow", "s3:*", "priv/*")))
					Expect(copied(ctx, "/priv/o", "priv/new")).To(Equal(http.StatusOK))
					Expect(parses.since()).To(Equal(map[string]int{"bucket": 2, "user": 1}))
				})
			})

			It("are one for GetBucketPolicyStatus, which reads the policy its check used", func(ctx SpecContext) {
				f.setPolicy("priv", marked("bucket", bobOn("Allow", "s3:GetBucketPolicyStatus", "priv")))
				rec := serveRec(ctx, h, http.MethodGet, "/priv?policyStatus", "")
				Expect(rec.Code).To(Equal(http.StatusOK))
				Expect(rec.Body.String()).To(ContainSubstring("<IsPublic>"))
				Expect(parses.since()).To(Equal(map[string]int{"bucket": 1, "user": 1}))
			})
		})
	}
})
