//go:build integration

package driver_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The writes of rgw-go's rename of b to c, counted, after which it stops.
const (
	oldMarked       = 6 // b's instance is bob's and carries the record
	newCopied       = 7 // c's instance is there, a copy of it
	newListed       = 8
	oldInstanceGone = 9
	oldNameGone     = 10
)

// stoppedRename is alice's bucket b of 3 objects and bob's rename of it to c,
// stopped after n writes.
func stoppedRename(ctx context.Context, n int) (*removalSite, *op.BucketRecord) {
	GinkgoHelper()
	f := newRemovalSite(ctx)
	rec := f.create(ctx, 0)
	f.fill(ctx, 3)
	Expect(f.stopped(n, func() { Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed()) })).To(BeTrue())
	return f, rec
}

// radosgwGives is a real radosgw's link of the bucket's name to owner, without
// a new one.
func (f *removalSite) radosgwGives(ctx context.Context, name string, owner meta.Owner) {
	GinkgoHelper()
	f.radosgwLink(ctx, owner.User.ID, name, "")
}

// radosgwBeginsGiving is such a link by the radosgw startRadosgw started, held
// before the entry point's write from then on.
func (f *removalSite) radosgwBeginsGiving(ctx context.Context, name string, owner meta.Owner) {
	GinkgoHelper()
	f.gw.linkHeld(ctx, f.writeAt(object{rookMetaPool, rookRoot, name}, "create"), owner.User.ID, name, "")
}

// list is uid's GET of c, up to its permission check.
func (f *removalSite) list(ctx context.Context, uid string) error {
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
func (f *removalSite) linkBy(ctx context.Context, name string) error {
	if name == "b" {
		return f.link(ctx, "bob", "b", "c")
	}
	return f.link(ctx, "bob", "c", "")
}

// linkStopped is linkBy stopped after n writes, and whether it wanted more.
func (f *removalSite) linkStopped(ctx context.Context, name string, n int) bool {
	return f.stopped(n, func() {
		if err := f.linkBy(ctx, name); err != nil {
			GinkgoWriter.Println("the link that was to stop answered", err)
		}
	})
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

var _ = Describe("a link that finishes a rename once radosgw gave a name of the bucket to another user", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for _, given := range []struct {
				what     string
				stop     int
				names    string
				finishes string
			}{
				{"the old name, before the new one had an instance", oldMarked, "b", "b"},
				{"the new name", newCopied, "c", "bc"},
				{"the new name, in bob's list by then", newListed, "c", "bc"},
				{"both names", newCopied, "bc", "bc"},
				{"the new name, the old instance gone", oldInstanceGone, "c", "bc"},
				{"the new name, the old one gone", oldNameGone, "c", "bc"},
			} {
				for _, by := range given.finishes {
					It("leaves the bucket to its user alone: "+given.what+", finished by "+string(by), func(ctx SpecContext) {
						f, rec := stoppedRename(ctx, given.stop)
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
				give := func(f *removalSite) { f.radosgwGives(ctx, "b", carolOwner); f.via(ctx, "b", withPolicy) }
				for _, late := range []bool{false, true} {
					f := newRemovalSite(ctx)
					rec := f.create(ctx, 0)
					f.fill(ctx, 3)
					f.startRadosgw(ctx)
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
					f.endRadosgw()
				}
			})

			It("takes the bucket from the lists of both users radosgw gave its names to", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, newCopied)
				f.radosgwGives(ctx, "b", carolOwner)
				f.radosgwGives(ctx, "c", aliceOwner)
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				hasACL(bobsDefaultACL)(f.finished(ctx, rec, 3))
			})

			for what, raw := range map[string][]byte{"names another user": aclNamed(carolOwner, "Carol"), "does not decode": {1, 2, 3}} {
				It("replaces an ACL of the new name's instance, its user's already, that "+what, func(ctx SpecContext) {
					f, rec := (&unfinished{stop: newNameWritten}).stage(ctx)
					f.via(ctx, "c", setACL(raw))
					Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
					hasACL(bobsDefaultACL)(f.finished(ctx, rec, 3))
				})
			}

			It("replaces an ACL cut short after the user it names", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten}).stage(ctx)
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
				f, rec := stoppedRename(ctx, oldNameGone)
				f.via(ctx, "c", setACL(carolsGrant()))
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				hasACL(bobsDefaultACL)(f.finished(ctx, rec, 3))
				Expect(f.list(ctx, "carol")).To(MatchError(op.ErrAccessDenied))
			})

			It("keeps an ACL that names its user, whomever else it grants", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, oldNameGone)
				f.via(ctx, "c", setACL(carolsGrant()))
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				hasACL(carolsGrant())(f.finished(ctx, rec, 3))
				Expect(f.list(ctx, "carol")).To(Succeed())
			})
		})
	}
})

// suspend suspends uid by the admin op.
func (f *removalSite) suspend(ctx context.Context, uid string) error {
	return f.setSuspended(ctx, f.other, uid, true)
}

func (f *removalSite) setSuspended(ctx context.Context, by *driver.Store, uid string, suspended bool) error {
	u := meta.NewUserInfo()
	u.UserID, u.DisplayName = meta.UserID{ID: uid}, uid
	seedUser(f.c, u, nil, meta.ObjVersion{Ver: 1, Tag: uid})
	m := op.NewModifyUser()
	m.UID, m.Suspended = u.UserID, new(suspended)
	return f.run(ctx, by.Env(), m)
}

// bucketGiven are the ways another gateway gives alice's b to bob.
var bucketGiven = map[string]func(ctx context.Context, f *removalSite) error{
	"linked": func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "") },
	"chowned": func(ctx context.Context, f *removalSite) error {
		return f.other.ChownBucket(ctx, f.record(ctx, f.other), bobOwner, "Bob")
	},
}

var _ = Describe("a user's suspension through a gateway whose cache is stale", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			flag := func(ctx context.Context, f *removalSite) bool {
				GinkgoHelper()
				b, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				return b.Info.Flags&meta.BucketSuspended != 0
			}
			for how, give := range bucketGiven {
				for _, suspended := range []bool{true, false} {
					It(fmt.Sprintf("reaches a bucket just %s to the user, suspended=%v", how, suspended), func(ctx SpecContext) {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						f.missed(ctx, func() {
							Expect(give(ctx, f)).To(Succeed())
							if !suspended {
								f.via(ctx, "b", func(rec *op.BucketRecord) { rec.Info.Flags |= meta.BucketSuspended })
							}
						})
						Expect(f.setSuspended(ctx, f.s, "bob", suspended)).To(Succeed())
						Expect(flag(ctx, f)).To(Equal(suspended))
					})
				}
			}

			It("fails when the bucket cannot be read past the cache", func(ctx SpecContext) {
				for _, oid := range []string{"b", "the instance"} {
					f := newRemovalSite(ctx)
					rec := f.create(ctx, 0)
					f.missed(ctx, func() { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) })
					if oid != "b" {
						oid = rec.Info.Bucket.InstanceOID()
					}
					f.c.FailNextRead(rookMetaPool, rookRoot, oid, syscall.EIO)
					Expect(f.setSuspended(ctx, f.s, "bob", true)).NotTo(Succeed(), oid)
					Expect(flag(ctx, f)).To(BeFalse())
				}
			})

			It("leaves a bucket that has gone from one other user to another", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				rec := f.create(ctx, 0)
				Expect(f.other.LinkBucketForTest(ctx, carolOwner, rec.Info.Bucket)).To(Succeed())
				f.missed(ctx, func() { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) })
				Expect(f.setSuspended(ctx, f.s, "carol", true)).To(Succeed())
				Expect(flag(ctx, f)).To(BeFalse())
			})

			It("reads a bucket the cache names the user for no second time", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				rec := f.create(ctx, 0)
				Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
				Eventually(func() string { return f.record(ctx, f.s).Info.Owner.String() }).WithTimeout(soon).Should(Equal("bob"))
				reads := 0
				for _, oid := range []string{"b", rec.Info.Bucket.InstanceOID()} {
					f.c.BeforeRead(rookMetaPool, rookRoot, oid, func() { reads++ })
				}
				Expect(f.setSuspended(ctx, f.s, "bob", true)).To(Succeed())
				Expect(reads).To(BeZero())
				Expect(flag(ctx, f)).To(BeTrue())
			})
		})
	}
})

// carolHadC are the ways carol came to have the new name in her list.
var carolHadC = map[string]func(ctx context.Context) (*removalSite, *op.BucketRecord){
	"radosgw's rename for her stopped before the old name went": func(ctx context.Context) (*removalSite, *op.BucketRecord) {
		return (&unfinished{stop: newNameWritten, to: carolOwner}).stage(ctx)
	},
	"radosgw's rename for her stopped before the new entry point": func(ctx context.Context) (*removalSite, *op.BucketRecord) {
		return (&unfinished{stop: newNameWritten - 1, to: carolOwner}).stage(ctx)
	},
	"radosgw gave it to her while bob's rename was stopped": func(ctx context.Context) (*removalSite, *op.BucketRecord) {
		f, rec := stoppedRename(ctx, newCopied)
		f.radosgwGives(ctx, "c", carolOwner)
		return f, rec
	},
	"the same, and it was resharded": func(ctx context.Context) (*removalSite, *op.BucketRecord) {
		f, rec := stoppedRename(ctx, newCopied)
		f.radosgwGives(ctx, "c", carolOwner)
		f.reshard(ctx, renamedTo)
		return f, rec
	},
	"the same, and only its ACL names her": func(ctx context.Context) (*removalSite, *op.BucketRecord) {
		f, rec := stoppedRename(ctx, newCopied)
		f.radosgwGives(ctx, "c", carolOwner)
		f.giveName(ctx, bobOwner)
		f.via(ctx, "c", func(rec *op.BucketRecord) { rec.Info.Owner = bobOwner })
		f.via(ctx, "b", setACL(aclNamed(carolOwner, "carol")))
		return f, rec
	},
	"the same, and only its entry point names her": func(ctx context.Context) (*removalSite, *op.BucketRecord) {
		f, rec := stoppedRename(ctx, newCopied)
		Expect(f.other.LinkBucketForTest(ctx, carolOwner, meta.BucketID{Name: "c", ID: rec.Info.Bucket.ID, Marker: rec.Info.Bucket.Marker})).To(Succeed())
		f.giveName(ctx, carolOwner)
		return f, rec
	},
}

var _ = Describe("a link that finishes a rename onto a name another user has listed", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for what, stage := range carolHadC {
				It("takes it off that list, so that suspending that user leaves the bucket alone: "+what, func(ctx SpecContext) {
					f, rec := stage(ctx)
					Expect(f.listing("c")).To(ContainElement("carol"))
					Expect(f.linkBy(ctx, "b")).To(Succeed())
					f.finished(ctx, rec, 3)
					Expect(f.suspend(ctx, "carol")).To(Succeed())
					Expect(f.finished(ctx, rec, 3).Info.Flags & meta.BucketSuspended).To(BeZero())
				})

				It("does so after a stop at any write, and until its instance is the link's user's leaves the list alone: "+what, func(ctx SpecContext) {
					for n := 0; ; n++ {
						f, rec := stage(ctx)
						wanted := f.linkStopped(ctx, "b", n)
						if c, err := f.other.GetBucketInstance(ctx, meta.BucketID{Name: "c", ID: rec.Info.Bucket.ID}); err == nil && c.Info.Owner.String() == "carol" {
							Expect(f.listing("c")).To(ContainElement("carol"), "stopped after %d, the instance still hers", n)
						}
						if !wanted {
							Expect(n).To(BeNumerically(">", 5))
							break
						}
						if err := f.linkBy(ctx, "b"); err != nil {
							Expect(f.linkBy(ctx, "c")).To(Succeed(), "stopped after %d, and by b %v", n, err)
						}
						f.finished(ctx, rec, 3)
					}
				})
			}

			It("leaves the list alone when it is refused, or loses its first write of the bucket", func(ctx SpecContext) {
				f, rec := carolHadC["radosgw's rename for her stopped before the old name went"](ctx)
				f.before(rec.Info.Bucket.InstanceOID(), func() { f.via(ctx, "b", versioned) })
				Expect(f.linkBy(ctx, "b")).To(MatchError(op.ErrConcurrentModification))
				Expect(f.listing("c")).To(Equal([]string{"bob", "carol"}), "the entry point names him by then")
				Expect(f.refusedBy(ctx, "b")).To(ContainSubstring("(versioning)"))
				Expect(f.listing("c")).To(Equal([]string{"bob", "carol"}))
				f.via(ctx, "c", versioned)
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				f.finished(ctx, rec, 3)
			})

			for links, names := range map[int]string{3: "names", 4: "notes as a former owner"} {
				It("takes the old name off the list of a user only its entry point "+names+", after a stop at any write", func(ctx SpecContext) {
					for n := 0; ; n++ {
						f := newRemovalSite(ctx)
						rec := f.create(ctx, 0)
						f.fill(ctx, 3)
						Expect(f.stopped(links, func() { Expect(f.link(ctx, "carol", "b", "")).NotTo(Succeed()) })).To(BeTrue(), "after her list, the instance and perhaps the entry point")
						Expect(f.lists()).To(Equal([]string{"alice", "carol"}))
						wanted := f.linkStopped(ctx, "b", n)
						if !wanted {
							f.finished(ctx, rec, 3)
							Expect(n).To(BeNumerically(">", 9))
							break
						}
						if err := f.linkBy(ctx, "b"); err != nil {
							Expect(f.linkBy(ctx, "c")).To(Succeed(), "stopped after %d, and by b %v", n, err)
						}
						f.finished(ctx, rec, 3)
					}
				})
			}

			It("takes the old name off the list of a user only its instance names, given it before the link or while it runs", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, newCopied)
				f.startRadosgw(ctx)
				f.radosgwBeginsGiving(ctx, "b", carolOwner)
				f.radosgwGives(ctx, "c", aliceOwner)
				Expect(f.linkBy(ctx, "c")).To(Succeed())
				f.finished(ctx, rec, 3)
				f.endRadosgw()

				f = newRemovalSite(ctx)
				rec = f.create(ctx, 0)
				f.fill(ctx, 3)
				f.startRadosgw(ctx)
				f.before(rec.Info.Bucket.InstanceOID(), func() {
					f.before(rec.Info.Bucket.InstanceOID(), func() { f.radosgwBeginsGiving(ctx, "b", carolOwner) })
				})
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				f.finished(ctx, rec, 3)
			})

			It("reads the old name's entry point past a cache that names its owner of before", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, newCopied)
				f.missed(ctx, func() {
					f.radosgwGives(ctx, "b", carolOwner)
					f.radosgwGives(ctx, "c", carolOwner)
				})
				l := op.NewLinkBucket()
				l.UID, l.Bucket = meta.UserID{ID: "bob"}, "c"
				Expect(f.run(ctx, f.s.Env(), l)).To(Succeed())
				f.finished(ctx, rec, 3)
			})

			It("removes the old name's entry point though the cache holds a miss of it", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				_, err := f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				f.loseNotifies()
				rec, err := f.other.CreateBucket(ctx, op.CreateBucketParams{
					Name: "b", Owner: aliceOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: attrsWithACL(aliceOwner), Exclusive: true,
				})
				Expect(err).NotTo(HaveOccurred())
				Expect(f.linkStopped(ctx, "b", newListed)).To(BeTrue())
				_, err = f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket), "the cache still holds the miss")
				l := op.NewLinkBucket()
				l.UID, l.Bucket = meta.UserID{ID: "bob"}, "c"
				Expect(f.run(ctx, f.s.Env(), l)).To(Succeed())
				f.finished(ctx, rec, 0)
			})

			It("finds the user who had the new name in the record of the old name's instance, once the other places are another's", func(ctx SpecContext) {
				f, rec := carolHadC["the same, and only its entry point names her"](ctx)
				f.reshard(ctx, meta.BucketID{Name: "b"}) // b's is the content then, and is marked
				Expect(f.linkStopped(ctx, "b", 5)).To(BeTrue(), "after the note, the new entry point between two writes of the list, and the old instance")
				for name, held := range map[string][]string{"b": {"carol"}, "c": nil} {
					got, err := f.other.GetBucketUncached(ctx, "", name)
					Expect(err).NotTo(HaveOccurred())
					i, _ := op.DecodeRenameIntent(got.Attrs)
					Expect(i.Held).To(Equal(held), name)
				}
				f.radosgwGives(ctx, "c", aliceOwner)
				Expect(f.listing("c")).To(ContainElement("carol"))
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				f.finished(ctx, rec, 3)
			})

			It("leaves the entry of a bucket moved to another tenant of the owner the old entry point names", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.create(ctx, 0)
				f.fill(ctx, 3)
				Expect(f.stopped(3, func() { Expect(f.link(ctx, "carol", "b", "")).NotTo(Succeed()) })).To(BeTrue(), "after the note, the list and the instance")
				u := meta.NewUserInfo()
				u.UserID, u.DisplayName = *aliceOwner.User, "alice"
				seedUser(f.c, u, nil, meta.ObjVersion{Ver: 1, Tag: "alice"})
				Expect(f.link(ctx, "alice", "b", "t/b")).To(Succeed())
				f.whole(ctx, meta.BucketID{Tenant: "t", Name: "b"}, aliceOwner, 3)
				Expect(f.lists()).To(Equal([]string{"alice"}))
			})

			It("cannot tell of a user only the list names, whose suspension leaves the bucket alone, and whom an unlink clears", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, newCopied)
				Expect(f.other.LinkBucketForTest(ctx, carolOwner, meta.BucketID{Name: "c", ID: rec.Info.Bucket.ID, Marker: rec.Info.Bucket.Marker})).To(Succeed())
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				Expect(f.listing("c")).To(Equal([]string{"bob", "carol"}))
				Expect(f.suspend(ctx, "carol")).To(Succeed())
				c, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				Expect(c.Info.Flags & meta.BucketSuspended).To(BeZero())
				u := op.NewUnlinkBucket()
				u.UID, u.Bucket = meta.UserID{ID: "carol"}, "c"
				Expect(f.run(ctx, f.other.Env(), u)).To(MatchError(op.ErrInvalidArgument))
				f.finished(ctx, rec, 3)
			})

			It("clears, by the rename run again, the entry of a name that loads nothing", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten - 1, to: carolOwner}).stage(ctx)
				Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
				Expect(f.listing("c")).To(Equal([]string{"carol"}))
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				f.finished(ctx, rec, 3)
				Expect(f.link(ctx, "bob", "c", "b")).To(Succeed())
				f.whole(ctx, meta.BucketID{Name: "b"}, bobOwner, 3)
				Expect(f.lists()).To(Equal([]string{"bob"}))
				Expect(f.listing("c")).To(BeEmpty())
			})

			It("suspends with its user a bucket whose instance or entry point alone names the user, as radosgw does", func(ctx SpecContext) {
				for what, change := range map[string]func(f *removalSite){
					"the entry point": func(f *removalSite) {
						f.via(ctx, "c", func(rec *op.BucketRecord) { rec.Info.Owner = carolOwner })
					},
					"the instance": func(f *removalSite) { f.giveName(ctx, carolOwner) },
				} {
					f, _ := stoppedRename(ctx, oldNameGone)
					change(f)
					Expect(f.suspend(ctx, "bob")).To(Succeed())
					c, err := f.other.GetBucketUncached(ctx, "", "c")
					Expect(err).NotTo(HaveOccurred())
					Expect(c.Info.Flags&meta.BucketSuspended).NotTo(BeZero(), what)
				}
			})
		})
	}
})

// loading are the names that load the bucket with its index there.
func (f *removalSite) loading(ctx context.Context) (names []string) {
	GinkgoHelper()
	for _, name := range []string{"b", "c"} {
		rec, err := f.other.GetBucketUncached(ctx, "", name)
		if err == nil && f.c.Object(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, 0)) != nil {
			names = append(names, name)
		}
	}
	return names
}

// renaming reports whether the rename is not over: an instance carries its record
// or both are there.
func (f *removalSite) renaming(rec *op.BucketRecord) bool {
	b, c := f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()), f.c.Object(rookMetaPool, rookRoot, newInstance(rec))
	return c != nil && (b != nil || c.Xattrs[op.RenameIntentAttr] != nil)
}

// oldGeneration is the index generation of b's instance, and whether b has one.
func (f *removalSite) oldGeneration(ctx context.Context, rec *op.BucketRecord) (uint64, bool) {
	GinkgoHelper()
	if f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()) == nil {
		return 0, false
	}
	b, err := f.other.GetBucketInstance(ctx, rec.Info.Bucket)
	Expect(err).NotTo(HaveOccurred())
	return b.Info.Layout.Current.Gen, true
}

// refusedBy is bob's link by the name answering ConcurrentModification with
// nothing written, and what the administrator is told.
func (f *removalSite) refusedBy(ctx context.Context, name string) string {
	GinkgoHelper()
	return f.refuses(ctx, func() error { return f.linkBy(ctx, name) })
}

func (f *removalSite) refuses(ctx context.Context, link func() error) string {
	GinkgoHelper()
	logged := len(f.logs.String())
	var err error
	Expect(f.stopped(0, func() { err = link() })).To(BeFalse(), "it wrote something: %v", err)
	return f.told(ctx, err, logged)
}

// stuck is what stops a retry of rgw-go's rename, which stopped with an instance
// under each name, and the way out its refusal names.
type stuck struct {
	change func(ctx context.Context, f *removalSite)
	told   string
	out    func(ctx context.Context, f *removalSite)
	kept   func(rec *op.BucketRecord)
}

func both(change func(rec *op.BucketRecord)) func(ctx context.Context, f *removalSite) {
	return func(ctx context.Context, f *removalSite) {
		GinkgoHelper()
		f.via(ctx, "b", change)
		f.via(ctx, "c", change)
	}
}

var retryStuck = map[string]stuck{
	"a policy through the new name after a reshard": {
		change: func(ctx context.Context, f *removalSite) { f.reshard(ctx, renamedTo); f.via(ctx, "c", withPolicy) },
		told:   "b and c hold different settings (iam-policy): set them alike by both names, then link again",
		out:    both(withPolicy),
		kept:   atGeneration(1),
	},
	"an ACL and versioning through the old name": {
		change: func(ctx context.Context, f *removalSite) { f.via(ctx, "b", withACL); f.via(ctx, "b", versioned) },
		told:   "(acl, versioning)",
		out:    both(func(rec *op.BucketRecord) { withACL(rec); versioned(rec) }),
		kept:   hasACL(bobsACL),
	},
	"radosgw's link of the old name to another user": {
		change: func(ctx context.Context, f *removalSite) { f.radosgwGives(ctx, "b", carolOwner) },
		told:   "b was given to carol since the rename to c for bob began: link bucket b to bob with radosgw, without a new name, then link again",
		out:    func(ctx context.Context, f *removalSite) { f.radosgwGives(ctx, "b", bobOwner) },
		kept:   hasACL(bobsDefaultACL),
	},
	"a reshard begun through the old name": {
		change: func(ctx context.Context, f *removalSite) { f.via(ctx, "b", resharding) },
		told:   "a reshard is under way by the name b: let it end or cancel it, then link again",
		out: func(ctx context.Context, f *removalSite) {
			GinkgoHelper()
			f.via(ctx, "b", reshardOver)
			f.reshard(ctx, meta.BucketID{Name: "b"})
		},
		kept: atGeneration(1),
	},
	"a reshard through the new name, one begun through the old": {
		change: func(ctx context.Context, f *removalSite) {
			f.reshard(ctx, renamedTo)
			f.via(ctx, "b", resharding)
		},
		told: "a reshard is under way by the name b",
		out:  func(ctx context.Context, f *removalSite) { f.via(ctx, "b", reshardOver) },
		kept: atGeneration(1),
	},
	"a reshard through the old name, one begun through the new": {
		change: func(ctx context.Context, f *removalSite) {
			f.reshard(ctx, meta.BucketID{Name: "b"})
			f.via(ctx, "c", resharding)
		},
		told: "a reshard is under way by the name c",
		out:  func(ctx context.Context, f *removalSite) { f.via(ctx, "c", reshardOver) },
		kept: atGeneration(1),
	},
	"a reshard through the new name whose index lost a shard": {
		change: refusable["a reshard through the new name whose index lost a shard"].change,
		told:   "it cannot be told which index is the bucket's",
	},
	"a reshard through the old name whose index lost a shard": {
		change: func(ctx context.Context, f *removalSite) {
			GinkgoHelper()
			f.reshard(ctx, meta.BucketID{Name: "b"})
			rec, err := f.other.GetBucketUncached(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
			f.c.Remove(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, 1))
		},
		told: "it cannot be told which index is the bucket's",
	},
	"a removal's claim on the new instance": {
		change: func(ctx context.Context, f *removalSite) {
			f.claimBy(ctx, "c", time.Now())
			f.via(ctx, "c", func(*op.BucketRecord) {})
		},
		told: "the bucket is being removed by the name c: link again once that has ended",
		out: func(ctx context.Context, f *removalSite) {
			f.claimBy(ctx, "c", time.Now().Add(-2*op.RemovalClaimLife))
		},
		kept: atGeneration(0),
	},
	"a removal's claim on the old instance": {
		change: func(ctx context.Context, f *removalSite) {
			f.claimBy(ctx, "b", time.Now())
			f.via(ctx, "b", func(*op.BucketRecord) {})
		},
		told: "the bucket is being removed by the name b: link again once that has ended",
		out: func(ctx context.Context, f *removalSite) {
			f.claimBy(ctx, "b", time.Now().Add(-2*op.RemovalClaimLife))
		},
		kept: atGeneration(0),
	},
	"an old instance without a version": {
		change: func(ctx context.Context, f *removalSite) {
			GinkgoHelper()
			b, err := f.other.GetBucketUncached(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
			f.unversion(b.Info.Bucket)
		},
		told: "the bucket instance of b has no version",
		out:  func(ctx context.Context, f *removalSite) { f.via(ctx, "b", func(*op.BucketRecord) {}) },
		kept: atGeneration(0),
	},
}

var _ = Describe("a retry of rgw-go's own rename", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			resharded := func(ctx context.Context, f *removalSite, rec *op.BucketRecord, gen uint64, by string) {
				GinkgoHelper()
				got := f.finished(ctx, rec, 3)
				Expect(got.Info.Layout.Current.Gen).To(Equal(gen), by)
				hasACL(bobsDefaultACL)(got)
			}
			// Each stop of the rename that leaves it to finish, each name that loads
			// the bucket then and is resharded, and each of them the retry goes by.
			// links is how many links a retry stopped after each of its writes leaves
			// to run, by each name and once each is resharded again.
			type stagedRetry struct {
				stop   int
				at, by string
				links  int
			}
			staged := func() []stagedRetry {
				return []stagedRetry{
					{oldMarked, "b", "b", 0},
					{newCopied, "b", "b", 17},
					{newCopied, "b", "c", 17},
					{newCopied, "c", "b", 10},
					{newCopied, "c", "c", 10},
					{newListed, "b", "b", 17},
					{newListed, "b", "c", 17},
					{newListed, "c", "b", 10},
					{newListed, "c", "c", 10},
					{oldInstanceGone, "c", "c", 10},
					{oldNameGone, "c", "c", 9},
				}
			}
			stage := func(ctx context.Context, n int, at string) (*removalSite, *op.BucketRecord) {
				GinkgoHelper()
				f, rec := stoppedRename(ctx, n)
				f.reshard(ctx, meta.BucketID{Name: at})
				return f, rec
			}

			It("takes the index of a reshard made since it stopped, after any write, by either name, and by either name again", func(ctx SpecContext) {
				for n := oldMarked; n <= oldNameGone; n++ {
					probe, _ := stoppedRename(ctx, n)
					names, in := probe.loading(ctx), 0
					for _, s := range staged() {
						if s.stop != n {
							continue
						}
						in++
						Expect(names).To(And(ContainElement(s.at), ContainElement(s.by)), "stopped after write %d", n)
						f, rec := stage(ctx, n, s.at)
						Expect(f.linkBy(ctx, s.by)).To(Succeed(), "reshard by %s, retry by %s", s.at, s.by)
						resharded(ctx, f, rec, 1, "reshard by "+s.at+", retry by "+s.by)
					}
					Expect(in).To(Equal(len(names)*len(names)), "stops with one name, and with two")
				}
			})

			for _, s := range staged() {
				if s.links == 0 {
					continue
				}
				type part struct {
					which              string
					first, step, links int
				}
				parts := []part{{"any", 0, 1, s.links}}
				if s.links == 17 { // twice the links of the others: two specs
					parts = []part{{"an even number", 0, 2, 9}, {"an odd number", 1, 2, 8}}
				}
				for _, h := range parts {
					It(fmt.Sprintf("goes on when that retry, by %s, stops after %s of its writes and either name is resharded again: stopped after write %d, resharded by %s", s.by, h.which, s.stop, s.at), func(ctx SpecContext) {
						links := 0
						for stop, more := h.first, true; more; stop += h.step {
							stopped := fmt.Sprintf("retry stopped after write %d", stop)
							for second, last := 0, 0; more; {
								f, rec := stage(ctx, s.stop, s.at)
								wanted := f.linkStopped(ctx, s.by, stop)
								if gen, there := f.oldGeneration(ctx, rec); there && s.at == "c" {
									Expect(gen).To(BeZero(), "%s: b was written with c's layout", stopped)
								}
								names := f.loading(ctx)
								if more = wanted && f.renaming(rec); !more {
									break
								}
								f.reshard(ctx, meta.BucketID{Name: names[second]})
								desc := fmt.Sprintf("%s, reshard by %s, retry by %s", stopped, names[second], names[last])
								Expect(f.linkBy(ctx, names[last])).To(Succeed(), desc)
								resharded(ctx, f, rec, 2, desc)
								links++
								if last++; last == len(names) {
									second, last = second+1, 0
								}
								if second == len(names) {
									break
								}
							}
						}
						Expect(links).To(Equal(h.links))
					})
				}
			}

			// finishStopped is radosgw's rename, stopped, which bob's link by the old
			// name took up and stopped after its write first: whether the record of
			// the rename was in the new name's instance then.
			finishStopped := func(ctx context.Context, first int) (f *removalSite, rec *op.BucketRecord, begun bool) {
				GinkgoHelper()
				f, rec = finishableStage(ctx, "a reshard through the new name")
				f.linkStopped(ctx, "b", first)
				c, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				_, begun = c.Attrs[op.RenameIntentAttr]
				return f, rec, begun
			}
			const recorded, over = 4, 9 // the writes of that link that put the record there and take it away

			It("has a link that finishes radosgw's rename record it in the new name's instance for as long as the specs below stop it", func(ctx SpecContext) {
				for first := range 12 {
					_, _, begun := finishStopped(ctx, first)
					Expect(begun).To(Equal(first >= recorded && first < over), "stopped after %d", first)
				}
			})

			for first := recorded; first < over; first++ {
				for _, by := range []string{"b", "c"} {
					It(fmt.Sprintf("goes on by %s where it finishes radosgw's, stopped after write %d, was run by the new name and stopped, and a name was resharded", by, first), func(ctx SpecContext) {
						ran := 0
						for next := range 12 {
							f, rec, begun := finishStopped(ctx, first)
							Expect(begun).To(BeTrue())
							f.linkStopped(ctx, "c", next)
							if gen, there := f.oldGeneration(ctx, rec); there {
								Expect(gen).To(BeZero(), "stopped after %d and %d: b was written with c's layout", first, next)
							}
							if !f.renaming(rec) {
								break
							}
							f.reshard(ctx, renamedTo)
							desc := fmt.Sprintf("stopped after %d and %d, then by %s", first, next, by)
							Expect(f.linkBy(ctx, by)).To(Succeed(), desc)
							got := f.finished(ctx, rec, 3)
							atGeneration(2)(got)
							hasACL(bobsACL)(got)
							ran++
						}
						Expect(ran).To(BeNumerically(">=", 5))
					})
				}
			}

			for what, s := range retryStuck {
				It("refuses, writing nothing and saying why, by either name, after "+what, func(ctx SpecContext) {
					for _, by := range []string{"b", "c"} {
						f, rec := stoppedRename(ctx, newCopied)
						s.change(ctx, f)
						for _, name := range []string{"b", "c"} {
							Expect(f.refusedBy(ctx, name)).To(ContainSubstring(s.told))
						}
						if s.out == nil {
							continue
						}
						s.out(ctx, f)
						Expect(f.linkBy(ctx, by)).To(Succeed(), "the way out, by %s", by)
						s.kept(f.finished(ctx, rec, 3))
					}
				})
			}

			It("waits for the older index of a zone that keeps its logs, whichever name was resharded", func(ctx SpecContext) {
				for _, name := range []string{"b", "c"} {
					f, rec := stoppedRename(ctx, newListed)
					trim := f.keepingLogs(ctx, name)
					Expect(f.refusedBy(ctx, "b")).To(ContainSubstring("link again once they are trimmed"))
					trim()
					Expect(f.linkBy(ctx, "c")).To(Succeed())
					resharded(ctx, f, rec, 1, name)
				}
			})

			It("goes on from an entry point of the new name that another user got, was unlinked or lost", func(ctx SpecContext) {
				for what, change := range map[string]func(f *removalSite){
					"given":    func(f *removalSite) { f.giveName(ctx, carolOwner) },
					"unlinked": func(f *removalSite) { f.unlinked(ctx) },
					"lost":     func(f *removalSite) { f.c.Remove(rookMetaPool, rookRoot, "c") },
				} {
					f, rec := stoppedRename(ctx, newListed)
					f.reshard(ctx, renamedTo)
					change(f)
					driver.DropCachedInstance(f.other, renamedTo)
					Expect(f.linkBy(ctx, "b")).To(Succeed(), what)
					resharded(ctx, f, rec, 1, what)
				}
			})

			It("gives its user a bucket radosgw gave another since, resharded by then, with that user's ACL dropped", func(ctx SpecContext) {
				for _, by := range []string{"b", "c"} {
					f, rec := stoppedRename(ctx, newListed)
					f.via(ctx, "b", withACL)
					f.radosgwGives(ctx, "c", carolOwner)
					f.reshard(ctx, renamedTo)
					Expect(f.linkBy(ctx, by)).To(Succeed())
					got := f.finished(ctx, rec, 3)
					atGeneration(1)(got)
					hasACL(bobsACL)(got)
					Expect(f.list(ctx, "carol")).To(MatchError(op.ErrAccessDenied))
				}
			})

			It("of radosgw's rename for another user refuses a policy set through one name after its mark, and goes on once both have it", func(ctx SpecContext) {
				for _, moved := range []bool{false, true} {
					f, rec := (&unfinished{stop: newNameWritten, to: carolOwner}).stage(ctx)
					f.stopAt(rec.Info.Bucket.InstanceOID())
					Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
					f.goOn()
					if moved {
						f.reshard(ctx, renamedTo)
					}
					f.via(ctx, "c", withPolicy)
					Expect(f.refusedBy(ctx, "b")).To(ContainSubstring("(iam-policy)"))
					Expect(f.refusedBy(ctx, "c")).To(ContainSubstring("the name b loads the bucket too"))
					f.via(ctx, "b", withPolicy)
					Expect(f.linkBy(ctx, "b")).To(Succeed())
					got := f.finished(ctx, rec, 3)
					Expect(got.Attrs).To(HaveKey(op.AttrIAMPolicy))
					hasACL(bobsDefaultACL)(got)
				}
			})

			It("of radosgw's rename, whose old name was resharded, refuses an ACL set through the new one after its mark, and goes on once both have it", func(ctx SpecContext) {
				f, rec := (&unfinished{stop: newNameWritten, change: func(ctx context.Context, f *removalSite) {
					f.reshard(ctx, meta.BucketID{Name: "b"})
				}}).stage(ctx)
				f.stopAt(rec.Info.Bucket.InstanceOID())
				Expect(f.link(ctx, "bob", "b", "c")).NotTo(Succeed())
				f.goOn()
				f.via(ctx, "c", withACL)
				Expect(f.refusedBy(ctx, "b")).To(Equal("b and c hold different settings (acl): set them alike by both names, then link again"))
				f.via(ctx, "b", withACL)
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				got := f.finished(ctx, rec, 3)
				atGeneration(1)(got)
				hasACL(bobsACL)(got)
			})

			It("goes on while a reshard by the new name, which has the bucket's index, is under way", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, newCopied)
				f.via(ctx, "c", resharding)
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				Expect(f.finished(ctx, rec, 3).Info.Layout.Target).NotTo(BeNil())
			})

			It("answers the error of a shard it cannot read, writing nothing", func(ctx SpecContext) {
				f, rec := stoppedRename(ctx, newCopied)
				f.reshard(ctx, renamedTo)
				f.c.FailNextRead(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, 0), 5)
				var err error
				Expect(f.stopped(0, func() { err = f.linkBy(ctx, "b") })).To(BeFalse())
				Expect(err).To(HaveOccurred())
				Expect(err).NotTo(MatchError(op.ErrConcurrentModification))
			})

			for _, at := range []string{"the new instance", "the new entry point", "the old instance"} {
				It("keeps a policy set through each name just before it writes "+at, func(ctx SpecContext) {
					for _, name := range []string{"b", "c"} {
						f, rec := stoppedRename(ctx, newCopied)
						f.reshard(ctx, renamedTo)
						oid := map[string]string{"the new instance": newInstance(rec), "the new entry point": "c", "the old instance": rec.Info.Bucket.InstanceOID()}[at]
						f.before(oid, func() { f.via(ctx, name, withPolicy) })
						Expect(f.linkBy(ctx, "b")).To(MatchError(op.ErrConcurrentModification), name)
						for _, set := range []string{"b", "c"} {
							if _, err := f.other.GetBucketUncached(ctx, "", set); err == nil {
								f.via(ctx, set, withPolicy)
							}
						}
						Expect(f.linkBy(ctx, "c")).To(Succeed(), name)
						got := f.finished(ctx, rec, 3)
						Expect(got.Attrs).To(HaveKey(op.AttrIAMPolicy))
						atGeneration(1)(got)
					}
				})
			}

			It("reads no index, and no more than it did, when the record holds, as an ordinary rename does", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				rec := f.create(ctx, 0)
				f.fill(ctx, 3)
				shard := rec.Info.IndexShardOID(rec.Info.Layout.Current, 0)
				cost := func(link func() error) [3]int {
					GinkgoHelper()
					index := f.c.Reads(rookIndexPool, "", shard)
					driver.DropCachedInstance(f.other, rec.Info.Bucket)
					f.listings.Clear()
					reads, writes := f.c.Record(cephtap.Reads), f.c.Record(cephtap.Writes)
					Expect(link()).To(Succeed())
					Expect(f.c.Reads(rookIndexPool, "", shard)).To(Equal(index), "it read the index")
					return [3]int{len(reads.Ops()), len(f.listings.Ops()), len(writes.Ops())}
				}
				Expect(cost(func() error { return f.linkBy(ctx, "b") })).To(Equal([3]int{18, 1, 14}), "the ordinary rename: reads, listings, writes")
				f, rec = stoppedRename(ctx, newCopied)
				Expect(cost(func() error { return f.linkBy(ctx, "b") })).To(Equal([3]int{19, 1, 13}), "the retry: reads, listings, writes")
			})
		})
	}
})

var _ = Describe("the refusal of a bucket link", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			It("tells of a rename that has begun, which the link is not", func(ctx SpecContext) {
				f, _ := stoppedRename(ctx, newCopied)
				for _, link := range [][3]string{{"carol", "b", "c"}, {"bob", "b", "d"}, {"carol", "c", ""}} {
					Expect(f.refuses(ctx, func() error { return f.link(ctx, link[0], link[1], link[2]) })).
						To(Equal("a rename of the bucket from b to c for bob has begun: run that one again, for any user if that one is gone"), "%v", link)
				}
			})

			It("tells of a removal under way of the bucket it loaded, renamed or not", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				rec := f.create(ctx, 0)
				f.c.Edit(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID(), func(o *cephstate.Object) { o.Xattrs[op.RemovingAttr] = op.NewRemovalClaim("t", time.Now()) })
				driver.DropCachedInstance(f.other, rec.Info.Bucket)
				for _, to := range []string{"c", ""} {
					Expect(f.refuses(ctx, func() error { return f.link(ctx, "bob", "b", to) })).
						To(ContainSubstring("the bucket is being removed by the name b: link again once that has ended"))
				}
			})

			It("tells of another name that loads the bucket, and of one it cannot tell of, and goes on by the way out", func(ctx SpecContext) {
				f, _ := (&unfinished{stop: newNameWritten}).stage(ctx)
				Expect(f.refuses(ctx, func() error { return f.link(ctx, "carol", "b", "d") })).To(ContainSubstring("the name c loads the bucket too"))
				Expect(f.refusedBy(ctx, "c")).To(HavePrefix("the name b loads the bucket too, as after a rename that stopped: finish that rename first"))
				failed := f.failListings()
				Expect(f.refusedBy(ctx, "b")).To(HavePrefix("it cannot be told whether another name loads the bucket"))
				failed.Disarm()
				Expect(f.linkBy(ctx, "b")).To(Succeed())
				Expect(f.link(ctx, "carol", "c", "d")).To(Succeed())
				f.whole(ctx, meta.BucketID{Name: "d"}, carolOwner, 3)
			})

			It("tells of a change this gateway's cache had not heard of", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.create(ctx, 0)
				var stale *op.BucketRecord
				f.missed(ctx, func() { f.via(ctx, "b", withPolicy) })
				stale = f.record(ctx, f.s)
				Expect(f.refuses(ctx, func() error { return f.s.ChangeBucketOwner(ctx, stale, bobOwner, "bob", &renamedTo) })).
					To(Equal("bucket b was changed or removed since this gateway last read it: link again"))
			})
		})
	}
})
