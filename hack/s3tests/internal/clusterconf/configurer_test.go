package clusterconf_test

import (
	"os"
	"path/filepath"
	"strconv"
	"testing/fstest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
	"github.com/jhoblitt/rgw-go/hack/s3tests/internal/clusterconf"
)

var _ = Describe("ParseMode", func() {
	DescribeTable("names the gateways whose workers each mode runs",
		func(name string, radosgw, rgwGo bool) {
			m, err := clusterconf.ParseMode(name)
			Expect(err).NotTo(HaveOccurred())
			Expect([]bool{m.Radosgw(), m.RgwGo()}).To(Equal([]bool{radosgw, rgwGo}), "mode %s", name)
		},
		Entry("off, the parity mode, runs neither", "off", false, false),
		Entry("radosgw runs radosgw's alone", "radosgw", true, false),
		Entry("rgw-go runs rgw-go's alone", "rgw-go", false, true),
		Entry("both runs both", "both", true, true),
	)

	It("refuses any other name", func() {
		_, err := clusterconf.ParseMode("on")
		Expect(err).To(MatchError(`--mode must be off, radosgw, rgw-go or both, not "on"`))
	})
})

var _ = Describe("the plan for rgw-go", func() {
	var (
		c   *clusterconf.Configurer
		out string
	)

	BeforeEach(func() {
		root := GinkgoT().TempDir()
		out = filepath.Join(root, "hack", "rooket", "out", "squid")
		Expect(os.MkdirAll(out, 0o750)).To(Succeed())
		c = &clusterconf.Configurer{
			Cluster: harness.Cluster{Rooket: "/opt/rooket", Release: "squid"}, Root: root, Make: "gmake", Proc: fstest.MapFS{}, Out: GinkgoWriter,
		}
	})

	// running has rgw-go-up.sh's files name a process of comm, started with
	// the flags the file has, or none when that is nil.
	running := func(comm string, flags *string) {
		GinkgoHelper()
		const pid = 701
		Expect(os.WriteFile(filepath.Join(out, "rgw-go.pid"), []byte(strconv.Itoa(pid)+"\n"), 0o600)).To(Succeed())
		if flags != nil {
			Expect(os.WriteFile(filepath.Join(out, "rgw-go.flags"), []byte(*flags), 0o600)).To(Succeed())
		}
		c.Proc = fstest.MapFS{"701/comm": {Data: []byte(comm + "\n")}}
	}
	// up is the make rgw-go-up a plan comes to.
	up := func(lcThreads, flags string) *harness.Cmd {
		return &harness.Cmd{
			Name: "gmake", Args: []string{"-C", c.Root, "rgw-go-up", "RELEASE=squid", "ROOKET=/opt/rooket", "RGW_GO_FLAGS=" + flags},
			Env: []string{"RGW_GO_LC_THREADS=" + lcThreads}, Out: GinkgoWriter,
		}
	}

	DescribeTable("leaves alone an rgw-go that runs as the mode says, and none when the mode runs no worker of its",
		func(pid string, on bool, lc string) {
			if pid != "" {
				running("rgw-go", nil)
			}
			Expect(c.PlanRgwGo(on, lc)).To(Equal(clusterconf.RgwGoPlan{PID: pid}))
		},
		Entry("running with the worker", "701", true, "true"),
		Entry("running without it", "701", false, "false"),
		Entry("not running, its entity's option set by an earlier one", "", false, "true"),
	)

	It("starts rgw-go, with no serve flags, when none runs and the mode runs its worker", func() {
		Expect(c.PlanRgwGo(true, "false")).To(Equal(clusterconf.RgwGoPlan{Up: up("true", "")}))
	})

	It("does not count a pid whose process is not rgw-go", func() {
		running("bash", new("--metrics-addr=127.0.0.1:9999\n"))
		Expect(c.PlanRgwGo(true, "true")).To(Equal(clusterconf.RgwGoPlan{Up: up("true", "")}))
	})

	It("restarts an rgw-go that runs otherwise, with the serve flags it was started with", func() {
		running("rgw-go", new("--rados-completions=pipe\n--metrics-addr=127.0.0.1:9999\n"))
		Expect(c.PlanRgwGo(false, "true")).To(Equal(clusterconf.RgwGoPlan{
			PID: "701", Up: up("false", "--rados-completions=pipe --metrics-addr=127.0.0.1:9999"),
		}))
	})

	It("refuses to restart an rgw-go started with a flag RGW_GO_FLAGS cannot carry", func() {
		running("rgw-go", new("--rgw-frontends=beast port=80\n"))
		_, err := c.PlanRgwGo(true, "false")
		Expect(err).To(MatchError(`the running rgw-go was started with the serve flag "--rgw-frontends=beast port=80", which ` +
			`RGW_GO_FLAGS cannot carry to make rgw-go-up: restart it with hack/rooket/rgw-go-up.sh squid once the mode is set`))
	})

	It("refuses to restart an rgw-go whose serve flags are not recorded", func() {
		running("rgw-go", nil)
		_, err := c.PlanRgwGo(true, "false")
		Expect(err).To(MatchError(And(
			ContainSubstring("reading the serve flags the running rgw-go was started with"),
			ContainSubstring("restart it with make rgw-go-up RELEASE=squid first"))))
	})
})

var _ = Describe("the patch of the object store", func() {
	It("sets the one option", func() {
		Expect(clusterconf.RgwConfigPatch("true")).To(MatchJSON(`{"spec": {"gateway": {"rgwConfig": {"rgw_enable_lc_threads": "true"}}}}`))
	})
})

var _ = Describe("what the commands print", func() {
	It("is what each gateway runs with, a line each", func() {
		st := clusterconf.State{
			RadosgwEntity: radosgwEntity, RadosgwLC: "false", RadosgwStarted: "2026-10-22T11:00:00.000000+0000", RgwGoPID: "701", RgwGoLC: "true",
		}
		Expect(st.Lines()).To(Equal([]string{
			"radosgw client.rgw.ceph.objectstore.a: rgw_enable_lc_threads false, started 2026-10-22T11:00:00.000000+0000",
			"rgw-go client.rgw.rgw-go: rgw_enable_lc_threads true, pid 701",
		}))
		st.RgwGoPID = ""
		Expect(st.Lines()[1]).To(Equal("rgw-go client.rgw.rgw-go: not running"))
	})

	It("is where the storage classes are, and whether they were added", func() {
		st := clusterconf.ClassState{Placement: "default-placement", DataPool: "data", Added: true}
		Expect(st.Line()).To(Equal("storage classes LUKEWARM, FROZEN in default-placement on data: added"))
		st.Added = false
		Expect(st.Line()).To(HaveSuffix(": present"))
	})

	It("is the conf's lines for the MFA device", func() {
		Expect(clusterconf.MFAConf()).To(Equal("mfa_serial = s3tests-totp\nmfa_seed = 3132333435363738393031323334353637383930"))
	})
})
