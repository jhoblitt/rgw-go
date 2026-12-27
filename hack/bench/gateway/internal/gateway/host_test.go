package gateway_test

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing/fstest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/gateway/internal/gateway"
	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

const (
	release       = "tentacle"
	pod           = "rook-ceph-rgw-ceph-objectstore-a-6d9f8b7c5-x2x4z"
	radosgwEntity = "client.rgw.ceph.objectstore.a"
	// rgwGoPid is the rgw-go's pid on the host.
	rgwGoPid = "777"
)

// runStart names the run directory, gateway-<gateway>-20261013T071145Z.
var runStart = time.Date(2026, 10, 13, 7, 11, 45, 0, time.UTC)

// host is what a run reads of its host: a repository with the files that the
// release's hack/rooket scripts and elbencho-build.sh leave in it, and /proc.
type host struct {
	repo string
	proc fstest.MapFS
}

func newHost() *host {
	GinkgoHelper()
	h := &host{
		repo: GinkgoT().TempDir(),
		proc: fstest.MapFS{
			"meminfo":              {Data: []byte("MemTotal:       65007268 kB\nMemFree:        12345678 kB\n")},
			"cpuinfo":              {Data: []byte("processor\t: 0\nmodel name\t: AMD Ryzen 9 7950X3D 16-Core Processor\n")},
			"loadavg":              {Data: []byte("0.69 0.74 1.03 2/1203 98765\n")},
			"sys/kernel/osrelease": {Data: []byte("7.2.8-100.fc43.x86_64\n")},
			rgwGoPid + "/comm":     {Data: []byte("rgw-go\n")},
			rgwGoPid + "/cmdline": {Data: []byte(strings.Join([]string{
				"/repo/bin/rgw-go", "serve", "--metrics-addr=127.0.0.1:9481", "--", "--id", "rgw.rgw-go",
				"--rgw-frontends=beast endpoint=127.0.0.1:7481", "",
			}, "\x00"))},
		},
	}
	h.write("hack/rooket/out/tentacle/ceph.conf", "[global]\n")
	h.write("hack/rooket/out/tentacle/image", "quay.io/ceph/ceph:v20.2.4\n")
	h.write("hack/rooket/out/tentacle/manifest.json", `{"realm":"ceph-objectstore","zonegroup":"ceph-objectstore",`+
		`"zone":"ceph-objectstore","pools":{"data":"ceph-objectstore.rgw.buckets.data","index":"ceph-objectstore.rgw.buckets.index"}}`)
	h.write("hack/bench/out/elbencho.commit", "0637a922cbb71d56625f553750dbfbf12e5f0167 3.0-25 docker.io/library/alpine:3.24.2@sha256:294b\n"+
		"gcc-15.2.0-r2 musl-1.2.5-r10\n")
	// The release's own chart values, whose rgwConfig are the parity options.
	values, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "rooket", release, "values", "rook-ceph-cluster.yaml"))
	Expect(err).NotTo(HaveOccurred())
	h.write("hack/rooket/tentacle/values/rook-ceph-cluster.yaml", string(values))
	return h
}

// write writes the file name of the repository.
func (h *host) write(name, content string) {
	GinkgoHelper()
	path := filepath.Join(h.repo, name)
	Expect(os.MkdirAll(filepath.Dir(path), 0o750)).To(Succeed())
	Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
}

// config is a checked run of gw on the host's repository with s, through a
// rooket that there is none of.
func (h *host) config(gw string, s gateway.Settings) gateway.Config {
	GinkgoHelper()
	s.Release, s.Gateway, s.Repo, s.GoTags = release, gw, h.repo, "ceph_preview"
	s.Rooket = filepath.Join(h.repo, "no-rooket")
	cfg, err := s.Check()
	Expect(err).NotTo(HaveOccurred())
	return cfg
}

// state is the state of a run of cfg that has learned where its gateway and
// the radosgw serve.
func (h *host) state(cfg gateway.Config) gateway.State {
	f := gateway.Facts{
		ClusterImage: "quay.io/ceph/ceph:v20.2.4", CephVersion: "20.2.4", RadosgwEndpoint: "http://10.89.0.34:80", RadosgwEntity: radosgwEntity,
		Endpoint: "http://10.89.0.34:80", Target: "pod:" + pod, Frontends: "beast port=80 tcp_nodelay=1", APIName: "ceph-objectstore",
		Placement: "default-placement", Idle: 8220119040, Log: slog.New(slog.NewJSONHandler(GinkgoWriter, nil)),
	}
	if cfg.Gateway == "rgw-go" {
		f.Endpoint, f.Target, f.Frontends = "http://127.0.0.1:7481", "pid:"+rgwGoPid, "beast endpoint=127.0.0.1:7481"
	}
	return gateway.NewState(cfg, runStart, f)
}

// runner is a Runner on the host. Its commands are real ones.
func (h *host) runner() *gateway.Runner {
	r := gateway.NewRunner(io.Discard, GinkgoWriter, func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) })
	r.Proc = h.proc
	r.Now = func() time.Time { return runStart }
	return r
}

// line is a command as the goldens write it: the environment the run gives
// it, then its command line, the run directory written DIR and the
// repository REPO.
func (h *host) line(st gateway.State, c harness.Cmd) string {
	line := strings.Join(append(slices.Clone(c.Env), c.String()), " ")
	return strings.ReplaceAll(strings.ReplaceAll(line, st.Dir(), "DIR"), h.repo, "REPO")
}

// procStat is a /proc/<pid>/stat line of a process named comm that has used
// utime and stime clock ticks.
func procStat(comm string, utime, stime int) string {
	return fmt.Sprintf("1 (%s) S 1 1 1 0 -1 4194560 12345 0 0 0 %d %d 0 0 20 0 21 0 123456 0 0\n", comm, utime, stime)
}

// procStatus is a /proc/<pid>/status with threads and rss KiB resident.
func procStatus(threads, rss int) string {
	return fmt.Sprintf("Name:\tproc\nState:\tS (sleeping)\nVmRSS:\t%d kB\nThreads:\t%d\n", rss, threads)
}

func golden(name string) string {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join("testdata", name))
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}
