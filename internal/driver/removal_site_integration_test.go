//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// movedTo is the account a user moves into.
const movedTo = "RGW00000000000000001"

const removalControl = "ceph-objectstore.rgw.control"

// removalSite is two gateways on one cluster: s, which runs the admin
// removals with its metadata cache on, and other, whose changes s may miss.
type removalSite struct {
	c        *site
	s, other *driver.Store
	logs     *syncBuffer
	ahead    atomic.Int64  // how far both gateways' clocks have moved
	listings *cephtap.Log  // the whole object listings both gateways sent
	deaf     *cephtap.Arm  // what loseNotifies refuses
	dead     *cephtap.Arm  // what stopNow refuses
	gw       *adminGateway // the radosgw startRadosgw started
}

func newRemovalSite(ctx context.Context) *removalSite {
	GinkgoHelper()
	return newRemovalSiteWith(ctx, nil)
}

// newRemovalSiteWith is newRemovalSite with the options kv for both gateways.
func newRemovalSiteWith(ctx context.Context, kv map[string]string) *removalSite {
	GinkgoHelper()
	f := &removalSite{c: newPutSite(ctx), logs: &syncBuffer{}}
	DeferCleanup(driver.CaptureLog(f.logs))
	for _, name := range []string{"bob", "carol"} {
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: name}, name
		seedUser(f.c, u, nil, meta.ObjVersion{Ver: 1, Tag: name})
	}
	f.listings = f.c.Record(cephtap.Is(cephtap.KindList))
	for _, st := range []**driver.Store{&f.s, &f.other} {
		var err error
		*st, err = openOn(ctx, f.c, kv, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(*st, func() time.Time { return time.Now().Add(time.Duration(f.ahead.Load())) })
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	go func() { done <- driver.WatchControlForTest(runCtx, f.s) }()
	DeferCleanup(func() {
		cancel()
		Eventually(done).WithTimeout(soon).WithPolling(time.Millisecond).Should(Receive())
	})
	// The log's "all control watches registered" comes before the cache is on.
	Eventually(func() bool { return driver.CacheEnabledForTest(f.s) }).WithTimeout(soon).WithPolling(time.Millisecond).
		Should(BeTrue(), "the metadata cache on")
	return f
}

// create makes alice's bucket b with flags and leaves its record in s's
// cache.
func (f *removalSite) create(ctx context.Context, flags uint32) *op.BucketRecord {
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

func (f *removalSite) record(ctx context.Context, st *driver.Store) *op.BucketRecord {
	GinkgoHelper()
	rec, err := st.GetBucket(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	return rec
}

func (f *removalSite) put(ctx context.Context, st *driver.Store, name string) meta.ObjKey {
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
func (f *removalSite) loseNotifies() {
	GinkgoHelper()
	if f.deaf == nil {
		f.deaf = refuseNotifies(f.c, removalControl, cephtap.ETIMEDOUT)
	}
}

// stopped runs change as a process that stops after n RADOS writes, and
// reports whether change wanted more of them.
func (f *removalSite) stopped(n int, change func()) bool {
	GinkgoHelper()
	f.stopNow(n)
	change()
	f.goOn()
	return f.dead.Hits() > 0
}

// dies is stopped for a change whose answer nobody is there to hear.
func (f *removalSite) dies(n int, change func() error) bool {
	GinkgoHelper()
	return f.stopped(n, func() {
		if err := change(); err != nil {
			GinkgoWriter.Println("the change that was to stop answered", err)
		}
	})
}

// stopNow refuses every write past the next n, as those of a process that
// stopped there, until goOn.
func (f *removalSite) stopNow(n int) {
	GinkgoHelper()
	f.dead = f.c.On(cephtap.Writes).Skip(n).Every().MayTakeNone().Refuse(cephtap.EIO)
}

func (f *removalSite) goOn() { f.dead.Disarm() }

// failListings refuses every listing of a pool's objects, until the pick ends.
func (f *removalSite) failListings() *cephtap.Arm {
	GinkgoHelper()
	return f.c.On(cephtap.Is(cephtap.KindList)).Every().Refuse(cephtap.EIO)
}

// missed runs change, another gateway's, with its notifies lost, and checks
// that s's cache still holds the bucket's record from before it.
func (f *removalSite) missed(ctx context.Context, change func()) {
	GinkgoHelper()
	before := f.record(ctx, f.s)
	f.loseNotifies()
	change()
	Expect(f.record(ctx, f.s).Version).To(Equal(before.Version), "s's cache still holds the old record")
	Expect(f.record(ctx, f.s).EPVersion).To(Equal(before.EPVersion), "and the old entry point")
}

// keepListed runs change and puts owner's list entry for b back as it was, as
// a link that failed to remove it leaves it.
func (f *removalSite) keepListed(owner meta.Owner, change func()) {
	GinkgoHelper()
	pool, oid := driver.OwnerBucketsObj(f.s, owner)
	entry := f.c.Object(pool.Name, pool.NS, oid).Omap["b"]
	Expect(entry).NotTo(BeEmpty())
	change()
	f.c.Edit(pool.Name, pool.NS, oid, func(o *cephstate.Object) { o.Omap["b"] = entry })
}

func (f *removalSite) run(ctx context.Context, env *op.Env, o op.Op) error {
	admin := meta.NewUserInfo()
	admin.UserID = meta.UserID{ID: "admin"}
	return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{
		User: &admin, Owner: meta.UserOwner(admin.UserID), OpMask: op.OpTypeAll, Caps: meta.Caps{"buckets": meta.CapAll, "users": meta.CapAll, "accounts": meta.CapAll},
	}})
}

// removeUser is DELETE /admin/user with purge-data for uid through s.
func (f *removalSite) removeUser(ctx context.Context, uid string) error {
	o := op.NewRemoveUser()
	o.UID, o.PurgeData = meta.UserID{ID: uid}, true
	return f.run(ctx, f.s.Env(), o)
}

// removeBucket is DELETE /admin/bucket of b through s, with purge-objects or
// bypass-gc.
func (f *removalSite) removeBucket(ctx context.Context, bypass bool) error {
	o := op.NewRemoveBucketAdmin()
	o.Bucket, o.PurgeObjects, o.BypassGC = "b", !bypass, bypass
	return f.run(ctx, f.s.Env(), o)
}

// listed is every version b lists.
func (f *removalSite) listed(ctx context.Context) []meta.ObjKey {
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

// names are a namespace's objects, whose content it does not read.
func objectNames(c *site, pool, ns string) []string {
	GinkgoHelper()
	ctx, at := context.Background(), c.Place(pool, ns)
	p, err := c.Direct.Pool(ctx, at.Name, at.NS)
	Expect(err).NotTo(HaveOccurred())
	oids := []string{}
	Expect(p.ListObjects(ctx, func(oid, _ string) error {
		oids = append(oids, oid)
		return nil
	})).To(Succeed())
	Expect(p.Close()).To(Succeed())
	return oids
}

// data is the data pool's objects of the bucket rec.
func (f *removalSite) data(rec *op.BucketRecord) []string {
	GinkgoHelper()
	settle(f.s)
	settle(f.other)
	oids := []string{}
	for _, oid := range objectNames(f.c, testDataPool, "") {
		if strings.HasPrefix(oid, rec.Info.Bucket.Marker+"_") {
			oids = append(oids, oid)
		}
	}
	return oids
}

// indexObjects is the index shards left of the bucket rec.
func (f *removalSite) indexObjects(rec *op.BucketRecord) []string {
	oids := []string{}
	for _, oid := range objectNames(f.c, rookIndexPool, "") {
		if strings.HasPrefix(oid, ".dir."+rec.Info.Bucket.ID) {
			oids = append(oids, oid)
		}
	}
	return oids
}

// gone checks that nothing of the bucket rec is left but its garbage.
func (f *removalSite) gone(ctx context.Context, rec *op.BucketRecord) {
	GinkgoHelper()
	Expect(f.data(rec)).To(BeEmpty(), "no data")
	Expect(f.indexObjects(rec)).To(BeEmpty(), "no index")
	Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil(), "no entry point")
	Expect(f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(BeNil(), "no instance")
}

// owners is who holds b: the instance's owner, the entry point's, and the
// users whose bucket lists name it.
func (f *removalSite) owners(ctx context.Context) (instance, entryPoint string, lists []string) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	return rec.Info.Owner.String(), rec.EntryPoint.Owner.String(), f.lists()
}

// lists is the users whose bucket lists name b.
func (f *removalSite) lists() []string { return f.listing("b") }

// listing are the owners whose lists name the bucket under name.
func (f *removalSite) listing(name string) []string {
	lists := []string{}
	for _, owner := range []meta.Owner{aliceOwner, bobOwner, carolOwner} {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		if o := f.c.Object(pool.Name, pool.NS, oid); o != nil && len(o.Omap[name]) > 0 {
			lists = append(lists, owner.String())
		}
	}
	return lists
}

// unlist takes the bucket under name off owner's list, if it is there.
func (f *removalSite) unlist(owner meta.Owner, name string) {
	GinkgoHelper()
	pool, oid := driver.OwnerBucketsObj(f.s, owner)
	if o := f.c.Object(pool.Name, pool.NS, oid); o != nil && o.Omap[name] != nil {
		f.c.Edit(pool.Name, pool.NS, oid, func(o *cephstate.Object) { delete(o.Omap, name) })
	}
}

// fill puts n objects in b.
func (f *removalSite) fill(ctx context.Context, n int) {
	GinkgoHelper()
	rec := f.record(ctx, f.s)
	rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
	atOnce(ctx, n, func(ctx context.Context, i int) error {
		_, err := f.s.PutObject(ctx, rec, meta.ObjKey{Name: fmt.Sprintf("k%04d", i)}, strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1})
		return err
	})
	settle(f.s)
}

// atOnce runs do for each number below n, a few at a time.
func atOnce(ctx context.Context, n int, do func(ctx context.Context, i int) error) {
	GinkgoHelper()
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(64)
	for i := range n {
		g.Go(func() error { return do(ctx, i) })
	}
	Expect(g.Wait()).To(Succeed())
}

// object is an object of the site's, by the zone's names.
type object struct{ pool, ns, oid string }

// anyOf takes the operations on the objects.
func (f *removalSite) anyOf(objects ...object) cephtap.Match {
	GinkgoHelper()
	at := make([]cephtap.Match, len(objects))
	for i, o := range objects {
		at[i] = f.c.At(o.pool, o.ns, o.oid)
	}
	return func(op cephtap.Op) bool {
		return slices.ContainsFunc(at, func(is cephtap.Match) bool { return is(op) })
	}
}

// dataOf is the objects data names, each of which there must be.
func (f *removalSite) dataOf(rec *op.BucketRecord) []object {
	GinkgoHelper()
	oids := f.data(rec)
	Expect(oids).NotTo(BeEmpty())
	objects := make([]object, len(oids))
	for i, oid := range oids {
		objects[i] = object{testDataPool, "", oid}
	}
	return objects
}

// metadataOf is b's entry point and its instance.
func metadataOf(rec *op.BucketRecord) []object {
	return []object{{rookMetaPool, rookRoot, "b"}, {rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()}}
}

// onFirstDelete runs change once, when the removal deletes the first of rec's
// objects.
func (f *removalSite) onFirstDelete(rec *op.BucketRecord, change func()) {
	GinkgoHelper()
	f.onDelete(rec, func(n int64) {
		if n == 1 {
			change()
		}
	})
}

// atStep runs change at the n-th time, from 1, that anything reads or writes
// b's entry point or its instance, and reports whether there was one.
func (f *removalSite) atStep(rec *op.BucketRecord, n int, change func()) (reached func() bool) {
	GinkgoHelper()
	var steps atomic.Int64
	stop := f.c.Before(func(context.Context, cephtap.Op) {
		if steps.Add(1) == int64(n) {
			change()
		}
	}, readsOrWrites, f.anyOf(metadataOf(rec)...))
	return func() bool {
		stop()
		return steps.Load() >= int64(n)
	}
}

// atOp runs change with during run whole before change's n-th read or write, and
// reports whether there was one.
func (f *removalSite) atOp(n int, change, during func()) bool {
	GinkgoHelper()
	var ops atomic.Int64 // a creation writes the shards of an index at once
	var inside atomic.Bool
	stop := f.c.Before(func(context.Context, cephtap.Op) {
		if !inside.Load() && ops.Add(1) == int64(n) {
			inside.Store(true)
			during()
			inside.Store(false)
		}
	}, readsOrWrites)
	change()
	stop()
	return ops.Load() >= int64(n)
}

func readsOrWrites(op cephtap.Op) bool { return cephtap.Reads(op) || cephtap.Writes(op) }

// die runs fn and ends its goroutine at the n-th write, from 1, to b's
// metadata, its owners' lists or its data, as a gateway that dies there does,
// and reports whether it got that far.
func (f *removalSite) die(rec *op.BucketRecord, n int, fn func() error) bool {
	GinkgoHelper()
	objects := metadataOf(rec)
	for _, owner := range []meta.Owner{aliceOwner, bobOwner} {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		objects = append(objects, object{pool.Name, pool.NS, oid})
	}
	for _, oid := range f.data(rec) {
		objects = append(objects, object{testDataPool, "", oid})
	}
	var steps atomic.Int64
	stop := f.c.Before(func(context.Context, cephtap.Op) {
		if steps.Add(1) == int64(n) {
			runtime.Goexit()
		}
	}, cephtap.Writes, f.anyOf(objects...))
	done := make(chan struct{})
	go func() {
		defer close(done)
		if err := fn(); err != nil {
			GinkgoWriter.Println("the request that was to die answered", err)
		}
	}()
	Eventually(done).WithTimeout(30 * time.Second).Should(BeClosed())
	stop()
	return steps.Load() >= int64(n)
}

// chownStops is what radosgw's chown of b to bob that stopped before the
// instance's write left: the lists and the entry point
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L699-L751).
func (f *removalSite) chownStops(ctx context.Context) {
	GinkgoHelper()
	cur, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	f.unlist(aliceOwner, "b")
	Expect(f.other.LinkBucketForTest(ctx, bobOwner, cur.Info.Bucket)).To(Succeed())
	ep := meta.NewBucketEntryPoint()
	ep.Bucket, ep.Owner, ep.CreationTime, ep.Linked = cur.Info.Bucket, bobOwner, cur.Info.CreationTime, true
	_, err = driver.WriteEntryPoint(f.other, ctx, ep, false, cur.EPVersion, meta.ObjVersion{})
	Expect(err).NotTo(HaveOccurred())
}

// takeName leaves b as a removal that died after it took the name does: its
// instance claimed, and nothing naming it but alice's list.
func (f *removalSite) takeName(ctx context.Context) {
	GinkgoHelper()
	cur, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	_, err = f.other.ClaimRemoval(ctx, cur)
	Expect(err).NotTo(HaveOccurred())
	Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", cur.EPVersion)).To(Succeed())
	Expect(f.lists()).To(Equal([]string{"alice"}))
}

// linkByID is PUT /admin/bucket of b by its bucket id for uid, through other.
func (f *removalSite) linkByID(ctx context.Context, rec *op.BucketRecord, uid string) error {
	l := op.NewLinkBucket()
	l.UID, l.Bucket, l.BucketID = meta.UserID{ID: uid}, "b", rec.Info.Bucket.ID
	return f.run(ctx, f.other.Env(), l)
}

// uploads makes n uploads in b, and is the names of the ones it has.
func (f *removalSite) uploads(ctx context.Context, n int) (left func() []string) {
	GinkgoHelper()
	rec := f.record(ctx, f.s)
	atOnce(ctx, n, func(ctx context.Context, i int) error {
		_, err := f.s.CreateUpload(ctx, rec, meta.ObjKey{Name: fmt.Sprintf("u%04d", i)}, op.UploadParams{
			Owner: aliceOwner, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(aliceOwner),
		})
		return err
	})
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
func (f *removalSite) onDelete(rec *op.BucketRecord, change func(n int64)) {
	GinkgoHelper()
	var n atomic.Int64
	f.c.Before(func(context.Context, cephtap.Op) { change(n.Add(1)) }, cephtap.Writes, f.anyOf(f.dataOf(rec)...))
}

// claim is the removal's claim b's instance carries, or nil.
func (f *removalSite) claim(rec *op.BucketRecord) []byte {
	return f.c.Object(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()).Xattrs[op.RemovingAttr]
}
