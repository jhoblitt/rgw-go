package driver_test

import (
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
)

// transitionTo is the enabled rule id moving the current objects under
// prefix to class a day after their mtime.
func transitionTo(id, prefix, class string) lifecycle.Rule {
	return lifecycle.Rule{
		ID: id, Status: "Enabled", Filter: lifecycle.Filter{Prefix: prefix},
		Transitions: map[string]lifecycle.Transition{class: {Days: "1", StorageClass: class}},
	}
}

// noncurrentTo is the enabled rule id moving the noncurrent versions to class
// a day after they became noncurrent.
func noncurrentTo(id, class string) lifecycle.Rule {
	return lifecycle.Rule{
		ID: id, Status: "Enabled",
		NoncurTransitions: map[string]lifecycle.Transition{class: {Days: "1", StorageClass: class}},
	}
}
