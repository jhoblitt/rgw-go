package op_test

import (
	"context"
	"net/http"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// The handler recovers a panic on its own goroutine alone, so that one on any
// goroutine of the op has to reach it there.
var _ = Describe("a panic within DeleteObjects", storeless.Spec, func() {
	var (
		f       *writeFixture
		m       *multiDelete
		o       *op.DeleteObjects
		mu      sync.Mutex
		deleted []string
	)
	BeforeEach(func() {
		f, m, deleted = newFakeFixture(), &multiDelete{}, nil
		o = m.op(entriesOf("a", "b", "c", "d"), nil)
	})
	// run is what op.Run panics with, a delete of the key named bad panicking.
	run := func(ctx context.Context, bad string) (v any) {
		stub := &opfakes.FakeObjectStore{}
		stub.DeleteObjectStub = func(_ context.Context, _ *op.BucketRecord, key meta.ObjKey, _ op.DeleteParams) (*op.DeleteObjectResult, error) {
			if key.Name == bad {
				panic("the delete of " + bad)
			}
			mu.Lock()
			defer mu.Unlock()
			deleted = append(deleted, key.Name)
			return &op.DeleteObjectResult{}, nil
		}
		f.env.Objects = stub
		defer func() { v = recover() }()
		Expect(op.Run(ctx, o, f.multiReq("x"))).To(Succeed())
		return nil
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
			Expect(run(ctx, "")).To(BeIdenticalTo(value))
			Expect(deleted).To(ConsistOf("a", "b", "c", "d"))
			Expect(m.results).To(HaveLen(results))
		},
		Entry("Begin's", "begin", 0),
		Entry("Begin's http.ErrAbortHandler", http.ErrAbortHandler, 0),
		Entry("Result's", "result", 1),
		Entry("Result's http.ErrAbortHandler", http.ErrAbortHandler, 1),
	)

	DescribeTable("of a key's delete reaches the caller's goroutine once nothing writes the response any more",
		func(ctx SpecContext, flags uint32) {
			f.rec.Info.Flags = flags
			began, release := make(chan struct{}), make(chan struct{})
			o.Begin = func() error {
				close(began)
				<-release
				return nil
			}
			left := make(chan any, 1)
			go func() {
				defer GinkgoRecover()
				left <- run(ctx, "b")
			}()
			Eventually(began).WithTimeout(time.Minute).Should(BeClosed())
			Consistently(left).WithTimeout(200*time.Millisecond).ShouldNot(Receive(), "the response is still being written")
			close(release)
			Eventually(left).WithTimeout(time.Minute).Should(Receive(Equal("the delete of b")))
			Expect(deleted).To(ConsistOf("a", "c", "d"))
			Expect(m.results).To(HaveLen(3), "the other keys' results")
		},
		Entry("in a bucket never versioned", uint32(0)),
		Entry("in a versioned bucket", uint32(meta.BucketVersioned)),
	)
})
