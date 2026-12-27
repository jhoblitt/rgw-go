//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// givings are rgw-go's changes that write a bucket's owner, sent through the
// other gateway.
var givings = map[string]func(ctx context.Context, f *removalSite) error{
	"a link":                     ownerChanges["a link"],
	"a chown":                    ownerChanges["a chown"],
	"a rename":                   func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "c") },
	"a rename for the same user": func(ctx context.Context, f *removalSite) error { return f.link(ctx, "alice", "b", "c") },
	"an adoption": func(ctx context.Context, f *removalSite) error {
		m := op.NewModifyUser()
		m.UID, m.AccountID = meta.UserID{ID: "alice"}, movedTo
		return f.run(ctx, f.other.Env(), m)
	},
}

// newGiving is a site with alice's bucket b, an account, and a user bob who has
// a bucket already, so that his list is there, when listed.
func newGiving(ctx context.Context, listed bool) *removalSite {
	GinkgoHelper()
	f := newRemovalSite(ctx)
	f.createAccount(ctx)
	f.create(ctx, 0)
	if listed {
		f.alsoCreates(ctx, "bobs", bobOwner)
		rec, err := f.other.GetBucketUncached(ctx, "", "bobs")
		Expect(err).NotTo(HaveOccurred())
		Expect(f.other.DeleteBucket(ctx, rec)).To(Succeed())
	}
	return f
}

// held checks that whoever a record names as the owner of a bucket is there and
// has the bucket in their list, under the record's name or, for an instance, one
// whose entry point names the bucket too, as during a rename, and answers how many records there are.
func (f *removalSite) held(ctx context.Context, when string) (records int) {
	GinkgoHelper()
	names := func(owner meta.Owner, record string, name ...string) {
		GinkgoHelper()
		records++
		what := fmt.Sprintf("%s: %s names %s", when, record, owner)
		if owner.User != nil {
			Expect(f.c.Object(rookMetaPool, "users.uid", owner.User.ID)).NotTo(BeNil(), what)
		}
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		list := f.c.Object(pool.Name, pool.NS, oid)
		Expect(list).NotTo(BeNil(), what)
		Expect(slices.ContainsFunc(name, func(n string) bool { return len(list.Omap[n]) > 0 })).To(BeTrue(), "%s: the list has %v", what, slices.Collect(maps.Keys(list.Omap)))
	}
	named := map[string][]string{} // the entry points' names, by the bucket's id
	for oid := range f.c.Objects(rookMetaPool, rookRoot) {
		if !strings.HasPrefix(oid, ".bucket.meta.") {
			ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", oid)
			Expect(err).NotTo(HaveOccurred())
			named[ep.Bucket.ID] = append(named[ep.Bucket.ID], oid)
		}
	}
	for oid := range f.c.Objects(rookMetaPool, rookRoot) {
		inst, isInst := strings.CutPrefix(oid, ".bucket.meta.")
		if !isInst {
			ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", oid)
			Expect(err).NotTo(HaveOccurred())
			names(ep.Owner, "the entry point of "+oid, oid)
			continue
		}
		name, id, _ := strings.Cut(inst, ":")
		rec, err := f.other.GetBucketInstanceUncached(ctx, meta.BucketID{Name: name, ID: id, Marker: id})
		Expect(err).NotTo(HaveOccurred())
		names(rec.Info.Owner, "the instance of "+name, append(named[id], name)...)
	}
	return records
}

// remove is the removal of uid by the store, once an op has judged the user's
// buckets.
func (f *removalSite) remove(ctx context.Context, uid string) error {
	GinkgoHelper()
	rec, err := f.s.GetUser(ctx, meta.UserID{ID: uid})
	Expect(err).NotTo(HaveOccurred())
	return f.s.RemoveUser(ctx, rec)
}

// marked reports whether uid's list carries a removal's mark.
func (f *removalSite) marked(uid string) bool {
	GinkgoHelper()
	pool, oid := driver.OwnerBucketsObj(f.s, meta.UserOwner(meta.UserID{ID: uid}))
	list := f.c.Object(pool.Name, pool.NS, oid)
	return list != nil && len(list.Xattrs[op.RemovingAttr]) > 0
}

var _ = Describe("a change of a bucket's owner beside the removal of a user", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for what, give := range givings {
				for _, order := range [][]string{{"alice", "bob"}, {"bob", "alice"}} {
					It(fmt.Sprintf("leaves no record of the bucket to a user who is gone, or whose list lacks it, after %s that stopped at any write, and the removal of %s, then %s", what, order[0], order[1]), func(ctx SpecContext) {
						for n, more := 0, true; more; n++ {
							f := newGiving(ctx, n%2 == 0)
							var err error
							more = f.stopped(n, func() { err = give(ctx, f) })
							if !more {
								Expect(err).NotTo(HaveOccurred())
							}
							f.held(ctx, fmt.Sprintf("%d writes", n))
							for _, uid := range order {
								if err := f.remove(ctx, uid); err != nil {
									Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "%s after %d writes", uid, n)
									Expect(f.marked(uid)).To(BeFalse(), "a refused removal takes its mark back")
								}
								Expect(f.held(ctx, fmt.Sprintf("%d writes, then %s's removal", n, uid))).To(BeNumerically(">", 0))
							}
						}
					})
				}

				It(fmt.Sprintf("ends %s whose client leaves at any write", what), func(ctx SpecContext) {
					for n, more := 1, true; more; n++ {
						f := newGiving(ctx, n%2 == 0)
						client, leave := context.WithCancel(ctx)
						writes := 0
						stop := f.c.Before(func(context.Context, cephtap.Op) {
							if writes++; writes == n {
								leave()
							}
						}, cephtap.Writes)
						err := give(client, f)
						stop()
						leave()
						more = writes >= n
						Expect(err).NotTo(HaveOccurred(), "at write %d", n)
						f.held(ctx, fmt.Sprintf("at write %d", n))
						Expect(f.lists()).To(HaveLen(map[bool]int{true: 1}[what == "a link" || what == "a chown"]), "at write %d", n)
					}
				})

				for _, uid := range []string{"alice", "bob"} {
					It(fmt.Sprintf("never gives a record of the bucket to %s, removed whole at any op of %s", uid, what), func(ctx SpecContext) {
						for n, more := 1, true; more; n++ {
							f := newGiving(ctx, n%2 == 0)
							var given, removed error
							more = f.atOp(n, func() { given = give(ctx, f) }, func() { removed = f.remove(ctx, uid) })
							f.held(ctx, fmt.Sprintf("%s at op %d (%v, removal %v)", what, n, given, removed))
							if given != nil && more {
								Expect(give(ctx, f)).To(Or(Succeed(), MatchError(op.ErrNoSuchUser), MatchError(op.ErrNoSuchKey)), "sent again, after %s at op %d", uid, n)
								f.held(ctx, fmt.Sprintf("%s sent again after op %d", what, n))
							}
						}
					})

					It(fmt.Sprintf("never gives a record of the bucket to %s by %s, whole at any op of the user's removal", uid, what), func(ctx SpecContext) {
						for n, more := 1, true; more; n++ {
							f := newGiving(ctx, n%2 == 0)
							var given, removed error
							more = f.atOp(n, func() { removed = f.remove(ctx, uid) }, func() { given = give(ctx, f) })
							f.held(ctx, fmt.Sprintf("%s at op %d of the removal (%v, removal %v)", what, n, given, removed))
						}
					})
				}
			}

			for _, what := range []string{"a link", "a chown", "a rename"} {
				for _, listed := range []bool{false, true} {
					It(fmt.Sprintf("keeps the user whose removal had looked at the list, and not yet removed them, as the entry of %s is written, with a list there %t", what, listed), func(ctx SpecContext) {
						f := newGiving(ctx, listed)
						pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
						looked, given, removed := make(chan struct{}), make(chan struct{}), make(chan error, 1)
						f.c.On(cephtap.Writes, f.c.At(pool.Name, pool.NS, oid)).Before(func(context.Context, cephtap.Op) {
							f.c.On(cephtap.Writes, f.c.At(rookMetaPool, "users.uid", "bob")).Before(func(context.Context, cephtap.Op) {
								close(looked)
								<-given
							}).Send()
							go func() {
								defer GinkgoRecover()
								removed <- f.remove(ctx, "bob")
							}()
							Eventually(looked).WithTimeout(soon).Should(BeClosed(), "the removal comes to the user")
						}).Send()
						err := givings[what](ctx, f)
						close(given)
						Expect(err).NotTo(HaveOccurred())
						Eventually(removed).WithTimeout(soon).Should(Receive(MatchError(op.ErrConcurrentModification)))
						f.held(ctx, what)
					})
				}
			}

			createB := func(ctx context.Context, f *removalSite) error {
				_, err := f.other.CreateBucket(ctx, op.CreateBucketParams{
					Name: "n", Owner: bobOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: attrsWithACL(bobOwner), Exclusive: true,
				})
				return err
			}
			for _, listed := range []bool{false, true} {
				It(fmt.Sprintf("never makes a bucket for a user removed whole at any op of the creation, with a list there %t", listed), func(ctx SpecContext) {
					for n, more := 1, true; more; n++ {
						f := newGiving(ctx, listed)
						var made, removed error
						more = f.atOp(n, func() { made = createB(ctx, f) }, func() { removed = f.remove(ctx, "bob") })
						f.held(ctx, fmt.Sprintf("op %d (%v, removal %v)", n, made, removed))
						_, err := f.other.GetBucketUncached(ctx, "", "n")
						Expect(err == nil).To(Equal(made == nil), "op %d: %v, %v", n, made, err)
						if removed == nil && more {
							Expect(made).To(MatchError(op.ErrNoSuchUser), "op %d", n)
						}
					}
				})

				It(fmt.Sprintf("never makes a bucket for a user, whole at any op of the user's removal, with a list there %t", listed), func(ctx SpecContext) {
					for n, more := 1, true; more; n++ {
						f := newGiving(ctx, listed)
						var made, removed error
						more = f.atOp(n, func() { removed = f.remove(ctx, "bob") }, func() { made = createB(ctx, f) })
						f.held(ctx, fmt.Sprintf("op %d (%v, removal %v)", n, made, removed))
						if more {
							Expect(made == nil && removed == nil).To(BeFalse(), "op %d", n)
						}
					}
				})
			}

			It("clears the mark of a removal that died, at the user's next bucket", func(ctx SpecContext) {
				f := newGiving(ctx, true)
				Expect(f.stopped(1, func() { Expect(f.remove(ctx, "bob")).NotTo(Succeed()) })).To(BeTrue())
				Expect(f.marked("bob")).To(BeTrue())
				Expect(createB(ctx, f)).To(Succeed())
				Expect(f.marked("bob")).To(BeFalse())
				Expect(f.remove(ctx, "bob")).To(MatchError(op.ErrBucketAlreadyExists))
			})

			It("completes a rename that stopped at any write, for another user once the one it was for is gone", func(ctx SpecContext) {
				orphans := 0
				for n, more := 1, true; more; n++ {
					f := newGiving(ctx, true)
					rec := f.record(ctx, f.other)
					more = f.stopped(n, func() { GinkgoWriter.Println(givings["a rename"](ctx, f)) })
					if more && !f.renaming(rec) {
						continue
					}
					// A radosgw's removal of bob asks no record.
					pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
					f.c.Remove(pool.Name, pool.NS, oid)
					f.c.Remove(rookMetaPool, "users.uid", "bob")
					if !more {
						break
					}
					orphans++
					Expect(f.link(ctx, "carol", "b", "c")).To(Succeed(), "after %d writes", n)
					f.whole(ctx, renamedTo, carolOwner, 0)
					Expect(f.remove(ctx, "alice")).To(Succeed(), "after %d writes", n)
				}
				Expect(orphans).To(BeNumerically(">", 0))
			})
		})
	}
})
