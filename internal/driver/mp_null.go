package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"syscall"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The null version, the only one of a key on a bucket without versioning, has one
// head, the key's own. So two completions of one upload meet there: the second
// replaces the first one's head, and queues the parts that both name under the
// first one's tag. A delete of the object, and a radosgw's abort, queue them
// likewise, while the upload may still stand and be completed again. Nothing tells
// a completion that its parts are queued. It answers 200 only once the head that
// stands has a reference of its own on each of them, as a named version has
// (ownParts), unless nobody else can have completed or aborted the upload. One that
// is to answer 200 so takes them before it writes its head (completionHold.own), for a
// part that is gone to leave the key's earlier object where it is.

// lostNull is lostUpload for the null version, where the upload's lock was not
// this completion's alone from the first, or the removal of the upload does not show
// that it was. made is the completion's write, which need not have landed, since a
// lost race is a success too.
//
// It answers 200 only if the upload is gone, or is its own to remove. One that stays
// may be completed again by a radosgw, whose head has the parts' first reference
// alone, and that may be spent. The first completion of an upload is the exception,
// if its lock never lapsed: nobody has spent any.
func (s *Store) lostNull(ctx context.Context, up *op.Upload, hold *completionHold, made *madeVersion, cause error) (again, released bool, err error) {
	failed := cause != nil && !errors.Is(cause, radosclient.ErrNotFound) && errno(cause) != syscall.EBUSY
	state, serr := uploadStateOf(ctx, hold, cause)
	released = state == uploadEnded
	alone := state == uploadOurs && made.first && !hold.lapsed
	_, sole, err := s.keepNull(ctx, up, made, released)
	left := errors.Is(err, errWriteLeft)
	if alone && (left || errors.Is(err, errWriteUnderway)) { // a PUT's
		left, err = false, nil
	}
	made.sole = sole
	switch {
	case left && (state == uploadOurs || released):
		return false, released, nil
	case err == nil && state == uploadOurs && !failed:
		return true, false, nil
	case err == nil && alone:
		return false, false, nil
	case released && sole:
		s.dropMade(ctx, up, made)
	}
	if err == nil && !released {
		err = cmpErr(serr, errNotEnded)
	}
	if err != nil {
		slog.WarnContext(ctx, "a multipart completion whose lock lapsed, or that was not its upload's first, is not confirmed",
			slog.String("upload", up.ID), slog.String("version", versionName(up.Bucket, up.Key)), slog.Any("error", err))
		return false, released, fmt.Errorf("%w: completing upload %s: %w", op.ErrCompletionInProgress, up.ID, err)
	}
	return false, released, nil
}

// keepNull gives the head of up's null version references of its own on its parts,
// if it names any of the upload's, whichever completion wrote it, and returns it, or
// nil where a client deleted or replaced it. An error is that it cannot be answered
// for: errPartGone, that a part of it is gone, or errWriteUnderway, that a write under
// way may replace it with a head that rests on the parts' first reference
// (earlierCompletion), among them. Only errWriteLeft comes with the head: it can be
// answered for, but the first reference has to stay, and with it the upload, by which
// it is freed if that write never lands. Where that reference is spent already the
// write is errWriteUnderway, however old.
//
// The head is moved last (takeOverHead), which fails if it changed: whoever
// deletes or replaces it from here on read its tag, and so frees its own references
// alone. A changed one is judged anew.
//
// Where a part of made's own head is gone, that head is removed again, as made wrote
// it, and so is its record, unless the upload is gone (released). sole is otherNaming's,
// also beside errPartGone.
func (s *Store) keepNull(ctx context.Context, up *op.Upload, made *madeVersion, released bool) (head *op.ObjectState, sole bool, err error) {
	at := *up
	at.Key = olhHeadKey(up.Key)
	made.replaced = nil
	for range olhAttempts {
		cur, rerr := s.readOLHHead(ctx, at.Bucket, at.Key)
		if rerr != nil {
			return nil, false, rerr
		}
		names, tag, gone := cur.Exists && namesUploadObjects(cur.Manifest, made.prefixes), made.tag, false
		if names {
			tag = rgwBlStr([]byte(gcTag(cur)))
			if gone, err = s.ownParts(ctx, &at, cur.Manifest, tag); err != nil {
				return nil, false, err
			}
			if tag != made.tag {
				made.replaced = cur.Manifest
			}
		}
		other, oerr := s.earlierCompletion(ctx, &at, made.prefixes, tag)
		sole = other == nil && oerr == nil && !indexless(at.Bucket)
		if gone {
			if tag == made.tag && cur.Epoch == made.epoch && s.undoNull(ctx, up, made, cur) && !released {
				s.clearRecord(ctx, made.ref, made.tag)
			}
			return nil, sole, errPartGone
		}
		if errors.Is(oerr, errWriteLeft) && names {
			if first, ok, ferr := s.firstRefs(ctx, cur); ferr != nil || ok && !first.held.Refs[""] {
				return nil, false, cmpErr(ferr, errWriteUnderway)
			}
		} else if oerr != nil {
			return nil, false, oerr
		}
		if !names {
			return nil, sole, nil
		}
		if err = s.takeOverHead(ctx, cur, cur.Attrs[meta.AttrIDTag]); err != nil {
			made.replaced = nil
			continue
		}
		if tag == made.tag {
			made.epoch = cur.Epoch
		}
		return cur, sole, oerr
	}
	return nil, false, err
}

// keepFoundNull is keepNull for cur, the null version that a completion of up finds
// an earlier one wrote. One changed meanwhile is an error, for the client's retry.
// stays is that the upload is not to be ended, for errWriteLeft.
func (s *Store) keepFoundNull(ctx context.Context, up *op.Upload, cur *op.ObjectState, prefixes map[string]bool) (sole, stays bool, err error) {
	made := &madeVersion{tag: rgwBlStr([]byte(gcTag(cur))), prefixes: prefixes, manifest: cur.Manifest}
	sole, stays, err = s.keepSameNull(ctx, up, cur, made, false)
	if err != nil {
		return false, false, fmt.Errorf("%w: finishing %s, which an earlier completion of upload %s wrote: %w", op.ErrCompletionInProgress, versionName(up.Bucket, cur.Key), up.ID, err)
	}
	return sole, stays, nil
}

// keepSameNull is keepNull for cur, which made is, and errNullChanged where other
// data took its place. A client's tags or ACL do not.
func (s *Store) keepSameNull(ctx context.Context, up *op.Upload, cur *op.ObjectState, made *madeVersion, released bool) (sole, left bool, err error) {
	head, sole, err := s.keepNull(ctx, up, made, released)
	if left = errors.Is(err, errWriteLeft); left {
		err = nil
	}
	switch {
	case err != nil:
		return sole, left, err
	case head == nil || rgwBlStr([]byte(gcTag(head))) != made.tag:
		return sole, left, errNullChanged
	}
	cur.Epoch = head.Epoch
	return sole, left, nil
}

// vouchNull is vouch for the null version. looks is whether it may lack references
// of its own, or the parts still have the one they had before. That one goes only
// once the head was moved, and even if the object is gone by then: another
// completion's, landed meanwhile, needs it, and nobody comes after this one.
func (s *Store) vouchNull(ctx context.Context, up *op.Upload, cur *op.ObjectState, looks bool) error {
	if !looks {
		if err := s.takeOverHead(ctx, cur, cur.Attrs[meta.AttrIDTag]); err == nil {
			return nil
		}
	}
	made := &madeVersion{tag: rgwBlStr([]byte(gcTag(cur))), prefixes: manifestPrefixes(cur.Manifest), manifest: cur.Manifest}
	sole, _, err := s.keepSameNull(ctx, up, cur, made, true)
	if sole {
		s.dropMade(ctx, up, made)
	}
	return err
}

// errNotEnded is that an upload stands, or may, once its completion wrote its object.
var errNotEnded = errors.New("another request holds the upload, or its removal failed")

// errNullChanged is that the null version a completion was to finish is no longer
// the one it found.
var errNullChanged = errors.New("the object changed meanwhile")

// undoNull removes cur, the head that made's completion wrote and nobody changed
// since, a part of which is gone, and reports whether it did. No client was told of
// it, and what it replaced is gone.
func (s *Store) undoNull(ctx context.Context, up *op.Upload, made *madeVersion, cur *op.ObjectState) bool {
	ref, err := s.headRef(ctx, up.Bucket, cur.Key)
	if err != nil {
		return false
	}
	x := s.newIndexOp(up.Bucket, cur.Key, "")
	if err = x.prepare(ctx, rgw.OpDel); err != nil {
		slog.WarnContext(ctx, "an object stays without its data", slog.String("upload", up.ID), slog.Any("error", err))
		return false
	}
	hw := &headWrite{rec: up.Bucket, key: cur.Key, tag: made.tag, mtime: cur.Mtime}
	if !s.undoHead(ctx, hw, x, cur, ref, cur.Epoch) {
		x.cancel()
		return false
	}
	s.completeAtomicModification(ctx, up.Bucket, cur.Key, cur)
	if err = s.AdjustStats(ctx, up.Bucket, up.Bucket.Info.Owner, -1, 0, 0); err != nil {
		slog.WarnContext(ctx, "quota cache adjustment failed", slog.String("bucket", up.Bucket.Info.Bucket.Name), slog.Any("error", err))
	}
	return true
}

// dropMade is dropFirstRef for the parts of made, or for those of the head that stands
// in its place. What made's alone names was sent again since, and is freed as every
// part's earlier upload is.
func (s *Store) dropMade(ctx context.Context, up *op.Upload, made *madeVersion) {
	m := made.manifest
	if made.replaced != nil {
		m = made.replaced
	}
	s.dropFirstRef(ctx, up, m)
}
