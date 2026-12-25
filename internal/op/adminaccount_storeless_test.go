package op_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin account ops", func() {
	const (
		id1 = "RGW00000000000000001"
		id2 = "RGW00000000000000002"
	)
	var (
		store *memstore.Store
		env   *op.Env
	)
	newEnv := func(rel denc.Release) {
		if storeless.Current() {
			store, env = nil, &op.Env{Metrics: op.NopMetrics{}}
			return
		}
		pools := meta.NewZonePlacementInfo()
		pools.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {}}
		store = memstore.New(memstore.Config{Release: rel, Params: meta.ZoneParams{
			Name: "z1", PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools},
		}})
		env = &op.Env{
			Zone: store, Users: store, Accounts: store, Buckets: store, Objects: store, Multipart: store,
			Stats: store, BucketAdmin: store, Metadata: store, Usage: store, Metrics: op.NopMetrics{},
		}
	}
	BeforeEach(func() { newEnv(denc.Squid) })
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}})
	}
	run := func(ctx context.Context, o op.Op) error {
		return runAs(ctx, o, meta.Caps{"accounts": meta.CapAll, "account": meta.CapAll})
	}

	Describe("create", func() {
		DescribeTable("refuses an account name validate_name refuses, writing nothing", storeless.Spec,
			func(ctx SpecContext, name, msg string) {
				err := run(ctx, &op.CreateAccount{Params: op.AccountParams{ID: id1, Name: name}})
				Expect(err).To(MatchError(op.ErrInvalidArgument))
				Expect(op.AsError(err).Message).To(Equal(msg))
			},
			Entry("the tenant delimiter", "a$b", "account name must not contain $"),
			Entry("the metadata delimiter", "a:b", "account name must not contain :"),
			Entry("invalid UTF-8", "a\xffb", "account name must be valid utf8"),
			Entry("a UTF-16 surrogate", "a\xed\xa0\x80", "account name must be valid utf8"),
		)
		DescribeTable("refuses an id validate_id refuses", storeless.Spec,
			func(ctx SpecContext, id, msg string) {
				err := run(ctx, &op.CreateAccount{Params: op.AccountParams{ID: id}})
				Expect(err).To(MatchError(op.ErrInvalidArgument))
				Expect(op.AsError(err).Message).To(Equal(msg))
			},
			Entry("too short", "RGW0000000000000001", "account id must be 20 bytes long"),
			Entry("another prefix", "ABC00000000000000001", "account id must start with RGW"),
			Entry("a letter in the digits", "RGW0000000000000000a", "account id must end with numeric digits"),
			Entry("a user id", "alice", "account id must be 20 bytes long"),
		)
	})

	Describe("permissions", func() {
		It("strips the store's error text, which can name the email, from what it returns", func(ctx SpecContext) {
			fake := &opfakes.FakeAccountStore{}
			fake.GetAccountByEmailReturns(nil, fmt.Errorf("reading users.email/secret.person@acme.example: %w", op.ErrInternalError))
			fake.PutAccountReturns(fmt.Errorf("writing users.email/secret.person@acme.example: %w", op.ErrInternalError))
			env.Accounts = fake
			err := run(ctx, &op.GetAccountInfo{Params: op.AccountParams{Email: "secret.person@acme.example"}})
			Expect(err).To(MatchError(op.ErrInternalError))
			Expect(err.Error()).NotTo(ContainSubstring("secret.person"))
			err = run(ctx, &op.CreateAccount{Params: op.AccountParams{ID: id1, Email: "secret.person@acme.example"}})
			Expect(err).To(MatchError(op.ErrInternalError))
			Expect(err.Error()).NotTo(ContainSubstring("secret.person"))
		})
	})
})

func accountGetOp() op.Op {
	return &op.GetAccountInfo{Params: op.AccountParams{ID: "RGW00000000000000001"}}
}

func accountRemoveOp() op.Op {
	return &op.RemoveAccount{Params: op.AccountParams{ID: "RGW00000000000000001"}}
}

func accountCreateOp() op.Op {
	return &op.CreateAccount{Params: op.AccountParams{ID: "RGW00000000000000002"}}
}

func accountModifyOp() op.Op {
	return &op.ModifyAccount{Params: op.AccountParams{ID: "RGW00000000000000001", MaxUsers: new(int32(2))}}
}
