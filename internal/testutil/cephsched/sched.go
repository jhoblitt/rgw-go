package cephsched

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"sync"
	"testing/synctest"
	"time"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

const (
	// maxSteps is more than any schedule of a few requests takes.
	maxSteps = 5000
	// idleFor is how long the bubble's clock runs while nothing is held and a
	// request has not answered: it waits for a time, a pause of idleStep at a
	// time.
	idleFor  = 10 * time.Minute
	idleStep = 10 * time.Millisecond
	// stepTakes is what a step takes on the bubble's clock, so that no two
	// writes have the same mtime.
	stepTakes = time.Millisecond
)

// Actor is one request of a schedule.
type Actor struct {
	Name string
	// Err is what the request answered, once Done.
	Err error
	// Done says that it has answered.
	Done bool
	// Began and Ended are the steps at which it was first let run and at
	// which it answered, counted from 1, and 0 before.
	Began, Ended int
	// When, unless it is nil, says whether the request may begin yet.
	When func() bool
	// Dies, unless it is nil, is how many steps the request takes before it
	// takes no more, as when its gateway dies there. What it holds is let go
	// once the schedule has been judged.
	Dies *int

	begin chan struct{}
	// answer gets the request's error. Done and Err are the scheduler's to
	// set, so that whoever reads them on its goroutine races with nobody.
	answer chan error
	steps  int
}

func (a *Actor) dead() bool { return !a.Done && a.Dies != nil && a.steps >= *a.Dies }

type actorKey struct{}

// Named returns a context under which what a goroutine does is name's in the
// schedule. A gateway opened with it (driver.Open) sends its index completions
// so.
func Named(ctx context.Context, name string) context.Context {
	return context.WithValue(ctx, actorKey{}, name)
}

// Who is the name of who works under ctx: an actor's, or what Named gave.
func Who(ctx context.Context) string {
	if name, ok := ctx.Value(actorKey{}).(string); ok {
		return name
	}
	return nobody
}

// nobody is the name of a goroutine that Named gave none.
const nobody = "somebody"

// begins is the Wait of an actor's first step.
const begins = "begins"

// Step is what a goroutine of a schedule waits to be let do.
type Step struct {
	// Who is the actor's name, or what Named gave the goroutine.
	Who string
	// Op is the operation it is about to send.
	Op cephtap.Op
	// Wait is what it waits out, with no Op (Sched.Wait).
	Wait string
	// At is its place among the schedule's steps, from 1, and Refused what Ceph
	// answered the operation when it did not carry it out. Both are for a step
	// that was taken (Sched.Taken).
	At      int
	Refused string
}

// Waits matches a step that sends nothing.
func Waits(st Step) bool { return st.Wait != "" }

// Sends matches a step that sends an operation all of match take.
func Sends(match ...cephtap.Match) func(Step) bool {
	return func(st Step) bool {
		return st.Wait == "" && !slices.ContainsFunc(match, func(m cephtap.Match) bool { return !m(st.Op) })
	}
}

// what is the step without who takes it. It holds nothing that another run of
// the same seed would do otherwise: no version, no time, no namespace.
func (st Step) what() string {
	if st.Wait != "" {
		return st.Wait
	}
	parts := []string{string(st.Op.Kind), st.Op.OID}
	for _, step := range st.Op.Steps() {
		switch x := step.(type) {
		case *radosclient.ExecStep:
			parts = append(parts, x.Method)
		case *radosclient.RemoveStep:
			parts = append(parts, "remove")
		case *radosclient.WriteFullStep:
			parts = append(parts, "write-full")
		case *radosclient.WriteStep:
			parts = append(parts, "write")
		case *radosclient.CmpXattrStep:
			parts = append(parts, "if:"+x.Name)
		}
	}
	return strings.Join(parts, " ")
}

func (st Step) String() string { return st.Who + ": " + st.what() }

type held struct {
	Step
	leave chan struct{}
}

// Sched is one schedule. Its methods are for the goroutine that Lane.Run runs
// on, but for Wait.
//
// Until the first Go nothing is held, so what the schedule stores first goes
// straight to Ceph. From there to the end of Rest everything is.
type Sched struct {
	// Rand is drawn from the seed, for what else the schedule draws.
	Rand *rand.Rand

	out    *outside
	draw   drawer
	seed   uint64
	beat   func()
	after  []func(st Step)
	closes []func()

	mu      sync.Mutex
	holding bool
	held    []*held
	actors  []*Actor
	trace   []taken
	steps   []Step
	broken  error
	// going is who was let go and has no answer yet: Ceph's first one to them
	// is to the step's operation. refusal is that answer, "" for a success.
	going, refusal string
}

func newSched(seed uint64, out *outside, beat func()) *Sched {
	r := rand.New(rand.NewPCG(seed, 12)) //nolint:gosec // a schedule its seed gives again
	return &Sched{Rand: r, out: out, seed: seed, beat: beat, draw: newDrawer(seed, r)}
}

// Seed is what the schedule is drawn from.
func (s *Sched) Seed() uint64 { return s.seed }

// CatchUp brings the bubble's clock level with the host's, which the OSDs of a
// cluster on this host stamp with, unless it is ahead already. What a gateway
// stamps from here on is later than what an OSD has stamped so far.
func (s *Sched) CatchUp() { time.Sleep(time.Until(s.out.now())) }

// Close has fn run once the schedule is over and every actor has answered, the
// last one given first.
func (s *Sched) Close(fn func()) { s.closes = append(s.closes, fn) }

// AfterStep has fn run after every step, with all quiet again. What fn reads
// it reads past the tap (Lane.Tap): an operation of its own would be held, and
// nobody is left to let it go.
func (s *Sched) AfterStep(fn func(st Step)) { s.after = append(s.after, fn) }

// Go adds a request, which begins when the schedule draws it.
func (s *Sched) Go(name string, do func(ctx context.Context) error) *Actor {
	if !s.holding {
		synctest.Wait()
		s.setHolding(true)
	}
	a := &Actor{Name: name, begin: make(chan struct{}), answer: make(chan error, 1)}
	s.actors = append(s.actors, a)
	go func() {
		<-a.begin
		defer func() {
			if e := recover(); e != nil {
				err := fmt.Errorf("%s panicked: %v", name, e)
				s.fail(err)
				a.answer <- err
			}
		}()
		a.answer <- do(Named(context.Background(), name))
	}()
	return a
}

// Actors are the requests in the order Go was given them.
func (s *Sched) Actors() []*Actor { return s.actors }

// Taken are the steps taken so far. Their operations are in the order in which
// Ceph got them, since each was answered before the next was let go.
func (s *Sched) Taken() []Step { return s.steps }

func (s *Sched) setHolding(on bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.holding = on
}

// errSchedule is a schedule that says nothing of what it ran.
var errSchedule = errors.New("the schedule broke")

// fail has the schedule's own goroutine panic with err at its next step.
func (s *Sched) fail(err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.broken = errors.Join(s.broken, err)
}

// Wait holds the caller, as an operation of its would be, at a pause that what
// names: a gateway's backoff, whose end the schedule so draws. It returns ctx's
// error when that ends first.
func (s *Sched) Wait(ctx context.Context, what string) error {
	s.hold(ctx, Step{Wait: what})
	return ctx.Err()
}

func (s *Sched) hold(ctx context.Context, st Step) {
	st.Who = Who(ctx)
	h := &held{Step: st, leave: make(chan struct{})}
	s.mu.Lock()
	if !s.holding {
		s.mu.Unlock()
		return
	}
	s.held = append(s.held, h)
	s.mu.Unlock()
	select {
	case <-h.leave:
	case <-ctx.Done():
		s.mu.Lock()
		s.held = slices.DeleteFunc(s.held, func(o *held) bool { return o == h })
		s.mu.Unlock()
	}
}

// answered notes what Ceph gave who for a call, if it is the step's.
func (s *Sched) answered(who string, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if who != s.going {
		return
	}
	s.going = ""
	if e, ok := errors.AsType[*radosclient.Error](err); ok {
		s.refusal = strings.TrimPrefix((&radosclient.Error{Errno: e.Errno}).Error(), "rados: ")
	} else if err != nil {
		s.refusal = "an error"
	}
}

func (s *Sched) actor(name string) *Actor {
	if i := slices.IndexFunc(s.actors, func(a *Actor) bool { return a.Name == name }); i >= 0 {
		return s.actors[i]
	}
	return nil
}

// choices is what may happen next, by who does it: an actor that has not begun
// has no step. Those of one name are in an order that does not hang on which
// goroutine came first.
func (s *Sched) choices() (who []string, by map[string][]*held) {
	s.mu.Lock()
	defer s.mu.Unlock()
	by = map[string][]*held{}
	for _, a := range s.actors {
		if a.Began == 0 && !a.dead() && (a.When == nil || a.When()) {
			by[a.Name] = nil
			who = append(who, a.Name)
		}
	}
	for _, h := range s.held {
		if a := s.actor(h.Who); a != nil && a.dead() {
			continue
		}
		if len(by[h.Who]) == 0 {
			who = append(who, h.Who)
		}
		by[h.Who] = append(by[h.Who], h)
	}
	for _, hs := range by {
		slices.SortStableFunc(hs, func(a, b *held) int { return cmp.Compare(a.what(), b.what()) })
	}
	slices.Sort(who)
	return who, by
}

// step lets who take a step: which of several, r draws, nil the first.
func (s *Sched) step(who string, hs []*held, r *rand.Rand) {
	n := len(s.trace) + 1
	if n > maxSteps {
		panic(fmt.Errorf("%w: no end after %d steps", errSchedule, maxSteps))
	}
	a := s.actor(who)
	if a != nil {
		a.steps++
	}
	st := Step{Who: who, Wait: begins}
	if a != nil && a.Began == 0 {
		a.Began = n
		close(a.begin)
	} else {
		h := hs[0]
		if r != nil && len(hs) > 1 {
			h = hs[r.IntN(len(hs))]
		}
		st = h.Step
		s.mu.Lock()
		s.held = slices.DeleteFunc(s.held, func(o *held) bool { return o == h })
		s.going, s.refusal = who, ""
		s.mu.Unlock()
		close(h.leave)
	}
	st.At = n
	s.trace = append(s.trace, newTaken(st))
	s.steps = append(s.steps, st)
	s.quiet()
	s.mu.Lock()
	if st.Wait == "" && s.refusal != "" {
		st.Refused = s.refusal
		s.steps[n-1].Refused = s.refusal
		s.trace[n-1].what += " -> " + s.refusal
	}
	s.going = ""
	s.mu.Unlock()
	for _, fn := range s.after {
		fn(st)
	}
	time.Sleep(stepTakes)
	s.beat()
}

// quiet settles the schedule, and panics once a goroutine of it has failed.
func (s *Sched) quiet() {
	s.settle()
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.broken != nil {
		panic(fmt.Errorf("%w: %w", errSchedule, s.broken))
	}
}

// Let lets a take its next step, and reports whether it had one.
func (s *Sched) Let(a *Actor) bool {
	s.quiet()
	_, by := s.choices()
	hs, ok := by[a.Name]
	if ok {
		s.step(a.Name, hs, nil)
	}
	return ok
}

// LetOne is Let for the first of a's steps that at takes: a gateway can have
// several of its own to send.
func (s *Sched) LetOne(a *Actor, at func(Step) bool) bool {
	s.quiet()
	_, by := s.choices()
	i := slices.IndexFunc(by[a.Name], func(h *held) bool { return at(h.Step) })
	if i >= 0 {
		s.step(a.Name, by[a.Name][i:], nil)
	}
	return i >= 0
}

// Until runs a, with what is no actor's, up to a step that at takes, and
// reports whether a came to one before it answered or died.
func (s *Sched) Until(a *Actor, at func(Step) bool) bool {
	for idle := time.Duration(0); ; {
		s.quiet()
		if a.Done || a.dead() {
			return false
		}
		who, by := s.choices()
		if hs := by[a.Name]; len(hs) > 0 && at(hs[0].Step) {
			return true
		}
		if _, ok := by[a.Name]; ok {
			s.step(a.Name, by[a.Name], nil)
			continue
		}
		if i := slices.IndexFunc(who, func(w string) bool { return s.actor(w) == nil }); i >= 0 {
			s.step(who[i], by[who[i]], nil)
			continue
		}
		idle = s.idle(idle)
	}
}

// Past is Until with that step taken too.
func (s *Sched) Past(a *Actor, at func(Step) bool) bool { return s.Until(a, at) && s.Let(a) }

// Rest draws one step after another until every actor has answered or died and
// nothing else is held. Nothing is held from then on, but for the dead.
func (s *Sched) Rest() {
	for idle := time.Duration(0); ; {
		s.quiet()
		if who, by := s.choices(); len(who) > 0 {
			w := s.draw.next(len(s.trace), who)
			s.step(w, by[w], s.Rand)
			idle = 0
			continue
		}
		if !slices.ContainsFunc(s.actors, func(a *Actor) bool { return !a.Done && !a.dead() }) {
			break
		}
		idle = s.idle(idle)
	}
	s.setHolding(false)
}

// settle waits until every goroutine of the schedule waits, takes the answers
// there are, and reports whether every actor has answered.
func (s *Sched) settle() bool {
	synctest.Wait()
	all := true
	for _, a := range s.actors {
		select {
		case a.Err = <-a.answer:
			a.Done, a.Ended = true, len(s.trace)
		default:
			all = all && a.Done
		}
	}
	return all
}

// idle lets the bubble's clock run on for a goroutine that waits for a time.
func (s *Sched) idle(so time.Duration) time.Duration {
	if so >= idleFor {
		panic(fmt.Errorf("%w: nothing to let go for %v", errSchedule, idleFor))
	}
	time.Sleep(idleStep)
	return so + idleStep
}

// end lets every goroutine run to its end and closes what the schedule opened.
func (s *Sched) end() {
	s.mu.Lock()
	s.holding = false
	for _, h := range s.held {
		close(h.leave)
	}
	s.held = nil
	s.mu.Unlock()
	for _, a := range s.actors {
		if a.Began == 0 {
			a.Began = len(s.trace) + 1
			close(a.begin)
		}
	}
	for range int(idleFor / idleStep) {
		if s.settle() {
			break
		}
		time.Sleep(idleStep)
	}
	for _, fn := range slices.Backward(s.closes) {
		fn()
	}
	synctest.Wait()
}
