//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// limitWorld is an owner who may have limit buckets, and holds as many of them
// as fill made.
type limitWorld struct {
	*removalSite
	owner meta.Owner
	limit int32
}

// newLimitWorld is bob's, or with inAccount his account's. Its two gateways have
// a connection each, from which each takes the ids of the buckets it makes.
func newLimitWorld(ctx context.Context, inAccount bool, limit int32) *limitWorld {
	GinkgoHelper()
	w := &limitWorld{removalSite: newRemovalSite(ctx), owner: bobOwner, limit: limit}
	w.other = w.c.gateway(ctx, nil).Store.Store
	driver.SetClock(w.other, func() time.Time { return time.Now().Add(time.Duration(w.ahead.Load())) })
	if inAccount {
		w.owner = meta.AccountOwner(movedTo)
		w.createAccount(ctx)
	}
	return w
}

// create is the CreateBucket of name through st.
func (w *limitWorld) create(ctx context.Context, st *driver.Store, name string) error {
	env := st.Env()
	env.Authz, env.Metrics = op.OwnerOnly{}, op.NopMetrics{}
	u := meta.NewUserInfo()
	u.UserID = *bobOwner.User
	id := op.Identity{User: &u, Owner: w.owner, OpMask: op.OpTypeAll}
	if w.owner.User == nil {
		u.AccountID = w.owner.Account
		id.Account = &meta.AccountInfo{ID: w.owner.Account, MaxBuckets: w.limit}
	} else {
		u.MaxBuckets = w.limit
	}
	return op.Run(ctx, &op.CreateBucket{ACL: acl.DefaultPolicy(w.owner, "Bob")}, &op.Request{Env: env, Identity: id, Bucket: name})
}

func (w *limitWorld) listed(ctx context.Context) []string {
	GinkgoHelper()
	ents, _, _, err := w.other.ListUserBuckets(ctx, w.owner, "", 1000)
	Expect(err).NotTo(HaveOccurred())
	names := []string{}
	for i := range ents {
		names = append(names, ents[i].Bucket.Name)
	}
	return names
}

// expectOnly checks that the pools hold the buckets of names, whole, and
// nothing of any other.
func (w *limitWorld) expectOnly(ctx context.Context, names ...string) {
	GinkgoHelper()
	Expect(w.listed(ctx)).To(ConsistOf(names))
	root := []string{}
	for oid := range w.c.Objects(rookMetaPool, rookRoot) {
		if !strings.HasPrefix(oid, ".bucket.meta.") {
			root = append(root, oid)
		}
	}
	Expect(root).To(ConsistOf(names), "the entry points")
	Expect(w.c.Objects(rookMetaPool, rookRoot)).To(HaveLen(2*len(names)), "and an instance each")
	Expect(w.c.Objects(rookIndexPool, "")).To(HaveLen(11*len(names)), "and an index each")
}

// afterCount holds each of the first n writes of an instance until all have
// come, so that n creations counted the same list.
func (w *limitWorld) afterCount(n int) {
	var wait sync.WaitGroup
	var come atomic.Int64
	wait.Add(n)
	w.c.Before(func(context.Context, cephtap.Op) {
		if come.Add(1) <= int64(n) {
			wait.Done()
			wait.Wait()
		}
	}, cephtap.Writes, func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, ".bucket.meta.limited") })
}

// atOnceN are the answers of n creations at once, the odd ones through the
// second of gateways when there are two.
func (w *limitWorld) atOnceN(ctx context.Context, n, gateways int, name func(i int) string) (made, refused int) {
	GinkgoHelper()
	answers := make([]error, n)
	var g sync.WaitGroup
	for i := range n {
		st := w.s
		if i%gateways == 1 {
			st = w.other
		}
		g.Go(func() { answers[i] = w.create(ctx, st, name(i)) })
	}
	g.Wait()
	for _, err := range answers {
		if err == nil {
			made++
			continue
		}
		Expect(err).To(MatchError(op.ErrTooManyBuckets))
		refused++
	}
	return made, refused
}

// touchList moves the version of a list on, and nothing else of it.
func touchList(c *site, pool, ns, oid string) {
	GinkgoHelper()
	c.Edit(pool, ns, oid, func(o *cephstate.Object) {
		o.Xattrs["user.touched"] = []byte(strconv.FormatInt(time.Now().UnixNano(), 10))
	})
}

var _ = Describe("an owner's bucket limit under creations at once", cephtest.CheckCluster, func() {
	limited := func(i int) string { return fmt.Sprintf("limited%02d", i) }
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for who, inAccount := range map[string]bool{"a user": false, "an account": true} {
				for _, gateways := range []int{1, 2} {
					DescribeTable(fmt.Sprintf("gives %s the room there is and no more, on %d gateways", who, gateways),
						func(ctx SpecContext, at, had, room int) {
							w := newLimitWorld(ctx, inAccount, int32(had+room))
							for i := range had {
								Expect(w.create(ctx, w.s, fmt.Sprintf("had%d", i))).To(Succeed())
							}
							w.afterCount(at)
							made, refused := w.atOnceN(ctx, at, gateways, limited)
							Expect(made).To(Equal(room))
							Expect(refused).To(Equal(at - room))
							names := w.listed(ctx)
							Expect(names).To(HaveLen(had + room))
							w.expectOnly(ctx, names...)
							Expect(w.create(ctx, w.s, "later")).To(MatchError(op.ErrTooManyBuckets))
							rec, err := w.other.GetBucketUncached(ctx, "", names[0])
							Expect(err).NotTo(HaveOccurred())
							Expect(w.other.DeleteBucket(ctx, rec)).To(Succeed())
							Expect(w.create(ctx, w.s, "later")).To(Succeed(), "once one has gone")
						},
						Entry("two for one place, the owner's first", 2, 0, 1),
						Entry("two for one place", 2, 1, 1),
						Entry("twenty for five", 20, 1, 5),
					)
				}
			}

			It("answers both of two creations of one name, for the one place there is", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 1)
				w.afterCount(2)
				made, _ := w.atOnceN(ctx, 2, 2, func(int) string { return "limited" })
				Expect(made).To(Equal(2))
				w.expectOnly(ctx, "limited")
			})

			It("gives the place to one when the other has the same name and a third wants it too", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 1)
				w.afterCount(3)
				w.atOnceN(ctx, 3, 2, func(i int) string { return []string{"limited", "limited", "limited2"}[i] })
				names := w.listed(ctx)
				Expect(names).To(HaveLen(1))
				w.expectOnly(ctx, names...)
			})

			It("refuses a creation before anybody can use its bucket, and loses no object it answered for", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 5)
				w.afterCount(20)
				creating, end := context.WithCancel(ctx)
				var puts sync.WaitGroup
				stored := make([]int, 20)
				for i := range stored {
					puts.Go(func() {
						for creating.Err() == nil {
							rec, err := w.other.GetBucketUncached(ctx, "", limited(i))
							if err != nil {
								continue
							}
							_, err = w.other.PutObject(ctx, rec, meta.ObjKey{Name: strconv.Itoa(stored[i])}, strings.NewReader("v"),
								op.PutParams{Attrs: attrsWithACL(bobOwner), Size: 1})
							if err == nil {
								stored[i]++
							}
						}
					})
				}
				made, _ := w.atOnceN(ctx, 20, 2, limited)
				end()
				puts.Wait()
				settle(w.other)
				Expect(made).To(Equal(5))
				names := w.listed(ctx)
				w.expectOnly(ctx, names...)
				for i, n := range stored {
					rec, err := w.other.GetBucketUncached(ctx, "", limited(i))
					if err != nil {
						Expect(err).To(MatchError(op.ErrNoSuchBucket))
						Expect(n).To(BeZero(), "nothing stored in %s, which was refused", limited(i))
						continue
					}
					res, err := w.other.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10000})
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Entries).To(HaveLen(n), "every object answered 200 in %s", limited(i))
				}
			})

			It("leaves nothing of a creation that gives up on a list others keep writing", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 3)
				Expect(w.create(ctx, w.s, "had")).To(Succeed())
				pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
				w.c.Before(func(ctx context.Context, o cephtap.Op) {
					touchList(w.c, pool.Name, pool.NS, oid)
				}, cephtap.Writes, w.c.At(pool.Name, pool.NS, oid), cephtap.Calls("set_buckets_info"))
				Expect(w.create(ctx, w.s, "limited")).To(MatchError(op.ErrConcurrentModification))
				w.expectOnly(ctx, "had")
			})

			It("leaves the owner the place wherever a gateway stopped in a creation", func(ctx SpecContext) {
				n, dead := 0, 0
				for more := true; more; n++ {
					w := newLimitWorld(ctx, false, 1)
					more = w.stopped(n, func() { GinkgoWriter.Println(w.create(ctx, w.s, "limited")) })
					had := w.listed(ctx)
					if len(had) == 0 {
						Expect(w.create(ctx, w.other, "later")).To(Succeed(), "after %d writes", n)
						continue
					}
					if _, err := w.other.GetBucketUncached(ctx, "", "limited"); err == nil {
						Expect(w.create(ctx, w.other, "later")).To(MatchError(op.ErrTooManyBuckets), "after %d writes", n)
						continue
					}
					dead++
					Expect(w.create(ctx, w.other, "later")).To(MatchError(op.ErrTooManyBuckets), "the creation may be under way still")
					w.ahead.Store(int64(100 * time.Second))
					Expect(w.create(ctx, w.other, "later")).To(MatchError(op.ErrTooManyBuckets), "for two minutes")
					w.ahead.Store(int64(130 * time.Second))
					Expect(w.create(ctx, w.other, "later")).To(Succeed(), "after %d writes", n)
					Expect(w.listed(ctx)).To(Equal([]string{"later"}))
				}
				Expect(dead).To(Equal(1), "between the list and the entry point")
			})

			It("holds the limit when the entry it met is gone by the time it counts", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 2)
				w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "limited")).Refuse(cephtap.ETIMEDOUT)
				Expect(w.create(ctx, w.s, "limited")).NotTo(Succeed())
				pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
				w.c.On(cephtap.Writes, w.c.At(pool.Name, pool.NS, oid)).Before(func(context.Context, cephtap.Op) {
					w.c.On(cephtap.Reads, w.c.At(rookMetaPool, rookRoot, "limited")).Before(func(ctx context.Context, _ cephtap.Op) {
						w.unlist(bobOwner, "limited")
						Expect(w.create(ctx, w.other, "x")).To(Succeed())
						Expect(w.create(ctx, w.other, "y")).To(Succeed())
					}).Send()
				}).Send()
				Expect(w.create(ctx, w.s, "limited")).To(MatchError(op.ErrTooManyBuckets))
				Expect(w.listed(ctx)).To(ConsistOf("x", "y"))
			})

			It("leaves the index of a renamed bucket whose old name still has its instance and its entry", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 1)
				Expect(w.create(ctx, w.s, "b")).To(Succeed())
				rec := w.record(ctx, w.s)
				old := w.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
				w.keepListed(bobOwner, func() { Expect(w.link(ctx, "carol", "b", "c")).To(Succeed()) })
				w.c.Store(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID(), old)
				w.ahead.Store(int64(op.RemovalClaimLife))
				Expect(w.create(ctx, w.other, "later")).To(Succeed())
				Expect(w.listed(ctx)).To(Equal([]string{"later"}))
				w.whole(ctx, renamedTo, carolOwner, 0)
				Expect(w.indexObjects(rec)).To(HaveLen(11))
			})

			for when, at := range map[string]func(w *limitWorld) cephtap.Match{
				"before its entry point": func(w *limitWorld) cephtap.Match { return w.c.At(rookMetaPool, rookRoot, "limited") },
				"before its list": func(w *limitWorld) cephtap.Match {
					pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
					return w.c.At(pool.Name, pool.NS, oid)
				},
			} {
				It("lists the bucket of a creation that stood still for ten minutes "+when, func(ctx SpecContext) {
					w := newLimitWorld(ctx, false, 1)
					w.c.On(cephtap.Writes, at(w)).Before(func(ctx context.Context, _ cephtap.Op) {
						w.ahead.Store(int64(op.RemovalClaimLife))
						Expect(w.create(ctx, w.other, "later")).To(Succeed())
					}).Send()
					err := w.create(ctx, w.s, "limited")
					_, gerr := w.other.GetBucketUncached(ctx, "", "limited")
					if err != nil {
						Expect(err).To(MatchError(op.ErrTooManyBuckets))
						Expect(gerr).To(MatchError(op.ErrNoSuchBucket))
						w.expectOnly(ctx, "later")
						return
					}
					Expect(gerr).NotTo(HaveOccurred())
					Expect(w.listed(ctx)).To(ConsistOf("later", "limited"), "a bucket that is there is listed")
				})
			}

			It("holds when the stale entry a creation writes over goes, and its place is taken, at any op of it", func(ctx SpecContext) {
				for n, more := 1, true; more; n++ {
					w := newLimitWorld(ctx, false, 1)
					Expect(w.other.LinkBucketForTest(ctx, bobOwner, meta.BucketID{Name: "limited", ID: "gone", Marker: "gone"})).To(Succeed())
					var err, lerr error
					more = w.atOp(n, func() { err = w.create(ctx, w.s, "limited") }, func() {
						if uerr := w.other.UnlinkGoneBucket(ctx, bobOwner, "", "limited"); uerr != nil {
							GinkgoWriter.Println("the unlink answered", uerr) // the bucket is there by then
						}
						lerr = w.create(ctx, w.other, "later")
					})
					when := fmt.Sprintf("at op %d, after %v and %v", n, err, lerr)
					for _, e := range []error{err, lerr} {
						Expect(e).To(Or(BeNil(), MatchError(op.ErrTooManyBuckets)), when)
					}
					Expect(w.listed(ctx)).To(HaveLen(1), when)
					Expect(err == nil && lerr == nil && more).To(BeFalse(), when)
				}
			})

			It("makes the bucket of a creation that stopped when it is sent again", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 1)
				w.c.On(cephtap.Writes, w.c.At(rookMetaPool, rookRoot, "limited")).Refuse(cephtap.ETIMEDOUT)
				Expect(w.create(ctx, w.s, "limited")).NotTo(Succeed())
				Expect(w.listed(ctx)).To(Equal([]string{"limited"}))
				w.ahead.Store(int64(op.RemovalClaimLife))
				Expect(w.create(ctx, w.other, "limited")).To(Succeed())
				Expect(w.listed(ctx)).To(Equal([]string{"limited"}))
			})

			It("takes nothing off a full list but what is not there", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 2)
				Expect(w.create(ctx, w.s, "had")).To(Succeed())
				Expect(w.create(ctx, w.s, "b")).To(Succeed())
				rec, err := w.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				stopAfter(radosgwRenameSteps(ctx, w.c, w.other, rec, renamedTo, bobOwner), newNameWritten-1)
				Expect(w.listed(ctx)).To(ConsistOf("had", "c"), "a rename that has not written its entry point")
				w.ahead.Store(int64(op.RemovalClaimLife))
				Expect(w.create(ctx, w.other, "limited")).To(MatchError(op.ErrTooManyBuckets))
				Expect(w.listed(ctx)).To(ConsistOf("had", "c"))
			})

			It("keeps the objects, and the place, of a bucket whose entry point an operator removed", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 1)
				Expect(w.create(ctx, w.s, "had")).To(Succeed())
				rec, err := w.other.GetBucketUncached(ctx, "", "had")
				Expect(err).NotTo(HaveOccurred())
				_, err = w.other.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(bobOwner), Size: 1})
				Expect(err).NotTo(HaveOccurred())
				settle(w.other)
				w.c.Remove(rookMetaPool, rookRoot, "had")
				w.ahead.Store(int64(op.RemovalClaimLife))
				Expect(w.create(ctx, w.other, "limited")).To(MatchError(op.ErrTooManyBuckets))
				Expect(w.listed(ctx)).To(Equal([]string{"had"}))
				Expect(w.c.Objects(rookIndexPool, "")).To(HaveLen(11))
			})

			It("counts again, however often a stats sync has written the list", func(ctx SpecContext) {
				w := newLimitWorld(ctx, false, 3)
				Expect(w.create(ctx, w.s, "had")).To(Succeed())
				pool, oid := driver.OwnerBucketsObj(w.s, bobOwner)
				left := 5
				w.c.BeforeWrite(pool.Name, pool.NS, oid, nil)
				w.c.Before(func(ctx context.Context, _ cephtap.Op) {
					if left--; left >= 0 {
						Expect(w.other.SyncOwnerStats(ctx, bobOwner)).To(Succeed())
					}
				}, cephtap.Writes, w.c.At(pool.Name, pool.NS, oid), func(o cephtap.Op) bool { return !cephtap.Calls("list_buckets")(o) && left > 0 })
				Expect(w.create(ctx, w.s, "limited")).To(Succeed())
				w.expectOnly(ctx, "had", "limited")
			})

			It("asks Ceph for no more with a limit than without one", func(ctx SpecContext) {
				count := func(limit int32) int {
					w := newLimitWorld(ctx, false, limit)
					Expect(w.create(ctx, w.s, "had")).To(Succeed())
					time.Sleep(50 * time.Millisecond) // the notifies' own reads
					ops := w.c.Record(func(o cephtap.Op) bool { return !cephtap.Is(cephtap.KindNotify)(o) })
					Expect(w.create(ctx, w.s, "limited")).To(Succeed())
					n := len(ops.Ops())
					for _, o := range ops.Ops() {
						GinkgoWriter.Printf("limit %d: %s %s\n", limit, o.Kind, o.OID)
					}
					return n
				}
				Expect(count(5)).To(Equal(count(0)+1), "the count in the check, which radosgw makes too")
			})
		})
	}
})
