//go:build integration

package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// unlinkBy is POST /admin/bucket of b for uid through st.
func (f *removalSite) unlinkBy(ctx context.Context, st *driver.Store, uid string) error {
	u := op.NewUnlinkBucket()
	u.UID, u.Bucket = meta.UserID{ID: uid}, "b"
	return f.run(ctx, st.Env(), u)
}

// moveBob is bob's move into the account through s.
func (f *removalSite) moveBob(ctx context.Context) error {
	m := op.NewModifyUser()
	m.UID, m.AccountID = meta.UserID{ID: "bob"}, movedTo
	return f.run(ctx, f.s.Env(), m)
}

func (f *removalSite) createAccount(ctx context.Context) {
	GinkgoHelper()
	a := meta.NewAccountInfo()
	a.ID, a.Name = movedTo, "acme"
	Expect(f.s.PutAccount(ctx, &op.AccountRecord{Info: a}, nil, op.PutAccountOptions{Exclusive: true})).To(Succeed())
}

// missedCreate leaves s's cache holding the absence of b, which other creates.
func (f *removalSite) missedCreate(ctx context.Context, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	_, err := f.s.GetBucket(ctx, "", "b")
	Expect(err).To(MatchError(op.ErrNoSuchBucket))
	f.loseNotifies()
	rec := f.otherCreates(ctx, "b", owner)
	_, err = f.s.GetBucket(ctx, "", "b")
	Expect(err).To(MatchError(op.ErrNoSuchBucket), "s's cache still holds the miss")
	return rec
}

func (f *removalSite) otherCreates(ctx context.Context, name string, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	return createThrough(ctx, f.other, name, owner)
}

// alsoCreates is otherCreates through s, for a bucket beside b: the two stores
// share a client, so the n-th buckets of both have one id.
func (f *removalSite) alsoCreates(ctx context.Context, name string, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	return createThrough(ctx, f.s, name, owner)
}

func createThrough(ctx context.Context, st *driver.Store, name string, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	rec, err := st.CreateBucket(ctx, op.CreateBucketParams{
		Name: name, Owner: owner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: attrsWithACL(owner), Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// missedReplace leaves s's cache holding alice's b, which other removes and
// makes again for owner.
func (f *removalSite) missedReplace(ctx context.Context, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	old := f.create(ctx, 0)
	f.otherCreates(ctx, "first", carolOwner) // it has the id of s's first bucket
	var rec *op.BucketRecord
	f.missed(ctx, func() {
		Expect(f.other.DeleteBucket(ctx, old)).To(Succeed())
		rec = f.otherCreates(ctx, "b", owner)
	})
	Expect(rec.Info.Bucket.ID).NotTo(Equal(old.Info.Bucket.ID))
	return rec
}

// entryPoint is b's entry point as RADOS holds it.
func (f *removalSite) entryPoint(ctx context.Context) meta.BucketEntryPoint {
	GinkgoHelper()
	ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	return ep
}

// writesNothing runs change, which must fail, and checks that it asked for no
// write.
func (f *removalSite) writesNothing(change func() error) error {
	GinkgoHelper()
	var err error
	Expect(f.stopped(0, func() { err = change() })).To(BeFalse(), "it wrote something: %v", err)
	Expect(err).To(HaveOccurred())
	return err
}

// readsOf counts the reads of b's entry point and of its instance change makes.
func (f *removalSite) readsOf(rec *op.BucketRecord, change func()) (ep, instance int) {
	GinkgoHelper()
	of := func() (ep, instance int) {
		return f.c.Reads(rookMetaPool, rookRoot, "b"), f.c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
	}
	epBefore, instanceBefore := of()
	change()
	ep, instance = of()
	return ep - epBefore, instance - instanceBefore
}

var _ = Describe("an unlink through a gateway whose cache is stale", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var f *removalSite
			BeforeEach(func(ctx SpecContext) { f = newRemovalSite(ctx) })

			toBob := func(ctx context.Context) {
				GinkgoHelper()
				f.missed(ctx, func() { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) })
			}
			for what, stage := range map[string]func(ctx context.Context){
				"names another user": func(ctx context.Context) {
					f.create(ctx, 0)
					toBob(ctx)
				},
				"says the bucket is unlinked": func(ctx context.Context) {
					f.create(ctx, 0)
					Expect(f.unlinkBy(ctx, f.s, "alice")).To(Succeed())
					toBob(ctx)
				},
				"holds no such bucket":                func(ctx context.Context) { f.missedCreate(ctx, bobOwner) },
				"holds an earlier bucket of the name": func(ctx context.Context) { f.missedReplace(ctx, bobOwner) },
			} {
				It("takes the bucket from its user, entry point and list, when the cache "+what, func(ctx SpecContext) {
					stage(ctx)
					Expect(f.unlinkBy(ctx, f.s, "bob")).To(Succeed())
					Expect(f.lists()).To(BeEmpty())
					Expect(f.entryPoint(ctx)).To(And(HaveField("Owner", bobOwner), HaveField("Linked", false)))
				})
			}

			It("takes another user's stale entry alone, and says so", func(ctx SpecContext) {
				f.create(ctx, 0)
				f.missed(ctx, func() {
					f.keepListed(aliceOwner, func() { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) })
				})
				Expect(f.lists()).To(ConsistOf("alice", "bob"))
				Expect(f.unlinkBy(ctx, f.s, "alice")).To(MatchError(op.ErrInvalidArgument))
				Expect(f.lists()).To(ConsistOf("bob"))
				Expect(f.entryPoint(ctx)).To(And(HaveField("Owner", bobOwner), HaveField("Linked", true)))
			})

			It("is refused, with nothing written, during a rename the gateway has not seen", func(ctx SpecContext) {
				for n := oldMarked; n < oldInstanceGone; n++ {
					for _, uid := range []string{"alice", "bob"} {
						f = newRemovalSite(ctx)
						f.create(ctx, 0)
						f.missed(ctx, func() { Expect(f.linkStopped(ctx, "b", n)).To(BeTrue()) })
						Expect(f.writesNothing(func() error { return f.unlinkBy(ctx, f.s, uid) })).
							To(MatchError(op.ErrConcurrentModification), "%s after write %d", uid, n)
					}
				}
			})

			It("is refused while the rename's old instance is left without its entry point", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.missed(ctx, func() {
					Expect(f.linkStopped(ctx, "b", newListed)).To(BeTrue())
					Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", meta.ObjVersion{})).To(Succeed())
				})
				Expect(f.record(ctx, f.s).Info.Bucket).To(Equal(rec.Info.Bucket))
				Expect(f.writesNothing(func() error { return f.unlinkBy(ctx, f.s, "alice") })).To(MatchError(op.ErrConcurrentModification))
			})

			It("takes a name whose instance is gone off the list, and leaves its entry point", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.missed(ctx, func() { Expect(driver.RemoveInstance(f.other, ctx, rec.Info.Bucket)).To(Succeed()) })
				Expect(f.unlinkBy(ctx, f.s, "alice")).To(Succeed())
				Expect(f.lists()).To(BeEmpty())
				Expect(f.entryPoint(ctx).Linked).To(BeTrue())
			})

			It("fails, with nothing written, when a read past the cache fails", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				toBob(ctx)
				for _, oid := range []string{"b", rec.Info.Bucket.InstanceOID()} {
					f.c.FailNextRead(rookMetaPool, rookRoot, oid, syscall.EIO)
					Expect(f.writesNothing(func() error { return f.unlinkBy(ctx, f.s, "bob") })).NotTo(MatchError(op.ErrInvalidArgument), oid)
				}
				Expect(f.unlinkBy(ctx, f.s, "bob")).To(Succeed())
			})

			It("fails when the bucket the cache lacks cannot be read", func(ctx SpecContext) {
				rec := f.missedCreate(ctx, bobOwner)
				for _, oid := range []string{"b", rec.Info.Bucket.InstanceOID()} {
					f.c.FailNextRead(rookMetaPool, rookRoot, oid, syscall.EIO)
					Expect(f.writesNothing(func() error { return f.unlinkBy(ctx, f.s, "bob") })).NotTo(MatchError(op.ErrNoSuchKey), oid)
				}
			})

			It("reads each of the two once more when the cache is current", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				ep, instance := f.readsOf(rec, func() { Expect(f.unlinkBy(ctx, f.s, "alice")).To(Succeed()) })
				Expect([]int{ep, instance}).To(Equal([]int{1, 1}))
			})
		})
	}
})

var _ = Describe("a user's move into an account through a gateway whose cache is stale", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var (
				f   *removalSite
				rec *op.BucketRecord
			)
			BeforeEach(func(ctx SpecContext) {
				f = newRemovalSite(ctx)
				f.createAccount(ctx)
				rec = f.create(ctx, 0)
			})
			adopted := func(ctx context.Context) {
				GinkgoHelper()
				instance, ep, lists := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{movedTo, movedTo}))
				Expect(lists).To(BeEmpty())
				ents, _, _, err := f.other.ListUserBuckets(ctx, meta.AccountOwner(movedTo), "", 10)
				Expect(err).NotTo(HaveOccurred())
				Expect(ents).To(ConsistOf(HaveField("Bucket.Name", "b")))
			}
			for what, given := range map[string]struct {
				give func(ctx context.Context)
				// reads are the objects a move that cannot read them fails for.
				reads func() []string
			}{
				"linked to the user": {
					give:  func(ctx context.Context) { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) },
					reads: func() []string { return []string{rec.Info.Bucket.InstanceOID()} },
				},
				"linked to the user, whose list names it without its id": {
					give: func(ctx context.Context) {
						Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
						Expect(f.other.LinkBucketForTest(ctx, bobOwner, meta.BucketID{Name: "b"})).To(Succeed())
					},
					reads: func() []string { return []string{"b", rec.Info.Bucket.InstanceOID()} },
				},
				"half moved by an adoption that stopped before the entry point": {
					give: func(ctx context.Context) {
						Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
						cur, err := f.other.GetBucketUncached(ctx, "", "b")
						Expect(err).NotTo(HaveOccurred())
						Expect(f.stopped(3, func() { Expect(f.other.ChownBucket(ctx, cur, meta.AccountOwner(movedTo), "acme")).NotTo(Succeed()) })).To(BeTrue())
						Expect(f.lists()).To(Equal([]string{"bob"}))
						Expect(f.entryPoint(ctx).Owner).To(Equal(bobOwner))
					},
					reads: func() []string { return []string{"b", rec.Info.Bucket.InstanceOID()} },
				},
			} {
				It("takes along a bucket just "+what, func(ctx SpecContext) {
					f.missed(ctx, func() { given.give(ctx) })
					Expect(f.moveBob(ctx)).To(Succeed())
					adopted(ctx)
				})

				It("fails when it cannot read past the cache a bucket just "+what, func(ctx SpecContext) {
					f.missed(ctx, func() { given.give(ctx) })
					for _, oid := range given.reads() {
						f.c.FailNextRead(rookMetaPool, rookRoot, oid, syscall.EIO)
						Expect(f.moveBob(ctx)).NotTo(Succeed(), oid)
						Expect(f.entryPoint(ctx).Owner).To(Equal(bobOwner), oid)
					}
					Expect(f.moveBob(ctx)).To(Succeed())
					adopted(ctx)
				})
			}

			It("takes along a bucket made since the gateway cached its absence", func(ctx SpecContext) {
				Expect(f.s.DeleteBucket(ctx, rec)).To(Succeed())
				f.missedCreate(ctx, bobOwner)
				Expect(f.other.LinkBucketForTest(ctx, bobOwner, meta.BucketID{Name: "b"})).To(Succeed())
				Expect(f.moveBob(ctx)).To(Succeed())
				adopted(ctx)
			})
		})
	}
})

var _ = Describe("what else rests on the bucket's record in a stale cache", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var f *removalSite
			BeforeEach(func(ctx SpecContext) { f = newRemovalSite(ctx) })

			putOwner := func(ctx context.Context, rec *op.BucketRecord, owner meta.Owner) error {
				GinkgoHelper()
				info := rec.Info
				info.Owner = owner
				data, err := json.Marshal(meta.BucketCompleteInfo{Info: info, Attrs: attrsWithACL(owner)})
				Expect(err).NotTo(HaveOccurred())
				return f.s.Put(ctx, "bucket.instance", "b:"+info.Bucket.ID, op.MetadataEntry{Data: data}, op.PutMetadataOptions{})
			}

			It("a metadata put of the instance does not give it an owner its entry point does not name", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.missed(ctx, func() { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) })
				driver.DropCachedInstance(f.s, rec.Info.Bucket)
				Expect(putOwner(ctx, rec, aliceOwner)).To(MatchError(op.ErrInvalidArgument))
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))

				f.c.FailNextRead(rookMetaPool, rookRoot, "b", syscall.EIO)
				Expect(putOwner(ctx, rec, bobOwner)).NotTo(Succeed(), "the entry point cannot be read")
				Expect(putOwner(ctx, rec, bobOwner)).To(Succeed())
			})

			It("a metadata put makes no instance whose id another carries as its marker, cached as missing", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				// What a reshard of an old release leaves: a new id, the old marker.
				other := rec.Info
				other.Bucket = meta.BucketID{Name: "other", ID: "new.1", Marker: "old.1"}
				_, err := f.s.GetBucketInstance(ctx, other.Bucket)
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				f.loseNotifies()
				Expect(driver.WriteInstanceAttrs(f.other, ctx, other, nil)).To(Succeed())
				info := rec.Info
				info.Bucket = meta.BucketID{Name: "third", ID: "old.1", Marker: "old.1"}
				data, err := json.Marshal(meta.BucketCompleteInfo{Info: info, Attrs: attrsWithACL(aliceOwner)})
				Expect(err).NotTo(HaveOccurred())
				Expect(f.s.Put(ctx, "bucket.instance", "third:old.1", op.MetadataEntry{Data: data}, op.PutMetadataOptions{})).
					To(MatchError(op.ErrBucketAlreadyExists))
			})

			for what, stage := range map[string]func(ctx context.Context) *op.BucketRecord{
				"holds no such bucket":                func(ctx context.Context) *op.BucketRecord { return f.missedCreate(ctx, aliceOwner) },
				"holds an earlier bucket of the name": func(ctx context.Context) *op.BucketRecord { return f.missedReplace(ctx, aliceOwner) },
			} {
				It("an admin removal of an empty bucket takes its name too, when the cache "+what, func(ctx SpecContext) {
					rec := stage(ctx)
					o := op.NewRemoveBucketAdmin()
					o.Bucket = "b"
					Expect(f.run(ctx, f.s.Env(), o)).To(Succeed())
					f.gone(ctx, rec)
				})
			}

			It("a create of a bucket the creator no longer has is refused and leaves the lists as they are", func(ctx SpecContext) {
				f.create(ctx, 0)
				f.missed(ctx, func() { Expect(f.link(ctx, "bob", "b", "")).To(Succeed()) })
				got, err := f.s.CreateBucket(ctx, op.CreateBucketParams{
					Name: "b", Owner: aliceOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: attrsWithACL(aliceOwner), Exclusive: true,
				})
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(f.lists()).To(ConsistOf("bob"))
				Expect(got.Info.Owner).To(Equal(bobOwner), "whose bucket the op answers for")
			})
		})
	}
})
