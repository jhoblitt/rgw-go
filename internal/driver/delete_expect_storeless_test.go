package driver_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
)

// The bounds of a guarded delete's relist, which need no store.
var _ = Describe("DeleteObject with an expected state", func() {
	Describe("removing a named version", func() {
		It("caps a relist at 32 s, the figure the differences entry gives", func() {
			Expect(driver.RelistCap).To(Equal(32 * time.Second))
		})

		// The second write of a pair is sent past the cap on the relist's
		// retries, and a call that stalls there still ends at the backstop.
		It("sends the second write of a relist's pair past its cap, under its backstop", func() {
			relist, stop := context.WithTimeout(context.Background(), time.Hour)
			defer stop()
			retries, capPassed := context.WithCancelCause(relist)
			pair, done := driver.PairContextForTest(retries)
			defer done()
			capPassed(driver.ErrRelistCap)
			Expect(pair.Err()).NotTo(HaveOccurred(), "the pair's context once the cap has passed")
			backstop, _ := relist.Deadline()
			deadline, ok := pair.Deadline()
			Expect(ok).To(BeTrue(), "the pair's context has a deadline")
			Expect(deadline).To(Equal(backstop), "the relist's backstop")
		})

		It("bounds a relist up to its link at 512 s, sixteen times its cap, the figure the differences entry gives", func() {
			Expect(driver.RelistBackstop).To(Equal(16 * driver.RelistCap))
			Expect(driver.RelistBackstop).To(Equal(512 * time.Second))
		})
	})
})
