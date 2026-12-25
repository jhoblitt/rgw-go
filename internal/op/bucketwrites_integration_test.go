//go:build integration

package op_test

import (
	"context"
	"maps"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// loseBucketRace has a rival change plain's record, as change does, before the
// next write f's gateway sends to it, and returns the record the rival leaves,
// which is empty until then.
func (f *writeFixture) loseBucketRace(ctx context.Context, change func(rec *op.BucketRecord)) *op.BucketRecord {
	GinkgoHelper()
	other, won := f.rival(ctx), &op.BucketRecord{}
	f.loseRaces(1, f.instanceOf(), func(ctx context.Context) { *won = *editBucket(ctx, other, change) })
	return won
}

// withAttrs is a change of a bucket's record that lays set over its attrs.
func withAttrs(set map[string][]byte) func(rec *op.BucketRecord) {
	return func(rec *op.BucketRecord) { maps.Copy(rec.Attrs, set) }
}

// losesEveryRace runs o, a write of plain, against a rival that rewrites
// plain's record before each of its tries, and expects it to give up after
// sixteen: the first and retry_raced_bucket_write's fifteen
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.h#L189-L195 at v19.2.7).
func (f *writeFixture) losesEveryRace(ctx context.Context, o op.Op, r *op.Request) {
	GinkgoHelper()
	other, at := f.rival(ctx), f.instanceOf()
	var won *op.BucketRecord
	f.loseRaces(16, at, func(ctx context.Context) { won = editBucket(ctx, other, func(*op.BucketRecord) {}) })
	reads := f.watch(cephtap.Reads, f.site().Site.At(at.pool, at.ns, at.oid))
	Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrConcurrentModification))
	Expect(f.answers(at)).To(And(HaveLen(16), HaveEach(lost)))
	Expect(reads.Hits()).To(Equal(16), "the load, then one read before each retry")
	reads.Disarm()
	left, err := other.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	Expect(left).To(Equal(won), "the bucket is as the last write it lost to left it")
}

// stopsAtAnotherBucket runs o, a write of plain, against a rival that removes
// plain and makes another bucket under the name before the write, and expects
// o to write nothing into that one.
func (f *writeFixture) stopsAtAnotherBucket(ctx context.Context, o op.Op, r *op.Request) {
	GinkgoHelper()
	other, at := f.rival(ctx), f.instanceOf()
	var made *op.BucketRecord
	f.loseRaces(1, at, func(ctx context.Context) { made = f.recreate(ctx, other) })
	s := f.site().Site
	elsewhere := f.watch(cephtap.Writes, cephtap.In(s.Place(at.pool, at.ns)), func(o cephtap.Op) bool { return o.OID != at.oid })
	Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrConcurrentModification))
	Expect(made.Info.Bucket.ID).NotTo(Equal(f.rec.Info.Bucket.ID))
	Expect(f.answers(at)).To(HaveExactElements(lost))
	Expect(elsewhere.Hits()).To(BeZero(), "radosgw writes into the bucket re-created under the name")
	left, err := other.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	Expect(left.Info).To(Equal(made.Info))
	Expect(left.Attrs).To(Equal(made.Attrs))
}

// removePlain removes plain, with the one object the fixture gave it, through s
// and returns its last record.
func (f *writeFixture) removePlain(ctx context.Context, s *cephsite.Gateway) *op.BucketRecord {
	GinkgoHelper()
	small := meta.ObjKey{Name: "small"}
	_, err := s.DeleteObject(ctx, f.rec, small, op.DeleteParams{})
	Expect(err).NotTo(HaveOccurred())
	s.Settle(f.rec, small)
	rec, err := s.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	Expect(s.DeleteBucket(ctx, rec)).To(Succeed())
	return rec
}

// recreate removes plain and makes another bucket of alice's under the name,
// through s.
func (f *writeFixture) recreate(ctx context.Context, s *cephsite.Gateway) *op.BucketRecord {
	GinkgoHelper()
	rec := f.removePlain(ctx, s)
	made, err := s.CreateBucket(ctx, op.CreateBucketParams{
		Name: "plain", Owner: f.alice.Owner, Zonegroup: s.ZoneGroup().ID, Placement: rec.Info.PlacementRule,
		Attrs: map[string][]byte{meta.AttrACL: f.aliceACL},
	})
	Expect(err).NotTo(HaveOccurred())
	return made
}

// recordSteps gives f's requests a gateway of their own that keeps no metadata
// cache, and appends to seen what it asks Ceph for: "load" for each read of a
// bucket's record, or of the name of one that is not there, and "write" for
// each write of plain's record, and "entry" for a write of its entry in a
// lifecycle shard. It returns what that gateway sends through.
func (f *writeFixture) recordSteps(ctx context.Context, seen *[]string) *cephtap.Tap {
	GinkgoHelper()
	s := f.site().Site
	g := s.Gateway(ctx, map[string]string{"rgw_cache_enabled": "false"}, driver.Options{})
	at, name := f.instanceOf(), placeOf(f.site().EntryPoint(f.rec.Info.Bucket))
	step := func(name string) cephtap.Hook {
		return func(context.Context, cephtap.Op) { *seen = append(*seen, name) }
	}
	record := s.At(at.pool, at.ns, at.oid)
	g.Tap.Before(step("load"), cephtap.Reads, record)
	g.Tap.Before(step("write"), cephtap.Writes, record)
	g.Tap.After(func(ctx context.Context, o cephtap.Op) {
		if o.Err != nil {
			step("load")(ctx, o)
		}
	}, cephtap.Reads, cephtap.In(s.Place(name.pool, name.ns)), func(o cephtap.Op) bool { return !strings.HasPrefix(o.OID, ".bucket.meta.") })
	for _, method := range []string{"lc_set_entry", "lc_rm_entry"} {
		g.Tap.Before(step("entry"), cephtap.Calls(method))
	}
	f.env.Buckets, f.env.Lifecycle = g, g
	return g.Tap
}

// refuseBucketWrite has Ceph's client answer EIO to the next write of plain's
// record through t.
func (f *writeFixture) refuseBucketWrite(t *cephtap.Tap) {
	GinkgoHelper()
	at := f.instanceOf()
	t.On(cephtap.Writes, f.site().Site.At(at.pool, at.ns, at.oid)).Refuse(cephtap.EIO)
}

// storeBucketAttr writes the attr into plain's stored record past the gateway,
// so that it can be what no gateway stores, an empty one for one.
func (f *writeFixture) storeBucketAttr(ctx context.Context, name string, value []byte) {
	GinkgoHelper()
	// A write of the gateway's own drops the record from its cache.
	editBucket(ctx, f.store, func(*op.BucketRecord) {})
	at := f.instanceOf()
	f.site().Site.Edit(at.pool, at.ns, at.oid, func(o *cephstate.Object) { o.Xattrs[name] = value })
}

// lcEntries is every entry the zone's lifecycle shards hold, by key.
func (f *writeFixture) lcEntries() map[string]rgwcls.LCEntry {
	GinkgoHelper()
	at := f.site().ZoneParams().LCPool
	out := map[string]rgwcls.LCEntry{}
	for oid, o := range f.site().Site.Objects(at.Name, at.NS) {
		for k, b := range o.Omap {
			d := denc.NewDecoder(b)
			out[k] = rgwcls.DecodeLCEntry(d)
			Expect(d.Err()).NotTo(HaveOccurred(), "%s holds %q", oid, k)
		}
	}
	return out
}

// lcEntry is the entries when plain's is the only one, as a write of its
// configuration sets it: get_bucket_lc_key's key and no pass begun.
func (f *writeFixture) lcEntry() map[string]rgwcls.LCEntry {
	key := ":plain:" + f.rec.Info.Bucket.Marker
	return map[string]rgwcls.LCEntry{key: {Bucket: key, Status: rgwcls.LCStatusUninitial}}
}
