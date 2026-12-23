package checkcluster

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	// watchEvery is the pause between two looks at the cluster under the
	// specs, and watchMisses how many in a row it may leave unanswered.
	watchEvery  = 5 * time.Second
	watchMisses = 3
	// stopUsed is the share of its raw space at which a run is stopped: under
	// the 95 % at which its writes would wait for ever.
	stopUsed = 0.85
)

// watched runs f, and stops it when look finds that the cluster can serve it
// no longer, which its error then says. A spec would not: a write to a full
// cluster, or to one whose OSD is gone, waits for as long as its caller does.
func watched(ctx context.Context, every time.Duration, look, f func(context.Context) error) error {
	run, stop := context.WithCancelCause(ctx)
	watch, done := context.WithCancel(ctx)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		for missed := 0; ; {
			select {
			case <-watch.Done():
				return
			case <-time.After(every):
			}
			err := look(watch)
			switch {
			case watch.Err() != nil:
				return
			case err == nil:
				missed = 0
				continue
			}
			missed++
			if missed == watchMisses || errors.Is(err, errFull) {
				stop(fmt.Errorf("%w: %w", errStopped, err))
				return
			}
		}
	}()
	err := f(run)
	done()
	<-ended
	if cause := context.Cause(run); errors.Is(cause, errStopped) {
		return cause
	}
	stop(nil)
	return err
}

// errStopped is a run the watch ended.
var errStopped = errors.New("the cluster broke while the specs ran, and the run was stopped")

// look is one look at the cluster under the specs.
func (c *cluster) look(ctx context.Context) error {
	var f facts
	var err error
	if f.Used, err = c.used(ctx); err != nil {
		return err
	}
	disk, err := c.key(ctx, diskKey)
	if err != nil {
		return err
	}
	f.Room = room(disk)
	if err := space(f, stopUsed); err != nil {
		return err
	}
	return c.probe(ctx)
}
