package driver_test

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

var _ = Describe("the driver", func() {
	Describe("Open", func() {
		It("refuses a cluster below the Squid floor", func(ctx SpecContext) {
			cluster := fakerados.New()
			cluster.SetRequiredOSDRelease("reef")
			_, err := driver.Open(ctx, cluster, conf(map[string]string{"rgw_realm": "ceph-objectstore", "rgw_zonegroup": "ceph-objectstore", "rgw_zone": "ceph-objectstore"}), driver.Options{})
			Expect(err).To(MatchError(radosclient.ErrReleaseTooOld))
			Expect(err).To(MatchError(ContainSubstring(`"reef"`)))
		})
	})

	Context("once open", func() {
		Describe("Run", func() {
			// run starts s.Run on a context the spec cancels, and returns that
			// cancel and the channel Run's result arrives on.
			run := func(ctx context.Context, s *driver.Store) (context.CancelFunc, <-chan error) {
				runCtx, cancel := context.WithCancel(ctx)
				DeferCleanup(cancel)
				done := make(chan error, 1)
				go func() { done <- s.Run(runCtx) }()
				return cancel, done
			}

			DescribeTable("returns a worker's failure at shutdown whichever worker stops first",
				func(ctx SpecContext, cleanStopFirst bool) {
					var s driver.Store
					flushErr := errors.New("final flush failed")
					// first closes as the worker that stops first returns, and
					// the other waits for it, so the group nearly always sees
					// the two results in that order; the repeats cover the
					// rare other order too.
					first := make(chan struct{})
					inTurn := func(isFirst bool, result func(context.Context) error) func(context.Context) error {
						return func(ctx context.Context) error {
							<-ctx.Done()
							if isFirst {
								defer close(first)
							} else {
								<-first
							}
							return result(ctx)
						}
					}
					s.AddWorker("stopper", inTurn(cleanStopFirst, func(ctx context.Context) error { return ctx.Err() }))
					s.AddWorker("flusher", inTurn(!cleanStopFirst, func(context.Context) error { return flushErr }))
					cancel, done := run(ctx, &s)
					cancel()
					var err error
					Eventually(done).WithTimeout(time.Second).WithPolling(5 * time.Millisecond).Should(Receive(&err))
					Expect(err).To(MatchError(flushErr))
					Expect(err).To(MatchError(ContainSubstring("worker flusher")))
				},
				MustPassRepeatedly(100),
				Entry("when the clean stop returns first", true),
				Entry("when the failure returns first", false),
			)

			It("runs until its context ends when no worker is registered", func(ctx SpecContext) {
				var bare driver.Store
				cancel, done := run(ctx, &bare)
				Consistently(done).WithTimeout(50 * time.Millisecond).WithPolling(5 * time.Millisecond).ShouldNot(Receive())
				cancel()
				Eventually(done).WithTimeout(time.Second).WithPolling(5 * time.Millisecond).Should(Receive(Succeed()))
			})
		})
	})
})
