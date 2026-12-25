package op_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin user ops", func() {
	var env *op.Env
	BeforeEach(func() { env = &op.Env{Metrics: op.NopMetrics{}} })
	identity := func(caps meta.Caps) op.Identity {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}
	}
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		return op.Run(ctx, o, &op.Request{Env: env, Identity: identity(caps)})
	}
	newCreate := func(uid, email, accessKey, secret string) *op.CreateUser {
		o := op.NewCreateUser()
		o.UID = meta.UserID{ID: uid}
		o.DisplayName = "This is " + uid
		o.Email = email
		o.Key.AccessKey, o.Key.SecretKey = accessKey, secret
		o.Key.GenerateKey = true
		return o
	}
	modify := func(uid string) *op.ModifyUser {
		m := op.NewModifyUser()
		m.UID = meta.UserID{ID: uid}
		return m
	}
	Describe("security", func() {
		It("checks the caps before any user lookup, so a refused caller learns nothing", storeless.Spec, func(ctx SpecContext) {
			users := new(opfakes.FakeUserStore)
			env.Users = users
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
			Expect(users.Invocations()).To(BeEmpty())
		})
	})
})

// needs is the users bit an op's check_caps asks for.
func needs(o op.Op) uint32 {
	switch o.Name() {
	case "get_user_info", "list_user":
		return meta.CapRead
	}
	return meta.CapWrite
}
