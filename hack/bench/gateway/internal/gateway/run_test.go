package gateway_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/gateway/internal/gateway"
)

var _ = Describe("Runner.Run", func() {
	// A refusal leaves nothing behind, and a run that got past it would fail
	// for want of the host's rooket, with another message.
	DescribeTable("refuses before it runs a command or creates the run directory",
		func(ctx SpecContext, spoil func(h *host), want string) {
			h := newHost()
			spoil(h)
			err := h.runner().Run(ctx, h.config("radosgw", gateway.Settings{}))
			Expect(err).To(MatchError(ContainSubstring(want)))
			Expect(filepath.Join(h.repo, "hack", "bench", "out", release)).NotTo(BeAnExistingFile())
		},
		Entry("a cluster that is not up", func(h *host) {
			Expect(os.Remove(filepath.Join(h.repo, "hack/rooket/out/tentacle/image"))).To(Succeed())
		}, "hack/rooket/out/tentacle/image: run make cluster-up RELEASE=tentacle"),
		Entry("a cluster that is not populated", func(h *host) {
			Expect(os.Remove(filepath.Join(h.repo, "hack/rooket/out/tentacle/manifest.json"))).To(Succeed())
		}, "hack/rooket/out/tentacle/manifest.json; run make populate RELEASE=tentacle first"),
		Entry("chart values with no parity options", func(h *host) {
			h.write("hack/rooket/tentacle/values/rook-ceph-cluster.yaml",
				"cephImage:\n  tag: v20.2.4\ncephObjectStores:\n  - name: ceph-objectstore\n    spec: {}\n")
		}, "has no rgwConfig at cephObjectStores[name=ceph-objectstore].spec.gateway"),
	)

	It("fails with the command that could not run, in its result and in run.log", func(ctx SpecContext) {
		h := newHost()
		cfg := h.config("radosgw", gateway.Settings{})
		err := h.runner().Run(ctx, cfg)
		Expect(err).To(MatchError(And(ContainSubstring("building elbencho failed; see "), ContainSubstring("hack/bench/elbencho-build.sh"))))
		Expect(gateway.ExitStatus(ctx, err)).To(Equal(1))
		log, readErr := os.ReadFile(filepath.Join(cfg.Dir(runStart), "run.log"))
		Expect(readErr).NotTo(HaveOccurred())
		Expect(string(log)).To(And(
			ContainSubstring(`"msg":"gateway comparison","gateway":"radosgw","cluster":"rgw-go-tentacle","profiles":"small-put small-get noop`),
			ContainSubstring(`"level":"ERROR","msg":"the run failed","error":"building elbencho failed`)))
	})
})

var _ = Describe("the gateway a run compares", func() {
	It("is not radosgw while an rgw-go runs against the cluster, so that the radosgw run has the host to itself", func() {
		h := newHost()
		cfg := h.config("radosgw", gateway.Settings{})
		Expect(gateway.RefuseRgwGo(h.proc, cfg)).To(Succeed())
		h.write("hack/rooket/out/tentacle/rgw-go.pid", rgwGoPid+"\n")
		Expect(gateway.RefuseRgwGo(h.proc, cfg)).To(MatchError(
			"an rgw-go runs against rgw-go-tentacle: stop it with make rgw-go-down RELEASE=tentacle, so that the radosgw run has the host to itself"))
	})

	Context("that rgw-go-up.sh started", func() {
		var (
			h  *host
			st gateway.State
		)

		BeforeEach(func() {
			h = newHost()
			h.write("hack/rooket/out/tentacle/rgw-go.pid", rgwGoPid+"\n")
			h.write("hack/rooket/out/tentacle/rgw-go.endpoint", "http://127.0.0.1:7482\n")
			h.write("hack/rooket/out/tentacle/rgw-go.metrics", "127.0.0.1:9481\n")
			st = h.state(h.config("rgw-go", gateway.Settings{}))
		})

		It("is found by the files the script leaves, and its frontends by its command line's last", func() {
			h.proc[rgwGoPid+"/cmdline"].Data = []byte("rgw-go\x00--rgw-frontends=beast endpoint=127.0.0.1:1\x00--rgw-frontends=beast endpoint=127.0.0.1:7482\x00")
			Expect(st.ReadRgwGo(h.proc)).To(Succeed())
			Expect(st.Learned()).To(And(HaveField("Endpoint", "http://127.0.0.1:7482"), HaveField("Target", "pid:777"),
				HaveField("Frontends", "beast endpoint=127.0.0.1:7482")))
			Expect(st.Metrics()).To(Equal("127.0.0.1:9481"))
		})

		It("is refused with no metrics address, or a pid file that has no pid", func() {
			h.write("hack/rooket/out/tentacle/rgw-go.metrics", "\n")
			Expect(st.ReadRgwGo(h.proc)).To(MatchError("rgw-go serves no metrics address, so no CPU profile can be taken"))
			h.write("hack/rooket/out/tentacle/rgw-go.metrics", "127.0.0.1:9481\n")
			h.write("hack/rooket/out/tentacle/rgw-go.pid", "starting\n")
			Expect(st.ReadRgwGo(h.proc)).To(MatchError(ContainSubstring("holds 'starting', not a pid")))
		})
	})

	DescribeTable("serves with TCP_NODELAY on, or is refused",
		func(gw, frontends, want string) {
			h := newHost()
			f := gateway.Facts{Frontends: frontends}
			err := gateway.NewState(h.config(gw, gateway.Settings{}), runStart, f).CheckFrontends()
			if want == "" {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(want))
		},
		Entry("radosgw with the chart values' flags", "radosgw", "beast port=80 tcp_nodelay=1", ""),
		Entry("radosgw without them", "radosgw", "beast port=80",
			"radosgw serves with the frontends 'beast port=80', which leave TCP_NODELAY off, and both gateways run with it on: "+
				"give the radosgw the chart values' rgwCommandFlags with make cluster-up RELEASE=tentacle, then make populate RELEASE=tentacle"),
		Entry("rgw-go, which keeps Go's", "rgw-go", "beast endpoint=127.0.0.1:7481", ""),
		Entry("rgw-go told otherwise", "rgw-go", "beast endpoint=127.0.0.1:7481 tcp_nodelay=0",
			"rgw-go serves with the frontends 'beast endpoint=127.0.0.1:7481 tcp_nodelay=0', which leave TCP_NODELAY off, and both gateways run with it on: "+
				"give the radosgw the chart values' rgwCommandFlags with make cluster-up RELEASE=tentacle, then make populate RELEASE=tentacle"),
		Entry("one whose frontends nothing told", "rgw-go", "", "cannot tell which frontends rgw-go serves with"),
	)

	DescribeTable("holds a parity option, or is refused with what sets it",
		func(entity, name, value, have, want string) {
			h := newHost()
			Expect(h.state(h.config("radosgw", gateway.Settings{})).CheckOption(entity, name, value, have)).To(MatchError(want))
		},
		Entry("the radosgw", radosgwEntity, "rgw_enable_gc_threads", "false", "true",
			"client.rgw.ceph.objectstore.a holds rgw_enable_gc_threads=true, not the parity setting false: run make rgw-go-up RELEASE=tentacle first"),
		Entry("the radosgw left in an LC mode", radosgwEntity, "rgw_enable_lc_threads", "false", "true",
			"client.rgw.ceph.objectstore.a holds rgw_enable_lc_threads=true, not the parity setting false: run make lc-mode LC=off RELEASE=tentacle first"),
		Entry("rgw-go", "client.rgw.rgw-go", "rgw_enable_lc_threads", "false", "true",
			"client.rgw.rgw-go holds rgw_enable_lc_threads=true, not the parity setting false: run make rgw-go-up RELEASE=tentacle first"),
	)
})

var _ = Describe("env.json", func() {
	getenv := func(name string) string {
		return map[string]string{"ROOKET_VERSION": "rooket v1.2.3", "GOMAXPROCS": "8"}[name]
	}

	It("has the keys and order the report has always read, for rgw-go", func() {
		h := newHost()
		cfg := h.config("rgw-go", gateway.Settings{RgwGoFlags: "--rados-completions=pipe"})
		st := h.state(cfg)
		Expect(st.CheckFrontends()).To(Succeed())
		env, err := st.Environment(h.proc, runStart, getenv)
		Expect(err).NotTo(HaveOccurred())
		got, err := json.MarshalIndent(env, "", "  ")
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got) + "\n").To(Equal(fmt.Sprintf(`{
  "release": "tentacle",
  "gateway": "rgw-go",
  "ceph_version": "20.2.4",
  "cluster_image": "quay.io/ceph/ceph:v20.2.4",
  "endpoint": "http://127.0.0.1:7481",
  "api_name": "ceph-objectstore",
  "frontends": "beast endpoint=127.0.0.1:7481",
  "tcp_nodelay": "on",
  "pool_max_avail": 8220119040,
  "datasets": {
    "small-put": 3145728000,
    "small-get": 419430400,
    "noop": 0,
    "large-put": 2147483648,
    "large-get": 2147483648,
    "list": 0,
    "comp-small-put": 3145728000,
    "comp-small-get": 419430400,
    "comp-large-put": 2147483648,
    "comp-large-get": 2147483648,
    "crc-put": 3145728000,
    "ver-put": 3144622080,
    "ver-get": 419430400
  },
  "sampled": "pid:777",
  "radosgw_entity": "client.rgw.ceph.objectstore.a",
  "rgw_go_flags": "--rados-completions=pipe",
  "godebug": "gctrace=1",
  "gomaxprocs": "8",
  "date": "2026-10-13T07:11:45Z",
  "smoke": "0",
  "seconds": 60,
  "conc": "1 8 32 64 128 256",
  "put_objects": 3000,
  "get_objects": 400,
  "large_threads": 32,
  "large_objects": 1,
  "list_threads": 64,
  "list_objects": 1600,
  "comp_class": "COMP_ZLIB",
  "ver_objects": 1570,
  "elbencho": "",
  "elbencho_commit": "0637a922cbb71d56625f553750dbfbf12e5f0167",
  "elbencho_image": "docker.io/library/alpine:3.24.2@sha256:294b",
  "elbencho_packages": "gcc-15.2.0-r2 musl-1.2.5-r10",
  "rooket_version": "rooket v1.2.3",
  "nproc": %d,
  "mem_total_kib": 65007268,
  "cpu": "AMD Ryzen 9 7950X3D 16-Core Processor",
  "kernel": "7.2.8-100.fc43.x86_64",
  "go_version": "",
  "git_describe": "",
  "clk_tck": 100,
  "load": "0.69 0.74 1.03",
  "repo": "%s",
  "rooket": "%s/no-rooket",
  "go_tags": "ceph_preview"
}
`, runtime.NumCPU(), h.repo, h.repo)))
	})

	It("has a radosgw smoke run's endpoint, frontends, pod, settings and datasets", func() {
		h := newHost()
		st := h.state(h.config("radosgw", gateway.Settings{Smoke: "1", Profiles: []string{"list", "small-get"}}))
		env, err := st.Environment(h.proc, runStart, func(string) string { return "" })
		Expect(err).NotTo(HaveOccurred())
		Expect(env).To(And(HaveField("Endpoint", "http://10.89.0.34:80"), HaveField("Frontends", "beast port=80 tcp_nodelay=1"),
			HaveField("Sampled", "pod:"+pod), HaveField("GODEBUG", ""), HaveField("GOMAXPROCS", "unset"), HaveField("RooketVersion", ""),
			HaveField("Smoke", "1"), HaveField("Seconds", int64(5)), HaveField("Conc", "8")))
		Expect(json.Marshal(env.Datasets)).To(BeEquivalentTo(`{"list":0,"small-get":1638400}`))
	})

	It("has elbencho's version, which elbencho-build.sh's binary prints on a line of its own", func() {
		Expect(gateway.ElbenchoVersion("elbencho\n * Version: 3.0-25\n * Net protocol version: 3.0.21\n")).To(Equal("3.0-25"))
		Expect(gateway.ElbenchoVersion("usage\n")).To(BeEmpty())
	})
})

var _ = Describe("rgw-go's GC lines", func() {
	It("of a profile are those its log holds past its last whole line before it", func() {
		dir := GinkgoT().TempDir()
		log, kept := filepath.Join(dir, "rgw-go.log"), filepath.Join(dir, "gctrace-list.log")
		cycle := func(n int) string { return fmt.Sprintf("gc %d @41.013s 0%%: 0.042+0.84+0.028 ms clock\n", n) }
		Expect(os.WriteFile(log, []byte(cycle(1)+"{}\n"), 0o600)).To(Succeed())
		from, err := gateway.CompleteLines(log)
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(log, []byte(cycle(1)+"{}\n"+cycle(2)+`{"level":"INFO"}`+"\n"+cycle(3)), 0o600)).To(Succeed())
		Expect(gateway.KeepGCTrace(log, from, kept)).To(Succeed())
		got, err := os.ReadFile(kept)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(cycle(2) + cycle(3)))
	})

	It("keeps a GC line a JSON record tore as it is, and not its rest, for the report to judge", func() {
		dir := GinkgoT().TempDir()
		log, kept := filepath.Join(dir, "rgw-go.log"), filepath.Join(dir, "gctrace-noop.log")
		whole := "gc 310773 @1479.912s 4%: 0.073+0.58+0.031 ms clock, 2.3+1.2/2.4/0+0.99 ms cpu, 10->10->4 MB, 11 MB goal, " +
			"0 MB stacks, 0 MB globals, 32 P\n"
		torn := `gc 310774 @1479.916s 4{"level":"WARN","msg":"bucket listing failed after the response started"}` + "\n"
		Expect(os.WriteFile(log, []byte(`{"level":"INFO","msg":"request"}`+"\n"+whole+torn+
			`%: 0.086+0.61+0.039 ms clock, 2.7+1.6/2.7/0+1.2 ms cpu, 10->10->{"level":"WARN","msg":"request"}`+"\n"+
			"4 MB, 11 MB goal, 0 MB stacks, 0 MB globals, 32 P\n"+
			`gc {"level":"WARN","msg":"torn before its cycle's number"}`+"\n"), 0o600)).To(Succeed())
		Expect(gateway.KeepGCTrace(log, 0, kept)).To(Succeed())
		got, err := os.ReadFile(kept)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal(whole + torn))
	})
})
