package op_test

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/url"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// fixtureStore is the store of a writeFixture: a site's on a real cluster
// (newWriteSite), or the one in memory for the specs that have not moved.
type fixtureStore interface {
	op.ZoneInfo
	op.UserStore
	op.BucketStore
	op.ObjectStore
	op.MultipartStore
	op.StatsStore
	op.UsageLogger
	AddUser(info meta.UserInfo) *op.UserRecord
	// Usage is what the code under test has logged.
	Usage() []op.UsageEntry
}

// settler is a store that completes a write's index entry after its answer.
type settler interface {
	Settle(rec *op.BucketRecord, keys ...meta.ObjKey)
}

// place is where an object is stored, as a Site's methods name it.
type place struct{ pool, ns, oid string }

// race is what loseRaces has armed on an object, of what the fixture's own
// gateway sends there.
type race struct {
	at    place
	tries []*cephtap.Arm
}

// writeFixture is the store the object write specs run on: alice's bucket
// "plain", whose ACL names her "Alice", holding "small", 1024 bytes under the
// same ACL, and bob, who owns nothing. A storeless spec's has the users alone.
type writeFixture struct {
	store    fixtureStore
	env      *op.Env
	conf     cephconf.MapGetter
	alice    op.Identity
	bob      op.Identity
	rec      *op.BucketRecord
	aliceACL []byte
	raced    *race // what loseRaces armed last
}

// newWriteFixture is a writeFixture on a store in memory.
func newWriteFixture(ctx context.Context, release denc.Release) *writeFixture {
	GinkgoHelper()
	f := newWriteUsers()
	if !storeless.Current() {
		f.fill(ctx, memstore.New(memstore.Config{Release: release, Now: smallMtime}))
	}
	return f
}

// newMPFixture is newWriteFixture with the store as the multipart store and
// radosgw's part limit configured.
func newMPFixture(ctx context.Context, release denc.Release) *writeFixture {
	GinkgoHelper()
	f := newWriteFixture(ctx, release)
	if !storeless.Current() {
		f.env.Multipart = f.store
	}
	f.conf["rgw_multipart_part_upload_limit"] = "10000"
	return f
}

// newWriteUsers is a writeFixture without a store.
func newWriteUsers() *writeFixture {
	f := &writeFixture{conf: cephconf.MapGetter{
		"rgw_max_put_size": "5368709120", "rgw_max_put_param_size": "1048576",
		"rgw_delete_multi_obj_max_num": "1000", "rgw_multi_obj_del_max_aio": "16",
	}}
	f.env = &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}, Conf: cephconf.NewOptions(f.conf)}
	alice := meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}
	f.alice = op.Identity{User: &alice, Owner: meta.UserOwner(alice.UserID), OpMask: op.OpTypeAll}
	bob := meta.UserInfo{UserID: meta.UserID{ID: "bob"}, DisplayName: "Bob", OpMask: op.OpTypeAll}
	f.bob = op.Identity{User: &bob, Owner: meta.UserOwner(bob.UserID), OpMask: op.OpTypeAll}
	f.aliceACL = encodedPolicy(acl.DefaultPolicy(f.alice.Owner, "Alice"))
	return f
}

// newFakeFixture is a writeFixture for a spec that stands on generated fakes.
// They hold alice, bob and plain, and no object. The zonegroup has no id, so
// that plain is of a fake zone's whose zonegroup nobody set, too.
func newFakeFixture() *writeFixture {
	f := newWriteUsers()
	f.rec = &op.BucketRecord{
		Info: meta.BucketInfo{
			Bucket: meta.BucketID{Name: "plain", Marker: "plain.1", ID: "plain.1"}, Owner: f.alice.Owner,
			PlacementRule: meta.PlacementRule{Name: "default-placement"},
		},
		Attrs: map[string][]byte{meta.AttrACL: f.aliceACL},
	}
	zone, users, buckets := &opfakes.FakeZoneInfo{}, &opfakes.FakeUserStore{}, &opfakes.FakeBucketStore{}
	zone.ReleaseReturns(denc.Squid)
	zone.ZoneGroupReturns(meta.ZoneGroup{Name: "default", IsMaster: true})
	users.GetUserCalls(func(_ context.Context, id meta.UserID) (*op.UserRecord, error) {
		for _, who := range []op.Identity{f.alice, f.bob} {
			if who.User.UserID == id {
				return &op.UserRecord{Info: *who.User}, nil
			}
		}
		return nil, op.ErrNoSuchUser
	})
	buckets.GetBucketCalls(func(_ context.Context, tenant, name string) (*op.BucketRecord, error) {
		if tenant != "" || name != "plain" {
			return nil, op.ErrNoSuchBucket
		}
		return f.rec, nil
	})
	instance := func(_ context.Context, b meta.BucketID) (*op.BucketRecord, error) {
		if b.ID != f.rec.Info.Bucket.ID {
			return nil, op.ErrNoSuchBucket
		}
		return f.rec, nil
	}
	buckets.GetBucketInstanceCalls(instance)
	buckets.GetBucketInstanceUncachedCalls(instance)
	f.conf["rgw_multipart_part_upload_limit"] = "10000"
	f.env.Zone, f.env.Users, f.env.Buckets = zone, users, buckets
	f.env.Objects, f.env.Multipart, f.env.Stats = &opfakes.FakeObjectStore{}, &opfakes.FakeMultipartStore{}, &opfakes.FakeStatsStore{}
	return f
}

// fakeZone is the zone of a fixture that newFakeFixture made.
func (f *writeFixture) fakeZone() *opfakes.FakeZoneInfo {
	GinkgoHelper()
	zone, ok := f.env.Zone.(*opfakes.FakeZoneInfo)
	Expect(ok).To(BeTrue(), "the fixture stands on no fakes")
	return zone
}

// on has the fakes say that they run release.
func (f *writeFixture) on(release denc.Release) *writeFixture {
	GinkgoHelper()
	f.fakeZone().ReleaseReturns(release)
	return f
}

// fill makes store, which is empty, the fixture's.
func (f *writeFixture) fill(ctx context.Context, store fixtureStore) {
	GinkgoHelper()
	store.AddUser(*f.alice.User)
	store.AddUser(*f.bob.User)
	f.store = store
	f.env.Zone, f.env.Users, f.env.Buckets = store, store, store
	f.env.Objects, f.env.Stats, f.env.Usage = store, store, store
	var err error
	f.rec, err = store.CreateBucket(ctx, op.CreateBucketParams{
		Name: "plain", Owner: f.alice.Owner, Zonegroup: store.ZoneGroup().ID, Placement: meta.PlacementRule{Name: "default-placement"},
		Attrs: map[string][]byte{meta.AttrACL: f.aliceACL},
	})
	Expect(err).NotTo(HaveOccurred())
	f.put(ctx, "small", payload(1024))
}

// putObject stores what every put of the fixture's does: key in plain, its
// index entry complete, as a real gateway leaves it a moment after it answers.
func (f *writeFixture) putObject(ctx context.Context, key meta.ObjKey, data []byte, attrs map[string][]byte) {
	GinkgoHelper()
	_, err := f.store.PutObject(ctx, f.rec, key, bytes.NewReader(data), op.PutParams{Size: int64(len(data)), Attrs: attrs})
	Expect(err).NotTo(HaveOccurred())
	if s, ok := f.store.(settler); ok {
		s.Settle(f.rec, key)
	}
}

// put stores key in plain with data and alice's ACL.
func (f *writeFixture) put(ctx context.Context, key string, data []byte) {
	GinkgoHelper()
	f.putObject(ctx, meta.ObjKey{Name: key}, data, map[string][]byte{meta.AttrACL: f.aliceACL})
}

// putVersion stores key in plain at instance with data and alice's ACL.
func (f *writeFixture) putVersion(ctx context.Context, key, instance, data string) {
	GinkgoHelper()
	f.putObject(ctx, meta.ObjKey{Name: key, Instance: instance}, []byte(data), map[string][]byte{meta.AttrACL: f.aliceACL})
}

// req is alice's request for key in bucket.
func (f *writeFixture) req(method, bucket, key string) *op.Request {
	return &op.Request{
		ID: writeReqID, Method: method, Bucket: bucket, Object: meta.ObjKey{Name: key},
		Identity: f.alice, Env: f.env, Header: http.Header{}, Query: url.Values{}, ContentLength: -1,
	}
}

// stat is key's state in plain.
func (f *writeFixture) stat(ctx context.Context, key string) *op.ObjectState {
	GinkgoHelper()
	st, err := f.store.StatObject(ctx, f.rec, meta.ObjKey{Name: key})
	Expect(err).NotTo(HaveOccurred())
	return st
}

// setBucketAttrs sets attrs on plain.
func (f *writeFixture) setBucketAttrs(ctx context.Context, set map[string][]byte) {
	GinkgoHelper()
	rec, err := f.store.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	Expect(f.store.PutBucketAttrs(ctx, rec, set, nil)).To(Succeed())
}

// setBucketFlags sets plain's flags, which what f stores afterwards heeds.
func (f *writeFixture) setBucketFlags(ctx context.Context, flags uint32) {
	GinkgoHelper()
	if f.store == nil { // on fakes, whose bucket is f.rec: a request keeps the one it loaded
		rec := *f.rec
		rec.Info.Flags |= flags
		f.rec = &rec
		return
	}
	rec, err := f.store.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
	rec.Info.Flags |= flags
	Expect(f.store.PutBucketInfo(ctx, rec)).To(Succeed())
	f.rec, err = f.store.GetBucket(ctx, "", "plain")
	Expect(err).NotTo(HaveOccurred())
}

// publicReadOf is alice's policy with READ granted to AllUsers.
func publicReadOf(owner meta.Owner) acl.Policy {
	p := acl.DefaultPolicy(owner, "Alice")
	p.ACL.AddGrant(acl.Grant{Type: acl.GranteeGroup, Group: acl.GroupAllUsers, Permission: acl.PermRead})
	return p
}

// stepReader appends "read" to seen at its first Read.
type stepReader struct {
	r    io.Reader
	seen *[]string
	read bool
}

func (s *stepReader) Read(p []byte) (int, error) {
	if !s.read {
		s.read = true
		*s.seen = append(*s.seen, "read")
	}
	return s.r.Read(p)
}

// lockNow is the clock the object-lock specs run on.
var lockNow = time.Date(2026, 10, 21, 0, 0, 0, 0, time.UTC)

// encodeTags is set as RGWObjTags::encode writes it.
func encodeTags(set tags.Set) []byte {
	e := denc.NewEncoder()
	set.Encode(e, denc.Squid)
	return e.Bytes()
}

// ownershipAttr is o as v21.1.2 stores it, its byte inside ENCODE_START(1, 1)
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_object_ownership.cc#L77-L82 at v21.1.2),
// built field by field.
func ownershipAttr(o acl.Ownership) []byte {
	e := denc.NewEncoder()
	f := e.BeginStruct(1, 1)
	e.U8(uint8(o))
	e.EndStruct(f)
	return e.Bytes()
}

// privateMessage is v21.1.2's message for BucketOwnerEnforced over an ACL
// other than the default
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_op.cc#L10295-L10296 at v21.1.2).
const privateMessage = "The bucket's ACL must be made private before setting BucketOwnerEnforced."
