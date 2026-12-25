package driver_test

import (
	"sync"
	"time"

	"github.com/jhoblitt/rgw-go/internal/driver"
)

// fakeClock is a clock a spec moves by hand. The tickers it makes fire as
// Advance passes their periods, dropping a tick their channel has no room
// for, as a time.Ticker does. Unlike time.NewTicker, NewTicker takes a
// period that is not positive, so that a spec sees it; that ticker never
// fires.
type fakeClock struct {
	mu      sync.Mutex
	now     time.Time
	tickers []*fakeTicker
}

type fakeTicker struct {
	clock   *fakeClock
	c       chan time.Time
	period  time.Duration
	next    time.Time
	stopped bool
}

func newFakeClock(now time.Time) *fakeClock { return &fakeClock{now: now} }

// Now returns the clock's time.
func (k *fakeClock) Now() time.Time {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.now
}

// NewTicker returns a ticker firing every d from now on.
func (k *fakeClock) NewTicker(d time.Duration) driver.Ticker {
	k.mu.Lock()
	defer k.mu.Unlock()
	t := &fakeTicker{clock: k, c: make(chan time.Time, 1), period: d, next: k.now.Add(d)}
	k.tickers = append(k.tickers, t)
	return t
}

// Periods returns the periods of the tickers made and not stopped, oldest
// first.
func (k *fakeClock) Periods() []time.Duration {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []time.Duration
	for _, t := range k.tickers {
		if !t.stopped {
			out = append(out, t.period)
		}
	}
	return out
}

// Advance moves the clock on by d, firing every ticker whose next tick d
// passes.
func (k *fakeClock) Advance(d time.Duration) {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.now = k.now.Add(d)
	for _, t := range k.tickers {
		for !t.stopped && t.period > 0 && !t.next.After(k.now) {
			select {
			case t.c <- t.next:
			default:
			}
			t.next = t.next.Add(t.period)
		}
	}
}

func (t *fakeTicker) C() <-chan time.Time { return t.c }

func (t *fakeTicker) Stop() {
	t.clock.mu.Lock()
	defer t.clock.mu.Unlock()
	t.stopped = true
}
