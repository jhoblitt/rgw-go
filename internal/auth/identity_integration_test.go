//go:build integration

package auth_test

import (
	"context"
	"net/http"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/auth"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("Verifier identities", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		cfg   auth.Config
		v     *auth.Verifier
	)

	BeforeEach(func(ctx SpecContext) {
		cfg = auth.DefaultConfig()
		cfg.Now = fixedNow
		store = newUncachedStore(ctx)
		store.AddUser(user("alice", func(u *meta.UserInfo) {
			u.OpMask = op.OpTypeRead
			u.Caps = meta.Caps{"users": 1}
		}))
		store.AddUser(user("t1$bob", nil))
		store.AddUser(user("carol", func(u *meta.UserInfo) { u.System = 1 }))
		store.AddUser(user("dave", func(u *meta.UserInfo) { u.Admin = 1 }))
		store.AddUser(user("erin", func(u *meta.UserInfo) {
			u.AccessKeys["AKERINAPP"] = meta.AccessKey{ID: "AKERINAPP", Secret: "secret-erin-app", Subuser: "erin:app", Active: true}
			u.SubUsers = map[string]meta.SubUser{"erin:app": {Name: "erin:app", Perm: 0x1}}
		}))
		store.AddUser(user("frank", func(u *meta.UserInfo) { u.AccountID = "RGW00000000000000001" }))
		store.AddAccount(meta.AccountInfo{ID: "RGW00000000000000001", Tenant: "acct-tenant", Name: "acme", MaxBuckets: 7})
		store.AddUser(user("grace", func(u *meta.UserInfo) {
			k := u.AccessKeys["AKGRACE"]
			k.Active = false
			u.AccessKeys["AKGRACE"] = k
		}))
		store.AddUser(user("henry", func(u *meta.UserInfo) { u.AccountID = "RGW00000000000000009" })) // no such account
		v = auth.New(cfg, store, store)
	})

	authenticate := func(ctx context.Context, req *http.Request) (*op.AuthResult, error) {
		return v.Authenticate(ctx, req, anyPayload)
	}
	get := func(ctx context.Context, id string) *op.AuthResult {
		res, err := authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), id))
		Expect(err).NotTo(HaveOccurred(), "user %q", id)
		return res
	}

	It("fills the identity the way LocalApplier does", func(ctx SpecContext) {
		res := get(ctx, "alice")
		rec, err := store.GetUser(ctx, meta.UserID{ID: "alice"})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Anonymous).To(BeFalse())
		Expect(res.Identity.User).NotTo(BeNil())
		Expect(*res.Identity.User).To(Equal(rec.Info))
		Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{ID: "alice"})))
		Expect(res.Identity.Account).To(BeNil())
		Expect(res.Identity.SubUser).To(BeEmpty())
		Expect(res.Identity.Tenant).To(BeEmpty())
		Expect(res.Identity.AccessKey).To(Equal("AKALICE"))
		Expect(res.Identity.OpMask).To(Equal(op.OpTypeRead))
		Expect(res.Identity.Caps).To(Equal(meta.Caps{"users": 1}))
		Expect(res.Identity.Admin).To(BeFalse())
		Expect(res.Identity.System).To(BeFalse())
		Expect(res.Identity.Attrs).To(Equal(rec.Attrs))
		Expect(res.PayloadSHA256).To(Equal("UNSIGNED-PAYLOAD"))
		Expect(res.Body).To(BeNil())
		Expect(res.Route).To(Equal(op.RouteSigV4Header))
	})

	It("carries the tenant, the subuser, and admin as admin-or-system", func(ctx SpecContext) {
		Expect(get(ctx, "t1$bob").Identity.Tenant).To(Equal("t1"))
		Expect(get(ctx, "erin").Identity.SubUser).To(BeEmpty(), "the primary key names no subuser")
		res, err := authenticate(ctx, signWith(ctx, newGet(ctx, "http://s3.example.com/"), "AKERINAPP", "secret-erin-app", fixedNow()))
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.SubUser).To(Equal("erin:app"))
		Expect(res.Identity.AccessKey).To(Equal("AKERINAPP"))
		Expect(res.Identity.User.UserID).To(Equal(meta.UserID{ID: "erin"}))
		carol, dave := get(ctx, "carol"), get(ctx, "dave")
		Expect(carol.Identity.System).To(BeTrue())
		Expect(carol.Identity.Admin).To(BeTrue(), "is_admin_of is admin || system")
		Expect(dave.Identity.Admin).To(BeTrue())
		Expect(dave.Identity.System).To(BeFalse())
	})

	It("loads the account of an account user and owns as the account", func(ctx SpecContext) {
		res := get(ctx, "frank")
		Expect(res.Identity.Account).NotTo(BeNil())
		Expect(res.Identity.Account.Name).To(Equal("acme"))
		Expect(res.Identity.Account.MaxBuckets).To(BeEquivalentTo(7))
		Expect(res.Identity.Owner).To(Equal(meta.AccountOwner("RGW00000000000000001")))
		Expect(res.Identity.Tenant).To(BeEmpty(), "get_tenant is the user's, not the account's")
	})

	It("denies an account user whose account cannot be loaded, or when there is no account store", func(ctx SpecContext) {
		_, err := authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "henry"))
		Expect(err).To(MatchError(op.ErrAccessDenied))
		noAccounts := auth.New(cfg, store, nil)
		_, err = noAccounts.Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "frank"), anyPayload)
		Expect(err).To(MatchError(op.ErrAccessDenied))
		_, err = noAccounts.Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice"), anyPayload)
		Expect(err).NotTo(HaveOccurred(), "a user outside an account needs no account store")
	})

	It("loads the account before it compares the signature, as LocalEngine does", func(ctx SpecContext) {
		_, err := authenticate(ctx, signWith(ctx, newGet(ctx, "http://s3.example.com/"), "AKHENRY", "not-henrys-secret", fixedNow()))
		Expect(err).To(MatchError(op.ErrAccessDenied))
	})

	It("answers InvalidAccessKeyId for an unknown or inactive key and AccessDenied for a key the user record lacks, naming no key", func(ctx SpecContext) {
		_, err := authenticate(ctx, signWith(ctx, newGet(ctx, "http://s3.example.com/"), "AKNOBODY", "x", fixedNow()))
		Expect(err).To(MatchError(op.ErrInvalidAccessKeyID))
		Expect(err.Error()).NotTo(ContainSubstring("AKNOBODY"), "an unknown key")
		_, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "grace"))
		Expect(err).To(MatchError(op.ErrInvalidAccessKeyID), "no index names an inactive key")

		indexKey(store, accessKeyOf("grace"), "grace")
		_, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "grace"))
		Expect(err).To(MatchError(op.ErrInvalidAccessKeyID), "an index that names the inactive key's user")
		Expect(err.Error()).NotTo(ContainSubstring("AKGRACE"), "an inactive key")

		editUser(store, "alice", func(u *meta.UserInfo) { u.AccessKeys = nil })
		_, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice"))
		Expect(err).To(MatchError(op.ErrAccessDenied), "a key the index knows but the record lost")
		Expect(err.Error()).NotTo(ContainSubstring("AKALICE"), "a key the record lost")
	})

	It("takes the access key id from the lookup, not from the stored key", func(ctx SpecContext) {
		editUser(store, "alice", func(u *meta.UserInfo) {
			k := u.AccessKeys["AKALICE"]
			k.ID = ""
			u.AccessKeys["AKALICE"] = k
		})
		asked := lookups(store)
		Expect(get(ctx, "alice").Identity.AccessKey).To(Equal("AKALICE"))
		Expect(objects(asked)).To(Equal([]string{"AKALICE", "alice"}))
	})

	DescribeTable("logs a key lookup's store failure once, under the request's id, with its code and none of the request's credentials",
		func(ctx SpecContext, fail func(cephtap.Pick), limit time.Duration, storeErr error, code string) {
			const id = "tx000000000000000000001-0068d7a1b2-4155-z"
			buf := captureLog()
			fail(store.Site.On(cephtap.Reads, store.Site.At(store.AccessKey("AKALICE"))))
			req := signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice")
			rctx, cancel := context.WithTimeout(op.WithRequestID(ctx, id), limit)
			defer cancel()
			_, err := authenticate(rctx, req)
			Expect(err).To(MatchError(op.ErrInvalidAccessKeyID), "LocalEngine::authenticate denies any lookup failure")
			Expect(err).NotTo(MatchError(storeErr), "the store's error stays out of the answer")
			Expect(err.Error()).NotTo(ContainSubstring("AKALICE"))
			Expect(logRecords(buf)).To(ConsistOf(SatisfyAll(failedKeyLookup(code), HaveKeyWithValue("request_id", id))))
			_, sig, _ := strings.Cut(req.Header.Get("Authorization"), "Signature=")
			Expect(sig).NotTo(BeEmpty())
			Expect(buf.String()).NotTo(ContainSubstring("AKALICE"), "the access key")
			Expect(buf.String()).NotTo(ContainSubstring(secretOf("alice")), "the secret")
			Expect(buf.String()).NotTo(ContainSubstring(sig), "the signature")
		},
		Entry("a read the OSD refuses for the caps of the gateway's key",
			func(p cephtap.Pick) { p.Refuse(cephtap.EPERM) }, time.Minute, radosclient.ErrPermission, "AccessDenied"),
		Entry("a read that timed out",
			func(p cephtap.Pick) { p.Refuse(cephtap.ETIMEDOUT) }, time.Minute, radosclient.ErrTimedOut, "RequestTimeout"),
		Entry("an expired deadline, radosgw's RequestTimeout",
			func(p cephtap.Pick) { p.Before(func(ctx context.Context, _ cephtap.Op) { <-ctx.Done() }).Send() },
			time.Second, context.DeadlineExceeded, "RequestTimeout"),
	)

	It("refuses a key lookup its client's departure cut short as a gone client's, logging no error", func(ctx SpecContext) {
		buf := captureLog()
		rctx, cancel := context.WithCancel(ctx)
		defer cancel()
		store.Site.On(cephtap.Reads, store.Site.At(store.AccessKey("AKALICE"))).
			Before(func(context.Context, cephtap.Op) { cancel() }). // net/http cancels a request's context once its connection is gone
			Send()
		_, err := authenticate(rctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "alice"))
		Expect(err).To(MatchError(op.ErrInvalidAccessKeyID))
		Expect(err).To(MatchError(context.Canceled), "the protocol handler ends the request instead of answering it")
		Expect(err.Error()).NotTo(ContainSubstring("AKALICE"))
		Expect(logRecords(buf)).To(BeEmpty(), "logged at debug: the store did nothing wrong")
	})

	It("denies an rgwx-uid user that does not load, and logs a failure other than a missing user without the rgwx-uid", func(ctx SpecContext) {
		buf := captureLog()
		pool, ns, oid := store.User(meta.UserID{Tenant: "t1", ID: "bob"})
		store.Site.On(cephtap.Reads, store.Site.At(pool, ns, oid)).Refuse(cephtap.ETIMEDOUT)
		asked := lookups(store)
		req := signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=t1%24bob"), "carol")
		_, err := authenticate(ctx, req)
		Expect(err).To(MatchError(op.ErrAccessDenied))
		Expect(err).NotTo(MatchError(radosclient.ErrTimedOut), "the store's error stays out of the answer")
		Expect(err.Error()).NotTo(ContainSubstring("bob"))
		Expect(objects(asked)).To(Equal([]string{"AKCAROL", "carol", "t1$bob"}))
		recs := logRecords(buf)
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("level", "ERROR"))
		Expect(recs[0]).To(HaveKeyWithValue("code", "RequestTimeout"))
		Expect(buf.String()).NotTo(ContainSubstring("bob"))

		buf.Reset()
		store.Site.Remove(pool, ns, oid)
		_, err = authenticate(ctx, req)
		Expect(err).To(MatchError(op.ErrAccessDenied))
		Expect(err).NotTo(MatchError(op.ErrNoSuchUser), "the store's error stays out of the answer")
		Expect(logRecords(buf)).To(BeEmpty(), "a missing user is not an error to log")
	})

	It("logs no lookup of a key nobody has", func(ctx SpecContext) {
		buf := captureLog()
		_, err := authenticate(ctx, signWith(ctx, newGet(ctx, "http://s3.example.com/"), "AKNOBODY", "x", fixedNow()))
		Expect(err).To(MatchError(op.ErrInvalidAccessKeyID))
		Expect(logRecords(buf)).To(BeEmpty(), "an unknown key is not an error to log")
	})

	It("denies an rgwx-uid account that does not load, and logs it without the rgwx-uid", func(ctx SpecContext) {
		buf := captureLog()
		const id = "RGW00000000000000009"
		_, err := authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid="+id), "carol"))
		Expect(err).To(MatchError(op.ErrAccessDenied))
		Expect(err.Error()).NotTo(ContainSubstring(id))
		recs := logRecords(buf)
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("level", "ERROR"))
		Expect(recs[0]).To(HaveKeyWithValue("code", "NoSuchEntity"))
		Expect(buf.String()).NotTo(ContainSubstring(id))

		buf.Reset()
		_, err = auth.New(cfg, store, nil).Authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid="+id), "carol"), anyPayload)
		Expect(err).To(MatchError(op.ErrAccessDenied), "no account store")
		Expect(err.Error()).NotTo(ContainSubstring(id))
		Expect(logRecords(buf)).To(HaveLen(1))
		Expect(buf.String()).NotTo(ContainSubstring(id))
	})

	It("logs the stored account id of an account user whose account does not load", func(ctx SpecContext) {
		buf := captureLog()
		_, err := authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/"), "henry"))
		Expect(err).To(MatchError(op.ErrAccessDenied))
		recs := logRecords(buf)
		Expect(recs).To(HaveLen(1))
		Expect(recs[0]).To(HaveKeyWithValue("level", "ERROR"))
		Expect(recs[0]).To(HaveKeyWithValue("account_id", "RGW00000000000000009"))
	})

	It("honors rgwx-uid for a system user only", func(ctx SpecContext) {
		res, err := authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=t1%24bob"), "carol"))
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{Tenant: "t1", ID: "bob"})))
		Expect(res.Identity.Tenant).To(Equal("t1"))
		Expect(res.Identity.User.UserID).To(Equal(meta.UserID{ID: "carol"}), "the identity is still carol's")
		Expect(res.Identity.AccessKey).To(Equal("AKCAROL"))

		res, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=RGW00000000000000001"), "carol"))
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Owner).To(Equal(meta.AccountOwner("RGW00000000000000001")))
		Expect(res.Identity.Tenant).To(Equal("acct-tenant"))
		Expect(res.Identity.Account).To(BeNil(), "carol belongs to no account")

		_, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=nobody"), "carol"))
		Expect(err).To(MatchError(op.ErrAccessDenied), "a user that does not load")
		_, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=RGW00000000000000009"), "carol"))
		Expect(err).To(MatchError(op.ErrAccessDenied), "an account that does not load")

		res, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid="), "carol"))
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{ID: "carol"})), "an empty rgwx-uid names no one")

		res, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=t1%24bob"), "alice"))
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Identity.Owner).To(Equal(meta.UserOwner(meta.UserID{ID: "alice"})), "ignored for a non-system user")
		Expect(res.Identity.Tenant).To(BeEmpty())
		_, err = authenticate(ctx, signedAs(ctx, newGet(ctx, "http://s3.example.com/?rgwx-uid=nobody"), "alice"))
		Expect(err).NotTo(HaveOccurred(), "a non-system user's rgwx-uid is never looked up")
	})
})
