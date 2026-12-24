package cephtap

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega" //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Pick is the operations a spec has picked, to be given one of the powers
// below. It takes one operation, the first that matches, unless Skip, Times or
// Every says otherwise.
type Pick struct {
	tap           *Tap
	at            types.CodeLocation
	match         []Match
	before, after Hook
	skip, times   int // times is 0 for every operation
	mayTakeNone   bool
	mayNotLand    bool
	armed         *armed
}

// armed is what a pick has armed, for the check at the spec's end.
type armed struct {
	at   types.CodeLocation
	arms []*Arm // under the Tap's lock
}

// Hook is a function of the spec's that runs at an operation o. The context is
// the one the gateway asked for it with, which says how long the gateway would
// wait and ends when it gives up.
//
// A hook may read and write what is stored. What it sends through the Tap
// itself meets the Tap's picks, its own included, so a hook of a pick that
// takes more than one operation sends through Tap.Direct.
type Hook func(ctx context.Context, o Op)

// On picks the operations that all of match take, every operation without a
// match. An operation goes to the first pick, in the order they were armed,
// that matches it and has operations left to take; no other pick sees it.
// When the spec ends, all of the Tap's picks take no more, and what they took
// runs to its end. The spec fails for a pick that did less than it says: one
// that took fewer operations than it was armed for, was given no power, still
// held an operation, never sent a late one, or whose After did not run. Open
// the store before picking from it, so that its close, which may wait for an
// operation, comes after that.
func (t *Tap) On(match ...Match) Pick {
	GinkgoHelper()
	at := types.NewCodeLocation(0)
	p := Pick{tap: t, at: at, match: match, times: 1, armed: &armed{at: at}}
	t.mu.Lock()
	t.picks = append(t.picks, p.armed)
	t.mu.Unlock()
	t.cleanup(t.finish)
	return p
}

// Skip lets the first n operations that match go to the picks armed later.
func (p Pick) Skip(n int) Pick {
	p.skip = n
	return p
}

// Times takes n operations.
func (p Pick) Times(n int) Pick {
	GinkgoHelper()
	Expect(n).To(BeNumerically(">", 0), "the operations a pick takes")
	p.times = n
	return p
}

// Every takes every operation until Disarm.
func (p Pick) Every() Pick {
	p.times = 0
	return p
}

// MayTakeNone lets the spec pass though the pick took fewer operations than it
// was armed for, or none, as in a sweep that ends once a gateway has nothing
// left to disturb. Arm.Hits says how many it took, and a spec that never asks
// fails, since nothing else tells a disturbance that did no harm from one that
// never came.
func (p Pick) MayTakeNone() Pick {
	p.mayTakeNone = true
	return p
}

// MayNotLand lets the spec pass though an operation the pick took never
// reached Ceph, so that its After did not run, its late sending sent nothing
// or its gate never let it go: the client would not send it, or its caller
// gave up while it was held.
func (p Pick) MayNotLand() Pick {
	p.mayNotLand = true
	return p
}

// Before runs fn when an operation arrives, before anything else is done with
// it, on the goroutine that asked for it. An assertion that fails in fn fails
// the spec.
func (p Pick) Before(fn Hook) Pick {
	p.before = fn
	return p
}

// After runs fn once an operation has landed, that is once Ceph has answered
// it, before the gateway hears of it, with the answer in the Op. The gateway's
// context cannot end the wait for the answer. With SendTwice fn runs between
// the two, and with SendLate once the late one has landed. It does not run for
// an operation the client itself would not send.
func (p Pick) After(fn Hook) Pick {
	p.after = fn
	return p
}

// Send sends the operations as they are, for a pick with a Before or an
// After.
func (p Pick) Send() *Arm {
	GinkgoHelper()
	Expect(p.before != nil || p.after != nil).To(BeTrue(), "a pick that only sends needs a Before or an After; to write operations down, use Record")
	return p.arm(fate{power: send})
}

// Refuse keeps the operations from Ceph and gives the gateway why's error.
func (p Pick) Refuse(why Refusal) *Arm {
	GinkgoHelper()
	p.checkRefusal(why)
	return p.arm(fate{power: refuse, why: why})
}

func (p Pick) checkRefusal(why Refusal) {
	GinkgoHelper()
	Expect(why).NotTo(BeZero(), "a refusal without an error is not one: take one of this package's")
	Expect(p.after).To(BeNil(), "a refused operation never lands, so its After would never run")
}

// LoseReply sends the operations, waits until they have landed, and gives the
// gateway what the client gives when it never hears a reply: its context's
// error for a read or a write whose context has ended, and else ETIMEDOUT. An
// error the client itself gives, having sent nothing, comes back as it is.
func (p Pick) LoseReply() *Arm {
	GinkgoHelper()
	return p.arm(fate{power: loseReply})
}

// SendTwice sends the operations a second time once they have landed, as the
// client does when a connection breaks before the reply, to an OSD that no
// longer knows the first. The gateway gets the reply to the second, as the
// client drops a reply to an earlier attempt
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osdc/Objecter.cc#L3448-L3458 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osdc/Objecter.cc#L3612-L3622 at v20.2.4).
func (p Pick) SendTwice() *Arm {
	GinkgoHelper()
	return p.arm(fate{power: sendTwice})
}

// SendLate keeps the operations back until the spec sends them, and gives the
// gateway at once what LoseReply does.
func (p Pick) SendLate() *Late {
	GinkgoHelper()
	l := &Late{}
	l.Arm = p.arm(fate{power: sendLate, late: l})
	l.owed = l.took
	return l
}

// Hold keeps each operation, and the gateway's call with it, until the spec
// decides what becomes of it. If the context of a held read or write ends
// first, the call returns its error and the operation is never sent. Any other
// call looks at its context only as it starts, so it waits on.
func (p Pick) Hold() *Gate {
	GinkgoHelper()
	g := &Gate{}
	g.Arm = p.arm(fate{power: hold, gate: g})
	return g
}

func (p Pick) arm(f fate) *Arm {
	a := &Arm{pick: p, fate: f}
	p.tap.mu.Lock()
	defer p.tap.mu.Unlock()
	p.armed.arms = append(p.armed.arms, a)
	p.tap.arms = append(p.tap.arms, a)
	return a
}

// endLimit is how long what the picks took may run on after the spec.
const endLimit = 5 * time.Second

// finish ends the picks that are left at the end of a spec. None of them takes
// anything more before the first lets go, so that a gateway let go cannot run
// into a pick whose spec is over. It waits for what they took, so that a
// function of the spec's fails that spec and no later one.
func (t *Tap) finish() {
	GinkgoHelper()
	t.mu.Lock()
	picks, arms := t.picks, slices.Clone(t.arms)
	t.picks = nil // those of a pick made later are its own finish's
	t.mu.Unlock()
	for _, a := range arms {
		a.Disarm()
	}
	for _, a := range arms {
		if g := a.fate.gate; g != nil {
			g.strand()
		}
	}
	ended := within(t.limit, func() bool {
		return !slices.ContainsFunc(arms, func(a *Arm) bool { return a.underWay() > 0 })
	})
	var wrong []string
	for _, p := range picks {
		if len(p.arms) == 0 {
			wrong = append(wrong, fmt.Sprintf("the pick at %s was given no power, so it did nothing", p.at))
		}
		for _, a := range p.arms {
			if n := a.underWay(); !ended && n > 0 {
				wrong = append(wrong, fmt.Sprintf("the pick at %s was still at work on %d operations %s after the spec", a.pick.at, n, t.limit))
			}
			wrong = append(wrong, a.missed()...)
		}
	}
	Expect(wrong).To(BeEmpty(), "what the spec's picks did not do")
}

// within waits until done, for at most limit, and reports whether it is.
func within(limit time.Duration, done func() bool) bool {
	for end := time.Now().Add(limit); !done(); time.Sleep(time.Millisecond) {
		if time.Now().After(end) {
			return false
		}
	}
	return true
}

// Acting is how many operations the Tap's picks have taken and not acted on
// yet, those their gateway no longer waits for included.
func (t *Tap) Acting() int {
	t.mu.Lock()
	arms := slices.Clone(t.arms)
	t.mu.Unlock()
	n := 0
	for _, a := range arms {
		a.mu.Lock()
		n += len(a.taken) - a.acted
		a.mu.Unlock()
	}
	return n
}

// power is one of the things that can be done to an operation.
type power string

const (
	send      power = "send"
	refuse    power = "refuse"
	loseReply power = "lose the reply of"
	sendTwice power = "send twice"
	sendLate  power = "send late"
	hold      power = "hold"
)

// fate is what becomes of an operation.
type fate struct {
	power power
	why   Refusal // refuse's
	late  *Late   // sendLate's
	gate  *Gate   // hold's
}

// cannot is what about f cannot be done to r, "" for nothing.
func (f fate) cannot(r *request) string {
	switch f.power {
	case refuse:
		if !f.why.fits(r.op) {
			return fmt.Sprintf("refuse the %s with %s, which Ceph gives to a write that adds data", r.op.name(), f.why)
		}
	case loseReply, sendTwice, sendLate:
		if r.again == nil {
			return fmt.Sprintf("%s the %s, which answers its caller as it runs", f.power, r.op.name())
		}
	}
	return ""
}

// Arm is a pick with its power.
type Arm struct {
	pick Pick
	fate fate

	mu      sync.Mutex
	off     bool
	skipped int
	taken   []*kept
	acted   int  // of taken, those the power has acted on
	over    int  // of taken, those that have gone their way
	afters  int  // the After's runs
	asked   bool // whether the spec asked what the arm took
}

// Hits is how many operations the arm's power has acted on: refused, sent and
// answered, kept back or brought to the gate, with the spec's functions run.
// Inside one of those, the operation at hand is not counted yet.
func (a *Arm) Hits() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = true
	return a.acted
}

// took is how many operations the arm has taken.
func (a *Arm) took() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.taken)
}

func (a *Arm) underWay() int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return len(a.taken) - a.over
}

func (a *Arm) act() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acted++
}

func (a *Arm) ask() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = true
}

// Ops returns the operations the arm has taken, in the order it took them,
// each as it stands now.
func (a *Arm) Ops() []Op {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.asked = true
	return opsOf(a.taken)
}

// Disarm takes no more operations. What has been taken keeps its fate.
func (a *Arm) Disarm() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.off = true
}

// missed is what the arm was armed for and has not done.
func (a *Arm) missed() []string {
	var wrong []string
	a.mu.Lock()
	got, afters, asked := len(a.taken), a.afters, a.asked
	a.mu.Unlock()
	if want := max(a.pick.times, 1); got < want && !a.pick.mayTakeNone {
		wrong = append(wrong, fmt.Sprintf("the pick at %s was armed to %s %d operations and took %d", a.pick.at, a.fate.power, want, got))
	}
	if a.pick.mayTakeNone && !asked {
		wrong = append(wrong, fmt.Sprintf("the pick at %s may take none, and the spec never asked for its Hits", a.pick.at))
	}
	if n := got - afters; a.pick.after != nil && n > 0 && !a.pick.mayNotLand {
		wrong = append(wrong, fmt.Sprintf("the After of the pick at %s did not run for %d operations that never landed", a.pick.at, n))
	}
	var lates []*Late
	if a.fate.late != nil {
		lates = append(lates, a.fate.late)
	}
	if g := a.fate.gate; g != nil {
		g.mu.Lock()
		lates = append(lates, g.lates...)
		if g.stranded > 0 {
			wrong = append(wrong, fmt.Sprintf("the pick at %s still held %d operations that the spec never let go", a.pick.at, g.stranded))
		}
		if g.lost > 0 && !a.pick.mayNotLand {
			wrong = append(wrong, fmt.Sprintf("the pick at %s held %d operations until their caller gave up, as one with the spec's context does when the spec ends; MayNotLand is for one that is to", a.pick.at, g.lost))
		}
		g.mu.Unlock()
	}
	for _, l := range lates {
		if left := l.left(); left > 0 {
			wrong = append(wrong, fmt.Sprintf("the pick at %s was to send %d operations late and never sent them", a.pick.at, left))
		}
	}
	return wrong
}

// take reports whether the arm takes r, which is then its to carry.
func (a *Arm) take(r *request) bool {
	if !a.pick.tap.matches(a.pick.match, r.kept.get()) {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.off || a.pick.times > 0 && len(a.taken) == a.pick.times {
		return false
	}
	if a.skipped < a.pick.skip {
		a.skipped++
		return false
	}
	a.taken = append(a.taken, r.kept)
	return true
}

// carry brings r to its fate and returns what the gateway is told.
func (a *Arm) carry(ctx context.Context, r *request) (uint64, error) {
	tap := a.pick.tap
	defer func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		a.over++
		if a.fate.power != hold { // what a gate holds has been acted on
			a.acted++
		}
	}()
	hook := func(fn Hook) {
		if fn != nil {
			tap.call(func() { fn(ctx, r.kept.get()) })
		}
	}
	hook(a.pick.before)
	f := a.fate
	waiting := r.op.heeds(ctx)
	if f.power == hold {
		h := f.gate.hold(r.kept)
		var ok bool
		if f, ok = h.wait(waiting); !ok {
			return 0, waiting.Err()
		}
	}
	landing := context.WithoutCancel(ctx)
	if not := f.cannot(r); not != "" {
		tap.call(func() { Expect(not).To(BeEmpty(), "what the pick at %s cannot do", a.pick.at) })
		f.power = send
	}
	// land sends r with s and runs the After once Ceph has answered.
	land := func(landing context.Context, s sender) (uint64, error) {
		ver, err := r.through(landing, s)
		if !unsent(landing, err) && a.pick.after != nil {
			hook(a.pick.after)
			a.mu.Lock()
			a.afters++
			a.mu.Unlock()
		}
		return ver, err
	}
	switch f.power {
	case refuse:
		return 0, r.fail(f.why)
	case loseReply:
		if _, err := land(landing, r.again()); unsent(landing, err) {
			return 0, err
		}
		return 0, r.unheard(ctx)
	case sendTwice:
		_, _ = land(landing, r.again()) //nolint:errcheck // the client drops the first reply
		return r.through(landing, r.send)
	case sendLate:
		again := r.again()
		f.late.ops.put(&keptBack{send: func(ctx context.Context) (uint64, error) { return land(ctx, again) }})
		return 0, r.unheard(ctx)
	}
	if a.pick.after == nil {
		return r.through(waiting, r.send)
	}
	return land(landing, r.send)
}

// call runs a function of the spec's.
func (t *Tap) call(fn func()) {
	defer t.rescue()
	fn()
}

// unheard is what the client gives for an operation it hears no reply to.
func (r *request) unheard(ctx context.Context) error {
	if err := r.op.heeds(ctx).Err(); err != nil {
		return err
	}
	return r.fail(ETIMEDOUT)
}

// unsent reports whether err, what the client returned for an operation, says
// that no answer to it came from Ceph.
func unsent(ctx context.Context, err error) bool {
	return errors.Is(err, radosclient.ErrClosed) || errors.Is(err, radosclient.ErrBadOp) || errors.Is(err, radosclient.ErrNULName) ||
		ctx.Err() != nil && errors.Is(err, ctx.Err())
}

// Late is the operations a SendLate keeps back.
type Late struct {
	*Arm
	ops  queue[*keptBack]
	owed func() int // how many the spec is to send

	mu    sync.Mutex
	sent  int // those Ceph answered
	tried int // those the client would not send
}

type keptBack struct {
	send  sender
	tried bool
}

// Send sends the oldest operation kept back, once there is one, and returns
// Ceph's answer. One the client did not send, as under a context that has
// ended, is kept back still.
func (l *Late) Send(ctx context.Context) (version uint64, err error) {
	GinkgoHelper()
	l.ask()
	o, err := l.ops.take(ctx)
	Expect(err).NotTo(HaveOccurred(), "waiting for an operation to send late")
	version, err = o.send(ctx)
	l.mu.Lock()
	defer l.mu.Unlock()
	if o.tried {
		l.tried--
	}
	if o.tried = unsent(ctx, err); o.tried {
		l.tried++
		l.ops.putBack(o)
	} else {
		l.sent++
	}
	return version, err
}

// left is how many operations the spec has yet to send.
func (l *Late) left() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	left := l.owed() - l.sent
	if l.pick.mayNotLand {
		left -= l.tried
	}
	return left
}

// Gate is the operations a Hold keeps.
type Gate struct {
	*Arm
	arrived  queue[*Held]
	mu       sync.Mutex
	open     bool
	ended    bool // the spec ended with the gate shut
	stranded int  // the operations let go by that
	lost     int  // the operations whose caller gave up while they were held
	held     []*Held
	lates    []*Late // of the operations let go with SendLate
}

// Next returns the next operation the gate holds, in the order they arrived,
// waiting for one if there is none. It returns each operation once.
func (g *Gate) Next(ctx context.Context) *Held {
	GinkgoHelper()
	g.ask()
	h, err := g.arrived.take(ctx)
	Expect(err).NotTo(HaveOccurred(), "waiting for an operation to hold")
	return h
}

// Held returns the operations that wait at the gate now, in the order they
// arrived.
func (g *Gate) Held() []*Held {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.held = slices.DeleteFunc(g.held, func(h *Held) bool { return !h.waits() })
	return slices.Clone(g.held)
}

// Open sends every operation that waits at the gate, and holds no more.
func (g *Gate) Open() {
	g.Disarm()
	g.mu.Lock()
	g.open = true
	g.mu.Unlock()
	for _, h := range g.Held() {
		_ = h.decide(fate{power: send}) //nolint:errcheck // one decided meanwhile keeps its fate
	}
}

// strand is Open at the spec's end, when nobody is left to let go of what the
// gate holds or is about to.
func (g *Gate) strand() {
	g.Disarm()
	g.mu.Lock()
	if !g.open {
		g.open, g.ended = true, true
	}
	g.mu.Unlock()
	n := 0
	for _, h := range g.Held() {
		if h.decide(fate{power: send}) == nil {
			n++
		}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.stranded += n
}

func (g *Gate) hold(k *kept) *Held {
	h := &Held{gate: g, kept: k, decided: make(chan struct{})}
	g.mu.Lock()
	defer g.mu.Unlock()
	g.act()
	if g.open {
		if g.ended {
			g.stranded++
		}
		h.fate = &fate{power: send}
		close(h.decided)
		return h
	}
	g.held = append(g.held, h)
	g.arrived.put(h)
	return h
}

// Held is an operation at a gate. Each of its methods but Op lets it go, and
// it can be let go once.
type Held struct {
	gate    *Gate
	kept    *kept
	decided chan struct{}

	mu   sync.Mutex
	gone bool
	fate *fate
}

var (
	errLetGo = errors.New("the operation has been let go already")
	errGone  = errors.New("the gateway's context ended, so the operation will not be sent")
)

// Op returns the operation as it stands now.
func (h *Held) Op() Op { return h.kept.get() }

// Send sends the operation.
func (h *Held) Send() {
	GinkgoHelper()
	Expect(h.decide(fate{power: send})).To(Succeed())
}

// Refuse is Pick.Refuse for the operation.
func (h *Held) Refuse(why Refusal) {
	GinkgoHelper()
	h.gate.pick.checkRefusal(why)
	Expect(h.decide(fate{power: refuse, why: why})).To(Succeed())
}

// LoseReply is Pick.LoseReply for the operation.
func (h *Held) LoseReply() {
	GinkgoHelper()
	Expect(h.decide(fate{power: loseReply})).To(Succeed())
}

// SendTwice is Pick.SendTwice for the operation.
func (h *Held) SendTwice() {
	GinkgoHelper()
	Expect(h.decide(fate{power: sendTwice})).To(Succeed())
}

// SendLate is Pick.SendLate for the operation.
func (h *Held) SendLate() *Late {
	GinkgoHelper()
	l := &Late{Arm: h.gate.Arm, owed: func() int { return 1 }}
	Expect(h.decide(fate{power: sendLate, late: l})).To(Succeed())
	h.gate.mu.Lock()
	defer h.gate.mu.Unlock()
	h.gate.lates = append(h.gate.lates, l)
	return l
}

func (h *Held) decide(f fate) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case h.gone:
		return errGone
	case h.fate != nil:
		return errLetGo
	}
	h.fate = &f
	close(h.decided)
	return nil
}

func (h *Held) waits() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.fate == nil && !h.gone
}

// wait returns the operation's fate, and false if ctx ends before there is
// one.
func (h *Held) wait(ctx context.Context) (fate, bool) {
	select {
	case <-h.decided:
	case <-ctx.Done():
	}
	h.mu.Lock()
	f := h.fate
	h.gone = f == nil
	h.mu.Unlock()
	if f != nil {
		return *f, true
	}
	h.gate.mu.Lock() // not under h.mu: Gate.Held takes the two the other way round
	defer h.gate.mu.Unlock()
	h.gate.lost++
	return fate{}, false
}

// queue hands out what is put in it, in order.
type queue[T any] struct {
	mu    sync.Mutex
	items []T
	more  chan struct{} // closed when an item comes; nil while nobody waits
}

func (q *queue[T]) put(v T) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = append(q.items, v)
	if q.more != nil {
		close(q.more)
		q.more = nil
	}
}

// putBack puts v ahead of the rest.
func (q *queue[T]) putBack(v T) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.items = slices.Insert(q.items, 0, v)
}

func (q *queue[T]) take(ctx context.Context) (v T, err error) {
	for {
		q.mu.Lock()
		if len(q.items) > 0 {
			v, q.items = q.items[0], q.items[1:]
			q.mu.Unlock()
			return v, nil
		}
		if q.more == nil {
			q.more = make(chan struct{})
		}
		more := q.more
		q.mu.Unlock()
		select {
		case <-more:
		case <-ctx.Done():
			return v, ctx.Err()
		}
	}
}
