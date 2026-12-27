package seam_test

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/bench/seam/internal/seam"
)

// signalOf is the signal that ended the process err reports, or 0.
func signalOf(err error) syscall.Signal {
	exitErr, ok := errors.AsType[*exec.ExitError](err)
	if !ok {
		return 0
	}
	ws, ok := exitErr.Sys().(syscall.WaitStatus)
	if !ok || !ws.Signaled() {
		return 0
	}
	return ws.Signal()
}

// timeouts stands in for context.WithTimeout: it hands each timeout the
// watchdog starts to the spec, which says when it passes.
type timeouts chan *timeout

type timeout struct {
	context.Context
	length time.Duration
	end    context.CancelFunc
	passed atomic.Bool
}

func newTimeout(parent context.Context) *timeout {
	ctx, cancel := context.WithCancel(parent)
	return &timeout{Context: ctx, end: cancel}
}

func (t timeouts) start(parent context.Context, length time.Duration) (context.Context, context.CancelFunc) {
	started := newTimeout(parent)
	started.length = length
	t <- started
	return started, started.end
}

func (t *timeout) Err() error {
	err := t.Context.Err()
	if err != nil && t.passed.Load() {
		return context.DeadlineExceeded
	}
	return err
}

func (t *timeout) pass() {
	t.passed.Store(true)
	t.end()
}

// The watchdog runs /bin/sh, never a benchmark or a container engine, so
// these specs stay hermetic. A loaded host may take seconds to run a script's
// first line, so a spec that stops a run waits for the run to be ready and
// then has the limit pass, rather than setting one the script has to beat.
var _ = Describe("Watchdog", func() {
	const (
		// Longer than any spec runs: only timeouts makes one pass.
		limit = time.Hour
		grace = 2 * time.Hour
		// Bounds a wait for a process, and is shorter than a hung run's sleep.
		patience = time.Minute
		polling  = 10 * time.Millisecond
	)

	var (
		out      *bytes.Buffer
		ready    string
		started  timeouts
		watchdog seam.Watchdog
	)

	BeforeEach(func() {
		out = &bytes.Buffer{}
		ready = filepath.Join(GinkgoT().TempDir(), "ready")
		GinkgoT().Setenv("SEAM_READY", ready)
		started = make(timeouts, 2)
		watchdog = seam.WatchdogWith(started.start)
	})

	sh := func(script string) seam.Process {
		return seam.Process{
			Path: "/bin/sh", Args: []string{"-c", script}, Env: []string{"SEAM_SPEC=seen"},
			Out: out, Limit: limit, Grace: grace,
		}
	}
	running := func(run func() error) <-chan error {
		done := make(chan error, 1)
		go func() { done <- run() }()
		Eventually(ready).WithTimeout(patience).WithPolling(polling).Should(BeARegularFile())
		return done
	}
	next := func(length time.Duration) *timeout {
		var t *timeout
		Eventually(started).WithTimeout(patience).WithPolling(polling).Should(Receive(&t))
		Expect(t.length).To(Equal(length))
		return t
	}
	result := func(done <-chan error) error {
		var err error
		Eventually(done).WithTimeout(patience).WithPolling(polling).Should(Receive(&err))
		return err
	}

	It("runs a process to its end with its environment, and returns its pid", func(ctx SpecContext) {
		pid, err := seam.HostWatchdog.Bench(ctx, sh(`echo "$SEAM_SPEC"; echo err >&2`))
		Expect(err).NotTo(HaveOccurred())
		Expect(pid).To(BeNumerically(">", 0))
		Expect(out.String()).To(Equal("seen\nerr\n"))
	})

	It("returns a failed process's exit, which is no stop", func(ctx SpecContext) {
		pid, err := seam.HostWatchdog.Bench(ctx, sh("exit 3"))
		Expect(pid).To(BeNumerically(">", 0))
		Expect(err).To(And(BeAssignableToTypeOf(&exec.ExitError{}), HaveField("ExitCode()", 3)))
		Expect(err).NotTo(MatchError(seam.ErrStopped))
	})

	It("stops a process past its limit with SIGTERM", func(ctx SpecContext) {
		done := running(func() error {
			_, err := watchdog.Bench(ctx, sh(`: >"$SEAM_READY"; exec sleep 120`))
			return err
		})
		next(limit).pass()
		err := result(done)
		Expect(err).To(MatchError(seam.ErrStopped))
		Expect(err).To(MatchError("stopped past its limit of 1h0m0s: signal: terminated"))
		Expect(signalOf(err)).To(Equal(syscall.SIGTERM), "the status the run exits with")
	})

	It("kills a process that ignores SIGTERM once the grace has passed", func(ctx SpecContext) {
		p := sh(`trap "" TERM; : >"$SEAM_READY"; exec sleep 120`)
		// os/exec times this one itself. Load can only lengthen it.
		p.Grace = 300 * time.Millisecond
		done := running(func() error {
			_, err := watchdog.Bench(ctx, p)
			return err
		})
		start := time.Now()
		next(limit).pass()
		err := result(done)
		Expect(err).To(MatchError(seam.ErrStopped))
		Expect(signalOf(err)).To(Equal(syscall.SIGKILL), "the status the run exits with")
		Expect(time.Since(start)).To(BeNumerically(">=", p.Grace), "it waits out the grace after SIGTERM")
	})

	It("reports a binary that cannot start with no pid", func(ctx SpecContext) {
		pid, err := seam.HostWatchdog.Bench(ctx, seam.Process{Path: "/nonexistent/seam.test", Out: out, Limit: limit})
		Expect(pid).To(BeZero())
		Expect(err).To(MatchError(ContainSubstring("starting /nonexistent/seam.test")))
	})

	Context("running a floor run's container", func() {
		var dir, engine string

		BeforeEach(func() {
			dir = GinkgoT().TempDir()
			// The fake engine's run is the container: it records its pid
			// under the container's name and runs as SEAM_RUN says, ignoring
			// SIGTERM as rados does as PID 1. Its kill records the name and,
			// unless SEAM_KILL is stuck, kills the run by its pid.
			engine = filepath.Join(dir, "engine")
			Expect(os.WriteFile(engine, []byte(`#!/bin/sh
dir=$(dirname "$0")
case "$1" in
run)
	echo $$ >"$dir/$4.pid"
	shift 4
	echo "args: $*"
	case "$SEAM_RUN" in
	fail) exit 3 ;;
	hang) trap "" TERM; : >"$SEAM_READY"; exec sleep 120 ;;
	esac
	;;
kill)
	echo "$2" >>"$dir/killed"
	[ "$SEAM_KILL" = stuck ] || kill -KILL "$(cat "$dir/$2.pid")"
	;;
esac
`), 0o700)).To(Succeed()) //nolint:gosec // the fixture is a script the spec runs
		})

		container := func() seam.Container {
			return seam.Container{Engine: engine, Name: "rgw-go-bench-floor-1-1", Args: []string{"image", "rados", "bench"}, Out: out, Limit: limit, Grace: grace}
		}
		killed := func() string {
			data, err := os.ReadFile(filepath.Join(dir, "killed"))
			if errors.Is(err, os.ErrNotExist) {
				return ""
			}
			Expect(err).NotTo(HaveOccurred())
			return string(data)
		}

		It("runs the container to its end, named, and kills nothing", func(ctx SpecContext) {
			GinkgoT().Setenv("SEAM_RUN", "")
			Expect(seam.HostWatchdog.Floor(ctx, container())).To(Succeed())
			Expect(out.String()).To(Equal("args: image rados bench\n"))
			Expect(filepath.Join(dir, "rgw-go-bench-floor-1-1.pid")).To(BeARegularFile())
			Expect(killed()).To(BeEmpty())
		})

		It("kills a failed run's container by name, should its client have left it running", func(ctx SpecContext) {
			GinkgoT().Setenv("SEAM_RUN", "fail")
			err := seam.HostWatchdog.Floor(ctx, container())
			Expect(err).To(And(BeAssignableToTypeOf(&exec.ExitError{}), HaveField("ExitCode()", 3)))
			Expect(killed()).To(Equal("rgw-go-bench-floor-1-1\n"))
		})

		It("kills the container by name past its limit", func(ctx SpecContext) {
			GinkgoT().Setenv("SEAM_RUN", "hang")
			done := running(func() error { return watchdog.Floor(ctx, container()) })
			next(limit).pass()
			err := result(done)
			Expect(err).To(MatchError(seam.ErrStopped))
			Expect(err).To(MatchError("stopped past its limit of 1h0m0s"))
			Expect(killed()).To(Equal("rgw-go-bench-floor-1-1\n"))
		})

		It("SIGKILLs a client that outlives its container's kill once the grace has passed", func(ctx SpecContext) {
			GinkgoT().Setenv("SEAM_RUN", "hang")
			GinkgoT().Setenv("SEAM_KILL", "stuck")
			done := running(func() error { return watchdog.Floor(ctx, container()) })
			next(limit).pass()
			waiting := next(grace)
			Expect(killed()).To(Equal("rgw-go-bench-floor-1-1\n"))
			Consistently(done).WithTimeout(200*time.Millisecond).WithPolling(polling).
				ShouldNot(Receive(), "it waits out the grace after the kill")
			waiting.pass()
			Expect(result(done)).To(MatchError(seam.ErrStopped))
		})

		It("reports an engine that cannot start", func(ctx SpecContext) {
			c := container()
			c.Engine = "/nonexistent/podman"
			Expect(seam.HostWatchdog.Floor(ctx, c)).To(MatchError(ContainSubstring("starting /nonexistent/podman")))
		})
	})
})
