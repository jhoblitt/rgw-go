package driver_test

import (
	"context"
	"encoding/binary"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// The writes of rgw-go's rename of b to c, counted, after which it stops.
const (
	oldMarked       = 3 // b's instance is bob's and carries the record
	newCopied       = 5 // c's instance is there, a copy of it
	oldInstanceGone = 7
	oldNameGone     = 8
)

// stoppedRename is alice's bucket b of 3 objects and bob's rename of it to c,
// stopped after n writes.
func stoppedRename(ctx context.Context, rel denc.Release, n int) (*removalFixture, *op.BucketRecord) {
	GinkgoHelper()
	f := newRemovalFixture(ctx, rel)
	rec := f.create(ctx, 0)
	f.fill(ctx, 3)
	Expect(f.stopped(n, func() { Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed()) })).To(BeTrue())
	return f, rec
}

// radosgwGives is radosgw's link of the bucket's name to owner, without a new
// one: it heeds no record of rgw-go's, and keeps it as it keeps every attr.
func (f *removalFixture) radosgwGives(ctx context.Context, name string, owner meta.Owner) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	pool, oid := driver.OwnerBucketsObj(f.s, rec.Info.Owner)
	if o := f.c.Object(pool.Name, pool.NS, oid); o != nil {
		delete(o.Omap, name)
	}
	f.via(ctx, name, func(rec *op.BucketRecord) {
		rec.Info.Owner, rec.Attrs[meta.AttrACL] = owner, attrsWithACL(owner)[meta.AttrACL]
	})
	Expect(f.other.LinkBucketForTest(ctx, owner, rec.Info.Bucket)).To(Succeed())
	ep, _, v, err := driver.ReadEntryPoint(f.other, ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	ep.Owner, ep.Linked = owner, true
	_, err = driver.WriteEntryPoint(f.other, ctx, ep, false, v, meta.ObjVersion{})
	Expect(err).NotTo(HaveOccurred())
}

// list is uid's GET of c, up to its permission check.
func (f *removalFixture) list(ctx context.Context, uid string) error {
	u := meta.NewUserInfo()
	u.UserID = meta.UserID{ID: uid}
	env := *f.other.Env()
	env.Authz = authz.New(authz.DefaultConfig(env.Zone.Release()))
	o, r := &op.ListObjects{MaxKeys: "10"}, &op.Request{
		Env: &env, Bucket: "c", Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll},
	}
	if err := o.Init(ctx, r); err != nil {
		return err
	}
	return o.VerifyPermission(ctx, r)
}

// linkBy is bob's link that finishes the rename, by the old name or the new.
func (f *removalFixture) linkBy(ctx context.Context, name string) error {
	if name == "b" {
		return f.link(ctx, "bob", "b", "c")
	}
	return f.link(ctx, "bob", "c", "")
}

// carolsGrant is bob's ACL that lets carol read, which bob set or a chown left.
func carolsGrant() []byte {
	pol := acl.DefaultPolicy(bobOwner, "Bob")
	pol.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: carolOwner.String(), Name: "Carol", Permission: acl.PermRead})
	return encode(pol)
}

func setACL(raw []byte) func(rec *op.BucketRecord) {
	return func(rec *op.BucketRecord) { rec.Attrs[meta.AttrACL] = raw }
}

var _ = Describe("a link that finishes a rename once radosgw gave a name of the bucket to another user", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			for _, given := range []struct {
				what     string
				stop     int
				names    string
				finishes string
			}{
				{"the old name, before the new one had an instance", oldMarked, "b", "b"},
				{"both names", newCopied, "bc", "bc"},
				{"the new name, the old instance gone", oldInstanceGone, "c", "bc"},
				{"the new name, the old one gone", oldNameGone, "c", "bc"},
			} {
				for _, by := range given.finishes {
					It("leaves the bucket to its user alone: "+given.what+", finished by "+string(by), func(ctx SpecContext) {
						f, rec := stoppedRename(ctx, rel, given.stop)
						for _, name := range given.names {
							f.radosgwGives(ctx, string(name), carolOwner)
						}
						Expect(f.linkBy(ctx, string(by))).To(Succeed())
						Expect(f.list(ctx, "carol")).To(MatchError(op.ErrAccessDenied))
						Expect(f.list(ctx, "bob")).To(Succeed())
						hasACL(bobsDefaultACL)(f.finished(ctx, rec, 3))
					})
				}
			}

			It("takes neither the owner nor the ACL radosgw gives the old name while the rename runs, and keeps a client's write there", func(ctx SpecContext) {
				give := func(f *removalFixture) { f.radosgwGives(ctx, "b", carolOwner); f.via(ctx, "b", withPolicy) }
				for _, late := range []bool{false, true} {
					f := newRemovalFixture(ctx, rel)
					rec := f.create(ctx, 0)
					f.fill(ctx, 3)
					f.before(newInstance(rec), func() {
						if !late {
							give(f)
							return
						}
						f.before(rec.Info.Bucket.InstanceOID(), func() { give(f) })
					})
					err := f.link(ctx, "bob", "b", "c")
					if late {
						Expect(err).To(MatchError(op.ErrConcurrentModification), "the old entry point changed as it was to go")
						err = f.link(ctx, "bob", "b", "c")
					}
					Expect(err).NotTo(HaveOccurred())
					Expect(f.list(ctx, "carol")).To(MatchError(op.ErrAccessDenied))
					got := f.finished(ctx, rec, 3)
					hasACL(bobsDefaultACL)(got)
					Expect(got.Attrs).To(HaveKey(op.AttrIAMPolicy))
				}
			})

			for what, raw := range map[string][]byte{"names another user": aclNamed(carolOwner, "Carol"), "does not decode": {1, 2, 3}} {
				It("replaces an ACL of the new name's instance, its user's already, that "+what, func(ctx SpecContext) {
					f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
					f.via(ctx, "c", setACL(raw))
					Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
					hasACL(bobsDefaultACL)(f.finished(ctx, rec, 3))
				})
			}

			It("replaces an ACL cut short after the user it names", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten}).stage(ctx, rel)
				// The policy's length is made to fit, so its owner still decodes.
				cut := aclNamed(bobOwner, "Bob")
				cut = cut[:len(cut)-1]
				binary.LittleEndian.PutUint32(cut[2:], uint32(len(cut)-6))
				pol := acl.DecodePolicy(denc.NewDecoder(cut))
				Expect(pol.Owner.ID).To(Equal("bob"))
				f.via(ctx, "c", setACL(cut))
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
				hasACL(bobsDefaultACL)(f.finished(ctx, rec, 3))
			})

			It("drops, by a second link of the bucket to its user, the grants an earlier owner left", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, rel, oldNameGone)
				f.via(ctx, "c", setACL(carolsGrant()))
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				hasACL(bobsDefaultACL)(f.finished(ctx, rec, 3))
				Expect(f.list(ctx, "carol")).To(MatchError(op.ErrAccessDenied))
			})

			It("keeps an ACL that names its user, whomever else it grants", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, rel, oldNameGone)
				f.via(ctx, "c", setACL(carolsGrant()))
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				hasACL(carolsGrant())(f.finished(ctx, rec, 3))
				Expect(f.list(ctx, "carol")).To(Succeed())
			})
		})
	}
})
