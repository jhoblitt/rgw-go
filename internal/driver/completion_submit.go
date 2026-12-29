package driver

import (
	"context"
	"errors"
	"fmt"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The class applies a completion that is newer than the version its entry has,
// and leaves the version of one that it skips there. So three completions of an
// entry that land newest, oldest, middle leave the middle one's change
// (docs/ceph-upstream-bugs.md, "cls_rgw complete_op writes a stale epoch back
// when it cancels"). So one gateway's are judged against the newest it knows of at
// the instant they are handed to librados, one at a time, and librados and the OSD
// keep that order (submission).

// errOvertaken refuses to hand a completion to librados as it is.
var errOvertaken = fmt.Errorf("%w: a newer completion of the index entry was sent", radosclient.ErrCanceled)

// submission hands comp over in its entry's order: judged and submitted with no
// other completion of the entry between the two. It waits for others'
// submissions, which librados's throttle can hold up, and for no answer.
func (m *completionManager) submission(ctx context.Context, comp *completion) func(send func()) error {
	return func(send func()) error {
		e := comp.order
		select {
		case e.handing <- struct{}{}:
		case <-ctx.Done():
			return fmt.Errorf("waiting to hand over an index completion: %w", context.Cause(ctx))
		}
		defer func() { <-e.handing }()
		m.leave(comp)
		if comp.c.Op == rgw.OpCancel {
			return errOvertaken
		}
		send()
		return nil
	}
}

// sendAsIs sends comp to sh in w, a completion that compares nothing, and reports
// false when it is to be decided on its entry instead, with nothing sent.
func (m *completionManager) sendAsIs(ctx context.Context, comp *completion, sh indexShard, w *radosclient.WriteOp) (sent bool, err error) {
	if comp.order != nil {
		w.OnSubmit(m.submission(ctx, comp))
	}
	_, err = sh.pool.Write(ctx, sh.oid, w, radosclient.OpFlagNone)
	return !errors.Is(err, errOvertaken), err
}

// awaited adds c, x's completion that its request sends and waits for, to its
// entry's order until answeredAwaited.
func (m *completionManager) awaited(x *indexOp, c rgw.CompleteOp) *completion {
	comp := &completion{x: *x, c: c, k: x.waitKey()}
	if !x.unraced && !m.s.w.logData {
		m.mu.Lock()
		defer m.mu.Unlock()
		comp.order = m.join(comp)
	}
	return comp
}

// answeredAwaited ends comp's part in its entry's order. It is nil when it was
// never about to be sent.
func (m *completionManager) answeredAwaited(comp *completion) {
	if comp == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.finish(comp)
}
