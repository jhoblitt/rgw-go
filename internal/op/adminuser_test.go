//go:build integration

package op_test

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	clsuser "github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("admin user ops", cephtest.CheckCluster, func() {
	const (
		acct1 = "RGW00000000000000001" // tenant t1, "acme"
		acct2 = "RGW00000000000000002" // tenant "", "other"
		acct3 = "RGW00000000000000003" // tenant "", "third"
	)
	var (
		store *cephsite.Store
		env   *op.Env
	)
	BeforeEach(func(ctx SpecContext) {
		pools := meta.NewZonePlacementInfo()
		pools.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: &meta.Pool{}}, "FOO": {DataPool: &meta.Pool{}}}
		store = cephsite.New(ctx, cephsite.Config{Params: meta.ZoneParams{
			Name: "z1", PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools},
		}})
		admin := meta.NewUserInfo()
		admin.UserID = meta.UserID{ID: "admin"}
		admin.DisplayName = "Admin"
		admin.Caps = meta.Caps{"users": meta.CapAll}
		store.AddUser(admin)
		store.AddAccount(meta.AccountInfo{ID: acct1, Tenant: "t1", Name: "acme"})
		store.AddAccount(meta.AccountInfo{ID: acct2, Name: "other"})
		store.AddAccount(meta.AccountInfo{ID: acct3, Name: "third"})
		env = &op.Env{
			Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store,
			Stats: store, BucketAdmin: store, Metadata: store, Usage: store, Metrics: op.NopMetrics{},
		}
	})
	identity := func(caps meta.Caps) op.Identity {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}
	}
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		return op.Run(ctx, o, &op.Request{Env: env, Identity: identity(caps)})
	}
	run := func(ctx context.Context, o op.Op) error { return runAs(ctx, o, meta.Caps{"users": meta.CapAll}) }
	newCreate := func(uid, email, accessKey, secret string) *op.CreateUser {
		o := op.NewCreateUser()
		o.UID = meta.UserID{ID: uid}
		o.DisplayName = "This is " + uid
		o.Email = email
		o.Key.AccessKey, o.Key.SecretKey = accessKey, secret
		o.Key.GenerateKey = true
		return o
	}
	create := func(ctx context.Context, uid, email, accessKey, secret string) *op.CreateUser {
		GinkgoHelper()
		o := newCreate(uid, email, accessKey, secret)
		Expect(run(ctx, o)).To(Succeed())
		return o
	}
	modify := func(uid string) *op.ModifyUser {
		m := op.NewModifyUser()
		m.UID = meta.UserID{ID: uid}
		return m
	}
	renamed := func(uid string) *op.ModifyUser {
		m := modify(uid)
		m.DisplayName = "renamed"
		return m
	}
	bucket := func(ctx context.Context, name string, owner meta.Owner) *op.BucketRecord {
		GinkgoHelper()
		rec, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: name, Owner: owner, Placement: meta.PlacementRule{Name: "default-placement"}})
		Expect(err).NotTo(HaveOccurred())
		return rec
	}
	user := func(id string) meta.Owner { return meta.UserOwner(meta.UserID{ID: id}) }
	// entryOf is owner's list entry for the bucket name, as it is stored.
	entryOf := func(owner meta.Owner, name string) []byte {
		GinkgoHelper()
		pool, ns, oid := store.OwnerBuckets(owner)
		o := store.Site.Object(pool, ns, oid)
		Expect(o).NotTo(BeNil())
		Expect(o.Omap).To(HaveKey(name))
		return o.Omap[name]
	}
	// relist stores entry in owner's list for the bucket name, as a
	// delete or a chown that failed at its unlink leaves it there. The
	// list exists once owner has had a bucket.
	relist := func(owner meta.Owner, name string, entry []byte) {
		GinkgoHelper()
		pool, ns, oid := store.OwnerBuckets(owner)
		store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) { o.Omap[name] = entry })
	}
	// withoutID is a list entry as one that names no bucket id has it.
	withoutID := func(entry []byte) []byte {
		GinkgoHelper()
		d := denc.NewDecoder(entry)
		ent := clsuser.DecodeBucketEntry(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		ent.Bucket.BucketID, ent.Bucket.Marker = "", ""
		e := denc.NewEncoder()
		ent.Encode(e, store.Release())
		return e.Bytes()
	}
	// taken gives rec to id, whose name is name, as a chown does.
	taken := func(ctx context.Context, rec *op.BucketRecord, id, name string) {
		GinkgoHelper()
		cur, err := store.GetBucketUncached(ctx, "", rec.Info.Bucket.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(store.ChownBucket(ctx, cur, user(id), name)).To(Succeed())
	}

	Describe("create", func() {
		It("creates a user with radosgw's defaults and reports it", func(ctx SpecContext) {
			o := op.NewCreateUser()
			o.UID = meta.UserID{ID: "leseb"}
			o.DisplayName = "This is leseb"
			o.Email = "leseb@example.com"
			o.Caps = "users=read"
			o.UserOpMask = new(uint32(0x4))
			o.Key.GenerateKey = true
			o.PlacementTags = []string{"fast", "ssd"}
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Result.MaxBuckets).To(Equal(int32(1000)))
			Expect(o.Result.Caps).To(Equal(meta.Caps{"users": meta.CapRead}))
			Expect(o.Result.OpMask).To(Equal(uint32(0x4)))
			Expect(o.Result.AccessKeys).To(HaveLen(1))
			for id, k := range o.Result.AccessKeys {
				Expect(id).To(MatchRegexp(`^[A-Z0-9]{20}$`))
				Expect(k.ID).To(Equal(id))
				Expect(k.Secret).To(MatchRegexp(`^[A-Za-z0-9]{40}$`))
				Expect(k.Active).To(BeTrue())
				Expect(k.CreatedAt.IsZero()).To(BeFalse())
			}
			Expect(o.Result.Type).To(Equal(meta.IdentityRGW))
			Expect(o.Result.Path).To(Equal("/"))
			Expect(o.Result.CreateDate.IsZero()).To(BeFalse())
			Expect(o.Result.BucketQuota).To(Equal(meta.Quota{MaxSize: -1, MaxObjects: -1}))
			rec, err := store.GetUser(ctx, o.UID)
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.PlacementTags).To(Equal([]string{"fast", "ssd"}))
			Expect(rec.Info.Email).To(Equal("leseb@example.com"))
		})
		It("stores the key it is given, and generates only the part it is not", func(ctx SpecContext) {
			o := create(ctx, "a", "", "AKIAGIVEN", "given-secret")
			Expect(o.Result.AccessKeys).To(HaveKeyWithValue("AKIAGIVEN", HaveField("Secret", "given-secret")))
			o = create(ctx, "b", "", "AKIAHALF", "")
			Expect(o.Result.AccessKeys).To(HaveKeyWithValue("AKIAHALF", HaveField("Secret", MatchRegexp(`^[A-Za-z0-9]{40}$`))))
			o = newCreate("c", "", "", "")
			o.Key.GenerateKey = false
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Result.AccessKeys).To(BeEmpty(), "generate-key=false and no key named")
		})
		It("refuses duplicates the way radosgw names them", func(ctx SpecContext) {
			create(ctx, "leseb", "leseb@example.com", "AKIA1", "s1")
			Expect(run(ctx, newCreate("leseb", "x@y", "", ""))).To(MatchError(op.ErrUserAlreadyExists))
			Expect(run(ctx, newCreate("other", "Leseb@Example.com", "", ""))).To(MatchError(op.ErrEmailExists))
			Expect(run(ctx, newCreate("other2", "", "AKIA1", "s2"))).To(MatchError(op.ErrKeyExists))
			Expect(run(ctx, newCreate("", "", "", ""))).To(MatchError(op.ErrInvalidArgument), "an empty uid is the anonymous user")
			Expect(run(ctx, newCreate("anonymous", "", "", ""))).To(MatchError(op.ErrInvalidArgument))
			o := newCreate("nodisplay", "", "", "")
			o.DisplayName = ""
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidArgument))
			o = newCreate("bad", "", "", "")
			o.UID.Tenant = "te-nant"
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidTenantName))
			Expect(run(ctx, newCreate("RGW00000000000000009", "", "", ""))).To(MatchError(op.ErrInvalidArgument), "uid shaped like an account id")
			o = newCreate("u", "", "", "")
			o.UID.Tenant = "RGW00000000000000009"
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidArgument), "tenant shaped like an account id")
			_, err := store.GetUser(ctx, meta.UserID{ID: "other2"})
			Expect(err).To(MatchError(op.ErrNoSuchUser), "nothing written")
		})
		It("refuses a supplied access key another user holds and names no credential in the error", func(ctx SpecContext) {
			create(ctx, "leseb", "leseb@example.com", "AKIASECRETHOLDER", "s1")
			err := run(ctx, newCreate("thief", "", "AKIASECRETHOLDER", "mine"))
			Expect(err).To(MatchError(op.ErrKeyExists))
			Expect(err.Error()).NotTo(ContainSubstring("AKIASECRETHOLDER"))
			err = run(ctx, newCreate("thief", "leseb@example.com", "", ""))
			Expect(err).To(MatchError(op.ErrEmailExists))
			Expect(err.Error()).NotTo(ContainSubstring("leseb@example.com"))
			rec, err := store.GetUser(ctx, meta.UserID{ID: "leseb"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.AccessKeys["AKIASECRETHOLDER"].Secret).To(Equal("s1"), "the holder keeps its key")
		})
		It("requires a secret for an explicit key and rejects bad caps, writing nothing", func(ctx SpecContext) {
			o := newCreate("k", "", "AKIA2", "")
			o.Key.GenerateKey = false
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidSecretKey))
			o = newCreate("k", "", "", "")
			o.Key.GenerateKey = false
			o.Key.SecretKey = "only-a-secret"
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidAccessKeyID), "check_op's empty access key")
			o = newCreate("c", "", "", "")
			o.Caps = "kittens=read"
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidCapability))
			for _, id := range []string{"k", "c"} {
				_, err := store.GetUser(ctx, meta.UserID{ID: id})
				Expect(err).To(MatchError(op.ErrNoSuchUser), id)
			}
		})
		It("refuses the system flag from a non-system requester and an unknown placement", func(ctx SpecContext) {
			o := newCreate("s", "", "", "")
			o.System = new(true)
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidArgument))
			o = newCreate("p", "", "", "")
			o.DefaultPlacement = &meta.PlacementRule{Name: "nosuch"}
			Expect(run(ctx, o)).To(MatchError(op.ErrInvalidArgument))
			o = newCreate("p", "", "", "")
			o.DefaultPlacement = &meta.PlacementRule{Name: "default-placement", StorageClass: "FOO"}
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Result.DefaultPlacement).To(Equal(meta.PlacementRule{Name: "default-placement", StorageClass: "FOO"}))
		})
		It("joins an account with a matching tenant and indexes the user there", func(ctx SpecContext) {
			o := newCreate("root1", "", "", "")
			o.UID.Tenant = "t1"
			o.DisplayName = "Root"
			o.AccountID = acct1
			o.AccountRoot = new(true)
			Expect(run(ctx, o)).To(Succeed())
			Expect(o.Result.Type).To(Equal(meta.IdentityRoot))
			Expect(o.Result.AccountID).To(Equal(acct1))
			ids, _, err := store.ListAccountUsers(ctx, acct1, "", 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(ConsistOf("root1"))

			bad := newCreate("root2", "", "", "")
			bad.DisplayName = "root2"
			bad.AccountID = acct1
			Expect(run(ctx, bad)).To(MatchError(op.ErrInvalidArgument), "tenant \"\" is not the account's t1")
			bad = newCreate("root3", "", "", "")
			bad.AccountRoot = new(true)
			Expect(run(ctx, bad)).To(MatchError(op.ErrInvalidArgument), "account-root needs an account")
			bad = newCreate("root4", "", "", "")
			bad.UID.Tenant = "t1"
			bad.AccountID = acct1
			bad.DisplayName = "has space"
			Expect(run(ctx, bad)).To(MatchError(op.ErrInvalidArgument), "IAM user name")
			bad = newCreate("root5", "", "", "")
			bad.DisplayName = "r5"
			bad.AccountID = "RGW1"
			Expect(run(ctx, bad)).To(MatchError(op.ErrInvalidArgument), "not an account id")
			bad = newCreate("root6", "", "", "")
			bad.DisplayName = "r6"
			bad.AccountID = "RGW00000000000000099"
			Expect(run(ctx, bad)).To(MatchError(op.ErrNoSuchKey), "radosgw's ENOENT from create")
		})
		It("refuses a display name another user of the account holds, case-insensitively", func(ctx SpecContext) {
			o := newCreate("u1", "", "", "")
			o.DisplayName, o.AccountID = "Alpha", acct2
			Expect(run(ctx, o)).To(Succeed())
			o = newCreate("u2", "", "", "")
			o.DisplayName, o.AccountID = "alpha", acct2
			Expect(run(ctx, o)).To(MatchError(op.ErrUserAlreadyExists), "create maps PutOperation's EEXIST")
			_, err := store.GetUser(ctx, meta.UserID{ID: "u2"})
			Expect(err).To(MatchError(op.ErrNoSuchUser))
			o = newCreate("u3", "", "", "")
			o.DisplayName, o.AccountID = "alpha", acct3
			Expect(run(ctx, o)).To(Succeed(), "another account's users are no conflict")
		})
		It("refuses a display name held past the first page of the account's users", func(ctx SpecContext) {
			o := newCreate("u1", "", "", "")
			o.DisplayName, o.AccountID = "Zeta", acct2
			Expect(run(ctx, o)).To(Succeed())
			// A page is 1000 users. These come before zeta, and their user is gone.
			gone := meta.NewUserInfo()
			gone.UserID, gone.DisplayName, gone.AccountID = meta.UserID{ID: "gone"}, "a", acct2
			Expect(store.AddAccountUser(ctx, acct2, gone)).To(Succeed())
			pool, ns, oid := store.AccountUsers(acct2)
			store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) {
				for i := range 1000 {
					o.Omap[fmt.Sprintf("a%04d", i)] = o.Omap["a"]
				}
			})
			ids, next, err := store.ListAccountUsers(ctx, acct2, "", 1000)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(And(HaveLen(1000), Not(ContainElement("u1"))))
			Expect(next).NotTo(BeEmpty())
			o = newCreate("u2", "", "", "")
			o.DisplayName, o.AccountID = "zeta", acct2
			Expect(run(ctx, o)).To(MatchError(op.ErrUserAlreadyExists))
		})
	})

	Describe("modify", func() {
		It("modifies only what the request names", func(ctx SpecContext) {
			create(ctx, "leseb", "leseb@example.com", "", "")
			m := modify("leseb")
			m.Email = new("leseb@leseb.com")
			Expect(run(ctx, m)).To(Succeed())
			Expect(m.Result.Email).To(Equal("leseb@leseb.com"))
			Expect(m.Result.DisplayName).To(Equal("This is leseb"), "untouched")
			Expect(m.Result.AccessKeys).To(HaveLen(1), "no key op")
			m = modify("leseb")
			m.MaxBuckets = new(int32(-1))
			m.UserOpMask = new(op.OpTypeRead)
			Expect(run(ctx, m)).To(Succeed())
			Expect(m.Result.MaxBuckets).To(Equal(int32(-1)))
			Expect(m.Result.Email).To(Equal("leseb@leseb.com"), "nil Email leaves it")
			rec, err := store.GetUser(ctx, meta.UserID{ID: "leseb"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.OpMask).To(Equal(op.OpTypeRead))
			m = modify("leseb")
			m.Email = new("")
			Expect(run(ctx, m)).To(Succeed())
			Expect(m.Result.Email).To(BeEmpty(), "an empty email clears it")
			_, err = store.GetUserByEmail(ctx, "leseb@leseb.com")
			Expect(err).To(MatchError(op.ErrNoSuchUser), "and its index")
		})
		It("refuses a missing user, another user's email, and a user found through someone else's credentials", func(ctx SpecContext) {
			create(ctx, "leseb", "leseb@example.com", "AKIA9", "s9")
			create(ctx, "other", "other@example.com", "", "")
			Expect(run(ctx, modify("nosuch"))).To(MatchError(op.ErrNoSuchUser))
			m := modify("leseb")
			m.Email = new("other@example.com")
			Expect(run(ctx, m)).To(MatchError(op.ErrEmailExists))
			m = modify("nosuch")
			m.Email = new("other@example.com")
			Expect(run(ctx, m)).To(MatchError(op.ErrInvalidArgument), "check_op's user id mismatch")
			m = modify("")
			m.Key.AccessKey = "AKIA9"
			Expect(run(ctx, m)).To(MatchError(op.ErrInvalidArgument), "no uid is the anonymous user")
			m = modify("leseb")
			m.System = new(true)
			Expect(run(ctx, m)).To(MatchError(op.ErrInvalidArgument), "a non-system requester")
		})
		It("refuses another user's email when rgw_user_unique_email is off too, as execute_modify asks no option", func(ctx SpecContext) {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_user_unique_email": "false"})
			create(ctx, "leseb", "leseb@example.com", "", "")
			create(ctx, "other", "other@example.com", "", "")
			m := modify("leseb")
			m.Email = new("other@example.com")
			// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_user.cc#L2052-L2061,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L2058-L2067
			Expect(run(ctx, m)).To(MatchError(op.ErrEmailExists))
			rec, err := store.GetUserByEmail(ctx, "other@example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.UserID.ID).To(Equal("other"))
		})
		It("adds a key the request names and refuses one another user holds", func(ctx SpecContext) {
			create(ctx, "leseb", "", "AKIAMINE", "s1")
			create(ctx, "other", "", "AKIATHEIRS", "s2")
			m := modify("leseb")
			m.Key.AccessKey, m.Key.SecretKey = "AKIANEW", "s3"
			Expect(run(ctx, m)).To(Succeed())
			Expect(m.Result.AccessKeys).To(HaveKey("AKIANEW"))
			Expect(m.Result.AccessKeys).To(HaveKey("AKIAMINE"))
			m = modify("leseb")
			m.Key.AccessKey, m.Key.SecretKey = "AKIATHEIRS", "stolen"
			err := run(ctx, m)
			Expect(err).To(MatchError(op.ErrKeyExists))
			Expect(err.Error()).NotTo(ContainSubstring("AKIATHEIRS"))
			rec, err := store.GetUser(ctx, meta.UserID{ID: "other"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.AccessKeys["AKIATHEIRS"].Secret).To(Equal("s2"))
			m = modify("leseb")
			m.Key.AccessKey, m.Key.SecretKey = "AKIAMINE", "rotated"
			Expect(run(ctx, m)).To(Succeed(), "a key the user holds is modified")
			Expect(m.Result.AccessKeys["AKIAMINE"].Secret).To(Equal("rotated"))
		})
		It("suspends the user's buckets with the user", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			bucket(ctx, "b1", user("leseb"))
			bucket(ctx, "b2", user("admin"))
			m := modify("leseb")
			m.Suspended = new(true)
			Expect(run(ctx, m)).To(Succeed())
			Expect(m.Result.Suspended).To(Equal(uint8(1)))
			rec, err := store.GetBucket(ctx, "", "b1")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.Flags & meta.BucketSuspended).NotTo(BeZero())
			rec, err = store.GetBucket(ctx, "", "b2")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.Flags&meta.BucketSuspended).To(BeZero(), "another user's bucket")
			m = modify("leseb")
			m.Suspended = new(false)
			Expect(run(ctx, m)).To(Succeed())
			rec, err = store.GetBucket(ctx, "", "b1")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.Flags & meta.BucketSuspended).To(BeZero())
		})
		It("ends the listing of the user's buckets when the request's context does", func(ctx SpecContext) {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
			create(ctx, "leseb", "", "", "")
			// Three, as with two the listing ends at its second page anyway.
			for _, name := range []string{"b1", "b2", "b3"} {
				bucket(ctx, name, user("leseb"))
			}
			c, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			lists := &bucketPages{UserStore: store, after: cancel}
			env.Users = lists
			m := modify("leseb")
			m.Suspended = new(true)
			Expect(run(c, m)).To(MatchError(context.Canceled))
			Expect(lists.asked).To(HaveLen(2), "the second is refused")
		})
		It("suspends the buckets of every page of the user's list", func(ctx SpecContext) {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
			create(ctx, "leseb", "", "", "")
			for _, name := range []string{"b1", "b2", "b3"} {
				bucket(ctx, name, user("leseb"))
			}
			m := modify("leseb")
			m.Suspended = new(true)
			Expect(run(ctx, m)).To(Succeed())
			for _, name := range []string{"b1", "b2", "b3"} {
				rec, err := store.GetBucketUncached(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Flags&meta.BucketSuspended).NotTo(BeZero(), name)
			}
		})
		It("answers a bucket's suspension that fails, with the user and the other buckets suspended", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			first := bucket(ctx, "b1", user("leseb"))
			bucket(ctx, "b2", user("leseb"))
			store.Site.On(cephtap.Writes, store.Site.At(store.Instance(first.Info.Bucket))).Refuse(cephtap.EIO)
			m := modify("leseb")
			m.Suspended = new(true)
			Expect(run(ctx, m)).To(MatchError(op.ErrUnknown))
			u, err := store.GetUser(ctx, meta.UserID{ID: "leseb"})
			Expect(err).NotTo(HaveOccurred())
			Expect(u.Info.Suspended).To(Equal(uint8(1)))
			for name, want := range map[string]uint32{"b1": 0, "b2": meta.BucketSuspended} {
				rec, err := store.GetBucketUncached(ctx, "", name)
				Expect(err).NotTo(HaveOccurred())
				Expect(rec.Info.Flags&meta.BucketSuspended).To(Equal(want), name)
			}
		})
		It("adopts buckets when joining an account and refuses to leave one", func(ctx SpecContext) {
			create(ctx, "u", "", "", "")
			bucket(ctx, "ub", user("u"))
			m := modify("u")
			m.DisplayName = "u"
			m.AccountID = acct2
			Expect(run(ctx, m)).To(Succeed())
			rec, err := store.GetBucket(ctx, "", "ub")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.Owner).To(Equal(meta.AccountOwner(acct2)))
			ids, _, err := store.ListAccountUsers(ctx, acct2, "", 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(ConsistOf("u"))
			m = modify("u")
			m.AccountID = acct3
			Expect(run(ctx, m)).To(MatchError(op.ErrInvalidArgument), "users cannot be moved out of their account")
			m = modify("u")
			m.AccountID = acct2
			Expect(run(ctx, m)).To(Succeed(), "naming its own account is no move")
		})
		Describe("joining an account with a stale or id-less bucket list entry", func() {
			moveIntoAcct2 := func(ctx context.Context) error {
				m := modify("u")
				m.DisplayName = "u"
				m.AccountID = acct2
				return run(ctx, m)
			}
			listed := func(ctx context.Context, owner meta.Owner) []string {
				GinkgoHelper()
				ents, _, _, err := store.ListUserBuckets(ctx, owner, "", 100)
				Expect(err).NotTo(HaveOccurred())
				names := []string{}
				for _, e := range ents {
					names = append(names, e.Bucket.Name)
				}
				return names
			}
			BeforeEach(func(ctx SpecContext) {
				create(ctx, "u", "", "", "")
				bucket(ctx, "live", user("u"))
			})
			It("leaves the bucket another owner re-created under the entry's name, and adopts the live ones", func(ctx SpecContext) {
				old := bucket(ctx, "data", user("u"))
				stale := entryOf(user("u"), "data")
				Expect(store.DeleteBucket(ctx, old)).To(Succeed())
				store.AddOwner(user("v"))
				e := denc.NewEncoder()
				acl.DefaultPolicy(user("v"), "V").Encode(e, store.Release())
				_, err := store.CreateBucket(ctx, op.CreateBucketParams{
					Name: "data", Owner: user("v"), Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: map[string][]byte{meta.AttrACL: e.Bytes()},
				})
				Expect(err).NotTo(HaveOccurred())
				theirs, err := store.GetBucket(ctx, "", "data")
				Expect(err).NotTo(HaveOccurred())
				relist(user("u"), "data", stale)
				Expect(moveIntoAcct2(ctx)).To(Succeed())
				got, err := store.GetBucket(ctx, "", "data")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(theirs), "v's bucket keeps its owner, entry point and ACL")
				Expect(listed(ctx, user("v"))).To(ConsistOf("data"))
				Expect(listed(ctx, meta.AccountOwner(acct2))).To(ConsistOf("live"))
			})
			It("leaves another owner's bucket whose instance the entry still names", func(ctx SpecContext) {
				store.AddOwner(user("v"))
				bucket(ctx, "data", user("v"))
				relist(user("u"), "data", entryOf(user("v"), "data"))
				theirs, err := store.GetBucket(ctx, "", "data")
				Expect(err).NotTo(HaveOccurred())
				Expect(moveIntoAcct2(ctx)).To(Succeed())
				got, err := store.GetBucket(ctx, "", "data")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(theirs), "v's bucket keeps its owner and entry point")
				Expect(listed(ctx, user("v"))).To(ConsistOf("data"))
				Expect(listed(ctx, meta.AccountOwner(acct2))).To(ConsistOf("live"))
			})
			It("logs a bucket whose chown is refused, naming it and its instance", func(ctx SpecContext) {
				store.AddOwner(user("v"))
				live, err := store.GetBucket(ctx, "", "live")
				Expect(err).NotTo(HaveOccurred())
				// The move reads the instance that the list names, and the chown
				// the entry point: another owner gets the bucket between the two.
				store.Site.On(cephtap.Reads, store.Site.At(store.EntryPoint(live.Info.Bucket))).Before(func(ctx context.Context, _ cephtap.Op) {
					taken(ctx, live, "v", "V")
				}).Send()
				logs := captureLogs()
				Expect(moveIntoAcct2(ctx)).To(Succeed())
				Expect(listed(ctx, user("v"))).To(ConsistOf("live"))
				Expect(listed(ctx, meta.AccountOwner(acct2))).To(BeEmpty())
				Expect(logs.String()).To(And(
					ContainSubstring(`"level":"WARN"`),
					ContainSubstring(`"bucket":"live"`),
					ContainSubstring(`"instance":"`+live.Info.Bucket.ID+`"`),
				))
			})
			It("skips the entry when its bucket is gone", func(ctx SpecContext) {
				old := bucket(ctx, "gone", user("u"))
				stale := entryOf(user("u"), "gone")
				Expect(store.DeleteBucket(ctx, old)).To(Succeed())
				relist(user("u"), "gone", stale)
				Expect(moveIntoAcct2(ctx)).To(Succeed())
				_, err := store.GetBucket(ctx, "", "gone")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				Expect(listed(ctx, meta.AccountOwner(acct2))).To(ConsistOf("live"))
			})
			It("adopts the buckets entries without an id name, loading each by its name", func(ctx SpecContext) {
				bucket(ctx, "data", user("u"))
				for _, name := range []string{"data", "live"} {
					relist(user("u"), name, withoutID(entryOf(user("u"), name)))
				}
				Expect(moveIntoAcct2(ctx)).To(Succeed())
				for _, name := range []string{"data", "live"} {
					got, err := store.GetBucket(ctx, "", name)
					Expect(err).NotTo(HaveOccurred())
					Expect(got.Info.Owner).To(Equal(meta.AccountOwner(acct2)), name)
					Expect(got.EntryPoint.Owner).To(Equal(meta.AccountOwner(acct2)), name)
				}
				Expect(listed(ctx, user("u"))).To(BeEmpty())
			})
			It("leaves the bucket another owner holds under the name an entry without an id names", func(ctx SpecContext) {
				old := bucket(ctx, "data", user("u"))
				stale := entryOf(user("u"), "data")
				Expect(store.DeleteBucket(ctx, old)).To(Succeed())
				store.AddOwner(user("v"))
				bucket(ctx, "data", user("v"))
				relist(user("u"), "data", withoutID(stale))
				theirs, err := store.GetBucket(ctx, "", "data")
				Expect(err).NotTo(HaveOccurred())
				Expect(moveIntoAcct2(ctx)).To(Succeed())
				got, err := store.GetBucket(ctx, "", "data")
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(theirs), "v's bucket keeps its owner and entry point")
				Expect(listed(ctx, meta.AccountOwner(acct2))).To(ConsistOf("live"))
			})
		})
		It("answers a missing account as modify maps radosgw's ENOENT, and keeps the IAM name rule", func(ctx SpecContext) {
			create(ctx, "u", "", "", "")
			m := modify("u")
			m.AccountID = "RGW00000000000000099"
			Expect(run(ctx, m)).To(MatchError(op.ErrNoSuchUser))
			m = modify("u")
			m.AccountID = acct2
			Expect(run(ctx, m)).To(MatchError(op.ErrInvalidArgument), "\"This is u\" is no IAM user name")
			m = modify("u")
			m.AccountRoot = new(true)
			Expect(run(ctx, m)).To(MatchError(op.ErrInvalidArgument), "account-root needs an account")
		})
		It("moves the account index entry when an account user is renamed", func(ctx SpecContext) {
			o := newCreate("u1", "", "", "")
			o.DisplayName, o.AccountID = "alpha", acct2
			Expect(run(ctx, o)).To(Succeed())
			o = newCreate("u2", "", "", "")
			o.DisplayName, o.AccountID = "beta", acct2
			Expect(run(ctx, o)).To(Succeed())
			m := modify("u1")
			m.DisplayName = "Beta"
			Expect(run(ctx, m)).To(MatchError(op.ErrBucketAlreadyExists), "modify answers PutOperation's EEXIST from the table")
			m = modify("u1")
			m.DisplayName = "gamma"
			Expect(run(ctx, m)).To(Succeed())
			o = newCreate("u3", "", "", "")
			o.DisplayName, o.AccountID = "alpha", acct2
			Expect(run(ctx, o)).To(Succeed(), "the old name is free")
			ids, _, err := store.ListAccountUsers(ctx, acct2, "", 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(ConsistOf("u1", "u2", "u3"))
		})
	})

	Describe("info", func() {
		It("answers an unknown access key without a uid as keys.init refuses the anonymous uid", func(ctx SpecContext) {
			g := op.NewGetUserInfo()
			g.AccessKey = "AKIANOSUCH"
			Expect(run(ctx, g)).To(MatchError(op.ErrInvalidArgument))
			g = op.NewGetUserInfo()
			g.UID = meta.UserID{ID: "nosuch"}
			g.AccessKey = "AKIANOSUCH"
			Expect(run(ctx, g)).To(MatchError(op.ErrNoSuchUser), "a uid that is not the anonymous user")
		})
		It("reads a user by uid or access key with stats", func(ctx SpecContext) {
			create(ctx, "leseb", "", "AKIA3", "s3")
			b := bucket(ctx, "b", user("leseb"))
			_, err := store.PutObject(ctx, b, meta.ObjKey{Name: "o"}, strings.NewReader("hello"), op.PutParams{Size: 5})
			Expect(err).NotTo(HaveOccurred())
			store.Settle(b)
			g := op.NewGetUserInfo()
			g.AccessKey = "AKIA3"
			g.FetchStats, g.SyncStats = true, true
			Expect(run(ctx, g)).To(Succeed())
			Expect(g.Result.UserID.ID).To(Equal("leseb"))
			Expect(g.Stats).To(Equal(&op.Stats{Size: 5, SizeRounded: 4096, NumObjects: 1}))
			Expect(g.DumpKeys).To(BeTrue(), "users=read")
			g = op.NewGetUserInfo()
			g.UID, g.FetchStats = meta.UserID{ID: "leseb"}, true
			Expect(run(ctx, g)).To(Succeed())
			Expect(g.Stats).To(Equal(&op.Stats{Size: 5, SizeRounded: 4096, NumObjects: 1}), "as last synced")
			g = op.NewGetUserInfo()
			g.UID = meta.UserID{ID: "leseb"}
			Expect(run(ctx, g)).To(Succeed())
			Expect(g.Stats).To(BeNil(), "stats only when asked")
			g = op.NewGetUserInfo()
			Expect(run(ctx, g)).To(MatchError(op.ErrInvalidArgument), "neither uid nor access-key")
			g = op.NewGetUserInfo()
			g.UID = meta.UserID{ID: "nosuch"}
			Expect(run(ctx, g)).To(MatchError(op.ErrNoSuchUser))
			g = op.NewGetUserInfo()
			g.UID = meta.UserID{ID: "nosuch"}
			g.AccessKey = "AKIA3"
			Expect(run(ctx, g)).To(Succeed(), "RGWUser::init falls back to the access key")
			Expect(g.Result.UserID.ID).To(Equal("leseb"))
		})
		It("accepts user-info-without-keys=read for info only, without the keys", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			g := op.NewGetUserInfo()
			g.UID = meta.UserID{ID: "leseb"}
			Expect(runAs(ctx, g, meta.Caps{"user-info-without-keys": meta.CapRead})).To(Succeed())
			Expect(g.DumpKeys).To(BeFalse())
			Expect(runAs(ctx, newCreate("x", "", "", ""), meta.Caps{"user-info-without-keys": meta.CapRead})).To(MatchError(op.ErrAccessDenied))
			id := identity(meta.Caps{"user-info-without-keys": meta.CapRead})
			id.Admin = true
			g = op.NewGetUserInfo()
			g.UID = meta.UserID{ID: "leseb"}
			Expect(op.Run(ctx, g, &op.Request{Env: env, Identity: id})).To(Succeed())
			Expect(g.DumpKeys).To(BeTrue(), "an admin sees keys")
		})
	})

	Describe("remove", func() {
		DescribeTable("removes a user whose list names no bucket, without purge-data",
			func(ctx SpecContext, listed func(ctx context.Context)) {
				create(ctx, "leseb", "", "", "")
				listed(ctx)
				Expect(run(ctx, removeUser("leseb"))).To(Succeed())
				_, err := store.GetUser(ctx, meta.UserID{ID: "leseb"})
				Expect(err).To(MatchError(op.ErrNoSuchUser))
			},
			Entry("who never had one", func(context.Context) {}),
			Entry("whose last one is gone", func(ctx context.Context) {
				Expect(store.DeleteBucket(ctx, bucket(ctx, "b1", user("leseb")))).To(Succeed())
			}),
			Entry("whose list holds an entry that does not decode", func(ctx context.Context) {
				Expect(store.DeleteBucket(ctx, bucket(ctx, "b1", user("leseb")))).To(Succeed())
				relist(user("leseb"), "b2", []byte{1})
			}),
		)
		It("removes a user, refusing when buckets remain unless purging", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			b := bucket(ctx, "b1", user("leseb"))
			_, err := store.PutObject(ctx, b, meta.ObjKey{Name: "o"}, strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
			_, err = store.CreateUpload(ctx, b, meta.ObjKey{Name: "mp"}, op.UploadParams{
				Owner: user("leseb"), OwnerName: "Leseb", Placement: meta.PlacementRule{Name: "default-placement"},
			})
			Expect(err).NotTo(HaveOccurred())
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "leseb"}
			Expect(run(ctx, d)).To(MatchError(op.ErrBucketAlreadyExists))
			_, err = store.GetUser(ctx, d.UID)
			Expect(err).NotTo(HaveOccurred(), "kept")
			d.PurgeData = true
			Expect(run(ctx, d)).To(Succeed())
			_, err = store.GetUser(ctx, d.UID)
			Expect(err).To(MatchError(op.ErrNoSuchUser))
			_, err = store.GetBucket(ctx, "", "b1")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			Expect(run(ctx, d)).To(MatchError(op.ErrNoSuchUser))
			Expect(run(ctx, op.NewRemoveUser())).To(MatchError(op.ErrInvalidArgument), "no uid")
		})
		It("refuses to purge another zonegroup's bucket before it deletes any object, keeping the user", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			rec := bucket(ctx, "far", user("leseb"))
			_, err := store.PutObject(ctx, rec, meta.ObjKey{Name: "o"}, strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
			rec.Info.Zonegroup = "elsewhere"
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed())
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "leseb"}
			d.PurgeData = true
			Expect(run(ctx, d)).To(MatchError(op.ErrPermanentRedirect), "rgw-go has no master zonegroup to leave the bucket's data to")
			_, err = store.GetUser(ctx, d.UID)
			Expect(err).NotTo(HaveOccurred())
			st, err := store.StatObject(ctx, rec, meta.ObjKey{Name: "o"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), "the purge deleted the object")
		})
		It("purges only the removed user's buckets", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			create(ctx, "other", "", "", "")
			bucket(ctx, "mine", user("leseb"))
			theirs := bucket(ctx, "theirs", user("other"))
			_, err := store.PutObject(ctx, theirs, meta.ObjKey{Name: "keep"}, strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "leseb"}
			d.PurgeData = true
			Expect(run(ctx, d)).To(Succeed())
			_, err = store.GetBucket(ctx, "", "mine")
			Expect(err).To(MatchError(op.ErrNoSuchBucket))
			rec, err := store.GetBucket(ctx, "", "theirs")
			Expect(err).NotTo(HaveOccurred())
			st, err := store.StatObject(ctx, rec, meta.ObjKey{Name: "keep"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue())
		})
		It("leaves a bucket its list names when another owner holds it", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			theirs := bucket(ctx, "theirs", user("leseb"))
			stale := entryOf(user("leseb"), "theirs")
			store.AddOwner(user("other"))
			taken(ctx, theirs, "other", "Other")
			relist(user("leseb"), "theirs", stale)
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "leseb"}
			d.PurgeData = true
			Expect(run(ctx, d)).To(Succeed())
			rec, err := store.GetBucket(ctx, "", "theirs")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.Owner).To(Equal(user("other")))
			_, err = store.GetUser(ctx, d.UID)
			Expect(err).To(MatchError(op.ErrNoSuchUser))
		})
		It("deletes nothing of a bucket whose entry point alone names another owner, as a radosgw's chown leaves it halfway", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			mine := bucket(ctx, "theirs", user("leseb"))
			_, err := store.PutObject(ctx, mine, meta.ObjKey{Name: "keep"}, strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
			e := denc.NewEncoder()
			meta.BucketEntryPoint{Bucket: mine.Info.Bucket, Owner: user("other"), Linked: true}.Encode(e, store.Release())
			pool, ns, oid := store.EntryPoint(mine.Info.Bucket)
			store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) { o.Data = e.Bytes() })
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "leseb"}
			d.PurgeData = true
			Expect(run(ctx, d)).To(MatchError(op.ErrBucketAlreadyExists), "the bucket's instance still names the user, who stays")
			Expect(store.GetUser(ctx, d.UID)).Error().NotTo(HaveOccurred())
			rec, err := store.GetBucketUncached(ctx, "", "theirs")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.EntryPoint.Owner).To(Equal(user("other")))
			Expect(rec.Attrs).NotTo(HaveKey(op.RemovingAttr))
			st, err := store.StatObject(ctx, rec, meta.ObjKey{Name: "keep"})
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue())
		})
		It("drops an account user's index entry, the root user's included", func(ctx SpecContext) {
			for _, u := range []struct {
				id   string
				root bool
			}{{"member", false}, {"root", true}} {
				o := newCreate(u.id, "", "", "")
				o.DisplayName, o.AccountID = u.id, acct2
				if u.root {
					o.AccountRoot = new(true)
				}
				Expect(run(ctx, o)).To(Succeed())
			}
			for _, id := range []string{"member", "root"} {
				d := op.NewRemoveUser()
				d.UID = meta.UserID{ID: id}
				Expect(run(ctx, d)).To(Succeed(), id)
			}
			ids, _, err := store.ListAccountUsers(ctx, acct2, "", 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(BeEmpty())
			o := newCreate("again", "", "", "")
			o.DisplayName, o.AccountID = "root", acct2
			Expect(run(ctx, o)).To(Succeed(), "the root's name is free again")
		})
		Describe("with purge-data, of a user whose bucket's versioning is or was enabled, or that has object lock", func() {
			// fill makes leseb, owning b1 with flags (fillVersions).
			fill := func(ctx context.Context, flags uint32) *op.BucketRecord {
				GinkgoHelper()
				create(ctx, "leseb", "", "", "")
				bucket(ctx, "b1", user("leseb"))
				return fillVersions(ctx, store, "b1", flags)
			}
			remove := func() *op.RemoveUser {
				d := op.NewRemoveUser()
				d.UID = meta.UserID{ID: "leseb"}
				d.PurgeData = true
				return d
			}
			DescribeTable("removes every version by its own instance, the bucket and then the user, reading no retention or legal hold",
				func(ctx context.Context, flags uint32) {
					rec := fill(ctx, flags)
					Expect(versionsIn(ctx, store, "b1")).To(HaveLen(4))
					Expect(run(ctx, remove())).To(Succeed())
					pool, ns, _ := store.Head(rec, meta.ObjKey{Name: "k"})
					Expect(slices.Collect(maps.Keys(store.Site.Objects(pool, ns)))).To(HaveExactElements(ContainSubstring("_shadow_")),
						"pre's tail is the garbage collector's")
					_, err := store.GetBucket(ctx, "", "b1")
					Expect(err).To(MatchError(op.ErrNoSuchBucket))
					_, err = store.GetUser(ctx, meta.UserID{ID: "leseb"})
					Expect(err).To(MatchError(op.ErrNoSuchUser))
				},
				Entry("versioning enabled", uint32(meta.BucketVersioned)),
				Entry("versioning suspended", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended)),
				Entry("object lock", uint32(meta.BucketVersioned|meta.BucketObjLockEnabled)),
			)
			It("answers a removal that fails part way with its failure, keeping the bucket and the user", func(ctx SpecContext) {
				rec := fill(ctx, meta.BucketVersioned)
				all := versionsIn(ctx, store, "b1")
				Expect(all).To(HaveLen(4))
				Expect(all[1]).To(Equal(meta.ObjKey{Name: "k", Instance: "v2"}))
				store.Site.On(cephtap.Calls("obj_remove"), store.Site.At(store.Head(rec, all[1]))).Refuse(cephtap.EIO)
				Expect(run(ctx, remove())).To(MatchError(op.ErrUnknown))
				Expect(versionsIn(ctx, store, "b1")).To(And(Not(ContainElement(all[0])), ContainElements(all[2], all[3])),
					"the first removed, the second failed, none after")
				_, err := store.GetUser(ctx, meta.UserID{ID: "leseb"})
				Expect(err).NotTo(HaveOccurred(), "the user stays for a retry")
			})
		})
	})

	Describe("list", func() {
		DescribeTable("asks once for its limit, then for none to tell whether a user follows",
			func(ctx SpecContext, users int, maxEntries uint32, listed int, truncated bool) {
				pool, ns, _ := store.User(meta.UserID{ID: "u"})
				// Objects that are no user, so that the pool goes on past the last.
				names := make([]string, 0, users+30)
				for i := range 30 {
					names = append(names, fmt.Sprintf("x%02d.buckets", i))
				}
				for i := range users - 1 { // admin is one
					names = append(names, fmt.Sprintf("u%04d", i))
				}
				atOnce(names, func(name string) { store.Site.Put(pool, ns, name, nil) })
				pages := &metadataPages{MetadataStore: store}
				env.Metadata = pages
				l := op.NewListUsers()
				l.MaxEntries = maxEntries
				Expect(run(ctx, l)).To(Succeed())
				Expect(l.Keys).To(HaveLen(listed))
				Expect(l.Count).To(BeEquivalentTo(listed))
				Expect(l.Truncated).To(Equal(truncated))
				first := pages.pages[0]
				Expect(first.maxEntries).To(Equal(int(min(maxEntries, 1000))))
				if first.more && maxEntries > 0 {
					Expect(pages.pages).To(HaveLen(2))
					Expect(pages.pages[1].maxEntries).To(BeZero())
					Expect(pages.pages[1].marker).To(Equal(first.next))
				} else {
					Expect(pages.pages).To(HaveLen(1))
				}
				if !truncated {
					Expect(l.NextMarker).To(BeEmpty())
					return
				}
				Expect(l.NextMarker).To(Equal(first.next))
				rest := op.NewListUsers()
				rest.Marker = l.NextMarker
				Expect(run(ctx, rest)).To(Succeed())
				Expect(slices.Compact(slices.Sorted(slices.Values(append(rest.Keys, l.Keys...))))).To(HaveLen(users))
			},
			Entry("fewer than there are", 4, uint32(3), 3, true),
			Entry("exactly as many as there are", 4, uint32(4), 4, false),
			Entry("more than there are", 4, uint32(5), 4, false),
			Entry("none", 4, uint32(0), 0, true),
			Entry("past the cap, of as many users as the cap", 1000, uint32(5000), 1000, false),
			Entry("past the cap, of one user more", 1001, uint32(5000), 1000, true),
		)
		It("ends when the request's context does", func(ctx SpecContext) {
			create(ctx, "a", "", "", "")
			c, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			pages := &metadataPages{MetadataStore: store, after: cancel}
			env.Metadata = pages
			l := op.NewListUsers()
			l.MaxEntries = 1
			Expect(run(c, l)).To(MatchError(context.Canceled))
		})
		It("lists users through the metadata section with a 1000 cap", func(ctx SpecContext) {
			create(ctx, "a", "", "", "")
			create(ctx, "b", "", "", "")
			l := op.NewListUsers()
			l.MaxEntries = 5000
			Expect(run(ctx, l)).To(Succeed())
			Expect(l.Keys).To(ConsistOf("a", "admin", "b"))
			Expect(l.Truncated).To(BeFalse())
			Expect(l.Count).To(Equal(uint64(3)))
			Expect(l.NextMarker).To(BeEmpty())
			l = op.NewListUsers()
			l.MaxEntries = 1
			Expect(run(ctx, l)).To(Succeed())
			Expect(l.Keys).To(HaveLen(1))
			Expect(l.Truncated).To(BeTrue())
			Expect(l.NextMarker).NotTo(BeEmpty())
			l2 := op.NewListUsers()
			l2.Marker = l.NextMarker
			Expect(run(ctx, l2)).To(Succeed())
			Expect(l2.Keys).To(HaveLen(2))
			Expect(append(l.Keys, l2.Keys...)).To(ConsistOf("a", "admin", "b"))
			Expect(runAs(ctx, op.NewListUsers(), meta.Caps{"users": meta.CapWrite})).To(MatchError(op.ErrAccessDenied))
		})
	})

	Describe("partial failures", func() {
		It("refuses a create of a user another create made since it looked", func(ctx SpecContext) {
			// Another create of the uid lands just before this one's write.
			store.Site.On(cephtap.Writes, store.Site.At(store.User(meta.UserID{ID: "leseb"}))).Before(func(ctx context.Context, _ cephtap.Op) {
				other := meta.NewUserInfo()
				other.UserID, other.DisplayName = meta.UserID{ID: "leseb"}, "Another"
				Expect(store.PutUser(ctx, &op.UserRecord{Info: other}, op.PutUserOptions{Exclusive: true})).To(Succeed())
			}).Send()
			Expect(run(ctx, newCreate("leseb", "", "", ""))).To(MatchError(op.ErrUserAlreadyExists))
			rec, err := store.GetUser(ctx, meta.UserID{ID: "leseb"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.DisplayName).To(Equal("Another"))
		})
		It("refuses a create over an account's email index, which radosgw writes over", func(ctx SpecContext) {
			store.AddAccount(meta.AccountInfo{ID: "RGW00000000000000007", Name: "holder", Email: "taken@example.com"})
			Expect(run(ctx, newCreate("leseb", "taken@example.com", "", ""))).To(MatchError(op.ErrEmailExists))
			_, err := store.GetUser(ctx, meta.UserID{ID: "leseb"})
			Expect(err).To(MatchError(op.ErrNoSuchUser))
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_user_unique_email": "false"})
			Expect(run(ctx, newCreate("leseb", "taken@example.com", "", ""))).To(MatchError(op.ErrEmailExists),
				"an account's email even when users may share one")
		})
		It("creates a second user with an email another holds when rgw_user_unique_email is off", func(ctx SpecContext) {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_user_unique_email": "false"})
			create(ctx, "first", "shared@example.com", "", "")
			create(ctx, "second", "shared@example.com", "", "")
			rec, err := store.GetUserByEmail(ctx, "shared@example.com")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.UserID.ID).To(Equal("second"), "the last write holds the index, as in radosgw")
			_, err = store.GetUser(ctx, meta.UserID{ID: "first"})
			Expect(err).NotTo(HaveOccurred())
		})
		It("leaves a create that failed after writing as radosgw does, naming no credential", func(ctx SpecContext) {
			store.Site.On(cephtap.Writes, store.Site.At(store.AccessKey("AKIAPARTIAL"))).Refuse(cephtap.EIO)
			err := run(ctx, newCreate("leseb", "leseb@example.com", "AKIAPARTIAL", "s"))
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err.Error()).NotTo(ContainSubstring("leseb@example.com"))
			Expect(err.Error()).NotTo(ContainSubstring("AKIAPARTIAL"))
			_, err = store.GetUser(ctx, meta.UserID{ID: "leseb"})
			Expect(err).NotTo(HaveOccurred(), "nothing is undone: the uid object stays")
			Expect(run(ctx, newCreate("leseb", "", "", ""))).To(MatchError(op.ErrUserAlreadyExists), "a retry finds it, as radosgw's does")
		})
		It("fails a lookup by access key on a store error without naming the key", func(ctx SpecContext) {
			store.Site.On(cephtap.Reads, store.Site.At(store.AccessKey("AKIALOOKUP"))).Times(2).Refuse(cephtap.EIO)
			err := run(ctx, newCreate("leseb", "", "AKIALOOKUP", "s"))
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err.Error()).NotTo(ContainSubstring("AKIALOOKUP"))
			g := op.NewGetUserInfo()
			g.AccessKey = "AKIALOOKUP"
			err = run(ctx, g)
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(err.Error()).NotTo(ContainSubstring("AKIALOOKUP"))
		})
		It("completes a removal on retry after the user's removal failed, its index entry still in place", func(ctx SpecContext) {
			o := newCreate("member", "", "", "")
			o.DisplayName, o.AccountID = "member", acct2
			Expect(run(ctx, o)).To(Succeed())
			// Another writer changes the user between its load and its removal.
			store.Site.On(cephtap.Has[*radosclient.RemoveStep], store.Site.At(store.User(meta.UserID{ID: "member"}))).Before(func(ctx context.Context, _ cephtap.Op) {
				rec, err := store.GetUser(ctx, meta.UserID{ID: "member"})
				Expect(err).NotTo(HaveOccurred())
				rec.Info.MaxBuckets = 7
				Expect(store.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version})).To(Succeed())
			}).Send()
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "member"}
			Expect(run(ctx, d)).To(MatchError(op.ErrConcurrentModification))
			ids, _, err := store.ListAccountUsers(ctx, acct2, "", 10)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(ConsistOf("member"), "the user goes before its entry, so the entry still holds off the account's removal")
			Expect(run(ctx, d)).To(Succeed(), "the retry")
			_, err = store.GetUser(ctx, d.UID)
			Expect(err).To(MatchError(op.ErrNoSuchUser))
		})
		It("answers NoSuchUser for a bucket gone between its load and its removal", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			b1 := bucket(ctx, "b1", user("leseb"))
			// The first write to the bucket's instance is the removal's own, once
			// it has loaded the bucket.
			store.Site.On(cephtap.Writes, store.Site.At(store.Instance(b1.Info.Bucket))).Before(func(ctx context.Context, _ cephtap.Op) {
				Expect(store.DeleteBucket(ctx, b1)).To(Succeed())
			}).Send()
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "leseb"}
			d.PurgeData = true
			Expect(run(ctx, d)).To(MatchError(op.ErrNoSuchUser))
			_, err := store.GetUser(ctx, d.UID)
			Expect(err).NotTo(HaveOccurred(), "nothing of the user removed")
		})
		It("answers NoSuchUser for a listed bucket that is gone, and removes the user on retry", func(ctx SpecContext) {
			create(ctx, "leseb", "", "", "")
			b1 := bucket(ctx, "b1", user("leseb"))
			_, err := store.PutObject(ctx, b1, meta.ObjKey{Name: "o"}, strings.NewReader("x"), op.PutParams{Size: 1})
			Expect(err).NotTo(HaveOccurred())
			// A removal that stopped has taken the bucket's name.
			pool, ns, oid := store.EntryPoint(b1.Info.Bucket)
			name := store.Site.Object(pool, ns, oid)
			store.Site.Remove(pool, ns, oid)
			d := op.NewRemoveUser()
			d.UID = meta.UserID{ID: "leseb"}
			d.PurgeData = true
			Expect(run(ctx, d)).To(MatchError(op.ErrNoSuchUser))
			_, err = store.GetUser(ctx, d.UID)
			Expect(err).NotTo(HaveOccurred(), "nothing of the user removed")
			store.Site.Store(pool, ns, oid, name)
			Expect(run(ctx, d)).To(Succeed(), "once the bucket has its name again")
		})
	})

	Describe("security", func() {
		const email, key, acct4 = "secret.person@acme.example", "AKIASECRETHOLDER", "RGW00000000000000004"
		// drops has act meet a refusal on a gateway that has read nothing yet. The
		// error that the driver answers with holds the RADOS error, which names the
		// object that failed: an access key or an email, for some.
		drops := func(ctx context.Context, refused func() cephtap.Pick, want error, act func() error) {
			GinkgoHelper()
			for id, account := range map[string]string{"leseb": "", "member": acct2, "colleague": acct2} {
				u := meta.NewUserInfo()
				u.UserID, u.DisplayName, u.AccountID = meta.UserID{ID: id}, id, account
				store.AddUser(u)
				if account != "" {
					Expect(store.AddAccountUser(ctx, account, u)).To(Succeed())
				}
			}
			bucket(ctx, "b", user("admin"))
			gw, err := store.Site.Open(ctx, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			env.Zone, env.Users, env.Accounts, env.Buckets, env.BucketAdmin = gw, gw, gw, gw, gw
			refused().Every().Refuse(cephtap.EIO)
			err = act()
			Expect(err).To(BeIdenticalTo(want), "the S3 error alone, with nothing of the store's in its text or its chain")
		}
		reads := func(pool, ns, oid string) cephtap.Pick {
			return store.Site.On(cephtap.Reads, store.Site.At(pool, ns, oid))
		}
		writes := func(pool, ns, oid string) cephtap.Pick {
			return store.Site.On(cephtap.Writes, store.Site.At(pool, ns, oid))
		}
		emailIndex := func() (pool, ns, oid string) {
			p := store.ZoneParams().UserEmailPool
			return p.Name, p.NS, email
		}
		leavesAccount := func() cephtap.Pick {
			return store.Site.On(cephtap.Calls("account_resource_rm"), store.Site.At(store.AccountUsers(acct2)))
		}
		leseb := func() (pool, ns, oid string) { return store.User(meta.UserID{ID: "leseb"}) }
		withKey := func() op.Op {
			o := modify("leseb")
			o.Key.AccessKey, o.Key.SecretKey = key, "s"
			return o
		}
		DescribeTable("drops the store's own error from the answer to a request the cluster refuses",
			func(ctx SpecContext, refused func() cephtap.Pick, request func() op.Op) {
				drops(ctx, refused, op.ErrUnknown, func() error {
					return runAs(ctx, request(), meta.Caps{"users": meta.CapAll, "accounts": meta.CapAll, "buckets": meta.CapAll})
				})
			},
			Entry("a lookup by uid", func() cephtap.Pick { return reads(leseb()) },
				func() op.Op { return modify("leseb") }),
			Entry("a lookup by email", func() cephtap.Pick { return reads(emailIndex()) },
				func() op.Op { return newCreate("new", email, "", "") }),
			Entry("a lookup by access key", func() cephtap.Pick { return reads(store.AccessKey(key)) },
				func() op.Op { return newCreate("new", "", key, "s") }),
			Entry("the write of a user", func() cephtap.Pick { return writes(store.User(meta.UserID{ID: "new"})) },
				func() op.Op { return newCreate("new", "", "", "") }),
			Entry("a new key's lookup", func() cephtap.Pick { return reads(store.AccessKey(key)) }, withKey),
			Entry("the scan for a key's holder", func() cephtap.Pick {
				pool, ns, oid := store.AccessKey(key)
				return reads(pool, ns+radosclient.KeyHolderNSSuffix, oid)
			}, withKey),
			Entry("a modify's lookup of its new email", func() cephtap.Pick { return reads(emailIndex()) },
				func() op.Op {
					o := modify("leseb")
					o.Email = new(email)
					return o
				}),
			Entry("a suspension's first write", func() cephtap.Pick { return writes(leseb()) },
				func() op.Op {
					o := modify("leseb")
					o.Suspended = new(true)
					return o
				}),
			Entry("the list of an account's users", func() cephtap.Pick { return reads(store.AccountUsers(acct2)) },
				func() op.Op { return renamed("member") }),
			Entry("the read of an account's user", func() cephtap.Pick { return reads(store.User(meta.UserID{ID: "colleague"})) },
				func() op.Op { return renamed("member") }),
			Entry("an addition to an account's users", func() cephtap.Pick { return writes(store.AccountUsers(acct2)) },
				func() op.Op { return renamed("member") }),
			Entry("the removal of an old name from an account", leavesAccount, func() op.Op { return renamed("member") }),
			Entry("the removal of a user", func() cephtap.Pick { return writes(leseb()) },
				func() op.Op { return removeUser("leseb") }),
			Entry("the removal of a user from its account", leavesAccount, func() op.Op { return removeUser("member") }),
			Entry("the read of an account", func() cephtap.Pick { return reads(store.Account(acct2)) },
				func() op.Op { return &op.GetAccountInfo{Params: op.AccountParams{ID: acct2}} }),
			Entry("the write of a new account", func() cephtap.Pick { return writes(store.Account(acct4)) },
				func() op.Op { return &op.CreateAccount{Params: op.AccountParams{ID: acct4, Name: "fourth"}} }),
			Entry("the write of a changed account", func() cephtap.Pick { return writes(store.Account(acct3)) },
				func() op.Op { return &op.ModifyAccount{Params: op.AccountParams{ID: acct3}} }),
			Entry("the removal of an account", func() cephtap.Pick { return writes(store.Account(acct3)) },
				func() op.Op { return &op.RemoveAccount{Params: op.AccountParams{ID: acct3}} }),
			Entry("the read of a bucket op's user", func() cephtap.Pick { return reads(leseb()) },
				func() op.Op { return &op.BucketInfo{Bucket: "b", UID: meta.UserID{ID: "leseb"}} }),
			Entry("the read of the user whose buckets are listed", func() cephtap.Pick { return reads(leseb()) },
				func() op.Op { return &op.BucketInfo{UID: meta.UserID{ID: "leseb"}, UIDGiven: true} }),
			Entry("the read of the account a bucket is linked to", func() cephtap.Pick { return reads(store.Account(acct3)) },
				func() op.Op { return &op.LinkBucket{Bucket: "b", AccountID: acct3} }),
		)
		// put is the metadata section's put of the user "leseb" as info has it.
		put := func(info meta.UserInfo) func(ctx context.Context) error {
			return func(ctx context.Context) error {
				GinkgoHelper()
				info.UserID = meta.UserID{ID: "leseb"}
				doc, err := json.Marshal(meta.UserCompleteInfo{Info: info})
				Expect(err).NotTo(HaveOccurred())
				return op.PutMetadataUser(ctx, env.Users, env.Accounts, "leseb", op.MetadataEntry{Data: doc}, op.PutMetadataOptions{})
			}
		}
		remove := func(uid string) func(ctx context.Context) error {
			return func(ctx context.Context) error { return op.RemoveMetadataUser(ctx, env.Users, env.Accounts, uid) }
		}
		DescribeTable("drops it from the answer of the metadata's user section",
			func(ctx SpecContext, refused func() cephtap.Pick, act func(ctx context.Context) error, want error) {
				drops(ctx, refused, want, func() error { return act(ctx) })
			},
			Entry("a put's read of the user", func() cephtap.Pick { return reads(leseb()) }, put(meta.UserInfo{}), op.ErrUnknown),
			Entry("a put's read of the account", func() cephtap.Pick { return reads(store.Account(acct3)) }, put(meta.UserInfo{AccountID: acct3}), op.ErrUnknown),
			Entry("a put's lookup of an account by the email", func() cephtap.Pick { return reads(emailIndex()) }, put(meta.UserInfo{Email: email}), op.ErrUnknown),
			Entry("a put's lookup of a user by the email", func() cephtap.Pick { return reads(emailIndex()).Skip(1) }, put(meta.UserInfo{Email: email}), op.ErrUnknown),
			Entry("a removal's read of the user", func() cephtap.Pick { return reads(leseb()) }, remove("leseb"), op.ErrUnknown),
			Entry("a removal's list of the user's buckets", func() cephtap.Pick { return reads(store.OwnerBuckets(user("leseb"))) }, remove("leseb"), op.ErrUnknown),
			Entry("a removal's removal of the user", func() cephtap.Pick { return writes(leseb()) }, remove("leseb"), op.ErrUnknown),
			Entry("a removal's removal from the account", leavesAccount, remove("member"), op.ErrUnknown),
		)
		It("checks the caps before any user lookup, so a refused caller learns nothing", func(ctx SpecContext) {
			asked := store.Site.Record()
			noUsersCap := meta.Caps{"buckets": meta.CapAll, "user-info-without-keys": meta.CapWrite}
			info := op.NewGetUserInfo()
			info.UID = meta.UserID{ID: "admin"}
			rm := op.NewRemoveUser()
			rm.UID = meta.UserID{ID: "admin"}
			md := modify("admin")
			md.Email = new("x@example.com")
			for _, o := range []op.Op{newCreate("admin", "a@b", "AKIA", "s"), md, info, rm, op.NewListUsers()} {
				Expect(runAs(ctx, o, noUsersCap)).To(MatchError(op.ErrAccessDenied), o.Name())
				Expect(runAs(ctx, o, meta.Caps{"users": meta.CapAll &^ needs(o)})).To(MatchError(op.ErrAccessDenied), o.Name()+" with the other users bit")
			}
			Expect(asked.Ops()).To(BeEmpty())
		})
	})
})

// removeUser is the removal of the user uid.
func removeUser(uid string) *op.RemoveUser {
	o := op.NewRemoveUser()
	o.UID = meta.UserID{ID: uid}
	return o
}

// needs is the users bit an op's check_caps asks for.
func needs(o op.Op) uint32 {
	switch o.Name() {
	case "get_user_info", "list_user":
		return meta.CapRead
	}
	return meta.CapWrite
}
