package cephtap

import "time"

// Clone is clone for the external specs.
func (o Op) Clone() Op { return o.clone() }

// SpecEnd makes t's checks run when the spec calls the returned function,
// not when it ends.
func (t *Tap) SpecEnd() (end func()) {
	var fns []func()
	t.cleanup = func(fn func()) { fns = append(fns, fn) }
	return func() {
		for _, fn := range fns {
			fn()
		}
	}
}

// Rescue makes fn take what a function of the spec's panics with, where t
// would fail the spec with it.
func (t *Tap) Rescue(fn func(panicked any)) {
	t.rescue = func() {
		if p := recover(); p != nil {
			fn(p)
		}
	}
}

// NewRefusal is refusal for the external specs.
var NewRefusal = refusal

// EndLimit sets how long the spec's end waits for what is under way.
func (t *Tap) EndLimit(limit time.Duration) { t.limit = limit }
