package driver

import (
	"cmp"
	"context"
	"errors"
	"time"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// settleBound bounds what a change still does for a caller that has left: the
// wait for the answers of the writes it sent, and the undoing of what they did.
const settleBound = abandonTimeout

// settleFor is settleBound, or what a spec put in its place.
func (s *Store) settleFor() time.Duration { return cmp.Or(s.settleTimeout, settleBound) }

// settling is ctx without its end, bounded by settleBound.
func (s *Store) settling(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), s.settleFor())
}

// outlast is ctx ending later, by after. A write sent under ctx is so waited for
// that long once ctx has ended.
func outlast(ctx context.Context, after time.Duration) (context.Context, context.CancelFunc) {
	out, cancel := context.WithCancel(context.WithoutCancel(ctx))
	stop := context.AfterFunc(ctx, func() {
		t := time.NewTimer(after)
		defer t.Stop()
		select {
		case <-t.C:
			cancel()
		case <-out.Done():
		}
	})
	return out, func() {
		stop()
		cancel()
	}
}

// mayHaveLanded reports whether err leaves open that its write was carried out:
// the client gave up on the answer, which stops only the client
// (internal/radosclient/doc.go). Every other error of a write is an answer, or
// of a write that was not sent.
func mayHaveLanded(err error) bool {
	return contextEnded(err) || errors.Is(err, radosclient.ErrTimedOut)
}
