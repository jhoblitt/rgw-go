package driver

import (
	"context"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

var _ = Describe("the turn that a link of a null version takes", func() {
	// waits has a second link wait for the turn of the first, which goes on for
	// two seconds, and is when the second had it. between is what the first does
	// each 800 ms.
	waits := func(between func(l *linkTurn)) (took time.Duration) {
		synctest.Test(new(testing.T), func(*testing.T) { // which it would only fail
			m := newCompletionManager(context.Background(), nil)
			k := waitKey{bucket: "b", name: "k"}
			first, err := m.linkTurn(context.Background(), k)
			Expect(err).NotTo(HaveOccurred())
			began, done := time.Now(), make(chan struct{})
			go func() {
				defer close(done)
				second, err := m.linkTurn(context.Background(), k)
				if err == nil {
					took = time.Since(began)
					second.done()
				}
			}()
			for range 3 {
				time.Sleep(800 * time.Millisecond)
				between(first)
			}
			first.done()
			<-done
			m.cancel()
		})
		return took
	}
	It("is the link's own for as long as its rounds go on", func() {
		Expect(waits(func(l *linkTurn) { l.again() })).To(Equal(2400 * time.Millisecond))
	})
	It("passes to the next after a second without a round", func() {
		Expect(waits(func(*linkTurn) {})).To(Equal(turnWait))
	})
	// Each has waited for over a second when the turn is free, and wakes meanwhile to
	// see whether its holder goes on.
	It("is given to those that wait in the order they came", func() {
		var had []int
		synctest.Test(new(testing.T), func(*testing.T) {
			m := newCompletionManager(context.Background(), nil)
			k := waitKey{bucket: "b", name: "k"}
			first, err := m.linkTurn(context.Background(), k)
			Expect(err).NotTo(HaveOccurred())
			var done sync.WaitGroup
			for i := range 6 {
				done.Go(func() {
					time.Sleep(time.Duration(i) * 350 * time.Millisecond)
					l, err := m.linkTurn(context.Background(), k)
					if err == nil {
						had = append(had, i)
						l.done()
					}
				})
			}
			for range 7 {
				time.Sleep(500 * time.Millisecond)
				first.again()
			}
			first.done()
			done.Wait()
			m.cancel()
		})
		Expect(had).To(Equal([]int{0, 1, 2, 3, 4, 5}))
	})
	It("is left by a link that gives up waiting, whose holder goes on holding the writes", func() {
		m := newCompletionManager(context.Background(), nil)
		DeferCleanup(m.cancel)
		x := &indexOp{obj: meta.Obj{Bucket: meta.BucketID{Name: "b", ID: "id"}, Key: meta.ObjKey{Name: "k"}}}
		holder, err := m.linkTurn(context.Background(), x.waitKey())
		Expect(err).NotTo(HaveOccurred())
		for range shutAfter {
			holder.again()
		}
		admitted := make(chan error, 1)
		go func() { admitted <- m.admit(context.Background(), x, rgw.OpAdd) }()
		ended, end := context.WithCancel(context.Background())
		end()
		Expect(m.linkTurn(ended, x.waitKey())).Error().To(MatchError(context.Canceled))
		Consistently(admitted).WithTimeout(100 * time.Millisecond).ShouldNot(Receive())
		holder.done()
		Eventually(admitted).Should(Receive(BeNil()))
		Expect(m.links).To(BeEmpty())
	})
	It("holds no write once the last link leaves it, which had lost it to another", func() {
		admitted := make(chan error, 1)
		synctest.Test(new(testing.T), func(*testing.T) {
			m := newCompletionManager(context.Background(), nil)
			x := &indexOp{obj: meta.Obj{Bucket: meta.BucketID{Name: "b", ID: "id"}, Key: meta.ObjKey{Name: "k"}}}
			first, err := m.linkTurn(context.Background(), x.waitKey())
			Expect(err).NotTo(HaveOccurred())
			second, err := m.linkTurn(context.Background(), x.waitKey())
			Expect(err).NotTo(HaveOccurred())
			second.done()
			for range shutAfter {
				first.again()
			}
			waits, end := context.WithTimeout(context.Background(), time.Minute)
			defer end()
			go func() { admitted <- m.admit(waits, x, rgw.OpAdd) }()
			synctest.Wait()
			first.done()
			synctest.Wait()
			Expect(m.links).To(BeEmpty())
			m.cancel()
		})
		Expect(admitted).To(Receive(BeNil()))
	})
	It("is waited for again by a link that has lost it to another", func() {
		var took []time.Duration
		synctest.Test(new(testing.T), func(*testing.T) {
			m := newCompletionManager(context.Background(), nil)
			k := waitKey{bucket: "b", name: "k"}
			began := time.Now()
			first, err := m.linkTurn(context.Background(), k)
			Expect(err).NotTo(HaveOccurred())
			Expect(first.retake(context.Background())).To(Succeed())
			took = append(took, time.Since(began))
			second, err := m.linkTurn(context.Background(), k)
			Expect(err).NotTo(HaveOccurred())
			time.AfterFunc(500*time.Millisecond, second.done)
			first.again()
			Expect(first.retake(context.Background())).To(Succeed())
			took = append(took, time.Since(began))
			first.done()
			Expect(m.links).To(BeEmpty())
			m.cancel()
		})
		Expect(took).To(Equal([]time.Duration{0, turnWait + 500*time.Millisecond}))
	})
	DescribeTable("holds this gateway's writes of the null version once it has been refused three times",
		func(mod rgw.ModifyOp, instance string, own, held bool) {
			m := newCompletionManager(context.Background(), nil)
			DeferCleanup(m.cancel)
			b := meta.BucketID{Name: "b", ID: "id"}
			op := func(instance string) *indexOp {
				return &indexOp{obj: meta.Obj{Bucket: b, Key: meta.ObjKey{Name: "k", Instance: instance}}}
			}
			x := op(instance)
			l, err := m.linkTurn(context.Background(), op("").waitKey())
			Expect(err).NotTo(HaveOccurred())
			ctx := context.Background()
			if own {
				ctx = context.WithValue(ctx, linking{}, true)
			}
			for range shutAfter - 1 {
				Expect(l.again()).To(BeZero())
			}
			Expect(m.admit(ctx, x, mod)).To(Succeed())
			Expect(l.again()).To(BeNumerically(">", 0))
			admitted := make(chan error, 1)
			go func() { admitted <- m.admit(ctx, x, mod) }()
			if held {
				Consistently(admitted).WithTimeout(50 * time.Millisecond).ShouldNot(Receive())
				l.done()
			}
			Eventually(admitted).Should(Receive(BeNil()))
			if !held {
				l.done()
			}
			Expect(m.links).To(BeEmpty())
		},
		Entry("until its link lands", rgw.OpAdd, "", false, true),
		Entry("but none of its own, which its replay makes", rgw.OpAdd, "", true, false),
		Entry("but no removal, which the link may wait for", rgw.OpDel, "", false, false),
		Entry("but none of another version", rgw.OpAdd, "v1", false, false),
	)
})
