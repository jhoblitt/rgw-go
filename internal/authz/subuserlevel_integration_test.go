//go:build integration

package authz_test

import (
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a subuser's access level", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context("on "+rel.String(), cephtest.On(rel), func() {
			Describe("behind the S3 handler", func() {
				var (
					id op.Identity
					h  *s3.Handler
				)
				BeforeEach(func(ctx SpecContext) {
					h = writeHandler(newSiteFixture(ctx, rel), func() *op.AuthResult { return &op.AuthResult{Identity: id} })
				})
				// radosgw answers a bare -EACCES, whose document has no message.
				expectRefused := func(rec *httptest.ResponseRecorder) {
					GinkgoHelper()
					Expect(rec.Code).To(Equal(http.StatusForbidden))
					Expect(rec.Body.String()).To(ContainSubstring(`<Error><Code>AccessDenied</Code><Message></Message>`))
				}

				It("refuses with AccessDenied and no message", func(ctx SpecContext) {
					id = subuserOf(alice(), levelWrite)
					expectRefused(serveRec(ctx, h, http.MethodGet, "/", ""))
					id = subuserOf(alice(), levelRead)
					expectRefused(serveRec(ctx, h, http.MethodPut, "/new", ""))
				})

				// RGWCreateBucket::verify_permission asks for the permission first
				// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L3228-L3244 at v19.2.7,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3456-L3472 at v20.2.4).
				It("refuses a create before it counts the user's buckets", func(ctx SpecContext) {
					atLimit := func(level acl.Permission) op.Identity {
						sub := subuserOf(alice(), level)
						sub.User.MaxBuckets = 1
						return sub
					}
					id = atLimit(levelRead)
					expectRefused(serveRec(ctx, h, http.MethodPut, "/new", ""))
					id = atLimit(levelWrite)
					rec := serveRec(ctx, h, http.MethodPut, "/new", "")
					Expect(rec.Code).To(Equal(http.StatusBadRequest))
					Expect(rec.Body.String()).To(ContainSubstring("<Code>TooManyBuckets</Code>"))
				})
			})
		})
	}
})
