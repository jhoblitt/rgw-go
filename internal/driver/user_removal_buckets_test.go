package driver_test

import (
	"context"
	"fmt"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// ownerChanges are rgw-go's changes of b's owner from alice to bob.
var ownerChanges = map[string]func(ctx context.Context, f *removalFixture) error{
	"a link": func(ctx context.Context, f *removalFixture) error { return f.link(ctx, "bob", "b", "") },
	"a chown": func(ctx context.Context, f *removalFixture) error {
		return f.other.ChownBucket(ctx, f.record(ctx, f.other), bobOwner, "Bob")
	},
}

// beforeWrite runs change with during run before its n-th write of b's records
// or of the lists of alice and bob, and reports whether there was one.
func (f *removalFixture) beforeWrite(ctx context.Context, n int, change, during func()) bool {
	GinkgoHelper()
	rec := f.record(ctx, f.other)
	objects := [][3]string{{rookMetaPool, rookRoot, "b"}, {rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()}}
	for _, owner := range []meta.Owner{aliceOwner, bobOwner} {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		objects = append(objects, [3]string{pool.Name, pool.NS, oid})
	}
	writes, inside := 0, false
	for _, o := range objects {
		f.c.BeforeWrite(o[0], o[1], o[2], func(*fakerados.Object) {
			if inside {
				return
			}
			if writes++; writes == n {
				inside = true
				during()
				inside = false
			}
		})
	}
	change()
	for _, o := range objects {
		f.c.BeforeWrite(o[0], o[1], o[2], nil)
	}
	return writes >= n
}

var _ = Describe("removing a user a bucket is changing hands from or to", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var f *removalFixture
			// remove removes uid as the op does once it has judged the
			// buckets, and reports whether uid's list names b and either
			// record of b names uid.
			remove := func(ctx context.Context, uid string) (theirs bool, err error) {
				GinkgoHelper()
				instance, ep, lists := f.owners(ctx)
				rec, err := f.s.GetUser(ctx, meta.UserID{ID: uid})
				Expect(err).NotTo(HaveOccurred())
				return slices.Contains(lists, uid) && (instance == uid || ep == uid), f.s.RemoveUser(ctx, rec)
			}
			for what, change := range ownerChanges {
				for _, uid := range []string{"alice", "bob"} {
					It(fmt.Sprintf("refuses %s while the list and either record name them, before any write of %s", uid, what), func(ctx SpecContext) {
						refused := 0
						for n, more := 1, true; more; n++ {
							f = newRemovalFixture(ctx, rel)
							f.create(ctx, 0)
							var (
								theirs    bool
								err, cerr error
							)
							more = f.beforeWrite(ctx, n, func() { cerr = change(ctx, f) }, func() { theirs, err = remove(ctx, uid) })
							Expect(cerr).NotTo(HaveOccurred(), "write %d", n)
							if !theirs {
								Expect(err).NotTo(HaveOccurred(), "write %d", n)
								continue
							}
							refused++
							Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "write %d", n)
							Expect(f.s.GetUser(ctx, meta.UserID{ID: uid})).Error().NotTo(HaveOccurred())
							f.bobs(ctx)
						}
						Expect(refused).To(BeNumerically(">", 0))
					})

					It(fmt.Sprintf("lets %s go once a link has finished %s that stopped after any write", uid, what), func(ctx SpecContext) {
						for n, more := 0, true; more; n++ {
							f = newRemovalFixture(ctx, rel)
							f.create(ctx, 0)
							var cerr error
							more = f.stopped(n, func() { cerr = change(ctx, f) })
							Expect(cerr != nil).To(Equal(more), "stopped after %d writes: %v", n, cerr)
							theirs, err := remove(ctx, uid)
							if !theirs {
								Expect(err).NotTo(HaveOccurred(), "after %d writes", n)
								continue
							}
							Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "after %d writes", n)
							Expect(f.link(ctx, "carol", "b", "")).To(Succeed(), "after %d writes", n)
							instance, ep, lists := f.owners(ctx)
							Expect([]string{instance, ep}).To(HaveEach("carol"))
							Expect(lists).To(ConsistOf("carol"), "after %d writes", n)
							_, err = remove(ctx, uid)
							Expect(err).NotTo(HaveOccurred(), "after %d writes", n)
						}
					})

					It(fmt.Sprintf("lets a purge of %s go once a link to bob has finished %s that stopped after any write", uid, what), func(ctx SpecContext) {
						for n, more := 1, true; more; n++ {
							f = newRemovalFixture(ctx, rel)
							f.create(ctx, 0)
							var cerr error
							more = f.stopped(n, func() { cerr = change(ctx, f) })
							Expect(cerr != nil).To(Equal(more), "stopped after %d writes: %v", n, cerr)
							instance, ep, lists := f.owners(ctx)
							err := f.removeUser(ctx, uid)
							if instance == ep || !slices.Contains(lists, uid) {
								Expect(err).NotTo(HaveOccurred(), "after %d writes", n)
								continue
							}
							Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "after %d writes", n)
							Expect(f.link(ctx, "bob", "b", "")).To(Succeed(), "after %d writes", n)
							f.bobs(ctx)
							Expect(f.removeUser(ctx, uid)).To(Succeed(), "after %d writes", n)
						}
					})
				}
			}

			DescribeTable("refuses the new owner after a change of radosgw's that stopped before its last write, until a link finishes it",
				func(ctx SpecContext, stop func(ctx context.Context)) {
					f = newRemovalFixture(ctx, rel)
					f.create(ctx, 0)
					stop(ctx)
					theirs, err := remove(ctx, "bob")
					Expect(theirs).To(BeTrue())
					Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
					Expect(f.link(ctx, "carol", "b", "")).To(Succeed())
					Expect(f.lists()).NotTo(ContainElement("bob"))
					_, err = remove(ctx, "bob")
					Expect(err).NotTo(HaveOccurred())
				},
				Entry("a link, before the entry point", func(ctx context.Context) { f.radosgwBeginsGiving(ctx, "b", bobOwner) }),
				Entry("a chown, before the instance", func(ctx context.Context) {
					rec := f.record(ctx, f.other)
					Expect(f.other.LinkBucketForTest(ctx, bobOwner, rec.Info.Bucket)).To(Succeed())
					epAsRadosgw(ctx, f.other, rec, bobOwner)
				}),
			)
		})
	}
})
