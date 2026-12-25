//go:build integration

package op_test

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("ListBuckets", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		env   *op.Env
		alice *op.UserRecord
	)
	BeforeEach(func(ctx SpecContext) {
		env = &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
		alice = &op.UserRecord{Info: meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}}
		store = cephsite.New(ctx, cephsite.Config{})
		env.Zone, env.Users, env.Buckets = store, store, store
		alice = store.AddUser(alice.Info)
		for _, name := range []string{"a", "b"} {
			_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: name, Owner: meta.UserOwner(alice.Info.UserID)})
			Expect(err).NotTo(HaveOccurred())
		}
		bob := store.AddUser(meta.UserInfo{UserID: meta.UserID{ID: "bob"}, OpMask: op.OpTypeAll})
		_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "c", Owner: meta.UserOwner(bob.Info.UserID)})
		Expect(err).NotTo(HaveOccurred())
	})
	identity := func(rec *op.UserRecord) op.Identity {
		return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask}
	}
	// run executes o and returns its Begin and Page calls in order: "begin",
	// then each page as its comma-joined bucket names.
	run := func(ctx context.Context, o *op.ListBuckets, r *op.Request) ([]string, error) {
		var calls []string
		o.Begin = func() error {
			calls = append(calls, "begin")
			return nil
		}
		o.Page = func(page []meta.BucketEnt) error {
			names := make([]string, 0, len(page))
			for _, b := range page {
				names = append(names, b.Bucket.Name)
			}
			calls = append(calls, strings.Join(names, ","))
			return nil
		}
		err := op.Run(ctx, o, r)
		return calls, err
	}
	It("hands the identity's own buckets to Page in name order, after Begin", func(ctx SpecContext) {
		calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", "a,b"}))
	})
	It("reads rgw_list_buckets_max_chunk buckets at a time and hands on each page as it is read", func(ctx SpecContext) {
		env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
		calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", "a", "b"}))
	})
	It("stops at a page that lists nothing, as radosgw's loop stops at an empty marker", func(ctx SpecContext) {
		env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "0"})
		calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", ""}), "a zero chunk reads nothing, and the listing ends there")
	})
	It("stops at Limit and starts after Marker", func(ctx SpecContext) {
		calls, err := run(ctx, &op.ListBuckets{Limit: 1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", "a"}))
		calls, err = run(ctx, &op.ListBuckets{Limit: -1, Marker: "a"}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", "b"}))
	})
	Describe("an admin identity", func() {
		var authz *opfakes.FakeAuthorizer
		BeforeEach(func() {
			authz = &opfakes.FakeAuthorizer{}
			env.Authz = authz
		})
		admin := func() op.Identity {
			id := identity(alice)
			id.Admin = true
			return id
		}
		It("lists past the authorizer's access denial, which VerifyPermission returns for Run to override", func(ctx SpecContext) {
			authz.VerifyUserReturns(op.ErrAccessDenied)
			calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: admin()})
			Expect(err).NotTo(HaveOccurred())
			Expect(calls).To(Equal([]string{"begin", "a,b"}))
			_, _, action := authz.VerifyUserArgsForCall(0)
			Expect(action).To(Equal(policy.S3ListAllMyBuckets))
		})
	})
})
