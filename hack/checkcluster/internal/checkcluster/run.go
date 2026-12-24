package checkcluster

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/onsi/ginkgo/v2/types"

	"github.com/jhoblitt/rgw-go/hack/internal/specrun"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

const (
	// cleanupLimit bounds the removal of the run's pools, which an
	// interrupted run still does.
	cleanupLimit = time.Minute
	// writesLimit bounds the wait for the manager to hear of the run's
	// writes, which the OSDs report every five seconds.
	writesLimit = 40 * time.Second
	// stopLimit is how long an interrupted Ginkgo has to run its cleanup.
	stopLimit = 30 * time.Second
)

// runOptions are the run command's.
type runOptions struct {
	release  string
	prebuilt bool // run the checkout's build, and compile nothing
	focus    string
	procs    int
	timeout  time.Duration
	patterns []string
}

// runner is one run of the specs.
type runner struct {
	runOptions
	checkout
	out  string // where the run's results go
	site site

	name    string     // from when it has its slots
	locks   []*os.File // its slots and its lease
	seconds map[string]float64
}

// phase runs f and records how long it took.
func (r *runner) phase(name string, f func() error) error {
	start := time.Now()
	err := f()
	r.seconds[name] = time.Since(start).Seconds()
	return err
}

// ginkgo runs b's specs, leaving its report in the run's results.
func (r *runner) ginkgo(ctx context.Context, conf string, b binaries) error {
	args := []string{
		"run", "--procs=" + strconv.Itoa(r.procs), "--keep-going", "--no-color",
		"--timeout=" + r.timeout.String(), "--label-filter=" + checkrun.Filter(r.release), "--silence-skips",
		"--output-dir=" + r.out, "--json-report=" + specrun.ReportFile,
	}
	if r.focus != "" {
		args = append(args, "--focus="+r.focus)
	}
	env := []string{checkrun.ConfEnv + "=" + conf, checkrun.RunEnv + "=" + r.name}
	args = slices.Concat(b.ginkgo[1:], args, b.specs)
	cmd := r.command(ctx, env, b.ginkgo[0], args...)
	// The specs' processes inherit the locks, and hold them on if the run is
	// killed and they are not.
	cmd.ExtraFiles = r.locks
	return cmd.Run()
}

// run runs the specs. Its error says which of three things went wrong: the
// run could not start, the cluster broke, or specs failed.
func (r *runner) run(ctx context.Context) (err error) {
	start := time.Now()
	pkgs, err := r.packages(ctx, r.patterns)
	if err != nil {
		return err
	}
	var b binaries
	defer func() { err = errors.Join(err, b.remove()) }()
	err = r.phase("compile", func() (err error) {
		name := checkrun.NewRun(start)
		if r.prebuilt {
			b, err = r.built(ctx, r.out, name, pkgs)
		} else {
			b, err = r.fresh(ctx, r.out, name, pkgs)
		}
		return err
	})
	if err != nil {
		return err
	}

	l := locks{dir: lockDir(), name: r.site.Name}
	err = r.phase("slots", func() (err error) {
		r.locks, err = l.slots(ctx, r.procs, func(busy []string) {
			slog.InfoContext(ctx, "waiting for process slots", slog.String("cluster", r.site.Name), slog.Int("procs", r.procs),
				slog.Any("held_by", busy))
		})
		return err
	})
	if err != nil {
		return err
	}
	defer func() { letGo(r.locks) }()
	r.name = checkrun.NewRun(time.Now())
	lease, err := l.lease(r.name)
	if err != nil {
		return err
	}
	r.locks = append(r.locks, lease)
	defer func() { err = errors.Join(err, os.Remove(lease.Name())) }()

	var c *cluster
	err = r.phase("health", func() (err error) {
		if c, err = connect(ctx, r.site); err != nil {
			return err
		}
		return c.check(ctx).err()
	})
	if err != nil {
		if c != nil {
			err = errors.Join(err, c.Close())
		}
		return fmt.Errorf("no spec ran, as the cluster %s is not fit for it (%s): %w", r.site.Name, r.site.remedy(r.release), err)
	}
	defer func() { err = errors.Join(err, c.Close()) }()

	var conf string
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), cleanupLimit)
		defer cancel()
		err = errors.Join(err, r.phase("cleanup", func() error {
			return c.remove(cleanup, append(checkrun.Pools(r.name), checkrun.Client(r.name)))
		}))
		slog.InfoContext(cleanup, "run over", slog.String("run", r.name), slog.Any("seconds", r.seconds))
	}()
	if err := r.phase("pools", func() (err error) {
		swept, err := c.sweep(ctx, l, time.Now())
		if len(swept) > 0 {
			slog.InfoContext(ctx, "removed what dead runs left", slog.Any("names", swept))
		}
		if err != nil {
			return fmt.Errorf("removing what dead runs left: %w", err)
		}
		conf, err = c.open(ctx, r.name, r.out)
		return err
	}); err != nil {
		return fmt.Errorf("no spec ran: opening the run's pools on %s: %w", r.site.Name, err)
	}

	specs := r.phase("specs", func() error {
		return watched(ctx, watchEvery, c.look, func(ctx context.Context) error { return r.ginkgo(ctx, conf, b) })
	})
	switch {
	case ctx.Err() != nil:
		return fmt.Errorf("interrupted: %w", context.Cause(ctx))
	case errors.Is(specs, errStopped):
		return fmt.Errorf("%w; what the specs report says nothing of rgw-go. The cluster is %s (%s)", specs, r.site.Name, r.site.remedy(r.release))
	}
	return errors.Join(r.verdict(ctx, c, specs), r.record(ctx, c, start))
}

// verdict says what the specs' outcome means, which on a failure takes the
// health check again.
func (r *runner) verdict(ctx context.Context, c *cluster, specs error) error {
	suites, err := specrun.ReadReport(filepath.Join(r.out, specrun.ReportFile), r.root)
	if err != nil {
		return errors.Join(specs, err)
	}
	passed, failed := tally(suites)
	if specs == nil && len(failed) == 0 {
		if passed == 0 {
			return fmt.Errorf("%w: the filter %q and the focus %q leave none", errNoSpecs, checkrun.Filter(r.release), r.focus)
		}
		fmt.Fprintf(r.stdout, "check-cluster: %d specs passed on %s, Ceph %s\n", passed, r.site.Name, r.site.Version)
		return nil
	}
	for _, f := range failed {
		fmt.Fprintf(r.stdout, "failed: %s\n", f)
	}
	if err := c.check(ctx).err(); err != nil {
		return fmt.Errorf("the cluster broke: %s passed its health check before the specs and fails it now, so their failures say nothing of rgw-go (%s): %w",
			r.site.Name, r.site.remedy(r.release), err)
	}
	return fmt.Errorf("the specs failed: %d of them, and the cluster %s is sound: %w", len(failed), r.site.Name, specs)
}

// tally counts the specs that passed, and names those that did not and every
// failure outside a spec.
func tally(suites []specrun.Suite) (passed int, failed []string) {
	for i := range suites {
		s := &suites[i]
		for _, f := range s.Faults {
			failed = append(failed, s.Package+": "+f)
		}
		for i := range s.Results {
			res := &s.Results[i]
			switch {
			case res.State.Is(types.SpecStatePassed):
				passed++
			case res.State.Is(types.SpecStateFailureStates):
				failed = append(failed, res.String())
			}
		}
	}
	return passed, failed
}

// record writes the run's record beside Ginkgo's report, with the writes Ceph
// counted.
func (r *runner) record(ctx context.Context, c *cluster, start time.Time) error {
	rec := specrun.Record{
		Release: r.release, Run: r.name, Root: r.root, Procs: r.procs, Packages: r.patterns, Focus: r.focus,
	}
	var err error
	if rec.FSID, err = c.FSID(); err != nil {
		return fmt.Errorf("recording the run: %w", err)
	}
	if rec.CephVersion, err = c.version(ctx); err != nil {
		return fmt.Errorf("recording the run: %w", err)
	}
	err = r.phase("writes", func() (err error) {
		counted, cancel := context.WithTimeoutCause(ctx, writesLimit, fmt.Errorf("no write to %s was counted", strings.Join(checkrun.Pools(r.name), " or ")))
		defer cancel()
		for {
			if rec.Writes, err = c.writes(counted, r.name); err != nil || rec.Writes > 0 {
				return err
			}
			select {
			case <-counted.Done():
				return context.Cause(counted)
			case <-time.After(time.Second):
			}
		}
	})
	if err != nil {
		return fmt.Errorf("recording the run: %w", err)
	}
	suites, err := specrun.ReadReport(filepath.Join(r.out, specrun.ReportFile), r.root)
	if err != nil {
		return err
	}
	if first, ok := firstSpec(suites); ok {
		r.seconds["to_first_spec"] = first.Sub(start).Seconds()
	}
	rec.Seconds = maps.Clone(r.seconds)
	return specrun.WriteJSON(filepath.Join(r.out, specrun.RecordFile), rec)
}

// firstSpec is when the first spec started.
func firstSpec(suites []specrun.Suite) (first time.Time, ok bool) {
	for _, s := range suites {
		for i := range s.Results {
			res := &s.Results[i]
			if !res.Start.IsZero() && (!ok || res.Start.Before(first)) {
				first, ok = res.Start, true
			}
		}
	}
	return first, ok
}
