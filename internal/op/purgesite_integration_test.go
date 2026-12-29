//go:build integration

package op_test

import (
	"context"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
)

// purgeWatch passes the calls a purge makes of the bucket store on to it and
// keeps what they asked. listed and claiming, when set, run after a listing
// and ahead of a claim, given its number, from 0; claimed runs after a claim
// that was made.
type purgeWatch struct {
	op.BucketStore
	listed   func(ctx context.Context, n int, page []op.ObjectEntry)
	claiming func(ctx context.Context, n int)
	claimed  func()

	lists            []op.ListObjectsParams
	claims, releases int
}

// maxPurgeLists is more pages than any spec's purge takes, so that a purge
// that never ends fails its spec.
const maxPurgeLists = 50

func (w *purgeWatch) ListObjects(ctx context.Context, rec *op.BucketRecord, p op.ListObjectsParams) (op.ListObjectsResult, error) {
	n := len(w.lists)
	if n == maxPurgeLists {
		return op.ListObjectsResult{}, fmt.Errorf("the purge listed the bucket %d times", n)
	}
	w.lists = append(w.lists, p)
	res, err := w.BucketStore.ListObjects(ctx, rec, p)
	if err == nil && w.listed != nil {
		w.listed(ctx, n, res.Entries)
	}
	return res, err
}

func (w *purgeWatch) ClaimRemoval(ctx context.Context, rec *op.BucketRecord) (*op.BucketRecord, error) {
	n := w.claims
	w.claims++
	if w.claiming != nil {
		w.claiming(ctx, n)
	}
	got, err := w.BucketStore.ClaimRemoval(ctx, rec)
	if err == nil && w.claimed != nil {
		w.claimed()
	}
	return got, err
}

func (w *purgeWatch) ReleaseRemoval(ctx context.Context, rec *op.BucketRecord) {
	w.releases++
	w.BucketStore.ReleaseRemoval(ctx, rec)
}

// purgeSite is a writeFixture whose buckets have one index shard, so that a
// bucket lists in the order of its names, and whose gateway tells a time that
// a spec can move. It purges through a purgeWatch and a deleteWatch.
type purgeSite struct {
	*writeFixture
	buckets *purgeWatch
	objects *deleteWatch
	late    atomic.Int64 // a time.Duration past smallMtime
}

func newPurgeSite(ctx context.Context) *purgeSite {
	GinkgoHelper()
	x := &purgeSite{writeFixture: newWriteUsers()}
	x.fill(ctx, cephsite.New(ctx, cephsite.Config{
		Now:     func() time.Time { return smallMtime().Add(time.Duration(x.late.Load())) },
		Options: map[string]string{"rgw_override_bucket_index_max_shards": "1"},
	}))
	x.buckets, x.objects = &purgeWatch{BucketStore: x.store}, &deleteWatch{ObjectStore: x.store}
	x.env.Buckets, x.env.Objects, x.env.BucketAdmin = x.buckets, x.objects, x.site()
	return x
}

// empty removes the one object the fixture gave plain.
func (x *purgeSite) empty(ctx context.Context) {
	GinkgoHelper()
	small := meta.ObjKey{Name: "small"}
	_, err := x.store.DeleteObject(ctx, x.rec, small, op.DeleteParams{})
	Expect(err).NotTo(HaveOccurred())
	x.store.Settle(x.rec, small)
}

// flags stores flags as plain's.
func (x *purgeSite) flags(ctx context.Context, flags uint32) {
	GinkgoHelper()
	x.rec = editBucket(ctx, x.store, func(rec *op.BucketRecord) { rec.Info.Flags = flags })
}

// hold puts the version key of plain under a legal hold.
func (x *purgeSite) hold(ctx context.Context, key meta.ObjKey) {
	GinkgoHelper()
	st, err := x.store.StatObject(ctx, x.rec, key)
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Exists).To(BeTrue())
	Expect(x.store.SetObjectAttrs(ctx, st, map[string][]byte{meta.AttrObjectLegalHold: legalHoldBytes("ON")}, nil)).To(Succeed())
	x.store.Settle(x.rec)
}

// fillNames stores keys, which are of different names, in plain.
func (x *purgeSite) fillNames(ctx context.Context, keys []meta.ObjKey) {
	GinkgoHelper()
	byName, names := map[string]meta.ObjKey{}, make([]string, 0, len(keys))
	for _, k := range keys {
		byName[k.Name], names = k, append(names, k.Name)
	}
	atOnce(names, func(name string) {
		_, err := x.store.PutObject(ctx, x.rec, byName[name], strings.NewReader("x"), op.PutParams{Size: 1})
		Expect(err).NotTo(HaveOccurred())
	})
	x.store.Settle(x.rec)
}

// fillVersions stores keys, the versions of one name as they list, newest
// first, in plain.
func (x *purgeSite) fillVersions(ctx context.Context, keys []meta.ObjKey) {
	GinkgoHelper()
	for _, k := range slices.Backward(keys) {
		x.putVersion(ctx, k.Name, k.Instance, "x")
	}
}

// stick has a delete of each of keys, which are versions in plain, answer
// NoSuchKey and remove nothing: the index lists it and has lost its instance
// entry, and its head is there.
func (x *purgeSite) stick(keys []meta.ObjKey) {
	GinkgoHelper()
	s := x.site()
	for _, k := range keys {
		pool, ns, oid := s.Shard(x.rec, k.Name)
		s.Site.RemoveEntry(pool, ns, oid, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: k.Name, Instance: k.Instance}, false))
	}
}

// held is plain as a purge that holds it reads it before each page.
func (x *purgeSite) held(ctx context.Context) (*op.BucketRecord, error) {
	return x.store.GetBucketUncached(ctx, "", "plain")
}

// purge purges plain in pages of ten.
func (x *purgeSite) purge(ctx context.Context, hold op.BucketHold) error {
	return op.PurgeObjectsForTest(ctx, x.env, hold, 10)
}

// left is what plain still lists.
func (x *purgeSite) left(ctx context.Context) []meta.ObjKey {
	GinkgoHelper()
	rec, err := x.held(ctx)
	Expect(err).NotTo(HaveOccurred())
	x.store.Settle(rec)
	return versionsIn(ctx, x.site(), "plain")
}

// deleted is the keys the purge has asked to delete.
func (x *purgeSite) deleted() []meta.ObjKey {
	var out []meta.ObjKey
	for _, r := range x.objects.removed() {
		out = append(out, r.key)
	}
	return out
}

// markers is where each page started.
func (x *purgeSite) markers() []string {
	out := make([]string, 0, len(x.buckets.lists))
	for _, p := range x.buckets.lists {
		out = append(out, p.Marker+"@"+p.MarkerInstance)
	}
	return out
}

// relisted checks that every page after the first resumed at the name the
// page before it ended on, as RelistMarker resumes, and that each is
// RadosBucket::remove's listing.
func (x *purgeSite) relisted() {
	GinkgoHelper()
	for i, p := range x.buckets.lists {
		want := op.ListObjectsParams{ListVersions: true, AllowUnordered: true, MaxKeys: 10}
		if i > 0 {
			Expect(p.Marker).NotTo(BeEmpty(), "page %d's marker", i)
			want.Marker, want.RelistMarker = p.Marker, true
		}
		Expect(p).To(Equal(want), "page %d", i)
	}
}

// removal is an admin's request to remove plain and what it holds.
func (x *purgeSite) removal() (*op.RemoveBucketAdmin, *op.Request) {
	o := op.NewRemoveBucketAdmin()
	o.Bucket, o.PurgeObjects = "plain", true
	r := x.req(http.MethodDelete, "", "")
	r.Identity.Caps = meta.Caps{"buckets": meta.CapAll}
	return o, r
}

// lead has the name lead to plain, with a copy of plain's instance at it, as a
// rename to name leaves it that stopped before it removed the old name. No
// gateway hears of it.
func (x *purgeSite) lead(name string) {
	GinkgoHelper()
	s, b := x.site(), x.rec.Info.Bucket
	to := meta.BucketID{Name: name, ID: b.ID, Marker: b.Marker}
	pool, ns, oid := s.Instance(to)
	s.Site.Store(pool, ns, oid, s.Site.Object(s.Instance(b)).Clone())
	e := denc.NewEncoder()
	meta.BucketEntryPoint{Bucket: to, Owner: x.alice.Owner, Linked: true}.Encode(e, s.Release())
	pool, ns, oid = s.EntryPoint(to)
	s.Site.Store(pool, ns, oid, &cephstate.Object{Data: e.Bytes()})
}

// versionsOf is n versions of name, newest first, as a name's versions
// list.
func versionsOf(name string, n int) []meta.ObjKey {
	out := make([]meta.ObjKey, 0, n)
	for i := range n {
		out = append(out, meta.ObjKey{Name: name, Instance: fmt.Sprintf("v%04d", n-i)})
	}
	return out
}

// namesOf is one version each of n names, prefix and a number.
func namesOf(prefix string, n int) []meta.ObjKey {
	out := plainNames(prefix, n)
	for i := range out {
		out[i].Instance = "v1"
	}
	return out
}

// plainNames is n keys without a version, prefix and a number.
func plainNames(prefix string, n int) []meta.ObjKey {
	out := make([]meta.ObjKey, 0, n)
	for i := range n {
		out = append(out, meta.ObjKey{Name: fmt.Sprintf("%s%04d", prefix, i)})
	}
	return out
}
