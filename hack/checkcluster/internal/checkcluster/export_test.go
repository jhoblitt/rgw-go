package checkcluster

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var (
	ErrNoSpecs      = errNoSpecs
	ClusterPackages = clusterPackages
	Pick            = pick
	Caps            = caps
	Dead            = dead
	RemoveOld       = removeOld
	Claim           = claim
	Watched         = watched
	ErrStopped      = errStopped
	ErrFull         = errFull
	LetGo           = letGo
	EndWhole        = endWhole
	ErrLeft         = errLeft
	Blame           = blame
	Left            = left
)

// Marker is how a spec's file names the label of a run's specs.
var Marker = string(marker)

// Object is an object of the run's pools.
type Object = object

// Health is a health check's answer, with the cluster's age.
type Health struct {
	Other, Broken error
	Age           time.Duration
}

// Judge judges facts, as the mon commands' output, against a site.
func Judge(fsid, version, harness string, f Facts) (Health, error) {
	var in facts
	in.FSID, in.Harness, in.Used, in.Room = f.FSID, f.Harness, f.Used, f.Room
	if err := json.Unmarshal([]byte(f.Versions), &in.Versions); err != nil {
		return Health{}, err
	}
	if err := in.readOSDs([]byte(f.OSDDump)); err != nil {
		return Health{}, err
	}
	h := judge(site{Dir: "out", fsid: fsid, Version: version, Harness: harness}, in)
	return Health{Other: h.other, Broken: h.broken}, nil
}

// Share runs make cluster-shared in the checkout root, with look for the
// health check, drain for how long the runs on a broken cluster have, and
// limit for how long its removal has.
func Share(ctx context.Context, root string, replace bool, drain, limit time.Duration, look func() Health) error {
	return sharer{
		root: root, release: "squid", suffix: sharedSuffix, stdout: io.Discard, stderr: io.Discard, replace: replace,
		pause: time.Millisecond, drain: drain, limit: limit,
		look: func(context.Context, site) (health, time.Duration) {
			h := look()
			return health{other: h.Other, broken: h.Broken}, h.Age
		},
	}.share(ctx)
}

// Build compiles what the packages' runs need.
func Build(ctx context.Context, root, tags string, patterns ...string) error {
	return checkout{root: root, tags: tags, stdout: io.Discard, stderr: io.Discard}.build(ctx, patterns)
}

// Built gives a run the build's binaries, and what removes them.
func Built(ctx context.Context, root, tags, out, name string, pkgs ...string) (specs []string, remove func() error, err error) {
	b, err := checkout{root: root, tags: tags}.built(ctx, out, name, pkgs)
	return b.specs, b.remove, err
}

// Verdict judges the report in out of a run on Squid, of packages under root,
// with check for the health check.
func Verdict(ctx context.Context, root, out, focus string, check func(context.Context) error, pkgs []string, specs error) (said string, err error) {
	var stdout strings.Builder
	r := runner{release: "squid", focus: focus, root: root, stdout: &stdout, out: out, site: site{Name: "c", Version: "19.2.7"}}
	err = r.verdict(ctx, check, pkgs, specs)
	return stdout.String(), err
}

// Remedy is what a run says of a broken cluster of this name.
func Remedy(name, release string) string { return site{Name: name}.remedy(release) }

// Facts are a cluster's, Versions and OSDDump as the mons print them.
type Facts struct {
	FSID, Harness, Versions, OSDDump string
	Used                             float64
	Room                             *uint64
}

// Locks are the locks of a cluster in a directory.
type Locks struct{ l locks }

func NewLocks(dir string) Locks { return Locks{locks{dir: dir, name: "c"}} }

func (l Locks) Slots(ctx context.Context, n int, waiting func(busy []string)) (func(), error) {
	held, err := l.l.slots(ctx, n, waiting)
	if err != nil {
		return nil, err
	}
	return func() { letGo(held) }, nil
}

// Files are the slots as a run hands them to its specs.
func (l Locks) Files(ctx context.Context, n int) ([]*os.File, error) {
	return l.l.slots(ctx, n, func([]string) {})
}

// Idle is nil for a cluster a run is on.
func (l Locks) Idle() (func(), error) {
	held, err := l.l.idle()
	if held == nil {
		return nil, err
	}
	return func() { letGo(held) }, err
}

// Lease takes a run's lease, as the run does.
func (l Locks) Lease(run string) (func() error, error) {
	f, err := l.l.lease(run)
	if f == nil {
		return nil, err
	}
	return f.Close, err
}

// Running is a run that has its slots and its lease.
type Running struct {
	Name string
	End  func() error
	r    *runner
}

func Hold(ctx context.Context, l Locks, procs int) (Running, error) {
	r := &runner{release: "squid", procs: procs, stdout: io.Discard, stderr: io.Discard}
	end, err := r.hold(ctx, l.l)
	return Running{r.name, end, r}, err
}

// Ginkgo runs script in root where the run runs Ginkgo.
func (r Running) Ginkgo(ctx context.Context, root, script string) error {
	r.r.root = root
	return r.r.ginkgo(ctx, "ceph.conf", binaries{ginkgo: []string{"bash", "-c", script}})
}

// Die leaves the run's locks as they are when it is killed.
func (r Running) Die() error {
	var errs []error
	for _, f := range r.r.locks {
		errs = append(errs, f.Close())
	}
	return errors.Join(errs...)
}

// Admin is a cluster under the admin's client.
type Admin struct{ c *cluster }

// Connect connects to the cluster whose client config conf is in.
func Connect(ctx context.Context, conf string) (Admin, error) {
	st := site{Dir: filepath.Dir(conf)}
	name, err := os.ReadFile(filepath.Join(st.Dir, "cluster"))
	if err != nil {
		return Admin{}, err
	}
	st.Name = strings.TrimSpace(string(name))
	c, err := connect(ctx, st)
	return Admin{c}, err
}

// Locks are the cluster's, as every run on it takes them.
func (a Admin) Locks() (Locks, error) {
	dir, err := checkrun.LockDir()
	return Locks{locks{dir: dir, name: a.c.site.Name}}, err
}

// Run runs the package internal/a of the build in root on the cluster, which
// the run's client config says has the id fsid.
func (a Admin) Run(ctx context.Context, root, fsid string) error {
	f, err := a.c.facts(ctx)
	if err != nil {
		return err
	}
	version, err := a.c.version(ctx)
	if err != nil {
		return err
	}
	st := a.c.site
	st.fsid, st.Harness, st.Version = fsid, f.Harness, strings.Fields(version)[2]
	out := filepath.Join(root, "out")
	if err := os.MkdirAll(out, 0o700); err != nil {
		return err
	}
	return (&runner{
		release: "squid", prebuilt: true, procs: 1, timeout: time.Minute, patterns: []string{"./internal/a"},
		root: root, tags: "t", stdout: io.Discard, stderr: io.Discard, out: out, site: st, seconds: map[string]float64{},
	}).run(ctx)
}

func (a Admin) FSID() (string, error) { return a.c.FSID() }

func (a Admin) Close() error { return a.c.Close() }

func (a Admin) Pool(ctx context.Context, name, ns string) (radosclient.Pool, error) {
	return a.c.Pool(ctx, name, ns)
}

func (a Admin) Open(ctx context.Context, run, dir string) error {
	_, err := a.c.open(ctx, run, dir)
	return err
}

func (a Admin) Sweep(ctx context.Context, l Locks) ([]string, error) {
	return a.c.sweep(ctx, l.l, time.Now())
}

// Align makes the aligned pools the cluster lacks, by the scripts of the
// checkout in root.
func (a Admin) Align(ctx context.Context, l Locks, release, root string) error {
	st, err := scripts{root: root, release: release, suffix: os.Getenv(clusterEnv), stderr: io.Discard}.site(ctx)
	if err != nil {
		return err
	}
	return (&runner{release: release, root: root, site: st, stderr: io.Discard}).align(ctx, a.c, l.l)
}

// RemoveAll removes objects from the cluster whose client config is conf.
func RemoveAll(conf string, objects []Object) error {
	conn, err := dial(conf)
	if err != nil {
		return err
	}
	defer conn.Shutdown()
	return removeAll(conn, objects)
}

// Suffix is the RGW_GO_CLUSTER of the release's cluster of the name.
func Suffix(name, release string) string { return site{Name: name}.suffix(release) }

// Remove removes what a run left, which may be nothing.
func (a Admin) Remove(ctx context.Context, run string) error {
	return a.c.remove(ctx, run, append(checkrun.Pools(run), checkrun.Client(run)))
}

// Names are the cluster's pools and clients.
func (a Admin) Names(ctx context.Context) ([]string, error) {
	pools, err := a.c.pools(ctx)
	if err != nil {
		return nil, err
	}
	clients, err := a.c.clients(ctx)
	return append(pools, clients...), err
}

// ParseCephTime parses a time as the mons print it.
func ParseCephTime(s string) (time.Time, error) { return time.Parse(cephTime, s) }
