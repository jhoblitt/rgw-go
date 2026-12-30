package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// DeleteObject is RGWRados::Object::Delete::delete_obj
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5833-L6127 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6445-L6741 at v20.2.4).
// A bucket whose flags hold BUCKET_VERSIONED, its versioning enabled or
// suspended, takes the versioned branch (deleteVersioned): radosgw tests that
// flag alone
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5850 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6462 at v20.2.4).
//
// Any other takes the unversioned path: one head stat, the conditions, the
// index prepare DEL under a fresh tag, the head's guarded obj_remove under
// full-try, then complete_del, not awaited, the GC enqueue of the old tails,
// synchronous as send_split_chain is
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.cc#L68-L118),
// and the quota adjustment. The conditions are v20.2.4's on both releases,
// and the guard is v19.2.6's on both (docs/differences.md, "Delete conditions
// are Tentacle's, and a delete is guarded, on both releases"). A missing key
// is ErrNoSuchKey. A removal refused for a head that still holds the data
// judged is tried again (deleteUnversioned). One that lost to another write of
// the data is ErrConcurrentModification, which the op answers 204 as radosgw
// does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5302-L5304).
// A head that is the key's OLH head goes to deleteUnderOLH. A nonzero
// p.AssertEpoch goes first on the removal's op, librados's assert_version,
// so the OSD refuses the removal of a head written since the caller read it
// at that version (removeHeadFlagged).
//
// On that path a p.Expect of a version that exists is refused before anything
// is read, and one that found none refuses the removal of any the head holds.
// p.AssertEpoch is refused on the versioned branch. On that branch every
// removal the delete makes, its own replay's, a relist's and its check's,
// shares one backoff deadline (removalDeadline).
func (s *Store) DeleteObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
	return s.deleteObject(ctx, rec, key, p, nil)
}

// deleteObject is DeleteObject; olh, when not nil, is what the removal of a
// version compares (removeVersion).
func (s *Store) deleteObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p op.DeleteParams, olh *rgw.BIEntry) (*op.DeleteObjectResult, error) {
	// An instance that names no version (meta.AliasedInstance) is answered
	// before the versioned branch reads the version's index entry and before
	// the unversioned branch reads a head, so nothing of the key is read or
	// written for it: ErrNoSuchKey, which the op answers 204, as it answers
	// a version that does not exist.
	if meta.AliasedInstance(key.Instance) {
		return nil, fmt.Errorf("%w: %s names no version: its id holds an underscore", op.ErrNoSuchKey, versionName(rec, key))
	}
	if p.Expect != nil && p.Expect.Exists && !rec.Info.Versioned() {
		return nil, fmt.Errorf("%w: a delete's expected state", op.ErrNotImplemented)
	}
	if rec.Info.Versioned() {
		if p.AssertEpoch != 0 {
			return nil, fmt.Errorf("%w: a versioned delete's asserted version", op.ErrNotImplemented)
		}
		return s.deleteVersioned(withRemovalDeadline(ctx), rec, key, p, olh)
	}
	if key.Instance == meta.NullInstance {
		key.Instance = "" // https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5844-L5846
	}
	return s.deleteUnversioned(ctx, rec, key, p)
}

// deleteUnversioned removes key from rec's bucket, whose versioning was never
// set. The head's write tag, which guards the removal, moves without a write of
// data: a write of tags or an ACL, a copy of the object onto itself, a lifecycle
// transition and the first version of the key each give the head a fresh one. So
// a refused removal reads the head again. While that holds the data judged
// (otherData) no write won, and the delete begins again on the head just
// read, its conditions checked anew, up to olhAttempts times, then SlowDown.
//
// A round that begins again is judged on the head it is held to (judgeRound).
//
// A delete its caller holds to a state it read has one round: the caller judges
// that state, and the next, itself.
func (s *Store) deleteUnversioned(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p op.DeleteParams) (*op.DeleteObjectResult, error) {
	st, err := s.readOLHHead(ctx, rec, key)
	if err != nil {
		return nil, err
	}
	for range olhAttempts {
		res, derr := s.deleteHead(ctx, rec, key, st, p)
		if p.AssertEpoch != 0 || p.Expect != nil || !errors.Is(derr, op.ErrConcurrentModification) || errors.Is(derr, op.ErrVersioningSet) {
			return res, derr
		}
		now, err := s.readOLHHead(ctx, rec, key)
		if err != nil {
			return nil, err
		}
		if otherData(st, now) {
			return nil, derr
		}
		if now.Exists && len(now.Attrs[meta.AttrIDTag]) == 0 && !isOLHHead(now) {
			return nil, fmt.Errorf("%w: deleting %s: its head has no write tag to hold another round to", op.ErrSlowDown, versionName(rec, key))
		}
		if rec, err = s.judgeRound(ctx, rec, key, p, now, derr); err != nil {
			return nil, err
		}
		st, p.LockDecided = now, true
	}
	return nil, errDeleteRounds(rec, key)
}

// otherData reports whether now, a key's head, holds data another write put there
// since a delete judged it as was: replacedData, and for the null version of a
// key with versions the ETag too. radosgw's own link of a null version sets the
// head's mtime back to that of the version it replaced
// (docs/ceph-upstream-bugs.md, "radosgw's OLH init, replay and repair set back
// the mtime of a null write landing after their read"), so an equal mtime does
// not show the same data there. A Tentacle cloud restore is the one write that
// changes the ETag of data it keeps, and leaves its status.
func otherData(was, now *op.ObjectState) bool {
	if replacedData(was, now, nil) {
		return true
	}
	_, restored := now.Attrs[meta.AttrRestoreStatus]
	return isOLHHead(now) && holdsNullData(now) && !restored && !bytes.Equal(was.Attrs[meta.AttrETag], now.Attrs[meta.AttrETag])
}

// judgeRound has p judge a later round of a delete of key, the last one refused
// with refusal, and answers the bucket's record for it. st is the version the
// round removes and is held to, nil for none, as read since that refusal
// (op.DeleteParams.Again).
//
// The record is read here, past the cache and so after st: a policy, a
// retention or a legal hold that protects st was written under a record at
// least as new as the one st's last write found, and a write of st after this
// refuses the round. One whose versioning, MFA delete or object lock is not as
// in rec is op.ErrVersioningSet: the caller makes other checks for it.
func (s *Store) judgeRound(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p op.DeleteParams, st *op.ObjectState, refusal error) (*op.BucketRecord, error) {
	if p.Again == nil && !p.Unjudged {
		return nil, fmt.Errorf("%w: deleting %s: nothing judges another round of it: %s", op.ErrSlowDown, versionName(rec, key), refusal.Error())
	}
	now, err := s.GetBucketInstanceUncached(ctx, rec.Info.Bucket)
	if err != nil {
		return nil, fmt.Errorf("reading the bucket of %s again: %w", key.Name, err)
	}
	if !op.SameDeleteRules(now, rec) {
		return nil, fmt.Errorf("deleting %s: %w", versionName(rec, key), op.ErrVersioningSet)
	}
	if !p.Unjudged {
		if err := p.Again(ctx, now, st); err != nil {
			return nil, err
		}
	}
	slog.DebugContext(ctx, "a delete's removal was refused and the data it judged is still there; deleting again",
		slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance), slog.Any("error", refusal))
	return now, nil
}

// errDeleteRounds ends a delete of key whose every round was refused, with
// the version in place.
func errDeleteRounds(rec *op.BucketRecord, key meta.ObjKey) error {
	return fmt.Errorf("%w: deleting %s: other requests changed it under every one of %d rounds", op.ErrSlowDown, versionName(rec, key), olhAttempts)
}

// lockUnchecked reports whether a delete of rec's bucket with p was sent
// without a check of the object lock of the version it removes: rec has no
// object lock, and it may be older than the lock, a cached record whose notify
// was lost or the one a request loaded before (op.DeleteParams.LockDecided).
func lockUnchecked(rec *op.BucketRecord, p op.DeleteParams) bool {
	return !rec.Info.ObjLockEnabled() && !p.LockDecided
}

// errLockUnchecked refuses the delete of what st, a head as read, holds of key
// when it carries a retention or a legal hold, whatever they say: what they
// keep is for the check on the bucket's current record to say.
func errLockUnchecked(rec *op.BucketRecord, key meta.ObjKey, st *op.ObjectState) error {
	if !carriesLock(st) {
		return nil
	}
	return fmt.Errorf("deleting %s: %w", versionName(rec, key), op.ErrLockUnchecked)
}

// carriesLock reports whether st, a head as read, has a retention or a legal
// hold attribute, whatever it says.
func carriesLock(st *op.ObjectState) bool {
	_, retained := st.Attrs[meta.AttrObjectRetention]
	_, held := st.Attrs[meta.AttrObjectLegalHold]
	return retained || held
}

// deleteHead is one round of deleteUnversioned on st, key's head as read.
func (s *Store) deleteHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, st *op.ObjectState, p op.DeleteParams) (*op.DeleteObjectResult, error) {
	unchecked := lockUnchecked(rec, p)
	if unchecked {
		if err := errLockUnchecked(rec, key, st); err != nil {
			return nil, err
		}
	}
	if isOLHHead(st) {
		return s.deleteUnderOLH(ctx, rec, key, st, p)
	}
	if !st.Exists {
		return nil, fmt.Errorf("object %s: %w", key.Name, op.ErrNoSuchKey) // https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5983-L5992
	}
	if p.Expect != nil {
		return nil, errVersionWritten(rec, key)
	}
	w := radosclient.NewWriteOp()
	if p.AssertEpoch != 0 {
		w.AssertVersion(p.AssertEpoch)
	}
	if cerr := s.deleteConditions(w, st, p); cerr != nil {
		return nil, cerr
	}
	// prepare_atomic_modification(removal_op) appends only the guard
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6493-L6513,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6555-L6558);
	// a head without a tag, or with the one get_obj_state_impl fakes for a
	// head with a manifest, is not guarded. A lock written since gives such a
	// head a tag, as every attr write does, so a delete whose lock check is
	// this read's compares the tag's absence.
	switch {
	case st.WriteTag != "":
		w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, st.Attrs[meta.AttrIDTag])
	case unchecked:
		w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, nil)
	}
	if err := s.removeHead(ctx, rec, key, "", st, w, true); err != nil {
		return nil, err
	}
	return &op.DeleteObjectResult{}, nil
}

// errVersionWritten refuses the unversioned delete of a version its caller
// read as none (op.DeleteParams.Expect).
func errVersionWritten(rec *op.BucketRecord, key meta.ObjKey) error {
	return fmt.Errorf("%w: %s was read as none, and holds data", op.ErrConcurrentModification, versionName(rec, key))
}

// deleteUnderOLH is the unversioned path for key, named without a version or
// as null, whose head as read, st, is an OLH head: what a radosgw's write
// naming a versionId leaves on a bucket whose versioning was never enabled
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498 at v20.2.4).
// It removes the null version alone (nullRemoval): the version below becomes
// current, and every named version stays. With no null version there is
// nothing to remove and the delete succeeds, as radosgw's does. radosgw
// removes the head's data and the null version's instance entry, and leaves
// its list entry and the OLH naming it, so the key stays listed and is served
// empty (docs/differences.md, "A DELETE of a key with versions on a bucket
// never versioned removes the null version").
//
// The head may be an OLH head because the bucket's versioning was enabled
// since rec was read, and then the delete must keep what it hides. So the
// bucket's record is read again, past the cache, and one with versioning set
// is op.ErrVersioningSet with nothing written: the caller's checks were made
// for an unversioned delete.
//
// The conditions, p.AssertEpoch and p.Expect among them, are checked on st, as
// radosgw checks them on the head it reads without following the OLH, and the
// data's removal is held to st by its write tag. A null version another delete
// removed meanwhile is a success.
func (s *Store) deleteUnderOLH(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, st *op.ObjectState, p op.DeleteParams) (*op.DeleteObjectResult, error) {
	rec, err := s.GetBucketInstanceUncached(ctx, rec.Info.Bucket)
	if err != nil {
		return nil, fmt.Errorf("reading the bucket of %s again: %w", key.Name, err)
	}
	if rec.Info.Versioned() {
		return nil, fmt.Errorf("deleting %s/%s: %w", rec.Info.Bucket.Name, key.Name, op.ErrVersioningSet)
	}
	if p.AssertEpoch != 0 && p.AssertEpoch != st.Epoch {
		return nil, fmt.Errorf("%w: the head of %s is not at the version asserted", op.ErrConcurrentModification, key.Name)
	}
	if p.Expect != nil && storesNull(st) {
		return nil, errVersionWritten(rec, key)
	}
	if cerr := s.deleteConditions(radosclient.NewWriteOp(), st, p); cerr != nil {
		return nil, cerr
	}
	if err := s.removeNull(ctx, rec, key, st, p.AssertEpoch); err != nil {
		return nil, err
	}
	return &op.DeleteObjectResult{}, nil
}

// removeHead is what delete_obj's unversioned path does once its checks are
// in w
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5917-L5986;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6673-L6740):
// the index prepare DEL under a fresh tag on the shard hashName names, or
// the key's own when it is empty, the head's obj_remove after w's checks
// under full-try, then complete_del, not awaited, the GC enqueue of the old
// tails and, when counted, the quota adjustment; a removal that failed
// otherwise than by timing out cancels the prepare. st is the head as read.
// The removal runs to its end whatever the client does.
func (s *Store) removeHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, hashName string, st *op.ObjectState, w *radosclient.WriteOp, counted bool) error {
	return s.removeHeadFlagged(ctx, rec, key, hashName, st, w, counted, headRemoval{})
}

// headRemoval is how removeHeadFlagged changes the index: with bilogFlags,
// the RGWBILogFlags delete_obj's caller gives it, with the removal's
// completion awaited when await is set, or else sent without waiting, and
// with cmps, the index entries its prepare compares (indexOp.prepareCmps),
// whose refusal answers errRemovalEntryMoved with nothing removed. finish,
// when set, closes the prepared index op at the removal's version in the
// completion's place, and its error is the removal's. olhInfo, when set,
// is the olh.info the head is left with.
type headRemoval struct {
	finish     func(ctx context.Context, x *indexOp, ver rgw.EntryVer) error
	bilogFlags uint16
	await      bool
	cmps       []rgw.BIEntry
	olhInfo    []byte
}

// headKeptAttrs is the attr prefixes a removal or a reset of key's head
// keeps: remove_rgw_head_obj's user.rgw.olh., the key's OLH, for the head of
// a key without an instance, which is its OLH head once the key is versioned
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5798-L5803 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6410-L6415 at v20.2.4),
// and none for a version's own head, which no OLH lives on: obj_remove keeps
// nothing then, where radosgw's keeps OLH attrs a copy of a null version left
// on it and the head stays behind as an empty version (docs/differences.md,
// "A version's head is removed whole").
func headKeptAttrs(key meta.ObjKey) []string {
	if key.Instance == "" || key.Instance == meta.NullInstance {
		return []string{meta.AttrOLHPrefix}
	}
	return nil
}

// removeHeadFlagged is removeHead whose index change goes as how says. An
// awaited completion that fails is logged and the removal goes on, as
// radosgw's handle_completion drops a failed one
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L1011-L1017 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L1052-L1058 at v20.2.4).
func (s *Store) removeHeadFlagged(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, hashName string, st *op.ObjectState, w *radosclient.WriteOp, counted bool, how headRemoval) error {
	ref, err := s.headRef(ctx, rec, key)
	if err != nil {
		return err
	}
	// A remove abandoned to a canceled context could land after its index
	// change was canceled, leaving an entry no listing checks again.
	ctx = context.WithoutCancel(ctx)
	// The removal never sets state->write_tag, so the prepare takes
	// UpdateIndex::prepare's random tag
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L7087-L7093).
	x := s.newIndexOp(rec, key, "")
	x.hashName = hashName
	x.bilogFlags = how.bilogFlags
	x.prepareCmps = how.cmps
	if err = x.prepare(ctx, rgw.OpDel); err != nil {
		if len(how.cmps) > 0 && errors.Is(err, radosclient.ErrCanceled) {
			return fmt.Errorf("preparing the removal of %s: %w: %w", key.Name, errRemovalEntryMoved, err)
		}
		return op.FromRADOS(err, op.ScopeObject)
	}
	rgw.ObjRemove(w, headKeptAttrs(key), s.release)
	if how.olhInfo != nil {
		w.SetXattr(meta.AttrOLHInfo, how.olhInfo)
	}
	// Every way on from the head op waits for the read: x is the read's until
	// it ends, and no op outlives the removal.
	var read sync.WaitGroup
	if how.await && key.Instance == "" {
		read.Go(func() { x.readBack(ctx) })
	}
	sent := time.Now()
	epoch, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagFullTry)
	read.Wait()
	x.headSent, x.foundNothing = sent, errors.Is(err, radosclient.ErrNotFound)
	var finishErr error
	switch {
	case errors.Is(err, radosclient.ErrTimedOut):
		// "rgw can't determine whether or not the delete succeeded": the
		// pending entry stays for a listing's check_disk_state
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5951-L5954).
		return op.FromRADOS(err, op.ScopeObject)
	case err == nil || errors.Is(err, radosclient.ErrNotFound):
		// A removal that found the head gone completes at the version its
		// ENOENT reply carries, as delete_obj does
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6082-L6101 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6697-L6715 at v20.2.4):
		// at or above the version of the removal that took it, so a late
		// completion of a write of the same head is stale and cancels. At 0
		// the class would apply that completion and make the instance entry
		// again with no head.
		ver := rgw.EntryVer{Pool: ref.pool.ID(), Epoch: epoch}
		switch {
		case how.finish != nil: // once the tails are gone, which a finish that fails must not leak
		case !how.await:
			x.completeDel(ver, st.Mtime)
		default:
			cerr := x.completeDelSync(ctx, ver, st.Mtime)
			if cerr == nil {
				break
			}
			slog.WarnContext(ctx, "bucket index completion failed for a removed version; its index entry stays, counted in the bucket's stats, and keeps the bucket from an S3 delete until the admin bucket removal with purge-objects removes it with the bucket",
				slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance),
				slog.Int("op", int(rgw.OpDel)), slog.Any("error", cerr))
		}
		if st.Manifest != nil {
			s.completeAtomicModification(ctx, rec, key, st)
		}
		if how.finish != nil {
			finishErr = how.finish(ctx, x, ver)
		}
	default:
		x.cancel() // https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5968-L5972
		if e := errno(err); versionAsserted(w) && (e == syscall.ERANGE || e == syscall.EOVERFLOW) {
			return fmt.Errorf("%w: the head of %s is not at the version asserted: %w", op.ErrConcurrentModification, key.Name, err)
		}
		return op.FromRADOS(err, op.ScopeObject)
	}
	if !counted {
		return finishErr
	}
	// radosgw adjusts only once complete_del has also succeeded (r is
	// overwritten by it,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5958-L5986);
	// rgw-go's completion is not awaited on every path, so the adjustment
	// follows the removal itself.
	accounted := st.Size
	if st.Compression != nil {
		accounted = st.Compression.OrigSize
	}
	if err := s.AdjustStats(ctx, rec, rec.Info.Owner, -1, 0, int64(accounted)); err != nil { //nolint:gosec // object sizes are far below 2^63
		slog.WarnContext(ctx, "quota cache adjustment failed", slog.String("bucket", rec.Info.Bucket.Name), slog.Any("error", err))
	}
	return finishErr
}

// versionAsserted reports whether w asserts the head's version, whose
// mismatch the OSD answers ERANGE for a head written since and EOVERFLOW for
// one at a lower version, an absent head's 0 included
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L6460-L6473 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L6529-L6542 at v20.2.4).
func versionAsserted(w *radosclient.WriteOp) bool {
	return slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool {
		_, ok := st.(*radosclient.AssertVersionStep)
		return ok
	})
}

// deleteObjIndex is RGWRados::delete_obj_index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6033-L6050;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6787-L6804):
// complete_del on an UpdateIndex that was never prepared, so with an empty
// tag, pool -1 and epoch 0, on the shard the key's own name hashes to, and
// not awaited. The index op is built here because newIndexOp substitutes a
// random tag for an empty one, as UpdateIndex::prepare does, and cls_rgw
// refuses a tag the entry's pending map does not hold
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw.cc#L1066-L1072).
// A multipart part's, which a listing's sweep sends, joins no wait set
// (indexOp.unraced): no OLH links a namespaced entry, and the other index
// ops on a part's entry find its shard from the upload's name
// (indexOp.hashName), so the only OLH call that shares its name is one on an
// object so named, whose entries it never touches.
func (s *Store) deleteObjIndex(rec *op.BucketRecord, key meta.ObjKey, mtime time.Time) {
	x := &indexOp{
		s:       s,
		rec:     rec,
		obj:     meta.Obj{Bucket: rec.Info.Bucket, Key: key},
		unraced: key.NS == meta.NSMultipart,
	}
	x.completeDel(rgw.EntryVer{Pool: -1, Epoch: 0}, mtime)
}

// deleteConditions checks a delete's conditions against st and appends the
// checks the OSD repeats, in radosgw's order: x-amz-delete-if-unmodified-since
// first, on both releases
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5860-L5875 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6609-L6624 at v20.2.4),
// then v20.2.4's check_preconditions and its obj_check_mtime for
// x-amz-if-match-last-modified-time (v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6663-L6671,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7260-L7329).
// Times compare in whole seconds: high_precision_time is set only for a system
// request (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5283),
// which serves multisite.
func (s *Store) deleteConditions(w *radosclient.WriteOp, st *op.ObjectState, p op.DeleteParams) error {
	if !p.UnmodifiedSince.IsZero() {
		if st.Mtime.Truncate(time.Second).After(p.UnmodifiedSince.Truncate(time.Second)) {
			return op.ErrPreconditionFailed
		}
		rgw.ObjCheckMtime(w, p.UnmodifiedSince, rgw.MtimeLE, false, s.release)
	}
	if err := s.checkDeletePreconditions(st, p); err != nil {
		return err
	}
	if !p.IfMatchLastModified.IsZero() {
		rgw.ObjCheckMtime(w, p.IfMatchLastModified, rgw.MtimeEQ, false, s.release)
	}
	return nil
}

// checkDeletePreconditions is check_preconditions as a delete calls it, on
// st: x-amz-if-match-size, then x-amz-if-match-last-modified-time in whole
// seconds, then If-Match
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6646-L6715 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7260-L7329 at v20.2.4).
func (s *Store) checkDeletePreconditions(st *op.ObjectState, p op.DeleteParams) error {
	if p.IfMatchSize != nil && *p.IfMatchSize != st.Size {
		return op.ErrPreconditionFailed
	}
	if !p.IfMatchLastModified.IsZero() && !st.Mtime.Truncate(time.Second).Equal(p.IfMatchLastModified.Truncate(time.Second)) {
		return op.ErrPreconditionFailed
	}
	return s.checkPreconditions(st, p.IfMatch, "")
}
