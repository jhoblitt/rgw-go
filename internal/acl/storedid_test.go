package acl_test

import (
	"encoding/json"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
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

// A stored id and its string form may name different users: rgw_user::from_str
// ends a tenant at the first "$" and a namespace at the second, and to_str leaves
// both out where they are empty
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_user_types.h#L77-L89 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_user_types.h#L107-L125 at v19.2.7
// and v20.2.4). ACLGrant and ACLOwner parse the id once, on decode, and write its
// string form once
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.h#L136 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.h#L371 at v19.2.7 and v20.2.4).
var _ = Describe("a stored id whose string form is another's", func() {
	// written is the id ceph-dencoder writes for stored, at v19.2.7 and at
	// v20.2.4, and again the one it writes for its own output; recorded on
	// 2026-12-30.
	DescribeTable("is read once, and written as radosgw writes it",
		func(stored string, holds meta.Owner, written, again string) {
			for _, rel := range releases {
				d := denc.NewDecoder(storedGrant(stored))
				g := acl.DecodeGrant(d)
				Expect(d.Err()).NotTo(HaveOccurred())
				Expect(g.ID).To(Equal(holds))
				Expect(encodeAt(g, rel)).To(Equal(storedGrant(written)))

				d = denc.NewDecoder(storedOwner(stored))
				o := acl.DecodeOwner(d)
				Expect(d.Err()).NotTo(HaveOccurred())
				Expect(o.ID).To(Equal(holds))
				Expect(encodeAt(o, rel)).To(Equal(storedOwner(written)))

				Expect(encodeAt(decodeWhole(storedGrant(written), acl.DecodeGrant), rel)).To(Equal(storedGrant(again)))
				Expect(encodeAt(decodeWhole(storedOwner(written), acl.DecodeOwner), rel)).To(Equal(storedOwner(again)))
			}
		},
		Entry("two delimiters, then one in the id", "$$a$b", meta.UserOwner(meta.UserID{ID: "a$b"}), "a$b", "a$b"),
		Entry("two delimiters, then two in the id", "$$t$$u", meta.UserOwner(meta.UserID{ID: "t$$u"}), "t$$u", "t$u"),
		Entry("a tenant, then one in the id", "t$$$u", meta.UserOwner(meta.UserID{Tenant: "t", ID: "$u"}), "t$$u", "t$u"),
		Entry("a tenant, then one inside the id", "t$$a$b", meta.UserOwner(meta.UserID{Tenant: "t", ID: "a$b"}), "t$a$b", "t$a$b"),
		Entry("a user whose id is an account's", "$RGW12345678901234567", meta.UserOwner(meta.UserID{ID: "RGW12345678901234567"}),
			"RGW12345678901234567", "RGW12345678901234567"),
		Entry("a tenant's user, whose form is its own", "t$u", meta.UserOwner(meta.UserID{Tenant: "t", ID: "u"}), "t$u", "t$u"),
	)

	It("is the string form in the dumps and the S3 XML", func() {
		o := decodeWhole(storedOwner("$$a$b"), acl.DecodeOwner)
		Expect(json.Marshal(o)).To(MatchJSON(`{"id": "a$b", "display_name": "name"}`))
		p := acl.Policy{Owner: o}
		p.ACL.AddGrant(decodeWhole(storedGrant("$$t$$u"), acl.DecodeGrant))
		Expect(p.ACL.UserMap).To(Equal(map[string]int32{"t$$u": 15}))
		Expect(string(p.MarshalS3XML())).To(And(ContainSubstring("<Owner><ID>a$b</ID>"), ContainSubstring("<ID>t$$u</ID>")))
	})
})
