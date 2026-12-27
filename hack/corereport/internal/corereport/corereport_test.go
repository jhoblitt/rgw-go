package corereport_test

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/corereport/internal/corereport"
)

// playback is a container engine whose container's tools print what they were
// recorded to print, but for gdb and dnf, which run the shell code they are
// given.
func playback(gdb, dnf string) string {
	GinkgoHelper()
	testdata, err := filepath.Abs("testdata")
	Expect(err).NotTo(HaveOccurred())
	engine := filepath.Join(GinkgoT().TempDir(), "engine")
	script := fmt.Sprintf(`#!/bin/bash
cd %q || exit 1
case "$3" in
readelf) cat notes.txt ;;
rpm) cat tentacle-owners.txt ;;
gdb) %s ;;
dnf) %s ;;
esac
`, testdata, gdb, dnf)
	Expect(os.WriteFile(engine, []byte(script), 0o700)).To(Succeed()) //nolint:gosec // a script the spec runs
	return engine
}

var _ = Describe("the backtrace of a process that was started with secrets", func() {
	// gdb.txt is the output for a core whose process had these in its arguments
	// and its environment.
	var secrets []string

	BeforeEach(func() { secrets = []string{"MADEUPARG", "MADEUPSEED", "MADEUPENV"} })

	It("holds none when gdb reads the core to its end", func(ctx SpecContext) {
		text, err := corereport.Backtrace(ctx, playback("cat gdb.txt", "true"))
		Expect(err).NotTo(HaveOccurred())
		Expect(text).To(And(HavePrefix("program: /usr/bin/python3.14\n"), ContainSubstring(" in rados_aio_wait_for_complete () from ")))
		for _, s := range secrets {
			Expect(text).NotTo(ContainSubstring(s))
		}
	})

	// The recording is cut where gdb dies: within its command line, and within
	// and past the ten lines after it.
	DescribeTable("holds none when gdb fails part way, and says how it failed",
		func(ctx SpecContext, cut, end, how string) {
			gdb := cut + " gdb.txt; echo; echo 'AWS_SECRET_ACCESS_KEY=MADEUPENV'; echo '#1  f (key=MADEUPENV)'; " + end
			text, err := corereport.Backtrace(ctx, playback(gdb, "true"))
			Expect(err).NotTo(HaveOccurred())
			Expect(text).To(ContainSubstring("(gdb failed: gdb: " + how + ")\n"))
			for _, s := range secrets {
				Expect(text).NotTo(ContainSubstring(s))
			}
		},
		Entry("in the command line", "head -c 240", "kill -KILL $$", "signal: killed"),
		Entry("after the command line", "head -n 4", "kill -KILL $$", "signal: killed"),
		Entry("in the libraries", "head -n 10", "exit 1", "exit status 1"),
		Entry("in the frames", "head -n 65", "kill -TERM $$", "signal: terminated"),
	)
})

var _ = Describe("the install of a package", func() {
	const (
		offline = "cat dnf-offline.txt; exit 1"
		noRepo  = "cat dnf-404.txt; exit 1"
		noMatch = "cat dnf-no-match.txt; exit 1"
	)

	It("says that a package could not be fetched, in dnf's own words", func(ctx SpecContext) {
		for _, dnf := range []string{offline, noRepo} {
			err := corereport.Install(ctx, playback("true", dnf), time.Minute)
			Expect(err).To(MatchError(corereport.ErrUnfetched))
			Expect(err).To(MatchError(ContainSubstring("exit status 1: Error: Failed to download metadata for repo ")))
		}
	})

	It("says so of a mirror that stalls too", func(ctx SpecContext) {
		err := corereport.Install(ctx, playback("true", "exec sleep 60"), 200*time.Millisecond)
		Expect(err).To(MatchError(corereport.ErrUnfetched))
		Expect(err).To(MatchError(ContainSubstring("dnf: context deadline exceeded: it had 200ms")))
	})

	It("tells a repository without the package from one that could not be reached", func(ctx SpecContext) {
		err := corereport.Install(ctx, playback("true", noMatch), time.Minute)
		Expect(err).To(MatchError(ContainSubstring("Error: Unable to find a match: librados2-debuginfo-2:20.2.4-0.el9.x86_64")))
		Expect(err).NotTo(MatchError(corereport.ErrUnfetched))
	})

	It("gives none of dnf's lines that is no error", func(ctx SpecContext) {
		err := corereport.Install(ctx, playback("true", "echo MADEUP; exit 1"), time.Minute)
		Expect(err).To(MatchError("dnf: exit status 1"))
	})

	It("leaves a backtrace without names when the debuginfo cannot be fetched", func(ctx SpecContext) {
		text, err := corereport.Backtrace(ctx, playback("cat gdb.txt", offline))
		Expect(err).To(MatchError(corereport.ErrUnfetched))
		Expect(strings.Count(text, "could not be installed, so its frames stay as offsets")).To(Equal(2))
		Expect(text).To(ContainSubstring("#4  "))
	})
})

var _ = Describe("the self-test's verdict", func() {
	const bare = "== backtrace\n#0  0x00007f12 in ?? () from /usr/lib64/librados.so.2\n"

	It("passes a report that names the function", func() {
		notice, err := corereport.Verdict(bare+"#1  "+corereport.Crashed+" (...)\n", false)
		Expect(err).NotTo(HaveOccurred())
		Expect(notice).To(BeEmpty())
	})

	It("fails one that does not, with every package installed", func() {
		_, err := corereport.Verdict(bare, false)
		Expect(err).To(MatchError("the report above does not name " + corereport.Crashed))
	})

	It("does not fail, and says that nothing was checked, when a mirror is down", func() {
		notice, err := corereport.Verdict(bare, true)
		Expect(err).NotTo(HaveOccurred())
		Expect(notice).To(MatchRegexp(`^\n::warning title=corereport::NOT CHECKED: gdb or the debuginfo could not be fetched[^\n]*\n$`),
			"a command of GitHub's is a line of its own")
	})
})

var _ = Describe("the directory a core is copied to", func() {
	DescribeTable("is the caller's, outside /tmp",
		func(dir string, ok bool) {
			err := corereport.CheckTempDir(dir)
			if ok {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(HavePrefix("set TMPDIR to an absolute directory outside /tmp")))
		},
		Entry("CI's", "/home/runner/work/_temp", true),
		Entry("one that only starts alike", "/tmpfs", true),
		Entry("none", "", false),
		Entry("/tmp", "/tmp/", false),
		Entry("one under it", "/var/../tmp/x", false),
		Entry("a relative one", "tmp", false),
	)

	It("is asked for before anything is run", func(ctx SpecContext) {
		GinkgoT().Setenv("TMPDIR", "")
		dir := filepath.Join(GinkgoT().TempDir(), "report")
		Expect(corereport.Run(ctx, []string{"squid", dir}, GinkgoWriter)).To(MatchError(HavePrefix("set TMPDIR")))
		Expect(dir).NotTo(BeADirectory())
	})
})
