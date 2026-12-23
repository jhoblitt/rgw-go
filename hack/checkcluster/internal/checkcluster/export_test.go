package checkcluster

import (
	"context"
	"encoding/json"
	"time"
)

var (
	ErrOtherValues  = errOtherValues
	ErrNoSpecs      = errNoSpecs
	OnlyOtherValues = onlyOtherValues
	ClusterPackages = clusterPackages
	Pick            = pick
	Caps            = caps
	Dead            = dead
	Claim           = claim
	Watched         = watched
	ErrStopped      = errStopped
	ErrFull         = errFull
)

// Judge judges facts, as the mon commands' output, against a site.
func Judge(fsid, version, harness string, f Facts) error {
	var in facts
	in.FSID, in.Harness, in.Used, in.Room = f.FSID, f.Harness, f.Used, f.Room
	if err := json.Unmarshal([]byte(f.Versions), &in.Versions); err != nil {
		return err
	}
	if err := json.Unmarshal([]byte(f.OSDs), &in.OSDs); err != nil {
		return err
	}
	return judge(site{Dir: "out", fsid: fsid, Version: version, Harness: harness}, in)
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

func (l Locks) Slots(ctx context.Context, n int, waiting func()) (func(), error) {
	return l.l.slots(ctx, n, waiting)
}

func (l Locks) Idle() (func(), error) { return l.l.idle() }

// ParseCephTime parses a time as the mons print it.
func ParseCephTime(s string) (time.Time, error) { return time.Parse(cephTime, s) }
