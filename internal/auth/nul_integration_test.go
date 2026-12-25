//go:build integration

package auth_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a NUL in a credential that names a RADOS object", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		asked *cephtap.Log
		v     *auth.Verifier
	)
	BeforeEach(func(ctx SpecContext) {
		store = newUncachedStore(ctx)
		store.AddUser(user("carol", func(u *meta.UserInfo) { u.System = 1 }))
		// Whom the rgwx-uids below name, cut at their NUL.
		store.AddUser(user("t1$bob", nil))
		store.AddAccount(meta.AccountInfo{ID: "RGW00000000000000001", Tenant: "acct-tenant", Name: "acme"})
		cfg := auth.DefaultConfig()
		cfg.Now = fixedNow
		v = auth.New(cfg, store, store)
		asked = lookups(store)
	})

	DescribeTable("answers a system user's rgwx-uid holding one AccessDenied without loading it",
		func(ctx SpecContext, uid string) {
			_, err := v.Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid="+uid), "carol"), anyPayload)
			Expect(err).To(MatchError(op.ErrAccessDenied))
			Expect(objects(asked)).To(Equal([]string{"AKCAROL", "carol"}), "neither a user's object nor an account's for the rgwx-uid")
		},
		Entry("a user", "t1%24bob%00x"),
		Entry("an account", "RGW00000000000000001%00"),
	)

	It("looks up a key without one", func(ctx SpecContext) {
		_, err := v.Authenticate(ctx, newGet(ctx, "http://s3.example.com/?AWSAccessKeyId=AKCAROL&Expires=1441000000&Signature=x"), anyPayload)
		Expect(err).To(MatchError(op.ErrSignatureDoesNotMatch))
		Expect(objects(asked)).To(Equal([]string{"AKCAROL", "carol"}))
	})
})
