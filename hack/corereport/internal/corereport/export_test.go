package corereport

import (
	"context"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

// The parts of a report that call no cluster and no container.
var (
	MappedFiles = mappedFiles
	Frames      = frames
	Clean       = clean
	KnownKeys   = knownKeys
	GDBArgs     = gdbArgs

	CheckTempDir = checkTempDir
	Verdict      = verdict
	ErrUnfetched = errUnfetched
)

// Crashed is the function that the self-test's report has to name.
const Crashed = crashed

// DebuginfoSources are what dnf is told to install the debuginfo of the Ceph
// packages in owners.
func DebuginfoSources(owners string) [][]string {
	var cmds [][]string
	for _, p := range cephPackages(owners) {
		cmds = append(cmds, p.source())
	}
	return cmds
}

// Publishable is the report text of a cluster whose client config is in dir.
func Publishable(dir, text string) string { return reporter{outDir: dir}.publishable(text) }

// box is a container of the engine at path, whose installs may take limit.
func box(engine string, limit time.Duration) container {
	return container{exec: harness.NewExecer(time.Second), engine: engine, name: "box", installLimit: limit}
}

// Backtrace is the backtrace of a core that the engine at path reads.
func Backtrace(ctx context.Context, engine string) (string, error) {
	return box(engine, time.Minute).backtrace(ctx, "/cores/core.0", map[string]bool{})
}

// Install installs a package in a container of the engine at path.
func Install(ctx context.Context, engine string, limit time.Duration) error {
	return box(engine, limit).install(ctx, "a-package")
}
