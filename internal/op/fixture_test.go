package op_test

import (
	"bytes"
	"context"
	"net/http"
	"net/url"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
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
