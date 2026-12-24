package checkcluster

import (
	"context"
	"encoding/json"
	"io"
	"time"
)

var (
	ErrNoSpecs      = errNoSpecs
	ClusterPackages = clusterPackages
	Pick            = pick
	Caps            = caps
	Dead            = dead
	Claim           = claim
	Watched         = watched
	ErrStopped      = errStopped
	ErrFull         = errFull
)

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
	if err := json.Unmarshal([]byte(f.OSDs), &in.OSDs); err != nil {
		return Health{}, err
	}
	h := judge(site{Dir: "out", fsid: fsid, Version: version, Harness: harness}, in)
	return Health{Other: h.other, Broken: h.broken}, nil
}

// Share runs make cluster-shared in the checkout root, with look for the
// health check and drain for how long the runs on a broken cluster have.
func Share(ctx context.Context, root string, replace bool, drain time.Duration, look func() Health) error {
	return sharer{
		root: root, release: "squid", suffix: sharedSuffix, stdout: io.Discard, stderr: io.Discard, replace: replace,
		pause: time.Millisecond, drain: drain,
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

// Remedy is what a run says of a broken cluster of this name.
func Remedy(name, release string) string { return site{Name: name}.remedy(release) }

// Facts are a cluster's, Versions and OSDs as the mons print them.
type Facts struct {
	FSID, Harness, Versions, OSDs string
	Used                          float64
	Room                          *uint64
}

// Locks are the locks of a cluster in a directory.
type Locks struct{ l locks }

func NewLocks(dir string) Locks { return Locks{locks{dir: dir, name: "c"}} }

func (l Locks) Slots(ctx context.Context, n int, waiting func(busy []string)) (func(), error) {
	return l.l.slots(ctx, n, waiting)
}

func (l Locks) Idle() (func(), error) { return l.l.idle() }

// ParseCephTime parses a time as the mons print it.
func ParseCephTime(s string) (time.Time, error) { return time.Parse(cephTime, s) }
