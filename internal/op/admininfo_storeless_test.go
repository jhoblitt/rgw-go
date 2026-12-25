package op_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin ops", func() {
	const fsid = "75d1938b-2949-4933-8386-fb2d1449ff03"
	var env *op.Env
	BeforeEach(func() {
		env = &op.Env{Metrics: op.NopMetrics{}, ClusterID: fsid}
	})
	withCaps := func(caps meta.Caps) op.Identity {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}
	}
	It("checks the info cap and returns the fsid", storeless.Spec, func(ctx SpecContext) {
		o := op.NewGetInfo()
		r := &op.Request{Env: env, Identity: withCaps(meta.Caps{"info": meta.CapRead})}
		Expect(op.Run(ctx, o, r)).To(Succeed())
		Expect(o.ClusterID).To(Equal(fsid))
	})
	It("denies a missing cap and an anonymous identity", storeless.Spec, func(ctx SpecContext) {
		Expect(op.Run(ctx, &op.GetInfo{}, &op.Request{Env: env, Identity: withCaps(meta.Caps{"info": meta.CapWrite})})).To(MatchError(op.ErrAccessDenied))
		Expect(op.Run(ctx, &op.GetInfo{}, &op.Request{Env: env, Identity: op.Anonymous()})).To(MatchError(op.ErrAccessDenied))
	})
	It("lets an admin identity through without caps, as rgw_process_authenticated does", storeless.Spec, func(ctx SpecContext) {
		id := withCaps(nil)
		id.Admin = true
		o := &op.GetInfo{}
		Expect(op.Run(ctx, o, &op.Request{Env: env, Identity: id})).To(Succeed())
		Expect(o.ClusterID).To(Equal(fsid))
	})
	It("passes the op-mask check with a zero mask", storeless.Spec, func(ctx SpecContext) {
		id := withCaps(meta.Caps{"info": meta.CapRead})
		id.OpMask = 0
		Expect(op.Run(ctx, &op.GetInfo{}, &op.Request{Env: env, Identity: id})).To(Succeed())
	})
	It("names itself and asks for no action and no op-mask bit", storeless.Spec, func() {
		Expect((&op.GetInfo{}).Name()).To(Equal("get_info"))
		Expect((&op.GetZoneConfig{}).Name()).To(Equal("get_zone_config"))
		Expect((&op.GetInfo{}).Action()).To(Equal(policy.ActionNone))
		Expect((&op.GetInfo{}).OpMask()).To(BeZero())
	})
})

var _ = Describe("admin realm, period and ratelimit ops", func() {
	var (
		env   *op.Env
		rlAll meta.Caps
		yes   bool
	)
	BeforeEach(func(ctx SpecContext) {
		rlAll = meta.Caps{"ratelimit": meta.CapAll}
		yes = true
		env = &op.Env{Metrics: op.NopMetrics{}}
	})
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}})
	}
	ptr := func(v int64) *int64 { return &v }

	Describe("the realm and period getters", func() {
		DescribeTable("refuse a caller without zone=read before reading anything", storeless.Spec,
			func(ctx SpecContext, caps meta.Caps) {
				g := &op.GetRealm{}
				Expect(runAs(ctx, g, caps)).To(MatchError(op.ErrAccessDenied))
				Expect(g.Result).To(BeZero())
				l := &op.ListRealms{}
				Expect(runAs(ctx, l, caps)).To(MatchError(op.ErrAccessDenied))
				Expect(l.Names).To(BeNil())
				p := &op.GetPeriod{}
				Expect(runAs(ctx, p, caps)).To(MatchError(op.ErrAccessDenied))
				Expect(p.Result.ID).To(BeEmpty())
			},
			Entry("no caps", meta.Caps(nil)),
			Entry("zone=write", meta.Caps{"zone": meta.CapWrite}),
			Entry("another type", meta.Caps{"users": meta.CapAll, "ratelimit": meta.CapAll}),
		)
		It("name themselves as radosgw does", storeless.Spec, func() {
			Expect((&op.GetRealm{}).Name()).To(Equal("get_realm"))
			Expect((&op.ListRealms{}).Name()).To(Equal("list_realms"))
			Expect((&op.GetPeriod{}).Name()).To(Equal("get_period"))
			Expect((&op.GetRateLimit{}).Name()).To(Equal("get_ratelimit_info"))
			Expect((&op.SetRateLimit{}).Name()).To(Equal("put_ratelimit_info"))
		})
	})

	Describe("ratelimit", func() {
		DescribeTable("refuses a request naming no scope it serves with InvalidArgument", storeless.Spec,
			func(ctx SpecContext, o *op.GetRateLimit) {
				Expect(runAs(ctx, o, rlAll)).To(MatchError(op.ErrInvalidArgument))
			},
			Entry("no scope", &op.GetRateLimit{UID: "t$alice", Bucket: "b"}),
			Entry("bucket scope without a bucket", &op.GetRateLimit{Scope: "bucket", UID: "t$alice"}),
			Entry("user scope without a uid", &op.GetRateLimit{Scope: "user", Bucket: "b"}),
			Entry("anon scope, which only the global config has", &op.GetRateLimit{Scope: "anon"}),
			Entry("an unknown scope", &op.GetRateLimit{Scope: "group", UID: "t$alice"}),
		)
		DescribeTable("refuses a set that configures nothing with InvalidArgument, writing nothing", storeless.Spec,
			func(ctx SpecContext, o *op.SetRateLimit) {
				Expect(runAs(ctx, o, rlAll)).To(MatchError(op.ErrInvalidArgument))
			},
			Entry("no limit and no enabled", &op.SetRateLimit{Scope: "user", UID: "t$alice"}),
			Entry("negative limits alone, which radosgw ignores", &op.SetRateLimit{Scope: "user", UID: "t$alice", MaxReadOps: ptr(-1), MaxWriteOps: ptr(-5)}),
		)
		DescribeTable("refuses a caller without radosgw's cap before reading or writing anything", storeless.Spec,
			func(ctx SpecContext, caps meta.Caps, set bool) {
				var o op.Op = &op.GetRateLimit{Scope: "user", UID: "t$alice"}
				if set {
					o = &op.SetRateLimit{Scope: "user", UID: "t$alice", Enabled: &yes}
				}
				Expect(runAs(ctx, o, caps)).To(MatchError(op.ErrAccessDenied))
			},
			Entry("get without caps", meta.Caps(nil), false),
			Entry("get with ratelimit=write", meta.Caps{"ratelimit": meta.CapWrite}, false),
			Entry("get with another type", meta.Caps{"users": meta.CapAll, "zone": meta.CapAll}, false),
			Entry("set without caps", meta.Caps(nil), true),
			Entry("set with ratelimit=read", meta.Caps{"ratelimit": meta.CapRead}, true),
			Entry("set with another type", meta.Caps{"users": meta.CapAll, "buckets": meta.CapAll}, true),
		)
	})
})
