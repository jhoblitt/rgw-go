package authz_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// A bucket policy that allows an account means that the account may hand the
// access on, and not that every user of it is let in: Ceph's main asks an
// identity policy to allow too
// (https://github.com/ceph/ceph/blob/82e171eb7a8a9caa808d741ccaba5d7b96bd0f0f/src/rgw/rgw_common.cc#L1254-L1265).
var _ = Describe("a bucket policy that allows an account or a tenant", func() {
	const denyGet = `{"Effect": "Deny", "Action": "s3:GetObject", "Resource": "*"}`
	accountOf := func(acct, id string) op.Identity { return accountIdentity(acct, id, meta.IdentityRGW) }
	arn := func(account, name string) string { return `"arn:aws:iam::` + account + `:` + name + `"` }

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		var f *fixture
		allow := func(resource string, principals ...string) string {
			return stmt("Allow", `{"AWS": [`+strings.Join(principals, ", ")+`]}`, "s3:GetObject", "arn:aws:s3:::"+resource+"/*", "")
		}
		expect := func(who op.Identity, bucket string, granted bool, what string) {
			GinkgoHelper()
			err := f.getObject(who, bucket, "o")
			if granted {
				Expect(err).NotTo(HaveOccurred(), what)
			} else {
				Expect(err).To(MatchError(op.ErrAccessDenied), what)
			}
		}

		Describe("on "+rel.String(), func() {
			BeforeEach(func() {
				f = newLoadedFixture(rel)
				dave := userOwner("t2", "dave")
				f.tenantBucket("t2", "tb", dave, aclAttr(ownerACL(dave)))
				f.tenantObject("t2", "tb", "o", aclAttr(ownerACL(dave)), nil)
			})

			DescribeTable("judges the account's own users",
				// bare is a user without a policy, allowed and denied ones whose
				// policy says so.
				func(principal string, bare, allowed, denied, root bool) {
					f.setPolicy("acctbkt", doc(allow("acctbkt", principal)))
					expect(accountOf(ownAcct, "u1"), "acctbkt", bare, "no identity policy")
					expect(withUserPolicy(accountOf(ownAcct, "u1"), allowGet), "acctbkt", allowed, "an identity Allow")
					expect(withUserPolicy(accountOf(ownAcct, "u1"), doc(denyGet)), "acctbkt", denied, "an identity Deny")
					expect(accountIdentity(ownAcct, "r1", meta.IdentityRoot), "acctbkt", root, "the account's root")
				},
				Entry("named by its ARN", arn(ownAcct, "root"), false, true, false, true),
				Entry("named by its id", `"`+ownAcct+`"`, false, true, false, true),
				Entry("where it names the user", arn(ownAcct, "user/u1"), true, true, false, true),
				Entry("where it names everyone", `"*"`, true, true, false, true),
				Entry("where it names another user", arn(ownAcct, "user/u2"), false, true, false, true),
			)

			It("counts the user's own principal or everyone wherever it stands", func() {
				own, account, everyone := arn(ownAcct, "user/u1"), arn(ownAcct, "root"), `"*"`
				for _, statements := range [][]string{
					{allow("acctbkt", own), allow("acctbkt", account)},
					{allow("acctbkt", account), allow("acctbkt", own)},
					{allow("acctbkt", account), allow("acctbkt", everyone), allow("acctbkt", account)},
					{allow("acctbkt", account, own)},
					{allow("acctbkt", own, account)},
				} {
					f.setPolicy("acctbkt", doc(statements...))
					expect(accountOf(ownAcct, "u1"), "acctbkt", true, doc(statements...))
				}
				// A statement that names the user and does not allow the request
				// counts for nothing.
				f.setPolicy("acctbkt", doc(allow("acctbkt", account), stmt("Allow", `{"AWS": `+own+`}`, "s3:PutObject", "arn:aws:s3:::acctbkt/*", ""),
					stmt("Allow", `{"AWS": `+own+`}`, "s3:GetObject", "arn:aws:s3:::acctbkt/*", `{"StringEquals": {"aws:Referer": "x"}}`)))
				expect(accountOf(ownAcct, "u1"), "acctbkt", false, "beside another action and a condition that fails")
				f.setPolicy("acctbkt", doc(allow("acctbkt", own), stmt("Deny", `{"AWS": `+account+`}`, "s3:GetObject", "arn:aws:s3:::acctbkt/*", "")))
				expect(accountOf(ownAcct, "u1"), "acctbkt", false, "under a Deny of the account")
				expect(accountIdentity(ownAcct, "r1", meta.IdentityRoot), "acctbkt", false, "the root under a Deny of the account")
			})

			It("judges another account's requester as before", func() {
				f.setPolicy("acctbkt", doc(allow("acctbkt", arn(otherAcct, "root"))))
				expect(accountOf(otherAcct, "v1"), "acctbkt", false, "no identity policy")
				expect(withUserPolicy(accountOf(otherAcct, "v1"), allowGet), "acctbkt", true, "an identity Allow")
				expect(accountIdentity(otherAcct, "r2", meta.IdentityRoot), "acctbkt", true, "the other account's root")
			})

			It("lets no plain user of a tenant, nor an anonymous request, in through the tenant", func() {
				f.setAttr("t2", "tb", attrIAMPolicy, []byte(doc(allow("tb", arn("t2", "root")))))
				expect(carol(), "t2:tb", false, "a user of the tenant")
				expect(withUserPolicy(carol(), allowGet), "t2:tb", true, "one whose own policy allows")
				expect(userIdentity("t2", "dave"), "t2:tb", true, "the owner, by the ACL")
				f.setAttr("t2", "tb", attrIAMPolicy, []byte(doc(allow("tb", arn("t2", "root")), allow("tb", arn("t2", "user/carol")))))
				expect(carol(), "t2:tb", true, "a user of the tenant the policy names")

				f.setPolicy("polbkt", doc(allow("polbkt", arn("", "root"))))
				expect(bob(), "polbkt", false, "a user of the empty tenant")
				expect(op.Anonymous(), "polbkt", false, "an anonymous request")
				f.setPolicy("polbkt", doc(allow("polbkt", arn("", "root"), `"*"`)))
				expect(op.Anonymous(), "polbkt", true, "an anonymous request, beside everyone")
				f.setPolicy("polbkt", doc(stmt("Deny", `{"AWS": `+arn("", "root")+`}`, "s3:GetObject", "arn:aws:s3:::polbkt/*", ""), allowBob))
				expect(bob(), "polbkt", false, "a user of the empty tenant it denies")
			})

			It("goes on to the ACL for a plain user", func() {
				dave := userOwner("t2", "dave")
				grant := userGrant("t2$carol", acl.PermRead)
				f.tenantObject("t2", "tb", "o", aclAttr(withGrant(ownerACL(dave), grant)), nil)
				f.setAttr("t2", "tb", attrIAMPolicy, []byte(doc(allow("tb", arn("t2", "root")))))
				expect(carol(), "t2:tb", true, "the grantee")
				expect(userIdentity("t2", "erin"), "t2:tb", false, "another user of the tenant")
			})
		})
	}
})
