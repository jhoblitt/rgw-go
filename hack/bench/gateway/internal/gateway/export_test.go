package gateway

import (
	"context"
	"io/fs"
	"log/slog"
	"net/http"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

// RunWith is Run with start in place of Runner.Run.
var RunWith = run

// SampleLine is sampleLine, so that a spec can feed it a process's stat line
// and status directly.
var SampleLine = sampleLine

// NoDelay is noDelay, so that a spec can read the TCP_NODELAY of frontends.
var NoDelay = noDelay

// KeepGCTrace is keepGCTrace, so that a spec can feed it a log of its own,
// and CompleteLines is completeLines.
var (
	KeepGCTrace   = keepGCTrace
	CompleteLines = completeLines
)

// ReadLookup is readLookup, and RefuseRgwGo refuseRgwGo.
var (
	ReadLookup  = readLookup
	RefuseRgwGo = refuseRgwGo
)

// RadosgwEndpoint, RadosgwPod, RadosgwPID and ElbenchoVersion read what a
// command printed.
var (
	RadosgwEndpoint = radosgwEndpoint
	RadosgwPod      = radosgwPod
	RadosgwPID      = radosgwPID
	ElbenchoVersion = elbenchoVersion
)

// Sample samples target into path until stop closes or ctx ends, finding its
// pid through pid and reading it through read, so that a spec can drive the
// sampler with a process and a clock of its own.
func Sample(ctx context.Context, stop <-chan struct{}, path, target string,
	pid func(context.Context) (string, error), read func(context.Context, string) ([]byte, error),
	now func() time.Time, every time.Duration, log *slog.Logger,
) error {
	return sampler{target: target, pid: pid, read: read, now: now, every: every, log: log}.run(ctx, stop, path)
}

// State is a run's state, what the run has learned given by a spec.
type State struct {
	*state
}

// Facts are what a run learns of its gateways and its cluster.
type Facts struct {
	Cluster                                         harness.Cluster
	Site                                            []string
	DataPool, ClusterImage, CephVersion             string
	RadosgwEndpoint, RadosgwEntity, RadosgwPod      string
	Endpoint, Target, Frontends, APIName, Placement string
	Idle                                            int64
	Log                                             *slog.Logger
}

// NewState is the state of a run of cfg from now that has learned f.
func NewState(cfg Config, now time.Time, f Facts) State {
	st := newState(cfg, now)
	st.cl, st.site, st.dataPool, st.clusterImage, st.cephVersion = f.Cluster, f.Site, f.DataPool, f.ClusterImage, f.CephVersion
	st.radosgwEndpoint, st.radosgwEntity, st.radosgwPod = f.RadosgwEndpoint, f.RadosgwEntity, f.RadosgwPod
	st.endpoint, st.target, st.frontends, st.apiName, st.defaultPlacement = f.Endpoint, f.Target, f.Frontends, f.APIName, f.Placement
	st.idle = f.Idle
	st.log, st.out = f.Log, f.Log
	return State{st}
}

// Learned is what st's run has learned.
func (st State) Learned() Facts {
	return Facts{
		Site: st.site, RadosgwEndpoint: st.radosgwEndpoint, RadosgwEntity: st.radosgwEntity, RadosgwPod: st.radosgwPod,
		Endpoint: st.endpoint, Target: st.target, Frontends: st.frontends, APIName: st.apiName, Placement: st.defaultPlacement,
	}
}

// Metrics is rgw-go's metrics address, as the run read it.
func (st State) Metrics() string { return st.metrics }

// Dir is the run's directory.
func (st State) Dir() string { return st.dir }

// Step is a step of a profile: what it does, the command it runs, nil for
// none, and whether it is measured and the profile's last that is.
type Step struct {
	What           string
	Cmd            *harness.Cmd
	Measured, Last bool
}

// Steps are profile's steps; one that runs no command of its own is a space or
// a collect.
func (st State) Steps(profile string) []Step {
	var steps []Step
	for _, s := range st.steps(profile) {
		switch s.kind {
		case needSpace:
			steps = append(steps, Step{What: "space"})
		case collect:
			steps = append(steps, Step{What: "collect"})
		case prepare, measure:
			steps = append(steps, Step{What: s.what, Cmd: &s.cmd, Measured: s.kind == measure, Last: s.last})
		}
	}
	return steps
}

// Builds, RgwGoCmds, RgwGoDown, RemoveUser, Report and DeleteObjects are the
// commands of those parts of the run.
func (st State) Builds() []harness.Cmd              { return st.builds() }
func (st State) RgwGoCmds() (build, up harness.Cmd) { return st.rgwGoCmds() }
func (st State) RgwGoDown() harness.Cmd             { return st.script("rooket/rgw-go-down.sh") }

func (st State) RemoveUser() harness.Cmd                   { return st.script("admin/remove-user.sh", benchUID) }
func (st State) Report() harness.Cmd                       { return st.report() }
func (st State) DeleteObjects(plain ...string) harness.Cmd { return st.deleteObjects(plain) }

// Environment is environment.
func (st State) Environment(proc fs.FS, now time.Time, getenv func(string) string) (Environment, error) {
	return st.environment(proc, now, getenv)
}

// ReadRgwGo is readRgwGo, and CheckFrontends checkFrontends.
func (st State) ReadRgwGo(proc fs.FS) error { return st.readRgwGo(proc) }
func (st State) CheckFrontends() error      { return st.checkFrontends() }

// CheckOption is checkOption of the parity option name, value.
func (st State) CheckOption(entity, name, value, have string) error {
	return st.checkOption(entity, option{name: name, value: value}, have)
}

// SetParity has the run compare the chart values' parity options, with those
// of others in place of theirs.
func (st State) SetParity(repo string, others map[string]string) error {
	options, err := parityOptions(repo, st.cfg.Release)
	for i, o := range options {
		if v, ok := others[o.name]; ok {
			options[i].value = v
			delete(others, o.name)
		}
	}
	for name, value := range others {
		options = append(options, option{name: name, value: value})
	}
	st.parity = options
	return err
}

// FetchProfile is fetchProfile, from the metrics address addr.
func (st State) FetchProfile(ctx context.Context, addr, profile string) error {
	st.metrics = addr
	return (&Runner{HTTP: http.DefaultClient}).fetchProfile(ctx, st.state, profile)
}

// The parts of a run that have a conversation with the cluster, for the specs
// that hold it on a real one.

func (r *Runner) UseSite(ctx context.Context, st State) error { return r.useSite(ctx, st.state) }
func (r *Runner) DrainGC(ctx context.Context, st State) error { return r.drainGC(ctx, st.state) }
func (r *Runner) NeedSpace(ctx context.Context, st State, profile string) error {
	return r.needSpace(ctx, st.state, profile)
}

func (r *Runner) PurgeBucket(ctx context.Context, st State, bucket string) error {
	return r.purgeBucket(ctx, st.state, bucket)
}

func (r *Runner) CheckClass(ctx context.Context, st State) error { return r.checkClass(ctx, st.state) }

func (r *Runner) EnsureUser(ctx context.Context, st State) (ours bool, err error) {
	err = r.ensureUser(ctx, st.state)
	return st.userCreated, err
}

func (r *Runner) ParityCheck(ctx context.Context, st State, entity, mode string) error {
	return r.parityCheck(ctx, st.state, entity, mode)
}

func (r *Runner) WriteConfig(ctx context.Context, st State) error {
	return r.writeConfig(ctx, st.state)
}

func (r *Runner) Zonegroup(ctx context.Context, st State) (apiName, placement string, err error) {
	return r.zonegroup(ctx, st.state)
}

// SampleTarget samples st's target into path until stop closes.
func (r *Runner) SampleTarget(ctx context.Context, st State, stop <-chan struct{}, path string) error {
	return r.newSampler(st.state).run(ctx, stop, path)
}

// BucketExists is bucketExists, and PresentBuckets presentBuckets.
func (st State) BucketExists(ctx context.Context, bucket string) (bool, error) {
	return st.bucketExists(ctx, bucket)
}

func (st State) PresentBuckets(ctx context.Context) (plain []string, versioned bool, err error) {
	return st.presentBuckets(ctx)
}
