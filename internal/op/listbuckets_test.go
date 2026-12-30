//go:build integration

package op_test

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	clsuser "github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// bucketPages is a store that keeps how many entries each of its bucket
// listings was asked for and calls after once the listing is answered.
type bucketPages struct {
	op.UserStore
	after func()
	asked []int
}

func (p *bucketPages) ListUserBuckets(ctx context.Context, owner meta.Owner, marker string, maxEntries int) (ents []meta.BucketEnt, next string, more bool, err error) {
	ents, next, more, err = p.UserStore.ListUserBuckets(ctx, owner, marker, maxEntries)
	p.asked = append(p.asked, maxEntries)
	if p.after != nil {
		p.after()
	}
	return ents, next, more, err
}

// listing is a BucketInfo that keeps what its pages held.
type listing struct {
	*op.BucketInfo
	stats []op.BucketStatsData
	names []string
	pages int
	after func()
}

func listInfo() *listing {
	l := &listing{BucketInfo: op.NewBucketInfo()}
	l.Page = l.keep
	return l
}

func (l *listing) keep(stats []op.BucketStatsData, names []string) error {
	l.stats, l.names = append(l.stats, stats...), append(l.names, names...)
	l.pages++
	if l.after != nil {
		l.after()
	}
	return nil
}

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
		_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "d", Owner: meta.UserOwner(alice.Info.UserID)})
		Expect(err).NotTo(HaveOccurred())
		env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
		lists := &bucketPages{UserStore: store}
		env.Users = lists
		c, cancel := context.WithCancel(ctx)
		DeferCleanup(cancel)
		lists.after = func() {
			if len(lists.asked) > 3 {
				cancel()
			}
		}
		calls, err := run(c, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", "a", "b", "d"}))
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
	It("ends when the request's context does", func(ctx SpecContext) {
		env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
		c, cancel := context.WithCancel(ctx)
		DeferCleanup(cancel)
		lists := &bucketPages{UserStore: store, after: cancel}
		env.Users = lists
		calls, err := run(c, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).To(MatchError(context.Canceled))
		Expect(calls).To(Equal([]string{"begin", "a"}))
		Expect(lists.asked).To(HaveLen(2), "the second is refused")
	})
	It("ends with an empty page when what is left of the list does not decode", func(ctx SpecContext) {
		pool, ns, oid := store.OwnerBuckets(meta.UserOwner(alice.Info.UserID))
		store.Site.Edit(pool, ns, oid, func(o *cephstate.Object) { o.Omap["z"] = []byte{1} })
		env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "2"})
		calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", "a,b", ""}))
	})
	It("reads the default chunk for a chunk option below zero or past an int32", func(ctx SpecContext) {
		// With a and b, one bucket more than the default.
		pool, ns, oid := store.OwnerBuckets(meta.UserOwner(alice.Info.UserID))
		store.Site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
			entries := make([]clsuser.BucketEntry, 999)
			for i := range entries {
				name := fmt.Sprintf("n%03d", i)
				entries[i].Bucket = clsuser.Bucket{Name: name, Marker: name, BucketID: name}
			}
			clsuser.SetBucketsInfo(w, entries, true, smallMtime(), r)
		})
		for _, v := range []string{"-1", "4294967296"} {
			env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": v})
			calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
			Expect(err).NotTo(HaveOccurred(), v)
			Expect(calls).To(HaveLen(3), v)
			Expect(strings.Split(calls[1], ",")).To(HaveLen(1000), "rgw_list_buckets_max_chunk %s", v)
			Expect(calls[2]).To(Equal("n998"), v)
		}
	})
	It("begins an empty listing for a zero Limit without touching the store", func(ctx SpecContext) {
		asked := store.Site.Record()
		calls, err := run(ctx, &op.ListBuckets{Limit: 0}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin"}))
		Expect(asked.Ops()).To(BeEmpty())
	})
	It("begins an empty listing for an anonymous identity without touching the store", func(ctx SpecContext) {
		asked := store.Site.Record()
		calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: op.Anonymous()})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin"}))
		Expect(asked.Ops()).To(BeEmpty(), "radosgw skips list_buckets() for the anonymous user")
	})
	It("lists the identity's owner, the account for an account user", func(ctx SpecContext) {
		id := identity(alice)
		id.Owner = meta.AccountOwner("RGW11111111111111111")
		store.AddAccount(meta.AccountInfo{ID: "RGW11111111111111111", Name: "acct"})
		_, err := store.CreateBucket(ctx, op.CreateBucketParams{Name: "of-the-account", Owner: id.Owner})
		Expect(err).NotTo(HaveOccurred())
		calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: id})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]string{"begin", "of-the-account"}))
	})
	It("returns a failed first page before Begin and a failed later page after it", func(ctx SpecContext) {
		env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
		list := store.Site.At(store.OwnerBuckets(meta.UserOwner(alice.Info.UserID)))
		store.Site.On(cephtap.Reads, list).Refuse(cephtap.EIO)
		calls, err := run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(calls).To(BeEmpty(), "send_response_begin renders the error document")
		store.Site.On(cephtap.Reads, list).Skip(1).Refuse(cephtap.EIO)
		calls, err = run(ctx, &op.ListBuckets{Limit: -1}, &op.Request{Env: env, Identity: identity(alice)})
		Expect(err).To(MatchError(op.ErrUnknown))
		Expect(calls).To(Equal([]string{"begin", "a"}), "the response is under way when the second page fails")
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
