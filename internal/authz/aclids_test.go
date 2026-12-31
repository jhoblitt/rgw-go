package authz_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// An ACL's owner and grantees are whom radosgw's one parse of the stored id names,
// and not whom a parse of that user's string form does.
var _ = Describe("an ACL that stores an id whose string form is another's", func() {
	const named = "keeper"
	// stored decodes an ACL with owner as its stored owner id, that grants grantee.
	stored := func(owner, grantee string) acl.Policy {
		GinkgoHelper()
		e := denc.NewEncoder()
		f := e.BeginStruct(3, 2)
		e.String(owner)
		e.String("")
		e.EndStruct(f)
		d := denc.NewDecoder(e.Bytes())
		p := acl.Policy{Owner: acl.DecodeOwner(d)}
		Expect(d.Err()).NotTo(HaveOccurred())
		p.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: meta.ParseOwner(grantee), Permission: acl.PermRead})
		return p
	}
	as := func(u meta.UserID) op.Identity {
		i := userIdentity(u.Tenant, u.ID)
		i.User.UserID, i.Owner = u, meta.UserOwner(u)
		return i
	}

	DescribeTable("gives the user the decode names its rights, and another only a grant to their one string form",
		func(id string, holder, other meta.UserID) {
			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				f := newLoadedFixture(rel)
				for who, granted := range map[meta.UserID]bool{holder: true, other: false} {
					requester := as(who)
					view := authz.ViewOf(&requester)
					Expect(view.IsOwnerOf(stored(id, named).Owner.ID)).To(Equal(granted), "%+v, the owner", who)
					Expect(stored(id, named).Verify(view, acl.PermFullControl, acl.PermReadACP, "", false)).To(Equal(granted), "%+v, the owner's READ_ACP", who)
					// The user map's keys are string forms, which two users may share.
					granted = granted || who.String() == holder.String()
					Expect(stored(named, id).Verify(view, acl.PermFullControl, acl.PermRead, "", false)).To(Equal(granted), "%+v, the grantee's READ", who)

					// Stored whole and read back, those keys still name the grantee.
					keeper := userOwner("", named)
					f.bucket("ids", keeper, aclAttr(ownerACL(keeper)))
					f.object("ids", "o", aclAttr(stored(named, id)), nil)
					err := f.getObject(requester, ":ids", "o")
					if granted {
						Expect(err).NotTo(HaveOccurred(), "%+v", who)
					} else {
						Expect(err).To(MatchError(op.ErrAccessDenied), "%+v", who)
					}
				}
			}
		},
		Entry("two delimiters, then one in the id", "$$a$b", meta.UserID{ID: "a$b"}, meta.UserID{Tenant: "a", ID: "b"}),
		Entry("two delimiters, then two in the id", "$$t$$u", meta.UserID{ID: "t$$u"}, meta.UserID{Tenant: "t", ID: "u"}),
		Entry("a tenant, then one in the id", "t$$$u", meta.UserID{Tenant: "t", ID: "$u"}, meta.UserID{Tenant: "t", ID: "u"}),
	)
})
