package checkcluster_test

import (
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

var _ = Describe("a run's hold on its cluster", func() {
	It("is a slot for each process, and a lease, which its specs keep when it is killed", func(ctx SpecContext) {
		l, root := checkcluster.NewLocks(GinkgoT().TempDir()), GinkgoT().TempDir()
		run, err := checkcluster.Hold(ctx, l, 3)
		Expect(err).NotTo(HaveOccurred())
		Expect(run.Ginkgo(ctx, root, "setsid sleep 60 >/dev/null 2>&1 & echo $! >pid")).To(Succeed())
		b, err := os.ReadFile(filepath.Join(root, "pid"))
		Expect(err).NotTo(HaveOccurred())
		pid, err := strconv.Atoi(strings.TrimSpace(string(b)))
		Expect(err).NotTo(HaveOccurred())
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
