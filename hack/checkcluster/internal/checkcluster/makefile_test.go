package checkcluster_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("the Makefile's targets", func() {
	// nasty would run a command, end a quotation or name a variable if a shell
	// or make parsed it.
	const nasty = "a copy's \"x\" $HOME $(shell touch planted) `touch planted`; touch planted # \\ $$ 100%"

	// given is the environment in which make, run with args, runs the program.
	given := func(ctx context.Context, dir string, args ...string) map[string]string {
		GinkgoHelper()
		makefile, err := os.ReadFile("../../../../Makefile")
		Expect(err).NotTo(HaveOccurred())
		Expect(os.WriteFile(filepath.Join(dir, "Makefile"), makefile, 0o600)).To(Succeed())
		// The program is the go command's to run, or the build's own.
		const program = "#!/bin/sh\nenv -0 >given\n"
		built := filepath.Join(dir, "hack/checkcluster/out/bin/checkcluster")
		Expect(os.MkdirAll(filepath.Dir(built), 0o755)).To(Succeed())
		for p, body := range map[string]string{
			built: program, filepath.Join(dir, "go"): program, filepath.Join(dir, "builder"): "#!/bin/sh\nshift\nexec \"$@\"\n",
		} {
			Expect(os.WriteFile(p, []byte(body), 0o700)).To(Succeed()) //nolint:gosec // a script the spec runs
		}
		cmd := exec.CommandContext(ctx, "make", args...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "MAKEFLAGS=", "CHECKCLUSTER_FOCUS=the caller's")
		out, err := cmd.CombinedOutput()
		Expect(err).NotTo(HaveOccurred(), string(out))

		printed, err := os.ReadFile(filepath.Join(dir, "given"))
		Expect(err).NotTo(HaveOccurred())
		env := map[string]string{}
		for kv := range strings.SplitSeq(string(printed), "\x00") {
			name, value, _ := strings.Cut(kv, "=")
			env[name] = value
		}
		return env
	}

	DescribeTable("hand hack/checkcluster what they are given as it is", func(ctx SpecContext, args ...string) {
		dir := GinkgoT().TempDir()
		env := given(ctx, dir, append(args, "FOCUS="+nasty, "PKGS="+nasty, "PART="+nasty, "PROCS="+nasty,
			"REPLACE="+nasty, "CLUSTER_START_WITH="+nasty, "CLUSTER_DISK="+nasty)...)
		for _, name := range []string{"FOCUS", "PACKAGES", "PART", "PROCS", "REPLACE", "START_WITH"} {
			Expect(env).To(HaveKeyWithValue("CHECKCLUSTER_"+name, nasty))
		}
		Expect(env["CHECKCLUSTER_TAGS"]).To(ContainSubstring("integration"))
		if args[0] != "check-cluster-build" {
			Expect(env).To(HaveKeyWithValue("CHECKCLUSTER_RELEASE", "squid"))
		}
		if args[0] == "cluster-shared" {
			Expect(env).To(HaveKeyWithValue("RGW_GO_OSD_DISK", nasty))
		}
		Expect(filepath.Join(dir, "planted")).NotTo(BeAnExistingFile())
	},
		Entry("check-cluster", "check-cluster", "RELEASE=squid"),
		Entry("check-cluster in a builder", "check-cluster", "RELEASE=squid", "CGO_RUN=./builder"),
		Entry("check-cluster-build", "check-cluster-build"),
		Entry("check-cluster-run", "check-cluster-run", "RELEASE=squid"),
		Entry("cluster-shared", "cluster-shared", "RELEASE=squid"),
	)

	It("run the schedules of the driver's specs, as many as asked for, those of FOCUS or all", func(ctx SpecContext) {
		env := given(ctx, GinkgoT().TempDir(), "check-schedules", "RELEASE=squid", "CGO_RUN=./builder", "SCHEDULES=7", "SEED=3", "PKGS=./other")
		Expect(env).To(And(HaveKeyWithValue("RGW_GO_SCHEDULES", "7"), HaveKeyWithValue("RGW_GO_SCHEDULES_FIRST", "3")))
		Expect(env).To(And(HaveKeyWithValue("CHECKCLUSTER_RELEASE", "squid"), HaveKeyWithValue("CHECKCLUSTER_PACKAGES", "./internal/driver"),
			HaveKeyWithValue("CHECKCLUSTER_FOCUS", "a schedule of the requests")))
		Expect(given(ctx, GinkgoT().TempDir(), "check-schedules", "RELEASE=squid", "FOCUS="+nasty)).To(HaveKeyWithValue("CHECKCLUSTER_FOCUS", nasty))
	})

	It("fuzz the usage trim's query for as long as asked", func(ctx SpecContext) {
		env := given(ctx, GinkgoT().TempDir(), "fuzz-usage-trim", "RELEASE=squid", "CGO_RUN=./builder", "FUZZTIME=7s", "PROCS=3", "PKGS=./other", "FOCUS=other")
		Expect(env).To(And(HaveKeyWithValue("RGW_GO_FUZZTIME", "7s"), HaveKeyWithValue("CHECKCLUSTER_PROCS", "3"), HaveKeyWithValue("CHECKCLUSTER_RELEASE", "squid"),
			HaveKeyWithValue("CHECKCLUSTER_PACKAGES", "./internal/admin"), HaveKeyWithValue("CHECKCLUSTER_FOCUS", "FuzzUsageTrimQuery")))
	})

	It("fuzz the requests internal/auth takes, by all of its tests or those of FUZZ", func(ctx SpecContext) {
		env := given(ctx, GinkgoT().TempDir(), "fuzz-auth", "RELEASE=squid", "CGO_RUN=./builder", "FUZZTIME=7s", "PROCS=3", "PKGS=./other", "FOCUS=other")
		Expect(env).To(And(HaveKeyWithValue("RGW_GO_FUZZTIME", "7s"), HaveKeyWithValue("CHECKCLUSTER_PROCS", "3"), HaveKeyWithValue("CHECKCLUSTER_RELEASE", "squid"),
			HaveKeyWithValue("CHECKCLUSTER_PACKAGES", "./internal/auth"), HaveKeyWithValue("CHECKCLUSTER_FOCUS", "Fuzz")))
		Expect(given(ctx, GinkgoT().TempDir(), "fuzz-auth", "RELEASE=squid", "FUZZ="+nasty)).To(HaveKeyWithValue("CHECKCLUSTER_FOCUS", nasty))
	})

	It("take no other text for a release, and run none of it", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		makefile, err := filepath.Abs("../../../../Makefile")
		Expect(err).NotTo(HaveOccurred())
		cmd := exec.CommandContext(ctx, "make", "-f", makefile, "check-cluster", "RELEASE=`touch planted`")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "MAKEFLAGS=")
		out, err := cmd.CombinedOutput()
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(ContainSubstring("set RELEASE=squid or RELEASE=tentacle"))
		Expect(os.ReadDir(dir)).To(BeEmpty())
	})
})
