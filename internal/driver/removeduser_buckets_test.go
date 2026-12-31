//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// alicesRemovals are the ways an administrator removes alice.
var alicesRemovals = map[string]func(ctx context.Context, f *removalSite) error{
	"a removal": func(ctx context.Context, f *removalSite) error {
		o := op.NewRemoveUser()
		o.UID = *aliceOwner.User
		return f.run(ctx, f.s.Env(), o)
	},
	"a removal with purge-data": func(ctx context.Context, f *removalSite) error { return f.removeUser(ctx, "alice") },
	"the metadata's removal":    func(ctx context.Context, f *removalSite) error { return f.s.Remove(ctx, "user", "alice") },
}

// unlistings are what takes alice's bucket b off her list and leaves a record of
// it that names her.
var unlistings = map[string]func(ctx context.Context, f *removalSite){
	"an unlink": func(ctx context.Context, f *removalSite) {
		GinkgoHelper()
		o := op.NewUnlinkBucket()
		o.UID, o.Bucket = *aliceOwner.User, "b"
		Expect(f.run(ctx, f.other.Env(), o)).To(Succeed())
	},
	"an unlink by radosgw": func(ctx context.Context, f *removalSite) {
		GinkgoHelper()
		Expect(f.byRadosgw(ctx, func(g *adminGateway) int { return g.unlink(ctx, "alice", "b") })).To(Equal(http.StatusOK))
	},
	"a change of owner of radosgw's that stopped before the entry point": func(ctx context.Context, f *removalSite) {
		GinkgoHelper()
		f.radosgwGiveDies(ctx, "b", bobOwner)
	},
	"a chown of radosgw's that stopped between the two records": func(ctx context.Context, f *removalSite) {
		GinkgoHelper()
		f.chownStops(ctx)
	},
}

// lostCreation makes alice's b, and beside it what a creation of b leaves that
// lost the name to it and whose gateway then died: an instance and its index.
func (f *removalSite) lostCreation(ctx context.Context) meta.BucketID {
	GinkgoHelper()
	lost := f.otherCreates(ctx, "b", aliceOwner).Info.Bucket
	f.c.Remove(rookMetaPool, rookRoot, "b")
	f.unlist(aliceOwner, "b")
	Expect(f.otherCreates(ctx, "b", aliceOwner).Info.Bucket.ID).NotTo(Equal(lost.ID))
	return lost
}

var _ = Describe("the removal of a user whom a bucket off the user's list names", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			for how, unlist := range unlistings {
				for what, remove := range alicesRemovals {
					It(fmt.Sprintf("is refused, with the bucket's name, for %s after %s, until a link to another user", what, how), func(ctx SpecContext) {
						f := newRemovalSite(ctx)
						rec := f.create(ctx, 0)
						f.put(ctx, f.s, "k")
						purged := what == "a removal with purge-data"
						if purged {
							f.alsoCreates(ctx, "listed", aliceOwner)
						}
						unlist(ctx, f)
						instance, ep, lists := f.owners(ctx)
						Expect([]string{instance, ep}).To(ContainElement("alice"))
						Expect(lists).NotTo(ContainElement("alice"))
						user := f.c.Object(rookMetaPool, "users.uid", "alice")
						data := f.data(rec)

						writes := f.c.Record(cephtap.Writes)
						err := remove(ctx, f)
						Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
						Expect(op.AsError(err).Message).To(ContainSubstring("bucket b "))
						Expect(writes.Ops()).To(BeEmpty())
						Expect(f.c.Object(rookMetaPool, "users.uid", "alice").Data).To(Equal(user.Data))
						Expect(f.data(rec)).To(Equal(data))
						if purged {
							Expect(f.listing("listed")).To(Equal([]string{"alice"}))
						}

						Expect(f.link(ctx, "carol", "b", "")).To(Succeed())
						Expect(remove(ctx, f)).To(Succeed())
						Expect(f.c.Object(rookMetaPool, "users.uid", "alice")).To(BeNil())
						instance, ep, lists = f.owners(ctx)
						Expect([]string{instance, ep}).To(HaveEach("carol"))
						Expect(lists).To(Equal([]string{"carol"}))
					})
				}
			}

			It("goes through beside another user's unlinked bucket, and what a creation of the user's that stopped left", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.alsoCreates(ctx, "theirs", bobOwner)
				o := op.NewUnlinkBucket()
				o.UID, o.Bucket = *bobOwner.User, "theirs"
				Expect(f.run(ctx, f.other.Env(), o)).To(Succeed())
				rec := f.create(ctx, 0)
				f.c.Remove(rookMetaPool, rookRoot, "b")
				f.unlist(aliceOwner, "b")
				Expect(rec.Info.Owner).To(Equal(aliceOwner))
				f.ahead.Add(int64(op.RemovalClaimLife))
				Expect(alicesRemovals["a removal"](ctx, f)).To(Succeed())
			})

			It("goes through with purge-data after a creation of the user's that stopped at any write", func(ctx SpecContext) {
				for n, more := 0, true; more; n++ {
					f := newRemovalSite(ctx)
					more = f.dies(n, func() error { return creates(ctx, f.s, bobOwner, "n") })
					f.ahead.Add(int64(settleAfter))
					when := fmt.Sprintf("after %d writes", n)
					Expect(f.removeUser(ctx, "bob")).To(Succeed(), when)
					Expect(f.c.Object(rookMetaPool, "users.uid", "bob")).To(BeNil(), when)
					Expect(f.listing("n")).To(BeEmpty(), when)
					// Shards that a creation made before anything named them stay, as radosgw's do.
					f.settled(ctx, when, "an index without an instance")
					Expect(f.c.Objects(rookMetaPool, rookRoot)).To(BeEmpty(), when)
				}
			})

			It("takes with the user an instance a creation that lost the name and died left", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.lostCreation(ctx)
				Expect(alicesRemovals["a removal with purge-data"](ctx, f)).To(MatchError(op.ErrBucketAlreadyExists), "a creation may be under way")
				f.ahead.Add(int64(settleAfter))
				Expect(alicesRemovals["a removal with purge-data"](ctx, f)).To(Succeed())
				Expect(f.c.Objects(rookMetaPool, rookRoot)).To(BeEmpty())
				Expect(f.c.Objects(rookIndexPool, "")).To(BeEmpty())
			})

			It("names an instance its name does not load, and a link of it to another user under a new name clears the way", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				orphan := f.lostCreation(ctx)
				rec, err := f.other.GetBucketInstanceUncached(ctx, orphan)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.other.PutBucketInfo(ctx, rec)).To(Succeed(), "it is written after its creation")
				f.ahead.Add(int64(settleAfter))
				err = alicesRemovals["a removal with purge-data"](ctx, f)
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(op.AsError(err).Message).To(ContainSubstring("bucket-id=" + orphan.ID))

				l := op.NewLinkBucket()
				l.UID, l.Bucket, l.BucketID, l.NewBucketName = *carolOwner.User, "b", orphan.ID, "kept"
				Expect(f.run(ctx, f.other.Env(), l)).To(Succeed())
				Expect(alicesRemovals["a removal with purge-data"](ctx, f)).To(Succeed())
				Expect(f.listing("kept")).To(Equal([]string{"carol"}))
				kept, err := f.other.GetBucketUncached(ctx, "", "kept")
				Expect(err).NotTo(HaveOccurred())
				Expect(kept.Info.Bucket.ID).To(Equal(orphan.ID))
				Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil())
			})

			It("keeps the user's list when a change of radosgw's gave the user a bucket as the user went", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				f.create(ctx, 0)
				from, theirs := driver.OwnerBucketsObj(f.s, aliceOwner)
				to, his := driver.OwnerBucketsObj(f.s, bobOwner)
				f.c.On(cephtap.Writes, f.c.At(rookMetaPool, "users.uid", "bob")).After(func(context.Context, cephtap.Op) {
					entry := f.c.Object(from.Name, from.NS, theirs).Omap["b"]
					f.c.Edit(to.Name, to.NS, his, func(o *cephstate.Object) { o.Omap = map[string][]byte{"b": entry} })
					ep, _, v, err := driver.ReadEntryPoint(f.other, ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					ep.Owner = bobOwner
					_, err = driver.WriteEntryPoint(f.other, ctx, ep, false, v, meta.ObjVersion{})
					Expect(err).NotTo(HaveOccurred())
				}).Send()
				Expect(f.removeUser(ctx, "bob")).To(Succeed())
				Expect(f.c.Object(rookMetaPool, "users.uid", "bob")).To(BeNil())
				Expect(f.listing("b")).To(ConsistOf("alice", "bob"))
			})

			for what, remove := range alicesRemovals {
				for name, unread := range map[string]func(f *removalSite, rec *op.BucketRecord) string{
					"entry point": func(*removalSite, *op.BucketRecord) string { return "theirs" },
					"instance":    func(_ *removalSite, rec *op.BucketRecord) string { return rec.Info.Bucket.InstanceOID() },
				} {
					It(fmt.Sprintf("fails when a bucket's %s cannot be read, for %s", name, what), func(ctx SpecContext) {
						f := newRemovalSite(ctx)
						rec := f.alsoCreates(ctx, "theirs", bobOwner)
						f.c.On(cephtap.Reads, f.c.At(rookMetaPool, rookRoot, unread(f, rec))).Refuse(cephtap.EIO)
						writes := f.c.Record(cephtap.Writes)
						Expect(remove(ctx, f)).To(MatchError(op.ErrUnknown))
						Expect(writes.Ops()).To(BeEmpty())
					})
				}
			}

			It("reads each bucket's two records once", func(ctx SpecContext) {
				f := newRemovalSite(ctx)
				var want []string
				for i := range 3 {
					rec := f.alsoCreates(ctx, fmt.Sprintf("theirs%d", i), bobOwner)
					want = append(want, rec.Info.Bucket.Name, rec.Info.Bucket.InstanceOID())
				}
				reads := f.c.Record(cephtap.Reads, cephtap.In(f.c.Place(rookMetaPool, rookRoot)))
				Expect(alicesRemovals["a removal"](ctx, f)).To(Succeed())
				var got []string
				for _, o := range reads.Ops() {
					got = append(got, o.OID)
				}
				slices.Sort(got)
				slices.Sort(want)
				Expect(got).To(Equal(want))
			})
		})
	}
})
