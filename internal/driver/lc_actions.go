package driver

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// lcStep is a point in an action at which lcPass.hook runs.
type lcStep int

const (
	// lcStepDecided follows Decide's choice of a removal or a delete marker,
	// before the re-read.
	lcStepDecided lcStep = iota
	// lcStepReread follows the re-read and its checks of the object, before
	// the bucket's record is read again and the object removed or marked.
	lcStepReread
	// lcStepRechecked follows the read of the bucket's record again, which
	// found it the pass's still: the action goes on whatever changes next.
	lcStepRechecked
	// lcStepUpload precedes the abort of an expired multipart upload.
	lcStepUpload
	// lcStepListed precedes the decision of each entry a rule's walk hands
	// out, named by its key as listed.
	lcStepListed
	// lcStepPaged follows the choice of a versions listing's next page, once
	// the work the last page handed out has drained, before the next page is
	// listed, named by the last entry handed out.
	lcStepPaged
)

func (p *lcPass) at(ctx context.Context, step lcStep, key meta.ObjKey) {
	if p.hook != nil {
		p.hook(ctx, step, key)
	}
}

// entry is LCOpRule::process for e, a listed entry of rule's walk over rec,
// with le its lifecycle form and st the lister's state
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1617-L1677 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1673-L1733 at v20.2.4):
// Decide, then the action it selected. A failure is logged and ends the
// entry alone, as the work pool's function logs it. Once an action has found
// the bucket changed, the entries still queued are dropped unread.
func (b *lcBucket) entry(ctx context.Context, rec *op.BucketRecord, rule *lifecycle.Op, e op.ObjectEntry, le lifecycle.Entry, st lifecycle.State) {
	b.p.at(ctx, lcStepListed, e.Key)
	if b.change() != nil {
		return
	}
	now := b.w.now()
	probe := &lcProbe{s: b.p.s, rec: rec, now: now}
	clock := lifecycle.Clock{Now: now, Debug: b.p.s.opts.lcDebugInterval, Loc: b.w.loc}
	d, err := lifecycle.Decide(ctx, rule, &rec.Info, le, st, clock, probe)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle skipped an object it could not decide", slog.String("bucket", b.c.entry.Bucket),
			slog.String("key", e.Key.Name), slog.String("rule", rule.ID), slog.Any("error", err))
		return
	}
	switch {
	case d.Effect == lifecycle.EffectNone:
	case !b.versioned && d.Action == lifecycle.ActionExpiration && d.Effect == lifecycle.EffectRemove && !e.DeleteMarker:
		b.expireCurrent(ctx, rec, probe, d.Key, e)
	case b.versioned && (d.Effect == lifecycle.EffectMarker || d.Effect == lifecycle.EffectNullMarker):
		b.markCurrent(ctx, rec, rule, probe, d, e, st)
	case b.versioned && d.Effect == lifecycle.EffectRemove:
		b.removeVersion(ctx, rec, rule, probe, d, e, st)
	case d.Effect == lifecycle.EffectTransition:
		b.transition(ctx, rec, rule, probe, d, e, st)
	default:
		slog.WarnContext(ctx, "lifecycle takes no such action", slog.String("bucket", b.c.entry.Bucket),
			slog.String("key", e.Key.Name), slog.String("instance", e.Key.Instance), slog.Bool("versioned", b.versioned),
			slog.Int("action", int(d.Action)), slog.Int("effect", int(d.Effect)))
	}
}

// expireCurrent removes key, the current object of rec, a bucket never
// versioned, as remove_expired_obj does
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L601-L658 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L608-L679 at v20.2.4),
// once the object and the bucket are still the ones Decide saw:
//   - the key is read again, and an object gone, no longer at e's mtime and
//     ETag, or at another RADOS version than probe read for Decide, is
//     skipped, so a write since the decision, one that keeps the mtime and
//     the ETag included, is decided again at the next pass;
//   - the bucket's record is read again (recheck);
//   - on a bucket with object lock as that record has it, a retention or
//     legal hold on what the read found keeps the object (lcLockCheck), as
//     pass_object_lock_check keeps a noncurrent version;
//   - the removal carries e's mtime as UnmodifiedSince, which
//     remove_expired_obj sends, and IfMatch and IfMatchLastModified, and
//     asserts the version the read returned, so a write to the head since
//     the read, an attr write that leaves the ETag and the second of the
//     mtime as they were included, fails it and the object is decided again
//     at the next pass. A failed condition or assert, or a missing object,
//     is a skip.
//
// Then the notification of radosgw's ObjectExpirationCurrent and
// LifecycleExpirationDelete. radosgw sends only UnmodifiedSince, compared in
// whole seconds, and checks no lock on a current object
// (docs/differences.md, "Lifecycle removes an object only as it was
// listed" and "Every permanent removal by lifecycle runs the object-lock
// check").
func (b *lcBucket) expireCurrent(ctx context.Context, rec *op.BucketRecord, probe *lcProbe, key meta.ObjKey, e op.ObjectEntry) {
	s := b.p.s
	attrs := []any{slog.String("bucket", b.c.entry.Bucket), slog.String("key", key.Name)}
	b.p.at(ctx, lcStepDecided, key)
	st, err := s.StatObject(ctx, rec, key)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle could not read an expired object again; it stays", append(attrs, slog.Any("error", err))...)
		return
	}
	if !st.Exists || !st.Mtime.Equal(e.Mtime) || st.ETag != e.ETag {
		slog.DebugContext(ctx, "lifecycle skips an object changed since its listing", attrs...)
		return
	}
	if epoch, read := probe.epoch(); read && epoch != st.Epoch {
		slog.DebugContext(ctx, "lifecycle skips an object written since its decision", attrs...)
		return
	}
	b.p.at(ctx, lcStepReread, key)
	cur := b.recheck(ctx, key, attrs, lcRecheckRemoval)
	if cur == nil {
		return
	}
	if cur.Info.ObjLockEnabled() {
		if lerr := lcLockCheck(ctx, st, b.w.now()); lerr != nil {
			slog.DebugContext(ctx, "lifecycle keeps a locked object", append(attrs, slog.Any("error", lerr))...)
			return
		}
	}
	_, err = s.DeleteObject(ctx, cur, key, op.DeleteParams{
		UnmodifiedSince: e.Mtime, IfMatch: e.ETag, IfMatchLastModified: e.Mtime, AssertEpoch: st.Epoch, LockDecided: true,
		MarkerOwner: e.Owner, MarkerOwnerDisplayName: e.OwnerDisplayName,
	})
	switch {
	case errors.Is(err, op.ErrPreconditionFailed), errors.Is(err, op.ErrConcurrentModification), errors.Is(err, op.ErrNoSuchKey):
		slog.DebugContext(ctx, "lifecycle skips an object written since its read", append(attrs, slog.Any("error", err))...)
		return
	case err != nil:
		slog.WarnContext(ctx, "lifecycle could not remove an expired object", append(attrs, slog.Any("error", err))...)
		return
	}
	slog.InfoContext(ctx, "lifecycle removed an expired object", attrs...)
	b.p.notifier.Notify(ctx, lifecycle.Notification{
		Bucket: cur.Info.Bucket, Key: key, ETag: st.ETag, Size: st.Size, VersionID: e.Key.Instance,
		Events: []lifecycle.Event{lifecycle.EventExpirationCurrent, lifecycle.EventExpirationDelete},
	})
}

// lcRecheck is the kind of action a recheck precedes, which its logs name.
type lcRecheck int

const (
	lcRecheckRemoval lcRecheck = iota
	lcRecheckTransition
	lcRecheckAbort
)

// recheck is an action's read of the bucket's record again (current), just
// before its delete, rewrite or abort, the action of kind a on key, returning
// the record to act with. A bucket changed since the page's record, or gone,
// skips the action and ends the pass once the rule's pool drains (noteChange),
// as does one whose record could not be read, which is logged as that read's
// failure; recheck then returns nil. The record is read past the cache and after
// the object, so what it says of object lock decides the action
// (op.DeleteParams.LockDecided). An action past it completes whatever
// changes then, at most one a pool slot: RADOS has no condition across the
// record and the object.
func (b *lcBucket) recheck(ctx context.Context, key meta.ObjKey, attrs []any, a lcRecheck) *op.BucketRecord {
	cur, err := b.current(ctx)
	changed := errors.Is(err, errLCChanged) || errors.Is(err, errLCStaleEntry)
	switch {
	case err == nil:
		b.p.at(ctx, lcStepRechecked, key)
		return cur
	case changed && a == lcRecheckAbort:
		slog.WarnContext(ctx, "lifecycle skips an expired multipart upload of a bucket changed during its pass", append(attrs, slog.Any("error", err))...)
	case changed && a == lcRecheckTransition:
		slog.WarnContext(ctx, "lifecycle skips an object due for transition of a bucket changed during its pass", append(attrs, slog.Any("error", err))...)
	case changed:
		slog.WarnContext(ctx, "lifecycle skips an expired object of a bucket changed during its pass", append(attrs, slog.Any("error", err))...)
	case a == lcRecheckAbort:
		slog.WarnContext(ctx, "lifecycle could not read the bucket's record again; the expired multipart upload stays", append(attrs, slog.Any("error", err))...)
	case a == lcRecheckTransition:
		slog.WarnContext(ctx, "lifecycle could not read the bucket's record again; the object due for transition stays", append(attrs, slog.Any("error", err))...)
	default:
		slog.WarnContext(ctx, "lifecycle could not read the bucket's record again; the expired object stays", append(attrs, slog.Any("error", err))...)
	}
	b.noteChange(err)
	return nil
}

// The events of the expirations of delete markers and noncurrent versions,
// named as to_string names them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_notify_event_type.cc#L31-L56 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_notify_event_type.cc#L31-L56 at v20.2.4).
const (
	lcEventExpirationDeleteMarker        lifecycle.Event = "s3:ObjectLifecycle:Expiration:DeleteMarker"
	lcEventExpirationDeleteMarkerCreated lifecycle.Event = "s3:LifecycleExpiration:DeleteMarkerCreated"
	lcEventExpirationNoncurrent          lifecycle.Event = "s3:ObjectLifecycle:Expiration:NonCurrent"
)

// markCurrent is the current expiration of e, the current version of rec, a
// bucket that was ever versioned: a delete marker over e's name, owned by e's
// owner as remove_expired_obj makes it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L601-L658 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L608-L679 at v20.2.4),
// which keeps e as a noncurrent version, or with null, on a suspended
// bucket, the null delete marker, which replaces the null version wherever
// it sits, current or not
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1705-L1734 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1846-L1875 at v20.2.4)
// and keeps any other. It writes the marker once e and the bucket are still
// the ones Decide saw:
//   - the name is read again through its OLH, and a current version that is
//     not e's instance, still as listed (listedAs), or is at another RADOS
//     version than probe read for Decide, is skipped, so a version written
//     since the listing is never hidden;
//   - for the null delete marker the key's OLH head is read too, which holds
//     the null version's data when there is one, and is e when e is the null
//     version; data no list entry of the key is proven to be (nullLinked) may
//     be that of a null write whose link is still to come, and is skipped;
//   - the bucket's record is read again (recheck);
//   - on a bucket with object lock as that record has it, a retention or
//     legal hold on that null version keeps it, and no marker is written
//     (lcLockCheck); a marker over any other version removes nothing and is
//     written;
//   - the marker carries e's ETag as IfMatch, which DeleteObject checks on
//     the version current when it links, atomically on an enabled bucket, and
//     for a version that is not the null version its mtime as read again,
//     which an attr write moves from e's, as IfMatchLastModified, which tells
//     the same bytes written under a versionId since, by a radosgw gateway,
//     to the second. The null version's it would read from the OLH head,
//     which drifts from it.
//     On an enabled bucket it carries the version as read again as Expect,
//     which the marker's condition requires current, by its instance and write
//     tag, when the marker links: a version a PUT wrote since with e's body
//     keeps the marker off, as does an attr write since. It carries no
//     UnmodifiedSince, which remove_expired_obj sends and the class compares
//     with no new marker's entry
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1690-L1701 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1831-L1842 at v20.2.4).
//     The null delete marker carries the OLH head as read as Expect, whose
//     write tag, the null version's, or the one its OLH's first init gave a
//     key without one, its init checks on the OLH head and its replay before
//     it removes the null version's data, so a null write whose head write
//     lands after that read refuses it. An rgw-go null write whose head write
//     landed before it, its link still to come, carries its modification from that
//     head write (nullInit), so the marker's condition waits on it and is
//     evaluated on the write once it links, or the marker answers
//     ConcurrentModification once its wait has passed (nullWriteInFlight):
//     either is a skip. A write whose pending attr is older than
//     olhCondStale when the marker first reads it is not waited on, and
//     another request's replay of the marker's log applies its removal of the
//     null data without the marker's guard (docs/differences.md, "A versioned
//     write whose version a delete removes before its link succeeds"). An
//     UnmodifiedSince the class would compare with the null version's own
//     entry and, finding it no older, write nothing.
//     A failed condition or Expect, or a version gone, is a skip.
//
// Then the notification of radosgw's ObjectExpirationCurrent and
// LifecycleExpirationDelete (docs/differences.md, "Lifecycle removes an object
// only as it was listed" and "Lifecycle expiration on a versioning-suspended
// bucket writes the null delete marker").
func (b *lcBucket) markCurrent(ctx context.Context, rec *op.BucketRecord, rule *lifecycle.Op, probe *lcProbe, d lifecycle.Decision, e op.ObjectEntry, listed lifecycle.State) {
	s, null := b.p.s, d.Effect == lifecycle.EffectNullMarker
	key := meta.ObjKey{Name: e.Key.Name}
	attrs := []any{slog.String("bucket", b.c.entry.Bucket), slog.String("key", key.Name), slog.String("instance", e.Key.Instance)}
	b.p.at(ctx, lcStepDecided, key)
	st, err := s.StatObject(ctx, rec, key)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle could not read an expired object again; it stays", append(attrs, slog.Any("error", err))...)
		return
	}
	same, err := b.listedAs(ctx, rec, &e, st)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle could not read an expired object again; it stays", append(attrs, slog.Any("error", err))...)
		return
	}
	if st.Key.Instance != e.Key.Instance || !same {
		b.leave(&b.unproven, e.Key)
		slog.DebugContext(ctx, "lifecycle skips an object changed since its listing", attrs...)
		return
	}
	if !b.decidesAgain(ctx, rec, rule, probe, d, &e, st, listed) {
		slog.DebugContext(ctx, "lifecycle skips an object its rule no longer expires", attrs...)
		return
	}
	head := st
	if null && e.Key.Instance != "" {
		if head, err = s.readOLHHead(ctx, rec, key); err != nil {
			slog.WarnContext(ctx, "lifecycle could not read the null version the null delete marker replaces; the object stays",
				append(attrs, slog.Any("error", err))...)
			return
		}
		linked, lerr := b.nullLinked(ctx, rec, key.Name, head)
		if lerr != nil {
			slog.WarnContext(ctx, "lifecycle could not read the index entries of the null version the null delete marker replaces; the object stays",
				append(attrs, slog.Any("error", lerr))...)
			return
		}
		if !linked {
			b.leave(&b.withheld, key)
			slog.DebugContext(ctx, "lifecycle writes no null delete marker over a null version a write may still be linking", attrs...)
			return
		}
	}
	b.p.at(ctx, lcStepReread, key)
	cur := b.recheck(ctx, key, attrs, lcRecheckRemoval)
	if cur == nil {
		return
	}
	if null && head.Exists && cur.Info.ObjLockEnabled() {
		if lerr := lcLockCheck(ctx, head, b.w.now()); lerr != nil {
			slog.DebugContext(ctx, "lifecycle keeps a locked null version and writes no null delete marker", append(attrs, slog.Any("error", lerr))...)
			return
		}
	}
	p := op.DeleteParams{IfMatch: e.Indexed.ETag, MarkerOwner: e.Owner, MarkerOwnerDisplayName: e.OwnerDisplayName, Expect: st, LockDecided: true}
	if e.Key.Instance != "" {
		p.IfMatchLastModified = st.Mtime
	}
	if null {
		p.Expect = head
	}
	_, err = s.DeleteObject(ctx, cur, key, p)
	switch {
	case errors.Is(err, op.ErrPreconditionFailed), errors.Is(err, op.ErrConcurrentModification), errors.Is(err, op.ErrNoSuchKey),
		errors.Is(err, errNullWriteInFlight):
		slog.DebugContext(ctx, "lifecycle skips an object written since its read", append(attrs, slog.Any("error", err))...)
		return
	case err != nil:
		slog.WarnContext(ctx, "lifecycle could not write a delete marker over an expired object", append(attrs, slog.Any("error", err))...)
		return
	}
	slog.InfoContext(ctx, "lifecycle wrote a delete marker over an expired object", attrs...)
	b.p.notifier.Notify(ctx, lifecycle.Notification{
		Bucket: cur.Info.Bucket, Key: key, ETag: st.ETag, Size: st.Size, VersionID: e.Key.Instance,
		Events: []lifecycle.Event{lifecycle.EventExpirationCurrent, lifecycle.EventExpirationDelete},
	})
}

// lcAttrDrift bounds how far attr writes move a version's mtime: each stamps
// the head a nanosecond past the mtime it read and completes the instance
// entry with that (SetObjectAttrs), while the list entry keeps the mtime the
// version was linked with.
const lcAttrDrift = time.Millisecond

// attrsMoved reports whether t, a version's mtime, is was but for the attr
// writes made since, which only move it forward.
func attrsMoved(was, t time.Time) bool {
	d := t.Sub(was)
	return d >= 0 && d < lcAttrDrift
}

// listedAs reports whether st, a version that is no delete marker read again
// by its key or through its OLH, is proven to be still e, the version a
// listing gave: the same write of its data, whatever has written its attrs
// since. A version not proven to be is skipped, since a wrong removal is
// final. The proof is of the write the bucket index held for e
// (op.ObjectEntry.Indexed), not of e's own values, which the listing takes
// from the head where the entry has a pending op, so that they may be those
// of a write that has not linked. It asks no clock, since a gateway's may be
// hours off:
//   - The ETag tells other data, and not the same bytes written again, which
//     any gateway does to the null version, and a radosgw gateway to a named
//     one, by a PUT, copy or completion naming its versionId on a suspended
//     bucket (docs/differences.md, "A write's versionId is ignored").
//   - A head that carries the entry's write tag holds the write the entry
//     indexes, wherever its mtime is: every write of the data or the attrs
//     sets a fresh tag, and the removal of a modification's pending attr,
//     which moves the mtime of the OLH head that holds the null version's
//     data, leaves the tag
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7754-L7797 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8417-L8460 at v20.2.4;
//     docs/ceph-upstream-bugs.md, "radosgw's removal of an OLH head's pending
//     attr moves the null version's mtime").
//   - An attr write changes the tag and leaves the list entry as it was. A
//     named version is then told by its head's mtime (attrsMoved), which a
//     write of its data sets to the time it is made.
//   - The null version's head is not: its mtime moves as above, and radosgw's
//     OLH init, replay and repair may set it back to the mtime of the write
//     before (docs/ceph-upstream-bugs.md, "radosgw's OLH init, replay and
//     repair set back the mtime of a null write landing after their read").
//     Its instance entry, read after st, tells it (nullListedAs).
//   - A named version whose entry never held a write linked before that write
//     completed the entry, and is told by the op it linked under
//     (linkedEarly), whose write its instance entry then has, in place of
//     e.Indexed.
//
// So the index is read only for such a version, and for the null version, and
// only where its head's tag is not the listed entry's.
func (b *lcBucket) listedAs(ctx context.Context, rec *op.BucketRecord, e *op.ObjectEntry, st *op.ObjectState) (bool, error) {
	was := &e.Indexed
	if e.Key.Instance != "" && !was.Exists {
		return b.linkedEarly(ctx, rec, e, st)
	}
	if !st.Exists || st.ETag != was.ETag {
		return false, nil
	}
	if carriesTag(st, was.Tag) {
		return true, nil
	}
	if e.Key.Instance != "" {
		return attrsMoved(was.Mtime, st.Mtime), nil
	}
	en, err := b.p.s.nullDataEntry(ctx, rec, meta.ObjKey{Name: e.Key.Name})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return en.VersionedEpoch == e.VersionedEpoch && nullListedAs(was, &en, st), nil
}

// linkedEarly is listedAs for a named version whose list entry never held a
// write: its link copied the instance entry to the list before the write
// completed it, and no completion writes the list entry
// (docs/ceph-upstream-bugs.md, "radosgw links a versioned write whose index
// completion the class refused, leaving its list entry pending until the
// version is removed"). It is still that write where the entry has one op,
// whose tag the head carries, and its instance entry, read after st, at the
// listed versioned_epoch, was completed by it with no op pending since;
// e.Indexed is then that entry's.
//
// No write still in progress passes. Only its own link lists a version first,
// and a later link lists it again, each from the instance entry as it then
// is. An op leaves that entry with the completion that makes it exist, or
// with a cancel, which a write that links does not send, so the one op on an
// entry that does not exist is that of the write that linked
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1066-L1198 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1201-L1329 at v20.2.4).
// The null version has no such proof: the first link of a key put before it
// had versions lists the plain entry too, under the op of a null write whose
// own link is still to come (convert_plain_entry_to_versioned,
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1587-L1634 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1715-L1763 at v20.2.4).
func (b *lcBucket) linkedEarly(ctx context.Context, rec *op.BucketRecord, e *op.ObjectEntry, st *op.ObjectState) (bool, error) {
	if !st.Exists || len(e.Indexed.Pending) != 1 || !carriesTag(st, e.Indexed.Pending[0]) {
		return false, nil
	}
	en, err := b.p.s.getInstanceEntry(ctx, rec, e.Key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	if len(en.PendingMap) > 0 || !carriesTag(st, en.Tag) || en.VersionedEpoch != e.VersionedEpoch || en.Meta.ETag != st.ETag {
		return false, nil
	}
	e.Indexed = indexedWrite(&en)
	return true, nil
}

// nullListedAs reports whether en, the null version's instance entry read
// after its head st, whose write tag is not that of was, the write listed,
// proves st to hold was still. A write of the version's data or attrs puts an
// op on the entry under its tag before it writes the head, and its completion
// takes the op off and leaves the entry that tag and the mtime the write gave
// the head:
//   - An entry with was's tag and no op pending has had no such write since.
//     The head's tag is then one no index op carries: the key's first OLH init
//     gives the head of a plain object a fresh one
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7843-L7851 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8506-L8514 at v20.2.4),
//     as fenceHead does.
//   - An entry with the head's tag was completed by the head's last write, an
//     attr write if it left the mtime was but for attrsMoved.
//
// Any other entry has a write in flight, or one a stopped gateway left, and
// proves nothing.
//
// This rests on every writer of a null version. A write that left its head
// and its instance entry under two tags, or that moved the head's tag with an
// op on the entry it does not complete, would keep the version from lifecycle
// until a link lists it again; one that wrote the head before its op was on
// the entry would have a write in progress pass for the one listed.
func nullListedAs(was *op.IndexedWrite, en *rgw.DirEntry, st *op.ObjectState) bool {
	if en.Tag == was.Tag && len(en.PendingMap) == 0 {
		return true
	}
	return carriesTag(st, en.Tag) && attrsMoved(was.Mtime, en.Meta.Mtime)
}

// carriesTag reports whether st's head carries tag, an index entry's, which
// has no NUL where the head's attr ends in one. No tag tells nothing.
func carriesTag(st *op.ObjectState, tag string) bool {
	return tag != "" && blStr(expectTag(st)) == tag
}

// olhAttrsAlone reports whether head, a key's OLH head, has only the attrs the
// key's OLH init and links set, and so holds no null version's data. It finds
// the data of one without an ETag, which holdsNullData does not. A removal of
// the null version that left another attr on the head would keep the null
// delete marker off the key for good.
func olhAttrsAlone(head *op.ObjectState) bool {
	for name := range head.Attrs {
		if name != meta.AttrIDTag && !strings.HasPrefix(name, meta.AttrOLHPrefix) {
			return false
		}
	}
	return true
}

// nullLinked reports whether head, the OLH head of name read again, is proven
// to hold a null version its key lists, or no null version's data at all: a
// null write whose link is still to come is acknowledged once it has linked,
// and the null delete marker would remove its data. The list entry at the
// epoch of the null version's instance entry says which write is linked, so a
// null version that is stored and unlisted, one a refused removal left
// (relistUnlisted), or that no index entry records, keeps the marker off until
// it is listed.
func (b *lcBucket) nullLinked(ctx context.Context, rec *op.BucketRecord, name string, head *op.ObjectState) (bool, error) {
	if !head.Exists || olhAttrsAlone(head) {
		return true, nil
	}
	key := meta.ObjKey{Name: name}
	en, err := b.p.s.nullDataEntry(ctx, rec, key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	le, ok, err := b.p.s.listEntry(ctx, rec, key, en)
	if err != nil || !ok {
		return false, err
	}
	return b.listedAs(ctx, rec, &op.ObjectEntry{Key: key, VersionedEpoch: le.VersionedEpoch, Indexed: indexedWrite(&le)}, head)
}

// removeVersion removes d.Key, the version e lists of rec, a bucket that was
// ever versioned, by its instance, null for an empty one, as
// remove_expired_obj removes one: a delete marker no entry of its name
// follows, by the current or the delete-marker expiration
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1172-L1186 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1287-L1307 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1192-L1206 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1309-L1329 at v20.2.4),
// and a noncurrent version by the noncurrent expiration
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1242-L1260 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1262-L1281 at v20.2.4),
// once it is still the version listed. Squid's removes no null delete
// marker, whose get_obj_state answers -ENOENT, which remove_expired_obj
// returns before its delete (docs/ceph-upstream-bugs.md, "radosgw's
// lifecycle never removes a null delete marker on Squid"); rgw-go removes it
// on both releases, as Tentacle does:
//   - the version is read again by its key as its removal resolves it
//     (StatForRemoval), so the null delete marker above null data a refused
//     removal kept is read as the marker, and a listed null data version
//     whose entry has become that marker since reads as no data; a delete
//     marker, read so, must still be a marker at e's versioned_epoch, which
//     tells one marker from another, and any other version still as listed
//     (listedAs) and at the RADOS version probe read for Decide; one gone or
//     changed is skipped. A marker's listed mtime is not compared: a listing
//     reports a marker whose index entry carries a pending op with its OLH
//     head's state (checkDiskState, internal/driver/list.go), and a null
//     delete marker takes the pending op of the null entry it replaces,
//     which the writer's completion then clears from the null data key
//     alone, so such a marker would never match its listing
//     (docs/ceph-upstream-bugs.md, "radosgw's listing repair of a null
//     version's list entry overwrites or removes the key's version marker");
//   - what the listing's order said of it is read again (orderHolds): a
//     version the noncurrent expiration removes is still noncurrent, has been
//     since its listing, and has more newer versions than
//     NewerNoncurrentVersions; an expired delete marker has no version below
//     it. The unlink's own op compares the key's OLH entry as read before
//     that answer, so a write or a delete of the key that lands after it, up
//     to the unlink, refuses the removal, which is then decided again from
//     this list's first read, up to lcOrderTries times. The removals of one
//     key wait for each other (lcKeyLocks). When the version became
//     noncurrent is not read again: that was the write of the version listed
//     before it, whether or not that version is still there. Each try
//     decides on the version as that try reads it (decidesAgain);
//   - the bucket's record is read again (recheck);
//   - on a bucket with object lock as that record has it, a retention or
//     legal hold on a version that is no marker keeps it (lcLockCheck); a
//     marker holds no lock, but a null delete marker read above null data
//     the key's OLH head holds, no record of which is marked as existing,
//     is kept by that data's lock, as the marker's removal would clear the
//     data with the head (op.ObjectState.NullData);
//   - the removal carries the version as read again as Expect, which the
//     delete checks before its unlink, a marker's by its versioned_epoch and
//     mtime and any other's by its write tag, and for a version with a head
//     in the replay that removes the head, so a version written since is
//     refused and listed again as it was, to be decided afresh at the next
//     pass. It carries too, for DeleteObject to check on the version's index
//     entry, the ETag the index listed for a version that is no marker as
//     IfMatch, and but for the null version's data the mtime read again,
//     which an attr write completes the entry with, as IfMatchLastModified.
//     The null version's entry and head have each their own, and its write
//     tag tells what an mtime would. It carries no UnmodifiedSince, which
//     remove_expired_obj sends and the removal of a named version does not read
//     (docs/ceph-upstream-bugs.md, "radosgw's versioned delete of a named
//     version ignores unmod_since, which its lifecycle relies on"). A failed
//     condition or Expect, or a version gone, is a skip.
//
// Then the notification of the removal's events (removalEvents).
func (b *lcBucket) removeVersion(ctx context.Context, rec *op.BucketRecord, rule *lifecycle.Op, probe *lcProbe, d lifecycle.Decision, e op.ObjectEntry, listed lifecycle.State) {
	defer b.keys.lock(e.Key)()
	for range lcOrderTries {
		if b.change() != nil || !b.tryRemoveVersion(ctx, rec, rule, probe, d, e, listed) {
			return
		}
	}
	slog.InfoContext(ctx, "lifecycle leaves an expired version whose key other writers keep changing to a later pass",
		slog.String("bucket", b.c.entry.Bucket), slog.String("key", d.Key.Name), slog.String("instance", d.Key.Instance))
}

// tryRemoveVersion is one try of removeVersion, reporting whether the key's
// versions changed under it, so that it has to decide again.
func (b *lcBucket) tryRemoveVersion(ctx context.Context, rec *op.BucketRecord, rule *lifecycle.Op, probe *lcProbe, d lifecycle.Decision, e op.ObjectEntry, listed lifecycle.State) (again bool) {
	s := b.p.s
	key := d.Key
	attrs := []any{slog.String("bucket", b.c.entry.Bucket), slog.String("key", key.Name), slog.String("instance", key.Instance)}
	b.p.at(ctx, lcStepDecided, key)
	st, err := s.StatForRemoval(ctx, rec, key)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle could not read an expired version again; it stays", append(attrs, slog.Any("error", err))...)
		return false
	}
	same := st.DeleteMarker && st.VersionedEpoch == e.VersionedEpoch
	if !e.DeleteMarker {
		if same, err = b.listedAs(ctx, rec, &e, st); err != nil {
			slog.WarnContext(ctx, "lifecycle could not read an expired version again; it stays", append(attrs, slog.Any("error", err))...)
			return false
		}
	}
	if !same {
		b.leave(&b.unproven, e.Key)
		slog.DebugContext(ctx, "lifecycle skips a version changed since its listing", attrs...)
		return false
	}
	if !e.DeleteMarker && !b.decidesAgain(ctx, rec, rule, probe, d, &e, st, listed) {
		slog.DebugContext(ctx, "lifecycle skips a version its rule no longer removes", attrs...)
		return false
	}
	holds, olh, err := b.orderHolds(ctx, rec, rule, d, &e, listed)
	switch {
	case errors.Is(err, errOLHEntryMoved):
		return true
	case errors.Is(err, errNoOLHEntry):
		b.leaveKey(ctx, key, err)
		return false
	case err != nil:
		slog.WarnContext(ctx, "lifecycle could not read an expired version's place among its key's versions again; it stays", append(attrs, slog.Any("error", err))...)
		return false
	case !holds:
		slog.DebugContext(ctx, "lifecycle skips a version whose key's versions changed since its listing", attrs...)
		return false
	}
	b.p.at(ctx, lcStepReread, key)
	cur := b.recheck(ctx, key, attrs, lcRecheckRemoval)
	if cur == nil {
		return false
	}
	locked := st
	if e.DeleteMarker {
		locked = st.NullData
	}
	if locked != nil && cur.Info.ObjLockEnabled() {
		if lerr := lcLockCheck(ctx, locked, b.w.now()); lerr != nil {
			slog.DebugContext(ctx, "lifecycle keeps a locked version, or a null delete marker over locked null data", append(attrs, slog.Any("error", lerr))...)
			return false
		}
	}
	p := op.DeleteParams{IfMatchLastModified: st.Mtime, Expect: st, LockDecided: true}
	if !e.DeleteMarker {
		p.IfMatch = e.Indexed.ETag
		if e.Key.Instance == "" {
			// The head's mtime drifts from the entry's, and attr writes move
			// the entry's from the listed one.
			p.IfMatchLastModified = time.Time{}
		}
	}
	_, err = s.deleteObject(ctx, cur, key, p, olh)
	switch {
	case errors.Is(err, errOLHEntryMoved):
		return true
	case errors.Is(err, op.ErrPreconditionFailed), errors.Is(err, op.ErrConcurrentModification), errors.Is(err, op.ErrNoSuchKey),
		errors.Is(err, errUnlinkContended):
		slog.DebugContext(ctx, "lifecycle skips a version changed since its read", append(attrs, slog.Any("error", err))...)
		return false
	case err != nil:
		slog.WarnContext(ctx, "lifecycle could not remove an expired version", append(attrs, slog.Any("error", err))...)
		return false
	}
	slog.InfoContext(ctx, "lifecycle removed an expired version", attrs...)
	b.p.notifier.Notify(ctx, lifecycle.Notification{
		Bucket: cur.Info.Bucket, Key: key, ETag: st.ETag, Size: st.Size, VersionID: e.Key.Instance,
		Events: b.removalEvents(d.Action),
	})
	return false
}

// removalEvents is the events radosgw publishes for a removal by action: a
// delete marker's expiration's, and the noncurrent expiration's
// ObjectExpirationNoncurrent, which v20.2.4 sends with
// LifecycleExpirationDelete
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1244-L1245 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1264-L1266 at v20.2.4).
func (b *lcBucket) removalEvents(a lifecycle.Action) []lifecycle.Event {
	switch {
	case a != lifecycle.ActionNoncurrentExpiration:
		return []lifecycle.Event{lcEventExpirationDeleteMarker, lcEventExpirationDeleteMarkerCreated}
	case b.p.s.release == denc.Squid:
		return []lifecycle.Event{lcEventExpirationNoncurrent}
	}
	return []lifecycle.Event{lifecycle.EventExpirationDelete, lcEventExpirationNoncurrent}
}

// abortUpload is handle_multipart_expiration's work on e, the listed meta
// object of an upload of rec, under rule: an upload whose meta mtime is rule's
// DaysAfterInitiation old, as obj_has_expired counts it, is aborted as
// AbortMultipartUpload aborts one, through GetUpload and Abort, so under its
// RGWCompleteMultipart lock, which radosgw's worker does not take
// (docs/differences.md, "Lifecycle aborts an expired multipart upload under
// its completion lock"). An upload already gone is NoSuchUpload, logged as
// radosgw logs ERR_NO_SUCH_UPLOAD, and so is one whose parts back its
// object, which Abort leaves (docs/differences.md, "AbortMultipartUpload
// leaves a completed upload's parts alone"). It aborts once the bucket's
// record, read again (recheck), is still the pass's, acting with that
// record, and drops an upload queued before another action found it changed.
// Then the notification of radosgw's ObjectExpirationAbortMPU.
func (b *lcBucket) abortUpload(ctx context.Context, rec *op.BucketRecord, rule *lifecycle.Op, e op.ObjectEntry) {
	s := b.p.s
	if b.change() != nil {
		return
	}
	if !lifecycle.Expired(e.Mtime, rule.MPExpiration, b.w.now(), s.opts.lcDebugInterval, b.w.loc) {
		return
	}
	name, id, ok := meta.ParseMultipartMeta(e.Key.Name)
	attrs := []any{slog.String("bucket", b.c.entry.Bucket), slog.String("meta", e.Key.Name)}
	if !ok || name == "" || id == "" {
		slog.DebugContext(ctx, "lifecycle skips a multipart meta object that names no upload", attrs...)
		return
	}
	key := meta.ObjKey{Name: name}
	b.p.at(ctx, lcStepUpload, key)
	up, err := s.GetUpload(ctx, rec, key, id)
	if err == nil {
		cur := b.recheck(ctx, key, attrs, lcRecheckAbort)
		if cur == nil {
			return
		}
		up.Bucket = cur
		err = s.Abort(ctx, up)
	}
	switch {
	case errors.Is(err, op.ErrNoSuchUpload):
		slog.InfoContext(ctx, "lifecycle found no multipart upload to abort", append(attrs, slog.Any("error", err))...)
		return
	case err != nil:
		slog.WarnContext(ctx, "lifecycle could not abort an expired multipart upload", append(attrs, slog.Any("error", err))...)
		return
	}
	slog.InfoContext(ctx, "lifecycle aborted an expired multipart upload", attrs...)
	b.p.notifier.Notify(ctx, lifecycle.Notification{
		Bucket: up.Bucket.Info.Bucket, Key: e.Key, ETag: e.ETag, Size: e.Size, VersionID: e.Key.Instance,
		Events: []lifecycle.Event{lifecycle.EventExpirationAbortMPU},
	})
}

// lcLockCheck is pass_object_lock_check on st, a version that exists
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L304-L349 at v19.2.7 and v20.2.4):
// objectlock.VerifyDelete at now with neither bypass. A lock attr that does
// not decode keeps the version too, and is logged, as radosgw logs it.
func lcLockCheck(ctx context.Context, st *op.ObjectState, now time.Time) error {
	err := objectlock.VerifyDelete(st.Attrs, now, false, false)
	if err != nil && !errors.Is(err, objectlock.ErrLocked) {
		slog.WarnContext(ctx, "lifecycle keeps a version whose lock attr does not decode",
			slog.String("key", st.Key.Name), slog.String("instance", st.Key.Instance), slog.Any("error", err))
	}
	return err
}

// decidesAgain reports whether rule still decides d of e, listed as listed
// says, on st, the version as read again. What Decide read of it through
// probe may be older than a wait for the key's other removals (lcKeyLocks) or
// a refused try, and a head that has moved since says little by itself: the
// null version's is the key's OLH head, which every link and unlink of the
// key writes. So a head at another RADOS version than the one probe read is
// decided on afresh, at the time of the first decision and with no read more.
// A decision that read nothing of the version stands.
func (b *lcBucket) decidesAgain(ctx context.Context, rec *op.BucketRecord, rule *lifecycle.Op, probe *lcProbe, d lifecycle.Decision, e *op.ObjectEntry, st *op.ObjectState, listed lifecycle.State) bool {
	if epoch, read := probe.epoch(); !read || epoch == st.Epoch {
		return true
	}
	fresh := &lcProbe{s: b.p.s, rec: rec, now: probe.now, read: true, key: d.Key, st: st}
	clock := lifecycle.Clock{Now: probe.now, Debug: b.p.s.opts.lcDebugInterval, Loc: b.w.loc}
	again, err := lifecycle.Decide(ctx, rule, &rec.Info, lcEntry(e), listed, clock, fresh)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle could not decide again on a version written since its decision; it stays", slog.String("bucket", b.c.entry.Bucket),
			slog.String("key", d.Key.Name), slog.String("instance", d.Key.Instance), slog.String("rule", rule.ID), slog.Any("error", err))
	}
	return err == nil && again == d
}

// lcProbe is Decide's Probe for one listed entry of rec: one StatObject of
// the version, made when Decide first asks and kept for its other
// questions, at now.
type lcProbe struct {
	s    *Store
	rec  *op.BucketRecord
	now  time.Time
	read bool
	key  meta.ObjKey
	st   *op.ObjectState
	err  error
}

// epoch is the RADOS version of the version probe read, and whether it read
// one: 0 for a version that did not exist.
func (p *lcProbe) epoch() (uint64, bool) {
	if !p.read || p.st == nil {
		return 0, false
	}
	return p.st.Epoch, true
}

func (p *lcProbe) stat(ctx context.Context, key meta.ObjKey) (*op.ObjectState, error) {
	if !p.read || p.key != key {
		p.read, p.key = true, key
		p.st, p.err = p.s.StatObject(ctx, p.rec, key)
	}
	return p.st, p.err
}

// Size implements lifecycle.Probe: the size uncompressed (ObjectState.OrigSize).
func (p *lcProbe) Size(ctx context.Context, key meta.ObjKey) (uint64, error) {
	st, err := p.stat(ctx, key)
	switch {
	case err != nil:
		return 0, err
	case !st.Exists:
		return 0, nil
	}
	return st.OrigSize(), nil
}

// Tags implements lifecycle.Probe.
func (p *lcProbe) Tags(ctx context.Context, key meta.ObjKey) ([]byte, error) {
	st, err := p.stat(ctx, key)
	if err != nil || !st.Exists {
		return nil, err
	}
	return st.Attrs[tags.Attr], nil
}

// VerifyDelete implements lifecycle.Probe. A read that fails keeps the
// version, as pass_object_lock_check's failed prepare does, and is logged.
func (p *lcProbe) VerifyDelete(ctx context.Context, key meta.ObjKey) error {
	st, err := p.stat(ctx, key)
	if err != nil {
		slog.WarnContext(ctx, "lifecycle keeps a version whose lock it could not read",
			slog.String("key", key.Name), slog.String("instance", key.Instance), slog.Any("error", err))
		return err
	}
	if !st.Exists {
		return nil
	}
	return lcLockCheck(ctx, st, p.now)
}
