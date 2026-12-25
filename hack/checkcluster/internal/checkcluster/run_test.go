package checkcluster_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// openFiles are those the process has.
func openFiles(pid int) ([]string, error) {
	fds, err := filepath.Glob(filepath.Join("/proc", strconv.Itoa(pid), "fd", "*"))
	if err != nil {
		return nil, err
	}
	var names []string
	for _, fd := range fds {
		name, err := os.Readlink(fd)
		if errors.Is(err, os.ErrNotExist) {
			continue // A shell closes some on its way to the command.
		}
		if err != nil {
			return nil, err
		}
		names = append(names, name)
	}
	return names, nil
}

var _ = Describe("a run's hold on its cluster", func() {
	It("lasts, when the run is interrupted, until all that Ginkgo started has ended", func(ctx SpecContext) {
		l, root := checkcluster.NewLocks(GinkgoT().TempDir()), GinkgoT().TempDir()
		run, err := checkcluster.Hold(ctx, l, 1)
		Expect(err).NotTo(HaveOccurred())
		interrupted, interrupt := context.WithCancel(ctx)
		specs := make(chan error)
		go func() {
			specs <- run.Ginkgo(interrupted, root, `(trap "" INT; touch up; sleep 1; touch over) >/dev/null 2>&1 & wait`)
		}()
		Eventually(func() string { return filepath.Join(root, "up") }).Should(BeAnExistingFile())
		interrupt()
		Eventually(specs).WithTimeout(10 * time.Second).Should(Receive(HaveOccurred()))
		Expect(filepath.Join(root, "over")).To(BeAnExistingFile())
		Expect(run.End()).To(Succeed())
	})

	It("is a slot for each process, and a lease, which its specs keep when it is killed", func(ctx SpecContext) {
		l, root := checkcluster.NewLocks(GinkgoT().TempDir()), GinkgoT().TempDir()
		run, err := checkcluster.Hold(ctx, l, 3)
		Expect(err).NotTo(HaveOccurred())
		Expect(run.Ginkgo(ctx, root, "setsid sleep 60 >/dev/null 2>&1 & echo $! >pid")).To(Succeed())
		b, err := os.ReadFile(filepath.Join(root, "pid"))
		Expect(err).NotTo(HaveOccurred())
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		Expect(err).NotTo(HaveOccurred())
		// While the shell's child becomes sleep, /proc hides its files.
		Eventually(openFiles).WithArguments(pid).Should(ContainElement(HaveSuffix(".runs/" + run.Name)))
		Expect(run.Die()).To(Succeed())

		others, err := l.Slots(ctx, checkcluster.Slots-3, func([]string) {})
		Expect(err).NotTo(HaveOccurred())
		Expect(l.Lease(run.Name)).To(BeNil())
		waiting, fourth := make(chan struct{}), make(chan func())
		go func() {
			defer GinkgoRecover()
			end, err := l.Slots(ctx, 1, func([]string) { close(waiting) })
			Expect(err).NotTo(HaveOccurred())
			fourth <- end
		}()
		Eventually(waiting).Should(BeClosed())
		Expect(syscall.Kill(pid, syscall.SIGKILL)).To(Succeed())
		var end func()
		Eventually(fourth).WithTimeout(5 * time.Second).Should(Receive(&end))
		end()
		others()
		Expect(l.Lease(run.Name)).NotTo(BeNil())
	})

	It("ends with it, and has the name of when it began, however long the run waited", func(ctx SpecContext) {
		dir := GinkgoT().TempDir()
		l := checkcluster.NewLocks(dir)
		others, err := l.Slots(ctx, checkcluster.Slots, func([]string) {})
		Expect(err).NotTo(HaveOccurred())
		held := make(chan checkcluster.Running)
		go func() {
			defer GinkgoRecover()
			run, err := checkcluster.Hold(ctx, l, 1)
			Expect(err).NotTo(HaveOccurred())
			held <- run
		}()
		Consistently(held).WithTimeout(1100 * time.Millisecond).ShouldNot(Receive())
		began := time.Now().Truncate(time.Second)
		others()
		var run checkcluster.Running
		Eventually(held).WithTimeout(5 * time.Second).Should(Receive(&run))
		_, named, ok := checkrun.RunOf(checkrun.MetaPool(run.Name))
		Expect(ok).To(BeTrue())
		Expect(named).NotTo(BeTemporally("<", began))
		Expect(run.End()).To(Succeed())
		Expect(l.Idle()).NotTo(BeNil())
		Expect(os.ReadDir(filepath.Join(dir, "rgw-go-check.c.runs"))).To(BeEmpty())
	})
})
