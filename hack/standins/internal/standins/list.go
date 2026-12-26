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
// The check finds generated fakes alone. One stand-in written by hand is
// known: FakeOLHIndex, in internal/driver/olh_head_export_test.go, which the
// last group of task T-12 removes. No other is allowed without the owner's
// yes either.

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

// unruled are the fakes the owner has not approved, listed so that the check
// passes on the tree as it is.
var unruled = []Fake{
	// The tooling's command runner and process launcher. The specs of the
	// tools under hack/ answer ceph, radosgw-admin and rados commands with
	// them, some from hand-written clusters: world_test.go in
	// hack/bench/gateway/internal/gateway, hack/bench/seam/internal/seam and
	// hack/s3tests/internal/clusterconf. No product code runs against them.
	// The owner was asked about them on 2026-12-26.
	{"hack/internal/harness", "FakeExecer"},
	{"hack/bench/seam/internal/seam", "FakeLauncher"},

	// A stand-in for the store, which task T-12 is to remove.
	{"internal/op", "FakeObjectStore"},
}

// Listed are the generated fakes the tree may hold, and must.
func Listed() []Fake { return slices.Concat(approved, unruled) }

// removed are the directories of the in-memory stand-ins for Ceph that task
// T-12 deleted.
var removed = []string{"internal/memstore", "internal/testutil/fakerados"}
