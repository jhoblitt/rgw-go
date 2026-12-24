//go:build integration

package rgwpause_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("the builder of a spec process's gateways", cephtest.CheckCluster, func() {
	It("has the library, and ends as the process does, its directory with it", func(ctx SpecContext) {
		dir, via, end, err := rgwpause.StartBuilder()
		Expect(err).NotTo(HaveOccurred())
		list := slices.Concat(via, []string{"ls", dir})
		Expect(exec.CommandContext(ctx, list[0], list[1:]...).CombinedOutput()).To(ContainSubstring("rgwpause.so")) //nolint:gosec // the spec's own
		Expect(end()).To(Succeed())
		Eventually(func() error { _, err := os.Stat(dir); return err }).WithContext(ctx).WithTimeout(30 * time.Second).WithPolling(20 * time.Millisecond).
			Should(MatchError(os.ErrNotExist))
	})

	// left are the builders' directories in tmp.
	left := func(tmp string) []string {
		GinkgoHelper()
		var dirs []string
		entries, err := os.ReadDir(tmp)
		Expect(err).NotTo(HaveOccurred())
		for _, e := range entries {
			if e.IsDir() {
				dirs = append(dirs, e.Name())
			}
		}
		return dirs
	}
	// without leaves the spec's commands neither an engine nor a compiler.
	without := func() {
		GinkgoHelper()
		path := GinkgoT().TempDir()
		for _, tool := range []string{"sh", "rm"} {
			at, err := exec.LookPath(tool)
			Expect(err).NotTo(HaveOccurred())
			Expect(os.Symlink(at, filepath.Join(path, tool))).To(Succeed())
		}
		GinkgoT().Setenv("PATH", path)
	}
	// inBuilder reports whether the specs run in the release's builder already.
	inBuilder := func() bool { return os.Getenv("RGW_GO_TEST_CEPH_VERSION") != "" }

	It("says why it has no image or no library, and leaves nothing", func() {
		tmp := GinkgoT().TempDir()
		without()
		GinkgoT().Setenv("TMPDIR", tmp)
		why := `^building the builder's image: exit status \d+: .*bash`
		if inBuilder() {
			why = `^the builder ended before it had the pause library \(exit status \d+\): .*gcc`
		}
		_, _, _, err := rgwpause.StartBuilder() //nolint:dogsled // the error alone matters
		Expect(err).To(MatchError(MatchRegexp(why)))
		Expect(left(tmp)).To(BeEmpty())
	})

	if !inBuilder() {
		It("leaves nothing of one whose container does not start", func() {
			tmp := filepath.Join(GinkgoT().TempDir(), "a:b") // no engine mounts a path with a colon
			Expect(os.Mkdir(tmp, 0o700)).To(Succeed())
			GinkgoT().Setenv("TMPDIR", tmp)
			_, _, _, err := rgwpause.StartBuilder() //nolint:dogsled // the error alone matters
			Expect(err).To(MatchError(MatchRegexp(`^the builder ended before it had the pause library \(exit status \d+\): `)))
			Expect(left(tmp)).To(BeEmpty())
		})
	}

	It("starts for the next gateway after a start that failed, and is one for all that follow", func(ctx SpecContext) {
		tmp, path := GinkgoT().TempDir(), os.Getenv("PATH")
		without()
		GinkgoT().Setenv("TMPDIR", tmp)
		var shared rgwpause.Shared
		_, _, err := shared.Get(ctx)
		Expect(err).To(HaveOccurred())
		GinkgoT().Setenv("PATH", path)
		dir, end, err := shared.Get(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(end)
		again, _, err := shared.Get(ctx)
		Expect(err).NotTo(HaveOccurred())
		Expect(again).To(Equal(dir))
		Expect(left(tmp)).To(ConsistOf(filepath.Base(dir)))
	})

	It("goes on with its start for the next gateway when one gives up", func(ctx SpecContext) {
		tmp := GinkgoT().TempDir()
		GinkgoT().Setenv("TMPDIR", tmp)
		var shared rgwpause.Shared
		gaveUp, cancel := context.WithCancel(ctx)
		cancel()
		_, _, err := shared.Get(gaveUp)
		Expect(err).To(MatchError(context.Canceled))
		dir, end, err := shared.Get(ctx)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(end)
		Expect(left(tmp)).To(ConsistOf(filepath.Base(dir)))
	})
})
