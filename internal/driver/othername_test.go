package driver_test

import (
	"context"
	"fmt"
	"maps"
	"sync/atomic"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// opTap counts the reads and the whole object listings sent to a cluster, and
// can fail a listing or hide an object from it.
type opTap struct {
	*fakerados.Cluster
	reads, listings atomic.Int64
	failList        atomic.Pointer[error]
	hide            atomic.Pointer[string]
}

func (t *opTap) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := t.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &tappedPool{Pool: p, tap: t}, nil
}

type tappedPool struct {
	radosclient.Pool
	tap *opTap
}

func (p *tappedPool) Read(ctx context.Context, oid string, rop *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	p.tap.reads.Add(1)
	return p.Pool.Read(ctx, oid, rop, flags)
}

func (p *tappedPool) ListObjects(ctx context.Context, fn func(oid, locator string) error) error {
	p.tap.listings.Add(1)
	if err := p.tap.failList.Load(); err != nil {
		return *err
	}
	hide := p.tap.hide.Load()
	return p.Pool.ListObjects(ctx, func(oid, locator string) error {
		if hide != nil && oid == *hide {
			return nil
		}
		return fn(oid, locator)
	})
}

// radosgwRename is the writes of radosgw's rename of rec to the name to for
// owner, in its order, made through the gateway that is not f.s.
func (f *removalFixture) radosgwRename(ctx context.Context, rec *op.BucketRecord, to meta.BucketID, owner meta.Owner) []func() {
	from := rec.Info.Bucket
	to.ID, to.Marker = from.ID, from.Marker
	return []func(){
		func() {
			pool, oid := driver.OwnerBucketsObj(f.s, rec.Info.Owner)
			delete(f.c.Object(pool.Name, pool.NS, oid).Omap, from.Name)
		},
		func() {
			info, attrs := rec.Info, maps.Clone(rec.Attrs)
			info.Bucket, info.Owner = to, owner
			attrs[meta.AttrACL] = attrsWithACL(owner)[meta.AttrACL]
			Expect(driver.WriteInstanceAttrs(f.other, ctx, info, attrs)).To(Succeed())
		},
		func() { Expect(f.other.LinkBucketForTest(ctx, owner, to)).To(Succeed()) },
		func() {
			ep := meta.NewBucketEntryPoint()
			ep.Bucket, ep.Owner, ep.Linked = to, owner, true
			_, err := driver.WriteEntryPoint(f.other, ctx, ep, true, meta.ObjVersion{}, meta.ObjVersion{Ver: 1, Tag: "to"})
			Expect(err).NotTo(HaveOccurred())
		},
		func() {
			Expect(driver.RemoveEntryPoint(f.other, ctx, from.Tenant, from.Name, meta.ObjVersion{})).To(Succeed())
		},
		func() { f.c.Remove(rookMetaPool, rookRoot, from.InstanceOID()) },
	}
}

// newNameWritten and oldNameRemoved are the writes of radosgwRename that give
// the bucket its second name and take its first.
const (
	newInstanceWritten = 2
	newNameWritten     = 4
	oldNameRemoved     = 5
)

// stopAfter runs the first n of a rename's writes.
func stopAfter(writes []func(), n int) {
	for _, w := range writes[:n] {
		w()
	}
}

// whole checks that the bucket under the name of b is owner's, with its index
// and the n objects it lists.
func (f *removalFixture) whole(ctx context.Context, b meta.BucketID, owner meta.Owner, n int) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, b.Tenant, b.Name)
	Expect(err).NotTo(HaveOccurred())
	Expect(rec.Info.Owner).To(Equal(owner))
	Expect(f.data(rec)).To(HaveLen(n), "its objects")
	Expect(f.indexObjects(rec)).NotTo(BeEmpty(), "its index")
	res, err := f.other.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 1000})
	Expect(err).NotTo(HaveOccurred())
	Expect(res.Entries).To(HaveLen(n), "what it lists")
}

// deleteBucket is S3's DELETE of b, past its permission check.
func (f *removalFixture) deleteBucket(ctx context.Context) error {
	o, r := &op.DeleteBucket{}, &op.Request{Env: f.s.Env(), Bucket: "b"}
	if err := o.Init(ctx, r); err != nil {
		return err
	}
	return o.Execute(ctx, r)
}

// renamedTo is the new name the specs' rename gives b.
var renamedTo = meta.BucketID{Name: "c"}

// purges are the admin removals that delete what b holds.
var purges = map[string]func(ctx context.Context, f *removalFixture) error{
	"a purge":                 func(ctx context.Context, f *removalFixture) error { return f.removeBucket(ctx, false) },
	"a purge with bypass-gc":  func(ctx context.Context, f *removalFixture) error { return f.removeBucket(ctx, true) },
	"the old owner's removal": func(ctx context.Context, f *removalFixture) error { return f.removeUser(ctx, "alice") },
}

// empties are the removals of b, which must be empty.
var empties = map[string]func(ctx context.Context, f *removalFixture) error{
	"the admin removal without a purge": func(ctx context.Context, f *removalFixture) error {
		o := op.NewRemoveBucketAdmin()
		o.Bucket = "b"
		return f.run(ctx, f.s.Env(), o)
	},
	"S3's DeleteBucket": func(ctx context.Context, f *removalFixture) error { return f.deleteBucket(ctx) },
}

var _ = Describe("a removal of a bucket radosgw's rename left two names", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var (
				f   *removalFixture
				rec *op.BucketRecord
			)
			BeforeEach(func(ctx SpecContext) {
				f = newRemovalFixture(ctx, rel)
				rec = f.create(ctx, 0)
			})
			for how, purge := range purges {
				for n := newInstanceWritten; n <= 6; n++ {
					It(fmt.Sprintf("leaves every object and the index to %s, by the old name, after write %d of the rename", how, n), func(ctx SpecContext) {
						f.fill(ctx, 3)
						writes := f.radosgwRename(ctx, rec, renamedTo, bobOwner)
						// The rename runs once the removal has read what it starts
						// from, alice's list or the name.
						at := f.atStep(rec, 1, func() { stopAfter(writes, n) })
						err := purge(ctx, f)
						Expect(at()).To(BeTrue())
						if n < oldNameRemoved {
							Expect(err).To(MatchError(op.ErrConcurrentModification))
							f.whole(ctx, rec.Info.Bucket, aliceOwner, 3)
							Expect(f.claim(rec)).To(BeEmpty())
							stopAfter(writes[n:], len(writes)-n)
						} else if n == oldNameRemoved || how != "the old owner's removal" {
							Expect(err).To(HaveOccurred())
						}
						f.whole(ctx, renamedTo, bobOwner, 3)
						Expect(f.logs.String()).NotTo(ContainSubstring("could not"))
					})
				}

				for vouch, again := range map[string]func(ctx context.Context){
					"the rename's removal of the entry failed": func(ctx context.Context) {
						Expect(f.other.LinkBucketForTest(ctx, aliceOwner, rec.Info.Bucket)).To(Succeed())
					},
					"the old owner created the bucket again": func(ctx context.Context) {
						_, err := f.other.CreateBucket(ctx, op.CreateBucketParams{
							Name: "b", Owner: aliceOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
							Attrs: attrsWithACL(aliceOwner), Exclusive: true,
						})
						Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
					},
				} {
					It("leaves it to "+how+" when the old owner's list names it, as "+vouch, func(ctx SpecContext) {
						f.fill(ctx, 3)
						stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
						again(ctx)
						Expect(f.lists()).To(ContainElement("alice"))
						Expect(purge(ctx, f)).To(MatchError(op.ErrConcurrentModification))
						f.whole(ctx, renamedTo, bobOwner, 3)
						f.whole(ctx, rec.Info.Bucket, aliceOwner, 3)
						Expect(f.logs.String()).To(ContainSubstring("left the bucket's index and objects to two names"))
					})
				}

				It("leaves it to "+how+" while the zone's buckets cannot be listed, and removes one of one name once they can", func(ctx SpecContext) {
					f.fill(ctx, 3)
					failed := error(syscall.EIO)
					f.ops.failList.Store(&failed)
					Expect(purge(ctx, f)).To(MatchError(op.ErrConcurrentModification))
					f.whole(ctx, rec.Info.Bucket, aliceOwner, 3)
					Expect(f.claim(rec)).To(BeEmpty())
					f.ops.failList.Store(nil)
					Expect(purge(ctx, f)).To(Succeed())
					f.gone(ctx, rec)
				})

				It("removes by "+how+" a bucket no list names, whose rename has written nothing more", func(ctx SpecContext) {
					f.fill(ctx, 3)
					if how == "the old owner's removal" {
						at := f.atStep(rec, 1, func() { stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), 1) })
						Expect(purge(ctx, f)).To(Succeed())
						Expect(at()).To(BeTrue())
					} else {
						stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), 1)
						Expect(purge(ctx, f)).To(Succeed())
					}
					f.gone(ctx, rec)
				})
			}

			It("leaves it to a purge when the listing lacks the bucket itself", func(ctx SpecContext) {
				f.fill(ctx, 3)
				own := rec.Info.Bucket.InstanceOID()
				f.ops.hide.Store(&own)
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrConcurrentModification))
				f.whole(ctx, rec.Info.Bucket, aliceOwner, 3)
			})

			It("leaves it to a purge when the other name's entry point cannot be read", func(ctx SpecContext) {
				f.fill(ctx, 3)
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
				Expect(f.other.LinkBucketForTest(ctx, aliceOwner, rec.Info.Bucket)).To(Succeed())
				f.c.FailNextRead(rookMetaPool, rookRoot, "c", syscall.EIO)
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrConcurrentModification))
				f.whole(ctx, renamedTo, bobOwner, 3)
			})

			It("leaves it to a purge on a gateway that still caches the other name's absence", func(ctx SpecContext) {
				f.fill(ctx, 3)
				_, err := f.s.GetBucket(ctx, "", "c")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				f.missed(ctx, func() {
					f.keepListed(aliceOwner, func() { stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten) })
				})
				_, err = f.s.GetBucket(ctx, "", "c")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrConcurrentModification))
				f.whole(ctx, renamedTo, bobOwner, 3)
			})

			It("leaves it to a purge by the new name while the old one loads it, and not once that is gone", func(ctx SpecContext) {
				f.fill(ctx, 3)
				writes := f.radosgwRename(ctx, rec, renamedTo, bobOwner)
				stopAfter(writes, newNameWritten)
				o := op.NewRemoveBucketAdmin()
				o.Bucket, o.PurgeObjects = "c", true
				Expect(f.run(ctx, f.s.Env(), o)).To(MatchError(op.ErrConcurrentModification))
				f.whole(ctx, renamedTo, bobOwner, 3)
				writes[newNameWritten]()
				Expect(f.run(ctx, f.s.Env(), o)).To(Succeed(), "the old instance, which no name loads, does not keep it")
				Expect(f.data(rec)).To(BeEmpty())
				Expect(f.indexObjects(rec)).To(BeEmpty())
			})

			It("leaves a bucket whose rename moved it to another tenant of the same owner, whose list names both alike", func(ctx SpecContext) {
				f.fill(ctx, 3)
				to := meta.BucketID{Tenant: "t", Name: "b"}
				stopAfter(f.radosgwRename(ctx, rec, to, aliceOwner), newNameWritten)
				Expect(f.lists()).To(Equal([]string{"alice"}))
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrConcurrentModification))
				f.whole(ctx, to, aliceOwner, 3)
			})

			It("lets rgw-go's link finish the rename, and the purge of the new name then", func(ctx SpecContext) {
				f.fill(ctx, 3)
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrConcurrentModification))
				l := op.NewLinkBucket()
				l.UID, l.Bucket, l.NewBucketName = meta.UserID{ID: "bob"}, "b", "c"
				Expect(f.run(ctx, f.other.Env(), l)).To(Succeed())
				f.whole(ctx, renamedTo, bobOwner, 3)
				_, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				Expect(f.removeUser(ctx, "bob")).To(Succeed())
				Expect(f.data(rec)).To(BeEmpty())
				Expect(f.indexObjects(rec)).To(BeEmpty())
			})

			It("removes a bucket whose rename wrote no entry point once a link puts it back in its owner's list", func(ctx SpecContext) {
				f.fill(ctx, 3)
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten-1)
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrConcurrentModification))
				l := op.NewLinkBucket()
				l.UID, l.Bucket = meta.UserID{ID: "alice"}, "b"
				Expect(f.run(ctx, f.other.Env(), l)).To(Succeed())
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})

			for how, remove := range empties {
				It("keeps the index and the uploads of the other name from "+how, func(ctx SpecContext) {
					left := f.uploads(ctx, 2)
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
					Expect(remove(ctx, f)).To(MatchError(op.ErrConcurrentModification))
					f.whole(ctx, renamedTo, bobOwner, 0)
					Expect(left()).To(HaveLen(2))
					Expect(f.claim(rec)).To(BeEmpty())
				})

				It("lists the zone's buckets for "+how+" only when the owner's list and the ACL do not vouch for it", func(ctx SpecContext) {
					Expect(remove(ctx, f)).To(Succeed())
					Expect(f.ops.listings.Load()).To(BeZero())
					f.gone(ctx, rec)

					pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
					for doubt, change := range map[string]func(rec *op.BucketRecord){
						"the list lacks it": func(*op.BucketRecord) { delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "b") },
						"the list names another bucket": func(rec *op.BucketRecord) {
							other := rec.Info.Bucket
							other.ID += "0"
							Expect(f.other.LinkBucketForTest(ctx, aliceOwner, other)).To(Succeed())
						},
						"the list cannot be read": func(*op.BucketRecord) { f.c.FailNextRead(pool.Name, pool.NS, oid, syscall.EIO) },
						"the ACL is another owner's": func(rec *op.BucketRecord) {
							rec.Attrs[meta.AttrACL] = attrsWithACL(bobOwner)[meta.AttrACL]
							Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
						},
						"the ACL does not decode": func(rec *op.BucketRecord) {
							rec.Attrs[meta.AttrACL] = []byte{1}
							Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
						},
						"there is no ACL": func(rec *op.BucketRecord) {
							delete(rec.Attrs, meta.AttrACL)
							Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
						},
					} {
						rec = f.create(ctx, 0)
						change(rec)
						f.ops.listings.Store(0)
						Expect(remove(ctx, f)).To(Succeed(), doubt)
						Expect(f.ops.listings.Load()).To(BeEquivalentTo(1), doubt)
						Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil(), doubt)
						Expect(f.indexObjects(rec)).To(BeEmpty(), doubt)
						delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "b")
					}
				})
			}

			It("takes an account's list and a tenant's bucket as it takes a user's", func(ctx SpecContext) {
				acct := meta.AccountOwner("RGW00000000000000001")
				a := meta.NewAccountInfo()
				a.ID, a.Name = acct.Account, "acme"
				Expect(f.s.PutAccount(ctx, &op.AccountRecord{Info: a}, nil, op.PutAccountOptions{Exclusive: true})).To(Succeed())
				tenanted := meta.UserOwner(meta.UserID{Tenant: "t", ID: "dan"})
				for _, own := range []struct {
					tenant string
					owner  meta.Owner
				}{{"", acct}, {"t", tenanted}} {
					create := func() *op.BucketRecord {
						rec, err := f.s.CreateBucket(ctx, op.CreateBucketParams{
							Tenant: own.tenant, Name: "d", Owner: own.owner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
							Attrs: attrsWithACL(own.owner), Exclusive: true,
						})
						Expect(err).NotTo(HaveOccurred())
						return rec
					}
					f.ops.listings.Store(0)
					Expect(f.s.DeleteBucket(ctx, create())).To(Succeed())
					Expect(f.ops.listings.Load()).To(BeZero(), own.owner.String())

					two := create()
					to := meta.BucketID{Tenant: own.tenant, Name: "e"}
					stopAfter(f.radosgwRename(ctx, two, to, bobOwner), newNameWritten)
					Expect(f.s.DeleteBucket(ctx, two)).To(MatchError(op.ErrConcurrentModification), own.owner.String())
					f.whole(ctx, to, bobOwner, 0)
					stopAfter(f.radosgwRename(ctx, two, to, bobOwner)[newNameWritten:], 2)
				}
			})
		})
	}
})
