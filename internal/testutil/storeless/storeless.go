// Package storeless marks the specs that need no store, so that a fixture
// they share with specs that do builds them none.
package storeless

import (
	"slices"

	"github.com/onsi/ginkgo/v2"
)

// Spec decorates a spec, an entry, a table or a container that needs no
// store: It("refuses it", storeless.Spec, func() { ... }).
var Spec = ginkgo.Label("storeless")

// Current reports whether Spec marks the running spec. Its fixture leaves the
// stores of the code under test nil, so that a call of one panics. That does
// not always fail the spec: the S3 and admin handlers recover the panic into a
// 500, and code that checks for a nil store, as op.LogUsage does, calls none.
// Mark a spec that expects a 500, or only that something is absent, after
// checking that it calls no store.
func Current() bool {
	return slices.Contains(ginkgo.CurrentSpecReport().Labels(), Spec[0])
}
