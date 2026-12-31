//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// settleAfter is a clock's lead by which every note is old enough to settle.
const settleAfter = 11 * time.Minute

// creates is the CreateBucket of name for owner through st.
func creates(ctx context.Context, st *driver.Store, owner meta.Owner, name string) error {
	_, err := st.CreateBucket(ctx, op.CreateBucketParams{
		Name: name, Owner: owner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: attrsWithACL(owner), Exclusive: true,
	})
	return err
}

// settleAhead is a settling pass, and an unlink of n as gone from both users'
// lists, by a gateway whose clock is ahead.
func (f *removalSite) settleAhead(ctx context.Context) error {
	now := func() time.Time { return time.Now().Add(time.Duration(f.ahead.Load())) }
	driver.SetClock(f.other, func() time.Time { return now().Add(settleAfter) })
	defer driver.SetClock(f.other, now)
	return f.other.SettleListChangesForTest(ctx)
}

// newApartSite is newRemovalSite whose other gateway has a connection of its own,
// from which it takes the ids of the buckets it makes.
func newApartSite(ctx context.Context) *removalSite {
	GinkgoHelper()
	f := newRemovalSite(ctx)
	f.other = f.c.gateway(ctx, nil).Store.Store
	driver.SetClock(f.other, func() time.Time { return time.Now().Add(time.Duration(f.ahead.Load())) })
	return f
}

// suspendStored suspends uid as the site holds it, where suspend seeds uid first.
func (f *removalSite) suspendStored(ctx context.Context, uid string) error {
	on := true
	m := op.NewModifyUser()
	m.UID, m.Suspended = meta.UserID{ID: uid}, &on
	return f.run(ctx, f.other.Env(), m)
}

// listChanges are what writes a bucket's records and lists, over alice's b.
var listChanges = map[string]func(ctx context.Context, f *removalSite) error{
	"bob's creation of n":   func(ctx context.Context, f *removalSite) error { return creates(ctx, f.s, bobOwner, "n") },
	"bob's other creation":  func(ctx context.Context, f *removalSite) error { return creates(ctx, f.other, bobOwner, "n") },
	"alice's creation of n": func(ctx context.Context, f *removalSite) error { return creates(ctx, f.s, aliceOwner, "n") },
	"a rename to n for bob": func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "n") },
	"a rename to n":         func(ctx context.Context, f *removalSite) error { return f.link(ctx, "alice", "b", "n") },
	"a link to bob":         func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "") },
	"another link to bob":   func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "") },
	"a link back to alice":  func(ctx context.Context, f *removalSite) error { return f.link(ctx, "alice", "b", "") },
	"a link to carol":       func(ctx context.Context, f *removalSite) error { return f.link(ctx, "carol", "b", "") },
	"a chown to bob": func(ctx context.Context, f *removalSite) error {
		rec, err := f.other.GetBucketUncached(ctx, "", "b")
		if err != nil {
			return err
		}
		return f.other.ChownBucket(ctx, rec, bobOwner, "bob")
	},
	"the unlink of a gone n": func(ctx context.Context, f *removalSite) error {
		return f.other.UnlinkGoneBucket(ctx, bobOwner, "", "n")
	},
	"alice's creation of b": func(ctx context.Context, f *removalSite) error { return creates(ctx, f.s, aliceOwner, "b") },
	"alice's unlink of b": func(ctx context.Context, f *removalSite) error {
		rec, err := f.other.GetBucketUncached(ctx, "", "b")
		if err != nil {
			return err
		}
		return f.other.UnlinkBucketOwner(ctx, rec, aliceOwner)
	},
	"the delete of b": func(ctx context.Context, f *removalSite) error {
		rec, err := f.other.GetBucketUncached(ctx, "", "b")
		if err != nil {
			return err
		}
		return f.other.DeleteBucket(ctx, rec)
	},
	"a fast clock's pass": func(ctx context.Context, f *removalSite) error { return f.settleAhead(ctx) },
	"bob's suspension":    func(ctx context.Context, f *removalSite) error { return f.suspendStored(ctx, "bob") },
}

// audit compares every record of the site's buckets. wrong is what must never be:
// a bucket that can be used and is in no list, or not in its owner's, or is open
// though its owner is suspended. left is what a stopped change may leave until it
// is settled.
func (f *removalSite) audit(ctx context.Context) (wrong, left []string) {
	GinkgoHelper()
	settle(f.s)
	settle(f.other)
	objs := f.c.Objects(rookMetaPool, rookRoot)
	lists := map[string]map[string]string{}
	for _, o := range []meta.Owner{aliceOwner, bobOwner, carolOwner} {
		ents, _, _, err := f.other.ListUserBuckets(ctx, o, "", 1000)
		Expect(err).NotTo(HaveOccurred())
		lists[o.String()] = map[string]string{}
		for i := range ents {
			lists[o.String()][ents[i].Bucket.Name] = ents[i].Bucket.ID
		}
	}
	names, ids := map[string]meta.BucketEntryPoint{}, map[string]bool{}
	for oid := range objs {
		if inst, is := strings.CutPrefix(oid, ".bucket.meta."); is {
			_, id, _ := strings.Cut(inst, ":")
			ids[id] = true
			continue
		}
		ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", oid)
		Expect(err).NotTo(HaveOccurred())
		names[oid] = ep
		rec, err := f.other.GetBucketInstanceUncached(ctx, ep.Bucket)
		if err != nil {
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			left = append(left, oid+" names an instance that is not there")
			continue
		}
		owner := rec.Info.Owner
		if owner.String() != ep.Owner.String() {
			left = append(left, oid+"'s records name two owners")
		}
		if _, listed := lists[owner.String()][oid]; !listed && ep.Linked {
			if _, there := lists[ep.Owner.String()][oid]; there {
				left = append(left, fmt.Sprintf("%s's %s is in the old owner's list alone", owner, oid))
			} else {
				wrong = append(wrong, fmt.Sprintf("%s's %s is in no list", owner, oid))
			}
		}
		u, err := f.other.GetUserUncached(ctx, *owner.User)
		Expect(err).NotTo(HaveOccurred())
		if u.Info.Suspended != 0 && rec.Info.Flags&meta.BucketSuspended == 0 {
			if owner.String() == ep.Owner.String() {
				wrong = append(wrong, oid+" is open though its owner is suspended")
			} else {
				left = append(left, oid+" is open though its new owner is suspended")
			}
		}
	}
	for owner, l := range lists {
		for name, id := range l {
			ep, there := names[name]
			if !there || ep.Owner.String() != owner || ep.Bucket.ID != id {
				left = append(left, fmt.Sprintf("%s's list names %s wrongly", owner, name))
			}
		}
	}
	for oid := range objs {
		inst, is := strings.CutPrefix(oid, ".bucket.meta.")
		name, id, _ := strings.Cut(inst, ":")
		if is && names[name].Bucket.ID != id {
			left = append(left, "an instance of "+name+" without a name")
		}
	}
	for _, oid := range objectNames(f.c, rookIndexPool, "") {
		id := oid[len(".dir."):strings.LastIndex(oid, ".")]
		if !ids[id] {
			left = append(left, "an index without an instance")
		}
	}
	slices.Sort(left)
	return wrong, slices.Compact(left)
}

// notes are the notes of changes that nobody has settled.
func (f *removalSite) notes() []string {
	GinkgoHelper()
	o := f.c.Object(rookMetaPool, rookRoot+radosclient.ListChangeNSSuffix, "list-changes")
	if o == nil {
		return nil
	}
	return slices.Collect(maps.Keys(o.Omap))
}

// settled checks that one pass after the wait leaves the records and the lists in
// agreement but for what is but, and no note.
func (f *removalSite) settled(ctx context.Context, when string, but ...string) {
	GinkgoHelper()
	Expect(f.settleAhead(ctx)).To(Succeed(), when)
	wrong, left := f.audit(ctx)
	Expect(wrong).To(BeEmpty(), when)
	left = slices.DeleteFunc(left, func(l string) bool { return slices.Contains(but, l) })
	Expect(left).To(BeEmpty(), when)
	Expect(f.notes()).To(BeEmpty(), when)
}

var _ = Describe("the bucket lists and the records", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for outer, inners := range map[string][]string{
				"bob's creation of n": {
					"bob's other creation", "alice's creation of n", "a rename to n for bob", "a rename to n",
					"the unlink of a gone n", "a fast clock's pass", "bob's suspension",
				},
				"a rename to n for bob": {
					"bob's creation of n", "alice's creation of n", "a link to bob", "a link to carol",
					"the unlink of a gone n", "a fast clock's pass", "bob's suspension", "alice's unlink of b", "the delete of b",
				},
				"alice's creation of b": {
					"a link to bob", "a chown to bob", "a rename to n", "a rename to n for bob", "alice's unlink of b", "the delete of b", "a fast clock's pass",
				},
				"a link to bob":  {"a link back to alice", "alice's unlink of b", "the delete of b", "another link to bob", "a link to carol", "a chown to bob", "a rename to n for bob", "a fast clock's pass", "bob's suspension"},
				"a chown to bob": {"a link back to alice", "alice's unlink of b", "the delete of b", "a link to bob", "a link to carol", "a rename to n", "a fast clock's pass", "bob's suspension"},
			} {
				for _, inner := range inners {
					It(fmt.Sprintf("agree after %s, with %s whole at any op of it", outer, inner), func(ctx SpecContext) {
						site := newRemovalSite
						if inner == "bob's other creation" {
							site = newApartSite
						}
						for n, more := 1, true; more; n++ {
							f := site(ctx)
							f.create(ctx, 0)
							var oerr, ierr error
							more = f.atOp(n, func() { oerr = listChanges[outer](ctx, f) }, func() { ierr = listChanges[inner](ctx, f) })
							when := fmt.Sprintf("at op %d, after %v and %v", n, oerr, ierr)
							wrong, _ := f.audit(ctx)
							Expect(wrong).To(BeEmpty(), when)
							f.settled(ctx, when)
						}
					})
				}
			}

			for _, what := range []string{"bob's creation of n", "a rename to n for bob", "a rename to n", "a link to bob", "a chown to bob"} {
				It(fmt.Sprintf("agree once %s that stopped at any write is settled, and have no bucket unlisted before", what), func(ctx SpecContext) {
					for n, more := 0, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						more = f.dies(n, func() error { return listChanges[what](ctx, f) })
						when := fmt.Sprintf("after %d writes", n)
						wrong, _ := f.audit(ctx)
						Expect(wrong).To(BeEmpty(), when)
						if what == "bob's creation of n" && more && len(f.c.Objects(rookMetaPool, rookRoot)) == 2 {
							// It had made shards of the index alone, which nothing names, as
							// radosgw's leaves them too.
							f.settled(ctx, when, "an index without an instance")
							continue
						}
						f.settled(ctx, when)
					}
				})
			}

			It("agree after two creations at once over the entry of a bucket that is gone", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					f := newApartSite(ctx)
					Expect(f.other.LinkBucketForTest(ctx, bobOwner, meta.BucketID{Name: "n", ID: "gone", Marker: "gone"})).To(Succeed())
					var oerr, ierr error
					more = f.atOp(n, func() { oerr = creates(ctx, f.s, bobOwner, "n") }, func() { ierr = creates(ctx, f.other, bobOwner, "n") })
					when := fmt.Sprintf("at op %d, after %v and %v", n, oerr, ierr)
					wrong, _ := f.audit(ctx)
					Expect(wrong).To(BeEmpty(), when)
					f.settled(ctx, when)
				}
			})

			It("agree, and the creation succeeds, when one taken for stopped goes on at any op of its ending", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					f := newRemovalSite(ctx)
					held, goOn, made := make(chan struct{}), make(chan struct{}), make(chan error, 1)
					var writes atomic.Int64
					f.c.Before(func(context.Context, cephtap.Op) {
						if writes.Add(1) == 1 {
							close(held)
							<-goOn
						}
					}, cephtap.Writes, f.c.At(rookMetaPool, rookRoot, "n"))
					go func() { made <- creates(ctx, f.s, bobOwner, "n") }()
					Eventually(held).WithTimeout(soon).Should(BeClosed(), "the creation at its entry point")
					resumed := false
					var cerr error
					resume := func() {
						resumed = true
						close(goOn)
						cerr = <-made
					}
					more = f.atOp(n, func() { Expect(f.settleAhead(ctx)).To(Or(Succeed(), MatchError(op.ErrConcurrentModification))) }, resume)
					if !resumed {
						resume()
					}
					when := fmt.Sprintf("at op %d", n)
					Expect(cerr).NotTo(HaveOccurred(), when)
					rec, err := f.other.GetBucketUncached(ctx, "", "n")
					Expect(err).NotTo(HaveOccurred(), when)
					Expect(rec.Info.Owner.String()).To(Equal("bob"), when)
					wrong, _ := f.audit(ctx)
					Expect(wrong).To(BeEmpty(), when)
					f.settled(ctx, when)
				}
			})

			It("agree after a link by the bucket's id, beside the unlink of its missing name as gone", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					f := newRemovalSite(ctx)
					b := f.create(ctx, 0).Info.Bucket
					f.c.Remove(rookMetaPool, rookRoot, "b")
					rec, err := f.s.GetBucketInstanceUncached(ctx, b)
					Expect(err).NotTo(HaveOccurred())
					var lerr, uerr error
					more = f.atOp(n, func() { lerr = f.s.ChangeBucketOwner(ctx, rec, bobOwner, "bob", nil) },
						func() { uerr = f.other.UnlinkGoneBucket(ctx, bobOwner, "", "b") })
					when := fmt.Sprintf("at op %d, after %v and %v", n, lerr, uerr)
					// The bucket had no name before, and has none after a refused link.
					if _, err := f.other.GetBucketUncached(ctx, "", "b"); err != nil {
						Expect(err).To(MatchError(op.ErrNoSuchBucket), when)
						Expect(lerr).To(HaveOccurred(), when)
						continue
					}
					wrong, _ := f.audit(ctx)
					Expect(wrong).To(BeEmpty(), when)
					f.settled(ctx, when)
				}
			})

			It("name the bucket that is there throughout, when a creation finds a stale entry and another is whole before it writes over it", func(ctx SpecContext) {
				f := newApartSite(ctx)
				Expect(f.other.LinkBucketForTest(ctx, bobOwner, meta.BucketID{Name: "n", ID: "gone", Marker: "gone"})).To(Succeed())
				pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
				list := f.c.At(pool.Name, pool.NS, oid)
				writes, made := 0, ""
				f.c.Before(func(ctx context.Context, _ cephtap.Op) {
					if writes++; writes != 2 {
						return
					}
					Expect(creates(ctx, f.other, bobOwner, "n")).To(Succeed())
					rec, err := f.other.GetBucketUncached(ctx, "", "n")
					Expect(err).NotTo(HaveOccurred())
					made = rec.Info.Bucket.ID
				}, cephtap.Writes, list)
				var named []string
				f.c.After(func(ctx context.Context, _ cephtap.Op) {
					if made == "" {
						return
					}
					ents, _, _, err := f.other.ListUserBuckets(ctx, bobOwner, "", 10)
					Expect(err).NotTo(HaveOccurred())
					for i := range ents {
						named = append(named, ents[i].Bucket.ID)
					}
				}, cephtap.Writes, list)
				Expect(creates(ctx, f.s, bobOwner, "n")).To(Or(Succeed(), MatchError(op.ErrBucketAlreadyExists)))
				Expect(made).NotTo(BeEmpty())
				Expect(named).To(HaveEach(made))
			})

			It("agree when the bucket of the stale entry a creation wrote over is linked to another user before the creation loses", func(ctx SpecContext) {
				f := newApartSite(ctx)
				b := f.create(ctx, 0).Info.Bucket
				f.c.Remove(rookMetaPool, rookRoot, "b")
				f.c.On(cephtap.Writes, f.c.At(rookMetaPool, rookRoot, "b")).Before(func(ctx context.Context, _ cephtap.Op) {
					rec, err := f.other.GetBucketInstanceUncached(ctx, b)
					Expect(err).NotTo(HaveOccurred())
					Expect(f.other.ChangeBucketOwner(ctx, rec, bobOwner, "bob", nil)).To(Succeed())
				}).Send()
				Expect(creates(ctx, f.s, aliceOwner, "b")).To(MatchError(op.ErrBucketAlreadyExists))
				rec, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Bucket.ID).To(Equal(b.ID))
				Expect(rec.Info.Owner.String()).To(Equal("bob"))
				wrong, left := f.audit(ctx)
				Expect(wrong).To(BeEmpty())
				Expect(left).To(BeEmpty())
				ents, _, _, err := f.other.ListUserBuckets(ctx, aliceOwner, "", 10)
				Expect(err).NotTo(HaveOccurred())
				Expect(ents).To(BeEmpty(), "alice's list")
			})

			It("agree when an operator links the bucket of a creation, by its id, before its entry point is refused", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.c.On(cephtap.Writes, f.c.At(rookMetaPool, rookRoot, "n")).Before(func(ctx context.Context, _ cephtap.Op) {
					for oid := range f.c.Objects(rookMetaPool, rookRoot) {
						if id, is := strings.CutPrefix(oid, ".bucket.meta.n:"); is {
							rec, err := f.other.GetBucketInstanceUncached(ctx, meta.BucketID{Name: "n", ID: id, Marker: id})
							Expect(err).NotTo(HaveOccurred())
							Expect(f.other.ChangeBucketOwner(ctx, rec, bobOwner, "bob", nil)).To(Succeed())
						}
					}
				}).Refuse(cephtap.EIO)
				Expect(creates(ctx, f.s, bobOwner, "n")).NotTo(Succeed())
				rec, err := f.other.GetBucketUncached(ctx, "", "n")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Owner.String()).To(Equal("bob"))
				wrong, _ := f.audit(ctx)
				Expect(wrong).To(BeEmpty())
			})

			It("agree after an unlink from bob beside the link of the bucket to him", func(ctx SpecContext) {
				link := func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "") }
				unlink := func(ctx context.Context, f *removalSite) error {
					rec, err := f.s.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					return f.s.UnlinkBucketOwner(ctx, rec, bobOwner)
				}
				for _, unlinkFirst := range []bool{false, true} {
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						var lerr, uerr error
						l, u := func() { lerr = link(ctx, f) }, func() { uerr = unlink(ctx, f) }
						if unlinkFirst {
							more = f.atOp(n, u, l)
						} else {
							more = f.atOp(n, l, u)
						}
						when := fmt.Sprintf("at op %d, unlink first %t, after %v and %v", n, unlinkFirst, lerr, uerr)
						ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", "b")
						Expect(err).NotTo(HaveOccurred())
						if uerr == nil && !ep.Linked {
							Expect(lerr).NotTo(HaveOccurred(), when) // the unlink of a bucket bob had
							continue
						}
						wrong, _ := f.audit(ctx)
						Expect(wrong).To(BeEmpty(), when)
						f.settled(ctx, when)
					}
				}
			})

			It("are settled by a gateway's worker within three minutes of a creation that stopped, and not before two", func(ctx SpecContext) {
				var f *removalSite
				for n := 0; ; n++ {
					f = newRemovalSite(ctx)
					Expect(f.dies(n, func() error { return creates(ctx, f.s, bobOwner, "n") })).To(BeTrue(), "no creation stopped with its bucket listed")
					if slices.Equal(f.listing("n"), []string{"bob"}) {
						break
					}
				}
				Expect(f.c.Object(rookMetaPool, rookRoot, "n")).To(BeNil())
				clock := newFakeClock(time.Now())
				driver.SetClock(f.other, clock.Now)
				f.other.SetTickerForTest(clock.NewTicker)
				passes := f.c.Record(cephtap.Reads, f.c.At(rookMetaPool, rookRoot+radosclient.ListChangeNSSuffix, "list-changes"))
				run, stop := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() { done <- f.other.RunListChangesForTest(run) }()
				Eventually(clock.Periods).WithTimeout(soon).Should(Equal([]time.Duration{time.Minute}))
				clock.Advance(time.Minute)
				Eventually(passes.Ops).WithTimeout(soon).Should(HaveLen(1))
				clock.Advance(59 * time.Second)
				Consistently(func() []string { return f.listing("n") }).WithTimeout(200 * time.Millisecond).Should(Equal([]string{"bob"}))
				clock.Advance(time.Minute)
				Eventually(func() []string { return f.listing("n") }).WithTimeout(soon).Should(BeEmpty())
				// The note stays until it is ten minutes old.
				clock.Advance(6 * time.Minute)
				Eventually(func() int { return len(passes.Ops()) }).WithTimeout(soon).Should(BeNumerically(">=", 3))
				Consistently(f.notes).WithTimeout(200 * time.Millisecond).Should(HaveLen(1))
				clock.Advance(2 * time.Minute)
				Eventually(f.notes).WithTimeout(soon).Should(BeEmpty())
				stop()
				Eventually(done).WithTimeout(soon).Should(Receive(BeNil()))
				Expect(f.listing("n")).To(BeEmpty())
				wrong, left := f.audit(ctx)
				Expect(wrong).To(BeEmpty())
				Expect(left).To(BeEmpty())
			})

			It("keep a note that cannot be settled for an hour, and then give it up in the log", func(ctx SpecContext) {
				var f *removalSite
				for n := 0; ; n++ {
					f = newRemovalSite(ctx)
					f.create(ctx, 0)
					Expect(f.dies(n, func() error { return f.link(ctx, "bob", "b", "") })).To(BeTrue(), "no link stopped between the records")
					if instance, ep, _ := f.owners(ctx); instance == "bob" && ep == "alice" {
						break
					}
				}
				f.c.Edit(rookMetaPool, rookRoot, "b", func(o *cephstate.Object) { o.Data = []byte("x") })
				Expect(f.settleAhead(ctx)).NotTo(Succeed())
				Expect(f.notes()).To(HaveLen(1))
				f.ahead.Add(int64(time.Hour))
				Expect(f.settleAhead(ctx)).To(Succeed())
				Expect(f.notes()).To(BeEmpty())
				Expect(f.logs.String()).To(ContainSubstring("giving up on a stopped change of a bucket's owner or name"))
			})
		})
	}
})
