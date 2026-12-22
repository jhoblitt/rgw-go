package driver_test

import (
	"context"
	"fmt"
	"maps"
	"strconv"
	"strings"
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
	for _, st := range []**driver.Store{&f.s, &f.other} {
		var err error
		*st, err = driver.Open(ctx, f.c, conf(nil), driver.Options{Release: &rel})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup((*st).Close)
	}
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	go func() { done <- driver.WatchControlForTest(runCtx, f.s) }()
	DeferCleanup(func() {
		cancel()
		Eventually(done).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive())
	})
	Eventually(f.logs.String).WithTimeout(5*time.Second).WithPolling(time.Millisecond).
		Should(ContainSubstring("all control watches registered"), "the metadata cache on")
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

func (f *removalFixture) run(ctx context.Context, env *op.Env, o op.Op) error {
	admin := meta.NewUserInfo()
	admin.UserID = meta.UserID{ID: "admin"}
	return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{
		User: &admin, Owner: meta.UserOwner(admin.UserID), OpMask: op.OpTypeAll, Caps: meta.Caps{"buckets": meta.CapAll, "users": meta.CapAll},
	}})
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

// owners is who holds b: the instance's owner, the entry point's, and the
// users whose bucket lists name it.
func (f *removalFixture) owners(ctx context.Context) (instance, entryPoint string, lists []string) {
	GinkgoHelper()
	rec, err := f.other.GetBucketUncached(ctx, "", "b")
	Expect(err).NotTo(HaveOccurred())
	return rec.Info.Owner.String(), rec.EntryPoint.Owner.String(), f.lists()
}

// lists is the users whose bucket lists name b.
func (f *removalFixture) lists() []string {
	lists := []string{}
	for _, owner := range []meta.Owner{aliceOwner, bobOwner, carolOwner} {
		pool, oid := driver.OwnerBucketsObj(f.s, owner)
		if o := f.c.Object(pool.Name, pool.NS, oid); o != nil && len(o.Omap["b"]) > 0 {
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

// linkByID is PUT /admin/bucket of b by its bucket id for uid, through other.
func (f *removalFixture) linkByID(ctx context.Context, rec *op.BucketRecord, uid string) error {
	l := op.NewLinkBucket()
	l.UID, l.Bucket, l.BucketID = meta.UserID{ID: uid}, "b", rec.Info.Bucket.ID
	return f.run(ctx, f.other.Env(), l)
}

var _ = Describe("the admin removals on a gateway that missed another's change", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var f *removalFixture
			BeforeEach(func(ctx SpecContext) { f = newRemovalFixture(ctx, rel) })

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

			It("links by its id a bucket a removal that died took the name of", func(ctx SpecContext) {
				rec := f.create(ctx, 0)
				f.fill(ctx, 2)
				inst := rec.Info.Bucket.InstanceOID()
				claimed := f.c.Object(rookMetaPool, rookRoot, inst)
				claimed.Xattrs[op.RemovingAttr] = []byte("a removal's")
				driver.DropCachedInstance(f.other, rec.Info.Bucket)
				Expect(driver.RemoveEntryPoint(f.other, ctx, "", "b", rec.EPVersion)).To(Succeed())
				Expect(f.linkByID(ctx, rec, "bob")).To(Succeed())
				instance, ep, lists := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
				Expect(lists).To(Equal([]string{"bob"}))
				Expect(f.listed(ctx)).To(HaveLen(2))
			})
		})
	}
})
