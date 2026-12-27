package gateway

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

// ordered is a JSON object whose keys keep their order, as jq writes one.
type ordered []struct {
	key   string
	value any
}

func (o ordered) MarshalJSON() ([]byte, error) {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, kv := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		key, err := json.Marshal(kv.key)
		if err != nil {
			return nil, err
		}
		value, err := json.Marshal(kv.value)
		if err != nil {
			return nil, err
		}
		b.Write(key)
		b.WriteByte(':')
		b.Write(value)
	}
	b.WriteByte('}')
	return b.Bytes(), nil
}

// with is o and key, last.
func (o ordered) with(key string, value any) ordered {
	return append(o, struct {
		key   string
		value any
	}{key, value})
}

// entityConfig is one entity's parity options in config.json, and the
// command that read them.
type entityConfig struct {
	Source  string  `json:"source"`
	Options ordered `json:"options"`
}

// writeConfig writes config.json: every parity option as each gateway's
// entity holds it, the radosgw's as config show reads what the running
// radosgw uses, rgw-go's as config get. A value that cannot be read is
// recorded empty.
func (r *Runner) writeConfig(ctx context.Context, st *state) error {
	config := map[string]entityConfig{}
	for _, entity := range []string{st.radosgwEntity, rgwGoEntity} {
		mode := "get"
		if entity == st.radosgwEntity {
			mode = "show"
		}
		ec := entityConfig{Source: "config " + mode}
		for _, o := range st.parity {
			out, err := st.cl.Ceph(ctx, "config", mode, entity, o.name)
			if err != nil {
				st.log.WarnContext(ctx, "cannot read a parity option", slog.String("entity", entity), slog.String("option", o.name),
					slog.Any("error", err))
			}
			ec.Options = ec.Options.with(o.name, strings.TrimRight(string(out), "\n"))
		}
		config[entity] = ec
	}
	return harness.WriteJSON(filepath.Join(st.dir, "config.json"), config)
}

// Environment is a run's env.json: the host, the cluster, the gateway and the
// settings it ran with, which hack/bench/report reads and compares across
// runs. Its keys are in the order gateway comparisons have always written
// them.
type Environment struct {
	Release          string  `json:"release"`
	Gateway          string  `json:"gateway"`
	CephVersion      string  `json:"ceph_version"`
	ClusterImage     string  `json:"cluster_image"`
	Endpoint         string  `json:"endpoint"`
	APIName          string  `json:"api_name"`
	Frontends        string  `json:"frontends"`
	TCPNoDelay       string  `json:"tcp_nodelay"`
	PoolMaxAvail     int64   `json:"pool_max_avail"`
	Datasets         ordered `json:"datasets"`
	Sampled          string  `json:"sampled"`
	RadosgwEntity    string  `json:"radosgw_entity"`
	RgwGoFlags       string  `json:"rgw_go_flags"`
	GODEBUG          string  `json:"godebug"`
	GOMAXPROCS       string  `json:"gomaxprocs"`
	Date             string  `json:"date"`
	Smoke            string  `json:"smoke"`
	Seconds          int64   `json:"seconds"`
	Conc             string  `json:"conc"`
	PutObjects       int64   `json:"put_objects"`
	GetObjects       int64   `json:"get_objects"`
	LargeThreads     int64   `json:"large_threads"`
	LargeObjects     int64   `json:"large_objects"`
	ListThreads      int64   `json:"list_threads"`
	ListObjects      int64   `json:"list_objects"`
	CompClass        string  `json:"comp_class"`
	VerObjects       int64   `json:"ver_objects"`
	Elbencho         string  `json:"elbencho"`
	ElbenchoCommit   string  `json:"elbencho_commit"`
	ElbenchoImage    string  `json:"elbencho_image"`
	ElbenchoPackages string  `json:"elbencho_packages"`
	RooketVersion    string  `json:"rooket_version"`
	NProc            int     `json:"nproc"`
	MemTotalKiB      int64   `json:"mem_total_kib"`
	CPU              string  `json:"cpu"`
	Kernel           string  `json:"kernel"`
	GoVersion        string  `json:"go_version"`
	GitDescribe      string  `json:"git_describe"`
	ClkTck           int     `json:"clk_tck"`
	Load             string  `json:"load"`
	// The effective settings that name no measured quantity, and the config
	// file the settings were read from, when one was.
	Repo   string `json:"repo"`
	Rooket string `json:"rooket"`
	GoTags string `json:"go_tags"`
	Config string `json:"config,omitzero"`
}

// writeEnvironment writes env.json.
func (r *Runner) writeEnvironment(ctx context.Context, st *state) error {
	env, err := st.environment(r.Proc, r.Now(), r.Getenv)
	if err != nil {
		return err
	}
	if out, err := harness.Output(ctx, r.Exec, r.LocalTimeout, harness.Cmd{Name: st.elbencho, Args: []string{"--version"}}); err == nil {
		env.Elbencho = elbenchoVersion(string(out))
	}
	if env.RooketVersion == "" {
		env.RooketVersion = harness.FirstLine(ctx, r.Exec, r.LocalTimeout,
			harness.Cmd{Name: st.cfg.Rooket, Args: []string{"version"}, Env: st.cl.Env()})
	}
	env.GoVersion = harness.FirstLine(ctx, r.Exec, r.LocalTimeout, harness.Cmd{Name: "go", Args: []string{"version"}})
	env.GitDescribe = harness.FirstLine(ctx, r.Exec, r.LocalTimeout,
		harness.Cmd{Name: "git", Args: []string{"-C", st.cfg.Repo, "describe", "--always", "--dirty"}})
	return harness.WriteJSON(filepath.Join(st.dir, "env.json"), env)
}

// environment is st's Environment at now, from what the run has learned, the
// host's proc and getenv, without what only a command on this host tells: the
// versions of elbencho, of Go and, unless ROOKET_VERSION gives it, of rooket,
// and the repository's commit.
func (st *state) environment(proc fs.FS, now time.Time, getenv func(string) string) (Environment, error) {
	cfg := st.cfg
	memTotal, err := harness.MemTotalKiB(proc)
	if err != nil {
		return Environment{}, err
	}
	load, err := harness.Loadavg(proc)
	if err != nil {
		return Environment{}, err
	}
	kernel, err := fs.ReadFile(proc, "sys/kernel/osrelease")
	if err != nil {
		return Environment{}, fmt.Errorf("reading the kernel release: %w", err)
	}
	var datasets ordered
	for _, p := range cfg.Profiles {
		datasets = datasets.with(p, cfg.Dataset(p))
	}
	env := Environment{
		Release:       cfg.Release,
		Gateway:       cfg.Gateway,
		CephVersion:   st.cephVersion,
		ClusterImage:  st.clusterImage,
		Endpoint:      st.endpoint,
		APIName:       st.apiName,
		Frontends:     st.frontends,
		TCPNoDelay:    st.tcpNoDelay,
		PoolMaxAvail:  st.idle,
		Datasets:      datasets,
		Sampled:       st.target,
		RadosgwEntity: st.radosgwEntity,
		RgwGoFlags:    cfg.RgwGoFlags,
		GOMAXPROCS:    cmp.Or(getenv("GOMAXPROCS"), "unset"),
		Date:          now.UTC().Format("2006-01-02T15:04:05Z"),
		Smoke:         "0",
		Seconds:       cfg.Seconds,
		Conc:          cfg.concWords(),
		PutObjects:    cfg.PutObjects,
		GetObjects:    cfg.GetObjects,
		LargeThreads:  cfg.LargeThreads,
		LargeObjects:  cfg.LargeObjects,
		ListThreads:   cfg.ListThreads,
		ListObjects:   cfg.ListObjects,
		CompClass:     compClass,
		VerObjects:    cfg.VerObjects(),
		NProc:         runtime.NumCPU(),
		MemTotalKiB:   memTotal,
		CPU:           harness.CPUModel(proc),
		Kernel:        strings.TrimSpace(string(kernel)),
		ClkTck:        harness.UserHZ,
		Load:          load,
		Repo:          cfg.Repo,
		Rooket:        cfg.Rooket,
		GoTags:        cfg.GoTags,
		Config:        cfg.ConfigFile,
	}
	if cfg.Gateway == "rgw-go" {
		env.GODEBUG = "gctrace=1"
	}
	if cfg.Smoke {
		env.Smoke = "1"
	}
	env.ElbenchoCommit, env.ElbenchoImage, env.ElbenchoPackages = elbenchoStamp(cfg)
	env.RooketVersion = getenv("ROOKET_VERSION")
	return env, nil
}

// elbenchoVersion is the version that out, what elbencho --version prints, has
// on its line whose second word is Version:, or empty.
func elbenchoVersion(out string) string {
	var versions []string
	for line := range strings.Lines(out) {
		if f := strings.Fields(line); len(f) >= 3 && f[1] == "Version:" {
			versions = append(versions, f[2])
		}
	}
	return strings.Join(versions, "\n")
}

// elbenchoStamp is what hack/bench/out/elbencho.commit, elbencho-build.sh's
// stamp, says of the binary: the commit and the image it was built from, on
// its first line, and the packages it was built with, its second; empty
// where the stamp lacks them.
func elbenchoStamp(cfg Config) (commit, image, packages string) {
	data, err := os.ReadFile(filepath.Join(cfg.Repo, "hack", "bench", "out", "elbencho.commit"))
	if err != nil {
		return "", "", ""
	}
	lines := strings.Split(string(data), "\n")
	if f := strings.Fields(lines[0]); len(f) >= 3 {
		commit, image = f[0], f[2]
	} else if len(f) >= 1 {
		commit = f[0]
	}
	if len(lines) >= 2 {
		packages = lines[1]
	}
	return commit, image, packages
}
