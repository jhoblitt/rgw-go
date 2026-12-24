package checkcluster_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
)

// adoptOrphans makes this process the parent of its descendants' orphans,
// whom it never reaps, as the go command is in a builder.
func adoptOrphans(on uintptr) {
	GinkgoHelper()
	const setChildSubreaper = 36
	_, _, errno := syscall.Syscall(syscall.SYS_PRCTL, setChildSubreaper, on, 0)
	Expect(errno).To(BeZero())
}

var _ = Describe("a command whose context ends", func() {
	// end runs script, which writes the file up once it is, until its context
	// ends, and returns its directory.
	end := func(ctx context.Context, script string, grace time.Duration) string {
		GinkgoHelper()
		dir := GinkgoT().TempDir()
		run, cancel := context.WithCancel(ctx)
		cmd := exec.CommandContext(run, "bash", "-c", script)
		cmd.Dir = dir
		checkcluster.EndWhole(cmd, syscall.SIGTERM, grace)
		done := make(chan error)
		go func() { done <- cmd.Run() }()
		Eventually(func() string { return filepath.Join(dir, "up") }).Should(BeAnExistingFile())
		cancel()
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(HaveOccurred()))
		return dir
	}

	It("ends with all it started, which is asked to stop as it is", func(ctx SpecContext) {
		end(ctx, "sleep 60 & touch up; wait", time.Minute)
	})

	It("is over when the last process it started is", func(ctx SpecContext) {
		dir := end(ctx, `(trap "" TERM; touch up; sleep 1; touch over) & wait`, time.Minute)
		Expect(filepath.Join(dir, "over")).To(BeAnExistingFile())
	})

	It("is killed with all it started when it goes on, though nobody reaps them", func(ctx SpecContext) {
		adoptOrphans(1)
		DeferCleanup(adoptOrphans, uintptr(0))
		dir := end(ctx, `(trap "" TERM; echo $BASHPID >pid; mv pid up; sleep 60; touch over) & wait`, 200*time.Millisecond)
		Expect(filepath.Join(dir, "over")).NotTo(BeAnExistingFile())
		b, err := os.ReadFile(filepath.Join(dir, "up"))
		Expect(err).NotTo(HaveOccurred())
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		Expect(err).NotTo(HaveOccurred())
		var status syscall.WaitStatus
		Expect(syscall.Wait4(pid, &status, syscall.WNOHANG, nil)).To(Equal(pid), "it is a zombie")
		Expect(status.Signal()).To(Equal(syscall.SIGKILL))
	})
})
