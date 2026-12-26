package op_test

import (
	"context"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin bucket ops", func() {
	var env *op.Env
	uid := func(id string) meta.UserID { return meta.UserID{ID: id} }
	BeforeEach(func() { env = &op.Env{Metrics: op.NopMetrics{}} })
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

	Describe("link by bucket id", func() {
		DescribeTable("refuses a listing of the bucket names it cannot finish", storeless.Spec,
			func(marker, next string, more bool, listErr, want error) {
				done, err := op.NamesReadForTest(marker, next, more, listErr)
				Expect(err).To(MatchError(want))
				Expect(done).To(BeFalse())
			},
			Entry("a section the store reports missing", "", "", false, op.ErrNotFound, op.ErrNotFound),
			Entry("a section that goes missing after a page", "m", "", false, op.ErrNotFound, op.ErrNotFound),
			Entry("a page that makes no progress", "", "", true, nil, op.ErrInternalError),
			Entry("a later page that makes no progress", "m", "m", true, nil, op.ErrInternalError),
		)
		DescribeTable("reads the bucket names to the listing's end", storeless.Spec,
			func(marker, next string, more, want bool) {
				done, err := op.NamesReadForTest(marker, next, more, nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(done).To(Equal(want))
			},
			Entry("a page with more past it", "", "m", true, false),
			Entry("the last page", "m", "", false, true),
			Entry("an empty listing", "", "", false, true),
		)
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
})
