package driver_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// removalFixture is two gateways on one cluster: s, which runs the admin
// removals with its metadata cache on, and other, whose changes s may miss.
type removalFixture struct {
	c        *fakerados.Cluster
	s, other *driver.Store
	logs     *syncBuffer
	ahead    atomic.Int64 // how far both gateways' clocks have moved
	ops      *opTap       // what both gateways send
}

const removalControl = "ceph-objectstore.rgw.control"

func newRemovalFixture(ctx context.Context, rel denc.Release) *removalFixture {
	GinkgoHelper()
	f := &removalFixture{c: newPutCluster(), logs: &syncBuffer{}}
	DeferCleanup(driver.CaptureLog(f.logs))
	for _, name := range []string{"bob", "carol"} {
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: name}, name
		seedUser(f.c, u, nil, meta.ObjVersion{Ver: 1, Tag: name})
	}
	f.ops = &opTap{Cluster: f.c}
	for _, st := range []**driver.Store{&f.s, &f.other} {
		var err error
		*st, err = driver.Open(ctx, f.ops, conf(nil), driver.Options{Release: &rel})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup((*st).Close)
		driver.SetClock(*st, func() time.Time { return time.Now().Add(time.Duration(f.ahead.Load())) })
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	go func() { done <- driver.WatchControlForTest(runCtx, f.s) }()
	DeferCleanup(func() {
		cancel()
		Eventually(done).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive())
	})
	// The log's "all control watches registered" comes before the cache is on.
	Eventually(func() bool { return driver.CacheEnabledForTest(f.s) }).WithTimeout(5*time.Second).WithPolling(time.Millisecond).
		Should(BeTrue(), "the metadata cache on")
	return f
}

// create makes alice's bucket b with flags and leaves its record in s's
// cache.
func (f *removalFixture) create(ctx context.Context, flags uint32) *op.BucketRecord {
	GinkgoHelper()
	rec, err := f.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: "b", Owner: aliceOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: attrsWithACL(aliceOwner), Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	if flags != 0 {
		rec.Info.Flags |= flags
		Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
	}
	return f.record(ctx, f.s)
}

func (f *removalFixture) record(ctx context.Context, st *driver.Store) *op.BucketRecord {
	GinkgoHelper()
	rec, err := st.GetBucket(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	return rec
}

func (f *removalFixture) put(ctx context.Context, st *driver.Store, name string) meta.ObjKey {
	GinkgoHelper()
	rec := f.record(ctx, st)
	key := meta.ObjKey{Name: name}
	if rec.Info.VersioningEnabled() {
		key.Instance = meta.NewInstance()
	}
	_, err := st.PutObject(ctx, rec, key, strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1})
	Expect(err).NotTo(HaveOccurred())
	settle(st)
	return key
}

// loseNotifies makes every later cache notify fail, so that s keeps what its
// cache holds.
func (f *removalFixture) loseNotifies() {
	for i := range 8 {
		f.c.FailNotify(removalControl, "", "notify."+strconv.Itoa(i), 100000, radosclient.ErrTimedOut)
	}
}

// missed runs change, another gateway's, with its notifies lost, and checks
// that s's cache still holds the bucket's record from before it.
func (f *removalFixture) missed(ctx context.Context, change func()) {
	GinkgoHelper()
	before := f.record(ctx, f.s)
	f.loseNotifies()
	change()
	Expect(f.record(ctx, f.s).Version).To(Equal(before.Version), "s's cache still holds the old record")
	Expect(f.record(ctx, f.s).EPVersion).To(Equal(before.EPVersion), "and the old entry point")
}

// keepListed runs change and puts owner's list entry for b back as it was, as
// a link that failed to remove it leaves it.
func (f *removalFixture) keepListed(owner meta.Owner, change func()) {
	GinkgoHelper()
	pool, oid := driver.OwnerBucketsObj(f.s, owner)
	entry := f.c.Object(pool.Name, pool.NS, oid).Omap["b"]
	Expect(entry).NotTo(BeEmpty())
	change()
	f.c.Object(pool.Name, pool.NS, oid).Omap["b"] = entry
}

func (f *removalFixture) run(ctx context.Context, env *op.Env, o op.Op) error {
	admin := meta.NewUserInfo()
	admin.UserID = meta.UserID{ID: "admin"}
	return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{
		User: &admin, Owner: meta.UserOwner(admin.UserID), OpMask: op.OpTypeAll, Caps: meta.Caps{"buckets": meta.CapAll, "users": meta.CapAll},
	}})
}

// removeUser is DELETE /admin/user with purge-data for uid through s.
func (f *removalFixture) removeUser(ctx context.Context, uid string) error {
	o := op.NewRemoveUser()
	o.UID, o.PurgeData = meta.UserID{ID: uid}, true
	return f.run(ctx, f.s.Env(), o)
}

// removeBucket is DELETE /admin/bucket of b through s, with purge-objects or
// bypass-gc.
func (f *removalFixture) removeBucket(ctx context.Context, bypass bool) error {
	o := op.NewRemoveBucketAdmin()
	o.Bucket, o.PurgeObjects, o.BypassGC = "b", !bypass, bypass
	return f.run(ctx, f.s.Env(), o)
}

// listed is every version b lists.
func (f *removalFixture) listed(ctx context.Context) []meta.ObjKey {
	GinkgoHelper()
	settle(f.s)
	settle(f.other)
	res, err := f.other.ListObjects(ctx, f.record(ctx, f.other), op.ListObjectsParams{ListVersions: true, MaxKeys: 10000})
	Expect(err).NotTo(HaveOccurred())
	keys := []meta.ObjKey{}
	for i := range res.Entries {
		keys = append(keys, res.Entries[i].Key)
	}
	return keys
}

// data is the data pool's objects of the bucket rec.
func (f *removalFixture) data(rec *op.BucketRecord) []string {
	settle(f.s)
	settle(f.other)
	oids := []string{}
	for oid := range maps.Keys(f.c.Objects(testDataPool, "")) {
		if strings.HasPrefix(oid, rec.Info.Bucket.Marker+"_") {
			oids = append(oids, oid)
		}
	}
	return oids
}

// indexObjects is the index shards left of the bucket rec.
func (f *removalFixture) indexObjects(rec *op.BucketRecord) []string {
	oids := []string{}
	for oid := range maps.Keys(f.c.Objects(rookIndexPool, "")) {
		if strings.HasPrefix(oid, ".dir."+rec.Info.Bucket.ID) {
			oids = append(oids, oid)
		}
	}
	return oids
}

// gone checks that nothing of the bucket rec is left but its garbage.
func (f *removalFixture) gone(ctx context.Context, rec *op.BucketRecord) {
	GinkgoHelper()
	Expect(f.data(rec)).To(BeEmpty(), "no data")
	Expect(f.indexObjects(rec)).To(BeEmpty(), "no index")
	Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil(), "no entry point")
	Expect(f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(BeNil(), "no instance")
}

// owners is who holds b: the instance's owner, the entry point's, and the
// users whose bucket lists name it.
func (f *removalFixture) owners(ctx context.Context) (instance, entryPoint string, lists []string) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	return rec.Info.Owner.String(), rec.EntryPoint.Owner.String(), f.lists()
}

// lists is the users whose bucket lists name b.
func (f *removalFixture) lists() []string { return f.listing("b") }

// listing are the owners whose lists name the bucket under name.
func (f *removalFixture) listing(name string) []string {
	lists := []string{}
	for _, owner := range []meta.Owner{aliceOwner, bobOwner, carolOwner} {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		if o := f.c.Object(pool.Name, pool.NS, oid); o != nil && len(o.Omap[name]) > 0 {
			lists = append(lists, owner.String())
		}
	}
	return lists
}

// fill puts n objects in b.
func (f *removalFixture) fill(ctx context.Context, n int) {
	GinkgoHelper()
	rec := f.record(ctx, f.s)
	rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
	for i := range n {
		_, err := f.s.PutObject(ctx, rec, meta.ObjKey{Name: fmt.Sprintf("k%04d", i)}, strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1})
		Expect(err).NotTo(HaveOccurred())
	}
	settle(f.s)
}

// onFirstDelete runs change once, when the removal deletes the first of rec's
// objects.
func (f *removalFixture) onFirstDelete(rec *op.BucketRecord, change func()) {
	var done atomic.Bool
	for _, oid := range f.data(rec) {
		f.c.BeforeWrite(testDataPool, "", oid, func(*fakerados.Object) {
			if !done.Swap(true) {
				change()
			}
		})
	}
}

// atStep runs change at the n-th time, from 1, that anything reads or writes
// b's entry point or its instance, and reports whether there was one.
func (f *removalFixture) atStep(rec *op.BucketRecord, n int, change func()) (reached func() bool) {
	var (
		mu    sync.Mutex
		steps int
	)
	step := func() {
		mu.Lock()
		steps++
		now := steps == n
		mu.Unlock()
		if now {
			change()
		}
	}
	for _, oid := range []string{"b", rec.Info.Bucket.InstanceOID()} {
		f.c.BeforeRead(rookMetaPool, rookRoot, oid, step)
		f.c.BeforeWrite(rookMetaPool, rookRoot, oid, func(*fakerados.Object) { step() })
	}
	return func() bool {
		for _, oid := range []string{"b", rec.Info.Bucket.InstanceOID()} {
			f.c.BeforeRead(rookMetaPool, rookRoot, oid, nil)
			f.c.BeforeWrite(rookMetaPool, rookRoot, oid, nil)
		}
		mu.Lock()
		defer mu.Unlock()
		return steps >= n
	}
}

// die runs fn and ends its goroutine at the n-th write, from 1, to b's
// metadata, its owners' lists or its data, as a gateway that dies there does,
// and reports whether it got that far.
func (f *removalFixture) die(rec *op.BucketRecord, n int, fn func() error) bool {
	GinkgoHelper()
	type object struct{ pool, ns, oid string }
	objects := []object{{rookMetaPool, rookRoot, "b"}, {rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()}}
	for _, owner := range []meta.Owner{aliceOwner, bobOwner} {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		objects = append(objects, object{pool.Name, pool.NS, oid})
	}
	for _, oid := range f.data(rec) {
		objects = append(objects, object{testDataPool, "", oid})
	}
	var steps atomic.Int64
	for _, o := range objects {
		f.c.BeforeWrite(o.pool, o.ns, o.oid, func(*fakerados.Object) {
			if steps.Add(1) == int64(n) {
				runtime.Goexit()
			}
		})
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := fn(); err != nil {
			GinkgoWriter.Println("the request that was to die answered", err)
		}
	}()
	Eventually(done).WithTimeout(30 * time.Second).Should(BeClosed())
	for _, o := range objects {
		f.c.BeforeWrite(o.pool, o.ns, o.oid, nil)
	}
	return steps.Load() >= int64(n)
}

// takeName leaves b as a removal that died after it took the name does: its
// instance claimed, and nothing naming it but alice's list.
func (f *removalFixture) takeName(ctx context.Context) {
	GinkgoHelper()
	cur, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.other.ClaimRemoval(ctx, cur)
	Expect(err).NotTo(HaveOccurred())
	Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", cur.EPVersion)).To(Succeed())
	Expect(f.lists()).To(Equal([]string{"alice"}))
}

// linkByID is PUT /admin/bucket of b by its bucket id for uid, through other.
func (f *removalFixture) linkByID(ctx context.Context, rec *op.BucketRecord, uid string) error {
	l := op.NewLinkBucket()
	l.UID, l.Bucket, l.BucketID = meta.UserID{ID: uid}, "b", rec.Info.Bucket.ID
	return f.run(ctx, f.other.Env(), l)
}

// uploads makes n uploads in b, and is the names of the ones it has.
func (f *removalFixture) uploads(ctx context.Context, n int) (left func() []string) {
	GinkgoHelper()
	rec := f.record(ctx, f.s)
	for i := range n {
		_, err := f.s.CreateUpload(ctx, rec, meta.ObjKey{Name: fmt.Sprintf("u%04d", i)}, op.UploadParams{
			Owner: aliceOwner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(aliceOwner),
		})
		Expect(err).NotTo(HaveOccurred())
	}
	settle(f.s)
	return func() []string {
		GinkgoHelper()
		settle(f.s)
		res, err := f.other.ListObjects(ctx, f.record(ctx, f.other), op.ListObjectsParams{NS: meta.NSMultipart, MaxKeys: 10000})
		Expect(err).NotTo(HaveOccurred())
		names := []string{}
		for i := range res.Entries {
			names = append(names, res.Entries[i].Key.Name)
		}
		return names
	}
}

// onDelete runs change with the number, from 1, of each write to rec's data.
func (f *removalFixture) onDelete(rec *op.BucketRecord, change func(n int64)) {
	var n atomic.Int64
	for _, oid := range f.data(rec) {
		f.c.BeforeWrite(testDataPool, "", oid, func(*fakerados.Object) { change(n.Add(1)) })
	}
}

// claim is the removal's claim b's instance carries, or nil.
func (f *removalFixture) claim(rec *op.BucketRecord) []byte {
	return f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()).Xattrs[op.RemovingAttr]
}

// giveaways are the ways another gateway gives the bucket to bob.
var giveaways = map[string]func(ctx context.Context, other *driver.Store, rec *op.BucketRecord) error{
	"link": func(ctx context.Context, other *driver.Store, rec *op.BucketRecord) error {
		return other.ChangeBucketOwner(ctx, rec, bobOwner, "Bob", nil)
	},
	"chown": func(ctx context.Context, other *driver.Store, rec *op.BucketRecord) error {
		return other.ChownBucket(ctx, rec, bobOwner, "Bob")
	},
}

var _ = Describe("the admin removals on a gateway that missed another's change", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var f *removalFixture
			BeforeEach(func(ctx SpecContext) { f = newRemovalFixture(ctx, rel) })

			It("leaves a bucket linked to another owner, and every object, when the old owner's list still names it", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				for i := range 3 {
					f.put(ctx, f.s, fmt.Sprintf("k%d", i))
				}
				f.missed(ctx, func() {
					f.keepListed(aliceOwner, func() {
						Expect(f.other.ChangeBucketOwner(ctx, f.record(ctx, f.other), bobOwner, "Bob", nil)).To(Succeed())
					})
				})

				err := f.removeUser(ctx, "alice")
				Expect(f.data(rec)).To(HaveLen(3), "bob's objects, the removal having answered %v", err)
				Expect(err).NotTo(HaveOccurred())
				cur := f.record(ctx, f.other)
				Expect(cur.Info.Owner).To(Equal(bobOwner))
				Expect(cur.EntryPoint.Owner).To(Equal(bobOwner))
				Expect(f.listed(ctx)).To(HaveLen(3))
				Expect(cur.Attrs).NotTo(HaveKey(op.RemovingAttr))
				Expect(f.logs.String()).To(ContainSubstring("the user's bucket list names a bucket another owner holds"))
			})

			for _, bypass := range []bool{false, true} {
				It(fmt.Sprintf("leaves nothing of a bucket versioned since, bypass-gc %t", bypass), func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					f.put(ctx, f.s, "before")
					f.put(ctx, f.s, "both")
					f.missed(ctx, func() {
						cur := f.record(ctx, f.other)
						cur.Info.Flags |= meta.BucketVersioned
						Expect(f.other.PutBucketInfo(ctx, cur)).To(Succeed())
						f.put(ctx, f.other, "both")
						f.put(ctx, f.other, "after")
						f.put(ctx, f.other, "after")
					})

					Expect(f.removeBucket(ctx, bypass)).To(Succeed())
					f.gone(ctx, rec)
				})
			}

			// damage deletes b's versions as a purge does that takes b for a
			// bucket never versioned.
			damage := func(ctx context.Context, keys ...meta.ObjKey) {
				GinkgoHelper()
				rec := f.record(ctx, f.s)
				rec.Info.Flags &^= meta.BucketVersioned
				for _, k := range keys {
					_, err := f.s.DeleteObject(ctx, rec, k, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				}
				settle(f.s)
			}
			for how, which := range map[string][]int{
				"every version of a key": {0, 1, 2}, "a key's newest version": {2}, "a key's middle version": {1}, "a key's oldest version": {0}, "all but a key's newest version": {0, 1},
			} {
				for _, bypass := range []bool{false, true} {
					It(fmt.Sprintf("removes a bucket whose earlier purge took %s for a plain object, bypass-gc %t", how, bypass), func(ctx SpecContext) {
						rec := f.create(ctx, meta.BucketVersioned)
						var keys, lost []meta.ObjKey
						for range 3 {
							keys = append(keys, f.put(ctx, f.s, "k"))
						}
						f.put(ctx, f.s, "whole")
						for _, i := range which {
							lost = append(lost, keys[i])
						}
						damage(ctx, lost...)
						Expect(f.listed(ctx)).To(HaveLen(4), "the lost versions listed still")
						_, err := f.s.DeleteObject(ctx, rec, lost[0], op.DeleteParams{})
						Expect(err).To(MatchError(op.ErrNoSuchKey))

						Expect(f.removeBucket(ctx, bypass)).To(Succeed())
						f.gone(ctx, rec)
					})
				}
			}
			It("removes a key's damaged versions with its OLH, leaving its whole ones and the stats of what is left", func(ctx SpecContext) {
				rec := f.create(ctx, meta.BucketVersioned)
				old, lost, whole := f.put(ctx, f.s, "k"), f.put(ctx, f.s, "k"), f.put(ctx, f.s, "other")
				damage(ctx, lost)
				Expect(f.s.RemoveDamagedVersions(ctx, rec, lost)).To(Equal(1))
				Expect(f.listed(ctx)).To(ConsistOf(old, whole))
				st, err := f.s.StatObject(ctx, rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Key.Instance).To(Equal(old.Instance), "the version below is current")
				Expect(f.s.RemoveDamagedVersions(ctx, rec, lost)).To(BeZero())
				stats, err := f.s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(2))
				damage(ctx, old)
				Expect(f.s.RemoveDamagedVersions(ctx, rec, old)).To(Equal(1))
				Expect(f.data(rec)).To(HaveLen(2), "other's OLH head and its version")
				first, second := f.put(ctx, f.s, "k"), f.put(ctx, f.s, "k")
				damage(ctx, first, second)
				Expect(f.s.RemoveDamagedVersions(ctx, rec, second)).To(Equal(2))
				Expect(f.listed(ctx)).To(ConsistOf(whole))
				Expect(f.data(rec)).To(HaveLen(2))
				for _, oid := range f.indexObjects(rec) {
					for k := range f.c.Object(rookIndexPool, "", oid).Omap {
						Expect(k).To(ContainSubstring("other"), "every index entry of k gone")
					}
				}
				stats, err = f.s.BucketStats(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(stats.NumObjects).To(BeEquivalentTo(1))
			})
			It("removes a listed version of a key with no OLH entry, and leaves one whose data is there", func(ctx SpecContext) {
				rec := f.create(ctx, meta.BucketVersioned)
				lost, stored := f.put(ctx, f.s, "k"), f.put(ctx, f.s, "kept")
				damage(ctx, lost)
				for _, oid := range f.indexObjects(rec) {
					omap := f.c.Object(rookIndexPool, "", oid).Omap
					maps.DeleteFunc(omap, func(k string, _ []byte) bool {
						return strings.HasPrefix(k, "\x801001_k") && !strings.HasPrefix(k, "\x801001_kept") || strings.HasPrefix(k, "\x801000_kept\x00")
					})
				}
				Expect(f.s.RemoveDamagedVersions(ctx, rec, lost)).To(Equal(1))
				Expect(f.s.RemoveDamagedVersions(ctx, rec, stored)).To(BeZero())
				Expect(f.listed(ctx)).To(ConsistOf(stored))
			})

			It("leaves a damaged version another writer changed since it was read", func(ctx SpecContext) {
				rec := f.create(ctx, meta.BucketVersioned)
				lost := f.put(ctx, f.s, "k")
				damage(ctx, lost)
				for _, change := range []string{"the instance entry back", "the list entry changed"} {
					var shard, listKey string
					for _, oid := range f.indexObjects(rec) {
						for k := range f.c.Object(rookIndexPool, "", oid).Omap {
							if strings.HasPrefix(k, "k\x00v") {
								shard, listKey = oid, k
							}
						}
					}
					instKey := "\x801000_k\x00i" + lost.Instance
					var after []byte
					f.c.BeforeWrite(rookIndexPool, "", shard, func(o *fakerados.Object) {
						f.c.BeforeWrite(rookIndexPool, "", shard, nil)
						if change == "the instance entry back" {
							o.Omap[instKey] = o.Omap[listKey]
						} else {
							o.Omap[listKey] = append(slices.Clone(o.Omap[listKey]), 0)
						}
						after = o.Omap[instKey]
					})
					Expect(f.s.RemoveDamagedVersions(ctx, rec, lost)).To(BeZero(), change)
					o := f.c.Object(rookIndexPool, "", shard)
					Expect(o.Omap).To(HaveKey(listKey), change)
					Expect(o.Omap[instKey]).To(Equal(after), change)
					delete(o.Omap, instKey)
				}
			})

			for _, change := range []string{"rewritten", "listed again"} {
				It("keeps the instance entry of a damaged version "+change+" as its removal ends", func(ctx SpecContext) {
					rec := f.create(ctx, meta.BucketVersioned)
					lost := f.put(ctx, f.s, "k")
					damage(ctx, lost)
					var shard, listKey string
					for _, oid := range f.indexObjects(rec) {
						for k := range f.c.Object(rookIndexPool, "", oid).Omap {
							if strings.HasPrefix(k, "k\x00v") {
								shard, listKey = oid, k
							}
						}
					}
					instKey := "\x801000_k\x00i" + lost.Instance
					listed := f.c.Object(rookIndexPool, "", shard).Omap[listKey]
					var changed atomic.Bool
					f.c.BeforeWrite(rookIndexPool, "", shard, func(o *fakerados.Object) {
						if len(o.Omap[listKey]) > 0 || len(o.Omap[instKey]) == 0 || changed.Swap(true) {
							return
						}
						if change == "rewritten" {
							o.Omap[instKey] = append(slices.Clone(listed), 0)
						} else {
							o.Omap[listKey] = listed
						}
					})
					_, err := f.s.RemoveDamagedVersions(ctx, rec, lost)
					Expect(err).NotTo(HaveOccurred())
					Expect(changed.Load()).To(BeTrue())
					Expect(f.c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(instKey))
				})
			}

			It("leaves a bucket whose link stopped between its instance and its entry point, writing nothing to it", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 3)
				var given *op.BucketRecord
				f.missed(ctx, func() {
					given = f.record(ctx, f.other)
					given.Info.Owner = bobOwner
					Expect(f.other.PutBucketInfo(ctx, given)).To(Succeed())
				})
				Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrBucketAlreadyExists))
				Expect(f.data(rec)).To(HaveLen(3))
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"bob", "alice"}))
				now, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(now.Version).To(Equal(given.Version), "no claim written")

				Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
				Expect(f.removeUser(ctx, "alice")).To(Succeed())
				Expect(f.data(rec)).To(HaveLen(3))
				f.bobs(ctx)
			})

			It("leaves a bucket whose chown stopped between its entry point and its instance", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 3)
				f.missed(ctx, func() { epAsRadosgw(ctx, f.other, f.record(ctx, f.other), bobOwner) })
				err := f.removeUser(ctx, "alice")
				Expect(f.data(rec)).To(HaveLen(3), "bob's objects, the removal having answered %v", err)
				Expect(err).To(MatchError(op.ErrBucketAlreadyExists))
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"alice", "bob"}))
				Expect(f.claim(rec)).To(BeEmpty())

				Expect(f.link(ctx, "bob", "b", "")).To(Succeed())
				Expect(f.removeUser(ctx, "alice")).To(Succeed())
				Expect(f.data(rec)).To(HaveLen(3))
				f.bobs(ctx)
			})

			It("removes by its name a bucket another owner holds", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 3)
				f.missed(ctx, func() { linkAsRadosgw(ctx, f.other, "b", bobOwner) })
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
				Expect(f.lists()).To(BeEmpty())
			})

			for how, give := range giveaways {
				for _, early := range []bool{false, true} {
					It(fmt.Sprintf("never both purges the bucket and gives it away by a %s, at any step, read before the removal %t", how, early), func(ctx SpecContext) {
						var given, refused int
						for n := 1; ; n++ {
							f = newRemovalFixture(ctx, rel)
							rec := f.create(ctx, 0)
							f.fill(ctx, 2)
							read, err := f.other.GetBucketUncached(ctx, "", "b")
							Expect(err).NotTo(HaveOccurred())
							var gerr error
							reached := f.atStep(rec, n, func() {
								if !early {
									if read, gerr = f.other.GetBucketUncached(ctx, "", "b"); gerr != nil {
										return
									}
								}
								gerr = give(ctx, f.other, read)
							})
							rerr := f.removeUser(ctx, "alice")
							if !reached() {
								break
							}
							at := fmt.Sprintf("step %d: the giveaway answered %v, the removal %v", n, gerr, rerr)
							if gerr == nil {
								given++
								Expect(f.data(rec)).To(HaveLen(2), at)
								instance, ep, lists := f.owners(ctx)
								Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}), at)
								Expect(lists).To(Equal([]string{"bob"}), at)
								Expect(f.claim(rec)).To(BeEmpty(), at)
								continue
							}
							refused++
							Expect(gerr).To(Or(MatchError(op.ErrConcurrentModification), MatchError(op.ErrNoSuchBucket)), at)
							Expect(rerr).NotTo(HaveOccurred(), at)
							f.gone(ctx, rec)
							Expect(f.lists()).To(BeEmpty(), at)
						}
						Expect(given).To(BeNumerically(">", 0), "one that lands before the claim")
						Expect(refused).To(BeNumerically(">", 2), "and ones after it")
					})
				}
			}

			for _, bypass := range []bool{false, true} {
				for how, give := range map[string]func(ctx context.Context){
					"link":                             func(ctx context.Context) { linkAsRadosgw(ctx, f.other, "b", bobOwner) },
					"chown that stops at the instance": func(ctx context.Context) { epAsRadosgw(ctx, f.other, f.record(ctx, f.other), bobOwner) },
				} {
					It(fmt.Sprintf("deletes no more than the page in hand after radosgw's %s, bypass-gc %t", how, bypass), func(ctx SpecContext) {
						rec := f.create(ctx, 0)
						f.fill(ctx, 1200)
						f.onFirstDelete(rec, func() { give(ctx) })
						if !bypass {
							err := f.removeUser(ctx, "alice")
							if instance, _, _ := f.owners(ctx); instance == "alice" {
								Expect(err).To(MatchError(op.ErrBucketAlreadyExists), "the instance still names the user")
							} else {
								Expect(err).NotTo(HaveOccurred(), "the user goes, the bucket another owner's by now")
							}
						} else {
							// A user's removal never takes the bypass-gc pass, whose
							// hold a removal by name gives no owner to judge.
							cur, err := f.s.GetBucketUncached(ctx, "", "b")
							Expect(err).NotTo(HaveOccurred())
							stopped := errors.New("another owner")
							err = f.s.PurgeBypassGC(ctx, func(ctx context.Context) (*op.BucketRecord, error) {
								now, herr := f.s.GetBucketUncached(ctx, "", "b")
								if herr == nil && (now.Info.Owner.String() != cur.Info.Owner.String() || now.EntryPoint.Owner.String() != cur.EntryPoint.Owner.String()) {
									herr = stopped
								}
								return now, herr
							})
							Expect(err).To(MatchError(stopped))
						}
						Expect(f.data(rec)).To(HaveLen(200), "one page of 1000 at most")
						_, ep, _ := f.owners(ctx)
						Expect(ep).To(Equal("bob"))
						Expect(f.claim(rec)).To(BeEmpty())
					})
				}

				It(fmt.Sprintf("stops at its next page once another removal claims the bucket, and leaves that claim, bypass-gc %t", bypass), func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					f.fill(ctx, 1200)
					var later *op.BucketRecord
					f.onFirstDelete(rec, func() {
						cur, err := f.other.GetBucketUncached(ctx, "", "b")
						Expect(err).NotTo(HaveOccurred())
						later, err = f.other.ClaimRemoval(ctx, cur)
						Expect(err).NotTo(HaveOccurred())
					})
					Expect(f.removeBucket(ctx, bypass)).To(MatchError(op.ErrRemovalRaced))
					Expect(f.data(rec)).To(HaveLen(200))
					Expect(f.claim(rec)).To(Equal(later.Attrs[op.RemovingAttr]))

					// The later removal died there: a retry takes its claim over.
					cur, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					Expect(f.other.ChangeBucketOwner(ctx, cur, bobOwner, "Bob", nil)).To(MatchError(op.ErrConcurrentModification))
					Expect(f.removeBucket(ctx, bypass)).To(Succeed())
					f.gone(ctx, rec)
				})

				It(fmt.Sprintf("leaves a bucket its purge failed in to be linked, bypass-gc %t", bypass), func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					f.fill(ctx, 3)
					f.c.FailNextWrite(testDataPool, "", f.data(rec)[1], syscall.EIO)
					Expect(f.removeBucket(ctx, bypass)).NotTo(Succeed())
					Expect(f.data(rec)).NotTo(BeEmpty())
					Expect(f.claim(rec)).To(BeEmpty())
					cur, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					Expect(f.other.ChangeBucketOwner(ctx, cur, bobOwner, "Bob", nil)).To(Succeed())
				})
			}

			for how, stops := range map[string]bool{"link": false, "chown that stops at the instance": true} {
				It(fmt.Sprintf("keeps a bucket radosgw's %s gives away at any step of its owner's removal", how), func(ctx SpecContext) {
					var given int
					for n := 1; ; n++ {
						f = newRemovalFixture(ctx, rel)
						rec := f.create(ctx, 0)
						f.fill(ctx, 2)
						var gerr error
						reached := f.atStep(rec, n, func() {
							var cur *op.BucketRecord
							cur, gerr = f.other.GetBucketUncached(ctx, "", "b")
							switch {
							case gerr != nil:
							case stops:
								epAsRadosgw(ctx, f.other, cur, bobOwner)
							default:
								linkAsRadosgw(ctx, f.other, "b", bobOwner)
							}
						})
						rerr := f.removeUser(ctx, "alice")
						if !reached() {
							break
						}
						at := fmt.Sprintf("step %d: the removal answered %v", n, rerr)
						if gerr != nil {
							Expect(rerr).NotTo(HaveOccurred(), at)
							f.gone(ctx, rec)
							continue
						}
						given++
						instance, ep, lists := f.owners(ctx)
						Expect(ep).To(Equal("bob"), at)
						if !stops {
							Expect(instance).To(Equal("bob"), at)
							Expect(lists).To(Equal([]string{"bob"}), at)
						}
						Expect(f.claim(rec)).To(BeEmpty(), at)
					}
					Expect(given).To(BeNumerically(">", 5))
				})
			}
			It("puts a bucket's name back when its instance changes hands after the purge took the name", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				inst := rec.Info.Bucket.InstanceOID()
				f.c.BeforeWrite(rookMetaPool, rookRoot, inst, func(*fakerados.Object) {
					if f.c.Object(rookMetaPool, rookRoot, "b") != nil {
						return
					}
					f.c.BeforeWrite(rookMetaPool, rookRoot, inst, nil)
					cur, err := f.other.GetBucketInstance(ctx, rec.Info.Bucket)
					Expect(err).NotTo(HaveOccurred())
					cur.Info.Owner = bobOwner
					Expect(f.other.PutBucketInfo(ctx, cur)).To(Succeed())
				})
				Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrRemovalRaced))
				instance, _, _ := f.owners(ctx)
				Expect(instance).To(Equal("bob"))
				Expect(f.claim(rec)).To(BeEmpty())
			})
			It("ends a purge under no claim, or under one taken over, with the bucket kept", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				Expect(f.s.DeleteBucketPurged(ctx, heldAs(rec), nil)).To(MatchError(op.ErrInternalError))
				first, err := f.s.ClaimRemoval(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				later, err := f.other.ClaimRemoval(ctx, first)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.s.DeleteBucketPurged(ctx, heldAs(first), nil)).To(MatchError(op.ErrRemovalRaced))
				f.s.ReleaseRemoval(ctx, first)
				Expect(f.claim(rec)).To(Equal(later.Attrs[op.RemovingAttr]))
				instance, _, _ := f.owners(ctx)
				Expect(instance).To(Equal("alice"))
			})
			It("ends a purge whose bucket lost its name since it was last read, with the instance kept", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				claimed, err := f.s.ClaimRemoval(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", claimed.EPVersion)).To(Succeed())
				Expect(f.s.DeleteBucketPurged(ctx, heldAs(claimed), nil)).To(MatchError(op.ErrRemovalRaced))
				Expect(f.claim(rec)).To(BeEmpty())
				Expect(f.indexObjects(rec)).NotTo(BeEmpty())
			})
			It("puts a bucket's name back when a later removal claims it and an object reaches it before an ordinary removal ends", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				inst := rec.Info.Bucket.InstanceOID()
				var later *op.BucketRecord
				f.c.BeforeWrite(rookMetaPool, rookRoot, inst, func(*fakerados.Object) {
					if f.c.Object(rookMetaPool, rookRoot, "b") != nil {
						return
					}
					f.c.BeforeWrite(rookMetaPool, rookRoot, inst, nil)
					cur, err := f.other.GetBucketInstanceUncached(ctx, rec.Info.Bucket)
					Expect(err).NotTo(HaveOccurred())
					later, err = f.other.ClaimRemoval(ctx, cur)
					Expect(err).NotTo(HaveOccurred())
					_, err = f.other.PutObject(ctx, later, meta.ObjKey{Name: "late"}, strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1})
					Expect(err).NotTo(HaveOccurred())
					settle(f.other)
				})
				Expect(f.s.DeleteBucket(ctx, f.record(ctx, f.s))).To(MatchError(op.ErrRemovalRaced))
				Expect(later).NotTo(BeNil())
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"alice", "alice"}))
				Expect(f.claim(rec)).To(Equal(later.Attrs[op.RemovingAttr]))
				Expect(f.data(rec)).To(HaveLen(1))
			})
			It("lists a bucket resharded during the bypass-gc pass from the start of its new index", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
				Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
				f.fill(ctx, 1200)
				holds := 0
				Expect(f.s.PurgeBypassGC(ctx, func(context.Context) (*op.BucketRecord, error) {
					if holds++; holds != 4 { // the first, the uploads' page, the first page's
						return rec, nil
					}
					// A key of the first shard, which the marker is past.
					settle(f.s)
					for i := 0; ; i++ {
						name := fmt.Sprintf("late%d", i)
						if shard, _ := meta.IndexShard(name, rec.Info.Layout.Current.Layout.Normal.NumShards); shard == 0 {
							f.put(ctx, f.other, name)
							break
						}
					}
					moved := *rec
					moved.Info.Layout.Current.Gen++
					for shard := range max(rec.Info.Layout.Current.Layout.Normal.NumShards, 1) {
						from := f.c.Object(rookIndexPool, "", rec.Info.IndexShardOID(rec.Info.Layout.Current, shard))
						to := moved.Info.IndexShardOID(moved.Info.Layout.Current, shard)
						f.c.Put(rookIndexPool, "", to, nil)
						o := f.c.Object(rookIndexPool, "", to)
						o.Omap, o.OmapHdr, o.Xattrs = maps.Clone(from.Omap), from.OmapHdr, maps.Clone(from.Xattrs)
					}
					rec = &moved
					return rec, nil
				})).To(Succeed())
				Expect(f.data(rec)).To(BeEmpty(), "the late key gone too")
			})

			It("deletes nothing of the bypass-gc pass's last page once the next is refused, however slow its deletes", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 1200)
				f.onDelete(rec, func(n int64) {
					if n > 980 {
						time.Sleep(50 * time.Millisecond)
					}
				})
				stopped := errors.New("another owner")
				holds, atRefusal := 0, 0
				err := f.s.PurgeBypassGC(ctx, func(context.Context) (*op.BucketRecord, error) {
					if holds++; holds == 4 { // the first, the uploads' page, the first page's
						atRefusal = len(f.c.Objects(testDataPool, ""))
						return nil, stopped
					}
					return rec, nil
				})
				Expect(err).To(MatchError(stopped))
				Expect(atRefusal).To(Equal(200))
				Expect(f.c.Objects(testDataPool, "")).To(HaveLen(atRefusal))
			})

			It("aborts no more than the page of uploads in hand after radosgw's link", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				left := f.uploads(ctx, 1100)
				var given atomic.Bool
				for oid := range f.c.Objects(extraPoolName, "") {
					f.c.BeforeWrite(extraPoolName, "", oid, func(*fakerados.Object) {
						if !given.Swap(true) {
							linkAsRadosgw(ctx, f.other, "b", bobOwner)
						}
					})
				}
				Expect(f.removeUser(ctx, "alice")).To(Succeed())
				Expect(given.Load()).To(BeTrue())
				Expect(left()).To(HaveLen(100))
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
				Expect(f.claim(rec)).To(BeEmpty())
			})

			It("aborts no more than the page of uploads in hand once the bypass-gc pass is refused", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				left := f.uploads(ctx, 1100)
				stopped := errors.New("another owner")
				holds := 0
				Expect(f.s.PurgeBypassGC(ctx, func(context.Context) (*op.BucketRecord, error) {
					if holds++; holds == 3 {
						return nil, stopped
					}
					return rec, nil
				})).To(MatchError(stopped))
				Expect(left()).To(HaveLen(100))
			})

			for how, take := range map[string]func(ctx context.Context, cur *op.BucketRecord) error{
				"a link": func(ctx context.Context, cur *op.BucketRecord) error {
					return f.other.ChangeBucketOwner(ctx, cur, bobOwner, "Bob", nil)
				},
				"a chown": func(ctx context.Context, cur *op.BucketRecord) error {
					return f.other.ChownBucket(ctx, cur, bobOwner, "Bob")
				},
				"a chown to the owner it has": func(ctx context.Context, cur *op.BucketRecord) error {
					return f.other.ChownBucket(ctx, cur, aliceOwner, "Alice")
				},
				"a rename": func(ctx context.Context, cur *op.BucketRecord) error {
					if err := f.other.ChangeBucketOwner(ctx, cur, aliceOwner, "Alice", &meta.BucketID{Name: "c"}); err != nil {
						return err
					}
					now, err := f.other.GetBucketUncached(ctx, "", "c")
					if err != nil {
						return err
					}
					return f.other.ChangeBucketOwner(ctx, now, aliceOwner, "Alice", &meta.BucketID{Name: "b"})
				},
				"a metadata put of its entry point": func(ctx context.Context, _ *op.BucketRecord) error {
					e, err := f.other.Get(ctx, "bucket", "b")
					if err != nil {
						return err
					}
					return f.other.Put(ctx, "bucket", "b", e, op.PutMetadataOptions{})
				},
				"a metadata put": func(ctx context.Context, cur *op.BucketRecord) error {
					key := "b:" + cur.Info.Bucket.ID
					e, err := f.other.Get(ctx, "bucket.instance", key)
					if err != nil {
						return err
					}
					return f.other.Put(ctx, "bucket.instance", key, e, op.PutMetadataOptions{})
				},
			} {
				It("lets "+how+" have the bucket of a purge that died once its claim is 10 minutes old", func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					f.fill(ctx, 3)
					Expect(f.die(rec, 3, func() error { return f.removeBucket(ctx, false) })).To(BeTrue())
					Expect(f.data(rec)).To(HaveLen(2))
					cur := func() *op.BucketRecord {
						now, err := f.other.GetBucketUncached(ctx, "", "b")
						Expect(err).NotTo(HaveOccurred())
						return now
					}
					f.ahead.Store(int64(op.RemovalClaimLife - time.Minute))
					claim := f.claim(rec)
					Expect(claim).NotTo(BeEmpty())
					Expect(take(ctx, cur())).To(MatchError(op.ErrConcurrentModification))
					Expect(f.claim(rec)).To(Equal(claim))
					f.ahead.Store(int64(op.RemovalClaimLife))
					Expect(take(ctx, cur())).To(Succeed())
					Expect(f.claim(rec)).To(BeEmpty())
					Expect(f.data(rec)).To(HaveLen(2))
				})
			}

			for _, bypass := range []bool{false, true} {
				It(fmt.Sprintf("keeps a claim it renews as it goes, but not on every page, bypass-gc %t", bypass), func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					f.fill(ctx, 2200)
					inst := rec.Info.Bucket.InstanceOID()
					before := f.c.Writes(rookMetaPool, rookRoot, inst)
					var writes int
					var gerr error
					f.onDelete(rec, func(n int64) {
						switch n {
						case 500, 1500:
							f.ahead.Add(int64(6 * time.Minute))
						case 1100:
							writes = f.c.Writes(rookMetaPool, rookRoot, inst) - before
						case 2100:
							var cur *op.BucketRecord
							if cur, gerr = f.other.GetBucketUncached(ctx, "", "b"); gerr == nil {
								gerr = f.other.ChangeBucketOwner(ctx, cur, bobOwner, "Bob", nil)
							}
							writes = f.c.Writes(rookMetaPool, rookRoot, inst) - before - writes
						}
					})
					Expect(f.removeBucket(ctx, bypass)).To(Succeed())
					Expect(gerr).To(MatchError(op.ErrConcurrentModification), "12 minutes after the claim, one after its renewal")
					Expect(writes).To(Equal(1), "one renewal between the second page and the third")
					f.gone(ctx, rec)
				})

				It(fmt.Sprintf("stops at its next page once a link took the claim it was too slow to renew, bypass-gc %t", bypass), func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					f.fill(ctx, 1200)
					var gerr error
					f.onFirstDelete(rec, func() {
						f.ahead.Store(int64(op.RemovalClaimLife))
						var cur *op.BucketRecord
						if cur, gerr = f.other.GetBucketUncached(ctx, "", "b"); gerr == nil {
							gerr = f.other.ChangeBucketOwner(ctx, cur, aliceOwner, "Alice", nil)
						}
					})
					Expect(f.removeBucket(ctx, bypass)).To(MatchError(op.ErrRemovalRaced))
					Expect(gerr).NotTo(HaveOccurred())
					Expect(f.data(rec)).To(HaveLen(200))
					Expect(f.claim(rec)).To(BeEmpty())
				})
			}

			for how, remove := range map[string]func(ctx context.Context) error{
				"a purge":             func(ctx context.Context) error { return f.removeBucket(ctx, false) },
				"an ordinary removal": func(ctx context.Context) error { return f.s.DeleteBucket(ctx, f.record(ctx, f.s)) },
			} {
				for _, nameless := range []bool{false, true} {
					It(fmt.Sprintf("keeps a bucket %s was about to remove when a metadata put of its entry point took the dead claim, the name gone %t", how, nameless), func(ctx SpecContext) {
						rec := f.create(ctx, 0)
						inst := rec.Info.Bucket.InstanceOID()
						doc, err := f.other.Get(ctx, "bucket", "b")
						Expect(err).NotTo(HaveOccurred())
						take := func() {
							f.c.BeforeWrite(rookMetaPool, rookRoot, inst, nil)
							f.c.BeforeWrite(rookMetaPool, rookRoot, "b", nil)
							f.ahead.Add(int64(op.RemovalClaimLife))
							Expect(f.other.Put(ctx, "bucket", "b", doc, op.PutMetadataOptions{})).To(Succeed())
						}
						if nameless {
							f.c.BeforeWrite(rookMetaPool, rookRoot, inst, func(*fakerados.Object) {
								if f.c.Object(rookMetaPool, rookRoot, "b") == nil {
									take()
								}
							})
						} else {
							f.c.BeforeWrite(rookMetaPool, rookRoot, "b", func(*fakerados.Object) { take() })
						}
						Expect(remove(ctx)).To(MatchError(op.ErrRemovalRaced))
						now, err := f.other.GetBucketUncached(ctx, "", "b")
						Expect(err).NotTo(HaveOccurred())
						Expect(now.Info.Bucket.ID).To(Equal(rec.Info.Bucket.ID))
						Expect(f.claim(rec)).To(BeEmpty())
						Expect(f.lists()).To(Equal([]string{"alice"}))
						Expect(f.indexObjects(rec)).NotTo(BeEmpty())
					})
				}
				It("keeps a bucket "+how+" was about to remove the instance of when a link by its id took the dead claim", func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					inst := rec.Info.Bucket.InstanceOID()
					var linked bool
					f.c.BeforeWrite(rookMetaPool, rookRoot, inst, func(*fakerados.Object) {
						if f.c.Object(rookMetaPool, rookRoot, "b") != nil || len(f.claim(rec)) == 0 {
							return
						}
						f.ahead.Add(int64(op.RemovalClaimLife))
						f.c.BeforeWrite(rookMetaPool, rookRoot, inst, nil)
						linked = true
						Expect(f.linkByID(ctx, rec, "bob")).To(Succeed())
					})
					err := remove(ctx)
					Expect(linked).To(BeTrue())
					Expect(err).To(MatchError(op.ErrRemovalRaced))
					instance, ep, lists := f.owners(ctx)
					Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
					Expect(lists).To(Equal([]string{"bob"}))
					Expect(f.indexObjects(rec)).NotTo(BeEmpty())
				})
			}

			It("finishes through its owner's removal a removal that died at any write, once a bucket without its name has it back", func(ctx SpecContext) {
				unnamed := 0
				for n := 1; ; n++ {
					f = newRemovalFixture(ctx, rel)
					rec := f.create(ctx, 0)
					f.fill(ctx, 2)
					if !f.die(rec, n, func() error { return f.removeUser(ctx, "alice") }) {
						Expect(n).To(BeNumerically(">", 6))
						Expect(unnamed).To(Equal(1), "between the entry point's removal and the instance's")
						break
					}
					if left := f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()); left != nil && f.c.Object(rookMetaPool, rookRoot, "b") == nil {
						unnamed++
						Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrNoSuchUser), "died at write %d", n)
						f.ahead.Store(int64(op.RemovalClaimLife))
						Expect(f.linkByID(ctx, rec, "alice")).To(Succeed(), "died at write %d", n)
					}
					Expect(f.removeUser(ctx, "alice")).To(Succeed(), "died at write %d", n)
					f.gone(ctx, rec)
					Expect(f.lists()).To(BeEmpty(), "died at write %d", n)
				}
			})

			It("leaves a bucket nothing names to its owner's removal, until a link by its id gives it back its name", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 3)
				f.takeName(ctx)
				claim := f.claim(rec)
				Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrNoSuchUser))
				Expect(f.logs.String()).To(And(
					ContainSubstring("link the bucket by its id first"), ContainSubstring("10 minutes after"),
					ContainSubstring("with a new bucket name"), ContainSubstring("BucketAlreadyExists")))
				Expect(f.claim(rec)).To(Equal(claim))
				Expect(f.data(rec)).To(HaveLen(3))
				Expect(f.lists()).To(Equal([]string{"alice"}))
				f.ahead.Store(int64(op.RemovalClaimLife))
				Expect(f.linkByID(ctx, rec, "alice")).To(Succeed())
				Expect(f.removeUser(ctx, "alice")).To(Succeed())
				f.gone(ctx, rec)
				Expect(f.lists()).To(BeEmpty())
			})

			It("keeps a bucket radosgw's rename gave another name and owner, when the old owner's removal finds the claimed instance the rename has not removed yet", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 3)
				first, err := f.s.CreateBucket(ctx, op.CreateBucketParams{
					Name: "a", Owner: aliceOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: attrsWithACL(aliceOwner), Exclusive: true,
				})
				Expect(err).NotTo(HaveOccurred())
				cur, err := f.other.GetBucketUncached(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				cur, err = f.other.ClaimRemoval(ctx, cur)
				Expect(err).NotTo(HaveOccurred())
				renamed := false
				// The purge of a, listed before b, claims it.
				f.c.BeforeWrite(rookMetaPool, rookRoot, first.Info.Bucket.InstanceOID(), func(*fakerados.Object) {
					if renamed {
						return
					}
					renamed = true
					Expect(f.other.UnlinkBucketOwner(ctx, cur, aliceOwner)).To(Succeed())
					moved := *cur
					moved.Info.Bucket.Name, moved.Info.Owner = "c", bobOwner
					Expect(driver.WriteInstanceAttrs(f.other, ctx, moved.Info, maps.Clone(cur.Attrs))).To(Succeed())
					ep := meta.NewBucketEntryPoint()
					ep.Bucket, ep.Owner, ep.Linked = moved.Info.Bucket, bobOwner, true
					_, werr := driver.WriteEntryPoint(f.other, ctx, ep, true, meta.ObjVersion{}, meta.ObjVersion{Ver: 1, Tag: "c"})
					Expect(werr).NotTo(HaveOccurred())
					Expect(f.other.LinkBucketForTest(ctx, bobOwner, moved.Info.Bucket)).To(Succeed())
					Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", meta.ObjVersion{})).To(Succeed())
				})
				Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrNoSuchUser))
				Expect(renamed).To(BeTrue())
				now, err := f.other.GetBucketUncached(ctx, "", "c")
				Expect(err).NotTo(HaveOccurred())
				Expect(now.Info.Owner).To(Equal(bobOwner))
				Expect(f.data(rec)).To(HaveLen(3))
				Expect(f.indexObjects(rec)).NotTo(BeEmpty())
			})

			It("leaves an instance nothing names that no removal claimed", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 1)
				Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", rec.EPVersion)).To(Succeed())
				Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrNoSuchUser), "as radosgw answers it")
				Expect(f.data(rec)).To(HaveLen(1))
			})
			for _, claimed := range []bool{true, false} {
				It(fmt.Sprintf("leaves an instance nothing names that another owner holds, claimed %t", claimed), func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					f.fill(ctx, 1)
					Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", rec.EPVersion)).To(Succeed())
					cur, err := f.other.GetBucketInstanceUncached(ctx, rec.Info.Bucket)
					Expect(err).NotTo(HaveOccurred())
					cur.Info.Owner = bobOwner
					Expect(f.other.PutBucketInfo(ctx, cur)).To(Succeed())
					if claimed {
						_, err = f.other.ClaimRemoval(ctx, cur)
						Expect(err).NotTo(HaveOccurred())
					}
					Expect(f.removeUser(ctx, "alice")).To(Succeed())
					Expect(f.data(rec)).To(HaveLen(1))
				})
			}

			It("links by its id a bucket a dead removal took the name of, and not before the claim is dead", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 2)
				f.takeName(ctx)
				Expect(f.linkByID(ctx, rec, "alice")).To(MatchError(op.ErrConcurrentModification))
				f.ahead.Store(int64(op.RemovalClaimLife))
				Expect(f.linkByID(ctx, rec, "alice")).To(Succeed())
				instance, ep, lists := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"alice", "alice"}))
				Expect(lists).To(Equal([]string{"alice"}))
				Expect(f.claim(rec)).To(BeEmpty())
				Expect(f.listed(ctx)).To(HaveLen(2))
			})

			It("purges neither the bucket the owner's list names by its name nor the one it names by its id, when they differ", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 2)
				f.takeName(ctx)
				pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
				entry := f.c.Object(pool.Name, pool.NS, oid).Omap["b"]
				next := f.create(ctx, 0)
				f.fill(ctx, 1)
				f.c.Object(pool.Name, pool.NS, oid).Omap["b"] = entry
				Expect(f.removeUser(ctx, "alice")).To(MatchError(op.ErrNoSuchUser))
				Expect(f.data(rec)).To(HaveLen(2))
				Expect(f.data(next)).To(HaveLen(1))
			})
			It("purges the bucket the owner's list names by its name, when the one it names by its id is gone", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				pool, oid := driver.OwnerBucketsObj(f.s, aliceOwner)
				entry := f.c.Object(pool.Name, pool.NS, oid).Omap["b"]
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				next := f.create(ctx, 0)
				f.fill(ctx, 1)
				f.c.Object(pool.Name, pool.NS, oid).Omap["b"] = entry
				Expect(f.removeUser(ctx, "alice")).To(Succeed())
				f.gone(ctx, rec)
				f.gone(ctx, next)
				Expect(f.lists()).To(BeEmpty())
			})

			for how, give := range giveaways {
				It("takes the old owner's list entry away next after the new owner has the bucket in a "+how, func(ctx SpecContext) {
					after := map[string]int{"link": 1, "chown": 2}[how]
					hazard := 0
					for n := 1; ; n++ {
						f = newRemovalFixture(ctx, rel)
						rec := f.create(ctx, 0)
						cur := f.record(ctx, f.other)
						if !f.die(rec, n, func() error { return give(ctx, f.other, cur) }) {
							break
						}
						instance, ep, lists := f.owners(ctx)
						if instance == "bob" && slices.Contains(lists, "alice") {
							hazard++
						}
						if !slices.Contains(lists, "alice") {
							Expect(ep).To(Equal("alice"), "the last write, which the retry finds the bucket's old owner by")
						}
						now, err := f.other.GetBucketUncached(ctx, "", "b")
						Expect(err).NotTo(HaveOccurred())
						if how == "chown" {
							now.Info.Owner = aliceOwner // whom the adoption takes it from
						}
						Expect(give(ctx, f.other, now)).To(Succeed(), "the retry of one dead at write %d", n)
						instance, ep, lists = f.owners(ctx)
						Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
						Expect(lists).To(Equal([]string{"bob"}))
					}
					Expect(hazard).To(Equal(after), "writes from the instance's to the entry's removal")
				})
			}

			It("leaves a delete marker over an object of a bucket versioned since, on an admin object removal", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.put(ctx, f.s, "k")
				f.missed(ctx, func() {
					cur := f.record(ctx, f.other)
					cur.Info.Flags |= meta.BucketVersioned
					Expect(f.other.PutBucketInfo(ctx, cur)).To(Succeed())
				})
				o := op.NewRemoveObjectAdmin()
				o.Bucket, o.Object = "b", "k"
				Expect(f.run(ctx, f.s.Env(), o)).To(Succeed())
				Expect(f.listed(ctx)).To(HaveLen(2), "the object as its null version, and the marker")
				Expect(f.data(rec)).NotTo(BeEmpty())
			})

			It("keeps the instance of a bucket linked by its id since the gateway cached its name's absence, on a metadata rm", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 1)
				Expect(driver.RemoveEntryPoint(f.s, ctx, "", "b", rec.EPVersion)).To(Succeed())
				_, err := f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				f.loseNotifies()
				Expect(f.linkByID(ctx, rec, "alice")).To(Succeed())
				_, err = f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket), "s's cache still holds the miss")
				driver.DropCachedInstance(f.s, rec.Info.Bucket)
				err = f.s.Remove(ctx, "bucket.instance", "b:"+rec.Info.Bucket.ID)
				if rel < denc.Tentacle {
					Expect(err).To(MatchError(op.ErrConcurrentModification))
				}
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"alice", "alice"}))
			})

			It("purges a bucket given back to the user since the gateway cached another owner's", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				Expect(f.s.ChangeBucketOwner(ctx, f.record(ctx, f.s), bobOwner, "Bob", nil)).To(Succeed())
				f.missed(ctx, func() {
					cur, err := f.other.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					Expect(f.other.ChangeBucketOwner(ctx, cur, aliceOwner, "Alice", nil)).To(Succeed())
				})
				Expect(f.removeUser(ctx, "alice")).To(Succeed())
				f.gone(ctx, rec)
			})

			It("removes by its name a bucket created since the gateway cached the name's absence", func(ctx SpecContext) {
				_, err := f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				f.loseNotifies()
				rec, err := f.other.CreateBucket(ctx, op.CreateBucketParams{
					Name: "b", Owner: aliceOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: attrsWithACL(aliceOwner), Exclusive: true,
				})
				Expect(err).NotTo(HaveOccurred())
				_, err = f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket), "s's cache still holds the miss")
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})

			for how, free := range map[string]func(ctx context.Context) error{
				"the admin removal": func(ctx context.Context) error { return f.s.RemoveDanglingEntryPoint(ctx, "", "b") },
				"a metadata rm":     func(ctx context.Context) error { return f.s.Remove(ctx, "bucket", "b") },
			} {
				It("frees by "+how+" a dangling name written since the gateway cached its absence", func(ctx SpecContext) {
					rec := f.create(ctx, 0)
					Expect(driver.RemoveInstance(f.s, ctx, rec.Info.Bucket)).To(Succeed())
					Expect(driver.RemoveEntryPoint(f.s, ctx, "", "b", rec.EPVersion)).To(Succeed())
					_, err := f.s.GetBucket(ctx, "", "b")
					Expect(err).To(MatchError(op.ErrNoSuchBucket))
					f.loseNotifies()
					_, err = driver.WriteEntryPoint(f.other, ctx, rec.EntryPoint, true, meta.ObjVersion{}, meta.ObjVersion{Ver: 1, Tag: "again"})
					Expect(err).NotTo(HaveOccurred())
					Expect(free(ctx)).To(Succeed())
					Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil())
				})
			}

			It("refuses a metadata put of the entry point of a bucket claimed since the gateway cached its instance", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				doc, err := f.s.Get(ctx, "bucket", "b")
				Expect(err).NotTo(HaveOccurred())
				f.loseNotifies()
				claimed, err := f.other.ClaimRemoval(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.record(ctx, f.s).Attrs).NotTo(HaveKey(op.RemovingAttr), "s's cache holds the record before the claim")
				Expect(f.s.Put(ctx, "bucket", "b", doc, op.PutMetadataOptions{})).To(MatchError(op.ErrConcurrentModification))
				Expect(f.claim(rec)).To(Equal(claimed.Attrs[op.RemovingAttr]))
			})
			It("refuses a metadata put of the entry point over a dead claim a removal takes over before the put clears it", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				doc, err := f.other.Get(ctx, "bucket", "b")
				Expect(err).NotTo(HaveOccurred())
				claimed, err := f.s.ClaimRemoval(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				f.ahead.Store(int64(op.RemovalClaimLife))
				inst := rec.Info.Bucket.InstanceOID()
				var later *op.BucketRecord
				f.c.BeforeWrite(rookMetaPool, rookRoot, inst, func(*fakerados.Object) {
					f.c.BeforeWrite(rookMetaPool, rookRoot, inst, nil)
					later, err = f.s.ClaimRemoval(ctx, claimed)
				})
				Expect(f.other.Put(ctx, "bucket", "b", doc, op.PutMetadataOptions{})).To(MatchError(op.ErrConcurrentModification))
				Expect(err).NotTo(HaveOccurred())
				Expect(f.claim(rec)).To(Equal(later.Attrs[op.RemovingAttr]))
			})
			It("does not write a claim an operator removed back from a cached record", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				_, err := f.s.ClaimRemoval(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				stale := f.record(ctx, f.s)
				Expect(stale.Attrs).To(HaveKey(op.RemovingAttr))
				delete(f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()).Xattrs, op.RemovingAttr) // rados rmxattr
				attr := meta.AttrPrefix + "probe"
				r := &op.Request{Env: f.s.Env(), BucketRec: stale}
				Expect(op.RetryRacedBucketWrite(ctx, r, func() error {
					return f.s.PutBucketAttrs(ctx, r.BucketRec, map[string][]byte{attr: []byte("set")}, nil)
				})).To(Succeed())
				Expect(f.claim(rec)).To(BeEmpty())
				Expect(f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()).Xattrs).To(HaveKey(attr))
				_, err = f.s.RenewRemoval(ctx, &op.BucketRecord{Info: rec.Info, Attrs: map[string][]byte{op.RemovingAttr: []byte("old")}, Version: f.record(ctx, f.s).Version})
				Expect(err).To(MatchError(op.ErrConcurrentModification), "nor does a purge's renewal")
			})
			It("keeps a claim through a configuration write, and does not write one taken over back from a cached record", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				claimed, err := f.s.ClaimRemoval(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				attr := meta.AttrPrefix + "probe"
				Expect(f.s.PutBucketAttrs(ctx, claimed, map[string][]byte{attr: []byte("set")}, nil)).To(Succeed())
				claim := f.claim(rec)
				Expect(claim).To(Equal(claimed.Attrs[op.RemovingAttr]))
				stale := f.record(ctx, f.s)
				f.loseNotifies()
				later, err := f.other.ClaimRemoval(ctx, claimed)
				Expect(err).NotTo(HaveOccurred())
				Expect(f.record(ctx, f.s).Attrs).To(HaveKeyWithValue(op.RemovingAttr, claim), "s's cache holds the first claim")
				Expect(f.s.PutBucketInfo(ctx, stale)).To(MatchError(op.ErrConcurrentModification))
				Expect(f.claim(rec)).To(Equal(later.Attrs[op.RemovingAttr]))
			})

			It("clears its claim when its caller leaves", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 3)
				gone, leave := context.WithCancel(ctx)
				f.onFirstDelete(rec, leave)
				Expect(f.removeBucket(gone, false)).NotTo(Succeed())
				Expect(f.claim(rec)).To(BeEmpty())
			})

			It("finishes two purges of one bucket at once with nothing left of it", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 1200)
				second := make(chan error, 1)
				f.onFirstDelete(rec, func() {
					o := op.NewRemoveBucketAdmin()
					o.Bucket, o.PurgeObjects = "b", true
					second <- f.run(ctx, f.other.Env(), o)
				})
				Expect(f.removeBucket(ctx, false)).To(Or(MatchError(op.ErrNoSuchBucket), MatchError(op.ErrRemovalRaced), MatchError(op.ErrNoSuchKey)))
				Expect(second).To(Receive(BeNil()))
				f.gone(ctx, rec)
				Expect(f.lists()).To(BeEmpty())
			})

			It("refuses to free the name of an instance stored since the gateway cached its absence", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				Expect(driver.RemoveInstance(f.s, ctx, rec.Info.Bucket)).To(Succeed())
				_, err := f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				f.loseNotifies()
				Expect(driver.WriteInstanceAttrs(f.other, ctx, rec.Info, rec.Attrs)).To(Succeed())
				_, err = f.s.GetBucket(ctx, "", "b")
				Expect(err).To(MatchError(op.ErrNoSuchBucket), "s's cache still holds the miss")

				Expect(f.s.RemoveDanglingEntryPoint(ctx, "", "b")).To(MatchError(op.ErrConcurrentModification))
				Expect(f.s.Remove(ctx, "bucket", "b")).NotTo(Succeed(), "metadata rm bucket:b")
				Expect(f.c.Object(rookMetaPool, rookRoot, "b")).NotTo(BeNil())
				instance, ep, lists := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"alice", "alice"}))
				Expect(lists).To(Equal([]string{"alice"}))
			})
		})
	}
})
