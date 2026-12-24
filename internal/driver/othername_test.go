package driver_test

import (
	"context"
	"encoding/json"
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
// can fail a listing or hide an object from it, or every write past a number of
// them, as those of a process that stopped there.
type opTap struct {
	*fakerados.Cluster
	reads, listings atomic.Int64
	failList        atomic.Pointer[error]
	hide            atomic.Pointer[string]
	onList          atomic.Pointer[func()]
	stops           atomic.Bool
	writesLeft      atomic.Int64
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

func (p *tappedPool) Write(ctx context.Context, oid string, w *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	if p.tap.stops.Load() && p.tap.writesLeft.Add(-1) < 0 {
		return 0, &radosclient.Error{Errno: int32(syscall.EIO), Op: "write " + oid}
	}
	return p.Pool.Write(ctx, oid, w, flags)
}

func (p *tappedPool) ListObjects(ctx context.Context, fn func(oid, locator string) error) error {
	p.tap.listings.Add(1)
	if on := p.tap.onList.Load(); on != nil {
		(*on)()
	}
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
	return radosgwRenameSteps(ctx, f.c, f.other, rec, to, owner)
}

// radosgwRenameSteps is the writes of radosgw's rename of rec to the name to for
// owner, in its order, made through s, so that the first n of them are what a
// radosgw that died after the n-th left.
func radosgwRenameSteps(ctx context.Context, c cluster, s *driver.Store, rec *op.BucketRecord, to meta.BucketID, owner meta.Owner) []func() {
	from := rec.Info.Bucket
	to.ID, to.Marker = from.ID, from.Marker
	return []func(){
		func() { Expect(driver.UnlinkBucket(s, ctx, rec.Info.Owner, from)).To(Succeed()) },
		func() {
			info, attrs := rec.Info, maps.Clone(rec.Attrs)
			info.Bucket, info.Owner = to, owner
			attrs[meta.AttrACL] = attrsWithACL(owner)[meta.AttrACL]
			Expect(driver.WriteInstanceAttrs(s, ctx, info, attrs)).To(Succeed())
		},
		func() { Expect(s.LinkBucketForTest(ctx, owner, to)).To(Succeed()) },
		func() {
			ep := meta.NewBucketEntryPoint()
			ep.Bucket, ep.Owner, ep.Linked = to, owner, true
			_, err := driver.WriteEntryPoint(s, ctx, ep, true, meta.ObjVersion{}, meta.ObjVersion{Ver: 1, Tag: "to"})
			Expect(err).NotTo(HaveOccurred())
		},
		func() {
			Expect(driver.RemoveEntryPoint(s, ctx, from.Tenant, from.Name, meta.ObjVersion{})).To(Succeed())
		},
		func() { c.Remove(rookMetaPool, rookRoot, from.InstanceOID()) },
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

// reshard is a reshard that moved the index of the bucket of b's name to its
// next generation, removed the old one, and wrote that name's instance alone.
func (f *removalFixture) reshard(ctx context.Context, b meta.BucketID) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, b.Tenant, b.Name)
	Expect(err).NotTo(HaveOccurred())
	from := rec.Info.Layout.Current
	rec.Info.Layout.Current.Gen++
	for shard := range max(from.Layout.Normal.NumShards, 1) {
		src, dst := rec.Info.IndexShardOID(from, shard), rec.Info.IndexShardOID(rec.Info.Layout.Current, shard)
		o := f.c.Object(rookIndexPool, "", src)
		f.c.Put(rookIndexPool, "", dst, nil)
		n := f.c.Object(rookIndexPool, "", dst)
		n.Omap, n.OmapHdr, n.Xattrs = maps.Clone(o.Omap), o.OmapHdr, maps.Clone(o.Xattrs)
		f.c.Remove(rookIndexPool, "", src)
	}
	Expect(f.other.PutBucketInfo(ctx, rec)).To(Succeed())
}

// loader gives the bucket of b another name, which loads its id when loads.
func (f *removalFixture) loader(ctx context.Context, rec *op.BucketRecord, name string, loads bool) {
	GinkgoHelper()
	info := rec.Info
	info.Bucket.Name = name
	Expect(driver.WriteInstanceAttrs(f.other, ctx, info, rec.Attrs)).To(Succeed())
	if loads {
		ep := meta.NewBucketEntryPoint()
		ep.Bucket, ep.Owner, ep.Linked = info.Bucket, info.Owner, true
		_, err := driver.WriteEntryPoint(f.other, ctx, ep, true, meta.ObjVersion{}, meta.ObjVersion{Ver: 1, Tag: name})
		Expect(err).NotTo(HaveOccurred())
	}
}

// createAgain is the old owner's CreateBucket of b, through the gateway that
// made it, as the emulator's two gateways would give two buckets one id.
func (f *removalFixture) createAgain(ctx context.Context) error {
	_, err := f.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: "b", Owner: aliceOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: attrsWithACL(aliceOwner), Exclusive: true,
	})
	return err
}

// link is PUT /admin/bucket of name for uid, renamed when to is not empty.
func (f *removalFixture) link(ctx context.Context, uid, name, to string) error {
	l := op.NewLinkBucket()
	l.UID, l.Bucket, l.NewBucketName = meta.UserID{ID: uid}, name, to
	return f.run(ctx, f.other.Env(), l)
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

				It("leaves it to "+how+" when the old owner's list names it, as radosgw's CreateBucket or failed unlink leaves it", func(ctx SpecContext) {
					f.fill(ctx, 3)
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
					Expect(f.other.LinkBucketForTest(ctx, aliceOwner, rec.Info.Bucket)).To(Succeed())
					Expect(f.lists()).To(ContainElement("alice"))
					Expect(purge(ctx, f)).To(MatchError(op.ErrConcurrentModification))
					f.whole(ctx, renamedTo, bobOwner, 3)
					f.whole(ctx, rec.Info.Bucket, aliceOwner, 3)
					Expect(f.logs.String()).To(ContainSubstring("left the bucket's index and objects to two names"))
				})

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
						if doubt == "the list cannot be read" {
							Expect(f.ops.listings.Load()).To(BeEquivalentTo(1), doubt+" before the abort, and vouches after the claim")
						} else {
							Expect(f.ops.listings.Load()).To(BeEquivalentTo(2), doubt+" before the abort and after the claim")
						}
						Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil(), doubt)
						Expect(f.indexObjects(rec)).To(BeEmpty(), doubt)
						delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "b")
					}
				})
			}

			for n := 1; n <= 6; n++ {
				It(fmt.Sprintf("keeps them from the old owner's CreateBucket and DeleteBucket after write %d of the rename", n), func(ctx SpecContext) {
					f.uploads(ctx, 2)
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), n)
					err := f.createAgain(ctx)
					switch {
					case n < newInstanceWritten:
						// No other name has the bucket yet: it is alice's alone.
						Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
						Expect(f.lists()).To(Equal([]string{"alice"}))
						Expect(f.deleteBucket(ctx)).To(Succeed())
						f.gone(ctx, rec)
						return
					case n < oldNameRemoved:
						Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
						Expect(f.lists()).To(BeEmpty())
						Expect(f.logs.String()).To(ContainSubstring("so it is not put back"))
						Expect(f.deleteBucket(ctx)).To(MatchError(op.ErrConcurrentModification))
						f.whole(ctx, rec.Info.Bucket, aliceOwner, 0)
					default:
						Expect(err).NotTo(HaveOccurred())
						Expect(f.deleteBucket(ctx)).To(Succeed(), "a bucket of its own")
					}
					if n >= newNameWritten {
						f.whole(ctx, renamedTo, bobOwner, 0)
					}
					Expect(f.indexObjects(rec)).NotTo(BeEmpty())
					res, err := f.other.ListObjects(ctx, rec, op.ListObjectsParams{NS: meta.NSMultipart, MaxKeys: 1000})
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Entries).To(HaveLen(2), "the uploads")
				})
			}

			It("has the old owner's CreateBucket put back a lost entry of a bucket of one name, at one listing, and read no more for one listed", func(ctx SpecContext) {
				Expect(f.createAgain(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(f.ops.listings.Load()).To(BeZero())
				pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
				stale := rec.Info.Bucket
				stale.ID += "0"
				for _, lose := range []func(){
					func() { delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "b") },
					func() { Expect(f.other.LinkBucketForTest(ctx, aliceOwner, stale)).To(Succeed()) },
					func() { Expect(f.other.LinkBucketForTest(ctx, aliceOwner, meta.BucketID{Name: "b"})).To(Succeed()) },
				} {
					lose()
					f.ops.listings.Store(0)
					Expect(f.createAgain(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
					Expect(f.ops.listings.Load()).To(BeEquivalentTo(1))
					f.ops.listings.Store(0)
					Expect(f.createAgain(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
					Expect(f.ops.listings.Load()).To(BeZero(), "the list names the bucket by its id again")
				}
			})

			It("has the old owner's CreateBucket leave the list while the zone's buckets cannot be listed", func(ctx SpecContext) {
				pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
				delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "b")
				failed := error(syscall.EIO)
				f.ops.failList.Store(&failed)
				Expect(f.createAgain(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(f.lists()).To(BeEmpty())
				Expect(f.logs.String()).To(ContainSubstring("so it is not put back"))
			})

			It("does not put an entry back for the bucket a name was given meanwhile, when a rename has left that two names", func(ctx SpecContext) {
				Expect(f.s.DeleteBucket(ctx, rec)).To(Succeed())
				Expect(f.createAgain(ctx)).NotTo(HaveOccurred())
				live, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				stopAfter(f.radosgwRename(ctx, live, renamedTo, bobOwner), newNameWritten)
				Expect(live.Info.Bucket.ID).NotTo(Equal(rec.Info.Bucket.ID))
				driver.UnlinkIfRemoved(f.s, ctx, aliceOwner, rec.Info.Bucket)
				Expect(f.lists()).To(BeEmpty())
				Expect(driver.RemoveEntryPoint(f.other, ctx, "", "c", meta.ObjVersion{})).To(Succeed())
				f.c.Remove(rookMetaPool, rookRoot, meta.BucketID{Name: "c", ID: live.Info.Bucket.ID}.InstanceOID())
				driver.UnlinkIfRemoved(f.s, ctx, aliceOwner, rec.Info.Bucket)
				Expect(f.lists()).To(Equal([]string{"alice"}), "one name is left")
			})

			for how, change := range map[string]func(ctx context.Context) error{
				"a link of the old name to its owner": func(ctx context.Context) error {
					return f.link(ctx, "alice", "b", "")
				},
				"a link of the old name to a third user": func(ctx context.Context) error {
					return f.link(ctx, "carol", "b", "")
				},
				"a link of the new name": func(ctx context.Context) error {
					return f.link(ctx, "bob", "c", "")
				},
				"a rename of the old name to a third name": func(ctx context.Context) error {
					return f.link(ctx, "alice", "b", "d")
				},
				"a chown": func(ctx context.Context) error {
					return f.other.ChownBucket(ctx, f.record(ctx, f.other), carolOwner, "carol")
				},
				"a metadata put of the old name's entry point": func(ctx context.Context) error {
					e, err := f.other.Get(ctx, "bucket", "b")
					if err != nil {
						return err
					}
					return f.other.Put(ctx, "bucket", "b", e, op.PutMetadataOptions{})
				},
			} {
				It("refuses "+how+", which would write the bucket into a list, and allows it once one name is left", func(ctx SpecContext) {
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
					Expect(change(ctx)).To(MatchError(op.ErrNamedElsewhere))
					Expect(f.lists()).To(BeEmpty())
					f.whole(ctx, rec.Info.Bucket, aliceOwner, 0)
					f.whole(ctx, renamedTo, bobOwner, 0)
					f.c.FailNextRead(rookMetaPool, rookRoot, "c", syscall.EIO)
					Expect(change(ctx)).To(HaveOccurred())
					failed := error(syscall.EIO)
					f.ops.failList.Store(&failed)
					Expect(change(ctx)).To(MatchError(op.ErrNamedElsewhere))
					f.ops.failList.Store(nil)
					Expect(f.lists()).To(BeEmpty())
					if how == "a link of the new name" {
						Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", meta.ObjVersion{})).To(Succeed())
					} else {
						Expect(driver.RemoveEntryPoint(f.other, ctx, "", "c", meta.ObjVersion{})).To(Succeed())
					}
					Expect(change(ctx)).To(Succeed())
				})
			}

			It("does not write an entry back with the owner's stats", func(ctx SpecContext) {
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
				Expect(driver.SyncOneBucketStats(f.other, ctx, aliceOwner, rec)).To(Succeed())
				Expect(f.lists()).To(BeEmpty())
			})

			for how, remove := range empties {
				for n := newInstanceWritten; n <= 6; n++ {
					It(fmt.Sprintf("keeps the index from %s when the rename makes its first %d writes as the uploads are aborted, or at the claim", how, n), func(ctx SpecContext) {
						for _, when := range []string{"abort", "claim"} {
							if when == "claim" {
								f = newRemovalFixture(ctx, rel)
								rec = f.create(ctx, 0)
							}
							f.uploads(ctx, 2)
							writes := f.radosgwRename(ctx, rec, renamedTo, bobOwner)
							var fired atomic.Bool
							rename := func(*fakerados.Object) {
								if !fired.Swap(true) {
									stopAfter(writes, n)
								}
							}
							if when == "claim" {
								f.c.BeforeWrite(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID(), rename)
							} else {
								for _, oid := range f.indexObjects(rec) {
									f.c.BeforeWrite(rookIndexPool, "", oid, rename)
								}
							}
							err := remove(ctx, f)
							Expect(fired.Load()).To(BeTrue())
							if n <= oldNameRemoved {
								Expect(err).To(MatchError(op.ErrNamedElsewhere), when)
								Expect(f.claim(rec)).To(BeEmpty(), when)
							}
							Expect(f.indexObjects(rec)).NotTo(BeEmpty(), when)
							if n >= newNameWritten {
								f.whole(ctx, renamedTo, bobOwner, 0)
							}
						}
					})
				}

				It("has "+how+" leave no claim behind when its client goes during the listing after the claim", func(ctx SpecContext) {
					pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
					delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "b")
					cctx, cancel := context.WithCancel(ctx)
					defer cancel()
					claimed := false
					on := func() {
						if len(f.claim(rec)) > 0 {
							claimed = true
							cancel()
						}
					}
					f.ops.onList.Store(&on)
					Expect(remove(cctx, f)).To(HaveOccurred())
					Expect(claimed).To(BeTrue())
					Expect(f.claim(rec)).To(BeEmpty())
					f.whole(ctx, rec.Info.Bucket, aliceOwner, 0)
				})

				It("removes by "+how+" the old name whose index went with the new one, once its shards are created empty", func(ctx SpecContext) {
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
					shards := f.indexObjects(rec)
					c, err := f.other.GetBucketUncached(ctx, "", "c")
					Expect(err).NotTo(HaveOccurred())
					Expect(f.s.DeleteBucket(ctx, c)).To(Succeed(), "bob's list names it")
					Expect(f.indexObjects(rec)).To(BeEmpty())
					Expect(remove(ctx, f)).To(HaveOccurred())
					Expect(f.createAgain(ctx)).To(MatchError(op.ErrBucketAlreadyExists))
					for _, oid := range shards {
						f.c.Put(rookIndexPool, "", oid, nil)
					}
					Expect(remove(ctx, f)).To(Succeed())
					f.gone(ctx, rec)
				})

				It("leaves the index to "+how+" when the rename copied a reshard in progress", func(ctx SpecContext) {
					target := rec.Info.Layout.Current
					target.Gen++
					rec.Info.Layout.Resharding, rec.Info.Layout.Target = meta.ReshardInProgress, &target
					Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
					Expect(remove(ctx, f)).To(MatchError(op.ErrNamedElsewhere))
					f.whole(ctx, renamedTo, bobOwner, 0)
				})

				It("leaves the new index to "+how+" when the bucket was resharded through either name since", func(ctx SpecContext) {
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
					f.reshard(ctx, rec.Info.Bucket)
					Expect(remove(ctx, f)).To(MatchError(op.ErrNamedElsewhere))
					f.whole(ctx, rec.Info.Bucket, aliceOwner, 0)

					f = newRemovalFixture(ctx, rel)
					rec = f.create(ctx, 0)
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
					f.reshard(ctx, renamedTo)
					Expect(remove(ctx, f)).To(HaveOccurred())
					f.whole(ctx, renamedTo, bobOwner, 0)
				})
			}

			for how, purge := range purges {
				It("leaves every version to "+how+" of a versioned bucket", func(ctx SpecContext) {
					rec.Info.Flags |= meta.BucketVersioned
					Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
					rec = f.record(ctx, f.s)
					for range 2 {
						f.put(ctx, f.s, "k")
					}
					_, err := f.s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
					versions, data := f.listed(ctx), f.data(rec)
					Expect(versions).To(HaveLen(3), "two versions and a delete marker")
					at := f.atStep(rec, 1, func() { stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten) })
					Expect(purge(ctx, f)).To(MatchError(op.ErrNamedElsewhere))
					Expect(at()).To(BeTrue())
					Expect(f.data(rec)).To(ConsistOf(data))
					c, err := f.other.GetBucketUncached(ctx, "", "c")
					Expect(err).NotTo(HaveOccurred())
					res, err := f.other.ListObjects(ctx, c, op.ListObjectsParams{ListVersions: true, MaxKeys: 1000})
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Entries).To(HaveLen(3))
				})

				It("leaves every object to "+how+" when the bucket was resharded through either name since the rename stopped", func(ctx SpecContext) {
					for i, b := range []meta.BucketID{rec.Info.Bucket, renamedTo} {
						if i > 0 {
							f = newRemovalFixture(ctx, rel)
							rec = f.create(ctx, 0)
						}
						f.fill(ctx, 3)
						at := f.atStep(rec, 1, func() {
							stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
							f.reshard(ctx, b)
						})
						Expect(purge(ctx, f)).To(HaveOccurred())
						Expect(at()).To(BeTrue())
						Expect(f.claim(rec)).To(BeEmpty())
						f.whole(ctx, b, map[string]meta.Owner{"b": aliceOwner, "c": bobOwner}[b.Name], 3)
					}
				})

				It("has "+how+" leave no claim behind when its client goes during the listing", func(ctx SpecContext) {
					f.fill(ctx, 3)
					cctx, cancel := context.WithCancel(ctx)
					defer cancel()
					on := func() { cancel() }
					f.ops.onList.Store(&on)
					Expect(purge(cctx, f)).To(HaveOccurred())
					Expect(cctx.Err()).To(HaveOccurred())
					Expect(f.claim(rec)).To(BeEmpty())
					f.whole(ctx, rec.Info.Bucket, aliceOwner, 3)
				})

				It("is not kept from "+how+" by a malformed name among the zone's bucket instances", func(ctx SpecContext) {
					f.fill(ctx, 3)
					for _, oid := range []string{".bucket.meta.", ".bucket.meta.x", ".bucket.meta.x:"} {
						f.c.Put(rookMetaPool, rookRoot, oid, nil)
					}
					Expect(purge(ctx, f)).To(Succeed())
					f.gone(ctx, rec)
				})

				It("looks past instances no name loads for "+how, func(ctx SpecContext) {
					// Each in turn loads the bucket, so one that does not is listed first.
					for _, loads := range []string{"a", "m", "z"} {
						f = newRemovalFixture(ctx, rel)
						rec = f.create(ctx, 0)
						f.fill(ctx, 3)
						for _, name := range []string{"a", "m", "z"} {
							f.loader(ctx, rec, name, name == loads)
						}
						Expect(purge(ctx, f)).To(MatchError(op.ErrNamedElsewhere), loads)
						f.whole(ctx, rec.Info.Bucket, aliceOwner, 3)
					}
				})
			}

			It("tells the other name by the bucket's id, not its marker", func(ctx SpecContext) {
				rec.Info.Bucket.Marker += ".old"
				Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
				rec = f.record(ctx, f.s)
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
				Expect(f.logs.String()).NotTo(ContainSubstring("could not tell"))
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrNamedElsewhere))
				Expect(f.logs.String()).NotTo(ContainSubstring("could not tell"))
				f.whole(ctx, renamedTo, bobOwner, 0)
			})

			It("refuses to finish a rename while a third name loads the bucket, whichever of the two is listed first", func(ctx SpecContext) {
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
				for _, third := range []string{"a", "z"} {
					f.loader(ctx, rec, third, true)
					Expect(f.link(ctx, "bob", "b", "c")).To(MatchError(op.ErrNamedElsewhere), third)
					Expect(driver.RemoveEntryPoint(f.other, ctx, "", third, meta.ObjVersion{})).To(Succeed())
				}
				Expect(f.link(ctx, "bob", "b", "c")).To(Succeed())
			})

			It("lets a metadata put unlink the old name", func(ctx SpecContext) {
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), newNameWritten)
				e, err := f.other.Get(ctx, "bucket", "b")
				Expect(err).NotTo(HaveOccurred())
				ep, ok := e.Doc.(meta.BucketEntryPoint)
				Expect(ok).To(BeTrue())
				ep.Linked = false
				e.Data, err = json.Marshal(ep)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.other.Put(ctx, "bucket", "b", e, op.PutMetadataOptions{})).To(Succeed())
				Expect(f.lists()).To(BeEmpty())
				Expect(f.deleteBucket(ctx)).To(MatchError(op.ErrNamedElsewhere))
				f.whole(ctx, renamedTo, bobOwner, 0)
			})

			for how, drop := range map[string]func(){
				"the old name still":  func() {},
				"both names' absence": func() { driver.DropCachedEntryPoint(f.s, rec.Info.Bucket) },
			} {
				It("refuses a metadata put that gives the bucket its old name again, on a gateway that caches "+how, func(ctx SpecContext) {
					e, err := f.s.Get(ctx, "bucket", "b")
					Expect(err).NotTo(HaveOccurred())
					_, err = f.s.GetBucket(ctx, "", "c")
					Expect(err).To(MatchError(op.ErrNoSuchBucket))
					f.loseNotifies()
					stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), oldNameRemoved)
					drop()
					Expect(f.s.Put(ctx, "bucket", "b", e, op.PutMetadataOptions{})).To(MatchError(op.ErrBucketAlreadyExists))
					Expect(f.lists()).To(BeEmpty())
					f.whole(ctx, renamedTo, bobOwner, 0)
				})
			}

			It("refuses the renamed bucket while the old instance is left and its owner's list lacks it, until a link puts it back", func(ctx SpecContext) {
				stopAfter(f.radosgwRename(ctx, rec, renamedTo, bobOwner), oldNameRemoved)
				pool, oid := driver.OwnerBucketsObj(f.s, bobOwner)
				delete(f.c.Object(pool.Name, pool.NS, oid).Omap, "c")
				c, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				Expect(f.s.DeleteBucket(ctx, c)).To(MatchError(op.ErrNamedElsewhere))
				Expect(f.link(ctx, "bob", "c", "")).To(Succeed())
				Expect(f.s.DeleteBucket(ctx, c)).To(Succeed())
				Expect(f.indexObjects(rec)).To(BeEmpty())
			})

			It("lists nothing for a chown of a bucket its owner's list names", func(ctx SpecContext) {
				Expect(f.other.ChownBucket(ctx, rec, carolOwner, "carol")).To(Succeed())
				Expect(f.ops.listings.Load()).To(BeZero())
			})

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
