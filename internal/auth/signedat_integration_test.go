//go:build integration

package auth_test

import (
	"context"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the signing time of a result", cephtest.CheckCluster, func() {
	var v *auth.Verifier
	BeforeEach(func(ctx SpecContext) {
		store := cephsite.New(ctx, cephsite.Config{Now: fixedNow})
		store.AddUser(user("alice", nil))
		cfg := auth.DefaultConfig()
		// Within the presigned URL's life and the header's grace.
		cfg.Now = func() time.Time { return fixedNow().Add(4 * time.Minute) }
		v = auth.New(cfg, store, store)
	})
	build := func(ctx context.Context, f signedRoute) *http.Request {
		return f.build(ctx, http.MethodGet, "/b/k", nil, accessKeyOf("alice"), secretOf("alice"))
	}

	It("is a SigV4 presigned URL's date, and no other route's", func(ctx SpecContext) {
		for _, f := range signedRoutes {
			res, err := v.Authenticate(ctx, build(ctx, f), anyPayload)
			Expect(err).NotTo(HaveOccurred(), f.name)
			if f.name == v4Query.name {
				Expect(res.Route).To(Equal(op.RouteSigV4Query))
				Expect(res.SignedAt).To(HaveValue(BeTemporally("==", fixedNow())))
			} else {
				Expect(res.SignedAt).To(BeNil(), f.name)
			}
		}
		res, err := v.Authenticate(ctx, newGet(ctx, "http://s3.example.com/b/k"), anyPayload)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Route).To(Equal(op.RouteAnonymous))
		Expect(res.SignedAt).To(BeNil())
	})

	DescribeTable("is a SigV4 form's x-amz-date, where it parses",
		func(ctx SpecContext, sigV4 bool, date string, want *time.Time) {
			creds := aliceV4()
			if !sigV4 {
				creds = v2Form(accessKeyOf("alice"), secretOf("alice"), s3testsPolicy)
			}
			creds.Date = date
			res, err := v.AuthenticateBrowserUpload(ctx, creds)
			Expect(err).NotTo(HaveOccurred())
			Expect(res.FormSigV4).To(Equal(sigV4))
			Expect(res.SignedAt).To(Equal(want))
		},
		Entry("a date", true, "20150830T123600Z", new(fixedNow())),
		Entry("a date in the extended form", true, "2015-08-30T12:36:00Z", nil),
		Entry("no date", true, "", nil),
		Entry("text", true, "now", nil),
		Entry("a SigV2 form's, which reads none", false, "20150830T123600Z", nil),
	)
})
