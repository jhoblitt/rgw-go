//go:build integration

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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// ownerChanges are rgw-go's changes of b's owner from alice to bob.
var ownerChanges = map[string]func(ctx context.Context, f *removalSite) error{
	"a link": func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "") },
	"a chown": func(ctx context.Context, f *removalSite) error {
		return f.other.ChownBucket(ctx, f.record(ctx, f.other), bobOwner, "Bob")
	},
}

// beforeWrite runs change with during run before its n-th write of b's records
// or of the lists of alice and bob, and reports whether there was one.
func (f *removalSite) beforeWrite(ctx context.Context, n int, change, during func()) bool {
	GinkgoHelper()
	objects := metadataOf(f.record(ctx, f.other))
	for _, owner := range []meta.Owner{aliceOwner, bobOwner} {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		objects = append(objects, object{pool.Name, pool.NS, oid})
	}
	writes, inside := 0, false
	stop := f.c.Before(func(context.Context, cephtap.Op) {
		if inside {
			return
		}
		if writes++; writes == n {
			inside = true
			during()
			inside = false
		}
	}, cephtap.Writes, f.anyOf(objects...))
	change()
	stop()
	return writes >= n
}

// radosgwGiveDies is a real radosgw's link of the bucket's name to owner, killed
// before the entry point's write, which told the other gateways nothing.
func (f *removalSite) radosgwGiveDies(ctx context.Context, name string, owner meta.Owner) {
	GinkgoHelper()
	g := startAdminRadosgw(ctx, f.c, uncached{f.c})
	g.linkHeld(ctx, f.writeAt(object{rookMetaPool, rookRoot, name}, "create"), owner.User.ID, name, "")
	g.Kill()
}

var _ = Describe("removing a user a bucket is changing hands from or to", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var f *removalSite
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
							f = newRemovalSite(ctx)
							f.create(ctx, 0)
							var (
								theirs    bool
								err, cerr error
							)
							more = f.beforeWrite(ctx, n, func() { cerr = change(ctx, f) }, func() { theirs, err = remove(ctx, uid) })
							if !theirs {
								Expect(err).NotTo(HaveOccurred(), "write %d", n)
								if uid == "bob" && more {
									Expect(cerr).To(Or(MatchError(op.ErrNoSuchUser), MatchError(op.ErrConcurrentModification)), "write %d", n)
									instance, ep, _ := f.owners(ctx)
									Expect([]string{instance, ep}).To(HaveEach("alice"), "write %d", n)
									continue
								}
								Expect(cerr).NotTo(HaveOccurred(), "write %d", n)
								continue
							}
							Expect(cerr).NotTo(HaveOccurred(), "write %d", n)
							refused++
							Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "write %d", n)
							Expect(f.s.GetUser(ctx, meta.UserID{ID: uid})).Error().NotTo(HaveOccurred())
							f.bobs(ctx)
						}
						Expect(refused).To(BeNumerically(">", 0))
					})

					It(fmt.Sprintf("lets %s go once a link has finished %s that stopped after any write", uid, what), func(ctx SpecContext) {
						for n, more := 0, true; more; n++ {
							f = newRemovalSite(ctx)
							f.create(ctx, 0)
							var cerr error
							more = f.stopped(n, func() { cerr = change(ctx, f) })
							Expect(cerr != nil || len(f.notes()) > 0).To(Equal(more), "stopped after %d writes: %v", n, cerr)
							theirs, err := remove(ctx, uid)
							if !theirs {
								Expect(err).NotTo(HaveOccurred(), "after %d writes", n)
								continue
							}
							Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "after %d writes", n)
							Expect(f.link(ctx, "carol", "b", "")).To(Succeed(), "after %d writes", n)
							instance, ep, lists := f.owners(ctx)
							Expect([]string{instance, ep}).To(HaveEach("carol"))
							Expect(lists).To(And(ContainElement("carol"), Not(ContainElement(uid))), "after %d writes", n)
							_, err = remove(ctx, uid)
							Expect(err).NotTo(HaveOccurred(), "after %d writes", n)
						}
					})

					It(fmt.Sprintf("lets a purge of %s go once a link to bob has finished %s that stopped after any write", uid, what), func(ctx SpecContext) {
						for n, more := 1, true; more; n++ {
							f = newRemovalSite(ctx)
							f.create(ctx, 0)
							var cerr error
							more = f.stopped(n, func() { cerr = change(ctx, f) })
							Expect(cerr != nil || len(f.notes()) > 0).To(Equal(more), "stopped after %d writes: %v", n, cerr)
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
					f = newRemovalSite(ctx)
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
				Entry("a link, before the entry point", func(ctx context.Context) { f.radosgwGiveDies(ctx, "b", bobOwner) }),
				Entry("a chown, before the instance", func(ctx context.Context) { f.chownStops(ctx) }),
			)
		})
	}
})
