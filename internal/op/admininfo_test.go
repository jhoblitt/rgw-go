//go:build integration

package op_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// optsUsers records the options of each user write.
type optsUsers struct {
	op.UserStore
	opts *[]op.PutUserOptions
}

func (u optsUsers) PutUser(ctx context.Context, rec *op.UserRecord, opts op.PutUserOptions) error {
	*u.opts = append(*u.opts, opts)
	return u.UserStore.PutUser(ctx, rec, opts)
}

var _ = Describe("admin ops", cephtest.CheckCluster, func() {
	const fsid = "75d1938b-2949-4933-8386-fb2d1449ff03"
	var (
		store *cephsite.Store
		env   *op.Env
	)
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{Params: meta.ZoneParams{Name: "z1"}})
		env = &op.Env{Metrics: op.NopMetrics{}, ClusterID: fsid, Zone: store, Usage: store}
	})
	withCaps := func(caps meta.Caps) op.Identity {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}
	}
	It("reads the zone params under zone=read", func(ctx SpecContext) {
		o := op.NewGetZoneConfig()
		r := &op.Request{Env: env, Identity: withCaps(meta.Caps{"zone": meta.CapAll})}
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(o.Params.Name).To(Equal("z1"))
		Expect(op.Run(ctx, op.NewGetZoneConfig(), &op.Request{Env: env, Identity: withCaps(meta.Caps{"info": meta.CapRead})})).To(MatchError(op.ErrAccessDenied))
	})
	It("logs no usage: radosgw registers the admin API without set_logging", func(ctx SpecContext) {
		r := &op.Request{Env: env, Identity: withCaps(meta.Caps{"info": meta.CapRead, "zone": meta.CapRead})}
		Expect(op.Run(ctx, &op.GetInfo{}, r)).To(Succeed())
		Expect(op.Run(ctx, &op.GetZoneConfig{}, r)).To(Succeed())
		Expect(store.Usage()).To(BeEmpty())
	})
})

var _ = Describe("admin realm, period and ratelimit ops", cephtest.CheckCluster, func() {
	var (
		store    *cephsite.Store
		env      *op.Env
		realm    meta.Realm
		zoneRead meta.Caps
		rlAll    meta.Caps
		yes      bool
	)
	BeforeEach(func(ctx SpecContext) {
		zoneRead = meta.Caps{"zone": meta.CapRead}
		rlAll = meta.Caps{"ratelimit": meta.CapAll}
		yes = true
		realm = meta.Realm{ID: "R", Name: "r1", CurrentPeriod: "P", Epoch: 2}
		period := meta.NewPeriod()
		period.ID, period.Epoch, period.RealmID = "P", 1, "R"
		store = cephsite.New(ctx, cephsite.Config{Params: meta.ZoneParams{Name: "z1"}, Realm: realm, Period: period})
		period.Epoch = 2
		store.AddPeriod(period)
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{Tenant: "t", ID: "alice"}
		store.AddUser(info)
		_, err := store.CreateBucket(ctx, op.CreateBucketParams{
			Tenant: "t", Name: "b", Owner: meta.UserOwner(info.UserID), Placement: meta.PlacementRule{Name: "default-placement"},
		})
		Expect(err).NotTo(HaveOccurred())
		env = &op.Env{Zone: store, Users: store, Buckets: store, Realms: store, Metrics: op.NopMetrics{}}
	})
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}})
	}
	attrOf := func(ctx context.Context, user bool) []byte {
		GinkgoHelper()
		if user {
			rec, err := store.GetUser(ctx, meta.UserID{Tenant: "t", ID: "alice"})
			Expect(err).NotTo(HaveOccurred())
			return rec.Attrs[meta.AttrRateLimit]
		}
		rec, err := store.GetBucket(ctx, "t", "b")
		Expect(err).NotTo(HaveOccurred())
		return rec.Attrs[meta.AttrRateLimit]
	}
	encoded := func(l meta.RateLimitInfo) []byte {
		e := denc.NewEncoder()
		l.Encode(e, denc.Squid)
		return e.Bytes()
	}
	ptr := func(v int64) *int64 { return &v }

	Describe("the realm and period getters", func() {
		It("read the realm by name, id or default, the realm list, and a period", func(ctx SpecContext) {
			for _, o := range []*op.GetRealm{{RealmName: "r1"}, {ID: "R"}, {}} {
				Expect(runAs(ctx, o, zoneRead)).To(Succeed())
				Expect(o.Result).To(Equal(realm))
			}
			l := &op.ListRealms{}
			Expect(runAs(ctx, l, zoneRead)).To(Succeed())
			Expect(l.DefaultID).To(Equal("R"))
			Expect(l.Names).To(Equal([]string{"r1"}))
			p := &op.GetPeriod{}
			Expect(runAs(ctx, p, zoneRead)).To(Succeed())
			Expect(p.Result.Epoch).To(BeEquivalentTo(2), "the default realm's current period at its latest epoch")
			p = &op.GetPeriod{RealmID: "R", PeriodID: "P", Epoch: 1}
			Expect(runAs(ctx, p, zoneRead)).To(Succeed())
			Expect(p.Result.Epoch).To(BeEquivalentTo(1))
		})
		It("answer NoSuchKey for what the store lacks", func(ctx SpecContext) {
			Expect(runAs(ctx, &op.GetRealm{RealmName: "nosuch"}, zoneRead)).To(MatchError(op.ErrNoSuchKey))
			Expect(runAs(ctx, &op.GetPeriod{PeriodID: "P", Epoch: 9}, zoneRead)).To(MatchError(op.ErrNoSuchKey))
		})
	})

	Describe("ratelimit", func() {
		It("reads the global config whatever the scope, the zero config when there is none", func(ctx SpecContext) {
			o := &op.GetRateLimit{Scope: "bucket", Bucket: "b", Tenant: "t", Global: true}
			Expect(runAs(ctx, o, rlAll)).To(Succeed())
			Expect(o.Period).To(BeZero())
		})
		It("reads the zero limit for a user or bucket with no ratelimit attr", func(ctx SpecContext) {
			o := &op.GetRateLimit{Scope: "user", UID: "t$alice"}
			Expect(runAs(ctx, o, rlAll)).To(Succeed())
			Expect(o.Result).To(BeZero())
		})
		It("sets then reads a user's limits, keeping the limits it is not given", func(ctx SpecContext) {
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "user", UID: "t$alice", MaxReadOps: ptr(5), MaxWriteBytes: ptr(7)}, rlAll)).To(Succeed())
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "user", UID: "t$alice", MaxReadOps: ptr(-1), MaxWriteOps: ptr(0), Enabled: &yes}, rlAll)).To(Succeed())
			want := meta.RateLimitInfo{MaxReadOps: 5, MaxWriteBytes: 7, Enabled: true}
			Expect(attrOf(ctx, true)).To(Equal(encoded(want)), "version 1, as Squid and Tentacle write it")
			o := &op.GetRateLimit{Scope: "user", UID: "t$alice"}
			Expect(runAs(ctx, o, meta.Caps{"ratelimit": meta.CapRead})).To(Succeed())
			Expect(o.Result).To(Equal(want))
			Expect(attrOf(ctx, false)).To(BeNil(), "the bucket is untouched")
		})
		It("sets then reads a bucket's limits", func(ctx SpecContext) {
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "bucket", Bucket: "b", Tenant: "t", MaxReadOps: ptr(1), MaxWriteOps: ptr(2), MaxReadBytes: ptr(3), MaxWriteBytes: ptr(4), Enabled: &yes}, rlAll)).To(Succeed())
			want := meta.RateLimitInfo{MaxReadOps: 1, MaxWriteOps: 2, MaxReadBytes: 3, MaxWriteBytes: 4, Enabled: true}
			Expect(attrOf(ctx, false)).To(Equal(encoded(want)))
			o := &op.GetRateLimit{Scope: "bucket", Bucket: "b", Tenant: "t"}
			Expect(runAs(ctx, o, rlAll)).To(Succeed())
			Expect(o.Result).To(Equal(want))
			Expect(attrOf(ctx, true)).To(BeNil(), "the user is untouched")
		})
		DescribeTable("sets each global scope in the realm's period config alone",
			func(ctx SpecContext, scope string, pick func(meta.PeriodConfig) meta.RateLimitInfo) {
				Expect(runAs(ctx, &op.SetRateLimit{Scope: scope, Global: true, MaxReadOps: ptr(2)}, rlAll)).To(Succeed())
				cfg, err := store.GetPeriodConfig(ctx, "R")
				Expect(err).NotTo(HaveOccurred())
				Expect(pick(cfg)).To(Equal(meta.RateLimitInfo{MaxReadOps: 2}))
				Expect(cfg.BucketRateLimit.MaxReadOps+cfg.UserRateLimit.MaxReadOps+cfg.AnonRateLimit.MaxReadOps).To(BeEquivalentTo(2), "one scope set")
				o := &op.GetRateLimit{Global: true}
				Expect(runAs(ctx, o, rlAll)).To(Succeed())
				Expect(o.Period).To(Equal(cfg))
			},
			Entry("bucket", "bucket", func(c meta.PeriodConfig) meta.RateLimitInfo { return c.BucketRateLimit }),
			Entry("anon", "anon", func(c meta.PeriodConfig) meta.RateLimitInfo { return c.AnonRateLimit }),
			Entry("user", "user", func(c meta.PeriodConfig) meta.RateLimitInfo { return c.UserRateLimit }),
		)
		It("refuses an unknown global scope with InvalidArgument and writes nothing", func(ctx SpecContext) {
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "group", Global: true, MaxReadOps: ptr(2)}, rlAll)).To(MatchError(op.ErrInvalidArgument))
			_, err := store.GetPeriodConfig(ctx, "R")
			Expect(err).To(MatchError(op.ErrNotFound))
		})
		It("answers NoSuchKey, radosgw's -ENOENT, for a missing user or bucket", func(ctx SpecContext) {
			Expect(runAs(ctx, &op.GetRateLimit{Scope: "user", UID: "nosuch"}, rlAll)).To(MatchError(op.ErrNoSuchKey))
			Expect(runAs(ctx, &op.GetRateLimit{Scope: "bucket", Bucket: "nosuch"}, rlAll)).To(MatchError(op.ErrNoSuchKey))
			Expect(runAs(ctx, &op.GetRateLimit{Scope: "bucket", Bucket: "b"}, rlAll)).To(MatchError(op.ErrNoSuchKey), "the bucket is t's, and tenant names no tenant")
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "user", UID: "alice", Enabled: &yes}, rlAll)).To(MatchError(op.ErrNoSuchKey))
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "bucket", Bucket: "nosuch", Enabled: &yes}, rlAll)).To(MatchError(op.ErrNoSuchKey))
		})
		It("answers UnknownError, radosgw's -EIO, for a ratelimit attr that does not decode", func(ctx SpecContext) {
			rec, err := store.GetUser(ctx, meta.UserID{Tenant: "t", ID: "alice"})
			Expect(err).NotTo(HaveOccurred())
			rec.Attrs = map[string][]byte{meta.AttrRateLimit: {1}}
			Expect(store.PutUser(ctx, rec, op.PutUserOptions{})).To(Succeed())
			Expect(runAs(ctx, &op.GetRateLimit{Scope: "user", UID: "t$alice"}, rlAll)).To(MatchError(op.ErrUnknown))
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "user", UID: "t$alice", Enabled: &yes}, rlAll)).To(MatchError(op.ErrUnknown))
			Expect(attrOf(ctx, true)).To(Equal([]byte{1}), "nothing written")
		})
		It("writes the user as every user write does: its account entry restored, its groups kept, the email rule applied", func(ctx SpecContext) {
			const acct = "RGW00000000000000001"
			store.AddAccount(meta.AccountInfo{ID: acct, Name: "acme"})
			info := meta.NewUserInfo()
			info.UserID, info.DisplayName, info.AccountID = meta.UserID{ID: "member"}, "Member", acct
			info.GroupIDs = []string{"g1"}
			store.AddUser(info)
			Expect(store.AddAccountUser(ctx, acct, info)).To(Succeed())
			Expect(store.RemoveAccountUser(ctx, acct, "Member")).To(Succeed(), "an entry a stopped write left missing")
			env.Accounts = store
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_user_unique_email": "false"})
			var writes []op.PutUserOptions
			env.Users = optsUsers{UserStore: store, opts: &writes}
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "user", UID: "member", Enabled: &yes}, rlAll)).To(Succeed())
			ids, _, err := store.ListAccountUsers(ctx, acct, "", 1000)
			Expect(err).NotTo(HaveOccurred())
			Expect(ids).To(ConsistOf("member"), "store_user with no old_info links the account again")
			rec, err := store.GetUser(ctx, meta.UserID{ID: "member"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.AccountID).To(Equal(acct))
			Expect(rec.Info.GroupIDs).To(Equal([]string{"g1"}))
			Expect(rec.Attrs).To(HaveKey(meta.AttrRateLimit))
			Expect(writes).To(HaveLen(1))
			Expect(writes[0].SharedEmail).To(BeTrue(), "rgw_user_unique_email is off")
			Expect(writes[0].IfVersion).NotTo(BeNil())
		})
		It("loses a race with another user write as radosgw's versioned write does, keeping that write", func(ctx SpecContext) {
			store.Site.On(cephtap.Writes, store.Site.At(store.User(meta.UserID{Tenant: "t", ID: "alice"}))).Before(func(ctx context.Context, _ cephtap.Op) {
				rec, err := store.GetUser(ctx, meta.UserID{Tenant: "t", ID: "alice"})
				Expect(err).NotTo(HaveOccurred())
				rec.Info.DisplayName = "raced"
				Expect(store.PutUser(ctx, rec, op.PutUserOptions{IfVersion: &rec.Version})).To(Succeed())
			}).Send()
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "user", UID: "t$alice", Enabled: &yes}, rlAll)).To(MatchError(op.ErrConcurrentModification))
			rec, err := store.GetUser(ctx, meta.UserID{Tenant: "t", ID: "alice"})
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Info.DisplayName).To(Equal("raced"))
			Expect(rec.Attrs).NotTo(HaveKey(meta.AttrRateLimit))
		})
		It("loses a race with another bucket write as radosgw's versioned write does, keeping that write", func(ctx SpecContext) {
			b, err := store.GetBucket(ctx, "t", "b")
			Expect(err).NotTo(HaveOccurred())
			store.Site.On(cephtap.Writes, store.Site.At(store.Instance(b.Info.Bucket))).Before(func(ctx context.Context, _ cephtap.Op) {
				rec, rerr := store.GetBucket(ctx, "t", "b")
				Expect(rerr).NotTo(HaveOccurred())
				Expect(store.PutBucketAttrs(ctx, rec, map[string][]byte{"user.rgw.raced": []byte("x")}, nil)).To(Succeed())
			}).Send()
			Expect(runAs(ctx, &op.SetRateLimit{Scope: "bucket", Bucket: "b", Tenant: "t", Enabled: &yes}, rlAll)).To(MatchError(op.ErrConcurrentModification))
			rec, err := store.GetBucket(ctx, "t", "b")
			Expect(err).NotTo(HaveOccurred())
			Expect(rec.Attrs).To(HaveKeyWithValue("user.rgw.raced", []byte("x")))
			Expect(rec.Attrs).NotTo(HaveKey(meta.AttrRateLimit))
		})
	})
})
