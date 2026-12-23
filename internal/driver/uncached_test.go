package driver_test

import (
	"context"
	"fmt"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// unlinkBy is POST /admin/bucket of b for uid through st.
func (f *removalFixture) unlinkBy(ctx context.Context, st *driver.Store, uid string) error {
	u := op.NewUnlinkBucket()
	u.UID, u.Bucket = meta.UserID{ID: uid}, "b"
	return f.run(ctx, st.Env(), u)
}

// missedCreate leaves s's cache holding the absence of b, which other creates.
func (f *removalFixture) missedCreate(ctx context.Context, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	_, err := f.s.GetBucket(ctx, "", "b")
	Expect(err).To(MatchError(op.ErrNoSuchBucket))
	f.loseNotifies()
	rec := f.otherCreates(ctx, "b", owner)
	_, err = f.s.GetBucket(ctx, "", "b")
	Expect(err).To(MatchError(op.ErrNoSuchBucket), "s's cache still holds the miss")
	return rec
}

func (f *removalFixture) otherCreates(ctx context.Context, name string, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	rec, err := f.other.CreateBucket(ctx, op.CreateBucketParams{
		Name: name, Owner: owner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: attrsWithACL(owner), Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// missedReplace leaves s's cache holding alice's b, which other removes and
// makes again for owner.
func (f *removalFixture) missedReplace(ctx context.Context, owner meta.Owner) *op.BucketRecord {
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
func (f *removalFixture) entryPoint(ctx context.Context) meta.BucketEntryPoint {
	GinkgoHelper()
	ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	return ep
}

// writesNothing runs change, which must fail, and checks that it asked for no
// write.
func (f *removalFixture) writesNothing(change func() error) error {
	GinkgoHelper()
	var err error
	Expect(f.stopped(0, func() { err = change() })).To(BeFalse(), "it wrote something: %v", err)
	Expect(err).To(HaveOccurred())
	return err
}

// readsOf counts the reads of b's entry point and of its instance change makes.
func (f *removalFixture) readsOf(rec *op.BucketRecord, change func()) (ep, instance int) {
	iOID := rec.Info.Bucket.InstanceOID()
	f.c.BeforeRead(rookMetaPool, rookRoot, "b", func() { ep++ })
	f.c.BeforeRead(rookMetaPool, rookRoot, iOID, func() { instance++ })
	change()
	f.c.BeforeRead(rookMetaPool, rookRoot, "b", nil)
	f.c.BeforeRead(rookMetaPool, rookRoot, iOID, nil)
	return ep, instance
}

var _ = Describe("an unlink through a gateway whose cache is stale", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var f *removalFixture
			BeforeEach(func(ctx SpecContext) { f = newRemovalFixture(ctx, rel) })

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
						f = newRemovalFixture(ctx, rel)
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

			It("answers NoSuchKey, with nothing written, for a name whose instance is gone", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.missed(ctx, func() { Expect(driver.RemoveInstance(f.other, ctx, rec.Info.Bucket)).To(Succeed()) })
				Expect(f.writesNothing(func() error { return f.unlinkBy(ctx, f.s, "alice") })).To(MatchError(op.ErrNoSuchKey))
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
