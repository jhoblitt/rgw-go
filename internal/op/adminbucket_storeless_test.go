package op_test

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin bucket ops", func() {
	const acct = "RGW00000000000000001"
	var env *op.Env
	uid := func(id string) meta.UserID { return meta.UserID{ID: id} }
	BeforeEach(func() { env = &op.Env{Metrics: op.NopMetrics{}} })
	runAs := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = uid("admin")
		u.Caps = caps
		return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}})
	}
	run := func(ctx context.Context, o op.Op) error {
		return runAs(ctx, o, meta.Caps{"buckets": meta.CapAll})
	}
	runBody := func(ctx context.Context, o op.Op, body string) error {
		caps := meta.Caps{"buckets": meta.CapAll}
		u := meta.NewUserInfo()
		u.UserID = uid("admin")
		r := &op.Request{
			Env: env, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps},
			Body: strings.NewReader(body), ContentLength: int64(len(body)),
		}
		return op.Run(ctx, o, r)
	}

	Describe("info", func() {
		It("answers a failed listing with its error", storeless.Spec, func(ctx SpecContext) {
			md := new(opfakes.FakeMetadataStore)
			md.ListReturns(nil, "", false, op.ErrNotImplemented)
			env.Metadata = md
			Expect(run(ctx, op.NewBucketInfo())).To(MatchError(op.ErrNotImplemented))
		})
	})

	Describe("link by bucket id", func() {
		// byID links "test" by its id over fakes that hold it alone, whose
		// listing of the bucket section is stub's, and says whether anything was
		// written.
		byID := func(ctx context.Context, stub func(*opfakes.FakeMetadataStore)) error {
			GinkgoHelper()
			rec := &op.BucketRecord{Info: meta.BucketInfo{
				Bucket: meta.BucketID{Name: "test", ID: "test.1", Marker: "test.1"}, Owner: meta.UserOwner(uid("admin")),
			}}
			buckets, users := new(opfakes.FakeBucketStore), new(opfakes.FakeUserStore)
			buckets.GetBucketReturns(rec, nil)
			buckets.GetBucketUncachedReturns(rec, nil)
			buckets.GetBucketInstanceUncachedReturns(rec, nil)
			users.GetUserCalls(func(_ context.Context, id meta.UserID) (*op.UserRecord, error) {
				return &op.UserRecord{Info: meta.UserInfo{UserID: id, DisplayName: id.ID}}, nil
			})
			md, admin := new(opfakes.FakeMetadataStore), new(opfakes.FakeBucketAdminStore)
			stub(md)
			env.Buckets, env.Users, env.Metadata, env.BucketAdmin = buckets, users, md, admin
			l := op.NewLinkBucket()
			l.UID, l.Bucket, l.BucketID = uid("test-user2"), "test", rec.Info.Bucket.ID
			err := run(ctx, l)
			Expect(md.ListCallCount()).To(Equal(1))
			Expect(admin.Invocations()).To(BeEmpty(), "nothing linked")
			return err
		}
		DescribeTable("refuses rather than link blind",
			func(ctx context.Context, listErr, want error) {
				Expect(byID(ctx, func(md *opfakes.FakeMetadataStore) { md.ListReturns(nil, "", false, listErr) })).To(MatchError(want))
			},
			Entry("a listing that answers an op error of the store's own, passed through unchanged", storeless.Spec, op.ErrNotImplemented, op.ErrNotImplemented),
		)
		DescribeTable("refuses a listing it cannot finish",
			func(ctx context.Context, stub func(*opfakes.FakeMetadataStore), want error) {
				Expect(byID(ctx, stub)).To(MatchError(want))
			},
			Entry("a section the store reports missing", storeless.Spec, func(md *opfakes.FakeMetadataStore) {
				md.ListReturns(nil, "", false, op.ErrNotFound)
			}, op.ErrNotFound),
			Entry("a page that makes no progress", storeless.Spec, func(md *opfakes.FakeMetadataStore) {
				md.ListReturns([]string{"test"}, "", true, nil)
			}, op.ErrInternalError),
		)
	})

	It("answers an S3 DeleteBucket that lost its entry point after claiming the bucket with 409", storeless.Spec, func(ctx SpecContext) {
		rec := &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "test"}}}
		buckets := new(opfakes.FakeBucketStore)
		buckets.DeleteBucketAuthorizedReturns(op.ErrRemovalRaced)
		env.Buckets = buckets
		r := &op.Request{Env: env, BucketRec: rec}
		Expect((&op.DeleteBucket{}).Execute(ctx, r)).To(MatchError(op.ErrConcurrentModification), "the bucket stays, so not success")
	})
	It("answers an S3 DeleteBucket the store refuses for an unfinished rename with 409", storeless.Spec, func(ctx SpecContext) {
		rec := &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "test"}}}
		buckets := new(opfakes.FakeBucketStore)
		buckets.DeleteBucketAuthorizedReturns(op.ErrRenamePending)
		env.Buckets = buckets
		r := &op.Request{Env: env, BucketRec: rec}
		Expect((&op.DeleteBucket{}).Execute(ctx, r)).To(MatchError(op.ErrConcurrentModification), "not the lost race taken as success")
	})

	It("answers an S3 DeleteBucket of a bucket another name loads with 409", storeless.Spec, func(ctx SpecContext) {
		rec := &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "test"}}}
		buckets := new(opfakes.FakeBucketStore)
		buckets.DeleteBucketAuthorizedReturns(op.ErrNamedElsewhere)
		env.Buckets = buckets
		r := &op.Request{Env: env, BucketRec: rec}
		Expect((&op.DeleteBucket{}).Execute(ctx, r)).To(MatchError(op.ErrConcurrentModification), "not the lost race taken as success")
	})

	Describe("quota", func() {
		setQuota := func(params op.QuotaParams) *op.SetBucketQuota {
			q := op.NewSetBucketQuota()
			q.UID, q.UIDGiven = uid("admin"), true
			q.Bucket, q.BucketGiven = "test", true
			q.Params = params
			return q
		}
		DescribeTable("refuses a size that would lift the limit, storing nothing",
			func(ctx context.Context, params op.QuotaParams, body string) {
				Expect(runBody(ctx, setQuota(params), body)).To(MatchError(op.ErrInvalidArgument)) // refused before the bucket is read
			},
			Entry("a body with a negative size", storeless.Spec, op.QuotaParams{}, `{"max_size":-5}`),
			Entry("a body that is not JSON", storeless.Spec, op.QuotaParams{}, `nope`),
		)
	})

	Describe("security", func() {
		It("checks the caps before any lookup, so a refused caller learns nothing", storeless.Spec, func(ctx SpecContext) {
			buckets := new(opfakes.FakeBucketStore)
			users := new(opfakes.FakeUserStore)
			admin := new(opfakes.FakeBucketAdminStore)
			objs := new(opfakes.FakeObjectStore)
			md := new(opfakes.FakeMetadataStore)
			accounts := new(opfakes.FakeAccountStore)
			env.Buckets, env.Users, env.BucketAdmin, env.Objects, env.Metadata, env.Accounts = buckets, users, admin, objs, md, accounts
			info := op.NewBucketInfo()
			info.Bucket = "test"
			list := op.NewBucketInfo()
			link := op.NewLinkBucket()
			link.UID, link.Bucket = uid("test-user1"), "test"
			acctLink := op.NewLinkBucket()
			acctLink.AccountID, acctLink.Bucket = acct, "test"
			unlink := op.NewUnlinkBucket()
			unlink.UID, unlink.Bucket = uid("admin"), "test"
			rm := op.NewRemoveBucketAdmin()
			rm.Bucket, rm.PurgeObjects = "test", true
			q := op.NewSetBucketQuota()
			q.UID, q.UIDGiven, q.Bucket, q.BucketGiven = uid("admin"), true, "test", true
			q.Params.MaxObjects = new(int64(1))
			pol := op.NewGetBucketPolicyAdmin()
			pol.Bucket, pol.Object = "test", "k"
			obj := op.NewRemoveObjectAdmin()
			obj.Bucket, obj.Object = "test", "k"
			for _, o := range []op.Op{info, list, link, acctLink, unlink, rm, q, pol, obj} {
				Expect(runAs(ctx, o, meta.Caps{"users": meta.CapAll, "metadata": meta.CapAll})).To(MatchError(op.ErrAccessDenied), o.Name())
				need := meta.CapWrite
				if o.Name() == "get_bucket_info" || o.Name() == "get_policy" {
					need = meta.CapRead
				}
				Expect(runAs(ctx, o, meta.Caps{"buckets": meta.CapAll &^ need})).To(MatchError(op.ErrAccessDenied), o.Name()+" with the other buckets bit")
			}
			Expect(buckets.Invocations()).To(BeEmpty())
			Expect(users.Invocations()).To(BeEmpty())
			Expect(admin.Invocations()).To(BeEmpty())
			Expect(objs.Invocations()).To(BeEmpty())
			Expect(md.Invocations()).To(BeEmpty())
			Expect(accounts.Invocations()).To(BeEmpty())
		})
	})
})
