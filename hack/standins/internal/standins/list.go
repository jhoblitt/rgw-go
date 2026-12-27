package standins

import "slices"

// Fake is a fake that counterfeiter generates.
type Fake struct {
	// Package is the directory whose interface the fake implements. The fake
	// is generated below it.
	Package string
	Name    string
}

// The generated fakes the tree may hold are those of approved and unruled.
//
// AN ADDITION NEEDS THE OWNER'S YES, by name, before any spec is written on
// it: section 10 of docs/superpowers/specs/2026-09-25-rgw-go-design.md, and
// PP-73 in docs/porting-process.md. A fake that goes takes its line with it.
//
// The check catches a generated fake, a directive that would generate one, and
// the two deleted packages of removed or an import of them. It cannot catch what
// is written by hand: a type that answers for Ceph, a script on a spec's PATH that
// prints what ceph, radosgw-admin, rados, kubectl or rooket would, an HTTP server
// that plays a gateway, or such an answer typed into a spec. Those need the owner's yes as much, and only a review finds them.

// approved are the fakes the owner approved, which stand for rgw-go's own
// parts.
var approved = []Fake{
	// On 2026-12-23.
	{"internal/op", "FakeAuthorizer"},
	{"internal/op", "FakeMetrics"},
	{"internal/op", "FakeLayoutDocument"},
	{"internal/lifecycle", "FakeNotifier"},

	// On 2026-12-26: FakeMFAVerifier for the one spec of a failed check that
	// says yes, and FakeProbe for now, on condition that every answer it gives
	// has a spec on a real cluster of the real code giving it.
	{"internal/op", "FakeMFAVerifier"},
	{"internal/lifecycle", "FakeProbe"},
}

// unruled are the fakes the owner did not approve, listed so that the check
// passes on the tree as it is. There are none: the last, the tooling's
// FakeExecer and FakeLauncher, are removed by their ruling of 2026-12-26 (T-17).
var unruled []Fake

// Listed are the generated fakes the tree may hold, and must.
func Listed() []Fake { return slices.Concat(approved, unruled) }

// removed are the directories of the in-memory stand-ins for Ceph that task
// T-12 deleted.
var removed = []string{"internal/memstore", "internal/testutil/fakerados"}
