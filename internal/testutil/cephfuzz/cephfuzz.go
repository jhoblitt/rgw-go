// Package cephfuzz runs fuzz tests on the cluster of make check-cluster.
//
// Ginkgo runs a suite's binary once a process and once a part of the specs, and
// with it the written inputs of every fuzz test in it. One that needs a cluster
// calls Start, by which it skips itself there, and a spec that calls Run has
// it run, so once a release and in the report. With TimeEnv set the same spec
// has it fuzz:
//
//	var _ = Describe("a query", cephtest.CheckCluster, cephfuzz.Turns(), func() {
//		It("is read as net/url reads it (FuzzQuery)", func(ctx SpecContext) {
//			cephfuzz.Run(ctx, "FuzzQuery", len(queries))
//		})
//	})
//
//	func FuzzQuery(f *testing.F) {
//		p := cephfuzz.Start(f)
//		for _, q := range queries { f.Add(q) }
//		var store *cephsite.Store
//		if p != nil {
//			store = cephsite.New(context.Background(), cephsite.Config{Cleanup: f.Cleanup})
//		}
//		f.Fuzz(func(t *testing.T, q string) {
//			defer p.Try(t)()
//			...
//		})
//	}
package cephfuzz

import (
	"context"
	"flag"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega" //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
)

// TimeEnv has Run fuzz for as long as it says, as go test's -fuzztime takes it.
// make fuzz-usage-trim and make fuzz-auth set it.
const TimeEnv = "RGW_GO_FUZZTIME"

const (
	// seedsLimit is how long the written inputs of a test may take.
	seedsLimit = 2 * time.Minute
	// stopLimit is how long an interrupted fuzz test has to clean up.
	stopLimit = 10 * time.Second
)

// Turns decorates the specs that call Run. While they fuzz they take turns, as
// each has as many workers as the run has processes.
func Turns() []any {
	if os.Getenv(TimeEnv) == "" {
		return []any{}
	}
	return []any{Serial}
}

// Run is the body of the spec that runs the fuzz test of the name, of the
// spec's own package: its inputs, of which its code adds seeds, or with TimeEnv
// set a fuzz run.
func Run(ctx context.Context, test string, seeds int) {
	GinkgoHelper()
	if span := os.Getenv(TimeEnv); span != "" {
		// The go command, since only what it builds for -fuzz tells the fuzzer
		// which code an input reached.
		suite, _ := GinkgoConfiguration()
		out, err := run(ctx, "go", "test", "-tags=ceph_preview,integration", "-timeout=0", "-run=^$",
			"-fuzz=^"+test+"$", "-fuzztime="+span, "-parallel="+strconv.Itoa(suite.ParallelTotal), ".")
		AddReportEntry(test+" on "+cephlink.Release().String(), out, ReportEntryVisibilityAlways)
		if err != nil {
			Fail("go test, whose output is in the report entry: " + err.Error())
		}
		return
	}
	self, err := os.Executable()
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(ctx, seedsLimit)
	defer cancel()
	out, err := run(ctx, self, "-test.v", "-test.run=^"+test+"$")
	GinkgoWriter.Print(out) // it names the site's namespace, for a run that finds an object left
	if err != nil {
		Fail(test + ", whose output is above: " + err.Error())
	}
	Expect(strings.Count(out, "--- PASS: "+test+"/seed#")).To(Equal(seeds), "the inputs its code adds that ran")
}

// run runs a command in a process group of its own, since go test does not pass
// on the interrupt that ends a fuzz run.
func run(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // this binary, or go test on its package
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = stopLimit
	out, err := cmd.CombinedOutput()
	return string(out), err
}

// Process is a process that tries inputs. No suite runs in it, so what fails
// the fixtures of internal/testutil fails the fuzz test, or the try under way.
type Process struct{ tb testing.TB }

// Start skips the fuzz test unless it was asked for by name, as Run does. It
// returns nil in the process that only hands a fuzz run's workers their
// inputs, which needs no fixture.
func Start(f *testing.F) *Process {
	f.Helper()
	given := func(name string) string { return flag.Lookup("test." + name).Value.String() }
	fuzzing := given("fuzz") != ""
	if given("run") == "" && !fuzzing {
		f.Skip("it needs a cluster: a spec of make check-cluster runs it (internal/testutil/cephfuzz)")
	}
	if fuzzing && given("fuzzworker") != "true" {
		return nil
	}
	p := &Process{tb: f}
	RegisterFailHandler(func(msg string, skip ...int) {
		p.tb.Fatalf("%s\n%s", msg, types.NewCodeLocation(append(skip, 0)[0]+1))
	})
	GinkgoWriter.TeeTo(os.Stdout)
	f.Cleanup(cephlink.End)
	return p
}

// Try has a fixture's failure be t's until the function it returns is called.
func (p *Process) Try(t *testing.T) (done func()) {
	was := p.tb
	p.tb = t
	return func() { p.tb = was }
}
