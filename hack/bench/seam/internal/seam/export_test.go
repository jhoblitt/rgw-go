package seam

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

// RunWith is Run with start in place of Runner.Run.
var RunWith = run

// HostWatchdog is the Watchdog a run has, so that a spec can run its stop
// against a real process.
var HostWatchdog = newWatchdog()

// WatchdogWith is HostWatchdog with withTimeout standing in for
// context.WithTimeout, so that a spec can say when a limit or a grace passes.
func WatchdogWith(withTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)) Watchdog {
	return Watchdog{withTimeout: withTimeout}
}

// Sample is one noise sample against proc at now, with sleep standing in for
// the wait across the window.
func Sample(ctx context.Context, proc fs.FS, now time.Time, window time.Duration,
	sleep func(context.Context, time.Duration) error,
) (string, error) {
	var b strings.Builder
	err := noise{proc: proc, now: func() time.Time { return now }, window: window, sleep: sleep}.sample(ctx, &b)
	return b.String(), err
}

// ParseStat is parseStat's comm and ticks, so that a spec can feed it a
// /proc/<pid>/stat line directly.
func ParseStat(stat string) (string, uint64, bool) {
	t, ok := parseStat(stat)
	return t.comm, t.ticks, ok
}

// RadosVersion, LinkedPath and DebUpstream read what a command printed, and
// LastLines is lastLines.
var (
	RadosVersion = radosVersion
	LinkedPath   = linkedPath
	DebUpstream  = debUpstream
	LastLines    = lastLines
)

// FloorImageFor is the image c's floor runs from under a benchmark that links
// librados version.
func (c Config) FloorImageFor(version string) string { return c.floorImage(librados{version: version}) }

// Build is c's build of the benchmark.
func (c Config) Build() harness.Cmd { return c.build() }

// State is a run's state.
type State struct {
	*state
}

// NewState is the state of a run of cfg from now against a cluster that runs
// clusterImage, whose floor runs from floorImage, which has Ceph version.
func NewState(cfg Config, now time.Time, clusterImage, floorImage, version string) State {
	return State{&state{cfg: cfg, dir: cfg.Dir(now), clusterImage: clusterImage, floorImage: floorImage, floorVersion: version}}
}

// Dir is the run's directory, and Report the command that renders its report.
func (st State) Dir() string         { return st.dir }
func (st State) Report() harness.Cmd { return st.report() }

// Environment is environment under the librados at path, of version.
func (st State) Environment(proc fs.FS, now time.Time, getenv func(string) string, path, version string) (Environment, error) {
	return st.environment(proc, now, getenv, librados{path: path, version: version})
}

// Processes are the benchmark processes of the run's schedule, in order.
func (st State) Processes() []Process {
	var ps []Process
	for _, s := range st.cfg.schedule() {
		if b, ok := s.(benchStep); ok {
			ps = append(ps, st.process(b))
		}
	}
	return ps
}

// FloorRun is the rados runs of one floor step: Set writes what a rand reads,
// nil for a write's floor, Measured is measured and Cleanup removes what they
// wrote. Line is the measured run's line of floor.jsonl for its output.
type FloorRun struct {
	Image, Wait   string
	Seconds       int64
	Set, Measured []string
	Cleanup       []string
	Line          func(out []byte) (any, error)
}

// FloorRuns are the floor's runs in the run's schedule, in order.
func (st State) FloorRuns() []FloorRun {
	var runs []FloorRun
	for _, s := range st.cfg.schedule() {
		f, ok := s.(floorStep)
		if !ok {
			continue
		}
		if run, ok := st.floorRun(f); ok {
			runs = append(runs, FloorRun{
				Image: run.m.image, Wait: run.wait, Seconds: run.m.seconds, Set: run.set, Measured: run.m.args(), Cleanup: run.cleanup,
				Line: func(out []byte) (any, error) { return run.m.line(out) },
			})
		}
	}
	return runs
}

// Container is container.
func (st State) Container(pid, count int, image string, window int64, args ...string) Container {
	return st.container(pid, count, image, window, args...)
}

// ProcessFailure is the failure of a benchmark process in mode, which err
// ended.
func ProcessFailure(mode string, err error) error { return &processError{mode: mode, err: err} }

// Pool is a pool of a cluster, for the specs that hold the run's conversation
// with a real one.
type Pool struct {
	cluster
}

// NewPool is the pool name of cl.
func NewPool(cl harness.Cluster, name string) Pool { return Pool{cluster{cl, name}} }

func (p Pool) Objects(ctx context.Context, ns string) ([]string, error) { return p.objects(ctx, ns) }

func (p Pool) Purge(ctx context.Context, log *slog.Logger, ns string) error {
	return p.purge(ctx, log, ns)
}
func (p Pool) Objecter(ctx context.Context, name string) string { return p.objecter(ctx, name) }

// WaitAvail has r wait for p to have cfg's free space before what.
func (r *Runner) WaitAvail(ctx context.Context, cfg Config, p Pool, log *slog.Logger, what string) error {
	return r.waitAvail(ctx, &state{cfg: cfg, cl: p.cluster, log: log}, what)
}

// CleanUp has r remove the namespaces a run that failed with failure left in
// p: a benchmark process's and the floor's.
func (r *Runner) CleanUp(ctx context.Context, p Pool, log *slog.Logger, failure error, bench string, floor ...string) error {
	return r.cleanUp(ctx, &state{cl: p.cluster, log: log, left: leftovers{bench: bench, floor: floor}}, failure)
}

// ErrProcess is a failure for a spec to end a run with.
var ErrProcess = errors.New("the process failed")
