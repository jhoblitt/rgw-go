package rgwpause_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/gbytes"
	"github.com/onsi/gomega/gexec"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("the start of a spec process's builder", func() {
	It("fails the spec that asks for it where the specs have no cluster, and no other", func(ctx SpecContext) {
		GinkgoT().Setenv(cephtest.ConfEnv, "")
		var shared rgwpause.Shared
		Expect(InterceptGomegaFailure(func() {
			_, _, err := shared.Get(ctx)
			Expect(err).NotTo(HaveOccurred())
		})).To(MatchError(ContainSubstring(cephtest.ConfEnv + " is not set")))
	})
})

var _ = Describe("the shell a builder runs under", func() {
	It("removes the builder's directory though its process group is told to end", func(ctx SpecContext) {
		dir := filepath.Join(GinkgoT().TempDir(), "builder")
		Expect(os.Mkdir(dir, 0o700)).To(Succeed())
		cmd := exec.CommandContext(ctx, "sh", "-c", rgwpause.BuilderScript, "rgwpause", dir, "sh", "-c", "echo up; exec cat") //nolint:gosec // the package's own script
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		_, err := cmd.StdinPipe() // stays open, as the spec process lives
		Expect(err).NotTo(HaveOccurred())
		session, err := gexec.Start(cmd, GinkgoWriter, GinkgoWriter)
		Expect(err).NotTo(HaveOccurred())
		Eventually(session).WithContext(ctx).WithTimeout(30 * time.Second).Should(gbytes.Say("up"))
		// Not SIGINT or SIGHUP: the shell cannot trap one that whoever started
		// the specs, such as nohup, has it ignore.
		Expect(syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)).To(Succeed())
		Eventually(session).WithContext(ctx).WithTimeout(30 * time.Second).Should(gexec.Exit(128 + int(syscall.SIGTERM)))
		Expect(dir).NotTo(BeAnExistingFile())
	})
})
