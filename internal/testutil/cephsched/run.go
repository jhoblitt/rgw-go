package cephsched

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"runtime"
	"runtime/debug"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

const (
	// replayEach is how many schedules there are to each that runs again to
	// see whether its seed gives the same one. One with a fault always does.
	replayEach = 50
	// hangLimit is how long a schedule may take over one step on a cluster
	// that answers in milliseconds.
	hangLimit = time.Minute
)

// Config says which schedules Run runs.
type Config struct {
	// Client is the process's connection. Nil is for schedules that send
	// nothing.
	Client radosclient.Cluster
	// AtOnce is how many run side by side, each on a Lane of its own.
	AtOnce int
	// First is the first seed, and Seeds how many there are.
	First uint64
	Seeds int
	// Stale ends the run once so many schedules in a row came to no order that
	// another had not come to, since a short schedule has few. 0 is never.
	Stale int
	// Stage makes a lane, whose tap is over c.
	Stage func(c radosclient.Cluster) Lane

	// hang is hangLimit when 0.
	hang time.Duration
}

// Lane is where one schedule after another runs.
type Lane struct {
	// Tap is what the lane's gateways send through.
	Tap *cephtap.Tap
	// Run runs a schedule and judges it. It is called in the schedule's
	// bubble, and what it opens there it gives to Sched.Close.
	Run func(s *Sched) Outcome
	// Steps says which operations are steps of the schedule. Another is sent
	// when it is asked for. Nil takes every one.
	Steps cephtap.Match
	// Clean removes what a schedule stored, for the next one. It is called
	// after every schedule, outside its bubble, and nil is nothing to remove.
	Clean func() error
}

// Fault is a state no order of the requests may leave.
type Fault struct {
	Kind string
	What string
	// Known names the open task that mends the defect it comes from, "" for one
	// that no task is known for.
	Known string
}

// name is the kind, after the task that is to mend it.
func (f Fault) name() string { return strings.TrimSpace(f.Known + " " + f.Kind) }

func (f Fault) String() string { return f.name() + ": " + f.What }

// Outcome is what a schedule came to.
type Outcome struct {
	// Line describes the end state. A replay must give the same one.
	Line   string
	Faults []Fault
}

// Found is a schedule with a fault.
type Found struct {
	Seed uint64
	Outcome
	Trace []string
}

func (f Found) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "seed %d: %s\n", f.Seed, f.Line)
	for _, fault := range f.Faults {
		fmt.Fprintf(&b, "  %s\n", fault)
	}
	for i, st := range f.Trace {
		fmt.Fprintf(&b, "  %3d %s\n", i+1, st)
	}
	return b.String()
}

// Report is what a Run found.
type Report struct {
	// Schedules is how many ran, Orders how many of them were different
	// orders, Steps the steps of them all, and Replays how many ran again.
	Schedules, Orders, Steps, Replays int
	Elapsed                           time.Duration
	// Found is the schedules with a fault, by seed.
	Found []Found
	// Last is the schedule of the highest seed.
	Last Found
	// Broken is what kept schedules from saying anything, and replays that
	// were not their schedule.
	Broken []error
}

// Kinds counts the schedules with each kind of fault that no task is known for.
func (r *Report) Kinds() map[string]int { return r.count(func(f Fault) bool { return f.Known == "" }) }

// Known counts the schedules with each kind of fault that a task is to mend, by
// the task and the kind.
func (r *Report) Known() map[string]int { return r.count(func(f Fault) bool { return f.Known != "" }) }

func (r *Report) count(of func(Fault) bool) map[string]int {
	kinds := map[string]int{}
	for _, f := range r.Found {
		has := map[string]bool{}
		for _, fault := range f.Faults {
			if of(fault) {
				has[fault.name()] = true
			}
		}
		for k := range has {
			kinds[k]++
		}
	}
	return kinds
}

// First is the schedule of the lowest seed with a fault that Kinds or Known
// counts under the name.
func (r *Report) First(name string) (Found, bool) {
	i := slices.IndexFunc(r.Found, func(f Found) bool {
		return slices.ContainsFunc(f.Faults, func(fault Fault) bool { return fault.name() == name })
	})
	if i < 0 {
		return Found{}, false
	}
	return r.Found[i], true
}

// String is a line of numbers, a line for each kind of fault that a task is
// known for, and the first schedule with each other kind.
func (r *Report) String() string {
	var b strings.Builder
	fmt.Fprintf(&b, "%d schedules in %.1f s, %d different orders, %d steps, %d replayed, faults %v, broken %d\n",
		r.Schedules, r.Elapsed.Seconds(), r.Orders, r.Steps, r.Replays, r.Kinds(), len(r.Broken))
	known := r.Known()
	for _, name := range slices.Sorted(maps.Keys(known)) {
		f, _ := r.First(name)
		fmt.Fprintf(&b, "known: %s in %d schedules, the first seed %d\n", name, known[name], f.Seed)
	}
	for _, kind := range slices.Sorted(maps.Keys(r.Kinds())) {
		f, _ := r.First(kind)
		fmt.Fprintf(&b, "first %s, %v", kind, f)
	}
	return b.String()
}

// Err is what the run broke on, and nil when every schedule can be believed,
// whatever its faults.
func (r *Report) Err() error { return errors.Join(r.Broken...) }

// lane is a Lane at work.
type lane struct {
	Lane
	out *outside
	now atomic.Pointer[Sched]
	// steps counts the lane's steps, for the watch over hangs, and busy says
	// that a schedule is under way.
	steps atomic.Int64
	busy  atomic.Bool
}

// result is one schedule's.
type result struct {
	Outcome
	seed  uint64
	trace []taken
	err   error
}

func (r *result) steps() []string {
	lines := make([]string, len(r.trace))
	for i, t := range r.trace {
		lines[i] = t.what
	}
	return lines
}

func (r *result) found() Found { return Found{Seed: r.seed, Outcome: r.Outcome, Trace: r.steps()} }

// differs says how again, of the same seed, is not r, "" when it is.
func (r *result) differs(again *result) string {
	a, b := r.steps(), again.steps()
	for i := range min(len(a), len(b)) {
		if a[i] != b[i] {
			return fmt.Sprintf("at step %d: %q, then %q", i+1, a[i], b[i])
		}
	}
	if len(a) != len(b) {
		return fmt.Sprintf("%d steps, then %d", len(a), len(b))
	}
	if one, two := fmt.Sprint(r.Outcome), fmt.Sprint(again.Outcome); one != two {
		return fmt.Sprintf("the same steps came to %s, then to %s", one, two)
	}
	return ""
}

// schedule runs the seed's in a bubble.
func (l *lane) schedule(seed uint64) (r result) {
	r.seed = seed
	l.busy.Store(true)
	defer l.busy.Store(false)
	defer l.steps.Add(1)
	defer func() {
		l.now.Store(nil)
		// synctest panics here when goroutines of the bubble wait for each
		// other for good.
		if e := recover(); e != nil {
			r.err = errors.Join(r.err, fmt.Errorf("%w: %v", errSchedule, e))
		}
		if l.Clean != nil && r.err == nil {
			r.err = l.Clean()
		}
	}()
	// synctest asks for a test only to fail it, which a schedule never does:
	// what panics in the bubble stays there.
	synctest.Test(new(testing.T), func(*testing.T) {
		s := newSched(seed, l.out, func() { l.steps.Add(1) })
		s.CatchUp()
		l.now.Store(s)
		guard := func(fn func()) {
			defer func() {
				if e := recover(); e != nil {
					err, ok := e.(error)
					if !ok || !errors.Is(err, errSchedule) {
						err = fmt.Errorf("%w: %v\n%s", errSchedule, e, debug.Stack())
					}
					r.err = errors.Join(r.err, err)
				}
			}()
			fn()
		}
		guard(func() { r.Outcome = l.Run(s) })
		r.trace = s.trace
		guard(s.end)
	})
	return r
}

// Run runs the schedules. It is called from a spec or its setup.
func Run(cfg Config) *Report {
	ginkgo.GinkgoHelper()
	start := time.Now()
	out := newOutside(cfg.Client, 4*cfg.AtOnce)
	var (
		rep    = &Report{}
		mu     sync.Mutex
		orders = map[string]bool{}
		last   = uint64(0)
		stale  int
		next   atomic.Uint64
		over   atomic.Bool
		lanes  = make([]*lane, cfg.AtOnce)
		wg     sync.WaitGroup
	)
	broke := func(format string, args ...any) {
		mu.Lock()
		defer mu.Unlock()
		rep.Broken = append(rep.Broken, fmt.Errorf(format, args...))
		over.Store(true)
	}
	take := func(l *lane, r *result) {
		o := order(r.trace)
		mu.Lock()
		rep.Schedules++
		rep.Steps += len(r.trace)
		if orders[o] {
			stale++
		} else {
			orders[o], stale = true, 0
		}
		if cfg.Stale > 0 && stale >= cfg.Stale {
			over.Store(true)
		}
		if len(r.Faults) > 0 {
			rep.Found = append(rep.Found, r.found())
		}
		if r.seed >= last {
			last, rep.Last = r.seed, r.found()
		}
		mu.Unlock()
		if len(r.Faults) == 0 && r.seed%replayEach != 0 {
			return
		}
		again := l.schedule(r.seed)
		mu.Lock()
		rep.Replays++
		mu.Unlock()
		if again.err != nil {
			broke("seed %d, run again: %w", r.seed, again.err)
		} else if how := r.differs(&again); how != "" {
			broke("seed %d, run again, was another schedule %s\n%v%v", r.seed, how, r.found(), again.found())
		}
	}
	for i := range lanes {
		wg.Go(func() {
			defer ginkgo.GinkgoRecover()
			l := &lane{out: out}
			l.Lane = cfg.Stage(out.telling(func(ctx context.Context, err error) {
				if s := l.now.Load(); s != nil {
					s.answered(Who(ctx), err)
				}
			}))
			l.Tap.Before(func(ctx context.Context, op cephtap.Op) {
				if s := l.now.Load(); s != nil && (l.Steps == nil || l.Steps(op)) {
					s.hold(ctx, Step{Op: op})
				}
			})
			mu.Lock()
			lanes[i] = l
			mu.Unlock()
			for !over.Load() {
				n := next.Add(1) - 1
				if n >= uint64(cfg.Seeds) { //nolint:gosec // a count
					return
				}
				r := l.schedule(cfg.First + n)
				if r.err != nil {
					broke("seed %d: %w\n%v", r.seed, r.err, r.found())
					return
				}
				take(l, &r)
			}
		})
	}
	// sofar is the report while lanes still run.
	sofar := func() *Report {
		mu.Lock()
		defer mu.Unlock()
		return &Report{
			Schedules: rep.Schedules, Orders: len(orders), Steps: rep.Steps, Replays: rep.Replays, Elapsed: time.Since(start),
			Found: slices.Clone(rep.Found), Last: rep.Last, Broken: slices.Clone(rep.Broken),
		}
	}
	done := make(chan struct{})
	go func() {
		wg.Wait()
		close(done)
	}()
	hang := cfg.hang
	if hang == 0 {
		hang = hangLimit
	}
	watch := time.NewTicker(hang / 4)
	defer watch.Stop()
	seen := make([]int64, len(lanes))
	since := make([]time.Time, len(lanes))
	for {
		select {
		case <-done:
			out.stop()
			slices.SortFunc(rep.Found, func(a, b Found) int { return int(math.Copysign(1, float64(a.Seed)-float64(b.Seed))) })
			rep.Orders, rep.Elapsed = len(orders), time.Since(start)
			return rep
		case now := <-watch.C:
			mu.Lock()
			at := slices.Clone(lanes)
			mu.Unlock()
			for i, l := range at {
				if l == nil || !l.busy.Load() || l.steps.Load() != seen[i] || since[i].IsZero() {
					if l != nil {
						seen[i], since[i] = l.steps.Load(), now
					}
					continue
				}
				if now.Sub(since[i]) < hang {
					continue
				}
				broke("a schedule took no step for %v. A goroutine of it that waits for something other than the schedule, "+
					"such as a lock that one with a held operation has, keeps it from going on:\n%s", hang, stuck())
				return sofar()
			}
		}
	}
}

// stuck is the stacks of the goroutines in bubbles that wait for something
// outside theirs.
func stuck() string {
	all := make([]byte, 16<<20)
	all = all[:runtime.Stack(all, true)]
	var out []string
	for g := range strings.SplitSeq(string(all), "\n\n") {
		header, _, _ := strings.Cut(g, "\n")
		if strings.Contains(header, "synctest bubble") && !strings.Contains(header, "durable") {
			out = append(out, g)
		}
	}
	return strings.Join(out, "\n\n")
}
