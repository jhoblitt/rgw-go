//go:build integration

package auth_test

import (
	"context"
	"net/http"

	"github.com/aws/aws-sdk-go-v2/aws"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("A system user's rgwx-uid", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		v     *auth.Verifier
	)

	BeforeEach(func(ctx SpecContext) {
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		store = cephsite.New(ctx, cephsite.Config{Now: fixedNow})
		store.AddUser(user("t1$bob", nil))
		store.AddUser(user("carol", func(u *meta.UserInfo) { u.System = 1 }))
		v = auth.New(cfg, store, store)
	})

	// sigV2 are carol's SigV2 requests of the query rgwx-uid=uid, which
	// neither route signs: the string to sign holds no rgwx- parameter.
	sigV2 := func(ctx context.Context, uid string) map[string]*http.Request {
		return map[string]*http.Request{
			"header-signed": headerV2Get(ctx, "http://s3.example.com/?rgwx-uid="+uid, "carol", "GET\n\n\n"+v2Date+"\n/"),
			"presigned": presignedV2(ctx, http.MethodGet, "/", "rgwx-uid="+uid, nil,
				accessKeyOf("carol"), secretOf("carol"), v2Expires, "GET\n\n\n"+v2Expires+"\n/"),
		}
	}

	It("is not taken from a SigV2 request, which signs none, on either route", func(ctx SpecContext) {
		for route, req := range sigV2(ctx, "t1%24bob") {
			res, err := v.Authenticate(ctx, req, anyPayload)
			Expect(err).NotTo(HaveOccurred(), route)
			Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{ID: "carol"})), route)
			Expect(res.Identity.Tenant).To(BeEmpty(), route)
			Expect(res.Identity.System).To(BeTrue(), route)
		}
	})

	It("is still taken from a SigV4 request, whose canonical query signs it, header-signed or presigned", func(ctx SpecContext) {
		creds := aws.Credentials{AccessKeyID: accessKeyOf("carol"), SecretAccessKey: secretOf("carol")}
		url, _, err := sdkSigner().PresignHTTP(ctx, creds,
			newGet(ctx, "http://s3.example.com/?rgwx-uid=t1%24bob&X-Amz-Expires=300"), "UNSIGNED-PAYLOAD", "s3", "us-east-1", fixedNow())
		Expect(err).NotTo(HaveOccurred())
		for route, req := range map[op.AuthRoute]*http.Request{
			op.RouteSigV4Header: signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=t1%24bob"), "carol"),
			op.RouteSigV4Query:  newGet(ctx, url),
		} {
			res, err := v.Authenticate(ctx, req, anyPayload)
			Expect(err).NotTo(HaveOccurred(), "route %d", route)
			Expect(res.Route).To(Equal(route))
			Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{Tenant: "t1", ID: "bob"})), "route %d", route)
			Expect(res.Identity.Tenant).To(Equal("t1"), "route %d", route)
		}
	})
})
