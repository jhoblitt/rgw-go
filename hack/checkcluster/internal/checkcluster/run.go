package checkcluster

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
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
	// stopLimit is how long an interrupted Ginkgo has to run its cleanup, and
	// a script of hack/rooket to stop.
	stopLimit = 30 * time.Second
)

// runOptions are the run command's.
type runOptions struct {
	release  string
	prebuilt bool // run the checkout's build, and compile nothing
	focus    string
	part     checkrun.Part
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
		"--timeout=" + r.timeout.String(), "--label-filter=" + r.part.Filter(r.release), "--silence-skips",
		"--output-dir=" + r.out, "--json-report=" + specrun.ReportFile,
	}
	if r.focus != "" {
		args = append(args, "--focus="+r.focus)
	}
	env := []string{
		checkrun.ConfEnv + "=" + conf, checkrun.RunEnv + "=" + r.name, checkrun.PartEnv + "=" + r.part.String(),
		checkrun.ClusterEnv + "=" + r.site.Name,
	}
	args = slices.Concat(b.ginkgo[1:], args, b.specs)
	cmd := r.command(ctx, env, b.ginkgo[0], args...)
	// The specs' processes inherit the locks, and hold them on if the run is
	// killed and they are not.
	cmd.ExtraFiles = r.locks
	return cmd.Run()
}

// hold waits for the run's slots, names the run, whose pools a sweep takes to
// be as old as its name says, and takes the name's lease. end lets go of all.
func (r *runner) hold(ctx context.Context, l locks) (end func() error, err error) {
	r.locks, err = l.slots(ctx, r.procs, func(busy []string) {
		slog.InfoContext(ctx, "waiting for process slots", slog.String("cluster", l.name), slog.Int("procs", r.procs), slog.Any("held_by", busy))
	})
	if err != nil {
		return nil, err
	}
	r.name = checkrun.NewRun(time.Now())
	lease, err := l.lease(r.name)
	if err != nil {
		letGo(r.locks)
		return nil, err
	}
	r.locks = append(r.locks, lease)
	return func() error {
		defer letGo(r.locks)
		return os.Remove(lease.Name())
	}, nil
}

// run runs the specs. Its error says which of three things went wrong: the
// run could not start, the cluster broke, or specs failed.
func (r *runner) run(ctx context.Context) (err error) {
	start := time.Now()
	dir, err := checkrun.LockDir()
	if err != nil {
		return err
	}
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

	l := locks{dir: dir, name: r.site.Name}
	var end func() error
	err = r.phase("slots", func() (err error) {
		end, err = r.hold(ctx, l)
		return err
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, end()) }()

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
			return c.remove(cleanup, r.name, append(checkrun.Pools(r.name), checkrun.Client(r.name)))
		}))
		slog.InfoContext(cleanup, "run over", slog.String("run", r.name), slog.Any("seconds", r.seconds))
	}()
	err = r.phase("pools", func() (err error) {
		swept, err := c.sweep(ctx, l, time.Now())
		if len(swept) > 0 {
			slog.InfoContext(ctx, "removed what dead runs left", slog.Any("names", swept))
		}
		if err != nil {
			return fmt.Errorf("removing what dead runs left: %w", err)
		}
		err = r.align(ctx, c, l)
		if err != nil {
			return err
		}
		conf, err = c.open(ctx, r.name, r.out)
		return err
	})
	if err != nil {
		return fmt.Errorf("no spec ran: opening the run's pools on %s: %w", r.site.Name, err)
	}

	specs := r.phase("specs", func() error {
		return watched(ctx, watchEvery, c.look, func(ctx context.Context) error { return r.ginkgo(ctx, conf, b) })
	})
	if ctx.Err() != nil {
		return fmt.Errorf("interrupted: %w", context.Cause(ctx))
	}
	err = r.verdict(ctx, func(ctx context.Context) error { return c.check(ctx).err() }, pkgs, specs)
	if errors.Is(err, errStopped) {
		return err
	}
	return errors.Join(err, r.leftovers(), r.record(ctx, c, start))
}

// leftovers fails a run whose specs left objects on the cluster.
func (r *runner) leftovers() error {
	return r.phase("leftovers", func() error {
		objects, err := left(r.site.conf(), r.name)
		if err != nil || len(objects) == 0 {
			return err
		}
		suites, err := specrun.ReadReport(filepath.Join(r.out, specrun.ReportFile), r.root)
		return errors.Join(blame(objects, suites), err)
	})
}

// verdict says what the specs' outcome means, which on a failure takes the
// health check again, unless the watch has said already.
func (r *runner) verdict(ctx context.Context, check func(context.Context) error, pkgs []string, specs error) error {
	if errors.Is(specs, errStopped) {
		return fmt.Errorf("%w; what the specs report says nothing of rgw-go. The cluster is %s (%s)", specs, r.site.Name, r.site.remedy(r.release))
	}
	suites, err := specrun.ReadReport(filepath.Join(r.out, specrun.ReportFile), r.root)
	if err != nil {
		return errors.Join(specs, err)
	}
	passed, faults, err := r.tally(suites, pkgs)
	if err != nil {
		return errors.Join(specs, err)
	}
	if specs == nil && len(faults) == 0 {
		if passed == 0 {
			return fmt.Errorf("%w: the filter %q and the focus %q leave none", errNoSpecs, r.part.Filter(r.release), r.focus)
		}
		fmt.Fprintf(r.stdout, "check-cluster: %d specs passed on %s, Ceph %s\n", passed, r.site.Name, r.site.Version)
		return nil
	}
	for _, f := range faults {
		fmt.Fprintln(r.stdout, f)
	}
	if err := check(ctx); err != nil {
		return fmt.Errorf("the cluster broke: %s passed its health check before the specs and fails it now, so their failures say nothing of rgw-go (%s): %w",
			r.site.Name, r.site.remedy(r.release), err)
	}
	return errors.Join(fmt.Errorf("not every spec passed: %d failures, and the cluster %s is sound", len(faults), r.site.Name), specs)
}

// tally counts the specs that passed, and has a line for each spec the run
// picked that did not, for each failure outside a spec, and for each of pkgs
// that no suite is of.
func (r *runner) tally(suites []specrun.Suite, pkgs []string) (passed int, faults []string, err error) {
	filter, err := types.ParseLabelFilter(r.part.Filter(r.release))
	if err != nil {
		return 0, nil, fmt.Errorf("the label filter: %w", err)
	}
	focus, err := regexp.Compile(r.focus)
	if err != nil {
		return 0, nil, fmt.Errorf("the focus: %w", err)
	}
	fault := func(format string, a ...any) { faults = append(faults, fmt.Sprintf(format, a...)) }
	ran := map[string]bool{}
	for i := range suites {
		s := &suites[i]
		ran[s.Package] = true
		for _, f := range s.Faults {
			fault("failed: %s: %s", s.Package, f)
		}
		for i := range s.Results {
			res := &s.Results[i]
			// Ginkgo reports those that the filter and the focus leave out as
			// skipped too, or as pending if they are.
			picked := filter(res.Labels) && focus.MatchString(s.Name+" "+res.Text)
			switch {
			case res.State.Is(types.SpecStatePassed):
				passed++
			case res.State.Is(types.SpecStateFailureStates):
				fault("failed: %s", res)
			case res.State.Is(types.SpecStateSkipped) && picked:
				fault("skipped: %s: %s", res, cmp.Or(res.Message, "it gives no reason"))
			case res.State.Is(types.SpecStatePending) && picked:
				fault("pending: %s", res)
			}
		}
	}
	for _, p := range pkgs {
		if !ran[p] {
			fault("no suite ran: %s: either it calls no RunSpecs, or a spec ended its process", p)
		}
	}
	return passed, faults, nil
}

// record writes the run's record beside Ginkgo's report, with the writes Ceph
// counted.
func (r *runner) record(ctx context.Context, c *cluster, start time.Time) error {
	rec := specrun.Record{
		Release: r.release, Run: r.name, Root: r.root, Part: r.part.String(), Procs: r.procs, Packages: r.patterns, Focus: r.focus,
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
			// The specs of a narrowed run may only read.
			if rec.Writes, err = c.writes(counted, r.name); err != nil || rec.Writes > 0 || r.focus != "" || len(r.patterns) > 0 {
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
