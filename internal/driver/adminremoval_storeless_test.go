package driver_test

import (
	"context"
	"maps"
	"strconv"
	"strings"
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

// removalFixture is removalSite in memory, for the specs that have not moved
// off it: two gateways on one cluster, s, which runs the admin removals with
// its metadata cache on, and other, whose changes s may miss.
type removalFixture struct {
	c        *fakerados.Cluster
	s, other *driver.Store
	logs     *syncBuffer
	ahead    atomic.Int64 // how far both gateways' clocks have moved
	ops      *stoppable   // what both gateways send
}

// stoppable is a cluster that can fail every write past a number of them, as
// those of a process that stopped there.
type stoppable struct {
	*fakerados.Cluster
	stops      atomic.Bool
	writesLeft atomic.Int64
}

func (t *stoppable) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := t.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &stoppablePool{Pool: p, of: t}, nil
}

type stoppablePool struct {
	radosclient.Pool
	of *stoppable
}

func (p *stoppablePool) Write(ctx context.Context, oid string, w *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	if p.of.stops.Load() && p.of.writesLeft.Add(-1) < 0 {
		return 0, &radosclient.Error{Errno: int32(syscall.EIO), Op: "write " + oid}
	}
	return p.Pool.Write(ctx, oid, w, flags)
}

// movedTo is the account a user moves into.
const movedTo = "RGW00000000000000001"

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
	f.ops = &stoppable{Cluster: f.c}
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

// loseNotifies makes every later cache notify fail, so that s keeps what its
// cache holds.
func (f *removalFixture) loseNotifies() {
	for i := range 8 {
		f.c.FailNotify(removalControl, "", "notify."+strconv.Itoa(i), 100000, radosclient.ErrTimedOut)
	}
}

// linkByID is PUT /admin/bucket of b by its bucket id for uid, through other.
func (f *removalFixture) linkByID(ctx context.Context, rec *op.BucketRecord, uid string) error {
	l := op.NewLinkBucket()
	l.UID, l.Bucket, l.BucketID = meta.UserID{ID: uid}, "b", rec.Info.Bucket.ID
	return f.run(ctx, f.other.Env(), l)
}

// link is PUT /admin/bucket of name for uid, renamed when to is not empty.
func (f *removalFixture) link(ctx context.Context, uid, name, to string) error {
	l := op.NewLinkBucket()
	l.UID, l.Bucket, l.NewBucketName = meta.UserID{ID: uid}, name, to
	return f.run(ctx, f.other.Env(), l)
}

// deleteBucket is S3's DELETE of b, past its permission check.
func (f *removalFixture) deleteBucket(ctx context.Context) error {
	o, r := &op.DeleteBucket{}, &op.Request{Env: f.s.Env(), Bucket: "b"}
	if err := o.Init(ctx, r); err != nil {
		return err
	}
	return o.Execute(ctx, r)
}

func (f *removalFixture) otherCreates(ctx context.Context, name string, owner meta.Owner) *op.BucketRecord {
	GinkgoHelper()
	rec, err := f.other.CreateBucket(ctx, op.CreateBucketParams{
		Name: name, Owner: owner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: attrsWithACL(owner), Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// radosgwBeginsGiving is radosgwGives stopped before the entry point's write.
func (f *removalFixture) radosgwBeginsGiving(ctx context.Context, name string, owner meta.Owner) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	pool, oid := driver.OwnerBucketsObj(f.s, rec.Info.Owner)
	if o := f.c.Object(pool.Name, pool.NS, oid); o != nil {
		delete(o.Omap, name)
	}
	f.via(ctx, name, func(rec *op.BucketRecord) {
		rec.Info.Owner, rec.Attrs[meta.AttrACL] = owner, attrsWithACL(owner)[meta.AttrACL]
	})
	Expect(f.other.LinkBucketForTest(ctx, owner, rec.Info.Bucket)).To(Succeed())
}

// via changes the bucket through the name, as a client's configuration request
// does: the whole instance written under the version read.
func (f *removalFixture) via(ctx context.Context, name string, change func(rec *op.BucketRecord)) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	change(rec)
	Expect(f.other.PutBucketInfo(ctx, rec)).To(Succeed(), "the write through %s", name)
}

// stopped runs change as a process that stops after n RADOS writes, and
// reports whether change wanted more of them.
func (f *removalFixture) stopped(n int, change func()) bool {
	f.ops.writesLeft.Store(int64(n))
	f.ops.stops.Store(true)
	change()
	f.ops.stops.Store(false)
	return f.ops.writesLeft.Load() < 0
}

// bobs checks that b is bob's, whole and claimed by no removal.
func (f *removalFixture) bobs(ctx context.Context) {
	GinkgoHelper()
	instance, ep, lists := f.owners(ctx)
	Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
	Expect(lists).To(Equal([]string{"bob"}))
	rec, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	Expect(f.indexObjects(rec)).NotTo(BeEmpty())
	Expect(rec.Attrs).NotTo(HaveKey(op.RemovingAttr))
}
