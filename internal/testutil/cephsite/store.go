package cephsite

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Store is a site's store, with what a spec has it hold before it acts. What
// the methods that begin with Add store, the driver stores, so it is what a
// gateway leaves. A state that no gateway of ours leaves is written on the
// Site, at the place that Head and the like name.
type Store struct {
	*driver.Store
	Site *Site

	// dead reports whether a Gateway's connection is closed, nil for a store
	// on the shared one.
	dead func() bool

	mu     sync.Mutex
	logged []op.UsageEntry
}

// New stores the site cfg describes and opens a store on it. The spec's end
// closes the store and removes the site.
func New(ctx context.Context, cfg Config) *Store {
	GinkgoHelper()
	site := Stage(ctx, cfg)
	store, err := site.Open(ctx, nil, driver.Options{})
	Expect(err).NotTo(HaveOccurred(), "opening the site %s", site.names.site)
	return store
}

// Env is the driver's, with the Store itself for its usage log.
func (s *Store) Env() *op.Env {
	env := s.Store.Env()
	env.Usage = s
	return env
}

// Args are the site's.
func (s *Store) Args() []string { return s.Site.Args() }

// AddUser stores a user, in place of any with its id, and returns it as the
// store reads it back. Its access keys may leave out the id they are stored
// under.
func (s *Store) AddUser(info meta.UserInfo) *op.UserRecord {
	GinkgoHelper()
	ctx := s.Site.base
	info.AccessKeys = maps.Clone(info.AccessKeys)
	for id, k := range info.AccessKeys {
		k.ID = cmp.Or(k.ID, id)
		info.AccessKeys[id] = k
	}
	rec := &op.UserRecord{Info: info}
	switch old, err := s.GetUser(ctx, info.UserID); err {
	case nil:
		rec.Version = old.Version
	default:
		Expect(errors.Is(err, op.ErrNoSuchUser)).To(BeTrue(), "looking for the user: %v", err)
	}
	Expect(s.PutUser(ctx, rec, op.PutUserOptions{})).To(Succeed())
	rec, err := s.GetUser(ctx, info.UserID)
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// AddAccount stores an account and returns it as the store reads it back.
func (s *Store) AddAccount(info meta.AccountInfo) *op.AccountRecord {
	GinkgoHelper()
	ctx := s.Site.base
	Expect(s.PutAccount(ctx, &op.AccountRecord{Info: info}, nil, op.PutAccountOptions{})).To(Succeed())
	rec, err := s.GetAccount(ctx, info.ID)
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// AddBucket creates a bucket of owner's in the zonegroup's default placement
// and, unless change is nil, stores what change makes of its record: its
// flags, its quota, its attributes. It stores an owner that there is none of,
// since a gateway refuses to write to a bucket whose owner it cannot read.
func (s *Store) AddBucket(name string, owner meta.Owner, change func(rec *op.BucketRecord)) *op.BucketRecord {
	GinkgoHelper()
	s.AddOwner(owner)
	zg := s.ZoneGroup()
	rec, err := s.CreateBucket(s.Site.base, op.CreateBucketParams{
		Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Exclusive: true,
	})
	Expect(err).NotTo(HaveOccurred())
	if change == nil {
		return rec
	}
	if rec.Attrs == nil {
		rec.Attrs = map[string][]byte{}
	}
	change(rec)
	Expect(s.PutBucketInfo(s.Site.base, rec)).To(Succeed())
	return rec
}

// AddOwner puts the user or the account owner is, unless it is there: a bucket
// is made for no other.
func (s *Store) AddOwner(owner meta.Owner) {
	GinkgoHelper()
	if owner.User == nil {
		_, err := s.GetAccount(s.Site.base, owner.Account)
		if errors.Is(err, op.ErrNoSuchEntity) {
			info := meta.NewAccountInfo()
			info.ID, info.Name = owner.Account, owner.Account
			s.AddAccount(info)
			return
		}
		Expect(err).NotTo(HaveOccurred())
		return
	}
	_, err := s.GetUser(s.Site.base, *owner.User)
	if errors.Is(err, op.ErrNoSuchUser) {
		info := meta.NewUserInfo()
		info.UserID, info.DisplayName = *owner.User, owner.User.ID
		s.AddUser(info)
		return
	}
	Expect(err).NotTo(HaveOccurred())
}

// AddObject puts an object of data, or the version that key.Instance names,
// with p, whose size is data's, and returns it as the store reads it back, its
// index entry complete.
func (s *Store) AddObject(rec *op.BucketRecord, key meta.ObjKey, data string, p op.PutParams) *op.ObjectState {
	GinkgoHelper()
	p.Size = int64(len(data))
	_, err := s.PutObject(s.Site.base, rec, key, strings.NewReader(data), p)
	Expect(err).NotTo(HaveOccurred())
	s.Settle(rec, key)
	st, err := s.StatObject(s.Site.base, rec, key)
	Expect(err).NotTo(HaveOccurred())
	return st
}

// AddUpload starts an upload of key and puts parts, numbered from 1.
func (s *Store) AddUpload(rec *op.BucketRecord, key meta.ObjKey, p op.UploadParams, parts ...string) *op.Upload {
	GinkgoHelper()
	up, err := s.CreateUpload(s.Site.base, rec, key, p)
	Expect(err).NotTo(HaveOccurred())
	for i, data := range parts {
		_, err := s.PutPart(s.Site.base, up, i+1, strings.NewReader(data), op.PutParams{Size: int64(len(data))})
		Expect(err).NotTo(HaveOccurred())
	}
	s.Settle(rec, uploadKey(up))
	return up
}

// settleLimit is how long the gateways' last completions may take.
const settleLimit = 10 * time.Second

// Settle waits until the index entries of keys, or with none given every entry
// of the bucket's, have no operation under way. A gateway completes a write's
// entry after it has answered the write, so a spec that reads the index past
// the gateway settles it first. One that died never completes its own: its own
// Settle returns once it is dead, and another store's names the keys that
// others wrote.
func (s *Store) Settle(rec *op.BucketRecord, keys ...meta.ObjKey) {
	GinkgoHelper()
	names := map[string]bool{}
	for _, k := range keys {
		names[k.IndexKeyName()] = true
	}
	pool, ns := s.indexPool(rec)
	Eventually(func() (pending []string) {
		if s.dead != nil && s.dead() {
			return nil
		}
		for _, oid := range shards(rec) {
			entries := s.Site.PendingEntries(pool, ns, oid)
			for i := range entries {
				if name := entries[i].Key.Name; len(names) == 0 || names[name] {
					pending = append(pending, name)
				}
			}
		}
		return pending
	}).WithTimeout(settleLimit).WithPolling(5*time.Millisecond).Should(BeEmpty(), "the index entries with an operation under way")
}

// AddUsage stores a record of the usage log, as a gateway's flush does.
func (s *Store) AddUsage(rec op.UsageRecord) {
	GinkgoHelper()
	data := func(d op.UsageData) rgwcls.UsageData { return rgwcls.UsageData(d) }
	en := rgwcls.UsageLogEntry{
		Owner: rec.Owner, Payer: rec.Payer, Bucket: rec.Bucket, Epoch: rec.Epoch, TotalUsage: data(rec.Total),
		UsageMap: map[string]rgwcls.UsageData{}, S3SelectUsage: rgwcls.S3SelectUsage(rec.S3Select),
	}
	for name, d := range rec.Categories {
		en.UsageMap[name] = data(d)
	}
	pool, ns, oid := s.UsageShard(cmp.Or(rec.User, rec.Payer, rec.Owner))
	s.Site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
		rgwcls.UsageLogAdd(w, rgwcls.UsageLogInfo{Entries: []rgwcls.UsageLogEntry{en}}, r)
	})
}

// Log is the driver's, and notes for Usage what it was given.
func (s *Store) Log(ctx context.Context, e op.UsageEntry) {
	s.mu.Lock()
	s.logged = append(s.logged, e)
	s.mu.Unlock()
	s.Store.Log(ctx, e)
}

// Usage returns the entries given to Log, in order: what the requests logged,
// not what Ceph holds. The driver adds them up by the hour and stores the
// sums, with rgw_enable_usage_log set, and the Site's UsageEntries reads those.
func (s *Store) Usage() []op.UsageEntry {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.logged)
}

// AddRealm stores a realm, beside the Config's if that has one.
func (s *Store) AddRealm(r meta.Realm) {
	GinkgoHelper()
	s.Site.put([]object{{meta.RealmOID(r.ID), r}, {meta.RealmNameOID(r.Name), meta.NameToID{ObjID: r.ID}}})
}

// AddPeriod stores a period, as its latest epoch.
func (s *Store) AddPeriod(p meta.Period) {
	GinkgoHelper()
	s.Site.put([]object{{meta.PeriodLatestEpochOID(p.ID), meta.PeriodLatestEpochInfo{Epoch: p.Epoch}}, {meta.PeriodOID(p.ID, p.Epoch), p}})
}

// SetDefaultRealm names the default realm.
func (s *Store) SetDefaultRealm(id string) {
	GinkgoHelper()
	s.Site.put([]object{{meta.DefaultRealmOID(), meta.DefaultSystemMetaObjInfo{DefaultID: id}}})
}

// The methods below say where the store keeps a thing: a pool, a namespace and
// an object, as the Site's methods take them.

// User is where a user's record is.
func (s *Store) User(id meta.UserID) (pool, ns, oid string) {
	p := s.ZoneParams().UserUIDPool
	return p.Name, p.NS, id.String()
}

// AccessKey is where the record is that leads from an access key to its user.
func (s *Store) AccessKey(id string) (pool, ns, oid string) {
	p := s.ZoneParams().UserKeysPool
	return p.Name, p.NS, id
}

// OwnerBuckets is where the list of a user's or an account's buckets is.
func (s *Store) OwnerBuckets(owner meta.Owner) (pool, ns, oid string) {
	if owner.User == nil {
		p := s.ZoneParams().AccountPool
		return p.Name, p.NS, "buckets." + owner.Account
	}
	pool, ns, oid = s.User(*owner.User)
	return pool, ns, oid + ".buckets"
}

// Account is where an account's record is.
func (s *Store) Account(id string) (pool, ns, oid string) {
	p := s.ZoneParams().AccountPool
	return p.Name, p.NS, "account." + id
}

// AccountUsers is where the list of an account's users is, by display name.
func (s *Store) AccountUsers(id string) (pool, ns, oid string) {
	p := s.ZoneParams().AccountPool
	return p.Name, p.NS, "users." + id
}

// EntryPoint is where the record that a bucket's name leads to is.
func (s *Store) EntryPoint(b meta.BucketID) (pool, ns, oid string) {
	p := s.ZoneParams().DomainRoot
	return p.Name, p.NS, b.EntryPointOID()
}

// Instance is where a bucket's instance record is.
func (s *Store) Instance(b meta.BucketID) (pool, ns, oid string) {
	p := s.ZoneParams().DomainRoot
	return p.Name, p.NS, b.InstanceOID()
}

// Head is where the head of an object is, or of the version that key.Instance
// names. For a key with versions, that of the key without an instance is its
// OLH.
func (s *Store) Head(rec *op.BucketRecord, key meta.ObjKey) (pool, ns, oid string) {
	GinkgoHelper()
	classes := s.placement(rec).StorageClasses
	data := cmp.Or(classes[rec.Info.PlacementRule.StorageClass].DataPool, classes[meta.StorageClassStandard].DataPool)
	Expect(data).NotTo(BeNil(), "the data pool of %s", rec.Info.Bucket.Name)
	return data.Name, data.NS, rec.Info.Bucket.Marker + "_" + key.OID()
}

// Shard is where the index shard is that holds the entries of the key name.
func (s *Store) Shard(rec *op.BucketRecord, name string) (pool, ns, oid string) {
	GinkgoHelper()
	pool, ns = s.indexPool(rec)
	current := rec.Info.Layout.Current
	sh, _ := meta.IndexShard(name, current.Layout.Normal.NumShards)
	return pool, ns, rec.Info.IndexShardOID(current, sh)
}

// UploadMeta is where the record of an upload and of its parts is.
func (s *Store) UploadMeta(up *op.Upload) (pool, ns, oid string) {
	GinkgoHelper()
	p := s.placement(up.Bucket).DataExtraPool
	Expect(p.Name).NotTo(BeEmpty(), "the pool for uploads' records")
	return p.Name, p.NS, up.Bucket.Info.Bucket.Marker + "_" + uploadKey(up).OID()
}

// uploadKey is the key of an upload's record.
func uploadKey(up *op.Upload) meta.ObjKey {
	return meta.ObjKey{NS: "multipart", Name: up.Key.Name + "." + up.ID + ".meta"}
}

// usageShards is the default of rgw_usage_max_shards; that of
// rgw_usage_max_user_shards is 1.
const usageShards = 32

// UsageShard is where the usage log of a user is
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L1628-L1641 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L1718-L1731 at v20.2.4).
func (s *Store) UsageShard(user string) (pool, ns, oid string) {
	p := s.ZoneParams().UsageLogPool
	return p.Name, p.NS, "usage." + strconv.FormatUint(uint64(meta.StrHashLinux(user)%usageShards), 10)
}

func (s *Store) indexPool(rec *op.BucketRecord) (pool, ns string) {
	GinkgoHelper()
	p := s.placement(rec).IndexPool
	return p.Name, p.NS
}

func (s *Store) placement(rec *op.BucketRecord) meta.ZonePlacementInfo {
	GinkgoHelper()
	name := cmp.Or(rec.Info.PlacementRule.Name, s.ZoneGroup().DefaultPlacement.Name)
	info, ok := s.ZoneParams().PlacementPools[name]
	Expect(ok).To(BeTrue(), "the zone has no placement %q", name)
	return info
}

// shards names the shards of the bucket's index, none for a bucket without
// one, for which Tentacle makes none.
func shards(rec *op.BucketRecord) []string {
	current := rec.Info.Layout.Current
	if current.Layout.Type == meta.IndexIndexless {
		return nil
	}
	oids := make([]string, max(current.Layout.Normal.NumShards, 1))
	for i := range oids {
		oids[i] = rec.Info.IndexShardOID(current, uint32(i)) //nolint:gosec // a shard count is a uint32
	}
	return oids
}
