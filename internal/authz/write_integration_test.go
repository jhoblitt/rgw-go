//go:build integration

package authz_test

import (
	"context"
	"errors"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the write-side helpers", cephtest.CheckCluster, func() {
	var (
		// res looks up alice, bob, tenant a's b and the account acme.
		res   authz.UserResolver
		eval  *authz.Evaluator
		alice acl.Owner
		bob   acl.Owner
	)
	BeforeEach(func(ctx SpecContext) {
		store := cephsite.New(ctx, cephsite.Config{})
		store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", Email: "alice@example.com"})
		store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob"})
		store.AddUser(meta.UserInfo{UserID: meta.UserID{Tenant: "a", ID: "b"}, DisplayName: "B"})
		store.AddAccount(meta.AccountInfo{ID: acmeAcct, Name: "acme", Email: "acme@example.com"})
		res = authz.UserResolver{Users: store, Accounts: store}
		eval = authz.New(evalConfig(cephlink.Release()))
		alice = acl.Owner{ID: meta.ParseOwner("alice"), DisplayName: "Alice"}
		bob = acl.Owner{ID: meta.ParseOwner("bob"), DisplayName: "Bob"}
	})

	private := func(o acl.Owner) acl.Policy { return canned(o, o, "private") }

	Describe("BuildACL", func() {
		It("parses a body that names no canned ACL or grant header", func(ctx SpecContext) {
			existing := private(alice)
			p, err := eval.BuildACL(ctx, bucketReq(existing, nil), res, existing,
				aclDoc("alice", userGrantXML("alice", "FULL_CONTROL"), userGrantXML("bob", "READ")), false)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.Owner).To(Equal(alice))
			Expect(p.ACL.Grants).To(HaveLen(2))
		})
		It("refuses a body whose owner is not the existing owner", func(ctx SpecContext) {
			existing := private(alice)
			_, err := eval.BuildACL(ctx, bucketReq(existing, nil), res, existing, aclDoc("bob", userGrantXML("bob", "FULL_CONTROL")), false)
			Expect(err).To(MatchError(acl.ErrOwnerMismatch))
			e := op.AsError(authz.ErrorFor(err))
			Expect(e.Code).To(Equal("AccessDenied"))
			Expect(e.Message).To(Equal("Cannot modify ACL Owner"), "rgw_op.cc:5859-5864 at v19.2.6")
		})
		It("refuses a body whose owner is another user of the existing owner's string form", func(ctx SpecContext) {
			body := aclDoc("a$b", userGrantXML("alice", "FULL_CONTROL"))
			for id, want := range map[meta.UserID]error{{ID: "a$b"}: acl.ErrOwnerMismatch, {Tenant: "a", ID: "b"}: nil} {
				existing := private(acl.Owner{ID: meta.UserOwner(id), DisplayName: "B"})
				Expect(existing.Owner.ID.String()).To(Equal("a$b"))
				_, err := eval.BuildACL(ctx, bucketReq(private(alice), nil), res, existing, body, false)
				if want == nil {
					Expect(err).NotTo(HaveOccurred(), "%+v", id)
				} else {
					Expect(err).To(MatchError(want), "%+v", id)
				}
			}
		})
		It("lets any owner through when the existing policy names none", func(ctx SpecContext) {
			_, err := eval.BuildACL(ctx, bucketReq(private(alice), nil), res, acl.Policy{}, aclDoc("bob", userGrantXML("bob", "FULL_CONTROL")), false)
			Expect(err).NotTo(HaveOccurred(), "ACLOwner::empty, rgw_acl.cc:249-255")
		})
		Describe("the grant limit", func() {
			grants := func(n int) []byte {
				gs := make([]string, n)
				for i := range gs {
					gs[i] = userGrantXML("bob", "READ")
				}
				return aclDoc("alice", gs...)
			}
			It("accepts rgw_acl_grants_max_num grants", func(ctx SpecContext) {
				existing := private(alice)
				p, err := eval.BuildACL(ctx, bucketReq(existing, nil), res, existing, grants(100), false)
				Expect(err).NotTo(HaveOccurred())
				Expect(p.ACL.Grants).To(HaveLen(100))
			})
			It("refuses one more as LimitExceeded with radosgw's message", func(ctx SpecContext) {
				existing := private(alice)
				_, err := eval.BuildACL(ctx, bucketReq(existing, nil), res, existing, grants(101), false)
				Expect(err).To(MatchError(acl.ErrTooManyGrants))
				e := op.AsError(authz.ErrorFor(err))
				Expect(e.Code).To(Equal("LimitExceeded"))
				Expect(e.Message).To(Equal("The request is rejected, because the acl grants number you requested is larger than the maximum 100 grants allowed in an acl."),
					"rgw_op.cc:5875-5882 at v19.2.6")
			})
			It("takes a negative limit for 100", func(ctx SpecContext) {
				cfg := evalConfig(cephlink.Release())
				cfg.ACLGrantsMaxNum = -1
				existing := private(alice)
				r := bucketReq(existing, nil)
				_, err := authz.New(cfg).BuildACL(ctx, r, res, existing, grants(100), false)
				Expect(err).NotTo(HaveOccurred(), "rgw_op.cc:5869-5872 at v19.2.6")
				_, err = authz.New(cfg).BuildACL(ctx, r, res, existing, grants(101), false)
				Expect(err).To(MatchError(acl.ErrTooManyGrants))
			})
		})
		It("builds the ACL from grant headers alone for the existing owner", func(ctx SpecContext) {
			existing := private(alice)
			p, err := eval.BuildACL(ctx, bucketReq(existing, nil, "X-Amz-Grant-Read", `id="bob"`), res, existing, nil, false)
			Expect(err).NotTo(HaveOccurred())
			want, err := acl.FromHeaders(ctx, res, alice, acl.GrantHeaders{Read: `id="bob"`})
			Expect(err).NotTo(HaveOccurred())
			Expect(p).To(Equal(want))
			Expect(p.ACL.Grants).To(HaveLen(1))
		})
		It("builds from grant headers on a bucket whose canned name it ignores", func(ctx SpecContext) {
			existing := private(alice)
			r := bucketReq(existing, nil, "X-Amz-Acl", "bucket-owner-read", "X-Amz-Grant-Read", `id="bob"`)
			p, err := eval.BuildACL(ctx, r, res, existing, nil, false)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.ACL.Grants).To(HaveLen(1))
		})
	})

	Describe("BuildDefaultACL", func() {
		req := func(hdr ...string) *op.Request {
			h := http.Header{}
			for i := 0; i+1 < len(hdr); i += 2 {
				h.Add(hdr[i], hdr[i+1])
			}
			return &op.Request{Header: h}
		}
		It("builds from grant headers alone", func(ctx SpecContext) {
			p, err := eval.BuildDefaultACL(ctx, req("X-Amz-Grant-Full-Control", `emailAddress="acme@example.com"`), res, bob, alice, acl.ObjectWriter)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.Owner).To(Equal(bob))
			Expect(p.ACL.Grants).To(HaveLen(1))
			Expect(p.ACL.Grants[0].Grant.ID.String()).To(Equal(acmeAcct))
			Expect(p.ACL.Grants[0].Grant.Name).To(Equal("acme"))
		})
		It("answers a grant to an unknown user as NoSuchKey through ErrorFor", func(ctx SpecContext) {
			_, err := eval.BuildDefaultACL(ctx, req("X-Amz-Grant-Read", `id="nobody"`), res, bob, alice, acl.ObjectWriter)
			Expect(err).To(MatchError(acl.ErrGranteeNotFound))
			Expect(op.AsError(authz.ErrorFor(err)).Status).To(Equal(404))
		})
	})

	Describe("UserResolver", func() {
		It("names a user by its display name and an account by its name", func(ctx SpecContext) {
			Expect(res.DisplayName(ctx, userOwner("", "alice"))).To(Equal("Alice"))
			Expect(res.DisplayName(ctx, meta.AccountOwner(acmeAcct))).To(Equal("acme"))
		})
		It("reports a user or account that does not exist as ErrNoSuchOwner", func(ctx SpecContext) {
			_, err := res.DisplayName(ctx, userOwner("", "nobody"))
			Expect(err).To(MatchError(acl.ErrNoSuchOwner))
			_, err = res.DisplayName(ctx, meta.AccountOwner("RGW00000000000000008"))
			Expect(err).To(MatchError(acl.ErrNoSuchOwner))
		})
		It("resolves an email to a user, or else to an account", func(ctx SpecContext) {
			Expect(res.OwnerByEmail(ctx, "alice@example.com")).To(Equal(alice))
			Expect(res.OwnerByEmail(ctx, "ACME@example.com")).To(Equal(acl.Owner{ID: meta.ParseOwner(acmeAcct), DisplayName: "acme"}))
		})
		It("reports an email nothing holds as ErrUnresolvableEmail", func(ctx SpecContext) {
			_, err := res.OwnerByEmail(ctx, "nobody@example.com")
			Expect(err).To(MatchError(acl.ErrUnresolvableEmail))
			_, err = authz.UserResolver{Users: res.Users}.OwnerByEmail(ctx, "acme@example.com")
			Expect(err).To(MatchError(acl.ErrUnresolvableEmail))
		})
		Describe("a lookup that fails other than by a miss", func() {
			const (
				secret     = "grantee-secret@example.com"
				secretAcct = "RGW00000000000000007"
			)
			var (
				store   *cephsite.Store
				failing authz.UserResolver
			)
			// The gateway keeps no copy of what it stored, so each lookup asks
			// Ceph. secret is the id of one user, and the email of an account.
			BeforeEach(func(ctx SpecContext) {
				store = cephsite.New(ctx, cephsite.Config{Options: map[string]string{"rgw_cache_enabled": "false"}})
				store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: secret}, DisplayName: "Secret"})
				store.AddAccount(meta.AccountInfo{ID: secretAcct, Name: "secret", Email: secret})
				failing = authz.UserResolver{Users: store, Accounts: store}
			})
			reads := func(pool, ns, oid string) cephtap.Pick {
				GinkgoHelper()
				return store.Site.On(cephtap.Reads, store.Site.At(pool, ns, oid)).Every()
			}
			emailIndex := func() (pool, ns, oid string) {
				p := store.ZoneParams().UserEmailPool
				return p.Name, p.NS, secret
			}
			expectFailure := func(err error, want *op.Error) {
				GinkgoHelper()
				Expect(err).To(MatchError(want))
				Expect(errors.Is(err, acl.ErrNoSuchOwner)).To(BeFalse(), "not a miss: %v", err)
				Expect(errors.Is(err, acl.ErrUnresolvableEmail)).To(BeFalse(), "not a miss: %v", err)
				Expect(err.Error()).NotTo(ContainSubstring(secret), "a grantee may be a request header's value")
			}
			// expectSecret checks that the store's own error names the grantee, so
			// that expectFailure's last check has something to find.
			expectSecret := func(err error) {
				GinkgoHelper()
				Expect(err).To(MatchError(ContainSubstring(secret)))
			}
			It("passes a user read's failure on as its S3 error", func(ctx SpecContext) {
				reads(store.User(meta.UserID{ID: secret})).Refuse(cephtap.EIO)
				_, cause := store.GetUser(ctx, meta.UserID{ID: secret})
				expectSecret(cause)
				_, err := failing.DisplayName(ctx, userOwner("", secret))
				expectFailure(err, op.ErrUnknown)
			})
			It("passes an account lookup's failure on as its S3 error", func(ctx SpecContext) {
				reads(store.Account(secretAcct)).Refuse(cephtap.EPERM)
				_, err := failing.DisplayName(ctx, meta.AccountOwner(secretAcct))
				expectFailure(err, op.ErrAccessDenied)
			})
			It("passes a failed email index read on", func(ctx SpecContext) {
				index := reads(emailIndex()).Refuse(cephtap.ETIMEDOUT)
				_, err := failing.OwnerByEmail(ctx, secret)
				expectFailure(err, op.ErrRequestTimedOut)
				Expect(index.Hits()).To(Equal(1), "the account's lookup would read the index again")
			})
			It("passes an account email lookup's failure on", func(ctx SpecContext) {
				reads(store.Account(secretAcct)).Refuse(cephtap.EPERM)
				_, err := failing.OwnerByEmail(ctx, secret)
				expectFailure(err, op.ErrAccessDenied)
			})
			DescribeTable("keeps the context error that ended a lookup, and none of its text",
				func(ctx SpecContext, ended error, newCtx func(context.Context) (context.Context, context.CancelFunc), read int,
					lookup func(context.Context, authz.UserResolver) error,
				) {
					lookupCtx, cancel := newCtx(ctx)
					defer cancel()
					// The client leaves during the read. A deadline that has passed
					// ends the read before it is sent.
					reads := store.Site.On(cephtap.Reads).MayTakeNone().Before(func(context.Context, cephtap.Op) { cancel() }).Send()
					err := lookup(lookupCtx, failing)
					expectFailure(err, op.ErrRequestTimedOut)
					Expect(reads.Hits()).To(Equal(read))
					Expect(err).To(MatchError(ended), "a client that went away ends its request")
				},
				Entry("an email lookup its client's departure canceled", context.Canceled, context.WithCancel, 1,
					func(ctx context.Context, r authz.UserResolver) error {
						_, err := r.OwnerByEmail(ctx, secret)
						return err
					}),
				Entry("a user lookup whose deadline passed", context.DeadlineExceeded,
					func(ctx context.Context) (context.Context, context.CancelFunc) {
						return context.WithDeadline(ctx, time.Unix(0, 0))
					}, 0,
					func(ctx context.Context, r authz.UserResolver) error {
						_, err := r.DisplayName(ctx, userOwner("", secret))
						return err
					}),
			)
			It("renders a record that does not decode as InternalError", func(ctx SpecContext) {
				pool, ns, oid := store.User(meta.UserID{ID: secret})
				store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) { o.Data = []byte{0xff} })
				_, cause := store.GetUser(ctx, meta.UserID{ID: secret})
				expectSecret(cause)
				_, err := failing.DisplayName(ctx, userOwner("", secret))
				expectFailure(err, op.ErrInternalError)
			})
		})
	})
})
