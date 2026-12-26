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
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega" //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// TimeEnv has Run fuzz for as long as it says, as go test's -fuzztime takes it.
// make fuzz-usage-trim and make fuzz-auth set it.
const TimeEnv = "RGW_GO_FUZZTIME"

// ownedEnv names the file to which a process that tries inputs adds each
// namespace it takes, before it stores anything there.
const ownedEnv = "RGW_GO_FUZZ_NAMESPACES"

const (
	// seedsLimit is how long the written inputs of a test may take.
	seedsLimit = 2 * time.Minute
	// stopLimit is how long an interrupted fuzz test has to clean up.
	stopLimit = 10 * time.Second
	// endLimit is how long a killed process has to be over.
	endLimit = 10 * time.Second
	// emptyLimit is how long removing what a fuzz test left may take.
	emptyLimit = time.Minute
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
// set a fuzz run. The spec's end removes what the test's processes left. They
// clean up too, but Go interrupts a fuzz run's worker one second after telling
// it to stop, whatever it is doing.
func Run(ctx context.Context, test string, seeds int) {
	GinkgoHelper()
	owned := filepath.Join(GinkgoT().TempDir(), "namespaces")
	Expect(os.WriteFile(owned, nil, 0o600)).To(Succeed())
	DeferCleanup(empty, owned)
	if span := os.Getenv(TimeEnv); span != "" {
		// The go command, since only what it builds for -fuzz tells the fuzzer
		// which code an input reached.
		suite, _ := GinkgoConfiguration()
		out, err := run(ctx, owned, "go", "test", "-tags=ceph_preview,integration", "-timeout=0", "-run=^$",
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
	out, err := run(ctx, owned, self, "-test.v", "-test.run=^"+test+"$")
	GinkgoWriter.Print(out) // it names the site's namespace, for a run that finds an object left
	if err != nil {
		Fail(test + ", whose output is above: " + err.Error())
	}
	Expect(strings.Count(out, "--- PASS: "+test+"/seed#")).To(Equal(seeds), "the inputs its code adds that ran")
}

// empty removes all that is stored in the namespaces the file names.
func empty(owned string) {
	GinkgoHelper()
	names, err := os.ReadFile(owned) //nolint:gosec // Run made it
	Expect(err).NotTo(HaveOccurred())
	ctx, cancel := context.WithTimeout(context.Background(), emptyLimit)
	defer cancel()
	for _, pool := range checkrun.Pools(cephtest.Run()) {
		Expect(cephlink.EmptyOf(ctx, cephlink.Cluster(), pool, strings.Fields(string(names)))).To(Succeed(), "removing what the fuzz test left")
	}
}

// run runs a command in a process group of its own, since go test does not pass
// on the interrupt that ends a fuzz run. None of the group outlives it, so
// that nothing is stored after it.
func run(ctx context.Context, owned, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // this binary, or go test on its package
	cmd.Env = append(os.Environ(), ownedEnv+"="+owned)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGINT) }
	cmd.WaitDelay = stopLimit
	out, err := cmd.CombinedOutput()
	if cmd.Process != nil {
		err = errors.Join(err, endGroup(cmd.Process.Pid))
	}
	return string(out), err
}

// endGroup kills what is left of a process group and returns once it is over.
func endGroup(group int) error {
	if err := syscall.Kill(-group, syscall.SIGKILL); err != nil {
		if errors.Is(err, syscall.ESRCH) {
			return nil
		}
		return fmt.Errorf("killing what is left of the fuzz test: %w", err)
	}
	for deadline := time.Now().Add(endLimit); ; time.Sleep(10 * time.Millisecond) {
		left, err := members(group)
		if err != nil || len(left) == 0 {
			return err
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("%w after %s: %s", errStays, endLimit, strings.Join(left, ", "))
		}
	}
}

var errStays = errors.New("processes of the fuzz test, which can still write to the cluster, outlive a kill")

// members are the processes of a group that can still run, each by its id. One
// whose parent has yet to wait for it cannot, once it has no other thread.
func members(group int) ([]string, error) {
	stats, err := filepath.Glob("/proc/[0-9]*/stat")
	if err != nil {
		return nil, fmt.Errorf("listing the processes: %w", err)
	}
	var found []string
	for _, path := range stats {
		stat, err := os.ReadFile(path) //nolint:gosec // of procfs
		if err != nil {
			continue // the process is over
		}
		// The fields after the command's name, which is in parentheses and may
		// hold any byte: the state, the parent, the group, and as the 18th the
		// count of threads (proc_pid_stat(5)).
		f := strings.Fields(string(stat[bytes.LastIndexByte(stat, ')')+1:]))
		if len(f) < 18 {
			return nil, fmt.Errorf("%w: %s", errStat, path)
		}
		if f[2] == strconv.Itoa(group) && (f[0] != "Z" || f[17] != "1") {
			found = append(found, filepath.Base(filepath.Dir(path)))
		}
	}
	return found, nil
}

var errStat = errors.New("a process's stat has too few fields")

// Process is a process that tries inputs. No suite runs in it, so what fails
// the fixtures of internal/testutil fails the fuzz test, or the try under way.
type Process struct {
	tb testing.TB
	// together has the failures of the functions Together runs, nil when it
	// runs none.
	together *failures
}

type failures struct {
	sync.Mutex
	texts []string
}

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
		text := msg + "\n" + types.NewCodeLocation(append(skip, 0)[0]+1).String()
		if p.together == nil {
			p.tb.Fatal(text)
		}
		p.together.Lock()
		p.together.texts = append(p.together.texts, text)
		p.together.Unlock()
		runtime.Goexit()
	})
	GinkgoWriter.TeeTo(os.Stdout)
	if path := os.Getenv(ownedEnv); path != "" {
		file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0) //nolint:gosec // Run made it
		if err != nil {
			f.Fatal(err)
		}
		GinkgoWriter.TeeTo(&owner{p: p, file: file})
	}
	f.Cleanup(cephlink.End)
	return p
}

// Try has a fixture's failure be t's until the function it returns is called.
func (p *Process) Try(t *testing.T) (done func()) {
	was := p.tb
	p.tb = t
	return func() { p.tb = was }
}

// Together runs the functions at once and returns when all are over. When
// fixtures failed in them, it is the caller's goroutine that ends, as
// testing.T has it, and nothing after the call runs.
func (p *Process) Together(do ...func()) {
	p.tb.Helper()
	failed := &failures{}
	p.together = failed
	var wg sync.WaitGroup
	for _, fn := range do {
		wg.Go(fn)
	}
	wg.Wait()
	p.together = nil
	if len(failed.texts) > 0 {
		p.tb.Fatal(strings.Join(failed.texts, "\n"))
	}
}

// owner adds to a file the namespaces that cephtest.Namespace writes of.
type owner struct {
	p    *Process
	file *os.File
}

func (o *owner) Write(b []byte) (int, error) {
	for line := range bytes.Lines(b) {
		ns, ok := strings.CutPrefix(string(line), checkrun.NamespaceLine(""))
		if !ok {
			continue
		}
		if _, err := o.file.WriteString(ns); err != nil {
			o.p.tb.Fatalf("naming the namespace to the spec that empties it: %v", err)
		}
	}
	return len(b), nil
}
