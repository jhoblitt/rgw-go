package fakerados_test

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

var _ = Describe("Discard", func() {
	It("forgets the objects and the recorded ops and refuses later ones as a closed cluster does", func(ctx SpecContext) {
		c, p := newCluster(ctx)
		Expect(writeErr(ctx, p, "obj", func(op *radosclient.WriteOp) { op.WriteFull([]byte("data")) })).To(Succeed())
		id := c.PoolID(poolName)
		c.Discard()
		Expect(c.Object(poolName, ns, "obj")).To(BeNil())
		Expect(c.Writes(poolName, ns, "obj")).To(BeZero())
		Expect(c.PoolID(poolName)).To(Equal(id))
		Expect(writeErr(ctx, p, "obj", func(op *radosclient.WriteOp) { op.Create(false) })).To(MatchError(radosclient.ErrClosed))
	})

	// The race detector is what fails this spec: a goroutine a spec left behind
	// may be in any method while the spec's cleanup discards the cluster.
	It("is safe against a goroutine still in any method of a pool", func(ctx SpecContext) {
		c, _ := newCluster(ctx)
		c.RegisterClass("lock", fakerados.LockClass(), fakerados.LockWriteMethods...)
		c.Put(poolName, ns, "obj", []byte("data"))
		c.BeforeRead(poolName, ns, "obj", func() {})
		c.BeforeWrite(poolName, ns, "obj", func(*fakerados.Object) {})
		c.AfterWrite(poolName, ns, "obj", func() {})
		type poolCall struct {
			run  func(ctx context.Context, p radosclient.Pool) error
			want error // what it returns once the cluster is discarded
		}
		reads := func(read func(p radosclient.Pool)) poolCall {
			return poolCall{run: func(_ context.Context, p radosclient.Pool) error { read(p); return nil }}
		}
		op := func(run func(ctx context.Context, p radosclient.Pool) error) poolCall {
			return poolCall{run: run, want: radosclient.ErrClosed}
		}
		unsupported := func(run func(ctx context.Context, p radosclient.Pool) error) poolCall {
			return poolCall{run: run, want: radosclient.ErrNotSupported}
		}
		calls := map[string]poolCall{
			"Name":        reads(func(p radosclient.Pool) { p.Name() }),
			"Namespace":   reads(func(p radosclient.Pool) { p.Namespace() }),
			"ID":          reads(func(p radosclient.Pool) { p.ID() }),
			"WithLocator": reads(func(p radosclient.Pool) { p.WithLocator("l").ID() }),
			"Close":       {run: func(_ context.Context, p radosclient.Pool) error { return p.Close() }},
			"RequiredAlignment": op(func(ctx context.Context, p radosclient.Pool) error {
				_, err := p.RequiredAlignment(ctx)
				return err
			}),
			"Read": op(func(ctx context.Context, p radosclient.Pool) error {
				o := radosclient.NewReadOp()
				o.Stat()
				_, err := p.Read(ctx, "obj", o, radosclient.OpFlagNone)
				return err
			}),
			"Write": op(func(ctx context.Context, p radosclient.Pool) error {
				return writeErr(ctx, p, "obj", func(o *radosclient.WriteOp) { o.WriteFull([]byte("data")) })
			}),
			"ListObjects": op(func(ctx context.Context, p radosclient.Pool) error {
				return p.ListObjects(ctx, func(string, string) error { return nil })
			}),
			"ListObjectsFrom": op(func(ctx context.Context, p radosclient.Pool) error {
				_, _, err := p.ListObjectsFrom(ctx, "", 1, func(string, string) error { return nil })
				return err
			}),
			"Watch": op(func(ctx context.Context, p radosclient.Pool) error {
				w, err := p.Watch(ctx, "obj", func(uint64, uint64, []byte) {})
				if err != nil {
					return err
				}
				return w.Close()
			}),
			"Notify": op(func(ctx context.Context, p radosclient.Pool) error {
				_, err := p.Notify(ctx, "obj", nil, time.Second)
				return err
			}),
			"LockExclusive": op(func(ctx context.Context, p radosclient.Pool) error {
				return p.LockExclusive(ctx, "obj", "lk", "cookie", "", time.Minute, 0)
			}),
			"Unlock": op(func(ctx context.Context, p radosclient.Pool) error { return p.Unlock(ctx, "obj", "lk", "cookie") }),
			"LockShared": unsupported(func(ctx context.Context, p radosclient.Pool) error {
				return p.LockShared(ctx, "obj", "lk", "cookie", "", "", time.Minute, 0)
			}),
			"BreakLock": unsupported(func(ctx context.Context, p radosclient.Pool) error {
				return p.BreakLock(ctx, "obj", "lk", "client", "cookie")
			}),
			"ListLockers": unsupported(func(ctx context.Context, p radosclient.Pool) error {
				_, err := p.ListLockers(ctx, "obj", "lk")
				return err
			}),
		}
		var methods []string
		for m := range reflect.TypeFor[radosclient.Pool]().Methods() {
			methods = append(methods, m.Name)
		}
		names := slices.Sorted(maps.Keys(calls))
		Expect(names).To(ConsistOf(methods), "every method of a pool is called")

		var wg sync.WaitGroup
		stop := make(chan struct{})
		finish := sync.OnceFunc(func() { close(stop); wg.Wait() })
		DeferCleanup(finish)
		counts, last := make([]atomic.Int64, len(names)), make([]error, len(names))
		for i, name := range names {
			p, err := c.Pool(ctx, poolName, ns)
			Expect(err).NotTo(HaveOccurred())
			wg.Go(func() {
				defer GinkgoRecover()
				for {
					select {
					case <-stop:
						return
					default:
						last[i] = calls[name].run(ctx, p)
						counts[i].Add(1)
						// The detector drops a report of an access whose stack a
						// busy goroutine's later ones have pushed out of its history.
						time.Sleep(100 * time.Microsecond)
					}
				}
			})
		}
		// allCalled waits for each caller to finish two more calls, the second
		// of which began after allCalled did.
		allCalled := func() {
			GinkgoHelper()
			from := make([]int64, len(names))
			for i := range counts {
				from[i] = counts[i].Load()
			}
			for i, name := range names {
				Eventually(counts[i].Load).Should(BeNumerically(">=", from[i]+2), name)
			}
		}
		allCalled()
		c.Discard()
		allCalled()
		finish()
		for i, name := range names {
			if want := calls[name].want; want != nil {
				Expect(last[i]).To(MatchError(want), name)
			} else {
				Expect(last[i]).NotTo(HaveOccurred(), name)
			}
		}
	})
})
