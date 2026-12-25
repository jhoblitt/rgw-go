package op_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin user key, subuser, caps and quota ops", func() {
	var env *op.Env
	BeforeEach(func() {
		env = &op.Env{Metrics: op.NopMetrics{}}
	})
	request := func(caps meta.Caps) *op.Request {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return &op.Request{Env: env, Header: http.Header{}, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}}
	}
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error { return op.Run(ctx, o, request(caps)) }

	Describe("security", func() {
		ops := func() []op.Op {
			uid := meta.UserID{ID: "admin"}
			k := op.NewCreateKey()
			k.UID, k.Key.AccessKey, k.Key.GenerateKey = uid, "AKIA", true
			rk := op.NewRemoveKey()
			rk.UID, rk.Key.AccessKey = uid, "AKIA"
			cs := op.NewCreateSubuser()
			cs.UID, cs.Subuser = uid, "s"
			cs.Key.Type, cs.Key.AccessKey = op.KeyTypeS3, "AKIA"
			ms := op.NewModifySubuser()
			ms.UID, ms.Subuser = uid, "s"
			rs := op.NewRemoveSubuser()
			rs.UID, rs.Subuser = uid, "s"
			ac := op.NewAddCaps()
			ac.UID, ac.Caps = uid, "users=*"
			rc := op.NewRemoveCaps()
			rc.UID, rc.Caps = uid, "users=*"
			gq := op.NewGetUserQuota()
			gq.UID = uid
			sq := op.NewSetUserQuota()
			sq.UID, sq.QuotaType = uid, "user"
			return []op.Op{k, rk, cs, ms, rs, ac, rc, gq, sq}
		}
		It("checks the caps before any user lookup, so a refused caller learns nothing", storeless.Spec, func(ctx SpecContext) {
			users := new(opfakes.FakeUserStore)
			env.Users = users
			for _, o := range ops() {
				Expect(runAs(ctx, o, meta.Caps{"buckets": meta.CapAll, "user-info-without-keys": meta.CapAll})).
					To(MatchError(op.ErrAccessDenied), o.Name())
				other := meta.CapRead
				if o.Name() == "get_quota_info" {
					other = meta.CapWrite
				}
				Expect(runAs(ctx, o, meta.Caps{"users": other})).To(MatchError(op.ErrAccessDenied), o.Name()+" with the other users bit")
			}
			Expect(users.Invocations()).To(BeEmpty())
		})
	})
})
