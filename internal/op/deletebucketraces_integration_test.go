//go:build integration

package op_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a bucket's removal beside other requests", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		alice op.Identity
	)
	BeforeEach(func(ctx SpecContext) {
		store = cephsite.New(ctx, cephsite.Config{})
		info := meta.NewUserInfo()
		info.UserID, info.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		info.Caps = meta.Caps{"buckets": meta.CapAll, "users": meta.CapAll}
		u := store.AddUser(info)
		alice = op.Identity{User: &u.Info, Owner: meta.UserOwner(u.Info.UserID), OpMask: op.OpTypeAll, Caps: u.Info.Caps}
	})
	// run is alice's request o of the bucket name, or of its key k, to s.
	run := func(ctx context.Context, s *cephsite.Store, o op.Op, name, key string) error {
		env := s.Env()
		env.Authz, env.Metrics = op.OwnerOnly{}, op.NopMetrics{}
		return op.Run(ctx, o, &op.Request{
			Env: env, Identity: alice, Method: http.MethodDelete, Bucket: name, Object: meta.ObjKey{Name: key}, Header: http.Header{},
		})
	}
	deleteBucket := func(ctx context.Context, s *cephsite.Store, name string) error {
		return run(ctx, s, &op.DeleteBucket{}, name, "")
	}
	// begun is a bucket that holds nothing but an upload of one part.
	begun := func(name string) (*op.BucketRecord, *op.Upload) {
		GinkgoHelper()
		rec := store.AddBucket(name, alice.Owner, nil)
		return rec, store.AddUpload(rec, meta.ObjKey{Name: "k"}, op.UploadParams{Owner: alice.Owner, Placement: rec.Info.PlacementRule}, "part")
	}
	// overtake has a part of up arrive before each of the next n removals of
	// up's record.
	overtake := func(up *op.Upload, n int) *cephtap.Arm {
		GinkgoHelper()
		sent := 1
		return store.Site.On(cephtap.Calls("obj_remove"), store.Site.At(store.UploadMeta(up))).Times(n).Before(func(ctx context.Context, _ cephtap.Op) {
			sent++
			_, err := store.PutPart(ctx, up, sent, strings.NewReader("part"), op.PutParams{Size: 4})
			Expect(err).NotTo(HaveOccurred())
		}).Send()
	}
	// listed is the names on alice's list.
	listed := func(ctx context.Context) (names []string) {
		GinkgoHelper()
		ents, _, _, err := store.ListUserBuckets(ctx, alice.Owner, "", 1000)
		Expect(err).NotTo(HaveOccurred())
		for i := range ents {
			names = append(names, ents[i].Bucket.Name)
		}
		return names
	}
	stands := func(ctx context.Context, rec *op.BucketRecord, up *op.Upload, parts int) {
		GinkgoHelper()
		now, err := store.GetBucketUncached(ctx, "", rec.Info.Bucket.Name)
		Expect(err).NotTo(HaveOccurred())
		Expect(now.Info.Bucket).To(Equal(rec.Info.Bucket))
		Expect(now.Attrs).NotTo(HaveKey(op.RemovingAttr), "a removal that has ended holds no claim")
		Expect(listed(ctx)).To(ConsistOf(rec.Info.Bucket.Name))
		left, err := store.GetUpload(ctx, now, up.Key, up.ID)
		Expect(err).NotTo(HaveOccurred())
		res, err := store.ListParts(ctx, left, 0, 1000)
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Parts).To(HaveLen(parts))
	}
	gone := func(ctx context.Context, rec *op.BucketRecord, at string) {
		GinkgoHelper()
		_, err := store.GetBucketUncached(ctx, "", rec.Info.Bucket.Name)
		Expect(err).To(MatchError(op.ErrNoSuchBucket), at)
		Expect(store.Site.Object(store.Instance(rec.Info.Bucket))).To(BeNil(), at)
		Expect(listed(ctx)).NotTo(ContainElement(rec.Info.Bucket.Name), at)
	}

	It("answers a DeleteBucket 409 when parts of an upload overtake each of its fifteen tries to abort it, leaves the bucket whole, and removes it once they stop", func(ctx SpecContext) {
		rec, up := begun("b")
		overtake(up, 15)
		Expect(deleteBucket(ctx, store, "b")).To(MatchError(op.ErrConcurrentModification))
		stands(ctx, rec, up, 16)
		Expect(deleteBucket(ctx, store, "b")).To(Succeed())
		gone(ctx, rec, "")
	})
	It("removes a bucket whose upload's parts overtake fourteen of those tries", func(ctx SpecContext) {
		rec, up := begun("b")
		tries := overtake(up, 14)
		Expect(deleteBucket(ctx, store, "b")).To(Succeed())
		Expect(tries.Hits()).To(Equal(14))
		gone(ctx, rec, "")
	})

	adminRemoval := func(purge, bypass bool) op.Op {
		o := op.NewRemoveBucketAdmin()
		o.Bucket, o.PurgeObjects, o.BypassGC = "b", purge, bypass
		return o
	}
	userRemoval := func() op.Op {
		o := op.NewRemoveUser()
		o.UID, o.PurgeData = meta.UserID{ID: "alice"}, true
		return o
	}
	DescribeTable("answers an admin removal those fifteen parts overtake 409, leaves the bucket whole, and removes it once they stop",
		func(ctx SpecContext, o op.Op) {
			rec, up := begun("b")
			overtake(up, 15)
			Expect(run(ctx, store, o, "", "")).To(MatchError(op.ErrConcurrentModification))
			stands(ctx, rec, up, 16)
			Expect(run(ctx, store, o, "", "")).To(Succeed())
			gone(ctx, rec, "")
		},
		Entry("of the bucket", adminRemoval(false, false)),
		Entry("of the bucket with purge-objects", adminRemoval(true, false)),
		Entry("of the bucket with bypass-gc", adminRemoval(false, true)),
		Entry("of its owner with purge-data", userRemoval()),
	)
	It("answers an AbortMultipartUpload those fifteen parts overtake 409, leaves the upload whole, and aborts it once they stop", func(ctx SpecContext) {
		rec, up := begun("b")
		overtake(up, 15)
		Expect(run(ctx, store, &op.AbortMultipart{UploadID: up.ID}, "b", "k")).To(MatchError(op.ErrConcurrentModification))
		stands(ctx, rec, up, 16)
		Expect(run(ctx, store, &op.AbortMultipart{UploadID: up.ID}, "b", "k")).To(Succeed())
		_, err := store.GetUpload(ctx, rec, up.Key, up.ID)
		Expect(err).To(MatchError(op.ErrNoSuchUpload))
	})

	It("answers one of two DeleteBuckets 204, and the bucket is gone, whichever request of the first the whole of the second comes before", func(ctx SpecContext) {
		second := store.Site.Gateway(ctx, nil, driver.Options{})
		saysGone := Or(BeNil(), MatchError(op.ErrNoSuchKey), MatchError(op.ErrNoSuchBucket))
		// The first is also refused where it finds the bucket gone as it lists the
		// bucket instances, before the abort and under its claim, as it counts the
		// entries of each index shard, and as it removes the entry point. Phase 2
		// Task F92 ends all of these.
		refused := map[error]int{op.ErrNamedElsewhere: 0, op.ErrBucketNotEmpty: 0, op.ErrRemovalRaced: 0}
		n, shards := 0, 0
		for ; ; n++ {
			name := fmt.Sprintf("b%d", n)
			rec, _ := begun(name)
			shards = int(rec.Info.Layout.Current.Layout.Normal.NumShards)
			var err2 error
			arm := store.Site.On().Skip(n).MayTakeNone().Before(func(ctx context.Context, _ cephtap.Op) {
				err2 = deleteBucket(ctx, second.Store, name)
				if store.Site.Object(store.Instance(rec.Info.Bucket)) == nil {
					Expect(err2).To(saysGone, "the second, before request %d of the first", n)
				}
			}).Send()
			err1 := deleteBucket(ctx, store, name)
			arm.Disarm()
			at := fmt.Sprintf("before request %d: the first answered %v, the second %v", n, err1, err2)
			if arm.Hits() == 0 {
				Expect(err1).NotTo(HaveOccurred(), at)
				break
			}
			Expect([]error{err1, err2}).To(ContainElement(BeNil()), at)
			gone(ctx, rec, at)
			known := false
			for why := range refused {
				if errors.Is(err1, why) {
					known = true
					refused[why]++
				}
			}
			if !known {
				Expect(err1).To(saysGone, at)
			}
		}
		Expect(refused).To(Equal(map[error]int{op.ErrNamedElsewhere: 3, op.ErrBucketNotEmpty: shards, op.ErrRemovalRaced: 1}), "of %d requests", n)
	})
})
