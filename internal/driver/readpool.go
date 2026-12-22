package driver

import (
	"context"
	"fmt"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// readConfig is the read path's options, read once at Open. The defaults in
// the comments are rgw.yaml.in's at v19.2.6 and v20.2.4.
type readConfig struct {
	chunk  uint64 // rgw_max_chunk_size, 4 MiB: what a prefetch reads of the head
	maxReq uint64 // rgw_get_obj_max_req_size, 4 MiB: the most one data read asks for
	window uint64 // rgw_get_obj_window_size, 16 MiB: the most the data reads in flight ask for
}

// loadReadConfig reads the read path's options. It refuses a zero chunk or
// request size, with which no read makes progress, and a window smaller than
// one request, which radosgw takes but then fails every data read larger
// than the window with EDEADLK (the aio throttles' get,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_aio_throttle.cc#L40-L42 at v19.2.6
// and v20.2.4).
func loadReadConfig(conf *cephconf.Options) (readConfig, error) {
	var r reads
	c := readConfig{
		chunk:  readOption(&r, conf.Size, "rgw_max_chunk_size"),
		maxReq: readOption(&r, conf.Size, "rgw_get_obj_max_req_size"),
		window: readOption(&r, conf.Size, "rgw_get_obj_window_size"),
	}
	if r.err != nil {
		return readConfig{}, fmt.Errorf("reading the read options: %w", r.err)
	}
	if c.chunk == 0 || c.maxReq == 0 || c.window < c.maxReq {
		return readConfig{}, fmt.Errorf("driver: rgw_max_chunk_size %d, rgw_get_obj_max_req_size %d, rgw_get_obj_window_size %d: "+
			"a zero chunk or request size, or a window below one request, cannot read", c.chunk, c.maxReq, c.window)
	}
	return c, nil
}

// dataPool is rgw_get_obj_data_pool for an object outside the extra-data
// pool
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_obj_manifest.cc#L412-L430 at v19.2.6
// and v20.2.4): the bucket's explicit data pool when it has one, else the
// data pool of the rule's placement for the rule's storage class
// (RGWZoneParams::get_head_data_pool,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_zone.h#L285-L308 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_zone.h#L307-L330 at v20.2.4),
// else that of the zonegroup's default placement for its storage class. ok is
// false when the zone has neither placement. radosgw's head-object helpers
// answer -EIO there, logging "probably misconfiguration" (get_obj_head_ref,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2508-L2512 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2616-L2620 at v20.2.4),
// while its object stat drops the failure (docs/ceph-upstream-bugs.md).
func (s *Store) dataPool(rule meta.PlacementRule, bucket meta.BucketID) (pool meta.Pool, ok bool) {
	if bucket.ExplicitPlacement.DataPool.Name != "" {
		return bucket.ExplicitPlacement.DataPool, true
	}
	if rule != (meta.PlacementRule{}) {
		if pi, found := s.zone.Params.PlacementPools[rule.Name]; found {
			return classPool(pi, rule.StorageClass), true
		}
	}
	def := s.zone.ZoneGroup.DefaultPlacement
	pi, found := s.zone.Params.PlacementPools[def.Name]
	if !found {
		return meta.Pool{}, false
	}
	return classPool(pi, def.StorageClass), true
}

// classPool is RGWZonePlacementInfo::get_data_pool
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_zone_types.h#L281-L290 at v19.2.6
// and v20.2.4): the storage class's data pool, or STANDARD's for a class the
// placement does not list, so an object of a since-removed class still reads.
// A listed class without a data pool also takes STANDARD's, where radosgw
// takes an empty pool (docs/differences.md).
func classPool(pi meta.ZonePlacementInfo, class string) meta.Pool {
	if c, ok := pi.StorageClasses[class]; ok && c.DataPool != nil {
		return *c.DataPool
	}
	return deref(pi.StorageClasses[meta.StorageClassStandard].DataPool, meta.Pool{})
}

// objRef is a RADOS object of a bucket: its pool handle, which carries the
// locator when there is one, its name and its locator.
type objRef struct {
	pool radosclient.Pool
	oid  string
	loc  string
}

// rawRef resolves obj through rule as rgw_obj_to_raw does: the pool from
// dataPool, the name and locator as get_obj_bucket_and_oid_loc derives them.
// A placement that resolves no pool is UnknownError, the -EIO of radosgw's
// head-object helpers. A resolved pool without a name is InvalidArgument:
// radosgw opens it with create set, which librados refuses with EINVAL
// (RadosClient::pool_create,
// https://github.com/ceph/ceph/blob/v19.2.6/src/librados/RadosClient.cc#L686-L687 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/librados/RadosClient.cc#L688-L689 at v20.2.4).
// A pool that does not exist fails with an error that wraps
// radosclient.ErrNotFound and names it.
func (s *Store) rawRef(ctx context.Context, rule meta.PlacementRule, obj meta.Obj) (objRef, error) {
	pool, ok := s.dataPool(rule, obj.Bucket)
	return s.openRef(ctx, resolvedPool{pool: pool, ok: ok, kind: "data pool", rule: rule}, obj, op.ScopeObject)
}

// resolvedPool is a placement's answer for one object: the pool, whether any
// placement resolved it, and, for errors, which pool of which rule it is.
type resolvedPool struct {
	pool meta.Pool
	ok   bool
	kind string
	rule meta.PlacementRule
}

// openRef is the part of rgw_obj_to_raw and rgw_get_rados_ref that follows
// the pool's resolution: no pool is the head-object helpers' -EIO,
// UnknownError; a pool without a name is librados's EINVAL,
// InvalidArgument; a failed open is op.FromRADOS under scope. The name and
// locator are get_obj_bucket_and_oid_loc's, and the handle carries the
// locator.
func (s *Store) openRef(ctx context.Context, p resolvedPool, obj meta.Obj, scope op.Scope) (objRef, error) {
	if !p.ok {
		return objRef{}, fmt.Errorf("%w: no %s for placement %q of bucket %s", op.ErrUnknown, p.kind, p.rule, obj.Bucket.Name)
	}
	if p.pool.Name == "" {
		return objRef{}, fmt.Errorf("%w: the %s for placement %q of bucket %s has no name", op.ErrInvalidArgument, p.kind, p.rule, obj.Bucket.Name)
	}
	h, err := s.pools.get(ctx, p.pool)
	if err != nil {
		return objRef{}, op.FromRADOS(err, scope)
	}
	stripe := meta.Stripe{Obj: obj}
	ref := objRef{pool: h, oid: stripe.OID(), loc: stripe.Locator()}
	if ref.loc != "" {
		ref.pool = h.WithLocator(ref.loc)
	}
	return ref, nil
}

// headRef is rawRef for the head object of key in rec's bucket, which the
// bucket's placement rule places.
//
// An instance that names no version of the key is ErrNoSuchKey, whoever
// asks: the name it spells answers for another key and instance too
// (meta.AliasedInstance), so a read of it would leave the key the request is
// authorized on, and a write would write another version's head. The reads
// and the delete answer such an instance before they reach a name
// (noVersion, DeleteObject); this is the refusal its other callers meet —
// headwrite.go, link_removal.go, olh_head.go, delete.go, attrs.go,
// mp_abort.go, mp_complete.go and stat.go — as the upload id's is repeated
// in metaRef. Two callers go past it, through purgeRef: the admin bypass-gc
// purge, and uploadHead, which reads the head and writes nothing.
func (s *Store) headRef(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (objRef, error) {
	if meta.AliasedInstance(key.Instance) {
		return objRef{}, fmt.Errorf("%w: %s names no version: its id holds an underscore", op.ErrNoSuchKey, versionName(rec, key))
	}
	return s.purgeRef(ctx, rec, key)
}

// purgeRef is headRef without its refusal of an instance that names no
// version: the reference headRef builds once the instance has passed, and
// the one two callers build without the refusal: the admin bypass-gc purge
// (bypassPurge), the only one that writes through it, and uploadHead, which
// reads whether a version names an upload's parts. The purge needs it:
// its first act on each listed entry is a head read, so without the
// exemption `radosgw-admin bucket rm --purge-objects --bypass-gc` stops at
// such an entry with ErrNoSuchKey, having purged the entries before it in
// the page, instead of freeing the head and the tails an entry another
// gateway left at that instance. No path removes a bucket whose entry stays
// listed, before or after this change, so the data pass is what the
// exemption buys (docs/differences.md, "A version id holding an underscore
// names no version").
//
// The head it names answers for another key and instance too, and both are
// in the bucket being purged while bucket markers hold no "_" and no ":":
// prependMarker joins the marker and the oid with an unescaped "_"
// (internal/meta/rawobj.go), which nothing checks, so a marker holding
// either byte aliases across buckets for any key, aliased instance or not.
func (s *Store) purgeRef(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (objRef, error) {
	return s.rawRef(ctx, rec.Info.PlacementRule, meta.Obj{Bucket: rec.Info.Bucket, Key: key})
}
