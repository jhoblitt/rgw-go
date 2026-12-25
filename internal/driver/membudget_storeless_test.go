package driver_test

import (
	"fmt"
	"sync/atomic"
)

// uniqueRand returns a different string of digits on every call, so
// concurrent writes get tail prefixes and tags of their own.
func uniqueRand() func(int) string {
	var n atomic.Int64
	return func(k int) string {
		s := fmt.Sprintf("%031d", n.Add(1))
		return s[:min(k, len(s))]
	}
}
