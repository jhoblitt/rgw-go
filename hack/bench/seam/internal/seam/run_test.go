package seam_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing/fstest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/seam/internal/seam"
	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

const (
	// clusterImage is the image the specs' cluster runs, another release than
	// floorImage, the image of the librados their benchmark links, so that a
	// sweep also runs the cluster image's floor.
	clusterImage = "quay.io/ceph/ceph:v20.2.4"
	floorImage   = "quay.io/ceph/ceph:v19.2.7"
)

// proc is a host's /proc.
func proc() fstest.MapFS {
	return fstest.MapFS{
		"meminfo":              {Data: []byte("MemTotal:       65007132 kB\nMemFree:        12345678 kB\n")},
		"cpuinfo":              {Data: []byte("processor\t: 0\nmodel name\t: AMD Ryzen 9 7950X3D 16-Core Processor\n\nprocessor\t: 1\nmodel name\t: other\n")},
		"loadavg":              {Data: []byte("0.98 0.96 1.31 2/1203 98765\n")},
		"sys/kernel/osrelease": {Data: []byte("7.2.8-100.fc43.x86_64\n")},
	}
}

// repository is a repository that holds squid's rooket output and the Ceph tag
// of its chart values.
func repository(tag string) string {
	GinkgoHelper()
	repo := GinkgoT().TempDir()
	for name, content := range map[string]string{
		"hack/rooket/out/squid/ceph.conf":                 "[global]\n",
		"hack/rooket/out/squid/image":                     clusterImage + "\n",
		"hack/rooket/squid/values/rook-ceph-cluster.yaml": "cephImage:\n  repository: quay.io/ceph/ceph\n  tag: " + tag + "\ncephBlockPools: []\n",
	} {
		path := filepath.Join(repo, name)
		Expect(os.MkdirAll(filepath.Dir(path), 0o750)).To(Succeed())
		Expect(os.WriteFile(path, []byte(content), 0o600)).To(Succeed())
	}
	return repo
}

// config is squid's checked settings s in repo, through a rooket that there is
// none of.
func config(repo string, s seam.Settings) seam.Config {
	GinkgoHelper()
	s.Release, s.Repo, s.Rooket = "squid", repo, filepath.Join(repo, "no-rooket")
	cfg, err := s.Check()
	Expect(err).NotTo(HaveOccurred())
	return cfg
}

func state(cfg seam.Config) seam.State {
	return seam.NewState(cfg, runStart, clusterImage, floorImage, "19.2.7")
}

var _ = Describe("a run's benchmark processes", func() {
	It("are the cell in each mode under the limiter, in the limiter re-run", func() {
		repo := repository("v19.2.7")
		cfg := config(repo, seam.Settings{Limiter: "1"})
		st := state(cfg)
		bin := filepath.Join(repo, "hack", "bench", "out", "squid", "seam.test")
		Expect(cfg.Build()).To(Equal(harness.Cmd{Name: "go", Args: []string{
			"-C", repo, "test", "-c", "-tags=ceph_preview,integration", "-o", bin, "./test/bench/seam",
		}}))
		ps := st.Processes()
		Expect(ps).To(HaveLen(3))
		for i, mode := range []string{"sync", "callback", "pipe"} {
			Expect(ps[i]).To(Equal(seam.Process{
				Path:  bin,
				Args:  cfg.BenchArgs(mode, filepath.Join(st.Dir(), "overbudget-"+mode+".jsonl"), cfg.CellArgs()),
				Env:   []string{"RGW_GO_TEST_CEPH_CONF=" + filepath.Join(repo, "hack/rooket/out/squid/ceph.conf")},
				Limit: 364 * time.Second,
			}), "mode %s", mode)
		}
		Expect(st.Dir()).To(Equal(filepath.Join(repo, "hack/bench/out/squid/seam-20261012T210509Z-limited")))

		other := config(repo, seam.Settings{Limiter: "1", InflightBytes: "67108864"})
		Expect(state(other).Dir()).To(HaveSuffix("-limited-67108864"))
		Expect(state(other).Processes()[0].Args).To(ContainElement("-inflight-bytes=67108864"))
	})

	It("take BENCH_TIME, their cell and their results file, in the sweep", func() {
		repo := repository("v19.2.7")
		st := state(config(repo, seam.Settings{Quick: "1"}))
		ps := st.Processes()
		Expect(ps[0].Args).To(Equal([]string{
			"-test.run", "^$", "-test.bench", "BenchmarkSeam", "-test.timeout", "440s", "-test.benchtime", "5s",
			"-mode=sync", "-results=" + filepath.Join(st.Dir(), "seam-sync.jsonl"), "-shapes=headread4k", "-conc=16",
		}))
		Expect(ps[0].Limit).To(Equal(350 * time.Second))
		Expect(ps[len(ps)-1].Args).To(Equal([]string{
			"-test.run", "^$", "-test.bench", "BenchmarkSeam", "-test.timeout", "440s", "-test.benchtime", "5s",
			"-mode=pipe", "-shapes=read4k", "-conc=256", "-test.cpuprofile=" + filepath.Join(st.Dir(), "cpu-pipe-read4k-256.pprof"),
		}), "the CPU profile's process appends its cells nowhere")
		Expect(st.Report()).To(Equal(harness.Cmd{Name: "go", Args: []string{
			"-C", repo, "run", "-tags=ceph_preview", "./hack/bench/report", "seam", "--dir", st.Dir(),
		}}))
	})

	DescribeTable("are the plan's, each with the plan's limit",
		func(quick, plan string) {
			st := state(config(repository("v19.2.7"), seam.Settings{Quick: quick}))
			var want, got []string
			for line := range strings.Lines(golden(plan)) {
				if strings.HasPrefix(line, "bench ") {
					want = append(want, line)
				}
			}
			for _, p := range st.Processes() {
				at := slices.IndexFunc(p.Args, func(a string) bool { return strings.HasPrefix(a, "-mode=") })
				cell := p.Args[at+1:]
				results := ""
				if file, ok := strings.CutPrefix(cell[0], "-results="+st.Dir()+"/"); ok {
					cell, results = cell[1:], " -> "+file
				}
				got = append(got, fmt.Sprintf("bench %s: %s%s (limit %d s)\n", strings.TrimPrefix(p.Args[at], "-mode="),
					strings.ReplaceAll(strings.Join(cell, " "), st.Dir()+"/", ""), results, int64(p.Limit/time.Second)))
			}
			Expect(got).To(Equal(want))
		},
		Entry("the sweep's", "", "plan-sweep.txt"),
		Entry("the quick sweep's", "1", "plan-sweep-quick.txt"),
	)
})

var _ = Describe("a sweep's floor runs", func() {
	var (
		repo string
		runs []seam.FloorRun
	)

	named := func(run string) seam.FloorRun {
		GinkgoHelper()
		i := slices.IndexFunc(runs, func(r seam.FloorRun) bool { return slices.Contains(r.Measured, run) })
		Expect(i).NotTo(Equal(-1), run)
		return runs[i]
	}

	BeforeEach(func() {
		repo = repository("v19.2.7")
		runs = state(config(repo, seam.Settings{Quick: "1"})).FloorRuns()
	})

	It("read a set a write wrote for them, and remove it", func() {
		r := named("floor-read4k-16-single-v19.2.7")
		Expect(r.Image).To(Equal(floorImage))
		Expect(r.Wait).To(BeEmpty())
		Expect(r.Set).To(Equal([]string{
			"-N", "bench-floor-4096", "bench", "600", "write", "-t", "16", "-b", "4096", "--max-objects", "16",
			"--no-cleanup", "--no-hints", "--run-name", "floor-read4k-16-single-v19.2.7",
		}))
		Expect(r.Measured).To(Equal([]string{
			"-N", "bench-floor-4096", "bench", "5", "rand", "-t", "16", "--run-name", "floor-read4k-16-single-v19.2.7", "--no-verify",
		}))
		Expect(r.Cleanup).To(Equal([]string{"-N", "bench-floor-4096", "cleanup", "--run-name", "floor-read4k-16-single-v19.2.7", "-t", "64"}))
	})

	It("write 4 MiB objects by their count without hints, capped at 600 s, once the pool has the room", func() {
		r := named("floor-write4m-16-before-v19.2.7")
		Expect(r.Wait).To(Equal("the write4m floor at 16"))
		Expect(r.Set).To(BeNil())
		Expect(r.Seconds).To(Equal(int64(600)))
		Expect(r.Measured).To(Equal([]string{
			"-N", "bench-floor-4194304", "bench", "600", "write", "-t", "16", "--run-name", "floor-write4m-16-before-v19.2.7",
			"-b", "4194304", "--no-cleanup", "--no-hints", "--max-objects", "100",
		}))
	})

	It("skip the cluster image's where the cluster runs the floor image", func() {
		Expect(runs).To(HaveLen(14))
		same := seam.NewState(config(repo, seam.Settings{Quick: "1"}), runStart, floorImage, floorImage, "19.2.7").FloorRuns()
		Expect(same).To(HaveLen(10), "less the 4 from the cluster's image")
		Expect(same).To(HaveEach(HaveField("Image", floorImage)))
	})

	It("run in a container named for the process, against the release's rooket output", func() {
		st := state(config(repo, seam.Settings{Quick: "1"}))
		c := st.Container(777, 2, floorImage, 5, "-N", "bench-floor-4096", "bench")
		Expect(c).To(Equal(seam.Container{
			Engine: "podman", Name: "rgw-go-bench-floor-777-2", Limit: 305 * time.Second,
			Args: []string{
				"--network", "host", "--hostname", "rgw-go-bench-floor", "-v", filepath.Join(repo, "hack/rooket/out/squid") + ":/etc/ceph:ro", floorImage,
				"rados", "-c", "/etc/ceph/ceph.conf", "-k", "/etc/ceph/ceph.client.admin.keyring",
				"--rados-osd-op-timeout=120", "--rados-mon-op-timeout=120", "-p", "rgw-go-test", "-N", "bench-floor-4096", "bench",
			},
		}))
		Expect(st.Container(777, 3, floorImage, 0).Limit).To(Equal(300*time.Second), "a cleanup's window is 0")
		Expect(st.Container(777, 4, floorImage, 600).Limit).To(Equal(900 * time.Second))
	})

	// The outputs are rados bench's own, of each release.
	DescribeTable("read rados bench's summary into floor.jsonl's line",
		func(run, file, want string) {
			line, err := named(run).Line([]byte(golden(file)))
			Expect(err).NotTo(HaveOccurred())
			Expect(json.Marshal(line)).To(BeEquivalentTo(want))
		},
		Entry("squid's write", "floor-write4k-256-before-v19.2.7", "squid-write.txt",
			`{"kind":"floor","tool":"rados bench","image":"quay.io/ceph/ceph:v19.2.7","shape":"write4k","op":"write","size":4096,"conc":256,"bracket":"before","seconds":5,"max_objects":0,"objects":0,"ops":2062,"elapsed_s":2.00533,"ops_per_sec":1028.2596879316623,"mean_us":3882.23,"bandwidth_mbps":4.01664}`),
		Entry("squid's rand", "floor-read4k-256-before-v19.2.7", "squid-rand.txt",
			`{"kind":"floor","tool":"rados bench","image":"quay.io/ceph/ceph:v19.2.7","shape":"read4k","op":"rand","size":4096,"conc":256,"bracket":"before","seconds":5,"max_objects":0,"objects":256,"ops":19651,"elapsed_s":2.00054,"ops_per_sec":9822.847831085606,"mean_us":404.381,"bandwidth_mbps":38.3704}`),
		Entry("tentacle's write", "floor-write4k-256-single-v20.2.4", "tentacle-write.txt",
			`{"kind":"floor","tool":"rados bench","image":"quay.io/ceph/ceph:v20.2.4","shape":"write4k","op":"write","size":4096,"conc":256,"bracket":"","seconds":5,"max_objects":0,"objects":0,"ops":11790,"elapsed_s":2.00252,"ops_per_sec":5887.581647124623,"mean_us":678.1619999999999,"bandwidth_mbps":22.9984}`),
		Entry("tentacle's rand", "floor-read4k-256-single-v20.2.4", "tentacle-rand.txt",
			`{"kind":"floor","tool":"rados bench","image":"quay.io/ceph/ceph:v20.2.4","shape":"read4k","op":"rand","size":4096,"conc":256,"bracket":"","seconds":5,"max_objects":0,"objects":256,"ops":48297,"elapsed_s":2.00008,"ops_per_sec":24147.534098636053,"mean_us":163.542,"bandwidth_mbps":94.3265}`),
	)

	DescribeTable("fail on an output with no summary to divide by",
		func(edit func(string) string, want string) {
			_, err := named("floor-write4k-16-single-v19.2.7").Line([]byte(edit(golden("tentacle-write.txt"))))
			Expect(err).To(MatchError(want))
		},
		Entry("one cut short before it", func(s string) string { s, _, _ = strings.Cut(s, "Total time run:"); return s },
			"no time run\nno bandwidth\nno mean latency\nno operations made"),
		Entry("one cut short within it", func(s string) string { s, _, _ = strings.Cut(s, "Write size:"); return s },
			"no bandwidth\nno mean latency"),
		Entry("a time run of zero", func(s string) string { return strings.Replace(s, "2.00252", "0", 1) },
			"the time run, 0 s, is no time to divide by"),
		Entry("a bandwidth that is no number", func(s string) string { return strings.Replace(s, "22.9984", "nan", 1) },
			`the bandwidth, "nan", is not a number`),
	)

	It("report the end of the output of one that failed", func() {
		Expect(seam.LastLines([]byte(golden("tentacle-write.txt")), 2)).To(Equal("Max latency(s):         0.0836879\nMin latency(s):         0.000172923"))
		Expect(seam.LastLines(nil, 5)).To(BeEmpty())
	})
})

var _ = Describe("the floor's release", func() {
	It("is the one rados --version names", func() {
		Expect(seam.RadosVersion(golden("squid-version.txt"))).To(Equal("19.2.7"))
		Expect(seam.RadosVersion(golden("tentacle-version.txt"))).To(Equal("20.2.4"))
		Expect(seam.RadosVersion("")).To(BeEmpty())
	})

	It("is that of the librados the benchmark links, unless BENCH_FLOOR_IMAGE names an image", func() {
		repo := repository("v19.2.7")
		Expect(config(repo, seam.Settings{}).FloorImageFor("19.2.7")).To(Equal("quay.io/ceph/ceph:v19.2.7"))
		Expect(config(repo, seam.Settings{FloorImage: "registry.local/ceph:v19.2.7"}).FloorImageFor("19.2.7")).To(Equal("registry.local/ceph:v19.2.7"))
	})

	It("is read off the library ldd lists and the version of the package that owns it", func() {
		Expect(seam.LinkedPath("\tlinux-vdso.so.1 (0x00007ffd)\n\tlibrados.so.2 => /usr/lib64/librados.so.2 (0x00007f12)\n")).To(Equal("/usr/lib64/librados.so.2"))
		Expect(seam.LinkedPath("\tlibc.so.6 => /lib64/libc.so.6 (0x00007f)\n")).To(BeEmpty())
		Expect(seam.DebUpstream("2:19.2.7-0ubuntu1")).To(Equal("19.2.7"))
		Expect(seam.DebUpstream("20.2.4-1~bpo12+1")).To(Equal("20.2.4"))
	})
})

var _ = Describe("env.json", func() {
	It("has the sweep's host, images and settings, in the order the report has always read", func() {
		repo := repository("v19.2.7")
		cfg := config(repo, seam.Settings{})
		env, err := state(cfg).Environment(proc(), runStart, func(name string) string {
			return map[string]string{"ROOKET_VERSION": "rooket v1.2.3", "GOMAXPROCS": "8"}[name]
		}, "/usr/lib64/librados.so.2.0.0", "19.2.7")
		Expect(err).NotTo(HaveOccurred())
		got, err := json.MarshalIndent(env, "", "  ")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(fmt.Sprintf(`{
  "release": "squid",
  "ceph_version": "19.2.7",
  "cluster_image": "quay.io/ceph/ceph:v20.2.4",
  "floor_image": "quay.io/ceph/ceph:v19.2.7",
  "floor_image_version": "19.2.7",
  "librados_version": "19.2.7",
  "librados_path": "/usr/lib64/librados.so.2.0.0",
  "floor_no_hints": true,
  "date": "2026-10-12T21:05:09Z",
  "rooket_version": "rooket v1.2.3",
  "nproc": %d,
  "mem_total_kib": 65007132,
  "cpu": "AMD Ryzen 9 7950X3D 16-Core Processor",
  "kernel": "7.2.8-100.fc43.x86_64",
  "go_version": "",
  "host_librados": "",
  "git_describe": "",
  "gomaxprocs": "8",
  "bench_time": "20s",
  "floor_seconds": 20,
  "conc": "1,16,64,256,512",
  "large_conc": "1,4,16",
  "write4m_objects": 1000,
  "over_objects": 640,
  "objecter_inflight_ops": "",
  "objecter_inflight_op_bytes": "",
  "pool_max_avail": 0,
  "load": "0.98 0.96 1.31",
  "repo": %q,
  "rooket": %q,
  "go_tags": "ceph_preview"
}`, runtime.NumCPU(), repo, cfg.Rooket)))
	})

	It("has the limiter's bound and none of the sweep's settings, in the limiter re-run", func() {
		repo := repository("v19.2.7")
		env, err := state(config(repo, seam.Settings{Limiter: "1"})).Environment(proc(), runStart, func(string) string { return "" }, "/lib", "19.2.7")
		Expect(err).NotTo(HaveOccurred())
		got, err := json.Marshal(env)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(And(ContainSubstring(`"limited":true,"inflight_bytes":104857600,`), ContainSubstring(`"gomaxprocs":"unset"`)))
		for _, key := range []string{"floor_", "bench_time", "conc", "write4m_objects"} {
			Expect(string(got)).NotTo(ContainSubstring(`"` + key))
		}
	})

	It("records an empty BENCH_LARGE_CONC", func() {
		empty := ""
		env, err := state(config(repository("v19.2.7"), seam.Settings{LargeConc: &empty})).
			Environment(proc(), runStart, func(string) string { return "" }, "/lib", "19.2.7")
		Expect(err).NotTo(HaveOccurred())
		Expect(env.LargeConc).To(HaveValue(BeEmpty()))
	})

	It("is refused for chart values whose Ceph tag is no version", func() {
		_, err := state(config(repository("latest"), seam.Settings{})).Environment(proc(), runStart, func(string) string { return "" }, "/lib", "19.2.7")
		Expect(err).To(MatchError(ContainSubstring(`cephImage.tag "latest" is not a vX.Y.Z version`)))
	})
})

var _ = Describe("Runner.Run", func() {
	It("fails before it creates the run directory when the cluster is not up", func(ctx SpecContext) {
		repo := repository("v19.2.7")
		out := filepath.Join(repo, "hack", "rooket", "out", "squid")
		Expect(os.Remove(filepath.Join(out, "image"))).To(Succeed())
		Expect(seam.NewRunner(io.Discard, io.Discard, nil).Run(ctx, config(repo, seam.Settings{Limiter: "1"}))).To(MatchError(fmt.Sprintf(
			"no %s or %s: run make cluster-up RELEASE=squid", filepath.Join(out, "ceph.conf"), filepath.Join(out, "image"))))
		Expect(filepath.Join(repo, "hack", "bench")).NotTo(BeAnExistingFile())
	})

	It("fails when the benchmark does not build, in its result and in sweep.log", func(ctx SpecContext) {
		// The repository has no Go module, so the go command refuses the build.
		repo := repository("v19.2.7")
		r := seam.NewRunner(io.Discard, GinkgoWriter, func(w io.Writer) slog.Handler { return slog.NewJSONHandler(w, nil) })
		r.Now = func() time.Time { return runStart }
		cfg := config(repo, seam.Settings{Limiter: "1"})
		Expect(r.Run(ctx, cfg)).To(MatchError(HavePrefix("building " + cfg.Bin() + ": ")))
		log, err := os.ReadFile(filepath.Join(cfg.Dir(runStart), "sweep.log"))
		Expect(err).NotTo(HaveOccurred())
		Expect(string(log)).To(And(
			ContainSubstring(fmt.Sprintf(`"msg":"seam limiter re-run","release":"squid","cluster_image":"quay.io/ceph/ceph:v20.2.4","dir":%q,`+
				`"inflight_bytes":104857600,"config":"","repo":%q`, cfg.Dir(runStart), repo)),
			ContainSubstring(`"level":"ERROR","msg":"the limiter re-run failed","error":"building `)))
	})
})

var _ = Describe("ExitStatus", func() {
	DescribeTable("is a failed benchmark process's own, as the shell reports it",
		func(ctx SpecContext, script string, want int) {
			err := exec.CommandContext(ctx, "/bin/sh", "-c", script).Run()
			failure := seam.ProcessFailure("sync", fmt.Errorf("%w of 6m4s: %w", seam.ErrStopped, err))
			Expect(seam.ExitStatus(ctx, failure)).To(Equal(want))
			Expect(seam.ExitStatus(ctx, errors.Join(failure, errors.New("a removal that failed too")))).To(Equal(want))
		},
		Entry("its exit status", "exit 3", 3),
		Entry("128 and the signal that ended it", "kill -TERM $$", 143),
	)

	It("is 1 for any other failure, a floor run's among them, and 0 for none", func(ctx SpecContext) {
		err := exec.CommandContext(ctx, "/bin/sh", "-c", "exit 3").Run()
		Expect(seam.ExitStatus(ctx, fmt.Errorf("rados bench failed: %w", err))).To(Equal(1))
		Expect(seam.ExitStatus(ctx, seam.ProcessFailure("sync", errors.New("starting seam.test: no such file")))).To(Equal(1))
		Expect(seam.ExitStatus(ctx, nil)).To(BeZero())
	})
})
