package cephtest_test

import (
	"context"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a command of the harness's", func() {
	It("returns what it printed", func(ctx SpecContext) {
		Expect(cephtest.RunCommand(ctx, time.Minute, "sh", "-c", "echo out; echo err >&2")).To(BeEquivalentTo("out\n"))
	})

	It("fails with its exit status and what it printed on stderr", func(ctx SpecContext) {
		_, err := cephtest.RunCommand(ctx, time.Minute, "sh", "-c", "echo why >&2; exit 3")
		Expect(err).To(MatchError(HaveSuffix("exit status 3: why")))
	})

	It("is ended at its deadline with the child that holds its pipes, and named with what it printed", func(ctx SpecContext) {
		start := time.Now()
		out, err := cephtest.RunCommand(ctx, time.Second, "sh", "-c", "sleep 60 & echo $!; echo waiting >&2; wait", "bucket", "rm")
		Expect(time.Since(start)).To(BeNumerically("<", 8*time.Second), "it waited for neither the child nor the pipes")
		child := strings.TrimSpace(string(out))
		Expect(err).To(MatchError(And(
			HavePrefix("sh -c "), ContainSubstring(" bucket rm: it did not return within 1s: "),
			ContainSubstring(child), ContainSubstring("waiting"),
		)))
		pid, err := strconv.Atoi(child)
		Expect(err).NotTo(HaveOccurred())
		Eventually(func() error { return syscall.Kill(pid, 0) }).WithTimeout(5 * time.Second).Should(MatchError(syscall.ESRCH))
	})

	It("ends with its caller's context", func(ctx SpecContext) {
		ended, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
		defer cancel()
		_, err := cephtest.RunCommand(ended, time.Minute, "sleep", "60")
		Expect(err).To(MatchError(context.DeadlineExceeded))
	})
})
