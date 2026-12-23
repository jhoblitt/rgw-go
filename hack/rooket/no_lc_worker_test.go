package rooket_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// workerSuffix is the RGW_GO_CLUSTER no-lc-worker.sh runs with: this
// process's own, so that a worker of a real cluster on this host, or of
// another run of the suite, is none of the scan's.
func workerSuffix() string { return "spec" + strconv.Itoa(os.Getpid()) }

func workerCluster() string { return "rgw-go-squid-" + workerSuffix() }

var _ = Describe("no-lc-worker.sh", func() {
	// The fake rooket answers the toolbox's scan with inToolbox.
	run := func(ctx context.Context, inToolbox string) (string, error) {
		GinkgoHelper()
		fake := filepath.Join(GinkgoT().TempDir(), "rooket")
		Expect(os.WriteFile(fake, []byte("#!/bin/sh\necho \"$ROOKET_NAME $*\" >\"$0.args\"\nprintf '%s' \""+inToolbox+"\"\n"), 0o700)).To(Succeed()) //nolint:gosec // it must run
		cmd := exec.CommandContext(ctx, "./no-lc-worker.sh", "squid")
		cmd.Env = append(os.Environ(), "ROOKET="+fake, "RGW_GO_CLUSTER="+workerSuffix())
		out, err := cmd.CombinedOutput()
		args, rerr := os.ReadFile(fake + ".args") //nolint:gosec // the fake's own file
		Expect(rerr).NotTo(HaveOccurred())
		Expect(string(args)).To(HavePrefix(workerCluster()+" kubectl -n rook-ceph exec deploy/rook-ceph-tools -- sh -c "), "the toolbox's scan")
		return string(out), err
	}

	// worker is a process whose command line names a worker's entity.
	worker := func(ctx context.Context, cluster string) string {
		GinkgoHelper()
		cmd := exec.CommandContext(ctx, "sh", "-c", "read -r _", "--name=client.rgw.lc-worker."+cluster+".rgw-go") //nolint:gosec // fixed names
		stdin, err := cmd.StdinPipe()
		Expect(err).NotTo(HaveOccurred())
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			Expect(stdin.Close()).To(Succeed())
			_ = cmd.Wait() //nolint:errcheck // read exits 1 at the end of its input
		})
		cmdline := "/proc/" + strconv.Itoa(cmd.Process.Pid) + "/cmdline"
		// Straight after Start it can still be this process's own, or empty,
		// and the scan would miss the worker.
		Eventually(os.ReadFile).WithArguments(cmdline).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).
			Should(Equal([]byte(strings.Join(cmd.Args, "\x00") + "\x00")))
		return cmdline
	}

	DescribeTable("passes when none is left, another cluster's worker beside it", func(ctx SpecContext, other string) {
		worker(ctx, other)
		out, err := run(ctx, "")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(BeEmpty())
	},
		Entry("of another release", "rgw-go-tentacle-"+workerSuffix()),
		Entry("of the release alone", "rgw-go-squid"),
		Entry("of the release, its name longer", workerCluster()+"0"),
	)

	It("names a worker left on the host", func(ctx SpecContext) {
		path := worker(ctx, workerCluster())
		out, err := run(ctx, "")
		Expect(err).To(HaveOccurred())
		Expect(out).To(And(ContainSubstring(path), ContainSubstring("in the toolbox none")))
	})

	It("names a worker left in the toolbox", func(ctx SpecContext) {
		out, err := run(ctx, "/proc/42/cmdline")
		Expect(err).To(HaveOccurred())
		Expect(out).To(And(ContainSubstring("on the host none"), ContainSubstring("in the toolbox /proc/42/cmdline")))
	})
})
