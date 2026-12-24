//go:build integration

package authz_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the write-side helpers", cephtest.CheckCluster, func() {
	var (
		// res looks up alice, bob and the account acme.
		res   authz.UserResolver
		eval  *authz.Evaluator
		alice acl.Owner
		bob   acl.Owner
	)
	BeforeEach(func(ctx SpecContext) {
		store := cephsite.New(ctx, cephsite.Config{})
		store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", Email: "alice@example.com"})
		store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob"})
		store.AddAccount(meta.AccountInfo{ID: acmeAcct, Name: "acme", Email: "acme@example.com"})
		res = authz.UserResolver{Users: store, Accounts: store}
		eval = authz.New(evalConfig(cephlink.Release()))
		alice = acl.Owner{ID: "alice", DisplayName: "Alice"}
		bob = acl.Owner{ID: "bob", DisplayName: "Bob"}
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
			Expect(p.ACL.Grants[0].Grant.ID).To(Equal(acmeAcct))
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
			Expect(res.OwnerByEmail(ctx, "ACME@example.com")).To(Equal(acl.Owner{ID: acmeAcct, DisplayName: "acme"}))
		})
		It("reports an email nothing holds as ErrUnresolvableEmail", func(ctx SpecContext) {
			_, err := res.OwnerByEmail(ctx, "nobody@example.com")
			Expect(err).To(MatchError(acl.ErrUnresolvableEmail))
			_, err = authz.UserResolver{Users: res.Users}.OwnerByEmail(ctx, "acme@example.com")
			Expect(err).To(MatchError(acl.ErrUnresolvableEmail))
		})
	})
})
