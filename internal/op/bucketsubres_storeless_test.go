package op_test

import (
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket subresource ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketACL", &op.GetBucketACL{}, "get_acls", policy.S3GetBucketAcl, op.OpTypeRead),
		Entry("PutBucketACL", &op.PutBucketACL{}, "put_acls", policy.S3PutBucketAcl, op.OpTypeWrite),
		Entry("GetBucketPolicy", &op.GetBucketPolicy{}, "get_bucket_policy", policy.S3GetBucketPolicy, op.OpTypeRead),
		Entry("PutBucketPolicy", &op.PutBucketPolicy{}, "put_bucket_policy", policy.S3PutBucketPolicy, op.OpTypeWrite),
		Entry("DeleteBucketPolicy, a write", &op.DeleteBucketPolicy{}, "delete_bucket_policy", policy.S3DeleteBucketPolicy, op.OpTypeWrite),
		Entry("GetBucketTagging", &op.GetBucketTagging{}, "get_bucket_tags", policy.S3GetBucketTagging, op.OpTypeRead),
		Entry("PutBucketTagging", &op.PutBucketTagging{}, "put_bucket_tags", policy.S3PutBucketTagging, op.OpTypeWrite),
		Entry("DeleteBucketTagging, a delete authorized as s3:PutBucketTagging", &op.DeleteBucketTagging{}, "delete_bucket_tags", policy.S3PutBucketTagging, op.OpTypeDelete),
	)
	Describe("RetryRacedBucketWrite", func() {
		var (
			f       *writeFixture
			buckets *opfakes.FakeBucketStore
		)
		// plain is the bucket as a request loads it.
		plain := func() *op.BucketRecord {
			return &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "plain", Marker: "m1", ID: "m1"}, Owner: f.alice.Owner}}
		}
		BeforeEach(func() {
			f = newWriteUsers()
			buckets = &opfakes.FakeBucketStore{}
			buckets.GetBucketReturns(plain(), nil)
			f.env.Buckets = buckets
		})
		request := func() *op.Request {
			r := f.req(http.MethodPut, "plain", "")
			r.BucketRec = plain()
			return r
		}

		It("retries a raced write fifteen times, reading the bucket again before each, then gives up", storeless.Spec, func(ctx SpecContext) {
			calls := 0
			err := op.RetryRacedBucketWrite(ctx, request(), func() error { calls++; return op.ErrConcurrentModification })
			Expect(err).To(MatchError(op.ErrConcurrentModification))
			Expect(calls).To(Equal(16), "rgw_op.h:188-195 at v19.2.6")
			Expect(buckets.GetBucketCallCount()).To(Equal(15))
			_, tenant, name := buckets.GetBucketArgsForCall(0)
			Expect([]string{tenant, name}).To(Equal([]string{"", "plain"}), "try_refresh_info reads by name, rgw_rados.cc:9016-9017 at v19.2.6")
		})
		It("writes into the bucket it read again", storeless.Spec, func(ctx SpecContext) {
			r := request()
			fresh := plain()
			fresh.Version.Ver++
			buckets.GetBucketReturns(fresh, nil)
			var seen []*op.BucketRecord
			err := op.RetryRacedBucketWrite(ctx, r, func() error {
				seen = append(seen, r.BucketRec)
				if len(seen) == 1 {
					return op.ErrConcurrentModification
				}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(seen).To(HaveLen(2))
			Expect(seen[1]).To(BeIdenticalTo(fresh))
		})
		It("passes on any other error without a retry", storeless.Spec, func(ctx SpecContext) {
			calls := 0
			err := op.RetryRacedBucketWrite(ctx, request(), func() error { calls++; return op.ErrInternalError })
			Expect(err).To(MatchError(op.ErrInternalError))
			Expect(calls).To(Equal(1))
			Expect(buckets.GetBucketCallCount()).To(BeZero())
		})
		It("answers a bucket removed during the write with radosgw's -ENOENT, NoSuchKey", storeless.Spec, func(ctx SpecContext) {
			buckets.GetBucketReturns(nil, op.ErrNoSuchBucket)
			calls := 0
			err := op.RetryRacedBucketWrite(ctx, request(), func() error { calls++; return op.ErrConcurrentModification })
			Expect(err).To(MatchError(op.ErrNoSuchKey), "try_refresh_info's -ENOENT, rgw_common.cc:97 at v19.2.6, :98 at v20.2.4")
			Expect(err).NotTo(MatchError(op.ErrNoSuchBucket))
			Expect(calls).To(Equal(1))
		})
		It("returns the error of a read that fails otherwise", storeless.Spec, func(ctx SpecContext) {
			buckets.GetBucketReturns(nil, op.ErrInternalError)
			err := op.RetryRacedBucketWrite(ctx, request(), func() error { return op.ErrConcurrentModification })
			Expect(err).To(MatchError(op.ErrInternalError))
		})
		It("stops without writing when the name now names another bucket", storeless.Spec, func(ctx SpecContext) {
			other := plain()
			other.Info.Bucket.ID = "another-instance"
			buckets.GetBucketReturns(other, nil)
			r := request()
			calls := 0
			err := op.RetryRacedBucketWrite(ctx, r, func() error { calls++; return op.ErrConcurrentModification })
			Expect(err).To(MatchError(op.ErrConcurrentModification))
			Expect(calls).To(Equal(1), "radosgw writes into the bucket re-created under the name")
			Expect(r.BucketRec.Info.Bucket.ID).NotTo(Equal("another-instance"))
		})
	})
})
