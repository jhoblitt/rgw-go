//go:build integration

package driver_test

import "fmt"

// turn is one of the specs that share a loop over the ops of a request, each
// of which takes a world of its own: the spec tries every step-th op from first
// on, until the request sends no such op.
type turn struct {
	name        string
	first, step int
}

// turns is a loop's turns, n of them.
func turns(n int) []turn {
	all := make([]turn, n)
	for i := range all {
		all[i] = turn{name: fmt.Sprintf(" (%d, %d, ...)", i+1, i+1+n), first: i + 1, step: n}
	}
	return all
}
