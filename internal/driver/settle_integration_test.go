//go:build integration

package driver_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
)

// settleSuggestions waits until the index has the suggestions that s's
// listings sent: a listing answers without waiting for them, and one that
// lands once the spec has ended writes to a shard that is gone.
func settleSuggestions(s *driver.Store) {
	GinkgoHelper()
	Eventually(func() bool { return driver.SuggestionsDoneForTest(s) }).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeTrue(), "the index suggestions of the store's listings")
}
