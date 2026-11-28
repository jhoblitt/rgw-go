package acl_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// storedGrant is an ACLGrant to a canonical user as ACLGrant::encode lays it
// out, with id as its stored id string.
func storedGrant(id string) []byte {
	e := denc.NewEncoder()
	f := e.BeginStruct(5, 3)
	acl.GranteeCanonUser.Encode(e, denc.Squid)
	e.String(id)
	e.String("")
	e.String("")
	acl.PermFullControl.Encode(e, denc.Squid)
	e.String("name")
	e.U32(acl.GroupNone)
	e.String("")
	e.EndStruct(f)
	return e.Bytes()
}

// storedOwner is an ACLOwner as ACLOwner::encode lays it out, with id as its
// stored id string.
func storedOwner(id string) []byte {
	e := denc.NewEncoder()
	f := e.BeginStruct(3, 2)
	e.String(id)
	e.String("name")
	e.EndStruct(f)
	return e.Bytes()
}

// The findings of the 2026-11-21 fuzz sweep in this package. Each spec
// states what its fix must make true (fuzztest.Unfixed).
var _ = Describe("fuzz findings", func() {
	// rgw_user::from_str reads a string starting with "$$" as no tenant, no
	// namespace and the rest as the id, and to_str writes such a user as the
	// id alone
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_user_types.h#L77-L89 and
	// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_user_types.h#L107-L125 at v19.2.7
	// and v20.2.4), so the two are not inverses when that id holds a "$".
	// ACLGrant and ACLOwner keep the rgw_owner parse_owner gave them
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.h#L136 and
	// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.h#L371 at v19.2.7 and v20.2.4).
	// Grant.ID and Owner.ID keep its to_string form instead, which Encode and
	// every reader of the id parse again.
	Describe("a stored id that starts with two dollar signs", func() {
		It("is written back as radosgw writes it", func() {
			fuzztest.Unfixed("Grant.Encode parses the to_string form of a grantee id again")
			d := denc.NewDecoder(storedGrant("$$t$$u"))
			g := acl.DecodeGrant(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			e := denc.NewEncoder()
			g.Encode(e, denc.Squid)
			// ceph-dencoder v19.2.7 and v20.2.4 write the id back as "t$$u":
			// the user without a tenant whose id is "t$$u".
			Expect(e.Bytes()).To(Equal(storedGrant("t$$u")))
		})

		It("names the user radosgw names", func() {
			fuzztest.Unfixed("Owner.ID, read through ParseOwner, names another user than ACLOwner::decode holds")
			d := denc.NewDecoder(storedOwner("$$a$b"))
			o := acl.DecodeOwner(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			// ACLOwner::decode holds the user without a tenant whose id is
			// "a$b"; authz reads Owner.ID with ParseOwner (identity.IsOwnerOf).
			Expect(meta.ParseOwner(o.ID)).To(Equal(meta.UserOwner(meta.UserID{ID: "a$b"})))
		})
	})
})
