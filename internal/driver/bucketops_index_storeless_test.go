package driver_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
)

var _ = Describe("DeleteBucket's index check", func() {
	Describe("on a versioned bucket", func() {
		It("bounds the await at the relist's cap, 32 s", func() {
			Expect(driver.IndexAwaitCap).To(Equal(driver.RelistCap))
			Expect(driver.IndexAwaitCap).To(Equal(32 * time.Second))
		})
	})
})
