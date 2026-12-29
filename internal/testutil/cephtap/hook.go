package cephtap

import (
	"context"
	"slices"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported
)

// hook is a function of the spec's that runs at every operation match takes.
type hook struct {
	match                 []Match
	before, handed, after Hook
	running               int // under the lock of the Tap it hangs on
}

// Before runs fn before every operation that all of match take, on the
// goroutine that asked for it, until stop or the spec's end, which waits for
// one under way. Unlike a pick's Before it takes the operation from no pick,
// and nothing fails when it never runs. It comes ahead of the logs and the
// picks, so a pick that fn makes can take the operation. An assertion that
// fails in fn fails the spec.
func (t *Tap) Before(fn Hook, match ...Match) (stop func()) {
	return t.hang(&hook{match: match, before: fn})
}

// After runs fn once such an operation has landed, that is once Ceph has
// answered it, with that answer in the Op, and before the gateway hears of it.
// It is Before's counterpart in every other respect. The gateway's context
// cannot end the wait for the answer.
func (t *Tap) After(fn Hook, match ...Match) (stop func()) {
	return t.hang(&hook{match: match, after: fn})
}

// AsHanded runs fn as such a write is handed to the client, by the function that
// the gateway gave it for that if there is one (radosclient.WriteOp.OnSubmit), and
// so once that has decided to. It is Before's counterpart in every other respect.
func (t *Tap) AsHanded(fn Hook, match ...Match) (stop func()) {
	return t.hang(&hook{match: match, handed: fn})
}

func (t *Tap) hang(h *hook) (stop func()) {
	stop = func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		t.hooks = slices.DeleteFunc(slices.Clone(t.hooks), func(o *hook) bool { return o == h })
	}
	t.cleanup(func() {
		GinkgoHelper()
		stop()
		Expect(within(t.limit, func() bool {
			t.mu.Lock()
			defer t.mu.Unlock()
			return h.running == 0
		})).To(BeTrue(), "a standing function of the spec's was still running %s after the spec", t.limit)
	})
	t.mu.Lock()
	defer t.mu.Unlock()
	t.hooks = append(t.hooks, h)
	return stop
}

func beforeOf(h *hook) Hook { return h.before }
func handedOf(h *hook) Hook { return h.handed }
func afterOf(h *hook) Hook  { return h.after }

// hung is a hook and the Tap it hangs on.
type hung struct {
	*hook
	on *Tap
}

// hooksAt returns the hooks of the Tap, and of the one it has joined, that
// take the operation with the function of gives.
func (t *Tap) hooksAt(k *kept, of func(h *hook) Hook) []hung {
	var at []hung
	for _, on := range t.heard() {
		on.mu.Lock()
		hooks := on.hooks
		on.mu.Unlock()
		for _, h := range hooks {
			if of(h) != nil && t.matches(h.match, k.get()) {
				at = append(at, hung{h, on})
			}
		}
	}
	return at
}

// runHooks runs the hooks' functions at the operation, which the gateway asked
// for with ctx.
func (t *Tap) runHooks(ctx context.Context, k *kept, of func(h *hook) Hook) {
	for _, h := range t.hooksAt(k, of) {
		if h.enter() {
			t.call(func() {
				defer h.leave()
				of(h.hook)(ctx, k.get())
			})
		}
	}
}

// enter reports whether the hook still hangs, and counts a run of it.
func (h hung) enter() bool {
	h.on.mu.Lock()
	defer h.on.mu.Unlock()
	if !slices.Contains(h.on.hooks, h.hook) {
		return false
	}
	h.running++
	return true
}

func (h hung) leave() {
	h.on.mu.Lock()
	defer h.on.mu.Unlock()
	h.running--
}
