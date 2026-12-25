package op_test

import (
	"context"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// indexCheckTimeout bounds every index check spec: the check pages through
// the bucket listing until the store says it is done.
const indexCheckTimeout = 30 * time.Second

// listingRecorder is a bucket store that records each listing's
// parameters and can run a hook after a listing returns.
type listingRecorder struct {
	op.BucketStore
	mu    sync.Mutex
	calls []op.ListObjectsParams
	after func(p op.ListObjectsParams)
}

func (l *listingRecorder) ListObjects(ctx context.Context, rec *op.BucketRecord, p op.ListObjectsParams) (op.ListObjectsResult, error) {
	l.mu.Lock()
	l.calls = append(l.calls, p)
	after := l.after
	l.mu.Unlock()
	res, err := l.BucketStore.ListObjects(ctx, rec, p)
	if after != nil {
		after(p)
	}
	return res, err
}

func (l *listingRecorder) listings() []op.ListObjectsParams {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]op.ListObjectsParams(nil), l.calls...)
}

// adminRecorder is a bucket admin store that records the index check's
// calls.
type adminRecorder struct {
	op.BucketAdminStore
	mu       sync.Mutex
	removed  [][]meta.ObjKey
	rebuilds int
	rebuilt  op.BucketRecord
}

func (a *adminRecorder) RemoveIndexEntries(ctx context.Context, rec *op.BucketRecord, keys []meta.ObjKey) error {
	a.mu.Lock()
	a.removed = append(a.removed, append([]meta.ObjKey(nil), keys...))
	a.mu.Unlock()
	return a.BucketAdminStore.RemoveIndexEntries(ctx, rec, keys)
}

func (a *adminRecorder) RebuildIndex(ctx context.Context, rec *op.BucketRecord) error {
	a.mu.Lock()
	a.rebuilds++
	a.rebuilt = *rec
	a.mu.Unlock()
	return a.BucketAdminStore.RebuildIndex(ctx, rec)
}

var _ = Describe("admin bucket index check", func() {
	var (
		env    *op.Env
		lister *listingRecorder
		admin  *adminRecorder
	)
	BeforeEach(func() {
		lister, admin = &listingRecorder{}, &adminRecorder{}
		env = &op.Env{Buckets: lister, BucketAdmin: admin, Metrics: op.NopMetrics{}}
	})
	runWith := func(ctx context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(ctx, o, &op.Request{Env: env, Identity: op.Identity{User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps}})
	}
	It("is check_bucket_index, checking buckets=write", storeless.Spec, func(ctx SpecContext) {
		Expect(op.NewCheckBucketIndex().Name()).To(Equal("check_bucket_index"))
		for _, caps := range []meta.Caps{nil, {"buckets": meta.CapRead}, {"users": meta.CapAll, "metadata": meta.CapAll}} {
			o := op.NewCheckBucketIndex()
			o.Bucket, o.Fix = "test", true
			Expect(runWith(ctx, o, caps)).To(MatchError(op.ErrAccessDenied), "caps %v", caps)
		}
		Expect(lister.listings()).To(BeEmpty(), "nothing is read for a refused caller")
		Expect(admin.removed).To(BeEmpty())
		Expect(admin.rebuilds).To(BeZero())
	}, SpecTimeout(indexCheckTimeout))

	It("fails a listing that stops moving rather than looping", storeless.Spec, func(ctx SpecContext) {
		zone, buckets := new(opfakes.FakeZoneInfo), new(opfakes.FakeBucketStore)
		zone.ReleaseReturns(denc.Squid)
		rec := &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "test", ID: "test.1", Marker: "test.1"}}}
		buckets.GetBucketReturns(rec, nil)
		buckets.GetBucketUncachedReturns(rec, nil)
		buckets.ListObjectsCalls(func(_ context.Context, _ *op.BucketRecord, p op.ListObjectsParams) (op.ListObjectsResult, error) {
			return op.ListObjectsResult{Truncated: p.NS == meta.NSMultipart, NextMarker: p.Marker}, nil
		})
		env.Zone, lister.BucketStore = zone, buckets
		short, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		o := op.NewCheckBucketIndex()
		o.Bucket, o.Fix = "test", true
		Expect(runWith(short, o, meta.Caps{"buckets": meta.CapWrite})).To(MatchError(op.ErrInternalError))
		Expect(admin.removed).To(BeEmpty())
	}, SpecTimeout(indexCheckTimeout))
})
