package driver

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The class applies a completion that is newer than the version its entry has,
// and leaves the version of one that it skips there. So three completions of an
// entry that land newest, oldest, middle leave the middle one's change
// (docs/ceph-upstream-bugs.md, "cls_rgw complete_op writes a stale epoch back
// when it cancels"). Those of one gateway are judged against the newest it knows
// of at the instant they are handed to librados, one at a time, and librados and
// the OSD keep that order (submission). No gateway knows another's. But a head
// write that changes data has seen the one before it, so as long as each
// completion leaves right behind its head write, three of them do not meet. The
// two kinds that can are decided on what is stored (onStored). One that is held up
// for less than lateAfter, or once librados has it, can still meet others.

// errOvertaken refuses to hand a completion to librados as it is.
var errOvertaken = fmt.Errorf("%w: a newer completion of the index entry may be there", radosclient.ErrCanceled)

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
		if comp.c.Op == rgw.OpCancel || comp.x.onStored() {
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

// lateAfter is how long after its head write was sent a completion may leave before
// it is late. It is far over what one takes, so that no request pays for a check by
// chance, but for one whose head write took that long, or whose old tail to queue.
const lateAfter = time.Second

// onStored reports whether x's completion can land among those of writes that x's
// head write knew nothing of, and is therefore decided on what is stored:
//
//   - One of a delete that found nothing to remove. Any number of them can answer
//     beside one another and the write that comes next. A delete gets there only
//     when another took the object after it read it.
//   - One that is late: other gateways can have carried out whole writes since
//     x's head write landed. When it did nobody here knows, but that it was after
//     it was sent: its answer can be as late as the completion.
//
// A part's or an upload's entry has no such writes, and an op without a head write
// of its own has nothing to be late behind.
func (x *indexOp) onStored() bool {
	if x.headSent.IsZero() || x.obj.Key.NS != "" {
		return false
	}
	return x.foundNothing || time.Since(x.headSent) > x.s.w.completions.lateAfter
}

// overtaken reports whether head, the key's as read after its entry en, is of a
// write after x's. A reader's fence and the first OLH modification of a plain
// object give a head another write tag and complete nothing, so a tag that en does
// not have tells nothing by itself. The tail tag then tells whose the data is, but
// for a write in place, which keeps the one that it found.
func (x *indexOp) overtaken(head *op.ObjectState, en rgw.DirEntry) bool {
	tagged := func(attr, tag string) bool { return rawTag(head, attr) == tag+"\x00" }
	switch {
	case tagged(meta.AttrIDTag, x.tag):
		return false
	case en.Exists && tagged(meta.AttrIDTag, en.Tag):
		return true
	}
	return !x.inPlace && !tagged(meta.AttrTailTag, x.tag)
}
