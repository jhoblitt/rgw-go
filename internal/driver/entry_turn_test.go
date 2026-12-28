package driver

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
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
		Expect(waits((*linkTurn).again)).To(Equal(2400 * time.Millisecond))
	})
	It("passes to the next after a second without a round", func() {
		Expect(waits(func(*linkTurn) {})).To(Equal(turnWait))
	})
})
