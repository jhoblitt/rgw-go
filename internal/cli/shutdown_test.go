package cli_test

import (
	"context"
	"errors"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/cli"
)

var _ = Describe("ServeAndRun", func() {
	It("ends the store's context only once the frontend has drained", func(ctx SpecContext) {
		sctx, cancel := context.WithCancel(ctx)
		defer cancel()
		g, gctx := errgroup.WithContext(sctx)
		drained := make(chan struct{})
		runEnded := make(chan struct{})
		cli.ServeAndRun(gctx, g,
			func(fctx context.Context) error {
				<-fctx.Done()
				<-drained
				return nil
			},
			func(rctx context.Context) error {
				<-rctx.Done()
				close(runEnded)
				return nil
			})

		cancel()
		Consistently(runEnded).WithTimeout(200*time.Millisecond).WithPolling(10*time.Millisecond).ShouldNot(BeClosed(),
			"the workers stop while the frontend drains")
		close(drained)
		Eventually(runEnded).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(BeClosed())
		Expect(g.Wait()).To(Succeed())
	})

	It("ends the frontend when the store's workers fail", func(ctx SpecContext) {
		g, gctx := errgroup.WithContext(ctx)
		errWorker := errors.New("worker failed")
		cli.ServeAndRun(gctx, g,
			func(fctx context.Context) error {
				<-fctx.Done()
				return nil
			},
			func(context.Context) error { return errWorker })
		done := make(chan error, 1)
		go func() { done <- g.Wait() }()
		Eventually(done).WithTimeout(5 * time.Second).WithPolling(10 * time.Millisecond).Should(Receive(MatchError(errWorker)))
	})
})

var _ = Describe("EndingWaits", func() {
	const soon = 5 * time.Second
	start := func(drain time.Duration, serve func(context.Context) error) (stop func(), ended chan struct{}, returned chan error) {
		sctx, cancel := context.WithCancel(context.Background())
		DeferCleanup(cancel)
		ended, returned = make(chan struct{}), make(chan error, 1)
		once := sync.OnceFunc(func() { close(ended) })
		go func() { returned <- cli.EndingWaits(serve, drain, once)(sctx) }()
		return cancel, ended, returned
	}

	It("ends the store's waits once the drain's time is over, while the frontend waits for a handler", func() {
		finish := make(chan struct{})
		stop, ended, returned := start(300*time.Millisecond, func(context.Context) error {
			<-finish
			return nil
		})
		stop()
		Consistently(ended).WithTimeout(100 * time.Millisecond).WithPolling(10 * time.Millisecond).ShouldNot(BeClosed())
		Eventually(ended).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(BeClosed())
		Expect(returned).NotTo(Receive())
		close(finish)
		Eventually(returned).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Receive(Succeed()))
	})

	It("ends them as soon as the frontend has drained", func() {
		stop, ended, returned := start(time.Hour, func(ctx context.Context) error { <-ctx.Done(); return nil })
		Consistently(ended).WithTimeout(50 * time.Millisecond).WithPolling(10 * time.Millisecond).ShouldNot(BeClosed())
		stop()
		Eventually(returned).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Receive(Succeed()))
		Expect(ended).To(BeClosed())
	})
})
