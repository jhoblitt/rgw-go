package rooket_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

var _ = Describe("no-lc-worker.sh", func() {
	// The fake rooket answers the toolbox's scan with inToolbox.
	run := func(ctx context.Context, inToolbox string) (string, error) {
		GinkgoHelper()
		fake := filepath.Join(GinkgoT().TempDir(), "rooket")
		Expect(os.WriteFile(fake, []byte("#!/bin/sh\necho \"$ROOKET_NAME $*\" >\"$0.args\"\nprintf '%s' \""+inToolbox+"\"\n"), 0o700)).To(Succeed()) //nolint:gosec // it must run
		cmd := exec.CommandContext(ctx, "./no-lc-worker.sh", "squid")
		cmd.Env = append(os.Environ(), "ROOKET="+fake)
		out, err := cmd.CombinedOutput()
		args, rerr := os.ReadFile(fake + ".args") //nolint:gosec // the fake's own file
		Expect(rerr).NotTo(HaveOccurred())
		Expect(string(args)).To(HavePrefix("rgw-go-squid kubectl -n rook-ceph exec deploy/rook-ceph-tools -- sh -c "), "the toolbox's scan")
		return string(out), err
	}

	// worker is a process whose command line names a worker's entity.
	worker := func(ctx context.Context, release string) string {
		GinkgoHelper()
		cmd := exec.CommandContext(ctx, "sh", "-c", "read -r _", "--name=client.rgw.lc-worker."+release+".rgw-go") //nolint:gosec // fixed names
		stdin, err := cmd.StdinPipe()
		Expect(err).NotTo(HaveOccurred())
		Expect(cmd.Start()).To(Succeed())
		DeferCleanup(func() {
			Expect(stdin.Close()).To(Succeed())
			_ = cmd.Wait() //nolint:errcheck // read exits 1 at the end of its input
		})
		return "/proc/" + strconv.Itoa(cmd.Process.Pid) + "/cmdline"
	}

	It("passes when none is left, another release's worker beside it", func(ctx SpecContext) {
		worker(ctx, "tentacle")
		out, err := run(ctx, "")
		Expect(err).NotTo(HaveOccurred(), out)
		Expect(out).To(BeEmpty())
	})

	It("names a worker left on the host", func(ctx SpecContext) {
		path := worker(ctx, "squid")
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
