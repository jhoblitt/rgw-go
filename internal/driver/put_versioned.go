package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A versioned write is _do_write_meta's head write followed by set_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3312-L3375 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3433-L3496 at v20.2.4):
// the version's head at its instance's oid, or for the null version the
// key's own head, its index entry, then its link under the key's OLH. rgw-go
// awaits the entry's completion before the link, and a conditional write
// holds its condition through the link (docs/differences.md, "A versioned
// write awaits its index completion" and "A conditional write to a versioned
// bucket commits only if its condition held when it linked").

// isOLHHead reports whether st is an OLH head, one carrying olh.ver, as
// get_obj_state_impl sets is_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6226-L6230 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6840-L6844 at v20.2.4),
// and the head of a key without an instance: a version's own head carrying
// olh.ver holds attrs radosgw's copy of a null version left on it, of no OLH.
func isOLHHead(st *op.ObjectState) bool {
	_, ok := st.Attrs[meta.AttrOLHVer]
	return ok && st.Exists && (st.Key.Instance == "" || st.Key.Instance == meta.NullInstance)
}

// versionedOp reports whether hw, over st, its head as the pass read it or
// as missing on the assume-no-entry pass, is _do_write_meta's versioned_op:
// the bucket's versioning enabled, the head an OLH head, or a versioned
// target, a key with an instance or a nonzero epoch. A write without an
// epoch is never one: it keeps the unversioned head write.
func versionedOp(hw *headWrite, st *op.ObjectState) bool {
	if hw.olhEpoch == nil {
		return false
	}
	return hw.rec.Info.VersioningEnabled() || isOLHHead(st) || *hw.olhEpoch > 0 || hw.key.Instance != ""
}

// readWriteHead is the read of the head a write's guarded pass writes over:
// readHead, which refuses an OLH head, but for a write with an epoch, whose
// head may be one, the null version's.
func (s *Store) readWriteHead(ctx context.Context, hw *headWrite) (*op.ObjectState, error) {
	if hw.olhEpoch == nil {
		return s.readHead(ctx, hw.rec, hw.key)
	}
	return s.readOLHHead(ctx, hw.rec, hw.key)
}

// condState is the state a write's conditions are checked on before its
// head write, st being the head as read. For a versioned op on a key with
// an instance it is the version current on the key's OLH, followed as
// StatObject follows it, a current delete marker a state that does not
// exist: radosgw's get_current_version_state
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3187-L3197 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3284-L3294 at v20.2.4),
// but on the version current after any replay the follow runs, and on the
// index entry of one whose instance names no version (aliasedEntry).
// Otherwise it is st: a write over an OLH head without an instance is
// writeNullVersion's.
func (s *Store) condState(ctx context.Context, hw *headWrite, st *op.ObjectState) (*op.ObjectState, error) {
	if hw.ifMatch == "" && hw.ifNoneMatch == "" || !versionedOp(hw, st) || hw.key.Instance == "" {
		return st, nil
	}
	return s.currentVia(ctx, hw.rec, hw.key, s.aliasedEntry)
}

// errOLHGuardRefused ends a pass of writeNullVersion whose head write the
// guards of the init it carries refused.
var errOLHGuardRefused = errors.New("driver: the key's OLH changed after the write's condition was checked")

// nullDataWrite reports whether hw over st, its head as read, is a write of
// the null version's data over the key's OLH head, a versioned op whose
// head write carries the init of its modification (nullInit).
func nullDataWrite(hw *headWrite, st *op.ObjectState) bool {
	return hw.olhEpoch != nil && hw.key.Instance == "" && isOLHHead(st)
}

// nullCondWrite reports whether hw over st is a conditional write of the
// null version's data over the key's OLH head, which writeNullVersion makes.
func nullCondWrite(hw *headWrite, st *op.ObjectState) bool {
	return nullDataWrite(hw, st) && (hw.ifMatch != "" || hw.ifNoneMatch != "")
}

// nullInit is the init of a modification that a write of the null
// version's data over the key's OLH head sends in its head write's op, the
// op olhInitModification sends on an existing head, so that its pending attr
// stands from its head write to its link's replay: there a conditional
// writer's attempt, a conditional delete marker's lifecycle's included,
// waits on it (waitOLHPending) and then evaluates its condition on the
// version the write made current, where radosgw's writer inits only after
// its index completion
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3375 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8694-L8706 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3490-L3496 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9440-L9452 at v20.2.4).
// The state it writes is radosgw's init's, a moment sooner. guard is a
// conditional write's init's guard, on the olh.info the condition's check
// read and, while the wait allows it, on no pending attr; an unconditional
// write's is nil, its init guarded on the OLH tag alone, as radosgw's is.
// opTag and pending are the modification's op tag and its pending attr's
// value; olhTag is the OLH tag a head without one is given, nil for a head
// with one; and left is the OLH head as the op leaves it, which a cancel of
// the modification is guarded on and setOLH links under (olhLink.Inited).
type nullInit struct {
	guard   *olhCondGuard
	opTag   string
	pending []byte
	olhTag  []byte
	left    *op.ObjectState
}

// newNullInit is the init a null write's head write over head, the OLH head
// as the attempt read or followed it, carries, under guard. A head
// without an OLH tag gets olhInitModification's fresh one, olh.info naming
// itself and an empty olh.ver, as a plain object becoming versioned does. The op
// tag names the write by its write tag, by which unanswered finds the pending
// attr, but for a write that stores the data it read again.
func (s *Store) newNullInit(hw *headWrite, head *op.ObjectState, guard *olhCondGuard) *nullInit {
	now := s.now()
	opTag := meta.NewOLHOpTag(now)
	if hw.expect == nil {
		opTag = meta.NewOLHOpTagOf(now, hw.tag)
	}
	in := &nullInit{guard: guard, opTag: opTag, pending: encodeAt(meta.OLHPendingInfo{Time: now}, s.release)}
	left := copyOLHHead(head)
	if !olhTagged(head) {
		in.olhTag = []byte(meta.NewOLHTag())
		left.Attrs[meta.AttrOLHIDTag] = in.olhTag
		left.Attrs[meta.AttrOLHInfo] = olhSelfInfo(head, s.release)
		left.Attrs[meta.AttrOLHVer] = []byte{}
	}
	left.Attrs[meta.AttrOLHPendingPrefix+in.opTag] = in.pending
	in.left = left
	return in
}

// olhSelfInfo is the olh.info olhInitModification gives a head without an
// OLH tag, naming the head itself.
func olhSelfInfo(head *op.ObjectState, r denc.Release) []byte {
	return encodeAt(meta.OLHInfo{Target: meta.Obj{Bucket: head.Bucket.Info.Bucket, Key: head.Key}}, r)
}

// addGuards adds to w, ahead of every other step of the head write, the
// guards olhInitModification's op carries on st, the OLH head as read: its
// OLH tag, or its having none, then in.guard when there is one. The OSD runs
// an op's steps in order and applies all of them or none, so they see the
// head as it was before the op, the head write's own pending attr not yet
// set.
func (in *nullInit) addGuards(w *radosclient.WriteOp, st *op.ObjectState, r denc.Release) {
	if in.olhTag == nil {
		guardOLHTag(w, st)
	} else {
		w.CmpXattr(meta.AttrOLHIDTag, radosclient.CmpEQ, nil)
	}
	if in.guard == nil {
		return
	}
	w.CmpXattr(meta.AttrOLHInfo, radosclient.CmpEQ, in.guard.info)
	if in.guard.noPending {
		rgw.ObjCheckAttrsPrefix(w, meta.AttrOLHPendingPrefix, true, r)
	}
}

// addSets adds to w the init's sets, after the head write's reset, which
// keeps the OLH attrs: for a head without an OLH tag, olhInitModification's
// olh.info naming the head and empty olh.ver, its new OLH tag set by the
// head write's own re-set of the tag (olhIDTag); and the pending attr.
func (in *nullInit) addSets(w *radosclient.WriteOp, st *op.ObjectState, r denc.Release) {
	if in.olhTag != nil {
		w.SetXattr(meta.AttrOLHInfo, olhSelfInfo(st, r))
		w.SetXattr(meta.AttrOLHVer, []byte{})
	}
	w.SetXattr(meta.AttrOLHPendingPrefix+in.opTag, in.pending)
}

// olhIDTag is the OLH tag a head write over st, the OLH head as read, sets
// again: the one st holds, or the one in gives a head without one.
func (in *nullInit) olhIDTag(st *op.ObjectState) []byte {
	if in != nil && in.olhTag != nil {
		return in.olhTag
	}
	return st.Attrs[meta.AttrOLHIDTag]
}

// inited is in as setOLH takes it, nil for no init.
func (in *nullInit) inited() *olhInited {
	if in == nil {
		return nil
	}
	return &olhInited{head: in.left, opTag: in.opTag}
}

// writeNullVersion is the guarded pass of a conditional write of the null
// version's data over head, the key's OLH head as read, in up to
// olhAttempts attempts, then EIO. The link of the null version's data
// carries no condition (olhCondition), since its head is the OLH head and
// the head write replaces what a check would read, so the condition is
// checked before the head write, and the write's modification is inited in
// the head write's own op rather than in its link.
//
// Each attempt follows the OLH head, replaying a pending modification, and
// then evaluates the condition as a conditional link's attempt does
// (evalOLHCond): on the version current on the head, a delete marker
// counting as no object, waiting on other writers' pending modifications
// within the bound. Its head write then carries the init of its
// modification (nullInit): ahead of everything else, the guards of a
// conditional link's init, the head's OLH tag, olh.info as the attempt read
// it and, while the wait allows it, no pending attr, then radosgw's own
// guard on the head's write tag; after the head write's reset, the init's
// pending attr. The link is made under the init's op tag (olhLink.Inited).
// The pending attr, from the head write to the link's replay, is what
// another conditional writer's init refuses and waits on, so a second
// conditional write waits for the first's link and checks its condition on
// the version that link made current.
//
// The op lands whole or not at all. One the init's guards refuse, another
// writer having applied or recorded a modification since the check, or the
// head gone, writes nothing and leaves the index's prepared entry for the
// next attempt, which reads the head again and checks the condition anew. A
// read that fails then, or finds the write's own head, leaves its outcome
// unknown (inDoubt).
// One the write tag's guard refuses is writeMeta's to judge, which runs the
// pass again unless another write's data is there (headRefused). One whose
// outcome is unknown may have landed, its pending attr left to expire. A
// completion that fails cancels the modification (linkVersion). A head that
// is no OLH head when the attempt has followed it takes the unversioned
// write's path, and one that is not the head a write is held to
// (headWrite.expect) ends the write. What the guards leave unheld is in docs/differences.md, "A
// conditional write to a versioned bucket commits only if its condition held
// when it linked".
func (s *Store) writeNullVersion(ctx context.Context, hw *headWrite, x *indexOp, head *op.ObjectState, mtime time.Time) (headResult, error) {
	ctx = withRemovalDeadline(ctx)
	idx := s.newOLHIndex(hw.rec, hw.key)
	cond := s.writeCond(hw)
	for range olhAttempts {
		if err := s.followOLHHead(ctx, idx, head); err != nil {
			return x.abandon(err)
		}
		if hw.expect != nil && !isExpected(head, hw.expect) {
			return x.abandon(fmt.Errorf("%w: %w", op.ErrCopySourceChanged, op.ErrConcurrentModification))
		}
		if !isOLHHead(head) {
			return s.doWriteMeta(ctx, hw, x, head, head, mtime, false, nil)
		}
		e, err := s.evalOLHCond(ctx, idx, head, cond, &x.wait)
		if err != nil {
			return x.abandon(err)
		}
		if !e.wait {
			res, werr := s.doWriteMeta(ctx, hw, x, head, e.cur, mtime, false, s.newNullInit(hw, head, e.guard))
			if !errors.Is(werr, errOLHGuardRefused) {
				return res, werr
			}
		}
		head, err = s.readOLHHead(ctx, hw.rec, hw.key)
		switch {
		case err != nil && e.wait:
			return x.abandon(err)
		case err != nil:
			return headResult{}, inDoubt(hw, err)
		case s.holdsWrite(head, hw):
			return headResult{}, inDoubt(hw, errOwnHead)
		}
	}
	return x.abandon(fmt.Errorf("%w: writing the null version of %s/%s: every one of %d attempts lost to another writer",
		op.ErrUnknown, hw.rec.Info.Bucket.Name, hw.key.Name, olhAttempts))
}

// olhGuardRefused reports whether err, the failure of hw's head write over
// st carrying an init (nullInit), is the refusal of the init's guards rather
// than of the guard on the head's write tag. An ENOENT is the init's: its first
// guard, on the OLH tag, answers it on a head removed since the read. Where
// radosgw compares no write tag (tagGuarded), over a head without one or for
// If-None-Match: *, an ECANCELED counts as the init's whichever compare refused
// it, so that the condition is checked again on the head there now. Elsewhere it
// is the init's only when the head still holds the write tag st read.
func (s *Store) olhGuardRefused(ctx context.Context, hw *headWrite, st *op.ObjectState, err error) bool {
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return true
	case !errors.Is(err, radosclient.ErrCanceled):
		return false
	case !tagGuarded(hw, st):
		return true
	}
	fresh, rerr := s.readOLHHead(ctx, hw.rec, hw.key)
	return rerr == nil && fresh.Exists && bytes.Equal(fresh.Attrs[meta.AttrIDTag], st.Attrs[meta.AttrIDTag])
}

// writeCond is hw's conditions as a conditional attempt evaluates them
// (olhCondition): check on the version current at the attempt,
// resting on that version for any comparison with it, If-None-Match with an
// ETag included, and on none for If-None-Match: * alone.
func (s *Store) writeCond(hw *headWrite) olhCondition {
	matched := hw.ifMatch != "" || hw.ifNoneMatch != "*"
	return func(_ context.Context, cur *op.ObjectState) (olhPass, error) {
		return olhPass{Current: matched}, s.check(hw, cur)
	}
}

// linkCond is the condition the link of hw's version holds: writeCond, nil
// for a write without conditions and for the null version's data, whose
// condition writeNullVersion checks before its head write, as its head is
// the OLH head.
func (s *Store) linkCond(hw *headWrite) olhCondition {
	if hw.key.Instance == "" || hw.ifMatch == "" && hw.ifNoneMatch == "" {
		return nil
	}
	return s.writeCond(hw)
}

// linkVersion ends a versioned write whose head write landed: the index
// entry ver and m describe, completed and awaited (completeSync), then the
// link of hw's version under its key's OLH at hw's epoch with linkCond's
// condition, under in's op tag when the head write inited the write's
// modification (setOLH). A completion that fails links nothing, as one that
// lands after the link would rewrite the entry the link wrote, and cancels
// in's modification, past the end of ctx. On an answer that proves it did
// not land it also cancels the prepare, as radosgw's done_cancel cancels the
// prepare of a completion it could not send, after any error but a timeout
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3401-L3412 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3522-L3533 at v20.2.4),
// and removes the version (removeFailedVersion). Without the cancel the
// removal's completion would keep the entry, its pending tag left, as one
// that does not exist
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1141-L1166 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1275-L1299 at v20.2.4),
// which no listing reaches. endedPrepare says what the write answers. setOLH
// removes the version itself when it must, but for a completion's named
// version: its tails are the parts of an upload the client may complete
// again, so removeRefused removes it instead, on the same answers, and its
// link holds its condition in its op (olhLink.CondInLink), so that none lands
// to be voided. removed reports that such a version is gone.
//
// A write that rewrites an existing version in place (headWrite.expect)
// removes it on no path, as its head names the version's data; neither
// done_cancel nor set_olh's failure removes a version
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3352-L3375 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3473-L3496 at v20.2.4),
// though radosgw's processor then deletes the tails the head names
// (docs/ceph-upstream-bugs.md, "radosgw's versioned PutObject deletes its
// tails when its link fails"). The head and its tails stay otherwise,
// whatever is answered. Where a delete took the version before the write's index
// completion, that completion makes no entry again, nothing is linked, and the
// answer is NoSuchKey, as for a head found gone (settled); of the null version, the
// OLH's log is carried out once more (replayBehindRemoval). A link the class
// refuses because a delete took the version after its head write succeeds, the
// delete owning the tails, as setOLH says for a link with olhLink.WriteTag.
//
// The first link of the null version waits for a removal of the null data and
// gives way to it (linkNull). A named version's first link needs no wait: its
// instance oid is unique and no client knows its id before the link, so no
// delete can name it.
func (s *Store) linkVersion(ctx context.Context, hw *headWrite, x *indexOp, ver rgw.EntryVer, m rgw.DirEntryMeta, in *nullInit) (removed bool, err error) {
	rewrite := hw.expect != nil
	completion := hw.completeMultipart && hw.key.Instance != ""
	if err = x.completeSync(ctx, ver, m); err != nil {
		answer := x.endedPrepare(ctx, hw.key, err)
		if in != nil {
			s.olhCancelModification(context.WithoutCancel(ctx), s.newOLHIndex(hw.rec, hw.key), in.left, in.opTag)
		}
		switch {
		case errors.Is(err, errVersionTaken):
			if hw.key.Instance == "" {
				s.replayBehindRemoval(ctx, s.newOLHIndex(hw.rec, hw.key), hw.key)
			}
		case outcomeUnknown(err):
		case completion:
			removed = s.removeRefused(ctx, x, hw, ver.Epoch, err)
		default:
			x.cancel()
			if !rewrite {
				s.removeFailedVersion(ctx, x.rec, hw.key, err)
			}
		}
		return removed, op.FromRADOS(fmt.Errorf("completing the index entry of %s: %w", versionName(x.rec, hw.key), answer), op.ScopeObject)
	}
	l := olhLink{Epoch: *hw.olhEpoch, Cond: s.linkCond(hw), Inited: in.inited(), KeepVersion: rewrite || completion}
	if hw.keepLock {
		// keepLock marks a lifecycle transition, whose raw copy alone sets
		// it (headWrite.keepLock). A transition keeps the refusal of a link
		// whose version a delete took first: its success would run
		// keepCurrent and, on Tentacle, notify a transition of a version
		// that is gone (lcBucket.transition).
		return false, op.FromRADOS(s.linkTransition(ctx, x.rec, hw.key, hw.tag, hw.olhTag, l), op.ScopeObject)
	}
	// A completion's named version whose entry and head are gone was removed by
	// an abort that took the completion's lapsed lock (completionHold): no
	// client knows its id yet, so no delete can have named it, and the link's
	// ENOENT stands.
	if !hw.completeMultipart || hw.key.Instance == "" {
		l.WriteTag = []byte(hw.tag + "\x00")
	}
	if hw.key.Instance == "" {
		return false, op.FromRADOS(s.linkNull(ctx, hw, l), op.ScopeObject)
	}
	if completion {
		var refused bool
		l.CondInLink, l.Refused, l.Writer = true, &refused, hw.tag
		if err = s.setOLH(ctx, x.rec, hw.key, l); refused {
			removed = s.removeRefused(ctx, x, hw, ver.Epoch, err)
		}
		return removed, op.FromRADOS(err, op.ScopeObject)
	}
	return false, op.FromRADOS(s.setOLH(ctx, x.rec, hw.key, l), op.ScopeObject)
}

// removeRefused removes the version hw, a completion's head write, stored once
// cause, the refusal of its index completion x or of its link, proves that no
// link of it landed, and reports that its index entry and head are gone. It
// queues none of the tails: they are the parts of an upload that stands, which
// the client may complete again (docs/differences.md, "rgw-go removes the
// instance a failed versioned write made"). The entry goes first, compared as
// read, as an abort removes such a version (removeUnlinkedRecorded). So no
// link of it can land afterwards, and one that another completion of the
// upload landed meanwhile, having taken the lapsed lock, keeps it. A version
// whose head is gone already was another request's to remove, and its parts may
// be too. Nor, while the entry stands, does it remove a head whose object
// version is not epoch, the head write's: a replay that took the lapsed lock
// moves it (takeOverHead) before it ends the index op this completion then finds
// gone, and is finishing the completion. Without the entry no link can land, so
// no replay can finish it or has answered for it, and the head goes whoever
// moved it, for a retry to complete the upload anew. Whatever is not removed
// stays with the completion's record, for an abort or a retry.
func (s *Store) removeRefused(ctx context.Context, x *indexOp, hw *headWrite, epoch uint64, cause error) bool {
	err := func() error {
		head, err := s.readOLHHead(ctx, x.rec, hw.key)
		switch {
		case err != nil:
			return err
		case !head.Exists:
			return fmt.Errorf("%w: its head is gone", errNotRemovable)
		}
		rl, err := s.recordedLinkState(ctx, x.rec, head, []byte(hw.tag+"\x00"), byTag)
		switch {
		case err != nil:
			return err
		case rl.found && head.Epoch != epoch:
			return fmt.Errorf("%w: another completion of the upload took its head over", errNotRemovable)
		}
		return s.removeUnlinkedRecorded(ctx, x.rec, head, rl, 0)
	}()
	if err != nil {
		slog.WarnContext(ctx, "removing the version of a multipart completion whose link was refused failed; it stays for an abort of the upload",
			slog.String("bucket", x.rec.Info.Bucket.Name), slog.String("key", hw.key.Name), slog.String("instance", hw.key.Instance),
			slog.Any("cause", cause), slog.Any("error", err))
	}
	return err == nil
}

// errPrepareEnded answers a versioned write whose prepared index op was taken
// from its entry before the write completed it: SlowDown, 503, since the
// request was a good one and the same one sent again prepares an op of its own.
var errPrepareEnded = fmt.Errorf("%w: the write's pending index op was ended before the write completed it", op.ErrSlowDown)

// endedPrepare is what a versioned write of key answers for err, the failure
// of its awaited index completion. The class answers EINVAL for an op whose tag
// the entry does not hold, the entry gone or not, and for a request or a shard
// header it cannot decode, which no retry mends
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1035-L1073 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1165-L1208 at v20.2.4).
// So the entry is read: without x's tag the answer is errPrepareEnded, and with
// it err. An op past the shard's tag timeout is ended by an abort of an upload
// of the key (endDeadWrites). A read that fails tells nothing, and is
// InternalError. It answers for the caller's request alone: what the write
// leaves is judged by err.
func (x *indexOp) endedPrepare(ctx context.Context, key meta.ObjKey, err error) error {
	if !errors.Is(err, radosclient.ErrInvalid) {
		return err
	}
	en, rerr := x.s.getInstanceEntry(ctx, x.rec, key)
	switch {
	case rerr != nil && !errors.Is(rerr, radosclient.ErrNotFound):
		return fmt.Errorf("%w: %v, and its entry could not be read: %v", op.ErrInternalError, err, rerr) //nolint:errorlint // a cause here would answer for the write
	case rerr == nil && slices.ContainsFunc(en.PendingMap, func(p rgw.PendingEntry) bool { return p.Tag == x.tag }):
		return err
	}
	return fmt.Errorf("%w: %v", errPrepareEnded, err) //nolint:errorlint // as above
}

// errNullLinkGaveWay ends the first link of a write of the null version that
// gave way to a removal of the null data: SlowDown, 503, as a delete whose
// removal was deferred past its bound answers (removeKept), and the client
// may send the write again. The write is not answered success: the version is
// not gone yet, and a remover that stopped would leave an acknowledged write
// stored and unlisted.
var errNullLinkGaveWay = fmt.Errorf("%w: a removal of the null version's data is underway", op.ErrSlowDown)

// linkNull is the first link of hw's write of the null version, whose data a
// delete can name before that link: its head write lands on the key's OLH
// head, over the null data a delete of the null version reads, so a delete
// that read it can send its removal's prepare before the link. The class's
// link refuses only a missing data entry, and a link landing between a
// removal's prepare and its index completion lists a version the completion
// then takes from under its list entry (link_removal.go).
//
// Each round reads the null data's entry, never the null delete marker's,
// after the write's own index completion (linkEntry), and the link compares
// it as read (olhLink.Entry), so a prepare landing after the read refuses the
// link with nothing linked and the next round reads its DEL. A DEL pending on
// the entry is waited out within V25's bound, 318-635 ms across the rounds;
// a pending op of any other kind is no reason to wait. The wait ends in one
// of three ways:
//   - the DEL is gone and the entry and the head still hold the write: the
//     removal was canceled, and the write links;
//   - the version is gone, versionTaken's test: the write answers success
//     with nothing linked and nothing removed. The OLH names what the delete
//     made current, and the write's tails are the delete's (setOLH,
//     docs/differences.md, "A versioned write whose version a delete removes
//     before its link succeeds");
//   - a DEL is still pending: the write links nothing, records the version as
//     a stalled removal under the DEL's prepare tag (recordGaveWay) and
//     answers errNullLinkGaveWay. Its data stays as the removal leaves it,
//     and the record's consumer, which fences the DEL's remover before it
//     cancels, lists it again once that DEL is stale, or carries out the
//     removal its delete logged (clearStaleRemovals, settleLogged).
//
// It cancels no DEL itself, whatever the DEL's age. A write cannot tell a
// removal that its own head write has already refused from one that read the
// head that write left, since the DEL's stamp is the OSD's clock and the
// write's mtime the gateway's: under clock skew a live removal's DEL, whose
// remover the head write does not refuse, falls before that mtime, and a
// cancel would then let that remover take the data from under the version
// this link went on to list. V25's consumer runs on an unlisted version with
// no racing writer and still fences the remover before it cancels; this link
// runs beside a live write and cannot fence, since a fresh write tag on the
// head is what leaves a recorded completion of the key with no retry and no
// abort (recordedCompletionHeld). So the give-way stands and the record's
// consumer does the repair.
//
// A write whose data another write of the null version has replaced lists that
// write's data, and lands late: a delete that began once that other write had
// been answered may have logged its removal already. Such a round reads the
// key's OLH entry after the data entry. It gives way while the entry's log
// owes a removal of the null data on the head (removalOwed), with nothing linked
// and nothing recorded, and answers success where the removal names that very
// data, and errNullLinkGaveWay where it may as well be for older data, a
// radosgw's. Otherwise its link compares the
// OLH entry as read (olhLink.OLH), so that an unlink landing after the read
// refuses the link and the next round decides again. Without the guard the
// delete's replay would find the version listed after its removal and keep it.
// A write whose own data is on the head reads no more than before: a delete
// that overlaps it may count as the earlier of the two.
//
// A copy of the null version onto itself (headWrite.expect) is so guarded from
// its first round: a delete that logged its removal of the source since the copy
// read it takes the copy along, which cannot have been made after that delete. The
// copy then answers errNullLinkGaveWay.
//
// An entry gone, at the first read or after the wait, is compared as absent
// (olhLink.Absent): the class's ENOENT answers success once versionTaken finds
// the version gone and NoSuchKey while the head still holds the write, and a
// placeholder that a late removal's prepare wrote since refuses the link, which
// would list the version over no data. A placeholder with no DEL to wait for
// answers success too where the head holds no null data (versionTaken), and
// over data errNullLinkGaveWay with nothing recorded, there being no removal to
// name; a later write or delete of the key clears it.
//
// The write's own completion can land after the removal's and make the entry
// again over a head whose data is gone, or whose head a clear of the OLH took
// along. So each attempt of the link looks for null data on the head it read
// (olhLink.Stored). Where there is none the write links nothing, takes that
// entry out (dropHeadless) and answers success, the delete having come after it.
// A removal that takes the data after that read changes the entry, and a clear
// finds the link's pending attr.
//
// A conditional write of the null version follows the same rule, its condition
// checked at its head write and its link carrying none (linkCond). A link that has
// lost a round goes on when it has its turn among this gateway's (linkTurn). Rounds
// that keep losing their compare to other writers end at olhAttempts with
// UnknownError, as a relink's rounds do.
func (s *Store) linkNull(ctx context.Context, hw *headWrite, l olhLink) error {
	rec, key := hw.rec, hw.key
	what := versionName(rec, key)
	idx := s.newOLHIndex(rec, key)
	// began is what was under way when the write read the head it wrote over, nil
	// for a write that stored the data it read again.
	var began map[string]bool
	if hw.expect == nil {
		began = map[string]bool{}
		if l.Inited != nil {
			began = pendingOpTags(l.Inited.head)
		}
	}
	cancelInited := func() {
		if l.Inited != nil {
			s.olhCancelModification(context.WithoutCancel(ctx), idx, l.Inited.head, l.Inited.opTag)
		}
	}
	// linksNothing ends a write that has no link to come. Whatever it answers, its
	// pending attr can have refused the clear of a DELETE that has answered since.
	linksNothing := func() {
		cancelInited()
		s.replayBehindRemoval(ctx, idx, key)
	}
	// giveWay reports whether the write is to link nothing for a removal that
	// is owed, and has its link compare the OLH entry otherwise. It ends with an
	// error where the data that goes may be that of a write answered 200: this
	// write's, or one that the removal's op tag does not tell from later data.
	giveWay := func() (bool, error) {
		olh, owed, sure, err := s.removalOwed(ctx, idx, key, began)
		switch {
		case err != nil:
			linksNothing()
			return false, fmt.Errorf("reading the olh of %s before its link: %w", what, err)
		case owed:
			slog.DebugContext(ctx, "a delete is removing the null version that a write would list; the write links nothing",
				slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name))
			if hw.expect != nil || !sure {
				cancelInited()
				s.replayLog(ctx, idx, key, func(*op.ObjectState) bool { return true })
				return true, fmt.Errorf("linking %s: %w", what, errNullLinkGaveWay)
			}
			linksNothing()
		}
		l.OLH = &olh
		return owed, nil
	}
	var w removalWait
	var turn *linkTurn
	defer func() { turn.done() }()
	for range olhAttempts {
		l.OLH, l.Absent = nil, nil
		if hw.expect != nil {
			owed, err := giveWay()
			if err != nil || owed {
				return err
			}
		}
		entry, err := s.linkEntry(ctx, idx, key, &w)
		var ru *removalUnderway
		var gone *entryGone
		switch {
		case errors.As(err, &ru):
			if s.versionTaken(ctx, rec, key, l.WriteTag) {
				slog.DebugContext(ctx, "a delete took the null version before its link; the write stands",
					slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name))
				linksNothing()
				return nil
			}
			if ru.absent == nil {
				linksNothing()
				s.recordGaveWay(ctx, rec, key, err, nil)
				return fmt.Errorf("linking %s: %w: %w", what, errNullLinkGaveWay, err)
			}
			// An entry gone while the head still holds the write is no removal
			// of the write's own data: the link meets the class's ENOENT.
			l.Absent = ru.absent
		case errors.As(err, &gone):
			l.Absent = gone.absent
		case err != nil:
			linksNothing()
			return fmt.Errorf("reading the index entry of %s before its link: %w", what, err)
		}
		l.Entry, l.Stored = entry, entry != nil
		tag := hw.tag
		if entry != nil && l.OLH == nil {
			en, derr := decodeEntry(entry)
			if derr != nil {
				linksNothing()
				return fmt.Errorf("the index entry of %s before its link: %w", what, derr)
			}
			if tag = en.Tag; tag != hw.tag {
				if owed, oerr := giveWay(); oerr != nil || owed {
					return oerr
				}
			}
		}
		err = s.setOLH(ctx, rec, key, l)
		switch {
		case errors.Is(err, errHeadEmptied):
			slog.DebugContext(ctx, "a delete took the null version's data before its link; the write stands",
				slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name))
			idx.dropHeadless(context.WithoutCancel(ctx), key, tag)
			l.Inited = nil // canceled
			linksNothing()
			return nil
		case !errors.Is(err, errRelinkMoved):
			return err
		}
		l.Inited = nil
		if turn != nil {
			turn.again()
		} else if turn, err = s.w.completions.linkTurn(ctx, idx.x.waitKey()); err != nil {
			return fmt.Errorf("linking %s: %w", what, err)
		}
	}
	linksNothing()
	return fmt.Errorf("%w: linking %s: every one of %d rounds lost to another writer", op.ErrUnknown, what, olhAttempts)
}

// replayBehindRemoval carries the log of key's OLH out once more for a null write
// whose data a removal took and which has canceled its modification, as set_olh
// does after a failed link: the write's pending attr can have kept the OLH head of
// a key whose last version is gone, and a read of the key would find an empty
// object there.
func (s *Store) replayBehindRemoval(ctx context.Context, idx *bucketOLHIndex, key meta.ObjKey) {
	s.replayLog(ctx, idx, key, func(head *op.ObjectState) bool { return !storesNull(head) })
}

// replayLog carries the log of key's OLH out while its head, as read, is one that
// due takes. It outlives ctx, and a failure is logged.
func (s *Store) replayLog(ctx context.Context, idx *bucketOLHIndex, key meta.ObjKey, due func(*op.ObjectState) bool) {
	after := context.WithoutCancel(ctx)
	head, err := s.readOLHHead(after, idx.x.rec, olhHeadKey(key))
	if err == nil && isOLHHead(head) && due(head) {
		s.updateOLHAfterFailure(after, idx, head)
	}
}

// decodeEntry is the directory entry that bi holds.
func decodeEntry(bi *rgw.BIEntry) (rgw.DirEntry, error) {
	d := denc.NewDecoder(bi.Data)
	en := rgw.DecodeDirEntry(d)
	if err := d.Err(); err != nil {
		return rgw.DirEntry{}, fmt.Errorf("%w: %w: %w", op.ErrUnknown, errUndecodable, err)
	}
	return en, nil
}

// removalOwed reports whether the pending log of key's OLH holds a removal of
// the null version that no later link of its data drops and that is still to
// take the null data on the head. olh is the OLH entry the
// log was read from, for the caller's link to compare, a missing one as empty.
//
// A removal that a replay has recorded on the head is over (removalRecorded),
// and stays in the log when its gateway stopped before the trim. One whose op
// tag tells other data than the head's is not for that data. The head is read
// after the log: one read before could show a removal as owed whose record
// landed between the two reads.
//
// sure says that the op tag of one names the head's data. A radosgw's names none,
// and its DELETE may have stopped after it logged the removal, to be carried out by
// whoever reads the key next. So such a removal is owed only where the write that
// stored the data can have been answered before the DELETE began. It cannot in two
// cases, neither of which takes a clock:
//   - The DELETE's pending attr was on the head the write read (began), so the
//     DELETE began before the write did, and before whatever replaced its data. A
//     write that stored the data it read again says nothing by that, and gives nil.
//   - The write that stored the data has its own pending attr on the head still
//     (unanswered).
func (s *Store) removalOwed(ctx context.Context, idx *bucketOLHIndex, key meta.ObjKey, began map[string]bool) (olh rgw.BIEntry, owed, sure bool, err error) {
	rec := idx.x.rec
	e, olh, err := idx.getOLHBI(ctx, &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return rgw.BIEntry{Type: rgw.BIIndexOLH, Idx: rgw.OLHDataKey(idx.olhKey().Name)}, false, false, nil
	case err != nil:
		return rgw.BIEntry{}, false, false, err
	}
	var removals []rgw.OLHLogEntry
	for _, epoch := range slices.Sorted(maps.Keys(e.PendingLog)) {
		for _, le := range e.PendingLog[epoch] {
			switch {
			case le.Key.Instance != "":
			case le.Op == rgw.OLHOpRemoveInstance:
				removals = append(removals, le)
			case dataLink(le):
				removals = nil
			}
		}
	}
	if len(removals) == 0 {
		return olh, false, false, nil
	}
	head, err := s.readOLHHead(ctx, rec, olhHeadKey(key))
	if err != nil {
		return rgw.BIEntry{}, false, false, err
	}
	if !storesNull(head) {
		return olh, false, false, nil // the link finds that the data is gone (linkEntry, olhLink.Stored)
	}
	data := nullDataNames(head)
	live := unanswered(head)
	for _, le := range removals {
		if removalRecorded(head, le) {
			continue
		}
		same, told := meta.OLHOpTagData(le.OpTag, data)
		sure = sure || same
		owed = owed || same || !told && !live && !began[le.OpTag]
	}
	return olh, owed, sure, nil
}

// pendingOpTags is the op tags of the modifications pending on head.
func pendingOpTags(head *op.ObjectState) map[string]bool {
	tags := map[string]bool{}
	for name := range head.Attrs {
		if tag, ok := strings.CutPrefix(name, meta.AttrOLHPendingPrefix); ok {
			tags[tag] = true
		}
	}
	return tags
}

// unanswered reports whether the null write that stored the data of head has its
// modification pending there (newNullInit). The replay of its link takes that
// off before the write is answered.
func unanswered(head *op.ObjectState) bool {
	writer := rgwBlStr(head.Attrs[meta.AttrIDTag])
	for tag := range pendingOpTags(head) {
		if meta.OLHOpTagIsOf(tag, writer) {
			return true
		}
	}
	return false
}

// errTransitionGaveWay ends a lifecycle transition's link, or keepCurrent's,
// that gave way to a delete's pending removal of the version: NoSuchKey, as
// a link the class refuses for a version a delete took first answers.
var errTransitionGaveWay = fmt.Errorf("%w: a delete's removal of the version is pending", op.ErrNoSuchKey)

// linkTransition is the link l of key's version, of rec's bucket, that a
// lifecycle transition rewrote in place under write tag tag, its index
// completion landed.
//
// It first reads the version's head again, the OLH head for the null
// version, which must still hold the version's data. A delete's removal
// landing between the rewrite's head write and its completion took the head,
// and the class then applies or cancels that completion as the version the
// entry carries says. The removal's DEL completion leaves the entry at the
// removal's version, above the rewrite's, so the completion goes as a cancel,
// which removes the entry left behind, and the transition ends there
// (settled). A removal that takes the head after the completion landed is this
// read's to find. A transition whose head is gone links nothing, removes the
// entry its completion made, if it is still that one (dropHeadless), and
// answers errTransitionGaveWay: radosgw's transition links that entry, lists it
// and notifies.
//
// Then it links in rounds, each guarded as a relist's link is. A round reads
// the name's OLH entry and gives way, linking nothing, while the entry's
// pending log holds a removal of the version that a replay is still to carry
// out, one no later link of the version's data drops (unpairedRemovals): a
// delete's unlink has landed and its replay, which removes the rewritten head
// and hands its tails to the GC, has not. Its link compares the entry as
// read, so an unlink landing after the read refuses it (errRelinkMoved), and
// the next round gives way. Without the guard the link would land below the
// epoch that unlink moved the entry to, on the class's old-epoch path, which
// writes the version's list entry and logs nothing
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1751-L1760 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1892-L1901 at v20.2.4),
// and the delete's replay would then find the version listed and keep it
// (removeInstance), losing a delete it may already have acknowledged. A
// round refused for any other writer's change of the entry links again, at
// the epoch transitionLinkEpoch chooses on the entry that round read, so that
// no link makes a version current over the one the entry names, up to
// olhAttempts rounds, as setOLH links again after a
// repair. The modification l.Inited names is the first round's, and a
// transition that gives way before any link cancels it. radosgw's transition
// links with neither guard (docs/differences.md, "A replay keeps a version a
// link lists again after it read the log").
//
// A removal that has left the log can still be between its prepare and its
// index completion, where a second replay of it trimmed the log first, and
// a link landing there lists a version the completion then takes from under
// its list entry. So after the OLH entry each round reads the version's data
// entry, after the transition's own index completion, gives way to a
// removal underway there (linkEntry), its entry gone included, and compares
// that entry in its link, so that a prepare landing after the read refuses
// the link and the next round reads its DEL. A give-way to a DEL still
// pending past the wait records the version under olhTag, the OLH tag its
// epoch was read under before the head write (transitionEpoch), never one
// read since, which an OLH made again in between would have replaced
// (recordGaveWay): where that DEL's remover stopped, the version stays as the
// removal leaves it, its rewritten head and tails going to no removal, until
// lifecycle or a bucket delete acts on that record (settleUnlisted).
func (s *Store) linkTransition(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, tag string, olhTag []byte, l olhLink) error {
	idx := s.newOLHIndex(rec, key)
	cancelInited := func() {
		if l.Inited != nil {
			s.olhCancelModification(context.WithoutCancel(ctx), idx, l.Inited.head, l.Inited.opTag)
		}
	}
	gone, err := s.dataGone(ctx, rec, key)
	switch {
	case err != nil:
		cancelInited()
		return err
	case gone:
		cancelInited()
		idx.dropHeadless(context.WithoutCancel(ctx), key, tag)
		return fmt.Errorf("linking %s: a delete took its head: %w", versionName(rec, key), errTransitionGaveWay)
	}
	var w removalWait
	for range olhAttempts {
		e, bi, err := idx.getOLHBI(ctx, &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)})
		found := err == nil
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			bi = rgw.BIEntry{Type: rgw.BIIndexOLH, Idx: rgw.OLHDataKey(idx.olhKey().Name)}
		case err != nil:
			cancelInited()
			return fmt.Errorf("reading the olh entry of %s before its transition's link: %w", versionName(rec, key), err)
		case unpairedRemovals(e.PendingLog)[key.Instance]:
			cancelInited()
			return fmt.Errorf("linking %s: %w", versionName(rec, key), errTransitionGaveWay)
		}
		entry, err := s.linkEntry(ctx, idx, key, &w)
		switch {
		case errors.Is(err, errRemovalUnderway):
			cancelInited()
			s.recordGaveWay(ctx, rec, key, err, olhTag)
			return fmt.Errorf("linking %s: %w: %w", versionName(rec, key), errTransitionGaveWay, err)
		case errors.Is(err, radosclient.ErrNotFound):
			cancelInited()
			return fmt.Errorf("linking %s: its index entry is gone: %w", versionName(rec, key), errTransitionGaveWay)
		case err != nil:
			cancelInited()
			return fmt.Errorf("reading the index entry of %s before its transition's link: %w", versionName(rec, key), err)
		}
		at := l
		if at.Epoch, err = idx.transitionLinkEpoch(ctx, key, found, e, l.Epoch); err != nil {
			if errors.Is(err, errOLHEntryBehind) {
				// A link that landed after the round read the OLH entry gives the
				// version an epoch past it.
				moved, merr := idx.olhMoved(ctx, bi)
				if merr == nil && moved {
					continue
				}
				err = errors.Join(err, merr)
			}
			cancelInited()
			return fmt.Errorf("linking %s: %w", versionName(rec, key), err)
		}
		at.Relink, at.Entry = &olhRelink{olh: &bi}, entry
		if err = s.setOLH(ctx, rec, key, at); !errors.Is(err, errRelinkMoved) {
			return err
		}
		l.Inited = nil
	}
	return fmt.Errorf("%w: linking %s: every one of %d rounds lost to another writer", op.ErrUnknown, versionName(rec, key), olhAttempts)
}

// dataGone reports whether key's version of rec's bucket no longer has the
// head that holds its data: a named version's own head is gone, or the OLH
// head no longer holds the null version's data.
func (s *Store) dataGone(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (bool, error) {
	st, err := s.readOLHHead(ctx, rec, key)
	if err != nil {
		return false, fmt.Errorf("reading the head of %s before its transition's link: %w", versionName(rec, key), err)
	}
	if key.Instance == "" {
		return !holdsNullData(st), nil
	}
	return !st.Exists, nil
}

// dropHeadless removes key's data entry when it is the one a write under tag
// completed and the version's head is gone: the DEL completion
// delete_obj_index sends for an object that no longer exists, with no tag,
// but at a version above the entry's (removing), in an op that compares the
// entry as read and, when the entry names a list entry, that list entry as absent.
// The class uncounts the entry and takes it out or, while another writer's
// prepare is pending on it, keeps it as not existing, for that writer's
// completion or cancel to remove. An op the compares refuse is sent again,
// up to olhAttempts rounds, from a fresh read of the head and of the entry:
// an attribute write that read the head before the removal took it prepares
// on the entry and then, finding the head gone, cancels, which leaves an
// existing entry in place. A version listed, when read or by a link landing
// before the op, is left as the link left it, its instance entry under its
// list entry: removing the one would leave the other naming nothing
// (docs/differences.md, "A replay keeps a version a link lists again after it
// read the log"). Its failure is logged.
func (b *bucketOLHIndex) dropHeadless(ctx context.Context, key meta.ObjKey, tag string) {
	s, rec := b.x.s, b.x.rec
	bucket, name, instance := slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance)
	for round := range olhAttempts {
		if round > 0 {
			gone, err := s.dataGone(ctx, rec, key)
			switch {
			case err != nil:
				slog.WarnContext(ctx, "reading again the head of a version a transition completed over its removal failed; its index entry stays for bucket check",
					bucket, name, instance, slog.Any("error", err))
				return
			case !gone:
				return
			}
		}
		en, bi, err := b.dataEntry(ctx, key)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return
		case err != nil:
			slog.WarnContext(ctx, "reading the index entry a transition completed over a removed version failed; it stays for bucket check",
				bucket, name, instance, slog.Any("error", err))
			return
		case !en.Exists || en.Tag != tag:
			return
		}
		cmps := []rgw.BIEntry{bi}
		if listsData(en) {
			listed, lerr := s.listed(ctx, rec, key, en)
			switch {
			case lerr != nil:
				slog.WarnContext(ctx, "reading the list entry of a version a transition completed over its removal failed; its index entry stays for bucket check",
					bucket, name, instance, slog.Any("error", lerr))
				return
			case listed:
				slog.DebugContext(ctx, "a link listed a version whose head a removal took under its transition; its index entries stay",
					bucket, name, instance)
				return
			}
			cmps = append(cmps, rgw.BIEntry{Type: rgw.BIIndexPlain, Idx: rgw.ListIndexKey(en.Key, en.VersionedEpoch)})
		}
		x := &indexOp{s: s, rec: rec, obj: meta.Obj{Bucket: rec.Info.Bucket, Key: key}}
		c := removing(x.completion(rgw.OpDel, rgw.EntryVer{Pool: -1}, rgw.DirEntryMeta{Category: rgw.CategoryNone, Mtime: en.Meta.Mtime}), en)
		err = x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
			for _, e := range cmps {
				w.OmapCmp(e.Idx, radosclient.CmpEQ, e.Data)
			}
			rgw.BucketCompleteOp(w, c, s.release)
		})
		if !errors.Is(err, radosclient.ErrCanceled) {
			if err != nil {
				slog.WarnContext(ctx, "removing the index entry a transition completed over a removed version failed; it stays for bucket check",
					bucket, name, instance, slog.Any("error", err))
			}
			return
		}
	}
	slog.WarnContext(ctx, "removing the index entry a transition completed over a removed version lost every round to another writer; it stays for bucket check",
		bucket, name, instance, slog.Int("rounds", olhAttempts))
}
