//go:build integration

package op_test

import (
	"context"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The handler recovers a panic on its own goroutine alone, so that one on any
// goroutine of the op has to reach it there.
var _ = Describe("a panic within DeleteObjects", cephtest.CheckCluster, func() {
	var (
		f *writeFixture
		m *multiDelete
		o *op.DeleteObjects
	)
	BeforeEach(func(ctx SpecContext) {
		f, m = newWriteSite(ctx), &multiDelete{}
		names := []string{"a", "b", "c", "d"}
		atOnce(names, func(name string) { f.put(ctx, name, []byte("v")) })
		o = m.op(entriesOf(names...), nil)
	})
	// run is what op.Run panics with.
	run := func(ctx context.Context) (v any) {
		defer func() { v = recover() }()
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(Succeed())
		return nil
	}
	// left are the names of a, b, c and d that a request still reads.
	left := func(ctx context.Context) []string {
		GinkgoHelper()
		var names []string
		for _, name := range []string{"a", "b", "c", "d"} {
			if f.stat(ctx, name).Exists {
				names = append(names, name)
			}
		}
		return names
	}

	DescribeTable("of the response reaches the caller's goroutine as it was, every key done",
		func(ctx SpecContext, value any, results int) {
			if results == 0 {
				o.Begin = func() error { panic(value) }
			} else {
				result := o.Result
				o.Result = func(res op.DeleteResult) {
					result(res)
					panic(value)
				}
			}
			Expect(run(ctx)).To(BeIdenticalTo(value))
			Expect(left(ctx)).To(BeEmpty())
			Expect(m.results).To(HaveLen(results))
		},
		Entry("Begin's", "begin", 0),
		Entry("Begin's http.ErrAbortHandler", http.ErrAbortHandler, 0),
		Entry("Result's", "result", 1),
		Entry("Result's http.ErrAbortHandler", http.ErrAbortHandler, 1),
	)

	DescribeTable("of a key's delete reaches the caller's goroutine once nothing writes the response any more",
		func(ctx SpecContext, flags uint32) {
			f.setBucketFlags(ctx, flags)
			// One delete at a time, so that c and d start after the panic.
			f.conf["rgw_multi_obj_del_max_aio"] = "1"
			f.env.Objects = &deleteWatch{ObjectStore: f.store, beforeRemoval: onCall(1, func(context.Context) { panic("the delete of b") })}
			began, release := make(chan struct{}), make(chan struct{})
			o.Begin = func() error {
				close(began)
				<-release
				return nil
			}
			ended := make(chan any, 1)
			go func() {
				defer GinkgoRecover()
				ended <- run(ctx)
			}()
			Eventually(began).WithTimeout(10 * time.Second).Should(BeClosed())
			// The other keys are done, so that the response alone is waited for.
			Eventually(left).WithArguments(ctx).WithTimeout(10 * time.Second).Should(Equal([]string{"b"}))
			Consistently(ended).WithTimeout(200*time.Millisecond).ShouldNot(Receive(), "the response is still being written")
			close(release)
			Eventually(ended).WithTimeout(10 * time.Second).Should(Receive(Equal("the delete of b")))
			Expect(m.results).To(HaveLen(3), "the other keys' results")
		},
		Entry("in a bucket never versioned", uint32(0)),
		Entry("in a versioned bucket", uint32(meta.BucketVersioned)),
	)
})
