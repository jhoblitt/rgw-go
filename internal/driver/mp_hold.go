package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// completionHold is a completion's hold of the RGWCompleteMultipart lock on
// its upload's meta object, which its head write must not outlive: whoever
// takes the lapsed lock and finds no head may free the parts the head is to
// name (docs/differences.md, "CompleteMultipartUpload checks its lock again
// once its head is written"). radosgw never looks again
// (docs/ceph-upstream-bugs.md, "radosgw's CompleteMultipartUpload does not
// keep its lock past rgw_mp_lock_max_time").
type completionHold struct {
	s           *Store
	ref         mpRef
	cookie, tag string
	// renewed is the gateway's time just before the hold was last taken or
	// renewed.
	renewed time.Time
	// lapsed says that check found the lock lapsed, though the completion holds
	// it again: another may have completed the upload in between, and left it.
	lapsed bool
	// first is lockMeta's. own gives the head that the completion is to write references
	// of its own on its parts, nil where that head can replace nothing, a named version's.
	// owned says that own was called, and may have given some though it failed.
	first bool
	own   func(ctx context.Context) error
	owned bool
}

// needsOwn reports whether the parts may be queued for the GC, by whoever locked the upload
// before, and the head to be written has no references of its own yet. A completion that
// finds a part gone only later has already replaced the key's object, which nothing brings
// back.
func (h *completionHold) needsOwn() bool {
	return h != nil && h.own != nil && !h.owned && (!h.first || h.lapsed)
}

// takeOwn calls own, once.
func (h *completionHold) takeOwn(ctx context.Context) error {
	h.owned = true
	return h.own(ctx)
}

// left is how much of the lock's term the hold has at least, by both of the
// gateway's clocks: the wall clock runs on while a host is suspended, and the
// monotonic one is never set back. A term of zero never lapses.
func (h *completionHold) left() time.Duration {
	term := h.s.mp.lockMaxTime
	if term <= 0 {
		return math.MaxInt64
	}
	now := h.s.now()
	return term - max(now.Sub(h.renewed), now.Round(0).Sub(h.renewed.Round(0)))
}

// mayFree reports whether the completion may still give an object of its upload
// to the GC ahead of the upload's removal, for which half of abortMargin is
// kept. Whoever takes a lapsed lock may complete the upload again, whose parts
// are then no longer this completion's to free.
func (h *completionHold) mayFree() bool { return h.left() > h.s.abortMargin()/2 }

// searchUntil is when the completion stops looking for its parts' earlier
// uploads: after earlierBudget, or once only abortMargin of the lock's term is
// left, by when what it found has to go to the GC.
func (h *completionHold) searchUntil() time.Time {
	return h.s.now().Add(min(h.s.earlierBudget(), h.left()-h.s.abortMargin()))
}

// holdTries is how often check asks for a hold, first after holdWait and then
// after twice the wait before, a hundred times holdWait at most: over about
// three seconds. No ask starts once holdTime has passed since the first answer,
// which ends asks that are slow themselves, as when each ends in the client's
// op timeout. One that failed is still repeated at least once.
const (
	holdTries = 10
	holdWait  = 10 * time.Millisecond
	holdTime  = 10 * time.Second
)

var (
	// errUploadGone ends a completion whose upload another request ended: its
	// meta object is gone. A client's retry meets the same 500.
	errUploadGone = fmt.Errorf("%w: another request ended the upload", op.ErrCompletionInProgress)
	// errUploadHeld ends a completion whose upload another request holds, or
	// has recorded a completion of its own on, or has completed with other parts
	// (completedOtherwise). A client's retry finishes the completion, or in the
	// last case meets the same 500, as from a radosgw.
	errUploadHeld = fmt.Errorf("%w: another request holds the upload", op.ErrCompletionInProgress)
)

// check asks the OSD whether the hold stands, and takes the lock again when it
// lapsed and nobody has it. Who holds it meanwhile may be a retry that frees
// nothing, so check asks again, holdTries times and for holdTime, until the
// holder ends: a lock given back over this completion's record is taken, and a
// meta object that is gone is errUploadGone. An ask that failed is repeated
// likewise. When the tries run out, a lock another request still holds is
// errUploadHeld, and any other error says nothing of the hold.
//
// The holder may as well be an abort that read no head before this one landed,
// and that removes the meta object only after the last ask. So the first ask
// that finds the lock held raises the meta object's version (moveMeta), however
// late it is answered: the abort's removal is refused, and its next round reads
// the head. When every ask fails nothing is raised, as a raise would go to the
// object that does not answer.
//
// An rgw-go request ends an upload before it frees a part the head could name,
// so the record on a free lock says the upload is whole. A radosgw's abort
// queues the parts first: one whose removal of the meta object then failed
// leaves a record and a free lock over queued parts, as it leaves an upload any
// completion can still be answered 200 for (docs/ceph-upstream-bugs.md,
// "radosgw's AbortMultipartUpload queues the parts for the GC before it removes
// the upload").
func (h *completionHold) check(ctx context.Context) error {
	wait := h.s.w.holdWait
	var (
		err   error
		moved bool
		first time.Time
	)
	for i := range holdTries {
		if i > 0 {
			select {
			case <-ctx.Done():
				return err
			case <-time.After(min(wait<<(i-1), 100*wait)):
			}
			if h.s.now().Sub(first) >= holdTime {
				return err
			}
		}
		if err = h.ask(ctx); err == nil || errors.Is(err, errUploadGone) {
			return err
		}
		if i == 0 {
			first = h.s.now()
		}
		if !moved && errors.Is(err, errUploadHeld) {
			moved = h.moveMeta(ctx) == nil
		}
	}
	return err
}

// moveMeta raises the cls version of the meta object while it carries this
// completion's record. An rgw-go removes the meta object at the version it read
// before it looked for a head (deleteMeta), so a removal judged before this
// completion's head landed is refused, and judged again.
func (h *completionHold) moveMeta(ctx context.Context) error {
	w := radosclient.NewWriteOp()
	w.CmpXattr(attrMPCompletionTag, radosclient.CmpEQ, []byte(h.tag+"\x00"))
	version.Inc(w, h.s.release)
	_, err := h.ref.pool.Write(ctx, h.ref.oid, w, radosclient.OpFlagNone)
	return err
}

// ask is one try of check.
func (h *completionHold) ask(ctx context.Context) error {
	r := radosclient.NewReadOp()
	lock.AssertLocked(r, completeLockName, lock.TypeExclusive, h.cookie, "", h.s.release)
	_, err := h.ref.pool.Read(ctx, h.ref.oid, r, radosclient.OpFlagNone)
	if errno(err) == syscall.EBUSY {
		h.lapsed, h.renewed = true, h.s.now()
		w := radosclient.NewWriteOp()
		w.AssertExists()
		w.CmpXattr(attrMPCompletionTag, radosclient.CmpEQ, []byte(h.tag+"\x00"))
		lock.Lock(w, lock.LockOp{Name: completeLockName, Type: lock.TypeExclusive, Cookie: h.cookie, Duration: h.s.mp.lockMaxTime}, h.s.release)
		_, err = h.ref.pool.Write(ctx, h.ref.oid, w, radosclient.OpFlagNone)
	}
	switch {
	case err == nil:
		return nil
	case errors.Is(err, radosclient.ErrNotFound):
		return fmt.Errorf("%w: %v", errUploadGone, err) //nolint:errorlint // the cause must not answer for the completion
	case errno(err) == syscall.EBUSY, errors.Is(err, radosclient.ErrCanceled):
		return fmt.Errorf("%w: %v", errUploadHeld, err) //nolint:errorlint // as above
	}
	return fmt.Errorf("%w: asking whether the lock on %s is still held: %v", op.ErrInternalError, h.ref.oid, err) //nolint:errorlint // as above, a timeout above all
}

// checkBefore is check just before the head write, once half the lock's term
// has passed, so that a completion that stalled replaces no object. An
// ordinary completion takes no such time and sends nothing here. It narrows
// what check after the write cannot undo, and what it misses, by a clock that
// steps or a stall of the head write itself, check still finds.
func (h *completionHold) checkBefore(ctx context.Context) error {
	term := h.s.mp.lockMaxTime
	// Round strips the monotonic clock, which stands still while a host is
	// suspended.
	elapsed := h.s.now().Round(0).Sub(h.renewed.Round(0))
	if term <= 0 || elapsed >= 0 && elapsed < term/2 {
		return nil
	}
	return h.check(ctx)
}

// loseHold ends hw, a completion's write whose head landed over st at epoch in
// ref, once hw.hold's check failed with cause.
//
// Only on errUploadGone does it remove the head again: whoever ended the
// upload found no head, or kept the head and moved its object version
// (takeOverHead), which the removal asserts, as the write tag does not show it.
// It queues no part, as they are the other request's to free or keep. A
// removal that is refused, or whose outcome is unknown, leaves the head and
// its index op, and so does every other cause, over which the record lets a
// retry finish the completion. But a radosgw that holds the upload reads no record
// and stores a version of its own, beside which nothing would list or remove this
// one: so a named version's head goes then too, and the record with it (removed),
// for a retry to complete the upload should the radosgw fail.
//
// A peer that ends the upload over this head
// without moving its version is taken for an abort (docs/differences.md,
// "CompleteMultipartUpload checks its lock again once its head is written").
//
// The object st held is replaced whatever becomes of the head: its tails go to
// the GC, and once the head is removed so does its index entry. The result says
// written in every case, as a record that still stands names the head.
func (s *Store) loseHold(ctx context.Context, hw *headWrite, x *indexOp, st *op.ObjectState, in *nullInit, ref objRef, epoch uint64, cause error) (headResult, error) {
	ctx = context.WithoutCancel(ctx)
	res := headResult{written: true}
	gone, radosgws := errors.Is(cause, errUploadGone), false
	if errors.Is(cause, errUploadHeld) && hw.key.Instance != "" {
		who, err := holderOf(ctx, hw.hold.ref)
		gone, radosgws = errors.Is(err, radosclient.ErrNotFound), who == heldByRadosgw
	}
	if gone || radosgws {
		res.removed = s.undoHead(ctx, hw, x, st, ref, epoch)
	}
	if in != nil {
		s.olhCancelModification(ctx, s.newOLHIndex(hw.rec, hw.key), in.left, in.opTag)
	}
	if st.Manifest != nil {
		s.completeAtomicModification(ctx, hw.rec, hw.key, st)
	}
	return res, fmt.Errorf("completing %s: %w", versionName(hw.rec, hw.key), cause)
}

// undoHead removes the head loseHold describes, keeping a key's OLH, and ends
// its index op. It reports whether it did.
func (s *Store) undoHead(ctx context.Context, hw *headWrite, x *indexOp, st *op.ObjectState, ref objRef, epoch uint64) bool {
	w := radosclient.NewWriteOp()
	w.AssertVersion(epoch)
	w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, []byte(hw.tag+"\x00"))
	rgw.ObjRemove(w, headKeptAttrs(hw.key), s.release)
	attrs := []any{slog.String("bucket", hw.rec.Info.Bucket.Name), slog.String("key", hw.key.Name), slog.String("instance", hw.key.Instance)}
	removed, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagFullTry)
	if err != nil {
		slog.WarnContext(ctx, "a multipart completion whose upload another request ended leaves its head, which was taken over or changed", append(attrs, slog.Any("error", err))...)
		return false
	}
	slog.WarnContext(ctx, "another request ended or holds the upload of a multipart completion; its head is removed again", attrs...)
	switch {
	case !holdsData(st):
		x.cancel()
	case !isOLHHead(st):
		// A cancel would leave the replaced object listed.
		if err = x.completeDelSync(ctx, rgw.EntryVer{Pool: ref.pool.ID(), Epoch: removed}, hw.mtime); err != nil {
			slog.WarnContext(ctx, "bucket index completion failed; listing reconciles the entry", append(attrs, slog.Any("error", err))...)
		}
	default:
		x.cancel()
		if err = s.unlinkReplacedNull(ctx, hw.rec, olhHeadKey(hw.key)); err != nil {
			slog.WarnContext(ctx, "the null version a multipart completion replaced stays listed without its data", append(attrs, slog.Any("error", err))...)
		}
	}
	return true
}

// unlinkReplacedNull unlinks the null version of key whose head undoHead
// removed, so that no listing names it without its data. A null version
// written since stays: its head carries a write tag, which every try compares
// as absent, and its link changes the OLH entry each try read before that,
// which the unlink compares in its own op. A changed entry is another try. A
// null delete marker linked since stays too: its link took the null version's
// entry, so there is nothing left to unlink, and the class would unlink the
// marker instead.
func (s *Store) unlinkReplacedNull(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	idx := s.newOLHIndex(rec, key)
	for range olhAttempts {
		head, err := s.readOLHHead(ctx, rec, key)
		if err != nil {
			return err
		}
		_, bi, err := idx.getOLHBI(ctx, head)
		if err != nil {
			return err
		}
		if err = s.unlinkObjInstance(ctx, rec, key, olhUnlink{ExpectTag: []byte{}, NoMarker: true, OLH: &bi}); !errors.Is(err, errOLHEntryMoved) {
			return err
		}
		switch err = s.nullMarkerLinked(ctx, rec, key); {
		case errors.Is(err, errMarkerLinked):
			return nil
		case err != nil:
			return err
		}
	}
	return errOLHEntryMoved
}

// takeOverHead moves the object version of cur, a head that a completion's
// record names and whose write tag is still tag, so that the completion that
// wrote it, should it have stalled past its lock, does not remove it
// (loseHold). It rewrites the tag as it is, and keeps the mtime, and cur's Epoch
// follows. A head changed or removed since cur was read fails it.
func (s *Store) takeOverHead(ctx context.Context, cur *op.ObjectState, tag []byte) error {
	ref, err := s.headRef(ctx, cur.Bucket, cur.Key)
	if err != nil {
		return err
	}
	w := radosclient.NewWriteOp()
	w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, tag)
	w.SetXattr(meta.AttrIDTag, tag)
	w.SetMtime(cur.Mtime)
	epoch, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone)
	if err != nil {
		return fmt.Errorf("%w: %s changed while its completion was taken over: %v", op.ErrInternalError, versionName(cur.Bucket, cur.Key), err) //nolint:errorlint // a timeout would answer for the head
	}
	cur.Epoch = epoch
	return nil
}
