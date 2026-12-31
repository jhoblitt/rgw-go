//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// takenEarly is a lead by which a pass takes a change under way for one that
// stopped, and keeps its note.
const takenEarly = 3 * time.Minute

// settleBy is a settling pass by a gateway whose clock is lead ahead.
func (f *removalSite) settleBy(ctx context.Context, lead time.Duration) error {
	driver.SetClock(f.other, func() time.Time { return time.Now().Add(lead) })
	defer driver.SetClock(f.other, time.Now)
	return f.other.SettleListChangesForTest(ctx)
}

// stoppedCreation is a creation of the bucket n for bob that stopped, with its note
// there, at the first of its writes after which there says so.
func (f *removalSite) stoppedCreation(ctx context.Context, there func() bool) {
	GinkgoHelper()
	// A first bucket of bob's costs a write more, so every try is to be a later one.
	Expect(creates(ctx, f.s, bobOwner, "first")).To(Succeed())
	rec, err := f.s.GetBucketUncached(ctx, "", "first")
	Expect(err).NotTo(HaveOccurred())
	Expect(f.s.DeleteBucket(ctx, rec)).To(Succeed())
	for n := range 40 {
		f.dies(n, func() error { return creates(ctx, f.s, bobOwner, "n") })
		if there() {
			Expect(f.notes()).To(HaveLen(1))
			return
		}
		Expect(f.settleAhead(ctx)).To(Succeed())
	}
	Fail("no creation got that far")
}

// lateEntryPoint makes the bucket n of bob's, whose creation stopped before its
// entry point with its note there, and answers that entry point.
func (f *removalSite) lateEntryPoint(ctx context.Context) *cephstate.Object {
	GinkgoHelper()
	var ep *cephstate.Object
	f.stoppedCreation(ctx, func() bool {
		ep = f.c.Object(rookMetaPool, rookRoot, "n")
		return ep != nil
	})
	f.c.Remove(rookMetaPool, rookRoot, "n")
	return ep
}

// enableStored enables uid as the site holds it.
func (f *removalSite) enableStored(ctx context.Context, uid string) error {
	m := op.NewModifyUser()
	m.UID, m.Suspended = meta.UserID{ID: uid}, new(false)
	return f.run(ctx, f.other.Env(), m)
}

// putInto puts an object into the bucket name through another gateway.
func (f *removalSite) putInto(ctx context.Context, name, key string) error {
	rec, err := f.s.GetBucketUncached(ctx, "", name)
	if err != nil {
		return err
	}
	_, err = f.s.PutObject(ctx, rec, meta.ObjKey{Name: key}, strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(bobOwner), Size: 1})
	return err
}

// holds reports whether the bucket name is there with the object key.
func (f *removalSite) holds(ctx context.Context, name, key string) bool {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", name)
	if err != nil {
		Expect(err).To(MatchError(op.ErrNoSuchBucket))
		return false
	}
	st, err := f.other.StatObject(ctx, rec, meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	return st.Exists
}

// enders are the ways another gateway ends bob's creation of n that stopped.
var enders = map[string]func(ctx context.Context, f *removalSite) error{
	"a pass":                  func(ctx context.Context, f *removalSite) error { return f.settleBy(ctx, takenEarly) },
	"the removal of the user": func(ctx context.Context, f *removalSite) error { return f.remove(ctx, "bob") },
	"an unlink of the gone name": func(ctx context.Context, f *removalSite) error {
		return f.other.UnlinkGoneBucket(ctx, bobOwner, "", "n")
	},
}

var _ = Describe("a change of a bucket list that is taken for stopped", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for _, by := range slices.Sorted(maps.Keys(enders)) {
				end := enders[by]
				It("loses no object put into a bucket whose name comes at any op of its ending by "+by, func(ctx SpecContext) {
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						ep := f.lateEntryPoint(ctx)
						shards := len(f.c.Objects(rookIndexPool, ""))
						perr := error(op.ErrNoSuchBucket)
						more = f.atOp(n, func() { _ = end(ctx, f) }, func() { //nolint:errcheck // it may be refused, for the bucket is there
							f.c.Store(rookMetaPool, rookRoot, "n", ep)
							perr = f.putInto(ctx, "n", "o")
						})
						when := fmt.Sprintf("at op %d, the put answering %v", n, perr)
						settle(f.s)
						Expect(f.holds(ctx, "n", "o")).To(Equal(perr == nil), when)
						if perr == nil {
							// No note may be there to have it mended later, as of a creation by radosgw.
							Expect(f.c.Objects(rookIndexPool, "")).To(HaveLen(shards), when+", before anything is settled")
						}
						Expect(f.settleAhead(ctx)).To(Succeed(), when)
						Expect(f.holds(ctx, "n", "o")).To(Equal(perr == nil), when)
						if f.c.Object(rookMetaPool, rookRoot, "n") != nil {
							for _, key := range []string{"a", "b", "c", "d", "e", "f"} {
								Expect(f.putInto(ctx, "n", key)).To(Succeed(), when+", and its index is whole")
							}
						}
					}
				})

				It("has every index shard back when an object's was the last to be taken by "+by, func(ctx SpecContext) {
					f := newRemovalSite(ctx)
					ep := f.lateEntryPoint(ctx)
					shards := len(f.c.Objects(rookIndexPool, ""))
					var (
						put, last sync.Once
						at        string
						others    int
					)
					stop := f.c.Before(func(_ context.Context, o cephtap.Op) {
						put.Do(func() {
							f.c.Store(rookMetaPool, rookRoot, "n", ep)
							rec, err := f.s.GetBucketUncached(ctx, "", "n")
							Expect(err).NotTo(HaveOccurred())
							at, others = indexShardOID(rec, "o"), int(rec.Info.Layout.Current.Layout.Normal.NumShards)-1
							Expect(f.putInto(ctx, "n", "o")).To(Succeed())
							settle(f.s)
						})
						if o.OID == at {
							last.Do(func() {
								Eventually(func() int { return len(f.c.Objects(rookIndexPool, "")) }).WithTimeout(soon).Should(Equal(shards-others), "the other shards taken")
							})
						}
					}, cephtap.Has[*radosclient.RemoveStep], func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, ".dir.") })
					_ = end(ctx, f) //nolint:errcheck // it may be refused, for the bucket is there
					stop()
					Expect(others).To(BeNumerically(">", 0), "a shard to take, of several")
					Expect(f.c.Objects(rookIndexPool, "")).To(HaveLen(shards), "before anything is settled")
					Expect(f.holds(ctx, "n", "o")).To(BeTrue())
				})

				It("loses no object put into a bucket whose creation goes on twice at any op of its ending by "+by, func(ctx SpecContext) {
					type creator struct{}
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						held, named := make(chan struct{}), make(chan struct{})
						goOn, finish, made := make(chan struct{}), make(chan struct{}), make(chan error, 1)
						var stage atomic.Int64
						stop := f.c.Before(func(c context.Context, o cephtap.Op) {
							switch {
							case c.Value(creator{}) == nil:
							case stage.Load() == 0 && o.OID == "n" && o.Write != nil:
								stage.Store(1)
								close(held)
								<-goOn
							case stage.Load() == 1:
								stage.Store(2)
								close(named)
								<-finish
							}
						}, readsOrWrites)
						go func() { made <- creates(context.WithValue(ctx, creator{}, true), f.s, bobOwner, "n") }()
						Eventually(held).WithTimeout(soon).Should(BeClosed(), "the creation at its entry point")
						perr, ran := error(op.ErrNoSuchBucket), false
						goes := func() {
							ran = true
							close(goOn)
							Eventually(named).WithTimeout(soon).Should(BeClosed(), "the creation past its entry point")
							perr = f.putInto(ctx, "n", "o")
						}
						more = f.atOp(n, func() { _ = end(ctx, f) }, goes) //nolint:errcheck // as above
						if !ran {
							goes()
						}
						close(finish)
						cerr := <-made
						stop()
						settle(f.s)
						when := fmt.Sprintf("at op %d, the put answering %v and the creation %v", n, perr, cerr)
						if perr == nil {
							Expect(f.holds(ctx, "n", "o")).To(BeTrue(), when)
						}
						if cerr == nil {
							for _, key := range []string{"a", "b", "c", "d", "e", "f"} {
								Expect(f.putInto(ctx, "n", key)).To(Succeed(), when+", and its index is whole")
							}
						}
						f.settled(ctx, when)
					}
				})
			}

			It("loses no object of a bucket that had its name for a moment at any op of its ending", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					f := newRemovalSite(ctx)
					ep := f.lateEntryPoint(ctx)
					perr := error(op.ErrNoSuchBucket)
					more = f.atOp(n, func() { _ = f.settleBy(ctx, takenEarly) }, func() { //nolint:errcheck // it may find the bucket filled
						f.c.Store(rookMetaPool, rookRoot, "n", ep)
						perr = f.putInto(ctx, "n", "o")
						f.c.Remove(rookMetaPool, rookRoot, "n")
					})
					if perr != nil {
						continue
					}
					when := fmt.Sprintf("at op %d", n)
					settle(f.s)
					f.c.Store(rookMetaPool, rookRoot, "n", ep)
					Expect(f.settleAhead(ctx)).To(Succeed(), when)
					Expect(f.holds(ctx, "n", "o")).To(BeTrue(), when)
					Expect(f.putInto(ctx, "n", "p")).To(Succeed(), when)
				}
			})

			It("loses no object put into its bucket while it is made whole and the gateway that ends it goes on", func(ctx SpecContext) {
				type ender struct{}
				type mender struct{}
				for where, prefix := range map[string]string{"the index": ".dir.", "the instance": ".bucket.meta.n:"} {
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						ep := f.lateEntryPoint(ctx)
						shards := len(f.c.Objects(rookIndexPool, ""))
						taken, goOn, ended := make(chan struct{}), make(chan struct{}), make(chan error, 1)
						var ops atomic.Int64
						var once sync.Once
						perr := error(op.ErrNoSuchBucket)
						more = false
						stop := f.c.Before(func(c context.Context, o cephtap.Op) {
							switch {
							case c.Value(ender{}) != nil && strings.HasPrefix(o.OID, prefix) && cephtap.Has[*radosclient.RemoveStep](o) && !cephtap.Has[*radosclient.WriteFullStep](o):
								once.Do(func() { close(taken) })
								<-goOn
							case c.Value(mender{}) != nil && ops.Add(1) == int64(n):
								more = true
								perr = f.putInto(ctx, "n", "o")
								close(goOn)
								ended <- <-ended
							}
						}, readsOrWrites)
						go func() { ended <- f.other.UnlinkGoneBucket(context.WithValue(ctx, ender{}, true), bobOwner, "", "n") }()
						Eventually(taken).WithTimeout(soon).Should(BeClosed(), "the ending at its removals")
						f.c.Store(rookMetaPool, rookRoot, "n", ep)
						driver.SetClock(f.s, func() time.Time { return time.Now().Add(takenEarly) })
						serr := f.s.SettleListChangesForTest(context.WithValue(ctx, mender{}, true))
						driver.SetClock(f.s, time.Now)
						if !more {
							close(goOn)
						}
						eerr := <-ended
						stop()
						settle(f.s)
						when := fmt.Sprintf("held at %s, at op %d, the put answering %v, the pass %v and the ending %v", where, n, perr, serr, eerr)
						Expect(f.holds(ctx, "n", "o")).To(Equal(perr == nil), when)
						if _, err := f.other.GetBucketUncached(ctx, "", "n"); err == nil {
							Expect(f.c.Objects(rookIndexPool, "")).To(HaveLen(shards), when+", its index")
						}
						Expect(f.settleAhead(ctx)).To(Succeed(), when)
						Expect(f.holds(ctx, "n", "o")).To(Equal(perr == nil), when)
					}
				}
			})

			It("is noted again when it loses, however long after the pass", func(ctx SpecContext) {
				for outer, inner := range map[string]string{
					"a link to bob": "alice's unlink of b", "a chown to bob": "alice's unlink of b", "bob's creation of n": "alice's creation of n",
					"a rename to n for bob": "alice's unlink of b", "a rename to n": "bob's creation of n",
				} {
					for _, gap := range []int{1, 3} {
						for n, more := 1, true; more; n++ {
							f := newRemovalSite(ctx)
							f.create(ctx, 0)
							var ops atomic.Int64
							var inside atomic.Bool
							var oerr, ierr error
							stop := f.c.Before(func(context.Context, cephtap.Op) {
								if inside.Load() {
									return
								}
								at := ops.Add(1)
								inside.Store(true)
								switch at {
								case int64(n):
									ierr = listChanges[inner](ctx, f)
								case int64(n + gap):
									if err := f.settleAhead(ctx); err != nil {
										GinkgoWriter.Println("the pass inside answered", err)
									}
								}
								inside.Store(false)
							}, readsOrWrites)
							oerr = listChanges[outer](ctx, f)
							stop()
							more = ops.Load() >= int64(n)
							when := fmt.Sprintf("%s, with %s at op %d and a pass %d later: %v and %v", outer, inner, n, gap, oerr, ierr)
							wrong, _ := f.audit(ctx)
							Expect(wrong).To(BeEmpty(), when)
							f.settled(ctx, when)
						}
					}
				}
			})

			It("leaves no name in a list, when it is a rename that a pass has beaten, without waiting for another pass", func(ctx SpecContext) {
				beaten := 0
				for n, more := 1, true; more; n++ {
					f := newRemovalSite(ctx)
					f.create(ctx, 0)
					var err error
					more = f.atOp(n, func() { err = f.link(ctx, "bob", "b", "n") }, func() {
						Expect(f.settleBy(ctx, takenEarly)).To(Or(Succeed(), MatchError(op.ErrConcurrentModification)))
					})
					if err == nil || f.c.Object(rookMetaPool, rookRoot, "n") != nil {
						continue
					}
					Expect(err).To(MatchError(op.ErrConcurrentModification), "at op %d", n)
					Expect(f.listing("n")).To(BeEmpty(), "at op %d", n)
					beaten++
				}
				Expect(beaten).To(BeNumerically(">", 0))
			})

			It("keeps its note for ten minutes, for a gateway that dies after the pass", func(ctx SpecContext) {
				for outer, inner := range map[string]string{
					"a link to bob": "alice's unlink of b", "a chown to bob": "alice's unlink of b", "bob's creation of n": "alice's creation of n",
				} {
					for _, writes := range []int{0, 1, 2} {
						for n, more := 1, true; more; n++ {
							f := newRemovalSite(ctx)
							f.create(ctx, 0)
							more = f.atOp(n, func() {
								if err := listChanges[outer](ctx, f); err != nil {
									GinkgoWriter.Println("the change answered", err)
								}
							}, func() {
								if err := listChanges[inner](ctx, f); err != nil {
									GinkgoWriter.Println("the change inside answered", err)
								}
								Expect(f.settleBy(ctx, takenEarly)).To(Or(Succeed(), MatchError(op.ErrConcurrentModification)))
								f.stopNow(writes)
							})
							if more {
								GinkgoWriter.Println(f.dead.Hits(), "writes refused")
								f.goOn()
							}
							left := f.c.Objects(rookIndexPool, "")
							if len(f.c.Objects(rookMetaPool, rookRoot)) == 0 && len(left) > 0 {
								continue
							}
							f.settled(ctx, fmt.Sprintf("%s, with %s and a pass at op %d, then %d writes", outer, inner, n, writes), "an index without an instance")
						}
					}
				}
			})

			It("leaves no bucket of a suspended user open, at whichever write it stopped", func(ctx SpecContext) {
				for _, what := range []string{"bob's creation of n", "a link to bob", "a chown to bob", "a rename to n for bob"} {
					for n, more := 0, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						Expect(f.suspendStored(ctx, "bob")).To(Succeed())
						more = f.dies(n, func() error { return listChanges[what](ctx, f) })
						when := fmt.Sprintf("%s stopped after %d writes", what, n)
						Expect(f.settleAhead(ctx)).To(Succeed(), when)
						for _, name := range []string{"b", "n"} {
							rec, err := f.other.GetBucketUncached(ctx, "", name)
							if err != nil {
								Expect(err).To(MatchError(op.ErrNoSuchBucket), when)
								continue
							}
							shut := rec.Info.Flags&meta.BucketSuspended != 0
							Expect(shut).To(Equal(rec.Info.Owner.String() == "bob"), when+", bucket "+name)
						}
					}
				}
			})

			It("is settled though the clock of its gateway was ahead", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.create(ctx, 0)
				ahead := func() time.Time { return time.Now().Add(30 * time.Minute) }
				driver.SetClock(f.s, ahead)
				for n := 0; len(f.listing("n")) == 0; n++ {
					Expect(n).To(BeNumerically("<", 40))
					f.dies(n, func() error { return creates(ctx, f.s, bobOwner, "n") })
				}
				driver.SetClock(f.s, time.Now)
				Expect(f.notes()).NotTo(BeEmpty())
				Expect(f.settleBy(ctx, 0)).To(Succeed())
				Expect(f.listing("n")).To(BeEmpty())
				Expect(f.notes()).To(BeEmpty())
			})

			It("is carried on when it gives a bucket without a name to a user by its id", func(ctx SpecContext) {
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					b := f.create(ctx, 0).Info.Bucket
					f.c.Remove(rookMetaPool, rookRoot, "b")
					rec, err := f.s.GetBucketInstanceUncached(ctx, b)
					Expect(err).NotTo(HaveOccurred())
					more = f.dies(n, func() error { return f.s.ChangeBucketOwner(ctx, rec, bobOwner, "bob", nil) })
					when := fmt.Sprintf("after %d writes", n)
					Expect(f.settleAhead(ctx)).To(Succeed(), when)
					Expect(f.notes()).To(BeEmpty(), when)
					rec, err = f.s.GetBucketInstanceUncached(ctx, b)
					Expect(err).NotTo(HaveOccurred(), when)
					if rec.Info.Owner.String() != "bob" {
						Expect(f.listing("b")).To(Equal([]string{"alice"}), when)
						continue
					}
					named, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred(), when)
					Expect(named.Info.Bucket.ID).To(Equal(b.ID), when)
					Expect(f.listing("b")).To(Equal([]string{"bob"}), when)
				}
			})

			It("lists no bucket that was unlinked since", func(ctx SpecContext) {
				unlinked := 0
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					f.create(ctx, 0)
					more = f.dies(n, func() error { return f.link(ctx, "bob", "b", "") })
					rec, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					if rec.EntryPoint.Owner.String() != "bob" {
						continue
					}
					Expect(f.other.UnlinkBucketOwner(ctx, rec, bobOwner)).To(Succeed())
					Expect(f.settleAhead(ctx)).To(Succeed())
					Expect(f.listing("b")).NotTo(ContainElement("bob"), "after %d writes", n)
					unlinked++
				}
				Expect(unlinked).To(BeNumerically(">", 1))
			})

			It("loses an entry point that came once the instance had been taken", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				ep := f.lateEntryPoint(ctx)
				before := len(f.c.Objects(rookIndexPool, ""))
				Expect(f.settleBy(ctx, takenEarly)).To(Succeed())
				Expect(f.c.Objects(rookMetaPool, rookRoot)).To(BeEmpty())
				Expect(f.c.Objects(rookIndexPool, "")).To(HaveLen(before-11), "the shards of the creation")
				f.c.Store(rookMetaPool, rookRoot, "n", ep)
				f.settled(ctx, "after the entry point", "an index without an instance") // of the tries before it
				Expect(f.c.Objects(rookMetaPool, rookRoot)).To(BeEmpty())
				Expect(creates(ctx, f.s, aliceOwner, "n")).To(Succeed())
			})

			It("has the way out docs/differences.md gives, when it is a rename whose bucket was changed by one of its names since", func(ctx SpecContext) {
				setting := func(ctx context.Context, f *removalSite, name string) error {
					rec, err := f.other.GetBucketUncached(ctx, "", name)
					if err != nil {
						return err
					}
					return f.other.PutBucketAttrs(ctx, rec, map[string][]byte{tags.Attr: []byte("t")}, nil)
				}
				for what, c := range map[string]struct {
					change, alike, after func(ctx context.Context, f *removalSite) error
				}{
					"suspended": {
						change: func(ctx context.Context, f *removalSite) error { return f.suspendStored(ctx, "bob") },
						alike:  func(ctx context.Context, f *removalSite) error { return f.enableStored(ctx, "bob") },
						after:  func(ctx context.Context, f *removalSite) error { return f.suspendStored(ctx, "bob") },
					},
					"tagged": {
						change: func(ctx context.Context, f *removalSite) error { return setting(ctx, f, "n") },
						alike:  func(ctx context.Context, f *removalSite) error { return setting(ctx, f, "b") },
						after:  func(context.Context, *removalSite) error { return nil },
					},
				} {
					refused := 0
					for n, more := 0, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						more = f.dies(n, func() error { return f.link(ctx, "bob", "b", "n") })
						when := fmt.Sprintf("%s after %d writes", what, n)
						if err := c.change(ctx, f); err != nil {
							Expect(err).To(MatchError(op.ErrNoSuchBucket), when)
							continue
						}
						if err := f.settleBy(ctx, takenEarly); err == nil {
							continue
						}
						refused++
						Expect(f.link(ctx, "bob", "b", "n")).To(MatchError(ContainSubstring("set them alike by both names")), when)
						Expect(c.alike(ctx, f)).To(Succeed(), when)
						Expect(f.link(ctx, "bob", "b", "n")).To(Succeed(), when)
						Expect(c.after(ctx, f)).To(Succeed(), when)
						f.settled(ctx, when)
						rec, err := f.other.GetBucketUncached(ctx, "", "n")
						Expect(err).NotTo(HaveOccurred(), when)
						Expect(rec.Info.Owner.String()).To(Equal("bob"), when)
						Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil(), when)
					}
					Expect(refused).To(BeNumerically(">", 0), what)
				}
			})

			It("does not hold back the removal of its user", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.stoppedCreation(ctx, func() bool { return len(f.listing("n")) > 0 })
				Expect(driver.RefuseHeldForTest(f.other, ctx, meta.UserID{ID: "bob"})).To(Succeed())
				Expect(f.c.Objects(rookMetaPool, rookRoot)).To(BeEmpty())
			})
		})
	}
})

var _ = Describe("an owner's bucket list beside the bucket's records", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			It("has the bucket when a metadata put has given it its name, at whichever write that stopped", func(ctx SpecContext) {
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					f.create(ctx, 0)
					doc, err := f.s.Get(ctx, "bucket", "b")
					Expect(err).NotTo(HaveOccurred())
					f.c.Remove(rookMetaPool, rookRoot, "b")
					f.unlist(aliceOwner, "b")
					more = f.dies(n, func() error { return f.other.Put(ctx, "bucket", "b", doc, op.PutMetadataOptions{}) })
					if f.c.Object(rookMetaPool, rookRoot, "b") != nil {
						Expect(f.listing("b")).To(Equal([]string{"alice"}), "after %d writes", n)
					}
				}
			})

			It("keeps an entry that one of the two records gives its owner", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				rec := f.create(ctx, 0)
				rec.Info.Owner = bobOwner
				Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
				b := rec.Info.Bucket
				Expect(f.s.LinkBucketForTest(ctx, bobOwner, b)).To(Succeed())
				Expect(driver.DropEntryForTest(f.s, ctx, aliceOwner, b)).To(Succeed())
				Expect(f.listing("b")).To(Equal([]string{"alice", "bob"}), "the entry point is alice's")
				Expect(driver.DropEntryForTest(f.s, ctx, bobOwner, b)).To(Succeed())
				Expect(f.listing("b")).To(Equal([]string{"alice", "bob"}), "the instance is bob's")
			})

			It("has the bucket of a delete that failed, with an unlink of the gone name around its return that stops at any write", func(ctx SpecContext) {
				for writes := range 4 {
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						rec := f.create(ctx, 0)
						held, goOn, gone := make(chan struct{}), make(chan struct{}), make(chan error, 1)
						var taken atomic.Bool
						var refused *cephtap.Arm
						f.c.Before(func(context.Context, cephtap.Op) {
							if f.c.Object(rookMetaPool, rookRoot, "b") != nil || taken.Swap(true) {
								return
							}
							close(held)
							<-goOn
							refused = f.c.On(cephtap.Writes, f.c.At(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).MayTakeNone().Refuse(cephtap.EIO)
						}, cephtap.Writes, f.c.At(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()))
						go func() { gone <- f.s.DeleteBucket(ctx, rec) }()
						Eventually(held).WithTimeout(soon).Should(BeClosed(), "the delete past the entry point")
						back := false
						var derr error
						comes := func() {
							back = true
							close(goOn)
							derr = <-gone
							f.stopNow(writes)
						}
						var uerr error
						more = f.atOp(n, func() { uerr = f.other.UnlinkGoneBucket(ctx, aliceOwner, "", "b") }, comes)
						if !back {
							comes()
						}
						GinkgoWriter.Println(f.dead.Hits(), "writes refused")
						f.goOn()
						when := fmt.Sprintf("at op %d, and %d writes after it, the unlink answering %v and the delete %v", n, writes, uerr, derr)
						Expect(derr).To(HaveOccurred(), when)
						Expect(refused.Hits()).To(BeNumerically("==", 1), when)
						Expect(f.c.Object(rookMetaPool, rookRoot, "b")).NotTo(BeNil(), when)
						Expect(f.listing("b")).To(Equal([]string{"alice"}), when)
					}
				}
			})

			It("takes no second bucket of an owner without a list whose limit is one", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					w := newLimitWorld(ctx, false, 1)
					var err, ierr error
					more = w.atOp(n, func() { err = w.create(ctx, w.s, "first") }, func() { ierr = w.create(ctx, w.other, "second") })
					when := fmt.Sprintf("at op %d, after %v and %v", n, err, ierr)
					Expect(w.listed(ctx)).To(HaveLen(1), when)
					for _, e := range []error{err, ierr} {
						Expect(e).To(Or(BeNil(), MatchError(op.ErrTooManyBuckets)), when)
					}
				}
			})
		})
	}
})
