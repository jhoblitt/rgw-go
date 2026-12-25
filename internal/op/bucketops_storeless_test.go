package op_test

import (
	"context"
	"errors"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// messageOf is the message an op error carries.
func messageOf(err error) string {
	e, ok := errors.AsType[*op.Error](err)
	if !ok {
		return ""
	}
	return e.Message
}

var _ = Describe("bucket ops", func() {
	const (
		zgID    = "zg-1"
		apiName = "ceph-objectstore"
	)
	var (
		env  *op.Env
		zone *opfakes.FakeZoneInfo
		bob  *op.UserRecord
	)
	zonegroup := func() meta.ZoneGroup {
		return meta.ZoneGroup{
			ID: zgID, Name: apiName, APIName: apiName, IsMaster: true,
			DefaultPlacement: meta.PlacementRule{Name: "default-placement"},
			PlacementTargets: map[string]meta.ZoneGroupPlacementTarget{
				"default-placement": {Name: "default-placement", StorageClasses: []string{meta.StorageClassStandard}},
				"fast":              {Name: "fast", StorageClasses: []string{meta.StorageClassStandard}},
				"tagged":            {Name: "tagged", Tags: []string{"gold"}, StorageClasses: []string{meta.StorageClassStandard}},
				"nowhere":           {Name: "nowhere", StorageClasses: []string{meta.StorageClassStandard}},
			},
		}
	}
	BeforeEach(func() {
		f := newFakeFixture()
		zone = f.fakeZone()
		zone.ZoneGroupReturns(zonegroup())
		env, bob = f.env, &op.UserRecord{Info: *f.bob.User}
	})
	identity := func(rec *op.UserRecord) op.Identity {
		return op.Identity{User: &rec.Info, Owner: meta.UserOwner(rec.Info.UserID), OpMask: rec.Info.OpMask}
	}
	request := func(who *op.UserRecord, bucket string) *op.Request {
		return &op.Request{Env: env, Bucket: bucket, Identity: identity(who)}
	}
	policyOf := func(who *op.UserRecord) acl.Policy {
		return acl.DefaultPolicy(meta.UserOwner(who.Info.UserID), who.Info.DisplayName)
	}
	create := func(ctx context.Context, who *op.UserRecord, bucket string, edit ...func(*op.CreateBucket)) (*op.CreateBucket, *op.Request, error) {
		o := &op.CreateBucket{ACL: policyOf(who)}
		for _, e := range edit {
			e(o)
		}
		r := request(who, bucket)
		return o, r, op.Run(ctx, o, r)
	}

	Describe("CreateBucket", func() {
		It("is radosgw's create_bucket, a write authorized as s3:CreateBucket", storeless.Spec, func() {
			o := &op.CreateBucket{}
			Expect(o.Name()).To(Equal("create_bucket"))
			Expect(o.Action()).To(Equal(policy.S3CreateBucket))
			Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
		})
		Describe("the placement", func() {
			It("is ZonegroupDefaultPlacementMisconfiguration when no default names one", func(ctx SpecContext) {
				zg := zonegroup()
				zg.DefaultPlacement = meta.PlacementRule{}
				zone.ZoneGroupReturns(zg)
				_, _, err := create(ctx, bob, "plain")
				Expect(err).To(MatchError(op.ErrZonegroupPlacementMisconfig), "rgw_op.cc:3430-3434")
			})
		})
		Describe("the owner's bucket limit", func() {
			It("pages the owner's buckets rgw_list_buckets_max_chunk at a time, at least the limit", func(ctx SpecContext) {
				users := &opfakes.FakeUserStore{}
				users.ListUserBucketsReturnsOnCall(0, []meta.BucketEnt{{}}, "m", true, nil)
				users.ListUserBucketsReturnsOnCall(1, nil, "", false, nil)
				buckets := &opfakes.FakeBucketStore{}
				buckets.GetBucketReturns(nil, op.ErrNoSuchBucket)
				buckets.CreateBucketReturns(&op.BucketRecord{}, nil)
				env.Users, env.Buckets = users, buckets
				env.Conf = cephconf.NewOptions(cephconf.MapGetter{"rgw_list_buckets_max_chunk": "1"})
				bob.Info.MaxBuckets = 3
				_, _, err := create(ctx, bob, "plain")
				Expect(err).NotTo(HaveOccurred())
				Expect(users.ListUserBucketsCallCount()).To(Equal(2))
				_, _, marker, n := users.ListUserBucketsArgsForCall(0)
				Expect([]any{marker, n}).To(Equal([]any{"", 3}), "max(chunk, remaining), rgw_op.cc:3198")
				_, _, marker, n = users.ListUserBucketsArgsForCall(1)
				Expect([]any{marker, n}).To(Equal([]any{"m", 2}))
			})
		})
	})

	Describe("DeleteBucket", func() {
		It("answers success when the store lost an entry-point race", func(ctx SpecContext) {
			buckets := &opfakes.FakeBucketStore{}
			buckets.GetBucketReturns(&op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "plain"}, Owner: meta.UserOwner(bob.Info.UserID)}}, nil)
			buckets.DeleteBucketAuthorizedReturns(op.ErrConcurrentModification)
			env.Buckets = buckets
			Expect(op.Run(ctx, &op.DeleteBucket{}, request(bob, "plain"))).To(Succeed(), "rgw_op.cc:3792-3797")
		})
	})

	Describe("GetBucketLocation", func() {
		It("is radosgw's get_bucket_location, a read authorized as s3:GetBucketLocation", storeless.Spec, func() {
			o := &op.GetBucketLocation{}
			Expect(o.Name()).To(Equal("get_bucket_location"))
			Expect(o.Action()).To(Equal(policy.S3GetBucketLocation))
			Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		})
	})
})
