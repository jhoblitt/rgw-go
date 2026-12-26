//go:build integration

package op_test

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

var _ fixtureStore = (*cephsite.Store)(nil)

// newWriteSite is a writeFixture on a site of the spec's own on the run's
// cluster, whose release is the store's.
func newWriteSite(ctx context.Context) *writeFixture {
	GinkgoHelper()
	f := newWriteUsers()
	f.fill(ctx, cephsite.New(ctx, cephsite.Config{Now: smallMtime}))
	return f
}

// newMPSite is newWriteSite with the store as the multipart store and
// radosgw's part limit configured.
func newMPSite(ctx context.Context) *writeFixture {
	GinkgoHelper()
	f := newWriteSite(ctx)
	f.env.Multipart = f.store
	f.conf["rgw_multipart_part_upload_limit"] = "10000"
	return f
}

// atOnce runs fn for each name, side by side: a cluster stores a spec's many
// objects in little more time than one.
func atOnce(names []string, fn func(name string)) {
	GinkgoHelper()
	var wg sync.WaitGroup
	slots := make(chan struct{}, 32)
	for _, name := range names {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			defer GinkgoRecover()
			fn(name)
		})
	}
	wg.Wait()
}

// newZonedSite is newWriteSite with a zone whose default placement has the
// storage classes that edit leaves it.
func newZonedSite(ctx context.Context, edit func(classes map[string]meta.ZoneStorageClass)) *writeFixture {
	GinkgoHelper()
	s := cephsite.Stage(ctx, cephsite.Config{Now: smallMtime})
	s.EditZone("default", func(p *meta.ZoneParams) { edit(p.PlacementPools["default-placement"].StorageClasses) })
	store, err := s.Open(ctx, nil, driver.Options{})
	Expect(err).NotTo(HaveOccurred())
	f := newWriteUsers()
	f.fill(ctx, store)
	return f
}

// newCompressedSite is newWriteSite with a zone that compresses what it stores.
func newCompressedSite(ctx context.Context) *writeFixture {
	GinkgoHelper()
	return newZonedSite(ctx, compressed)
}

// compressed has a zone compress what it stores in STANDARD.
func compressed(classes map[string]meta.ZoneStorageClass) {
	class := classes[meta.StorageClassStandard]
	class.CompressionType = new("zlib")
	classes[meta.StorageClassStandard] = class
}

// newColdSite is newWriteSite with a zone that has a storage class COLD too.
func newColdSite(ctx context.Context) *writeFixture {
	GinkgoHelper()
	return newZonedSite(ctx, func(classes map[string]meta.ZoneStorageClass) {
		classes["COLD"] = meta.ZoneStorageClass{DataPool: classes[meta.StorageClassStandard].DataPool}
	})
}

func placeOf(pool, ns, oid string) place { return place{pool, ns, oid} }

// site is the store of a fixture that newWriteSite made.
func (f *writeFixture) site() *cephsite.Store {
	GinkgoHelper()
	s, ok := f.store.(*cephsite.Store)
	Expect(ok).To(BeTrue(), "the fixture is not on a site")
	return s
}

// headOf is where the head is of key in plain.
func (f *writeFixture) headOf(key meta.ObjKey) place {
	GinkgoHelper()
	return placeOf(f.site().Head(f.rec, key))
}

// at matches what f's gateway sends to p.
func (f *writeFixture) at(p place) cephtap.Match {
	GinkgoHelper()
	return f.site().Site.At(p.pool, p.ns, p.oid)
}

// uploadOf is where the record is of key's upload id in plain.
func (f *writeFixture) uploadOf(key, id string) place {
	GinkgoHelper()
	return placeOf(f.site().UploadMeta(&op.Upload{ID: id, Bucket: f.rec, Key: meta.ObjKey{Name: key}}))
}

// instanceOf is where plain's instance record is.
func (f *writeFixture) instanceOf() place {
	GinkgoHelper()
	return placeOf(f.site().Instance(f.rec.Info.Bucket))
}

// rival is a second gateway on f's site, over a connection of its own.
func (f *writeFixture) rival(ctx context.Context) *cephsite.Gateway {
	GinkgoHelper()
	return f.site().Site.Gateway(ctx, nil, driver.Options{})
}

// watch takes every operation of f's own gateway that match picks and no
// earlier pick has taken, and only sends it on. The site's counters would have
// a rival's too.
func (f *writeFixture) watch(match ...cephtap.Match) *cephtap.Arm {
	return f.site().Site.On(match...).Every().MayTakeNone().Before(func(context.Context, cephtap.Op) {}).Send()
}

// loseRaces has win run before each of the next n writes f's gateway sends to
// the object at p, so that the write meets what win stored, and Ceph refuses
// it. The spec fails unless n writes come.
func (f *writeFixture) loseRaces(n int, p place, win func(ctx context.Context)) {
	GinkgoHelper()
	s := f.site().Site
	at := s.At(p.pool, p.ns, p.oid)
	if f.raced != nil {
		for _, a := range f.raced.tries {
			a.Disarm()
		}
	}
	f.raced = &race{at: p, tries: []*cephtap.Arm{
		s.On(cephtap.Writes, at).Times(n).Before(func(ctx context.Context, _ cephtap.Op) { win(ctx) }).Send(),
		f.watch(cephtap.Writes, at),
	}}
}

// answers is what Ceph said to each write f's gateway has sent to the object at
// p, nil for one that landed: since loseRaces there, or since the site's
// counters were last reset.
func (f *writeFixture) answers(p place) []error {
	GinkgoHelper()
	var ops []cephtap.Op
	if f.raced != nil && f.raced.at == p {
		for _, a := range f.raced.tries {
			Expect(a.Ops()).To(HaveLen(a.Hits()))
			ops = append(ops, a.Ops()...)
		}
	} else {
		for _, w := range f.site().Site.WritesTo(p.pool, p.ns, p.oid) {
			ops = append(ops, w.Op)
		}
	}
	var errs []error
	for i := range ops {
		Expect(ops[i].Sent).To(Equal(1), "a write that Ceph has not answered, or twice")
		errs = append(errs, ops[i].Err)
	}
	return errs
}

// written records what f's gateway writes from here on, but for the bucket
// index, where the entries of what it wrote before may still be completing.
func (f *writeFixture) written() *cephtap.Log {
	GinkgoHelper()
	return f.site().Site.Record(cephtap.Writes, func(o cephtap.Op) bool { return !strings.HasPrefix(o.OID, ".dir.") })
}

// storeChecksumType has the record of key's upload id in plain name t as the
// type of its checksums, which rgw-go creates no upload with.
func (f *writeFixture) storeChecksumType(key, id string, t cksum.Type) {
	GinkgoHelper()
	f.editUpload(key, id, func(info *meta.MultipartUploadInfo) { info.CksumType = uint16(t) })
}

// editUpload changes the record of key's upload id in plain.
func (f *writeFixture) editUpload(key, id string, change func(info *meta.MultipartUploadInfo)) {
	GinkgoHelper()
	p := f.uploadOf(key, id)
	f.site().Site.Edit(p.pool, p.ns, p.oid, func(o *cephstate.Object) {
		d := denc.NewDecoder(o.Data)
		info := meta.DecodeMultipartUploadInfo(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		change(&info)
		e := denc.NewEncoder()
		info.Encode(e, f.store.Release())
		o.Data = e.Bytes()
	})
}

// lost and landed match the answers to a write that met another's and to one
// that did not.
var (
	lost   = MatchError(radosclient.ErrCanceled)
	landed = BeNil()
)

// headWrite is what a write of a head does to its attrs.
type headWrite struct {
	guard []byte // the write tag the head must still have
	set   map[string][]byte
	rm    []string
	mtime time.Time
}

func headWriteOf(w cephstate.Sent) headWrite {
	GinkgoHelper()
	h := headWrite{set: map[string][]byte{}}
	for _, st := range w.Steps() {
		switch st := st.(type) {
		case *radosclient.CmpXattrStep:
			Expect(st.Name).To(Equal(meta.AttrIDTag))
			Expect(st.Op).To(Equal(radosclient.CmpEQ))
			h.guard = st.Value
		case *radosclient.SetXattrStep:
			h.set[st.Name] = st.Value
		case *radosclient.RmXattrStep:
			h.rm = append(h.rm, st.Name)
		default:
			Fail(fmt.Sprintf("a write of a head's attrs with a %T", st))
		}
	}
	var ok bool
	h.mtime, ok = w.Mtime()
	Expect(ok).To(BeTrue(), "the write carries no mtime")
	return h
}

// writeOfHead is the one write f's gateway has sent to the head of key in plain.
func (f *writeFixture) writeOfHead(key meta.ObjKey) headWrite {
	GinkgoHelper()
	p := f.headOf(key)
	sent := f.site().Site.WritesTo(p.pool, p.ns, p.oid)
	Expect(sent).To(HaveLen(1), "writes of %s", key)
	Expect(sent[0].Op.Err).NotTo(HaveOccurred())
	return headWriteOf(sent[0])
}

// setHeadAttrs lays set over the attrs of key in plain through s, as a request
// to that gateway does.
func (f *writeFixture) setHeadAttrs(ctx context.Context, s op.ObjectStore, key string, set map[string][]byte) {
	GinkgoHelper()
	st, err := s.StatObject(ctx, f.rec, meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	Expect(s.SetObjectAttrs(ctx, st, set, nil)).To(Succeed())
}

// replace writes key in plain through s, as another client's PUT does, at the
// real time, which the site's gateways do not have.
func (f *writeFixture) replace(ctx context.Context, s op.ObjectStore, key string) {
	GinkgoHelper()
	const data = "another client's"
	Expect(s.PutObject(ctx, f.rec, meta.ObjKey{Name: key}, strings.NewReader(data), op.PutParams{
		Size: int64(len(data)), Mtime: time.Now(),
	})).Error().NotTo(HaveOccurred())
}

// editBucket stores through s what change makes of plain's record, and returns
// the record as s then reads it.
func editBucket(ctx context.Context, s op.BucketStore, change func(rec *op.BucketRecord)) *op.BucketRecord {
	GinkgoHelper()
	rec, err := s.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	change(rec)
	Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
	rec, err = s.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// staleGateway is another gateway on store's site that still has a bucket's
// record from before change in its metadata cache: store makes the change, and
// its notify is lost.
func staleGateway(ctx context.Context, store *cephsite.Store, name string, change func(rec *op.BucketRecord)) *cephsite.Store {
	GinkgoHelper()
	g := store.Site.Gateway(ctx, map[string]string{
		"rgw_enable_gc_threads": "false", "rgw_enable_lc_threads": "false", "rgw_enable_quota_threads": "false",
	}, driver.Options{})
	running, stop := context.WithCancel(context.WithoutCancel(ctx))
	ended := make(chan error, 1)
	go func() { ended <- g.Run(running) }()
	DeferCleanup(func() {
		stop()
		Eventually(ended).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
	})
	before, err := store.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	// The cache is on once the gateway's watch is registered.
	reads := g.Tap.Record(cephtap.Reads)
	Eventually(func(eg Gomega) {
		_, gerr := g.GetBucket(ctx, "", name)
		eg.Expect(gerr).NotTo(HaveOccurred())
		reads.Clear()
		_, gerr = g.GetBucket(ctx, "", name)
		eg.Expect(gerr).NotTo(HaveOccurred())
		eg.Expect(reads.Ops()).To(BeEmpty())
	}).WithTimeout(10*time.Second).WithPolling(20*time.Millisecond).Should(Succeed(), "the gateway answers from its cache")
	rec, err := store.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	change(rec)
	lost := store.Site.On(cephtap.Is(cephtap.KindNotify)).Every().Refuse(cephtap.ETIMEDOUT)
	Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
	Expect(lost.Hits()).NotTo(BeZero(), "the change's notify")
	lost.Disarm()
	stale, err := g.GetBucket(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	Expect(stale.Version).To(Equal(before.Version), "the record in the gateway's cache")
	return g.Store
}

// fillVersions makes the bucket name one with flags. When they say that its
// versioning is or was enabled, it holds two versions of k, the null one
// written before versioning was enabled, a delete marker over them, and pre,
// written before versioning too, with a tail. Otherwise it holds k and pre
// alone. The version of k that is not null, or k, is under a retention and a
// legal hold.
func fillVersions(ctx context.Context, store *cephsite.Store, name string, flags uint32) *op.BucketRecord {
	GinkgoHelper()
	locked := op.PutParams{Attrs: map[string][]byte{
		meta.AttrObjectRetention: retentionBytes("COMPLIANCE", time.Now().Add(time.Hour)),
		meta.AttrObjectLegalHold: legalHoldBytes("ON"),
	}}
	rec, err := store.GetBucket(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	store.AddObject(rec, meta.ObjKey{Name: "pre"}, strings.Repeat("p", 4<<20+1), op.PutParams{})
	if flags&meta.BucketVersioned == 0 {
		store.AddObject(rec, meta.ObjKey{Name: "k"}, "k", locked)
	} else {
		store.AddObject(rec, meta.ObjKey{Name: "k"}, "null", op.PutParams{})
		rec.Info.Flags |= meta.BucketVersioned
		Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
		store.AddObject(rec, meta.ObjKey{Name: "k", Instance: "v2"}, "v2", locked)
		_, err = store.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
	}
	store.Settle(rec)
	rec.Info.Flags |= flags
	Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
	return rec
}

// versionsIn is what the listing with versions of the bucket name shows.
func versionsIn(ctx context.Context, store *cephsite.Store, name string) (keys []meta.ObjKey) {
	GinkgoHelper()
	rec, err := store.GetBucket(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	res, err := store.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
	Expect(err).NotTo(HaveOccurred())
	for _, e := range res.Entries {
		keys = append(keys, e.Key)
	}
	return keys
}

// objectOps records what f's gateway asks of plain's objects from here on.
func (f *writeFixture) objectOps() *cephtap.Log {
	GinkgoHelper()
	s := f.site()
	p := f.headOf(meta.ObjKey{Name: "k"})
	return s.Site.Record(cephtap.In(s.Site.Place(p.pool, p.ns)))
}

// tiered makes the head of key in plain say, as radosgw's lifecycle has it say,
// that the object's data is in a cloud tier of type. An empty type leaves it.
func (f *writeFixture) tiered(key, tier string) {
	GinkgoHelper()
	if tier == "" {
		return
	}
	p, rel := f.headOf(meta.ObjKey{Name: key}), f.store.Release()
	f.site().Site.Edit(p.pool, p.ns, p.oid, func(o *cephstate.Object) {
		d := denc.NewDecoder(o.Xattrs[meta.AttrManifest])
		m := meta.DecodeManifest(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		m.TierType = tier
		e := denc.NewEncoder()
		m.Encode(e, rel)
		o.Xattrs[meta.AttrManifest] = e.Bytes()
	})
}
