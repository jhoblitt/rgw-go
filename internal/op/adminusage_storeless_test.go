package op_test

import (
	"context"
	"math"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin usage ops", func() {
	var (
		ctx context.Context
		env *op.Env
	)
	BeforeEach(func() {
		ctx = context.Background()
		env = &op.Env{Metrics: op.NopMetrics{}}
	})
	runAs := func(c context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(c, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}})
	}

	Describe("ShowUsage", func() {
		It("refuses a caller without usage=read before reading", storeless.Spec, func() {
			fake := new(opfakes.FakeUsageReader)
			env.UsageReader = fake
			for _, caps := range []meta.Caps{nil, {"usage": meta.CapWrite}, {"users": meta.CapAll, "buckets": meta.CapAll}} {
				Expect(runAs(ctx, &op.ShowUsage{End: math.MaxUint64}, caps)).To(MatchError(op.ErrAccessDenied), "caps %v", caps)
			}
			Expect(fake.ReadUsageCallCount()).To(BeZero())
		})
	})

	Describe("TrimUsage", func() {
		It("refuses a caller without usage=write before trimming", storeless.Spec, func() {
			for _, caps := range []meta.Caps{nil, {"usage": meta.CapRead}, {"users": meta.CapAll, "buckets": meta.CapAll, "metadata": meta.CapAll}} {
				Expect(runAs(ctx, &op.TrimUsage{End: math.MaxUint64, RemoveAll: true}, caps)).To(MatchError(op.ErrAccessDenied), "caps %v", caps)
			}
		})
	})
})
