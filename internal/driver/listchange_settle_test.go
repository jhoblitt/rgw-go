//go:build integration

package driver_test

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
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

// noteTimes are the times of the notes that are there.
func (f *removalSite) noteTimes() []time.Time {
	GinkgoHelper()
	o := f.c.Object(rookMetaPool, rookRoot+radosclient.ListChangeNSSuffix, "list-changes")
	if o == nil {
		return nil
	}
	var times []time.Time
	for _, val := range o.Omap {
		var note struct{ Time time.Time }
		Expect(json.Unmarshal(val, &note)).To(Succeed())
		times = append(times, note.Time)
	}
	return times
}

// listOf is the object of owner's bucket list.
func (f *removalSite) listOf(owner meta.Owner) cephtap.Match {
	pool, oid := driver.OwnerBucketsObj(f.s, owner)
	return f.c.At(pool.Name, pool.NS, oid)
}

// stoppable are the changes that give alice's b an owner or a name.
var stoppable = []string{"a chown to bob", "a link to bob", "a rename to n", "a rename to n for bob"}

var _ = Describe("a stopped change of a bucket that others changed since", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for outer, inner := range map[string]string{"a rename to n": "a rename to n for bob", "a rename to n for bob": "a rename to n"} {
				It(fmt.Sprintf("leaves the bucket with the owner of %s that answered, when it was %s that stopped at any write", outer, inner), func(ctx SpecContext) {
					owner := "alice"
					if outer == "a rename to n for bob" {
						owner = "bob"
					}
					crossed := 0
					for n, more := 1, true; more; n++ {
						for writes := 1; writes <= 6; writes++ {
							f := newRemovalSite(ctx)
							f.create(ctx, 0)
							var oerr error
							whole := false
							more = f.atOp(n, func() { oerr = listChanges[outer](ctx, f) }, func() {
								whole = !f.dies(writes, func() error { return listChanges[inner](ctx, f) })
							})
							when := fmt.Sprintf("at op %d, the inner one stopped after %d writes, the outer answering %v", n, writes, oerr)
							if ep, _, _, err := driver.ReadEntryPoint(f.other, ctx, "", "n"); err == nil && oerr == nil && ep.Owner.String() != owner {
								crossed++
							}
							// Of two that stopped, the first may have to wait for the other's settling.
							if err := f.settleBy(ctx, takenEarly); err != nil {
								Expect(err).To(MatchError(op.ErrRenamePending), when)
							}
							f.settled(ctx, when)
							if oerr == nil && !whole {
								rec, err := f.other.GetBucketUncached(ctx, "", "n")
								Expect(err).NotTo(HaveOccurred(), when)
								Expect(rec.Info.Owner.String()).To(Equal(owner), when)
								Expect(rec.EntryPoint.Owner.String()).To(Equal(owner), when)
								Expect(f.listing("n")).To(Equal([]string{owner}), when)
							}
							if whole || !more {
								break
							}
						}
					}
					Expect(crossed).To(BeNumerically(">", 0), "an entry point that named the other user")
				})
			}

			It("suspends the bucket it leaves with a suspended user, though the pass that gives it back stops at any write", func(ctx SpecContext) {
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					b := f.create(ctx, 0).Info.Bucket
					ep, _, v, err := driver.ReadEntryPoint(f.other, ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					ep.Owner = bobOwner
					_, err = driver.WriteEntryPoint(f.s, ctx, ep, false, v, meta.ObjVersion{})
					Expect(err).NotTo(HaveOccurred())
					Expect(f.s.LinkBucketForTest(ctx, bobOwner, b)).To(Succeed())
					f.unlist(aliceOwner, "b")
					Expect(f.suspendStored(ctx, "alice")).To(Succeed())
					Expect(driver.NoteMoveForTest(f.s, ctx, bobOwner, b)).To(Succeed())
					more = f.dies(n, func() error { return f.settleBy(ctx, takenEarly) })
					when := fmt.Sprintf("the pass stopped after %d writes", n)
					f.settled(ctx, when)
					rec, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred(), when)
					Expect(rec.EntryPoint.Owner.String()).To(Equal("alice"), when)
					Expect(rec.Info.Flags&meta.BucketSuspended).NotTo(BeZero(), when)
				}
			})

			It("takes no bucket from the user a link has given it to at any op of its settling", func(ctx SpecContext) {
				given := 0
				for n, more := 1, true; more; n++ {
					f := newRemovalSite(ctx)
					for writes := 0; ; writes++ {
						f = newRemovalSite(ctx)
						f.create(ctx, 0)
						Expect(f.dies(writes, func() error { return f.link(ctx, "bob", "b", "") })).To(BeTrue(), "no link stopped between the records")
						if instance, ep, _ := f.owners(ctx); instance == "bob" && ep == "alice" {
							break
						}
					}
					var lerr error
					more = f.atOp(n, func() {
						if err := f.settleBy(ctx, takenEarly); err != nil {
							GinkgoWriter.Println("the pass answered", err)
						}
					}, func() { lerr = f.link(ctx, "alice", "b", "") })
					when := fmt.Sprintf("at op %d, the link answering %v", n, lerr)
					f.settled(ctx, when)
					if more && lerr == nil {
						given++
						instance, ep, lists := f.owners(ctx)
						Expect([]string{instance, ep}).To(Equal([]string{"alice", "alice"}), when)
						Expect(lists).To(Equal([]string{"alice"}), when)
					}
				}
				Expect(given).To(BeNumerically(">", 0))
			})

			It("fails a rename that has written the entry point alone when a chown gives that to the owner of the bucket", func(ctx SpecContext) {
				refused := 0
				for n, more := 1, true; more; n++ {
					f := newRemovalSite(ctx)
					rec := f.create(ctx, 0)
					// What a rename of radosgw's to n for alice leaves when it stops before
					// it has removed b.
					b := rec.Info.Bucket
					b.Name = "n"
					stopAfter(f.radosgwRename(ctx, rec, b, aliceOwner), 3)
					var rerr, cerr error
					more = f.atOp(n, func() { rerr = f.link(ctx, "bob", "b", "n") }, func() {
						in, err := f.other.GetBucketInstanceUncached(ctx, b)
						Expect(err).NotTo(HaveOccurred())
						in.Info.Owner = bobOwner
						cerr = f.other.ChownBucket(ctx, in, aliceOwner, "Alice")
					})
					when := fmt.Sprintf("at op %d, the rename answering %v and the chown %v", n, rerr, cerr)
					if cerr == nil && rerr != nil {
						refused++
					}
					if rerr != nil {
						continue
					}
					now, err := f.other.GetBucketUncached(ctx, "", "n")
					Expect(err).NotTo(HaveOccurred(), when)
					Expect(now.EntryPoint.Owner.String()).To(Equal(now.Info.Owner.String()), when)
				}
				Expect(refused).To(BeNumerically(">", 0))
			})
		})
	}
})

var _ = Describe("a stopped change of a bucket that cannot be settled", cephtest.CheckCluster, func() {
	junk := func(owner meta.Owner) func(f *removalSite) {
		return func(f *removalSite) {
			pool, oid := driver.OwnerBucketsObj(f.s, owner)
			f.c.Edit(pool.Name, pool.NS, oid, func(o *cephstate.Object) {
				o.Omap["b"], o.Omap["n"] = []byte("x"), []byte("x")
			})
		}
	}
	refused := func(oid string) func(f *removalSite) {
		return func(f *removalSite) {
			f.dead = f.c.On(cephtap.Writes, func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, oid) }).Every().MayTakeNone().Refuse(cephtap.EIO)
		}
	}
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for _, what := range append([]string{"bob's creation of n"}, stoppable...) {
				for _, bad := range []struct {
					why  string
					make func(f *removalSite)
				}{
					{"an entry of alice's list does not decode", junk(aliceOwner)},
					{"an entry of bob's list does not decode", junk(bobOwner)},
					{"the entry point of b takes no write", refused("b")},
					{"the entry point of n takes no write", refused("n")},
					{"no instance takes a write", refused(".bucket.meta.")},
				} {
					It(fmt.Sprintf("keeps one note, one count of requests and one line in the log in ten minutes for 30 passes: %s, when %s", what, bad.why), func(ctx SpecContext) {
						stuck := 0
						for n, more := 0, true; more; n++ {
							f := newRemovalSite(ctx)
							f.create(ctx, 0)
							Expect(f.s.LinkBucketForTest(ctx, bobOwner, meta.BucketID{Name: "gone", ID: "gone", Marker: "gone"})).To(Succeed())
							Expect(f.suspendStored(ctx, "bob")).To(Succeed())
							more = f.dies(n, func() error { return listChanges[what](ctx, f) })
							if len(f.notes()) == 0 {
								continue
							}
							bad.make(f)
							once, twice := f.settleBy(ctx, takenEarly), f.settleBy(ctx, takenEarly)
							GinkgoWriter.Println(f.dead.Hits(), "writes refused")
							if once == nil || twice == nil {
								continue
							}
							stuck++
							sent := f.c.Record(readsOrWrites)
							counts := make([]int, 0, 30)
							logged := []int{len(f.logs.String())}
							for t := range 30 {
								before := len(sent.Ops())
								Expect(f.settleBy(ctx, takenEarly+time.Duration(t)*time.Minute)).NotTo(Succeed())
								counts = append(counts, len(sent.Ops())-before)
								logged = append(logged, len(f.logs.String()))
								Expect(f.notes()).To(HaveLen(1), "after %d writes, at pass %d", n, t)
							}
							Expect(counts).To(HaveEach(counts[0]), "after %d writes", n)
							Expect(counts[0]).To(BeNumerically("<=", 60), "after %d writes", n)
							GinkgoWriter.Println("requests a pass after", n, "writes:", counts[0])
							said := 0
							for t := 1; t < len(logged); t++ {
								if logged[t] != logged[t-1] {
									said++
								}
							}
							Expect(said).To(Equal(2), "passes that logged, after %d writes: %s", n, f.logs.String())
							Expect(f.settleBy(ctx, takenEarly+time.Hour)).To(Succeed())
							Expect(f.notes()).To(BeEmpty())
						}
						GinkgoWriter.Println(stuck, "stops could not be settled")
					})
				}
			}

			It("is settled by the first pass after the fault has gone, its note then dropped at ten minutes", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				for n := 0; ; n++ {
					f = newRemovalSite(ctx)
					f.create(ctx, 0)
					Expect(f.dies(n, func() error { return f.link(ctx, "bob", "b", "") })).To(BeTrue(), "no link stopped between the records")
					if instance, ep, _ := f.owners(ctx); instance == "bob" && ep == "alice" {
						break
					}
				}
				arm := f.c.On(cephtap.Writes, f.c.At(rookMetaPool, rookRoot, "b")).Every().Refuse(cephtap.EIO)
				Expect(f.settleBy(ctx, takenEarly)).NotTo(Succeed())
				arm.Disarm()
				Expect(f.settleBy(ctx, takenEarly)).To(Succeed())
				Expect(f.notes()).To(HaveLen(1))
				wrong, left := f.audit(ctx)
				Expect(wrong).To(BeEmpty())
				Expect(left).To(BeEmpty())
				f.settled(ctx, "at ten minutes")
			})
		})
	}
})

var _ = Describe("the note of a change of a bucket list", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			It("is there for a metadata put of an entry point, from its first write of a list to its end", func(ctx SpecContext) {
				listed := 0
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					f.create(ctx, 0)
					doc, err := f.s.Get(ctx, "bucket", "b")
					Expect(err).NotTo(HaveOccurred())
					f.c.Remove(rookMetaPool, rookRoot, "b")
					f.unlist(aliceOwner, "b")
					more = f.dies(n, func() error { return f.other.Put(ctx, "bucket", "b", doc, op.PutMetadataOptions{}) })
					when := fmt.Sprintf("after %d writes", n)
					if !more {
						Expect(f.notes()).To(BeEmpty(), when)
						break
					}
					if len(f.listing("b")) == 0 {
						continue
					}
					listed++
					Expect(f.notes()).To(HaveLen(1), when)
					f.settled(ctx, when)
					Expect(f.listing("b")).To(Equal([]string{"alice"}), when)
				}
				Expect(listed).To(BeNumerically(">", 0))
			})

			It("stays when a creation could not suspend the bucket of its suspended user, and has it suspended", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				Expect(f.suspendStored(ctx, "bob")).To(Succeed())
				arm := f.c.On(cephtap.Writes, func(o cephtap.Op) bool { return strings.HasPrefix(o.OID, ".bucket.meta.n:") }).Skip(1).Every().Refuse(cephtap.EIO)
				Expect(creates(ctx, f.s, bobOwner, "n")).NotTo(Succeed())
				arm.Disarm()
				rec, err := f.other.GetBucketUncached(ctx, "", "n")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Flags&meta.BucketSuspended).To(BeZero(), "the bucket is open yet")
				Expect(f.notes()).To(HaveLen(1))
				f.settled(ctx, "once the instance takes writes")
				rec, err = f.other.GetBucketUncached(ctx, "", "n")
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Flags & meta.BucketSuspended).NotTo(BeZero())
			})

			for _, c := range []struct{ outer, inner string }{
				{"a link to bob", "a link to carol"},
				{"a chown to bob", "a link to carol"},
				{"a rename to n for bob", "alice's creation of n"},
			} {
				It(fmt.Sprintf("stays when %s is refused, for %s, and its entry could not be taken back", c.outer, c.inner), func(ctx SpecContext) {
					kept := 0
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						var oerr error
						var arm *cephtap.Arm
						more = f.atOp(n, func() { oerr = listChanges[c.outer](ctx, f) }, func() {
							Expect(listChanges[c.inner](ctx, f)).To(Or(Succeed(), HaveOccurred()))
							arm = f.c.On(cephtap.Writes, f.listOf(bobOwner)).Every().MayTakeNone().Refuse(cephtap.EIO)
						})
						hits := 0
						if arm != nil {
							hits = arm.Hits()
							arm.Disarm()
						}
						when := fmt.Sprintf("at op %d, answering %v, %d writes of the list refused", n, oerr, hits)
						if _, left := f.audit(ctx); oerr != nil && len(left) > 0 {
							kept++
							Expect(f.notes()).NotTo(BeEmpty(), when)
						}
						f.settled(ctx, when)
					}
					Expect(kept).To(BeNumerically(">", 0))
				})
			}

			It("is as young as the end of a change that leaves something, however old the change", func(ctx SpecContext) {
				const slow = 9 * time.Minute
				again := 0
				for _, outer := range append([]string{"bob's creation of n"}, stoppable...) {
					for n, more := 1, true; more; n++ {
						f := newRemovalSite(ctx)
						f.create(ctx, 0)
						var oerr error
						more = f.atOp(n, func() { oerr = listChanges[outer](ctx, f) }, func() {
							f.ahead.Add(int64(slow))
							f.dead = f.c.On(cephtap.Writes, func(o cephtap.Op) bool { return o.OID != "list-changes" }).Skip(1).Every().MayTakeNone().Refuse(cephtap.EIO)
						})
						if f.dead != nil {
							GinkgoWriter.Println(f.dead.Hits(), "writes refused")
							f.goOn()
						}
						now := time.Now().Add(time.Duration(f.ahead.Load()))
						for _, at := range f.noteTimes() {
							again++
							Expect(now.Sub(at)).To(BeNumerically("<", time.Minute), "%s at op %d, answering %v", outer, n, oerr)
						}
					}
				}
				Expect(again).To(BeNumerically(">", 10))
			})
		})
	}
})

// What docs/differences.md tells an operator to send for what may be left once a
// note has gone.
var _ = Describe("a bucket that a change left without a note", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for _, c := range []struct {
				how  string
				send func(ctx context.Context, f *removalSite) error
			}{
				{"a suspension of the user sent again", func(ctx context.Context, f *removalSite) error { return f.suspendStored(ctx, "bob") }},
				{"a link of the bucket to its owner", func(ctx context.Context, f *removalSite) error { return f.link(ctx, "bob", "b", "") }},
			} {
				It("is shut, when it is open and its user is suspended, by "+c.how, func(ctx SpecContext) {
					f := newRemovalSite(ctx)
					f.create(ctx, 0)
					Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
					Expect(f.suspendStored(ctx, "bob")).To(Succeed())
					rec, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					rec.Info.Flags &^= meta.BucketSuspended
					Expect(f.other.PutBucketInfo(ctx, rec)).To(Succeed())
					Expect(c.send(ctx, f)).To(Succeed())
					rec, err = f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					Expect(rec.Info.Flags & meta.BucketSuspended).NotTo(BeZero())
				})
			}

			It("has one owner in its records and its lists after a link to the one it is to have and an unlink from the other", func(ctx SpecContext) {
				for _, entered := range []meta.Owner{aliceOwner, bobOwner} {
					f := newRemovalSite(ctx)
					rec := f.create(ctx, 0)
					rec.Info.Owner = bobOwner
					Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
					ep := rec.EntryPoint
					ep.Owner = entered
					_, err := driver.WriteEntryPoint(f.s, ctx, ep, false, rec.EPVersion, meta.ObjVersion{})
					Expect(err).NotTo(HaveOccurred())
					Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
					instance, ep2, _ := f.owners(ctx)
					Expect([]string{instance, ep2}).To(Equal([]string{"bob", "bob"}))
					Expect(f.listing("b")).To(ContainElement("bob"))
					Expect(f.unlinkBy(ctx, f.other, "alice")).To(MatchError(op.ErrInvalidArgument))
					wrong, left := f.audit(ctx)
					Expect(wrong).To(BeEmpty())
					Expect(left).To(BeEmpty())
				}
			})

			It("can be made again, when it is a name whose instance is gone, once its entry point is deleted as metadata", func(ctx SpecContext) {
				f := newApartSite(ctx)
				Expect(creates(ctx, f.s, bobOwner, "n")).To(Succeed())
				rec, err := f.other.GetBucketUncached(ctx, "", "n")
				Expect(err).NotTo(HaveOccurred())
				f.c.Remove(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
				_, err = f.other.GetBucketUncached(ctx, "", "n")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				Expect(creates(ctx, f.other, bobOwner, "n")).To(MatchError(op.ErrNoSuchKey))
				Expect(f.other.Remove(ctx, "bucket", "n")).To(Succeed())
				Expect(f.listing("n")).To(BeEmpty())
				Expect(creates(ctx, f.other, bobOwner, "n")).To(Succeed())
				Expect(f.listing("n")).To(Equal([]string{"bob"}))
			})
		})
	}
})
