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
	"github.com/jhoblitt/rgw-go/internal/op"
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
