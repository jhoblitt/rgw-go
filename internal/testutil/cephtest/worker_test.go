package cephtest_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// procStateOf is the state letter of pid in /proc, "" once it is gone.
func procStateOf(pid string) string {
	b, err := os.ReadFile(filepath.Join("/proc", pid, "stat"))
	if err != nil {
		return ""
	}
	_, rest, _ := strings.Cut(string(b), ") ")
	return rest[:1]
}

var _ = Describe("StartKept", func() {
	DescribeTable("kills its process when it is told to, stopped or not",
		func(ctx SpecContext, stopped bool) {
			k := cephtest.StartKept(ctx, nil, os.Environ(), nil, []string{"sleep", "600"})
			if stopped {
				k.Signal(ctx, syscall.SIGSTOP)
				Expect(procStateOf(k.Pid)).To(Equal("T"))
			}
			k.Kill()
			Expect(k.Session).To(gexec.Exit(128 + int(syscall.SIGKILL)))
			Expect(procStateOf(k.Pid)).To(BeEmpty())
			k.Kill()
		},
		Entry("running", false),
		Entry("stopped", true),
	)

	It("resumes a process it stopped", func(ctx SpecContext) {
		k := cephtest.StartKept(ctx, nil, os.Environ(), nil, []string{"sleep", "600"})
		k.Signal(ctx, syscall.SIGSTOP)
		Expect(procStateOf(k.Pid)).To(Equal("T"))
		k.Signal(ctx, syscall.SIGCONT)
		Expect(procStateOf(k.Pid)).To(Equal("S"))
	})

	// The counter writes a line every few milliseconds without end, so that a
	// stop that came late, or a count that did not start again, shows.
	It("stops its process at each count of lines in turn, and leaves it stopped", func(ctx SpecContext) {
		counter := `i=0; while :; do i=$((i+1)); echo "line $i"; echo "other $i"; sleep 0.005; done`
		k := cephtest.StartKept(ctx, nil, os.Environ(), []cephtest.Stop{
			{Signal: syscall.SIGSTOP, Lines: 20, Pattern: "^line [0-9]+$"},
			{Signal: syscall.SIGSTOP, Lines: 1, Pattern: "^other [0-9]*5$"},
			{Signal: syscall.SIGKILL, Lines: 3, Pattern: "^line "},
		}, []string{"sh", "-c", counter})
		lines := func() int { return strings.Count(string(k.Session.Out.Contents()), "\nline ") }
		k.AwaitStop(ctx, 1, 10*time.Second)
		Expect(procStateOf(k.Pid)).To(Equal("T"))
		Eventually(lines).WithTimeout(time.Second).WithPolling(5 * time.Millisecond).Should(BeNumerically(">=", 20))
		first := lines()
		Consistently(func() string { return procStateOf(k.Pid) }).WithTimeout(300 * time.Millisecond).WithPolling(10 * time.Millisecond).Should(Equal("T"))
		Expect(lines()).To(BeNumerically("<=", first+1))
		k.Signal(ctx, syscall.SIGCONT)
		k.AwaitStop(ctx, 2, 10*time.Second)
		Expect(procStateOf(k.Pid)).To(Equal("T"))
		k.Signal(ctx, syscall.SIGCONT)
		k.AwaitStop(ctx, 3, 10*time.Second)
		Expect(procStateOf(k.Pid)).To(BeEmpty())
	})

	It("exits as its process does, with its output", func(ctx SpecContext) {
		k := cephtest.StartKept(ctx, nil, os.Environ(), nil, []string{"sh", "-c", "sleep 0.2; echo done; exit 7"})
		Eventually(k.Session).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(gexec.Exit(7))
		Expect(string(k.Session.Out.Contents())).To(Equal("kept pid " + k.Pid + "\ndone\nkept exit 7\n"))
	})

	// The holder stands for the spec process: a shell that holds the write
	// end of the keeper's stdin, killed with SIGKILL, so that no cleanup of
	// its own runs.
	It("leaves no process, a stopped one included, once the process that holds its stdin is killed", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		fifo := filepath.Join(dir, "stdin")
		Expect(syscall.Mkfifo(fifo, 0o600)).To(Succeed())
		holder := exec.CommandContext(ctx, "sleep", "600")
		// Opened for both ends so that neither open blocks on the other.
		w, err := os.OpenFile(fifo, os.O_RDWR, 0) //nolint:gosec // in the spec's directory
		Expect(err).NotTo(HaveOccurred())
		r, err := os.Open(fifo) //nolint:gosec // in the spec's directory
		Expect(err).NotTo(HaveOccurred())
		we, err := os.OpenFile(fifo, os.O_WRONLY, 0) //nolint:gosec // in the spec's directory
		Expect(err).NotTo(HaveOccurred())
		holder.ExtraFiles = []*os.File{we}
		Expect(holder.Start()).To(Succeed())
		DeferCleanup(func() { _ = holder.Process.Kill() }) //nolint:errcheck // it may have ended

		cmd := exec.CommandContext(ctx, "sh", "-c", cephtest.KeptScript, "kept", "", "sleep", "600")
		cmd.Stdin = r
		s, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		for _, f := range []*os.File{w, r, we} {
			Expect(f.Close()).To(Succeed())
		}
		var pid string
		Eventually(func() string {
			_, after, _ := strings.Cut(string(s.Out.Contents()), "kept pid ")
			pid = strings.TrimSpace(after)
			return pid
		}).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).ShouldNot(BeEmpty())
		Expect(exec.CommandContext(ctx, "kill", "-STOP", pid).Run()).To(Succeed())
		Eventually(func() string { return procStateOf(pid) }).WithTimeout(5 * time.Second).WithPolling(5 * time.Millisecond).Should(Equal("T"))

		Expect(holder.Process.Kill()).To(Succeed())
		Expect(holder.Wait()).To(HaveOccurred())
		Eventually(s).WithTimeout(10 * time.Second).WithPolling(10 * time.Millisecond).Should(gexec.Exit(128 + int(syscall.SIGKILL)))
		Expect(procStateOf(pid)).To(BeEmpty())
	})
})
