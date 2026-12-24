package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/otp"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// encoder is a meta type radosgw stores in RADOS.
type encoder interface {
	Encode(e *denc.Encoder, r denc.Release)
}

// encode renders a meta type as radosgw stores it at the Squid release.
func encode(v encoder) []byte {
	e := denc.NewEncoder()
	v.Encode(e, denc.Squid)
	return e.Bytes()
}

// rookZone is the ids seedRookZone chose.
type rookZone struct{ realmID, zgID, zoneID, periodID string }

// seedRookZone seeds the root pool with a single-zone realm in Rook's zoned
// shape and returns the ids it chose: realm, zonegroup and zone share the
// store's name, the zone's pools are namespaces of shared pools, and with
// withPeriod the realm's period is committed. In memory it registers the
// rgw_gc and lock classes, which every Open's gc shard initialization and the
// gc worker's passes call.
func seedRookZone(c cluster, store string, withPeriod bool) rookZone {
	if m, ok := inMemory(c); ok {
		m.RegisterClass("rgw_gc", fakerados.GCQueueClass(), fakerados.GCQueueWriteMethods...)
		m.RegisterClass("lock", fakerados.LockClass(), fakerados.LockWriteMethods...)
	}
	ids := rookZone{realmID: "realm-" + store, zgID: "zg-" + store, zoneID: "zone-" + store, periodID: "period-" + store}
	zone := meta.NewZone()
	zone.ID, zone.Name = ids.zoneID, store
	zg := meta.ZoneGroup{
		ID: ids.zgID, Name: store, APIName: store, IsMaster: true, MasterZone: ids.zoneID,
		Zones: map[string]meta.Zone{ids.zoneID: zone}, RealmID: ids.realmID,
		DefaultPlacement: meta.PlacementRule{Name: "default-placement"},
		PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
			"default-placement": {Name: "default-placement", StorageClasses: []string{meta.StorageClassStandard}},
		},
	}
	params := meta.ZoneParams{
		ID: ids.zoneID, Name: store, RealmID: ids.realmID,
		DomainRoot:    meta.ParsePool(store + ".rgw.meta:root"),
		ControlPool:   meta.ParsePool(store + ".rgw.control"),
		UserUIDPool:   meta.ParsePool(store + ".rgw.meta:users.uid"),
		UserKeysPool:  meta.ParsePool(store + ".rgw.meta:users.keys"),
		UserEmailPool: meta.ParsePool(store + ".rgw.meta:users.email"),
		UserSwiftPool: meta.ParsePool(store + ".rgw.meta:users.swift"),
		AccountPool:   meta.ParsePool(store + ".rgw.meta:accounts"),
		OIDCPool:      meta.ParsePool(store + ".rgw.meta:oidc"),
		OTPPool:       meta.ParsePool(store + ".rgw.meta:otp"),
		GCPool:        meta.ParsePool(store + ".rgw.log:gc"),
		LCPool:        meta.ParsePool(store + ".rgw.log:lc"),
		LogPool:       meta.ParsePool(store + ".rgw.log"),
		UsageLogPool:  meta.ParsePool(store + ".rgw.log:usage"),
		PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": {
			IndexPool:     meta.ParsePool(store + ".rgw.buckets.index"),
			DataExtraPool: meta.ParsePool(store + ".rgw.buckets.non-ec"),
			StorageClasses: meta.ZoneStorageClasses{
				meta.StorageClassStandard: {DataPool: new(meta.ParsePool(store + ".rgw.buckets.data"))},
			},
		}},
	}
	realm := meta.Realm{ID: ids.realmID, Name: store, Epoch: 1}
	if withPeriod {
		realm.CurrentPeriod = ids.periodID
	}
	root := meta.RootPool
	c.Put(root, "", meta.RealmNameOID(store), encode(meta.NameToID{ObjID: ids.realmID}))
	c.Put(root, "", meta.RealmOID(ids.realmID), encode(realm))
	c.Put(root, "", meta.DefaultRealmOID(), encode(meta.DefaultSystemMetaObjInfo{DefaultID: ids.realmID}))
	c.Put(root, "", meta.ZoneNameOID(store), encode(meta.NameToID{ObjID: ids.zoneID}))
	if _, ok := inMemory(c); ok {
		c.Put(root, "", meta.ZoneInfoOID(ids.zoneID), encode(params))
	} else {
		realOne(c).PutZone(params)
	}
	c.Put(root, "", meta.DefaultZoneOID(ids.realmID), encode(meta.DefaultSystemMetaObjInfo{DefaultID: ids.zoneID}))
	c.Put(root, "", meta.ZoneGroupNameOID(store), encode(meta.NameToID{ObjID: ids.zgID}))
	c.Put(root, "", meta.ZoneGroupInfoOID(ids.zgID), encode(zg))
	c.Put(root, "", meta.DefaultZoneGroupOID(ids.realmID), encode(meta.DefaultSystemMetaObjInfo{DefaultID: ids.zgID}))
	if withPeriod {
		period := meta.NewPeriod()
		period.ID, period.Epoch, period.RealmID = ids.periodID, 1, ids.realmID
		period.MasterZoneGroup, period.MasterZone = ids.zgID, ids.zoneID
		period.PeriodMap = meta.PeriodMap{ID: ids.periodID, ZoneGroups: map[string]meta.ZoneGroup{ids.zgID: zg}, MasterZoneGroup: ids.zgID}
		period.PeriodConfig.BucketQuota = meta.Quota{MaxSize: -1, MaxObjects: 7, Enabled: true}
		c.Put(root, "", meta.PeriodLatestEpochOID(ids.periodID), encode(meta.PeriodLatestEpochInfo{Epoch: 1}))
		c.Put(root, "", meta.PeriodOID(ids.periodID, 1), encode(period))
	}
	return ids
}

// rookMetaPool is the pool whose namespaces hold the metadata of the zone
// seedRookZone seeds for the store "ceph-objectstore".
const rookMetaPool = "ceph-objectstore.rgw.meta"

// rookOTPNS is the namespace of rookMetaPool that holds the zone's
// otp_pool, the users' MFA devices.
const rookOTPNS = "otp"

// registerOTPClass registers the otp class an MFA check calls, reading the
// OSD's clock from now.
func registerOTPClass(c *fakerados.Cluster, now func() time.Time) {
	c.RegisterClassMethods(otp.Class, fakerados.OTPClassAt(now), fakerados.OTPMethods, fakerados.OTPWriteMethods)
}

// seedUser stores info in that zone as radosgw's PutOperation does: the
// users.uid object holding the RGWUID and the RGWUserInfo, with attrs and
// version v as its xattrs, and an index object holding the RGWUID for each
// active access key and for the lower-cased email.
func seedUser(c cluster, info meta.UserInfo, attrs map[string][]byte, v meta.ObjVersion) {
	uid := meta.UID(info.UserID.String())
	storeOn(c, rookMetaPool, "users.uid", string(uid), encode(meta.UserObject{UID: uid, Info: info}), withVersion(attrs, v))
	for id, k := range info.AccessKeys {
		if k.Active {
			c.Put(rookMetaPool, "users.keys", id, encode(uid))
		}
	}
	if info.Email != "" {
		c.Put(rookMetaPool, "users.email", lowerASCII(info.Email), encode(uid))
	}
}

// lowerASCII is boost::to_lower in the C locale radosgw runs in, which
// lower-cases ASCII letters alone.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// conf is Options over every option the driver's specs need, with kv on top:
// radosgw's defaults, but for rgw_dynamic_resharding and rgw_run_sync_thread,
// false as the parity clusters set them (hack/rooket/lib.sh, parity_options).
// rgw-go runs neither worker, and Open logs each one enabled, once for every
// store a spec opens.
func conf(kv map[string]string) *cephconf.Options { return cephconf.NewOptions(confValues(kv)) }

// confValues are conf's options by name.
func confValues(kv map[string]string) cephconf.MapGetter {
	m := cephconf.MapGetter{
		"rgw_realm": "", "rgw_realm_id": "", "rgw_zonegroup": "", "rgw_zonegroup_id": "", "rgw_zone": "", "rgw_zone_id": "",
		"rgw_region": "", "rgw_region_root_pool": ".rgw.root",
		"rgw_realm_root_pool": ".rgw.root", "rgw_zonegroup_root_pool": ".rgw.root", "rgw_zone_root_pool": ".rgw.root", "rgw_period_root_pool": ".rgw.root",
		"rgw_num_control_oids": "8", "rgw_max_notify_retries": "10", "rgw_cache_enabled": "true", "rgw_cache_lru_size": "25000", "rgw_cache_expiry_interval": "900",
		"rgw_usage_max_shards": "32", "rgw_usage_max_user_shards": "1", "rgw_lc_max_objs": "32", "rgw_enable_usage_log": "false",
		"rgw_enable_lc_threads": "true", "rgw_lc_max_worker": "3", "rgw_lc_max_wp_worker": "3", "rgw_lc_lock_max_time": "90",
		"rgw_lc_thread_delay": "0", "rgw_lc_debug_interval": "-1", "rgw_lifecycle_work_time": "00:00-06:00",
		"rgwlc_auto_session_clear": "true", "rgwlc_skip_bucket_step": "false",
		"rgw_usage_log_flush_threshold": "1024", "rgw_usage_log_tick_interval": "30", "rgw_bucket_quota_ttl": "600", "rgw_bucket_quota_cache_size": "10000",
		"rgw_user_quota_bucket_sync_interval": "180", "rgw_user_quota_sync_interval": "86400", "rgw_user_quota_sync_idle_users": "false", "rgw_user_quota_sync_wait_time": "86400",
		"rgw_enable_quota_threads": "true", "rgw_bucket_default_quota_max_objects": "-1", "rgw_bucket_default_quota_max_size": "-1",
		"rgw_user_default_quota_max_objects": "-1", "rgw_user_default_quota_max_size": "-1", "rgw_account_default_quota_max_objects": "-1", "rgw_account_default_quota_max_size": "-1",
		"rgw_list_bucket_min_readahead": "1000", "rgw_max_listing_results": "1000", "rgw_override_bucket_index_max_shards": "0", "rgw_bucket_index_max_aio": "128",
		"rgw_dynamic_resharding": "false", "rgw_list_buckets_max_chunk": "1000", "rgw_relaxed_s3_bucket_names": "false", "rgw_max_put_param_size": "1048576",
		"rgw_acl_grants_max_num": "100", "rgw_run_sync_thread": "false", "rgw_max_chunk_size": "4194304",
		"rgw_get_obj_max_req_size": "4194304", "rgw_get_obj_window_size": "16777216",
		"rgw_put_obj_min_window_size": "16777216", "rgw_obj_stripe_size": "4194304", "rgw_max_put_size": "5368709120",
		"rgw_gc_max_objs": "32", "rgw_gc_obj_min_wait": "7200", "rgw_gc_processor_max_time": "3600", "rgw_gc_processor_period": "3600",
		"rgw_gc_max_concurrent_io": "10", "rgw_gc_max_trim_chunk": "16", "rgw_gc_max_queue_size": "134213632", "rgw_gc_max_deferred": "50",
		"rgw_enable_gc_threads": "true", "rgw_multi_obj_del_max_aio": "16", "rgw_max_copy_obj_concurrent_io": "10",
		"rgw_mp_lock_max_time": "600", "rgw_multipart_min_part_size": "5242880", "rgw_multipart_part_upload_limit": "10000",
		"compressor_zlib_level": "5", "compressor_zlib_winsize": "-15", "compressor_zstd_level": "1",
	}
	maps.Copy(m, kv)
	return m
}

// rookRoot is the namespace of rookMetaPool that holds the zone's
// domain_root, where a bucket's entry point and instance live.
const rookRoot = "root"

// rookLCPool and rookLCNS hold the lifecycle shards of the zone
// seedRookZone seeds, its lc_pool.
const rookLCPool, rookLCNS = "ceph-objectstore.rgw.log", "lc"

// lcShardOf is the shard of conf's 32 that files the lifecycle entry key.
func lcShardOf(key string) string {
	return "lc." + strconv.FormatUint(uint64(meta.StrHashLinux(key)%7877%32), 10)
}

// lcEntries is every entry the zone's lifecycle shards hold, by key.
func lcEntries(c cluster) map[string]rgwcls.LCEntry {
	GinkgoHelper()
	out := map[string]rgwcls.LCEntry{}
	for oid, obj := range allStoredOn(c, rookLCPool, rookLCNS) {
		for k, b := range obj.Omap {
			d := denc.NewDecoder(b)
			out[k] = rgwcls.DecodeLCEntry(d)
			Expect(d.Err()).NotTo(HaveOccurred(), "%s holds %q", oid, k)
		}
	}
	return out
}

// seedVersioned stores data under oid in the domain root with attrs and
// version v in its cls_version xattr.
func seedVersioned(c cluster, oid string, data []byte, attrs map[string][]byte, v meta.ObjVersion) {
	storeOn(c, rookMetaPool, rookRoot, oid, data, withVersion(attrs, v))
}

// withVersion is attrs and the cls_version xattr that says v.
func withVersion(attrs map[string][]byte, v meta.ObjVersion) map[string][]byte {
	all := map[string][]byte{}
	maps.Copy(all, attrs)
	all[version.XattrName] = encode(v)
	return all
}

// storedVersion decodes the cls_version xattr of the domain-root object oid.
func storedVersion(c cluster, oid string) meta.ObjVersion {
	GinkgoHelper()
	obj := storedOn(c, rookMetaPool, rookRoot, oid)
	Expect(obj).NotTo(BeNil(), oid)
	d := denc.NewDecoder(obj.Xattrs[version.XattrName])
	v := version.DecodeObjVersion(d)
	Expect(d.Err()).NotTo(HaveOccurred(), oid)
	return meta.ObjVersion(v)
}

// seedShardHeader stores hdr as the omap header of the bucket index shard oid
// in the namespace-less indexPool, creating the shard when it does not exist
// and keeping its entries when it does. In memory it is encoded at the Squid
// release; on a real cluster the class writes it (cephstate.PutHeader).
func seedShardHeader(c cluster, indexPool, oid string, hdr rgwcls.DirHeader) {
	GinkgoHelper()
	m, ok := inMemory(c)
	if !ok {
		c := realOne(c)
		put := c.PutHeader
		if c.stored(indexPool, "", oid) == nil {
			put = c.PutShard
		}
		put(indexPool, "", oid, hdr)
		return
	}
	if m.Object(indexPool, "", oid) == nil {
		m.Put(indexPool, "", oid, nil)
	}
	m.Object(indexPool, "", oid).OmapHdr = encode(hdr)
}

// indexMtime is the mtime entry gives every index entry.
var indexMtime = time.Date(2026, 9, 27, 1, 2, 3, 456_000_000, time.UTC)

// entry is a bucket index entry for the plain object name, existing, with
// size bytes in the Main category, owned by alice.
func entry(name string, size uint64) rgwcls.DirEntry {
	e := rgwcls.NewDirEntry()
	e.Key = rgwcls.ObjKey{Name: meta.ObjKey{Name: name}.IndexKeyName()}
	e.Exists = true
	e.Meta = rgwcls.DirEntryMeta{
		Category: rgwcls.CategoryMain, Size: size, AccountedSize: size, Mtime: indexMtime, ETag: "e-" + name,
		Owner: "alice", OwnerDisplayName: "Alice", StorageClass: meta.StorageClassStandard,
	}
	return e
}

// shardOf is the shard of rec's current index generation that holds the
// object name, meta.IndexShard over its shard count.
func shardOf(rec *op.BucketRecord, name string) uint32 {
	sh, _ := meta.IndexShard(name, rec.Info.Layout.Current.Layout.Normal.NumShards)
	return sh
}

// seedIndexEntry stores ent, encoded at the Squid release, in the bucket
// index shard oid of the namespace-less indexPool under its key's name, the
// omap key of an entry without an instance, creating the shard with an empty
// header when it does not exist.
func seedIndexEntry(c cluster, indexPool, oid string, ent rgwcls.DirEntry) {
	GinkgoHelper()
	if storedOn(c, indexPool, "", oid) == nil {
		seedShardHeader(c, indexPool, oid, rgwcls.DirHeader{Stats: map[uint8]rgwcls.CategoryStats{}})
	}
	if m, ok := inMemory(c); ok {
		m.Object(indexPool, "", oid).Omap[ent.Key.Name] = encode(ent)
		return
	}
	realOne(c).putEntry(indexPool, "", oid, ent.Key.Name, ent)
}

// heldAs is a purge's op.BucketHold that always answers rec.
func heldAs(rec *op.BucketRecord) op.BucketHold {
	return func(context.Context) (*op.BucketRecord, error) { return rec, nil }
}

// deletePurged is the end of a purge of rec, claimed as the purge claims it
// first, and given an entry point when nothing names it.
func deletePurged(ctx context.Context, s *driver.Store, rec *op.BucketRecord) error {
	cur, err := s.GetBucketUncached(ctx, rec.Info.Bucket.Tenant, rec.Info.Bucket.Name)
	if errors.Is(err, op.ErrNoSuchBucket) {
		ep := meta.BucketEntryPoint{Bucket: rec.Info.Bucket, Owner: rec.Info.Owner, Linked: true}
		if _, err = driver.WriteEntryPoint(s, ctx, ep, true, meta.ObjVersion{}, meta.ObjVersion{Ver: 1, Tag: "ep"}); err != nil {
			return err
		}
		cur, err = s.GetBucketUncached(ctx, rec.Info.Bucket.Tenant, rec.Info.Bucket.Name)
	}
	if err != nil {
		return err
	}
	if cur, err = s.ClaimRemoval(ctx, cur); err != nil {
		return err
	}
	if err = s.DeleteBucketPurged(ctx, heldAs(cur), nil); err != nil {
		s.ReleaseRemoval(ctx, cur)
	}
	return err
}

// purgeBucket is DELETE /admin/bucket of rec's bucket with purge-objects,
// given first the entry point and the zonegroup it was seeded without.
func purgeBucket(ctx context.Context, c cluster, s *driver.Store, rec *op.BucketRecord) error {
	b := rec.Info.Bucket
	if storedOn(c, rookMetaPool, rookRoot, b.EntryPointOID()) == nil {
		ep := meta.BucketEntryPoint{Bucket: b, Owner: rec.Info.Owner, CreationTime: rec.Info.CreationTime, Linked: true}
		seedVersioned(c, b.EntryPointOID(), encode(ep), nil, meta.ObjVersion{Ver: 1, Tag: "ep"})
	}
	cur, err := s.GetBucketUncached(ctx, b.Tenant, b.Name)
	if err != nil {
		return err
	}
	if cur.Info.Zonegroup == "" {
		cur.Info.Zonegroup = s.Env().Zone.ZoneGroup().ID
		if err := s.PutBucketInfo(ctx, cur); err != nil {
			return err
		}
	}
	admin := meta.NewUserInfo()
	admin.UserID = meta.UserID{ID: "admin"}
	o := op.NewRemoveBucketAdmin()
	o.Tenant, o.Bucket, o.PurgeObjects = b.Tenant, b.Name, true
	return op.Run(ctx, o, &op.Request{Env: s.Env(), Identity: op.Identity{
		User: &admin, Owner: meta.UserOwner(admin.UserID), OpMask: op.OpTypeAll, Caps: meta.Caps{"buckets": meta.CapAll},
	}})
}

// linkAsRadosgw gives the bucket name to owner as radosgw's bucket link does,
// which reads no removal's claim: the instance under its version, keeping
// every attr but the ACL, then the lists and the entry point.
func linkAsRadosgw(ctx context.Context, s *driver.Store, name string, owner meta.Owner) {
	GinkgoHelper()
	cur, err := s.GetBucketUncached(ctx, "", name)
	Expect(err).NotTo(HaveOccurred())
	from := cur.Info.Owner
	cur.Attrs = maps.Clone(cur.Attrs)
	maps.Copy(cur.Attrs, attrsWithACL(owner))
	cur.Info.Owner = owner
	Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())
	Expect(s.UnlinkBucketOwner(ctx, cur, from)).To(Succeed())
	Expect(s.LinkBucketForTest(ctx, owner, cur.Info.Bucket)).To(Succeed())
	epAsRadosgw(ctx, s, cur, owner)
}

// epAsRadosgw points cur's entry point at owner as radosgw writes it, under
// the version it reads just before.
func epAsRadosgw(ctx context.Context, s *driver.Store, cur *op.BucketRecord, owner meta.Owner) {
	GinkgoHelper()
	now, err := s.GetBucketUncached(ctx, "", cur.Info.Bucket.Name)
	Expect(err).NotTo(HaveOccurred())
	ep := meta.NewBucketEntryPoint()
	ep.Bucket, ep.Owner, ep.CreationTime, ep.Linked = cur.Info.Bucket, owner, cur.Info.CreationTime, true
	_, err = driver.WriteEntryPoint(s, ctx, ep, false, now.EPVersion, meta.ObjVersion{})
	Expect(err).NotTo(HaveOccurred())
}

// logTime is the time slog's JSON handler begins each line with.
var logTime = regexp.MustCompile(`(?m)^\{"time":"[^"]*",`)

// loggedValues is logs less the time of each line, whose digits can hold any
// short number by chance. A spec that searches a log for one searches this.
func loggedValues(logs fmt.Stringer) string {
	return logTime.ReplaceAllString(logs.String(), "{")
}

var _ = Describe("loggedValues", func() {
	It("leaves out the time a line begins with, whose digits can hold a value, and nothing else", func() {
		logs := bytes.NewBufferString(`{"time":"2026-12-23T13:55:05.471146273-07:00","level":"INFO","msg":"one"}
{"time":"2026-12-23T13:55:05.471146273-07:00","level":"WARN","msg":"two","time":"4711"}
`)
		Expect(loggedValues(logs)).To(Equal(`{"level":"INFO","msg":"one"}
{"level":"WARN","msg":"two","time":"4711"}
`))
	})
	It("keeps a value CaptureLog's line holds", func(ctx SpecContext) {
		var logs bytes.Buffer
		DeferCleanup(driver.CaptureLog(&logs))
		slog.WarnContext(ctx, "refused", slog.Int("max_objects", 4711))
		Expect(loggedValues(&logs)).To(Equal(`{"level":"WARN","msg":"refused","max_objects":4711}` + "\n"))
	})
})
