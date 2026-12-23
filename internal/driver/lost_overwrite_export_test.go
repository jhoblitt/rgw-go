package driver

import "github.com/jhoblitt/rgw-go/internal/op"

// TransitionAttrsForTest is transitionAttrs, the attrs a lifecycle transition
// rewrites st under, for the external specs.
func TransitionAttrsForTest(st *op.ObjectState) (map[string][]byte, error) {
	return transitionAttrs(st)
}
