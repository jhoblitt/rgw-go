//go:build !v21bs

package driver_test

// V21 adversarial harness, re-run 5: on a tree without the relist's backstop
// (anything before 71a1e9a) setting it is a no-op, so K6 runs there as the
// comparison.

import (
	"time"

	"github.com/jhoblitt/rgw-go/internal/driver"
)

const advHasBackstop = false

func advSetBackstop(*driver.Store, time.Duration) {}
