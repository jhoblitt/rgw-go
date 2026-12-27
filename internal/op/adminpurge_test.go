//go:build integration

package op_test

import (
	"context"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("PurgeObjects", cephtest.CheckCluster, func() {
	var x *purgeSite
	BeforeEach(func(ctx SpecContext) { x = newPurgeSite(ctx) })

	Describe("on a versioned bucket", func() {
		BeforeEach(func(ctx SpecContext) {
			x.empty(ctx)
			x.flags(ctx, meta.BucketVersioned)
		})

		It("removes every version of a key whose versions span pages, resuming at the key's versions left", func(ctx SpecContext) {
			x.flags(ctx, 0)
			x.fillNames(ctx, []meta.ObjKey{{Name: "k"}, {Name: "z"}})
			x.flags(ctx, meta.BucketVersioned)
			x.fillVersions(ctx, versionsOf("a", 3))
			x.fillVersions(ctx, versionsOf("k", 15))
			Expect(x.left(ctx)).To(HaveLen(20))
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.left(ctx)).To(BeEmpty(), "a page ending on a version of k it deleted leaves no version of k behind")
			Expect(x.markers()).To(Equal([]string{"@", "k@"}), "the second page at k's first version left")
			x.relisted()
		})

		It("removes every version of many keys whose versions pages end among", func(ctx SpecContext) {
			for _, k := range plainNames("k", 7) {
				x.fillVersions(ctx, versionsOf(k.Name, 3))
			}
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.left(ctx)).To(BeEmpty())
			Expect(x.buckets.lists).To(HaveLen(3), "21 versions, 10 a page")
			x.relisted()
		})

		DescribeTable("names an entry listed without an instance null, so no delete writes a delete marker",
			func(ctx SpecContext, flags uint32) {
				x.flags(ctx, 0)
				x.fillNames(ctx, []meta.ObjKey{{Name: "k"}, {Name: "pre"}})
				x.flags(ctx, meta.BucketVersioned)
				dm, err := x.store.DeleteObject(ctx, x.rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				x.putVersion(ctx, "k", "v2", "x")
				x.flags(ctx, flags)
				Expect(x.left(ctx)).To(Equal([]meta.ObjKey{{Name: "k", Instance: "v2"}, {Name: "k", Instance: dm.VersionID}, {Name: "k"}, {Name: "pre"}}))

				Expect(x.purge(ctx, x.held)).To(Succeed())
				Expect(x.deleted()).To(Equal([]meta.ObjKey{
					{Name: "k", Instance: "v2"},
					{Name: "k", Instance: dm.VersionID},
					{Name: "k", Instance: meta.NullInstance},
					{Name: "pre", Instance: meta.NullInstance},
				}), "a version and a marker by their instances, the null version and a pre-versioning object as null")
				for i, r := range x.objects.removed() {
					Expect(r.p).To(Equal(op.DeleteParams{Unjudged: true, LockDecided: true}), "delete %d checks nothing, as rgw_remove_object passes no condition", i)
				}
				Expect(x.left(ctx)).To(BeEmpty())
			},
			Entry("with versioning enabled", uint32(meta.BucketVersioned)),
			Entry("with versioning suspended, where a delete of the plain key would replace the null version with a marker",
				uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
		)

		It("goes on over a page that mixes entries it cannot remove with ones it removes", func(ctx SpecContext) {
			names := namesOf("m", 15)
			x.fillNames(ctx, names)
			stuck := slices.DeleteFunc(slices.Clone(names), func(k meta.ObjKey) bool { return k.Name[len(k.Name)-1]%3 != 0 })
			Expect(stuck).To(HaveLen(6))
			x.stick(stuck)
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.left(ctx)).To(Equal(stuck), "every entry it could remove is gone")
		})

		It("goes on past a page whose entries a second purge removed first", func(ctx SpecContext) {
			x.fillNames(ctx, namesOf("o", 15))
			x.buckets.listed = func(ctx context.Context, n int, page []op.ObjectEntry) {
				if n > 0 {
					return
				}
				for i := range page {
					_, err := x.store.DeleteObject(ctx, x.rec, page[i].Key, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}
			}
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.left(ctx)).To(BeEmpty(), "the 5 the other purge had not reached")
		})

		It("goes on through a key whose first pages of versions a second purge removed first", func(ctx SpecContext) {
			x.fillVersions(ctx, versionsOf("k", 25))
			x.buckets.listed = func(ctx context.Context, n int, page []op.ObjectEntry) {
				if n > 1 {
					return
				}
				for i := range page {
					_, err := x.store.DeleteObject(ctx, x.rec, page[i].Key, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}
			}
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.left(ctx)).To(BeEmpty(), "two pages that delete nothing start at k, each at another version of it")
			Expect(x.markers()).To(Equal([]string{"@", "k@", "k@"}))
		})

		It("removes versions under a legal hold, on a bucket without object lock", func(ctx SpecContext) {
			x.flags(ctx, 0)
			x.fillNames(ctx, []meta.ObjKey{{Name: "k"}})
			x.flags(ctx, meta.BucketVersioned)
			x.putVersion(ctx, "k", "v2", "x")
			x.hold(ctx, meta.ObjKey{Name: "k", Instance: meta.NullInstance})
			x.hold(ctx, meta.ObjKey{Name: "k", Instance: "v2"})
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.left(ctx)).To(BeEmpty())
		})

		It("deletes again a version, one under a legal hold, that a damaged one below it hid", func(ctx SpecContext) {
			keys := versionsOf("k", 2)
			x.fillVersions(ctx, keys)
			x.hold(ctx, keys[0])
			// What a purge on a record from before versioning leaves of the
			// version below: its list entry, without an instance entry or data.
			x.stick(keys[1:])
			head := x.headOf(keys[1])
			x.site().Site.Remove(head.pool, head.ns, head.oid)
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.deleted()[:2]).To(Equal([]meta.ObjKey{keys[0], keys[0]}))
			Expect(x.objects.removed()[0].err).To(MatchError(op.ErrNoSuchKey))
			Expect(x.objects.removed()[1].err).NotTo(HaveOccurred())
			Expect(x.left(ctx)).To(BeEmpty())
			Expect(x.buckets.lists).To(HaveLen(1), "no page after it lists the version again")
		})

		It("goes on past pages of entries it cannot remove, spread over many names, at the head of the listing", func(ctx SpecContext) {
			names := namesOf("a", 20)
			x.fillNames(ctx, names)
			x.stick(names)
			x.fillVersions(ctx, versionsOf("b", 5))
			Expect(x.purge(ctx, x.held)).To(Succeed())
			Expect(x.left(ctx)).To(Equal(names), "every version of b gone, the entries it cannot remove left")
			Expect(x.markers()).To(Equal([]string{"@", "a0009@", "a0018@"}), "two pages that delete nothing, each starting further on")
		})

		DescribeTable("steps past a key holding more than a page of versions it cannot remove, and purges the keys after it",
			func(ctx SpecContext, before int, want []string) {
				stuck := versionsOf("k", 15)
				x.fillNames(ctx, append(namesOf("a", before), namesOf("m", 5)...))
				x.fillVersions(ctx, stuck)
				x.stick(stuck)
				Expect(x.purge(ctx, x.held)).To(Succeed())
				Expect(x.left(ctx)).To(Equal(stuck), "only k's versions left, for the bucket delete to refuse")
				Expect(x.markers()).To(Equal(want))
				Expect(x.buckets.lists[len(x.buckets.lists)-1]).To(Equal(op.ListObjectsParams{Marker: "k", ListVersions: true, AllowUnordered: true, MaxKeys: 10}),
					"the page past every version of k")
			},
			Entry("at the head of the listing: two pages start at k's first version", 0, []string{"@", "k@", "k@"}),
			Entry("after keys it removes: a page of k's alone, then the same page again", 3, []string{"@", "k@", "k@", "k@"}),
		)

		It("returns a delete's failure other than NoSuchKey, deleting nothing after it", func(ctx SpecContext) {
			keys := versionsOf("k", 3)
			x.fillVersions(ctx, keys)
			x.site().Site.On(cephtap.Writes).Refuse(cephtap.EIO)
			err := x.purge(ctx, x.held)
			Expect(x.objects.removed()).To(HaveLen(1))
			Expect(err).To(And(MatchError(ContainSubstring("input/output error")), Equal(x.objects.removed()[0].err)))
			Expect(x.left(ctx)).To(Equal(keys))
		})
	})

	It("pages a bucket that was never versioned by the next marker, deleting each entry as listed", func(ctx SpecContext) {
		x.empty(ctx)
		x.fillNames(ctx, plainNames("o", 15))
		Expect(x.purge(ctx, x.held)).To(Succeed())
		Expect(x.left(ctx)).To(BeEmpty())
		Expect(x.markers()).To(Equal([]string{"@", "o0009@"}), "radosgw's paging, which skips nothing for a key without versions")
		Expect(x.buckets.lists[1]).To(Equal(op.ListObjectsParams{Marker: "o0009", ListVersions: true, AllowUnordered: true, MaxKeys: 10}))
		Expect(x.deleted()).To(HaveEach(HaveField("Instance", "")), "each key as listed")
	})

	It("asks for a thousand entries a page, as RadosBucket::remove does, and leaves nothing of a bucket that holds more", func(ctx SpecContext) {
		x.empty(ctx)
		x.fillNames(ctx, plainNames("o", 1001))
		Expect(op.PurgeObjects(ctx, x.env, x.held)).To(Succeed())
		Expect(x.left(ctx)).To(BeEmpty())
		Expect(x.markers()).To(Equal([]string{"@", "o0999@"}))
		Expect(x.buckets.lists).To(HaveEach(HaveField("MaxKeys", 1000)))
		Expect(x.deleted()).To(HaveLen(1001))
	})

	Describe("on a bucket versioned or resharded since the page before", func() {
		BeforeEach(func(ctx SpecContext) { x.empty(ctx) })
		// after reads the bucket as held does, but runs change ahead of the
		// n-th read, from 0.
		after := func(n int, change func(ctx context.Context)) op.BucketHold {
			reads := 0
			return func(ctx context.Context) (*op.BucketRecord, error) {
				if reads == n {
					change(ctx)
				}
				reads++
				return x.held(ctx)
			}
		}

		It("deletes no version under the record that says versioning was never enabled", func(ctx SpecContext) {
			x.fillNames(ctx, []meta.ObjKey{{Name: "z"}})
			first := true
			hold := func(ctx context.Context) (*op.BucketRecord, error) {
				rec, err := x.held(ctx)
				if first {
					first = false
					x.flags(ctx, meta.BucketVersioned)
					x.fillVersions(ctx, versionsOf("k", 2))
				}
				return rec, err
			}
			Expect(x.purge(ctx, hold)).To(Succeed())
			Expect(x.left(ctx)).To(BeEmpty())
			Expect(x.objects.removed()).To(HaveLen(3))
			for _, r := range x.objects.removed() {
				Expect(r.rec.Info.Flags).To(Equal(uint32(meta.BucketVersioned)), "the record %s was deleted under", r.key.Name)
			}
			Expect(x.deleted()).To(ContainElement(meta.ObjKey{Name: "z", Instance: meta.NullInstance}))
			Expect(x.markers()).To(Equal([]string{"@", "@"}))
		})

		It("deletes a version an unversioned bucket lists as listed, asking for the record once more", func(ctx SpecContext) {
			x.flags(ctx, meta.BucketVersioned)
			x.fillVersions(ctx, versionsOf("k", 2))
			x.flags(ctx, 0)
			holds := 0
			Expect(x.purge(ctx, func(ctx context.Context) (*op.BucketRecord, error) { holds++; return x.held(ctx) })).To(Succeed())
			Expect(x.deleted()).To(Equal(versionsOf("k", 2)))
			Expect(holds).To(Equal(2))
		})

		It("starts again when a delete is refused for a key written as a version since", func(ctx SpecContext) {
			x.fillNames(ctx, []meta.ObjKey{{Name: "a"}, {Name: "k"}})
			x.buckets.listed = func(ctx context.Context, n int, _ []op.ObjectEntry) {
				if n == 0 {
					x.flags(ctx, meta.BucketVersioned)
					x.putVersion(ctx, "k", "v1", "x")
				}
			}
			Expect(x.purge(ctx, x.held)).To(Succeed())
			var errs []error
			for _, r := range x.objects.removed() {
				errs = append(errs, r.err)
			}
			Expect(errs).To(ContainElement(MatchError(op.ErrVersioningSet)))
			Expect(x.left(ctx)).To(BeEmpty())
		})

		It("lists again from the start when the versioning or the index generation changes between pages", func(ctx SpecContext) {
			x.fillNames(ctx, plainNames("o", 15))
			Expect(x.purge(ctx, after(1, func(ctx context.Context) {
				x.store.Settle(x.rec)
				x.rec = editBucket(ctx, x.store, func(b *op.BucketRecord) {
					pool, ns, from := x.site().Shard(b, "o")
					b.Info.Layout.Current.Gen++
					_, _, to := x.site().Shard(b, "o")
					x.site().Site.CopyShard(pool, ns, from, to)
				})
			}))).To(Succeed())
			Expect(x.markers()).To(Equal([]string{"@", "@"}), "resharded")
			Expect(x.left(ctx)).To(BeEmpty())
			x.fillNames(ctx, plainNames("o", 15))
			Expect(x.purge(ctx, after(1, func(ctx context.Context) { x.flags(ctx, meta.BucketVersioned) }))).To(Succeed())
			Expect(x.markers()[2:4]).To(Equal([]string{"@", "@"}), "versioned")
			Expect(x.left(ctx)).To(BeEmpty())
		})
	})

	Describe("the claim before it", func() {
		var (
			rm    *op.RemoveBucketAdmin
			req   *op.Request
			small []meta.ObjKey // what plain holds
		)
		BeforeEach(func() {
			rm, req = x.removal()
			small = []meta.ObjKey{{Name: "small"}}
		})

		It("judges the bucket again after each write that beats it, and gives up with nothing deleted", func(ctx SpecContext) {
			other := x.rival(ctx)
			x.loseRaces(10, x.instanceOf(), func(ctx context.Context) { editBucket(ctx, other, func(*op.BucketRecord) {}) })
			Expect(op.Run(ctx, rm, req)).To(MatchError(op.ErrRemovalRaced))
			Expect(x.answers(x.instanceOf())).To(And(HaveLen(10), HaveEach(lost)))
			Expect(x.buckets.claims).To(Equal(10))
			Expect(x.left(ctx)).To(Equal(small))
			Expect(x.buckets.releases).To(BeZero(), "it holds no claim to release")
		})
		It("asks past the cache whether the rename a bucket records still holds its name", func(ctx SpecContext) {
			had, err := x.store.CreateBucket(ctx, op.CreateBucketParams{
				Name: "c", Owner: x.alice.Owner, Zonegroup: x.store.ZoneGroup().ID, Placement: x.rec.Info.PlacementRule, Attrs: x.rec.Attrs,
			})
			Expect(err).NotTo(HaveOccurred())
			x.rec = editBucket(ctx, x.store, withAttrs(map[string][]byte{
				op.RenameIntentAttr: op.RenameIntent{SrcName: "plain", DstName: "c", Owner: "alice"}.Encode(),
			}))
			g := staleGateway(ctx, x.site(), "c", func(*op.BucketRecord) { x.lead("c") })
			cached, err := g.GetBucket(ctx, "", "c")
			Expect(err).NotTo(HaveOccurred())
			Expect(cached.Info.Bucket.ID).To(Equal(had.Info.Bucket.ID), "the bucket that had the name before")

			x.buckets.BucketStore, x.env.BucketAdmin = g, g
			Expect(op.Run(ctx, rm, req)).To(MatchError(op.ErrRenamePending))
			Expect(x.buckets.claims).To(BeZero())
			Expect(x.left(ctx)).To(Equal(small))
		})
		It("judges a page's bucket again when another write beats the claim's renewal", func(ctx SpecContext) {
			other := x.rival(ctx)
			// The claim is old enough to renew when the first page asks, and
			// the renewal meets what win stores.
			loses := func(win func(ctx context.Context)) {
				x.buckets.claimed = func() {
					x.late.Add(int64(op.RemovalClaimRenew + time.Second))
					x.loseRaces(1, x.instanceOf(), win)
				}
			}
			loses(func(ctx context.Context) {
				editBucket(ctx, other, func(rec *op.BucketRecord) { delete(rec.Attrs, op.RemovingAttr) }) // the link that beat it
			})
			Expect(op.Run(ctx, rm, req)).To(MatchError(op.ErrRemovalRaced))
			Expect(x.answers(x.instanceOf())).To(HaveExactElements(lost))
			Expect(x.left(ctx)).To(Equal(small))

			loses(func(ctx context.Context) { editBucket(ctx, other, func(*op.BucketRecord) {}) })
			Expect(op.Run(ctx, rm, req)).To(Succeed())
			Expect(x.answers(x.instanceOf())[:2]).To(HaveExactElements(lost, landed), "the renewal, and the one after it")
			_, err := x.held(ctx)
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			Expect(x.stat(ctx, "small").Exists).To(BeFalse())
			Expect(x.buckets.lists).To(And(Not(BeEmpty()), HaveEach(HaveField("MaxKeys", 1000))), "the page of a removal")
		})
		It("is released when the request's context ends the purge", func(ctx SpecContext) {
			rctx, cancel := context.WithCancel(ctx)
			defer cancel()
			x.buckets.listed = func(context.Context, int, []op.ObjectEntry) { cancel() }
			Expect(op.Run(rctx, rm, req)).To(MatchError(context.Canceled))
			Expect(x.buckets.claims).To(Equal(1))
			Expect(x.buckets.releases).To(Equal(1))
			now, err := x.held(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(now.Attrs).NotTo(HaveKey(op.RemovingAttr))
			Expect(x.left(ctx)).To(Equal(small))
		})
		It("goes on to the purge when the versions left unlisted cannot be read", func(ctx SpecContext) {
			x.site().Site.On(cephtap.Reads, func(o cephtap.Op) bool { return o.OID == "rgw-go.unlisted."+x.rec.Info.Bucket.ID }).Refuse(cephtap.EIO)
			Expect(op.Run(ctx, rm, req)).To(Succeed())
			_, err := x.held(ctx)
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			Expect(x.stat(ctx, "small").Exists).To(BeFalse())
		})
		It("deletes nothing of a bucket a rename claims first, or of one re-created under the name", func(ctx SpecContext) {
			c, err := x.store.CreateBucket(ctx, op.CreateBucketParams{
				Name: "c", Owner: x.alice.Owner, Zonegroup: x.store.ZoneGroup().ID, Placement: x.rec.Info.PlacementRule, Attrs: x.rec.Attrs,
			})
			Expect(err).NotTo(HaveOccurred())
			x.rec = editBucket(ctx, x.store, withAttrs(map[string][]byte{
				op.RenameIntentAttr: op.RenameIntent{SrcName: "plain", DstName: "c", Owner: "alice"}.Encode(),
			}))
			x.buckets.claiming = func(context.Context, int) { x.lead("c") }
			Expect(op.Run(ctx, rm, req)).To(MatchError(op.ErrRenamePending))
			Expect(x.buckets.claims).To(Equal(1))

			x.buckets.claiming = nil
			x.rec = editBucket(ctx, x.store, func(rec *op.BucketRecord) { delete(rec.Attrs, op.RenameIntentAttr) })
			Expect(op.Run(ctx, rm, req)).To(MatchError(op.ErrNamedElsewhere))
			Expect(x.buckets.claims).To(Equal(2), "not taken for a lost race")
			Expect(x.left(ctx)).To(Equal(small))

			site := x.site()
			site.Site.Remove(site.Instance(meta.BucketID{Name: "c", ID: x.rec.Info.Bucket.ID}))
			site.Site.Remove(site.EntryPoint(c.Info.Bucket))
			other := x.rival(ctx)
			var made *op.BucketRecord
			x.loseRaces(1, x.instanceOf(), func(ctx context.Context) { made = x.recreate(ctx, other) })
			Expect(op.Run(ctx, rm, req)).To(MatchError(op.ErrRemovalRaced))
			Expect(x.answers(x.instanceOf())).To(HaveExactElements(lost))
			Expect(x.buckets.claims).To(Equal(3), "the new bucket is not claimed")
			Expect(x.objects.removed()).To(BeEmpty())
			now, err := x.held(ctx)
			Expect(err).NotTo(HaveOccurred())
			Expect(now.Info.Bucket.ID).To(Equal(made.Info.Bucket.ID))
		})
	})
})
