//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// gives is the writes of radosgw's link of the bucket name to owner, in its order,
// which keeps every attr but the ACL
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1117-L1159).
func (f *removalSite) gives(ctx context.Context, name string, owner meta.Owner) error {
	rec, err := f.other.GetBucketUncached(ctx, "", name)
	if err != nil {
		return err
	}
	b := rec.Info.Bucket
	if err = driver.UnlinkBucket(f.other, ctx, rec.Info.Owner, b); err != nil {
		return err
	}
	rec.Info.Owner, rec.Attrs = owner, maps.Clone(rec.Attrs)
	maps.Copy(rec.Attrs, attrsWithACL(owner))
	if err = f.other.PutBucketInfo(ctx, rec); err != nil {
		return err
	}
	if err = f.other.LinkBucketForTest(ctx, owner, b); err != nil {
		return err
	}
	return f.enters(ctx, rec, owner)
}

// enters writes the entry point of rec for owner, under the version rec has.
func (f *removalSite) enters(ctx context.Context, rec *op.BucketRecord, owner meta.Owner) error {
	ep := meta.NewBucketEntryPoint()
	ep.Bucket, ep.Owner, ep.CreationTime, ep.Linked = rec.Info.Bucket, owner, rec.Info.CreationTime, true
	_, err := driver.WriteEntryPoint(f.other, ctx, ep, false, rec.EPVersion, meta.ObjVersion{})
	return err
}

// radosgwChown is the writes of radosgw's chown of b to owner, the instance last
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L699-L751),
// and its cleanup when the entry point's fails
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L3396-L3403).
func (f *removalSite) radosgwChown(ctx context.Context, owner meta.Owner) error {
	rec, err := f.other.GetBucketUncached(ctx, "", "b")
	if err != nil {
		return err
	}
	b := rec.Info.Bucket
	if err = driver.UnlinkBucket(f.other, ctx, rec.Info.Owner, b); err != nil {
		return err
	}
	if err = f.other.LinkBucketForTest(ctx, owner, b); err != nil {
		return err
	}
	if err = f.enters(ctx, rec, owner); err != nil {
		return errors.Join(err, driver.UnlinkBucket(f.other, ctx, owner, b))
	}
	rec.Info.Owner, rec.Attrs = owner, maps.Clone(rec.Attrs)
	maps.Copy(rec.Attrs, attrsWithACL(owner))
	return f.other.PutBucketInfo(ctx, rec)
}

// onlyHas checks that carol's bucket name is the one name of the site's bucket, in
// its records and in the lists.
func (f *removalSite) onlyHas(ctx context.Context, name, when string) {
	GinkgoHelper()
	other := map[string]string{"b": "n", "n": "b"}[name]
	rec, err := f.other.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred(), when)
	Expect([]string{rec.Info.Owner.String(), rec.EntryPoint.Owner.String()}).To(Equal([]string{"carol", "carol"}), when)
	Expect(rec.Attrs).NotTo(HaveKey(op.RenameIntentAttr), when)
	Expect(f.listing(name)).To(Equal([]string{"carol"}), when)
	Expect(f.listing(other)).To(BeEmpty(), when)
	Expect(f.c.Object(rookMetaPool, rookRoot, other)).To(BeNil(), when)
	gone := rec.Info.Bucket
	gone.Name = other
	Expect(f.c.Object(rookMetaPool, rookRoot, gone.InstanceOID())).To(BeNil(), when)
}

// newIndexlessSite is newRemovalSite in a zone whose buckets have no index.
func newIndexlessSite(ctx context.Context) *removalSite {
	GinkgoHelper()
	f := newRemovalSite(ctx)
	var oid string
	for name := range f.c.Objects(meta.RootPool, "") {
		if strings.HasPrefix(name, "zone_info.") {
			oid = name
		}
	}
	zp := meta.DecodeZoneParams(denc.NewDecoder(f.c.Object(meta.RootPool, "", oid).Data))
	pi := zp.PlacementPools["default-placement"]
	pi.IndexType = uint8(meta.IndexIndexless)
	zp.PlacementPools["default-placement"] = pi
	f.c.Put(meta.RootPool, "", oid, encode(zp))
	for _, st := range []**driver.Store{&f.s, &f.other} {
		var err error
		*st, err = openOn(ctx, f.c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
	}
	return f
}

// renamedFor are the renames of alice's b to n, and whom each is for.
var renamedFor = map[string]string{"a rename to n": "alice", "a rename to n for bob": "bob"}

var _ = Describe("a bucket given to another owner since a change of it stopped", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for what := range renamedFor {
				for _, name := range []string{"b", "n"} {
					It(fmt.Sprintf("stays with the user a running radosgw linked %s to, whichever write %s stopped at", name, what), func(ctx SpecContext) {
						given := 0
						for n, more := 0, true; more; n++ {
							f := newRemovalSite(ctx)
							f.create(ctx, 0)
							more = f.dies(n, func() error { return listChanges[what](ctx, f) })
							if _, err := f.other.GetBucketUncached(ctx, "", name); !more || err != nil {
								continue
							}
							given++
							f.radosgwLink(ctx, "carol", name, "")
							when := fmt.Sprintf("after %d writes", n)
							Expect(f.settleBy(ctx, takenEarly)).To(Succeed(), when)
							f.onlyHas(ctx, name, when)
							f.settled(ctx, when)
							f.onlyHas(ctx, name, when)
						}
						Expect(given).To(BeNumerically(">", 1))
					})

					It(fmt.Sprintf("stays with the user %s was given to, when the pass over %s stops too, at any write", name, what), func(ctx SpecContext) {
						given := 0
						for n, stopped := 0, true; stopped; n++ {
							stopped = false
							for k, more := 0, true; more; k++ {
								f := newRemovalSite(ctx)
								f.create(ctx, 0)
								stopped = f.dies(n, func() error { return listChanges[what](ctx, f) })
								if err := f.gives(ctx, name, carolOwner); !stopped || err != nil {
									Expect(err).To(Or(Not(HaveOccurred()), MatchError(op.ErrNoSuchBucket)))
									break
								}
								given++
								more = f.dies(k, func() error { return f.settleBy(ctx, takenEarly) })
								when := fmt.Sprintf("after %d writes, and %d of the pass", n, k)
								Expect(f.settleBy(ctx, takenEarly)).To(Succeed(), when)
								f.onlyHas(ctx, name, when)
								f.settled(ctx, when)
							}
						}
						Expect(given).To(BeNumerically(">", 5))
					})

					It(fmt.Sprintf("stays with the user %s is given to at any op of the pass over %s", name, what), func(ctx SpecContext) {
						given := 0
						for n, stopped := 0, true; stopped; n++ {
							stopped = false
							for k, more := 1, true; more; k++ {
								f := newRemovalSite(ctx)
								f.create(ctx, 0)
								stopped = f.dies(n, func() error { return listChanges[what](ctx, f) })
								if _, err := f.other.GetBucketUncached(ctx, "", name); !stopped || err != nil {
									break
								}
								var gerr error
								more = f.atOp(k, func() {
									if err := f.settleBy(ctx, takenEarly); err != nil {
										GinkgoWriter.Println("the pass answered", err)
									}
								}, func() { gerr = f.gives(ctx, name, carolOwner) })
								when := fmt.Sprintf("after %d writes, at op %d of the pass, the gift answering %v", n, k, gerr)
								if !more || gerr != nil {
									continue
								}
								given++
								f.settled(ctx, when)
								f.onlyHas(ctx, name, when)
							}
						}
						Expect(given).To(BeNumerically(">", 5))
					})
				}

				It("is left to an operator when each of its two names was given to a user of its own since "+what, func(ctx SpecContext) {
					both := 0
					for n, more := 0, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						more = f.dies(n, func() error { return listChanges[what](ctx, f) })
						other := map[string]meta.Owner{"alice": bobOwner, "bob": aliceOwner}[renamedFor[what]]
						if f.gives(ctx, "n", carolOwner) != nil || f.gives(ctx, "b", other) != nil {
							continue
						}
						both++
						when := fmt.Sprintf("after %d writes", n)
						Expect(f.settleBy(ctx, takenEarly)).NotTo(Succeed(), when)
						for name, owner := range map[string]meta.Owner{"n": carolOwner, "b": other} {
							rec, err := f.other.GetBucketUncached(ctx, "", name)
							Expect(err).NotTo(HaveOccurred(), when)
							Expect(rec.Info.Owner.String()).To(Equal(owner.String()), when)
							Expect(rec.EntryPoint.Owner.String()).To(Equal(owner.String()), when)
						}
						Expect(f.notes()).To(HaveLen(1), when)
						Expect(f.link(ctx, renamedFor[what], "b", "n")).To(Succeed(), when)
						f.settled(ctx, when)
						Expect(f.listing("n")).To(Equal([]string{renamedFor[what]}), when)
					}
					Expect(both).To(BeNumerically(">", 0))
				})
			}

			for what, owner := range map[string]string{
				"is not given to the user who had its new name before the rename that stopped":               "alice",
				"stays with the user its new name was given to, which it had before the rename that stopped": "carol",
			} {
				It(what, func(ctx SpecContext) {
					finished := 0
					for n, more := 0, true; more; n++ {
						f := newRemovalSite(ctx)
						rec := f.create(ctx, 0)
						to := rec.Info.Bucket
						to.Name = "n"
						stopAfter(f.radosgwRename(ctx, rec, to, bobOwner), 3)
						more = f.dies(n, func() error { return f.link(ctx, "alice", "b", "n") })
						old, err := f.other.GetBucketInstanceUncached(ctx, rec.Info.Bucket)
						if err != nil || old.Attrs[op.RenameIntentAttr] == nil {
							continue
						}
						now, err := f.other.GetBucketInstanceUncached(ctx, to)
						Expect(err).NotTo(HaveOccurred())
						if now.Info.Owner.String() != "bob" {
							continue
						}
						finished++
						if owner == "carol" {
							Expect(f.gives(ctx, "n", carolOwner)).To(Succeed())
						}
						when := fmt.Sprintf("after %d writes", n)
						f.settled(ctx, when)
						now, err = f.other.GetBucketUncached(ctx, "", "n")
						Expect(err).NotTo(HaveOccurred(), when)
						Expect(now.Info.Owner.String()).To(Equal(owner), when)
						Expect(f.listing("n")).To(Equal([]string{owner}), when)
					}
					Expect(finished).To(BeNumerically(">", 0))
				})
			}

			It("is taken from neither of two when the old name was given away after a pass had begun to finish the rename for whom the new one was", func(ctx SpecContext) {
				both := 0
				for n, stopped := 0, true; stopped; n++ {
					for k, more := 0, true; more; k++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						stopped = f.dies(n, func() error { return f.link(ctx, "bob", "b", "n") })
						if f.gives(ctx, "n", carolOwner) != nil {
							break
						}
						more = f.dies(k, func() error { return f.settleBy(ctx, takenEarly) })
						if f.gives(ctx, "b", aliceOwner) != nil {
							continue
						}
						both++
						when := fmt.Sprintf("after %d writes, and %d of the pass", n, k)
						Expect(f.settleBy(ctx, takenEarly)).NotTo(Succeed(), when)
						for name, owner := range map[string]string{"n": "carol", "b": "alice"} {
							rec, err := f.other.GetBucketUncached(ctx, "", name)
							Expect(err).NotTo(HaveOccurred(), when)
							Expect(rec.Info.Owner.String()).To(Equal(owner), when)
						}
					}
				}
				Expect(both).To(BeNumerically(">", 1))
			})

			It("is left to an operator when it had two names before the rename that stopped", func(ctx SpecContext) {
				given := 0
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					rec := f.create(ctx, 0)
					to := rec.Info.Bucket
					to.Name = "n"
					stopAfter(f.radosgwRename(ctx, rec, to, bobOwner), 3)
					more = f.dies(n, func() error { return f.link(ctx, "alice", "b", "n") })
					old, err := f.other.GetBucketUncached(ctx, "", "b")
					if err != nil || old.Attrs[op.RenameIntentAttr] == nil {
						continue
					}
					now, err := f.other.GetBucketInstanceUncached(ctx, to)
					Expect(err).NotTo(HaveOccurred())
					if now.Info.Owner.String() != "bob" {
						continue
					}
					given++
					Expect(f.gives(ctx, "b", carolOwner)).To(Succeed())
					when := fmt.Sprintf("after %d writes", n)
					Expect(f.settleBy(ctx, takenEarly)).NotTo(Succeed(), when)
					left, err := f.other.GetBucketInstanceUncached(ctx, to)
					Expect(err).NotTo(HaveOccurred(), when)
					Expect(left.Version).To(Equal(now.Version), when)
					old, err = f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred(), when)
					Expect([]string{old.Info.Owner.String(), old.EntryPoint.Owner.String()}).To(Equal([]string{"carol", "carol"}), when)
					Expect(f.link(ctx, "alice", "b", "n")).To(Succeed(), when)
					f.settled(ctx, when)
				}
				Expect(given).To(BeNumerically(">", 0))
			})

			It("is not written before the pass has noted whom it was given to", func(ctx SpecContext) {
				refused := 0
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					f.create(ctx, 0)
					more = f.dies(n, func() error { return f.link(ctx, "bob", "b", "n") })
					rec, err := f.other.GetBucketUncached(ctx, "", "n")
					if err != nil || rec.Attrs[op.RenameIntentAttr] == nil {
						continue
					}
					Expect(f.gives(ctx, "n", carolOwner)).To(Succeed())
					before := f.c.Objects(rookMetaPool, rookRoot)
					arm := f.c.On(cephtap.Writes, func(o cephtap.Op) bool { return o.OID == "list-changes" }).Every().Refuse(cephtap.EIO)
					when := fmt.Sprintf("after %d writes", n)
					Expect(f.settleBy(ctx, takenEarly)).NotTo(Succeed(), when)
					refused += arm.Hits()
					arm.Disarm()
					Expect(f.c.Objects(rookMetaPool, rookRoot)).To(Equal(before), when)
					f.settled(ctx, when)
					f.onlyHas(ctx, "n", when)
				}
				Expect(refused).To(BeNumerically(">", 0))
			})

			for _, second := range []string{"a radosgw's link", "a chown"} {
				It("is in no list but its owner's once "+second+" has come whole at any op of a chown", func(ctx SpecContext) {
					beaten := 0
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						var cerr, serr error
						more = f.atOp(n, func() { cerr = listChanges["a chown to bob"](ctx, f) }, func() {
							if second == "a radosgw's link" {
								serr = f.gives(ctx, "b", carolOwner)
								return
							}
							rec, err := f.other.GetBucketUncached(ctx, "", "b")
							Expect(err).NotTo(HaveOccurred())
							serr = f.other.ChownBucket(ctx, rec, carolOwner, "carol")
						})
						when := fmt.Sprintf("at op %d, the chown answering %v and the other %v", n, cerr, serr)
						if more && errors.Is(cerr, op.ErrNoSuchBucket) {
							beaten++
						}
						f.settled(ctx, when)
						if more && serr == nil && cerr != nil {
							instance, ep, lists := f.owners(ctx)
							Expect([]string{instance, ep}).To(Equal([]string{"carol", "carol"}), when)
							Expect(lists).To(Equal([]string{"carol"}), when)
						}
					}
					Expect(beaten).To(BeNumerically(">", 0))
				})
			}

			for _, what := range stoppable {
				It("has one owner though a pass over "+what+" that stopped meets a radosgw's chown to a third at any op", func(ctx SpecContext) {
					refused := 0
					for writes, stopped := 0, true; stopped; writes++ {
						for n, more := 1, true; more; n++ {
							f := newRemovalSite(ctx)
							f.create(ctx, 0)
							stopped = f.dies(writes, func() error { return listChanges[what](ctx, f) })
							if !stopped {
								break
							}
							var cerr error
							more = f.atOp(n, func() { cerr = f.radosgwChown(ctx, carolOwner) }, func() {
								if err := f.settleBy(ctx, takenEarly); err != nil {
									GinkgoWriter.Println("the pass answered", err)
								}
							})
							if cerr != nil {
								refused++
							}
							f.settled(ctx, fmt.Sprintf("after %d writes, the pass at op %d, the chown answering %v", writes, n, cerr))
						}
					}
					Expect(refused).To(BeNumerically(">", 0))
				})
			}

			It("is left alone when its name is another bucket's", func(ctx SpecContext) {
				f := newApartSite(ctx)
				old := f.create(ctx, 0).Info.Bucket
				f.c.Remove(rookMetaPool, rookRoot, "b")
				Expect(creates(ctx, f.other, carolOwner, "b")).To(Succeed())
				Expect(driver.NoteMoveForTest(f.s, ctx, bobOwner, old)).To(Succeed())
				Expect(f.settleBy(ctx, takenEarly)).To(Succeed())
				rec, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Bucket.ID).NotTo(Equal(old.ID))
				Expect(rec.Info.Owner.String()).To(Equal("carol"))
				left, err := f.other.GetBucketInstanceUncached(ctx, old)
				Expect(err).NotTo(HaveOccurred())
				Expect(left.Info.Owner.String()).To(Equal("alice"))
			})

			It("is in its owner's list alone when a metadata put that gave it the owner of its instance stopped at any write", func(ctx SpecContext) {
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					f.create(ctx, 0)
					doc, err := f.s.Get(ctx, "bucket", "b")
					Expect(err).NotTo(HaveOccurred())
					data := strings.Replace(string(doc.Data), `"alice"`, `"bob"`, 1)
					Expect(data).To(ContainSubstring(`"bob"`))
					doc = op.MetadataEntry{Data: []byte(data), Mtime: doc.Mtime}
					// What a chown to bob left whose note has gone.
					rec, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					rec.Info.Owner = bobOwner
					Expect(f.other.PutBucketInfo(ctx, rec)).To(Succeed())
					more = f.dies(n, func() error { return f.other.Put(ctx, "bucket", "b", doc, op.PutMetadataOptions{}) })
					when := fmt.Sprintf("after %d writes", n)
					f.settleBy(ctx, takenEarly) //nolint:errcheck // looked at below
					instance, ep, lists := f.owners(ctx)
					Expect(instance).To(Equal("bob"), when)
					if ep == "bob" {
						Expect(lists).To(Equal([]string{"bob"}), when)
					}
					if !more {
						Expect(ep).To(Equal("bob"), when)
					}
				}
			})

			for uid, owner := range map[string]meta.Owner{"alice": aliceOwner, "bob": bobOwner} {
				It("stays in the list of "+uid+", whom a rename to another tenant is for, wherever the rename stopped", func(ctx SpecContext) {
					for n, more := 0, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						more = f.dies(n, func() error { return f.link(ctx, uid, "b", "t/b") })
						when := fmt.Sprintf("after %d writes", n)
						for range 2 {
							Expect(f.settleBy(ctx, takenEarly)).To(Succeed(), when)
							has := owner.String()
							if _, err := f.other.GetBucketUncached(ctx, "t", "b"); err != nil {
								Expect(err).To(MatchError(op.ErrNoSuchBucket), when)
								has = "alice"
							}
							Expect(f.listing("b")).To(Equal([]string{has}), when)
						}
					}
				})
			}
		})
	}
})

var _ = Describe("the notes that a gateway has logged", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			// stuck is a site with a note that cannot be settled.
			stuck := func(ctx context.Context) *removalSite {
				GinkgoHelper()
				f := newRemovalSite(ctx)
				b := f.create(ctx, 0).Info.Bucket
				Expect(driver.NoteMoveForTest(f.s, ctx, bobOwner, b)).To(Succeed())
				f.c.Put(rookMetaPool, rookRoot, "b", []byte("x"))
				return f
			}

			It("are forgotten once another gateway has taken them out", func(ctx SpecContext) {
				f := stuck(ctx)
				Expect(f.settleBy(ctx, takenEarly)).NotTo(Succeed())
				Expect(f.other.SaidNotesForTest()).To(Equal(1))
				driver.SetClock(f.s, func() time.Time { return time.Now().Add(2 * time.Hour) })
				Expect(f.s.SettleListChangesForTest(ctx)).To(Succeed())
				Expect(f.notes()).To(BeEmpty())
				Expect(f.settleBy(ctx, takenEarly)).To(Succeed())
				Expect(f.other.SaidNotesForTest()).To(BeZero())
			})

			It("are not logged again by the worker, minute by minute", func(ctx SpecContext) {
				f := stuck(ctx)
				clock := newFakeClock(time.Now())
				driver.SetClock(f.other, clock.Now)
				f.other.SetTickerForTest(clock.NewTicker)
				passes := f.c.Record(cephtap.Reads, f.c.At(rookMetaPool, rookRoot+radosclient.ListChangeNSSuffix, "list-changes"))
				run, stop := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() { done <- f.other.RunListChangesForTest(run) }()
				Eventually(clock.Periods).WithTimeout(soon).Should(Equal([]time.Duration{time.Minute}))
				for i := range 6 {
					clock.Advance(time.Minute)
					Eventually(passes.Ops).WithTimeout(soon).Should(HaveLen(i + 1))
				}
				stop()
				Eventually(done).WithTimeout(soon).Should(Receive(BeNil()))
				Expect(strings.Count(f.logs.String(), "could not settle a stopped change")).To(Equal(1))
				Expect(f.logs.String()).NotTo(ContainSubstring("could not go over the notes"))
			})
		})
	}
})

var _ = Describe("a creation of an indexless bucket that is taken for stopped", cephtest.CheckCluster, func() {
	// late is a site whose creation of bob's n stopped before its entry point, and
	// that entry point.
	late := func(ctx context.Context) (*removalSite, func()) {
		GinkgoHelper()
		for n := range 40 {
			f := newIndexlessSite(ctx)
			f.dies(n, func() error { return creates(ctx, f.s, bobOwner, "n") })
			if ep := f.c.Object(rookMetaPool, rookRoot, "n"); ep != nil {
				f.c.Remove(rookMetaPool, rookRoot, "n")
				Expect(f.notes()).To(HaveLen(1))
				return f, func() { f.c.Store(rookMetaPool, rookRoot, "n", ep) }
			}
		}
		Fail("no creation wrote its entry point")
		return nil, nil
	}
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for by, end := range enders {
				It("loses no object when it goes on at any op of "+by, func(ctx SpecContext) {
					for n, more := 1, true; more; n++ {
						f, goOn := late(ctx)
						perr := errors.New("the creation did not go on")
						more = f.atOp(n, func() { _ = end(ctx, f) }, func() { //nolint:errcheck // it may be refused, for the bucket is there
							goOn()
							perr = f.putInto(ctx, "n", "o")
						})
						if !more {
							goOn()
							perr = f.putInto(ctx, "n", "o")
						}
						when := fmt.Sprintf("at op %d", n)
						Expect(perr).NotTo(HaveOccurred(), when)
						Expect(f.settleAhead(ctx)).To(Succeed(), when)
						Expect(f.holds(ctx, "n", "o")).To(BeTrue(), when)
						Expect(f.listing("n")).To(Equal([]string{"bob"}), when)
					}
				})
			}

			It("stays without a name, and its owner makes the bucket again", func(ctx SpecContext) {
				f, _ := late(ctx)
				first := f.c.Objects(rookMetaPool, rookRoot)
				Expect(first).To(HaveLen(1))
				f.settled(ctx, "the creation", "an instance of n without a name", "bob's list names n wrongly")
				Expect(f.c.Objects(rookMetaPool, rookRoot)).To(Equal(first))
				driver.SetClock(f.s, func() time.Time { return time.Now().Add(takenEarly) })
				Expect(creates(ctx, f.s, bobOwner, "n")).To(Succeed())
				f.settled(ctx, "the creation sent again", "an instance of n without a name")
				Expect(f.listing("n")).To(Equal([]string{"bob"}))
				Expect(f.putInto(ctx, "n", "o")).To(Succeed())
			})
		})
	}
})
