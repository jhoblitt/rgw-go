package checkcluster

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

const (
	// connectTimeout and callTimeout bound what the run asks of a cluster
	// that may be broken, in seconds, through librados's own options.
	connectTimeout, callTimeout = "15", "15"
	// probeLimit is how long the probe object may take.
	probeLimit = 5 * time.Second
	// maxUsed is the share of its raw space at which a cluster is too full, to
	// start a run on and to go on with one: under the 95 % at which its writes
	// would wait for ever.
	maxUsed = 0.85
	// minRoom is what the host must have left for the OSD's disk, whose
	// writes fail, and the OSD with them, when it has none.
	minRoom = 256 << 20
	// maxAge is how old a run is when another takes it for dead, if nobody
	// holds its lease. The specs have an hour unless told otherwise.
	maxAge = 3 * time.Hour
	// poolPGs is a run's placement groups a pool: few, as each slot may be a
	// run of its own, and the one OSD takes 750, of which 217 are the cluster's.
	poolPGs = 8

	scratchPool = "rgw-go-test" // hack/rooket/up.sh creates it
	harnessKey  = "rgw-go/harness"
	diskKey     = "rgw-go/disk" // hack/rooket/lib.sh names both keys
)

// site is a checkout's client config for a cluster and what the checkout pins
// for it, as hack/rooket/pins.sh prints it.
type site struct {
	Name    string `json:"cluster"` // the cluster's rooket name
	Dir     string `json:"out"`
	Version string `json:"ceph_version"` // 19.2.7
	Harness string `json:"harness"`      // the digest of the values the cluster is built from
	fsid    string
}

func (s site) conf() string { return filepath.Join(s.Dir, "ceph.conf") }

// attached reads the id of the cluster the checkout's client config is for.
// It fails when the checkout has none.
func (s site) attached() (site, error) {
	b, err := os.ReadFile(filepath.Join(s.Dir, "fsid"))
	if err != nil {
		return site{}, fmt.Errorf("this checkout has no client config for %s: %w", s.Name, err)
	}
	s.fsid = strings.TrimSpace(string(b))
	return s, nil
}

// remedy says what to do about a cluster that is broken.
func (s site) remedy(release string) string {
	if strings.HasSuffix(s.Name, "-"+sharedSuffix) {
		return "make cluster-shared RELEASE=" + release + " looks at it, and replaces it when it is broken"
	}
	return "make cluster-down cluster-up RELEASE=" + release + " replaces it"
}

// cluster is a cluster under the admin's client.
type cluster struct {
	radosclient.Cluster
	site site
}

// limits bound what librados waits for, as its command line takes them.
var limits = []string{
	"--client-mount-timeout=" + connectTimeout, "--rados-mon-op-timeout=" + callTimeout, "--rados-osd-op-timeout=" + callTimeout,
}

func connect(ctx context.Context, s site) (*cluster, error) {
	c, err := goceph.Connect(ctx, goceph.Config{ConfigFile: s.conf(), Args: limits})
	if err != nil {
		return nil, fmt.Errorf("connecting to %s: %w", s.Name, err)
	}
	return &cluster{Cluster: c, site: s}, nil
}

// mon runs a mon command and decodes its JSON output into out, unless out is
// nil.
func (c *cluster) mon(ctx context.Context, out any, prefix string, args map[string]any) error {
	cmd := map[string]any{"prefix": prefix, "format": "json"}
	maps.Copy(cmd, args)
	b, err := json.Marshal(cmd)
	if err != nil {
		return fmt.Errorf("mon command %s: %w", prefix, err)
	}
	res, status, err := c.MonCommand(ctx, b)
	if err != nil {
		return fmt.Errorf("mon command %s: %w: %s", prefix, err, status)
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(res, out); err != nil {
		return fmt.Errorf("mon command %s: decoding its output: %w", prefix, err)
	}
	return nil
}

// facts are what the cluster says of itself, as its mon commands print it.
type facts struct {
	FSID    string
	Harness string
	// Versions are the versions each kind of daemon runs, by version string.
	Versions map[string]map[string]int
	OSDs     []struct {
		ID int `json:"osd"`
		Up int `json:"up"`
		In int `json:"in"`
	}
	Used float64
	// Room is what the host has left for the file behind the OSD's disk, in
	// bytes, and nil when the disk is not on this host.
	Room *uint64
}

// readOSDs reads the OSDs of osd dump's output.
func (f *facts) readOSDs(dump []byte) error {
	in := struct {
		OSDs any `json:"osds"`
	}{&f.OSDs}
	if err := json.Unmarshal(dump, &in); err != nil {
		return fmt.Errorf("decoding the osd dump: %w", err)
	}
	return nil
}

func (c *cluster) facts(ctx context.Context) (facts, error) {
	var f facts
	var err error
	if f.FSID, err = c.FSID(); err != nil {
		return f, fmt.Errorf("reading the cluster's id: %w", err)
	}
	var dump json.RawMessage
	err = errors.Join(
		c.mon(ctx, &f.Versions, "versions", nil),
		c.mon(ctx, &dump, "osd dump", nil),
	)
	if err != nil {
		return f, err
	}
	if f.Used, err = c.used(ctx); err != nil {
		return f, err
	}
	err = f.readOSDs(dump)
	if err != nil {
		return f, err
	}
	if f.Harness, err = c.key(ctx, harnessKey); err != nil {
		return f, err
	}
	disk, err := c.key(ctx, diskKey)
	if err != nil {
		return f, err
	}
	f.Room = room(disk)
	return f, nil
}

// key reads a config-key the cluster's start stored, and "" for none.
func (c *cluster) key(ctx context.Context, name string) (string, error) {
	out, _, err := c.MonCommand(ctx, fmt.Appendf(nil, `{"prefix":"config-key get","key":%q}`, name))
	if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		return "", fmt.Errorf("reading %s: %w", name, err)
	}
	return string(out), nil
}

// version is the version its monitors run, as they print it.
func (c *cluster) version(ctx context.Context) (string, error) {
	var v struct {
		Version string `json:"version"`
	}
	err := c.mon(ctx, &v, "version", nil)
	return v.Version, err
}

// used is the share of its raw space the cluster has used.
func (c *cluster) used(ctx context.Context) (float64, error) {
	var df struct {
		Stats struct {
			Used float64 `json:"total_used_raw_ratio"`
		} `json:"stats"`
	}
	err := c.mon(ctx, &df, "df", nil)
	return df.Stats.Used, err
}

// room is what the filesystem of dir has left, or nil when this host, or the
// container the run is in, has no such directory.
func room(dir string) *uint64 {
	var st syscall.Statfs_t
	if dir == "" || syscall.Statfs(dir, &st) != nil {
		return nil
	}
	return new(st.Bavail * uint64(st.Bsize)) //nolint:gosec // a block size is positive
}

// errFull is a cluster too full to run specs on. At 95 % Ceph holds every
// write back, without an error, until there is room.
var errFull = errors.New("the cluster's disk is full")

// health is what keeps a cluster from being the checkout's to run specs on.
type health struct {
	// other is how it differs from what the checkout pins. It may be sound, and
	// right for another checkout.
	other error
	// broken is why no run can use it.
	broken error
}

func (h health) err() error { return errors.Join(h.other, h.broken) }

// judge holds f to the cluster s describes.
func judge(s site, f facts) health {
	var other, broken []error
	if f.FSID != s.fsid {
		broken = append(broken, fmt.Errorf("its id is %s, and %s says %s: it was replaced", f.FSID, filepath.Join(s.Dir, "fsid"), s.fsid))
	}
	if f.Harness != s.Harness {
		other = append(other, errors.New("it was built from other hack/rooket values than this checkout's"))
	}
	for _, kind := range slices.Sorted(maps.Keys(f.Versions)) {
		for v := range f.Versions[kind] {
			if !strings.HasPrefix(v, "ceph version "+s.Version+" ") {
				other = append(other, fmt.Errorf("its %s daemons run %q, not the pinned %s", kind, v, s.Version))
			}
		}
	}
	if len(f.Versions["osd"]) == 0 {
		broken = append(broken, errors.New("no OSD reports a version"))
	}
	for _, o := range f.OSDs {
		if o.Up == 0 || o.In == 0 {
			broken = append(broken, fmt.Errorf("osd.%d is not up and in", o.ID))
		}
	}
	return health{other: errors.Join(other...), broken: errors.Join(append(broken, space(f))...)}
}

// space returns why f's cluster has too little room: it has used its share, or
// the host has none for its disk to grow into.
func space(f facts) error {
	var errs []error
	if f.Used >= maxUsed {
		errs = append(errs, fmt.Errorf("%w: %.0f %% of its space is used, and the limit is %.0f %%", errFull, f.Used*100, maxUsed*100))
	}
	if f.Room != nil && *f.Room < minRoom {
		errs = append(errs, fmt.Errorf("%w: the host has %d MiB left where the OSD's disk is", errFull, *f.Room>>20))
	}
	return errors.Join(errs...)
}

// check is the health check.
func (c *cluster) check(ctx context.Context) health {
	f, err := c.facts(ctx)
	if err != nil {
		return health{broken: err}
	}
	h := judge(c.site, f)
	h.broken = errors.Join(h.broken, c.probe(ctx))
	return h
}

// probe writes an object, reads it back, passes it to an object class and
// deletes it.
func (c *cluster) probe(ctx context.Context) (err error) {
	ctx, cancel := context.WithTimeoutCause(ctx, probeLimit, fmt.Errorf("a probe object took over %s", probeLimit))
	defer cancel()
	defer func() {
		if err != nil {
			err = fmt.Errorf("the probe object: %w", errors.Join(err, context.Cause(ctx)))
		}
	}()
	pool, err := c.Pool(ctx, scratchPool, "check-cluster")
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, pool.Close()) }()
	const body = "probe"
	oid := checkrun.NewRun(time.Now())
	w := radosclient.NewWriteOp()
	w.WriteFull([]byte(body))
	if _, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone); err != nil {
		return fmt.Errorf("writing it: %w", err)
	}
	r := radosclient.NewReadOp()
	data := r.Read(0, uint64(len(body)+1))
	if _, err := pool.Read(ctx, oid, r, radosclient.OpFlagNone); err != nil {
		return fmt.Errorf("reading it: %w", err)
	}
	if got := string(data.Data[:data.N]); got != body {
		return fmt.Errorf("it holds %q, not %q", got, body)
	}
	if err := pool.LockExclusive(ctx, oid, "probe", "probe", "", time.Minute, 0); err != nil {
		return fmt.Errorf("the lock class: %w", err)
	}
	rm := radosclient.NewWriteOp()
	rm.Remove()
	if _, err := pool.Write(ctx, oid, rm, radosclient.OpFlagNone); err != nil {
		return fmt.Errorf("deleting it: %w", err)
	}
	return nil
}
