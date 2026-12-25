package op_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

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
		// The driver takes keys and emails out of its own errors, so a spec on a
		// cluster cannot see one of them get past the mask.
		DescribeTable("masks a user store's error, which can name an access key or an email, down to its S3 error", storeless.Spec,
			func(cause, want error) {
				failed := fmt.Errorf("writing users.keys/AKIASECRETHOLDER of users.email/secret.person@acme.example: %w", cause)
				Expect(failed.Error()).To(And(ContainSubstring("AKIASECRETHOLDER"), ContainSubstring("secret.person@acme.example")))
				err := op.StoreErrForTest(failed)
				Expect(err).To(MatchError(want))
				Expect(err).NotTo(MatchError(failed), "the chain is dropped, not only its text")
				for _, text := range []string{err.Error(), fmt.Sprintf("%+v", err), fmt.Sprintf("%#v", err)} {
					Expect(text).NotTo(Or(ContainSubstring("AKIASECRETHOLDER"), ContainSubstring("secret.person")))
				}
			},
			Entry("one that wraps an S3 error", op.ErrConcurrentModification, op.ErrConcurrentModification),
			Entry("one that wraps none", errors.New("rados: input/output error"), op.ErrInternalError),
			Entry("one of a context that ended", context.DeadlineExceeded, op.ErrRequestTimedOut),
		)
		// On a cluster the driver's own guard hides a route that lost the mask, so
		// these fakes fail as a store without that guard would.
		DescribeTable("masks a user or account store's error on every route that can answer one",
			func(ctx SpecContext, route func(ctx context.Context, s *failingStores) error) {
				failed := errors.New("users.keys/AKIASECRETHOLDER of users.email/secret.person@acme.example: input/output error")
				s := newFailingStores(failed)
				env.Users, env.Accounts, env.Buckets = s.users, s.accounts, s.buckets
				s.run = func(ctx context.Context, o op.Op) error {
					return runAs(ctx, o, meta.Caps{"users": meta.CapAll, "buckets": meta.CapAll, "accounts": meta.CapAll})
				}
				err := route(ctx, s)
				Expect(err).To(MatchError(op.ErrInternalError))
				Expect(err).NotTo(MatchError(failed))
				Expect(err.Error()).NotTo(Or(ContainSubstring("AKIASECRETHOLDER"), ContainSubstring("secret.person")))
			},
			Entry("a lookup by uid", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserReturns(nil, s.failed)
				return s.run(ctx, modify("leseb"))
			}),
			Entry("a lookup by email", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserByEmailReturns(nil, s.failed)
				return s.run(ctx, newCreate("new", "e@example.com", "", ""))
			}),
			Entry("a lookup by access key", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserByAccessKeyReturns(nil, s.failed)
				return s.run(ctx, newCreate("new", "", "AK", "s"))
			}),
			Entry("the list of an account's users", func(ctx context.Context, s *failingStores) error {
				s.accounts.ListAccountUsersReturns(nil, "", s.failed)
				return s.run(ctx, modify("member"))
			}),
			Entry("the read of an account's user", func(ctx context.Context, s *failingStores) error {
				s.accounts.ListAccountUsersReturns([]string{"unreadable"}, "", nil)
				return s.run(ctx, modify("member"))
			}),
			Entry("an addition to an account's users", func(ctx context.Context, s *failingStores) error {
				s.accounts.AddAccountUserReturns(s.failed)
				return s.run(ctx, modify("member"))
			}),
			Entry("the write of a user", func(ctx context.Context, s *failingStores) error {
				s.users.PutUserReturns(s.failed)
				return s.run(ctx, newCreate("new", "", "", ""))
			}),
			Entry("the removal of an old name from an account", func(ctx context.Context, s *failingStores) error {
				s.accounts.RemoveAccountUserReturns(s.failed)
				o := modify("member")
				o.DisplayName = "renamed"
				return s.run(ctx, o)
			}),
			Entry("a modify's lookup of its new email", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserByEmailReturns(nil, s.failed)
				o := modify("leseb")
				o.Email = new("e@example.com")
				return s.run(ctx, o)
			}),
			Entry("a suspension's first write", func(ctx context.Context, s *failingStores) error {
				s.users.PutUserReturnsOnCall(0, s.failed)
				o := modify("leseb")
				o.Suspended = new(true)
				return s.run(ctx, o)
			}),
			Entry("the removal of a user", func(ctx context.Context, s *failingStores) error {
				s.users.RemoveUserReturns(s.failed)
				return s.run(ctx, removeUser("leseb"))
			}),
			Entry("the removal of a user from its account", func(ctx context.Context, s *failingStores) error {
				s.accounts.RemoveAccountUserReturns(s.failed)
				return s.run(ctx, removeUser("member"))
			}),
			Entry("a new key's lookup", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserByAccessKeyReturns(nil, s.failed)
				o := modify("leseb")
				o.Key.AccessKey, o.Key.SecretKey = "AK", "s"
				return s.run(ctx, o)
			}),
			Entry("the scan for a key's holder", func(ctx context.Context, s *failingStores) error {
				s.users.FindKeyHolderReturns(meta.UserID{}, s.failed)
				o := modify("leseb")
				o.Key.AccessKey, o.Key.SecretKey = "AK", "s"
				return s.run(ctx, o)
			}),
			Entry("the read of an account", func(ctx context.Context, s *failingStores) error {
				s.accounts.GetAccountReturns(nil, s.failed)
				return s.run(ctx, &op.GetAccountInfo{Params: op.AccountParams{ID: failingAccount}})
			}),
			Entry("the write of a new account", func(ctx context.Context, s *failingStores) error {
				s.accounts.PutAccountReturns(s.failed)
				return s.run(ctx, &op.CreateAccount{Params: op.AccountParams{ID: failingAccount}})
			}),
			Entry("the write of a changed account", func(ctx context.Context, s *failingStores) error {
				s.accounts.PutAccountReturns(s.failed)
				return s.run(ctx, &op.ModifyAccount{Params: op.AccountParams{ID: failingAccount}})
			}),
			Entry("the removal of an account", func(ctx context.Context, s *failingStores) error {
				s.accounts.RemoveAccountReturns(s.failed)
				return s.run(ctx, &op.RemoveAccount{Params: op.AccountParams{ID: failingAccount}})
			}),
			Entry("the read of a bucket op's user", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserReturns(nil, s.failed)
				return s.run(ctx, &op.BucketInfo{Bucket: "b", UID: meta.UserID{ID: "leseb"}})
			}),
			Entry("the read of the user whose buckets are listed", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserReturns(nil, s.failed)
				return s.run(ctx, &op.BucketInfo{UID: meta.UserID{ID: "leseb"}, UIDGiven: true})
			}),
			Entry("the read of the account a bucket is linked to", func(ctx context.Context, s *failingStores) error {
				s.accounts.GetAccountReturns(nil, s.failed)
				return s.run(ctx, &op.LinkBucket{Bucket: "b", AccountID: failingAccount})
			}),
			Entry("a metadata put's read of the user", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserReturns(nil, s.failed)
				return s.put(ctx, meta.UserInfo{})
			}),
			Entry("a metadata put's read of the account", func(ctx context.Context, s *failingStores) error {
				s.accounts.GetAccountReturns(nil, s.failed)
				return s.put(ctx, meta.UserInfo{AccountID: failingAccount})
			}),
			Entry("a metadata put's lookup of an account by the email", func(ctx context.Context, s *failingStores) error {
				s.accounts.GetAccountByEmailReturns(nil, s.failed)
				return s.put(ctx, meta.UserInfo{Email: "e@example.com"})
			}),
			Entry("a metadata put's lookup of a user by the email", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserByEmailReturns(nil, s.failed)
				return s.put(ctx, meta.UserInfo{Email: "e@example.com"})
			}),
			Entry("a metadata removal's read of the user", func(ctx context.Context, s *failingStores) error {
				s.users.GetUserReturns(nil, s.failed)
				return op.RemoveMetadataUser(ctx, s.users, s.accounts, "leseb")
			}),
			Entry("a metadata removal's list of the user's buckets", func(ctx context.Context, s *failingStores) error {
				s.users.ListUserBucketsReturns(nil, "", false, s.failed)
				return op.RemoveMetadataUser(ctx, s.users, s.accounts, "leseb")
			}),
			Entry("a metadata removal's removal of the user", func(ctx context.Context, s *failingStores) error {
				s.users.RemoveUserReturns(s.failed)
				return op.RemoveMetadataUser(ctx, s.users, s.accounts, "leseb")
			}),
			Entry("a metadata removal's removal from the account", func(ctx context.Context, s *failingStores) error {
				s.accounts.RemoveAccountUserReturns(s.failed)
				return op.RemoveMetadataUser(ctx, s.users, s.accounts, "member")
			}),
		)
	})
})

// failingAccount is the account that failingStores holds.
const failingAccount = "RGW00000000000000001"

// failingStores are stores that hold the users "leseb" and "member", the
// second in failingAccount, whose requests a spec makes fail with failed. The
// read of the user "unreadable" always does.
type failingStores struct {
	users    *opfakes.FakeUserStore
	accounts *opfakes.FakeAccountStore
	buckets  *opfakes.FakeBucketStore
	failed   error
	run      func(ctx context.Context, o op.Op) error
}

func newFailingStores(failed error) *failingStores {
	s := &failingStores{
		users: new(opfakes.FakeUserStore), accounts: new(opfakes.FakeAccountStore), buckets: new(opfakes.FakeBucketStore),
		failed: failed,
	}
	s.users.GetUserCalls(func(_ context.Context, id meta.UserID) (*op.UserRecord, error) {
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = id, id.ID
		switch id.ID {
		case "unreadable":
			return nil, failed
		case "member":
			u.AccountID = failingAccount
		case "leseb":
		default:
			return nil, op.ErrNoSuchUser
		}
		return &op.UserRecord{Info: u, Version: meta.ObjVersion{Ver: 1, Tag: "t"}}, nil
	})
	s.users.GetUserByEmailReturns(nil, op.ErrNoSuchUser)
	s.users.GetUserByAccessKeyReturns(nil, op.ErrNoSuchUser)
	s.users.FindKeyHolderReturns(meta.UserID{}, op.ErrNoSuchUser)
	s.accounts.GetAccountReturns(&op.AccountRecord{Info: meta.AccountInfo{ID: failingAccount}}, nil)
	s.accounts.GetAccountByEmailReturns(nil, op.ErrNoSuchEntity)
	b := &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "b", ID: "b.1", Marker: "b.1"}}}
	s.buckets.GetBucketReturns(b, nil)
	s.buckets.GetBucketUncachedReturns(b, nil)
	return s
}

// put is the metadata section's put of the user "leseb" as info has it.
func (s *failingStores) put(ctx context.Context, info meta.UserInfo) error {
	GinkgoHelper()
	info.UserID = meta.UserID{ID: "leseb"}
	doc, err := json.Marshal(meta.UserCompleteInfo{Info: info})
	Expect(err).NotTo(HaveOccurred())
	return op.PutMetadataUser(ctx, s.users, s.accounts, "leseb", op.MetadataEntry{Data: doc}, op.PutMetadataOptions{})
}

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
