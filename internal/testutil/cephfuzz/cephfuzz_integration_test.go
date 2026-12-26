//go:build integration

package cephfuzz_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephfuzz"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// tookEnv names the file to which FuzzLeavesObject writes its namespace, and
// FuzzLeavesProcess the id of its process.
const tookEnv = "CEPHFUZZ_TEST_TOOK"

var _ = Describe("a fuzz test on the cluster", cephtest.CheckCluster, func() {
	Context("whose process ends without its clean-up", Ordered, func() {
		var took string
		BeforeAll(func() {
			took = filepath.Join(GinkgoT().TempDir(), "took")
			GinkgoT().Setenv(tookEnv, took)
		})

		It("runs", func(ctx SpecContext) {
			cephfuzz.Run(ctx, "FuzzLeavesObject", 1)
		})

		It("has left nothing once its spec is over", func(ctx SpecContext) {
			ns, err := os.ReadFile(took) //nolint:gosec // the spec's own
			Expect(err).NotTo(HaveOccurred())
			Expect(ns).NotTo(BeEmpty())
			p, err := cephlink.Cluster().Pool(ctx, cephtest.RunPool(), string(ns))
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(p.Close)
			var left []string
			Expect(p.ListObjects(ctx, func(oid, _ string) error { left = append(left, oid); return nil })).To(Succeed())
			Expect(left).To(BeEmpty())
		})
	})

	It("leaves no process once it has run", func(ctx SpecContext) {
		started := filepath.Join(GinkgoT().TempDir(), "started")
		GinkgoT().Setenv(tookEnv, started)
		cephfuzz.Run(ctx, "FuzzLeavesProcess", 1)
		pid, err := os.ReadFile(started) //nolint:gosec // the spec's own
		Expect(err).NotTo(HaveOccurred())
		Expect(pid).NotTo(BeEmpty())
		// Dead, it is there until the process that inherited it waits for it.
		if stat, err := os.ReadFile("/proc/" + string(pid) + "/stat"); err == nil {
			Expect(string(stat)).To(ContainSubstring(") Z "))
		}
	})

	It("ends a try with the failures of the fixtures it ran at once, before it judges anything", func(ctx SpecContext) {
		self, err := os.Executable()
		Expect(err).NotTo(HaveOccurred())
		out, err := exec.CommandContext(ctx, self, "-test.v", "-test.run=^FuzzFailsTogether$").CombinedOutput() //nolint:gosec // this binary
		Expect(err).To(HaveOccurred())
		Expect(string(out)).To(And(ContainSubstring("--- FAIL: FuzzFailsTogether/seed#0"), ContainSubstring("the first read"),
			ContainSubstring("the second read"), Not(ContainSubstring("judged"))))
	})
})

// FuzzLeavesObject stores an object and removes nothing, as a worker does that
// Go interrupts before its clean-up. The spec above runs it.
func FuzzLeavesObject(f *testing.F) {
	p := cephfuzz.Start(f)
	f.Add(uint8(0))
	f.Fuzz(func(t *testing.T, _ uint8) {
		defer p.Try(t)()
		ns := cephtest.Namespace()
		pool, err := cephlink.Cluster().Pool(t.Context(), cephtest.RunPool(), ns)
		Expect(err).NotTo(HaveOccurred())
		w := radosclient.NewWriteOp()
		w.WriteFull([]byte("x"))
		_, err = pool.Write(t.Context(), "left", w, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
		Expect(pool.Close()).To(Succeed())
		Expect(os.WriteFile(os.Getenv(tookEnv), []byte(ns), 0o600)).To(Succeed()) //nolint:gosec // the spec names it
	})
}

// FuzzLeavesProcess starts a process that outlives it. The spec above runs it.
func FuzzLeavesProcess(f *testing.F) {
	p := cephfuzz.Start(f)
	f.Add(uint8(0))
	f.Fuzz(func(t *testing.T, _ uint8) {
		defer p.Try(t)()
		cmd := exec.CommandContext(context.WithoutCancel(t.Context()), "sleep", "60")
		Expect(cmd.Start()).To(Succeed())
		Expect(os.WriteFile(os.Getenv(tookEnv), []byte(strconv.Itoa(cmd.Process.Pid)), 0o600)).To(Succeed()) //nolint:gosec // the spec names it
	})
}

// FuzzFailsTogether has fixtures fail in goroutines of their own. The spec
// above runs it.
func FuzzFailsTogether(f *testing.F) {
	p := cephfuzz.Start(f)
	f.Add(uint8(0))
	f.Fuzz(func(t *testing.T, _ uint8) {
		defer p.Try(t)()
		p.Together(func() { Expect("the first read").To(BeEmpty()) }, func() {}, func() { Expect("the second read").To(BeEmpty()) })
		t.Error("judged")
	})
}
