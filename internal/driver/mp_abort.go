package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// AbortMultipartUpload is RGWAbortMultipart::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6614-L6650 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7538-L7574 at v20.2.4)
// over RadosMultipartUpload::abort
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3151-L3263 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3995-L4107 at v20.2.4).

// Abort implements op.MultipartStore as AbortMultipartUpload aborts an
// upload:
//   - the RGWCompleteMultipart lock on the meta object (lockMeta), under a
//     cookie of this abort's own (newLockCookie), whose errors FromRADOS
//     maps: ENOENT NoSuchUpload, any other holder (EBUSY) 503;
//   - then up to maxMetaDeleteRetries rounds, each reading the meta object
//     and the key's head (abortRound). A round whose meta object removal
//     meets a racing part's version, ECANCELED, starts again, and the last
//     ECANCELED answers 409 ConcurrentModification;
//   - the unlock RGWAbortMultipart::execute sends afterwards, under the same
//     cookie, which meets a removed object and is ignored.
//
// Unlike radosgw, which queues the parts for the GC before it removes the
// meta object, rgw-go queues them only once the meta object is gone, so an
// abort that fails or is canceled leaves an upload that can still be
// completed or aborted over intact parts, and a crash between the two leaks
// the parts instead (docs/differences.md, "AbortMultipartUpload removes the
// upload before it frees the parts"). Once the lock is taken the abort runs
// to its end whatever the client does.
func (s *Store) Abort(ctx context.Context, up *op.Upload) error {
	ref, err := s.metaRef(ctx, up.Bucket, up.Key, up.ID)
	if err != nil {
		return err
	}
	// Taken before the lock request, so the OSD starts the lock's term no
	// earlier than this.
	lockedAt := s.now()
	cookie := newLockCookie()
	first, err := s.lockMeta(ctx, ref, cookie)
	if err != nil {
		return fmt.Errorf("locking upload %s: %w", up.ID, op.FromRADOS(err, op.ScopeUpload))
	}
	ctx = context.WithoutCancel(ctx)
	defer s.unlockMeta(ctx, ref, cookie)
	a := abortState{lockedAt: lockedAt, cookie: cookie, first: first, search: earlierSearch{until: lockedAt.Add(s.earlierBudget())}}
	for attempt := range maxMetaDeleteRetries {
		err := s.abortRound(ctx, up, ref, &a)
		if !errors.Is(err, radosclient.ErrCanceled) {
			return err
		}
		if attempt < maxMetaDeleteRetries-1 {
			slog.DebugContext(ctx, "multipart meta object removal canceled by a racing part; retrying", slog.String("upload", up.ID))
		}
	}
	return fmt.Errorf("removing the meta object of upload %s: %w", up.ID, op.FromRADOS(radosclient.ErrCanceled, op.ScopeUpload))
}

// abortState is what abort carries from one round to the next: when it
// asked for its lock and the cookie it holds it under, and the parts'
// accounted size and the prefixes it was counted for, processed_prefixes,
// so a part counted in an earlier round is not counted again, as abort's
// `continue` skips it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3195-L3201,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3218).
//
// first is lockMeta's: no completion of the upload was ever begun. unlinked is
// the head of the version a round removed because no link of it landed, whose
// objects are still to be freed. search is what its rounds found of the parts'
// earlier uploads.
type abortState struct {
	lockedAt  time.Time
	first     bool
	cookie    string
	counted   partCleanup
	accounted uint64
	unlinked  *op.ObjectState
	search    earlierSearch
}

// maxAbortMargin caps abortMargin.
const maxAbortMargin = 30 * time.Second

// abortMargin is how much of the lock's term an abort keeps in hand for the
// meta object's removal: the removal is sent only while at least this much
// of the term remains, and its reply is awaited no longer. Neither makes the
// removal safe, which is the cookie's assertion on the OSD: they answer 503
// early rather than send an op that is likely to be refused, and bound the
// wait. 30 seconds is far beyond a healthy write's latency; a quarter of the
// term keeps a short rgw_mp_lock_max_time usable.
func (s *Store) abortMargin() time.Duration {
	return min(maxAbortMargin, s.mp.lockMaxTime/4)
}

// lockTermLeft answers 503 when less than abortMargin of the lock's term,
// counted from a.lockedAt, remains. A term of zero never lapses.
func (s *Store) lockTermLeft(up *op.Upload, a *abortState) error {
	if s.mp.lockMaxTime <= 0 {
		return nil
	}
	if elapsed := s.now().Sub(a.lockedAt); elapsed >= s.mp.lockMaxTime-s.abortMargin() {
		return fmt.Errorf("%w: the lock on upload %s was taken %s ago and may lapse before the abort ends",
			op.ErrServiceUnavailable, up.ID, elapsed)
	}
	return nil
}

// count adds part p's accounted size unless an earlier round counted its
// current upload. A part without a manifest is counted every round, as
// radosgw's branch for it never reaches the `continue`.
func (a *abortState) count(p meta.UploadPartInfo) {
	if !partManifestEmpty(p.Manifest) && p.Manifest.Prefix != "" && a.counted.seen(p.Num, p.Manifest.Prefix) {
		return
	}
	a.accounted += p.AccountedSize
}

// abortRound is one round of abort. It reads the meta object, whose ENOENT
// is NoSuchUpload, and then:
//   - when the meta object carries a completion record whose head
//     (recordedHead), the version the record names, current or not, is a
//     completed object (recordedCompleted), the upload was completed and its
//     parts are that version's: the meta object
//     is removed, as ceph/ceph#72103's abort does
//     (https://github.com/ceph/ceph/blob/2c1db8239cc/src/rgw/driver/rados/rgw_sal_rados.cc#L4236-L4263
//     at its head 2c1db8239cc), with every part's index entry and the objects
//     no stored version names, which the PR leaves (standingCleanup). A
//     version no link of which landed is removed first, its parts kept, and
//     the abort goes on (otherVersions). For a named version that judgement
//     rests on its index entries, not on the head's write tag, which a
//     reader's fence of the version (fenceHead) or an attribute write of it
//     moves: a fence writes no index op at all, and an attribute write
//     rewrites the instance entry's tag but not the list entry its link wrote,
//     which recordedCompleted judges by instead. Before this the moved tag
//     sent the abort past the whole branch, and it then retired the parts of a
//     head no listing names, leaving that head and its instance entry with
//     nothing to reclaim them. A version with no instance entry left has no
//     tag evidence of any kind, and its removal rests on the record naming an
//     instance only that completion chose;
//   - otherwise, unless no completion ever locked the upload, when a stored
//     version of the key, listed or not (uploadVersion, otherVersions), names
//     an object of the upload, an earlier completion left its meta object
//     behind without a record (tracker #80896): NoSuchUpload, with nothing
//     changed, where v19.2.6 and v20.2.4 queue the object's parts for the GC;
//   - otherwise the current and past uploads of every part the meta object
//     registers, whatever its number, are retired: their index entries with
//     the meta object's removal, under the version read, and once the meta
//     object is gone their stripes, heads included, to the GC under the upload
//     id in one chain, synchronously. A part without a manifest, which only a
//     gateway older than Hammer wrote, has no objects to name; it is logged
//     and skipped, and its head's entry under the upload's own prefix is
//     retired.
//
// The removal asserts the abort's own hold of the lock, so the OSD refuses
// it once that hold lapsed, and keeps every entry when it fails
// (metaDelete.abort); it is sent only while abortMargin of the lock's term
// remains (lockTermLeft), and one whose reply is not in within abortMargin,
// or that timed out, may yet land, and queues nothing.
func (s *Store) abortRound(ctx context.Context, up *op.Upload, ref mpRef, a *abortState) error {
	ms, err := s.readMeta(ctx, up.Bucket, ref)
	if err != nil {
		return err
	}
	d := metaDelete{rec: up.Bucket, key: up.Key, ref: ref, version: ms.version, mtime: ms.mtime, abort: true, cookie: a.cookie}
	if s.mp.lockMaxTime > 0 {
		d.deadline = s.abortMargin()
	}
	tag, recorded := ms.attrs[attrMPCompletionTag]
	if recorded {
		if up, err = s.freshUpload(ctx, up); err != nil {
			return err
		}
		d.rec = up.Bucket
		head, herr := s.recordedHead(ctx, up.Bucket, up.Key, ms.attrs)
		if herr != nil {
			return herr
		}
		if head.Exists {
			completed, cerr := s.recordedCompleted(ctx, up, ref, head, tag, a)
			if cerr != nil {
				return cerr
			}
			if completed {
				cleanup, rerr := s.standingCleanup(ctx, up, ref, head, tag, false, &a.search)
				if rerr != nil {
					return rerr
				}
				if lerr := s.lockTermLeft(up, a); lerr != nil {
					return lerr
				}
				if isNullVersion(head.Key) {
					// The completion may have stalled before it looked at its lock
					// again. A version was linked, which it does only after that.
					if terr := s.takeOverHead(ctx, head, tag); terr != nil {
						return fmt.Errorf("aborting upload %s: %w", up.ID, terr)
					}
				}
				slog.InfoContext(ctx, "removing a completed upload; its parts stay the object's", slog.String("upload", up.ID))
				d.removeObjs, d.accounted = cleanup.removeObjs, ms.size
				if isNullVersion(head.Key) {
					// One that rests on the parts' first reference keeps it.
					owns, oerr := s.ownsParts(ctx, head, map[string]map[string]bool{})
					if oerr != nil {
						return oerr
					}
					if !owns {
						return s.retireAborted(ctx, up, d, &cleanup)
					}
				}
				reg, lerr := s.listAllParts(ctx, ref, up.ID)
				if lerr != nil {
					return lerr
				}
				sole, serr := s.besideStored(ctx, up, head, uploadPrefixes(up.Key.Name, up.ID, reg.all()))
				switch {
				case errors.Is(serr, errWriteUnderway):
					return fmt.Errorf("%w: aborting upload %s: %v", op.ErrServiceUnavailable, up.ID, serr) //nolint:errorlint // the cause must not answer for the abort
				case errors.Is(serr, errPartGone):
					slog.WarnContext(ctx, "aborting a completed upload whose version lacks a part", slog.String("upload", up.ID), slog.Any("error", serr))
				case serr != nil:
					return serr
				}
				if rerr = s.retireAborted(ctx, up, d, &cleanup); rerr == nil && sole {
					s.dropFirstRef(ctx, up, head.Manifest)
				}
				return rerr
			}
		}
	}
	reg, err := s.listAllParts(ctx, ref, up.ID)
	if err != nil {
		return err
	}
	parts := reg.all()
	var (
		named *op.ObjectState
		freed []rgw.GCObj
		kept  map[string]bool
	)
	switch {
	case recorded && !isNullVersion(recordedKey(up.Key, ms.attrs)):
		named, freed, kept, err = s.otherVersions(ctx, up, tag, parts, a.unlinked)
	case !a.first:
		named, err = s.uploadVersion(ctx, up, parts)
	}
	if err != nil {
		return err
	}
	if named != nil {
		slog.WarnContext(ctx, "not aborting an upload whose parts a version of the key names",
			slog.String("upload", up.ID), slog.String("key", up.Key.Name), slog.String("instance", named.Key.Instance))
		if len(freed) > 0 {
			// Not under the version's tag, whose put counts once (recordedCompleted).
			s.enqueueGC(ctx, freed, up.ID)
		}
		return fmt.Errorf("%w: %w: upload %s was completed as %s", op.ErrNoSuchUpload, errUploadStands, up.ID, versionName(up.Bucket, named.Key))
	}
	var bare []rgw.ObjKey
	parts = slices.DeleteFunc(parts, func(p meta.UploadPartInfo) bool {
		a.count(p)
		if !partManifestEmpty(p.Manifest) {
			return false
		}
		slog.WarnContext(ctx, "skipping a multipart part without a manifest on abort",
			slog.String("upload", up.ID), slog.Uint64("part", uint64(p.Num)))
		head := meta.ObjKey{Name: meta.MultipartPartName(meta.MultipartPrefix(up.Key.Name, up.ID), p.Num), NS: meta.NSMultipart}
		bare = append(bare, rgw.ObjKey{Name: head.IndexKeyName()})
		return true
	})
	cleanup, err := s.retainedCleanup(ctx, up.ID, parts, namedParts{prefixes: kept}, &a.search)
	if err != nil {
		return err
	}
	d.removeObjs, d.accounted = slices.Concat(cleanup.removeObjs, bare), a.accounted
	if err := s.lockTermLeft(up, a); err != nil {
		return err
	}
	if recorded && isNullVersion(recordedKey(up.Key, ms.attrs)) {
		cleanup.tag = string(tag)
	}
	return s.retireAborted(ctx, up, d, &cleanup)
}

// otherVersions is what an abort of up, whose completion recorded a version
// that is not or no longer stored under tag, finds of the key's versions, up
// being freshUpload's and parts what up registers:
//   - named, one that names an object of up, or nil. A radosgw knows no
//     record, so it completes the upload again, into a version of its own over
//     the same parts;
//   - freed, while named stands, the objects of unlinked, the version this
//     abort removed, if any, that the abort may free: none that a stored version
//     names. The upload stands too, and a later completion takes the parts it
//     registers now, so none of theirs either, nor any under the upload's own
//     prefix, the only one a part sent later can be written under again;
//   - kept, the prefixes under which the abort must free nothing: every one of
//     up where the index cannot tell what a version may come to name
//     (readKeyVersions), and freed is then empty.
//
// It is read once unlinked is gone, which so counts for nothing, and before
// anything is freed. When none names the upload its objects are freed only
// once the meta object is gone, by an op that asserts the abort's lock, so no
// completion comes between the two.
func (s *Store) otherVersions(ctx context.Context, up *op.Upload, tag []byte, parts []meta.UploadPartInfo, unlinked *op.ObjectState,
) (named *op.ObjectState, freed []rgw.GCObj, kept map[string]bool, err error) {
	versions, err := s.readKeyVersions(ctx, up, strings.TrimSuffix(string(tag), "\x00"))
	if err != nil {
		return nil, nil, nil, err
	}
	prefixes := uploadPrefixes(up.Key.Name, up.ID, parts)
	named = versions.naming(prefixes)
	if !versions.all {
		slog.WarnContext(ctx, "keeping the parts of an upload that a write underway may name", slog.String("upload", up.ID))
		return named, nil, prefixes, nil
	}
	if named == nil || unlinked == nil || unlinked.Manifest == nil {
		return named, nil, nil, nil
	}
	spared := versions.prefixes()
	spared[meta.MultipartPrefix(up.Key.Name, up.ID)] = true
	for i := range parts {
		spared[parts[i].Manifest.Prefix] = true
	}
	freed, err = s.gcChainWithout(unlinked.Manifest, up.Bucket.Info.PlacementRule, func(st *meta.Stripe) bool {
		return spared[partPrefix(st.Obj.Key.Name)]
	})
	if err != nil {
		return nil, nil, nil, fmt.Errorf("%w: walking the manifest of %s: %w", op.ErrUnknown, versionName(up.Bucket, unlinked.Key), err)
	}
	return named, freed, nil, nil
}

// retireAborted is the end of an abort round: d, the meta object's removal
// with the retired parts' entries, and, once it is gone, their objects, those
// cleanup retired, to the GC.
func (s *Store) retireAborted(ctx context.Context, up *op.Upload, d metaDelete, cleanup *partCleanup) error {
	if err := s.deleteMeta(ctx, d); err != nil {
		logUnanswered(ctx, up, cleanup, err)
		return abortErr(up, err)
	}
	if cleanup.tag != "" {
		s.enqueueGCWhile(ctx, s.retired(ctx, cleanup), cleanup.tag, uploadGone)
	}
	s.queueRetired(ctx, up, cleanup, uploadGone)
	return nil
}

// recordedCompleted reports whether head, the head a completion record of up
// names, is a completed object, which keeps the upload's parts: an
// unversioned head, the null version, whose head is its key's OLH head and is
// left as a failed write leaves it, or a version a link of which landed
// (recordedLinkState). A version whose instance entry is not the recorded
// tag's is judged again by the head's live tag and the data of the list entry
// at its epoch, as a completion that finds no record judges the version it
// finds (byData), since an attr write of the object moves the head's idtag and
// that entry's tag together; one whose entry is neither tag's is refused, with
// nothing removed. A version no link of which landed,
// which a retry answered 500 or 412 for, is removed, its instance entry
// before its head (removeUnlinkedRecorded), and false lets the abort go on
// with the upload and that version's objects, a.unlinked's, which another
// version may name too (otherVersions), but only once no link of it can still
// land (linkSettled), and only while abortMargin of the abort's lock term
// remains (lockTermLeft) and the OSD confirms the abort's hold
// (assertAbortLock), both checked just before the removal. Otherwise, or
// when the instance entry is another write's, or a link of the version or
// another op on it meets the removal, it is InternalError, or the term's
// ServiceUnavailable, with nothing changed.
func (s *Store) recordedCompleted(ctx context.Context, up *op.Upload, ref mpRef, head *op.ObjectState, tag []byte, a *abortState) (bool, error) {
	if isNullVersion(head.Key) {
		// The null version's head is its key's own, which every later null
		// write and every attr write of the key writes, so its write tag is
		// the only thing that says whether it still holds this completion's:
		// one that moved leaves the parts to the abort, which refuses while a
		// version of the key still names them (uploadVersion).
		return bytes.Equal(head.Attrs[meta.AttrIDTag], tag), nil
	}
	rec := up.Bucket
	settled, err := s.linkSettled(ctx, rec, head.Key)
	if err != nil {
		return false, err
	}
	rl, err := s.recordedLinkState(ctx, rec, head, tag, byTag)
	if err != nil {
		return false, err
	}
	if rl.found && !rl.ours {
		// An attr write of the version completes its instance entry under a
		// fresh tag and writes the head's idtag from that tag in one op
		// (SetObjectAttrs), so an entry that is not the recorded tag's says
		// nothing about who wrote the version: the head's own tag does, and
		// the list entry keeps the data its link wrote. Judge it as a
		// completion that finds no record links the version it finds, by that
		// tag and the list entry's data (completeLocked's link of cur,
		// linkRecorded with byData), or an ordinary PutObjectAcl of a
		// completed object would leave its upload no exit at all.
		//
		// Not as replayRecorded judges it, which is the asymmetry this rests
		// on: the recorded tag decides whether a replay may answer success,
		// and a replay of a head that no longer carries it refuses for good,
		// because that head is all that says this completion wrote the
		// object, and for the null version it is the key's own head, which
		// every later write of the key replaces in place: a replay trusting
		// the live tag would answer success for another write's bytes and
		// retire this upload's parts as its. What the abort may
		// retire is said by the version's index entries, which that write
		// does not forge, so the abort judges by the live tag where a replay
		// may not.
		if rl, err = s.recordedLinkState(ctx, rec, head, head.Attrs[meta.AttrIDTag], byData); err != nil {
			return false, err
		}
	}
	switch {
	case rl.linked:
		return true, nil
	case rl.found && !rl.ours:
		return false, fmt.Errorf("%w: aborting upload %s, whose recorded %s has another write's index entry",
			op.ErrInternalError, up.ID, versionName(rec, rl.key))
	case !settled:
		return false, fmt.Errorf("%w: aborting upload %s: a link of its recorded %s may still land",
			op.ErrInternalError, up.ID, versionName(rec, rl.key))
	}
	if terr := s.lockTermLeft(up, a); terr != nil {
		return false, terr
	}
	if aerr := s.assertAbortLock(ctx, up, ref, a.cookie); aerr != nil {
		return false, aerr
	}
	slog.InfoContext(ctx, "removing the version a recorded multipart completion wrote and never linked",
		slog.String("upload", up.ID), slog.String("instance", rl.key.Instance))
	if err := s.removeUnlinkedRecorded(ctx, rec, head, rl, storedSize(head)); err != nil {
		if errors.Is(err, errNotRemovable) {
			return false, fmt.Errorf("%w: aborting upload %s: removing its unlinked %s: %w",
				op.ErrInternalError, up.ID, versionName(rec, rl.key), err)
		}
		return false, err
	}
	// A retry may have given it references of its own.
	s.putRef(ctx, up, head.Manifest, rgwBlStr([]byte(gcTag(head)))+"\x00")
	a.unlinked = head
	return false, nil
}

// recordedCompletionHeld reports whether a completion of an upload of key
// recorded st, key's head as its caller read it, the OLH head for the null
// version. It answers for the null version alone, and false for a named one,
// whose head no later write of the key replaces and whose abort reclaims it by
// the version's index entries after a fence (recordedCompleted, fenceHead).
// The answer is st's alone: a completion may land its head while the uploads
// are walked, so the caller fences under st's tag (clearStaleRemovals).
//
// A reader of a record must not fence such a head (clearStaleRemovals): the
// write tag a completion froze on its meta object is the only thing that says
// the completion took effect for the null version, whose head is the key's
// own, so a fresh write tag there leaves the upload with no retry, which
// answers NoSuchUpload, and no abort, which refuses while a version of the
// key names its parts (replayRecorded, uploadVersion). The fence is deferred
// instead, until the upload's abort has removed the meta object or another
// write of the null version has replaced the head's tag; a head another
// completion wrote is judged by that completion's own record.
//
// It asks the head's own question rather than inferring which upload wrote it:
// the key's uploads are listed and each meta object read, and a completion
// record carrying st's write tag holds the fence. The head's manifest cannot
// be inverted to the upload: a part sent again is written under
// MultipartPrefix(key, a fresh 32-character random) rather than the
// upload's id (streamPart), and for a one-part upload that prefix becomes the
// completed head's whole prefix (meta.Manifest.Append), so an inversion reads
// no meta object and the reader fences a head the abort will not reclaim. A
// head that is gone, holds no data or carries no write tag, and an upload
// with no completion record or one of another tag, hold nothing.
//
// The prefix a listing of the key's uploads needs, "<key>.", is the one the
// multipart namespace gives them, "<key>.<id>.meta", and it over-matches:
// every upload of a key named "<key>.<rest>" is listed under it too, and this
// key's own rows may sort anywhere among them, as do its part heads. So the
// listing carries a name filter of this key's own upload meta names, the
// ".meta" suffix included, since ParseMultipartMeta parses a part head's name
// as readily (MultipartPartName); the listing applies it before it counts a
// row against the page and then reads ahead for another, as
// access_list_filter does upstream
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L2297-L2303 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3023-L3029 at v20.2.4):
// another key's uploads spend none of this key's page, however many of them
// there are. Without that, a page filled with such rows and answered as a
// page that does not end would hold the fence for as long as they were there
// — repair starvation, which ordinary write permission could set up with a
// thousand uploads of a sibling key, and which on a bucket with no lifecycle
// configuration refuses every null write of the key (docs/differences.md, "A
// versioned write whose version a delete removes before its link succeeds").
// The pages this key's own uploads fill are then read to the end, so that a
// head with no match among them answers false only once there are no more. There is no cap on that walk on purpose:
// a cap would let whoever filled the pages choose when the fence went ahead,
// and so land it on a recorded completion's head on demand, which is the
// state this predicate exists to prevent. A listing that reports another page
// without advancing its marker is a defect rather than an attack, and answers
// UnknownError, which keeps the record for the next pass and says so in the
// log.
func (s *Store) recordedCompletionHeld(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, st *op.ObjectState) (bool, error) {
	if key.Instance != "" {
		return false, nil
	}
	tag := st.Attrs[meta.AttrIDTag]
	if !holdsNullData(st) || len(tag) == 0 {
		return false, nil
	}
	p := op.ListObjectsParams{
		Prefix: key.Name + ".", NS: meta.NSMultipart, MaxKeys: recordedUploadsPage,
		NameFilter: func(name string) bool {
			k, _, ok := meta.ParseMultipartMeta(name)
			return ok && k == key.Name && meta.IsMultipartMeta(name)
		},
	}
	for {
		res, lerr := s.ListObjects(ctx, rec, p)
		if lerr != nil {
			return false, fmt.Errorf("listing the uploads of %s to judge a completion's record of its head: %w", key.Name, lerr)
		}
		for i := range res.Entries {
			_, id, ok := meta.ParseMultipartMeta(res.Entries[i].Key.Name)
			if !ok || id == "" {
				continue
			}
			ref, rerr := s.metaRef(ctx, rec, meta.ObjKey{Name: key.Name}, id)
			if rerr != nil {
				if errors.Is(rerr, op.ErrNoSuchUpload) || errors.Is(rerr, radosclient.ErrNotFound) {
					continue
				}
				return false, rerr
			}
			ms, merr := s.readMeta(ctx, rec, ref)
			switch {
			case errors.Is(merr, radosclient.ErrNotFound), errors.Is(merr, op.ErrNoSuchUpload):
				continue
			case merr != nil:
				return false, fmt.Errorf("reading the meta object of upload %s of %s: %w", id, key.Name, merr)
			case bytes.Equal(ms.attrs[attrMPCompletionTag], tag):
				return true, nil
			}
		}
		if !res.Truncated {
			return false, nil
		}
		if res.NextMarker == p.Marker {
			return false, fmt.Errorf("%w: the uploads of %s report another page at the marker %q they already gave",
				op.ErrUnknown, key.Name, p.Marker)
		}
		p.Marker, p.MarkerInstance = res.NextMarker, res.NextMarkerInstance
	}
}

// recordedUploadsPage is the page recordedCompletionHeld's listing of one
// key's own uploads takes, the most a ListMultipartUploads request takes,
// which it reads to the listing's end. A spec lowers it to walk more than one
// page.
var recordedUploadsPage = 1000

// errNotRemovable marks an abort's refusal to remove a recorded version it
// found unlinked, which a link of it or another op on it, landed since, makes
// unsafe.
var errNotRemovable = errors.New("the version cannot be removed safely")

// removeUnlinkedRecorded removes head, the head of a version with an
// instance that a recorded completion wrote under tag and never linked, as
// rl, its index entries as recordedLinkState read them, tells. Its index
// entry goes before its head, so that no link of it, from any gateway and at
// any moment, leaves it listed without its head:
//   - an entry the completion prepared and never completed is first
//     completed from head (completeRecordedEntry), so that the completion's
//     pending op leaves it: complete_op's DEL keeps an entry while another op
//     is pending on it
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1127-L1167 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1261-L1299 at v20.2.4),
//     and the completion's own index completion, landing late, would then
//     find it and make it exist again;
//   - the index prepare DEL of the version under a fresh tag;
//   - its instance entry, read after the prepare with the bytes bi_get
//     answers as stored (getInstanceEntryBI), and read again once an op on it
//     older than the shard's tag timeout was canceled (expireStaleOps),
//     which must be the completion's entry, completed under its tag, or none
//     but the one the prepare made, with no op pending on it but the
//     prepare's and no versioned epoch, which every link sets
//     (BIVerObjEntry::write,
//     https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1410-L1427 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1537-L1554 at v20.2.4)
//     (removableEntry);
//   - in one op on the shard, an OMAP_CMP of those bytes, which fails the
//     whole op once a link rewrote the entry since the read
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7802-L7875 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7879-L7952 at v20.2.4),
//     and the DEL's completion, which removes the entry: a link sent after it
//     meets bucket_link_olh's ENOENT
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1668-L1688 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1809-L1829 at v20.2.4),
//     and an index completion under any tag complete_op's EINVAL
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1066-L1073 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1201-L1208 at v20.2.4);
//   - only then the head (removeUnindexedHead).
//
// radosgw's delete_obj removes the head before the entry (docs/differences.md,
// "AbortMultipartUpload leaves a completed upload's parts alone"). A refusal
// before the entry's removal cancels the prepare and wraps errNotRemovable,
// with nothing removed. An abort that stops between the entry's removal and
// the head's leaves the head unindexed and the record naming it, and the
// next abort removes it this way, judging the entry its own prepare makes.
// size is the bytes it takes off the quota cache with the version, none for a
// version whose parts stay the upload's (removeRefused).
func (s *Store) removeUnlinkedRecorded(ctx context.Context, rec *op.BucketRecord, head *op.ObjectState, rl recordedLink, size uint64) error {
	key := rl.key
	if rl.found && !rl.completed {
		if err := s.completeRecordedEntry(ctx, rec, head, rl); err != nil {
			return fmt.Errorf("%w: completing its index entry under its completion's tag: %w", errNotRemovable, err)
		}
	}
	x := s.newIndexOp(rec, key, "")
	x.bilogFlags = rgw.BILogFlagVersionedOp
	if err := x.prepare(ctx, rgw.OpDel); err != nil {
		return op.FromRADOS(err, op.ScopeObject)
	}
	bi, err := s.removableEntryRead(ctx, rec, key, x, rl.writeTag)
	if err == nil {
		err = x.completeDelAsRead(ctx, bi, head.Mtime)
	}
	if err != nil {
		x.cancel()
		return err
	}
	return s.removeUnindexedHead(ctx, rec, key, head, size)
}

// removableEntryRead reads key's instance entry after x's prepare
// (getInstanceEntryBI), cancels the ops on it older than the tag timeout and
// reads it again (expireStaleOps), and judges it (removableEntry), answering
// the raw entry the removal's op compares.
func (s *Store) removableEntryRead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, x *indexOp, writeTag string) (rgw.BIEntry, error) {
	read := func() (rgw.DirEntry, rgw.BIEntry, error) {
		en, bi, err := s.getInstanceEntryBI(ctx, rec, key)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return en, bi, fmt.Errorf("%w: its index entry went after the prepare", errNotRemovable)
		case err != nil:
			return en, bi, op.FromRADOS(fmt.Errorf("reading the index entry of %s: %w", versionName(rec, key), err), op.ScopeObject)
		}
		return en, bi, nil
	}
	en, bi, err := read()
	if err != nil {
		return bi, err
	}
	expired, err := s.expireStaleOps(ctx, rec, key, x, en, writeTag)
	if err != nil {
		return bi, err
	}
	if expired {
		if en, bi, err = read(); err != nil {
			return bi, err
		}
	}
	return bi, removableEntry(en, writeTag, x.tag)
}

// pendingOpExpiryDefault is CEPH_RGW_DEFAULT_TAG_TIMEOUT, and the default of
// rgw_pending_bucket_index_op_expiration, 120 seconds
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L21 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L3902-L3914 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L24 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L4188-L4200 at v20.2.4).
const pendingOpExpiryDefault = 120 * time.Second

// expireStaleOps cancels each op pending on en, key's instance entry as read
// after x's prepare, that is older than the tag timeout of x's shard
// (indexTagTimeout), with complete_op CANCEL under its tag, sent and awaited,
// and reports whether it canceled any. That is the rule dir_suggest_changes
// applies before it changes an entry, which takes an op whose time is past
// the tag timeout for dead and drops it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2283-L2299 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2453-L2469 at v20.2.4),
// and an unlinked version, listed nowhere, never meets a listing's
// suggestion. The op's time is the OSD's at its prepare; the abort compares
// it with the gateway's clock, where the class compares the OSD's. The
// abort's own prepare is left, and so is an op under writeTag, the
// completion's, which removeUnlinkedRecorded completes from the head rather
// than cancel; a younger op is left too, and removableEntry refuses it. A
// cancel the class answers EINVAL, its op completed meanwhile, counts as one
// that changed the entry.
func (s *Store) expireStaleOps(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, x *indexOp, en rgw.DirEntry, writeTag string) (bool, error) {
	expired, _, err := s.cancelStaleOps(ctx, rec, key, x, en, func(p rgw.PendingEntry) bool {
		return p.Tag != x.tag && p.Tag != writeTag
	}, staleCancel{})
	return expired, err
}

// staleCancel is what a caller of cancelStaleOps asks of it beyond the pick.
// A reader of a recorded version passes both (clearStaleRemovals); the abort
// passes neither.
type staleCancel struct {
	// anyAge cancels every op pick takes whatever its age, the purge's rule:
	// it removes the version, so a removal that may still be live has no
	// version left to protect.
	anyAge bool
	// before runs once, before the first cancel and only when there is one to
	// make, and stops the cancels, with nothing canceled, when it reports
	// true. The reader fences the ops' senders there (clearStaleRemovals).
	before func(context.Context) (bool, error)
	// logging logs the op about to be canceled, in place of the abort's own
	// line, so that each caller's log says which rule canceled it.
	logging func(context.Context, rgw.PendingEntry)
}

// cancelStaleOps cancels, as expireStaleOps says, each op pending on en, key's
// index entry as read, that pick takes and that is older than the tag timeout
// of x's shard, or whatever its age with how.anyAge, and reports whether it
// canceled any, and whether any op pick took is younger, which it leaves. The
// age is judged on this gateway's clock against the OSD's stamp of the op.
func (s *Store) cancelStaleOps(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, x *indexOp, en rgw.DirEntry,
	pick func(rgw.PendingEntry) bool, how staleCancel,
) (expired, young bool, err error) {
	others := slices.DeleteFunc(slices.Clone(en.PendingMap), func(p rgw.PendingEntry) bool { return !pick(p) })
	if len(others) == 0 {
		return false, false, nil
	}
	timeout, err := s.indexTagTimeout(ctx, x)
	if err != nil {
		return false, false, err
	}
	now := s.now()
	ran := false
	for _, p := range others {
		if !how.anyAge && !now.After(p.Info.Timestamp.Add(timeout)) {
			young = true
			continue
		}
		if how.before != nil && !ran {
			ran = true
			stop, berr := how.before(ctx)
			if berr != nil || stop {
				return expired, young, berr
			}
		}
		if how.logging != nil {
			how.logging(ctx, p)
		} else {
			slog.WarnContext(ctx, "canceling an op pending on a version's index entry past the tag timeout",
				slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance),
				slog.String("tag", p.Tag), slog.Time("since", p.Info.Timestamp))
		}
		if cerr := s.cancelPendingOp(ctx, rec, key, x, p.Tag); cerr != nil {
			return expired, young, cerr
		}
		expired = true
	}
	return expired, young, nil
}

// cancelPendingOp cancels the op pending under tag on key's index entry with
// complete_op CANCEL under that tag, awaited, which leaves the entry its
// version (settle), its bilog flags x's. An op completed or canceled meanwhile
// is no error.
func (s *Store) cancelPendingOp(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, x *indexOp, tag string) error {
	y := s.newIndexOp(rec, key, tag)
	y.bilogFlags = x.bilogFlags
	werr := y.settleSync(ctx, y.cancellation(), false)
	if werr != nil && !errors.Is(werr, radosclient.ErrInvalid) {
		return op.FromRADOS(fmt.Errorf("canceling op %s on the index entry of %s: %w", tag, versionName(rec, key), werr), op.ScopeObject)
	}
	return nil
}

// indexTagTimeout is the tag timeout dir_suggest_changes takes for x's shard
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2215-L2227 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2385-L2397 at v20.2.4):
// the shard header's tag_timeout, read as radosgw reads a header, by a
// bucket_list of no entries, else rgw_pending_bucket_index_op_expiration,
// else CEPH_RGW_DEFAULT_TAG_TIMEOUT, a zero going down the list. The class
// reads the option from the OSD's configuration, and rgw-go from its own, an
// option of the rgw service as of the osd's.
func (s *Store) indexTagTimeout(ctx context.Context, x *indexOp) (time.Duration, error) {
	h, err := s.shardHeader(ctx, x)
	if err != nil {
		return 0, err
	}
	if h.TagTimeout != 0 {
		return time.Duration(h.TagTimeout) * time.Second, nil //nolint:gosec // a tag timeout in seconds fits a Duration
	}
	if s.conf != nil {
		if d, cerr := s.conf.Seconds("rgw_pending_bucket_index_op_expiration"); cerr == nil && d > 0 {
			return d, nil
		}
	}
	return pendingOpExpiryDefault, nil
}

// shardHeader is the header of x's shard, read by a bucket_list of no entries.
func (s *Store) shardHeader(ctx context.Context, x *indexOp) (rgw.DirHeader, error) {
	var h rgw.DirHeader
	err := x.readShard(ctx, func(sh indexShard) error {
		rop := radosclient.NewReadOp()
		res := rgw.GetDirHeader(rop, s.release)
		if _, rerr := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); rerr != nil {
			return rerr
		}
		ret, rerr := res.Result()
		if rerr != nil {
			return fmt.Errorf("%w: the header of index shard %s: %w", op.ErrUnknown, sh.oid, rerr)
		}
		h = ret.Dir.Header
		return nil
	})
	if err != nil {
		return rgw.DirHeader{}, op.FromRADOS(fmt.Errorf("reading the header of the index shard of %s: %w", x.obj.Key.Name, err), op.ScopeObject)
	}
	return h, nil
}

// completeDelAsRead completes x's prepared DEL, stamped with mtime, the
// removed head's, over bi, an index entry as bi_get answered it
// (completeAsRead).
func (x *indexOp) completeDelAsRead(ctx context.Context, bi rgw.BIEntry, mtime time.Time) error {
	// complete_op cancels a completion at or below the entry's epoch on its
	// pool
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1080-L1087 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1215-L1222 at v20.2.4),
	// which the head's own epoch, the entry's, would be; pool -1 and epoch 0,
	// a cancel's, never are.
	return x.completeAsRead(ctx, bi, x.completion(rgw.OpDel, rgw.EntryVer{Pool: -1}, rgw.DirEntryMeta{Category: rgw.CategoryNone, Mtime: mtime}))
}

// completeAsRead sends c, a completion or a cancel of x, in one op guarded as
// every index write is, with an OMAP_CMP that requires bi, an index entry as
// the class answered it, unchanged. An entry that changed since that read, or
// an op no longer pending, wraps errNotRemovable.
func (x *indexOp) completeAsRead(ctx context.Context, bi rgw.BIEntry, c rgw.CompleteOp) error {
	err := x.completeComparing(ctx, []rgw.BIEntry{bi}, c)
	switch {
	case err == nil:
		return nil
	case errors.Is(err, radosclient.ErrCanceled), errors.Is(err, radosclient.ErrInvalid):
		// Not wrapped: the abort's round takes a wrapped ECANCELED for a
		// racing part and runs again.
		return fmt.Errorf("%w: its index entry changed since it was read", errNotRemovable)
	}
	return op.FromRADOS(err, op.ScopeObject)
}

// removableEntry checks en, a recorded version's instance entry as read
// after the abort's prepare under prepTag, for one the abort may remove: it
// carries no versioned epoch, has no op pending but the prepare's, an older
// one canceled already (expireStaleOps), and is the completion's entry,
// completed under writeTag, or none but the one the prepare made, which does
// not exist. Any other wraps errNotRemovable.
func removableEntry(en rgw.DirEntry, writeTag, prepTag string) error {
	switch {
	case en.VersionedEpoch != 0:
		return fmt.Errorf("%w: a link of it landed at epoch %d", errNotRemovable, en.VersionedEpoch)
	case len(en.PendingMap) != 1 || en.PendingMap[0].Tag != prepTag:
		return fmt.Errorf("%w: another op on its index entry is pending", errNotRemovable)
	case en.Exists && en.Tag != writeTag:
		return fmt.Errorf("%w: its index entry is another write's", errNotRemovable)
	}
	return nil
}

// storedSize is the size of head's object as its client stored it.
func storedSize(head *op.ObjectState) uint64 {
	if head.Compression != nil {
		return head.Compression.OrigSize
	}
	return head.Size
}

// removeUnindexedHead removes head, the head of key's version, whose index
// entry is gone, whole and guarded on the write tag head carries as this
// abort read it, and then takes it off the quota cache with size bytes, as
// removeHeadFlagged does after its removal, also for a head already gone. The
// head's tails are the caller's to free (otherVersions). So a write that moved
// that tag before the read, an attr write or a reader's fence, is the expected
// value and no bar to the removal, where one that lands after it keeps the
// head's data and wraps errNotRemovable.
func (s *Store) removeUnindexedHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, head *op.ObjectState, size uint64) error {
	ref, err := s.headRef(ctx, rec, key)
	if err != nil {
		return err
	}
	w := radosclient.NewWriteOp()
	w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, head.Attrs[meta.AttrIDTag])
	rgw.ObjRemove(w, headKeptAttrs(key), s.release)
	_, err = ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagFullTry)
	switch {
	case errors.Is(err, radosclient.ErrCanceled):
		// Not wrapped, as in removeEntryAsRead.
		return fmt.Errorf("%w: its head changed once its index entry was removed", errNotRemovable)
	case err != nil && !errors.Is(err, radosclient.ErrNotFound):
		return op.FromRADOS(err, op.ScopeObject)
	}
	if err := s.AdjustStats(ctx, rec, rec.Info.Owner, -1, 0, int64(size)); err != nil { //nolint:gosec // object sizes are far below 2^63
		slog.WarnContext(ctx, "quota cache adjustment failed", slog.String("bucket", rec.Info.Bucket.Name), slog.Any("error", err))
	}
	return nil
}

// assertAbortLock asserts on the OSD that the abort still holds the
// RGWCompleteMultipart lock on up's meta object under cookie, assert_locked
// alone in a write op, as the meta object's removal asserts it
// (metaDelete.abort), so a hold that lapsed or another holder took over is
// ServiceUnavailable, with nothing removed. It leaves one round trip between
// the confirmation and the removal it guards, in which a gateway that took
// the lock over can link the version; the removal's compare of the version's
// index entry then refuses it (removeUnlinkedRecorded).
func (s *Store) assertAbortLock(ctx context.Context, up *op.Upload, ref mpRef, cookie string) error {
	w := radosclient.NewWriteOp()
	lock.AssertLocked(w, completeLockName, lock.TypeExclusive, cookie, "", s.release)
	if _, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone); err != nil {
		return fmt.Errorf("%w: the abort of upload %s no longer holds its lock: %w", op.ErrServiceUnavailable, up.ID, err)
	}
	return nil
}

// linkSettled reports whether no link of key, a version of rec's bucket, can
// still land: its name's OLH head carries no pending modification younger
// than rgw_olh_pending_timeout_sec (checkPendingOLHEntries), and its name's
// OLH log names no op on key's instance. A versioned write inits its
// modification, a pending attr on the OLH head, before it sends its link,
// and sends no link when that init fails
// (set_olh, https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8689-L8737 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9435-L9483 at v20.2.4;
// setOLH). setOLH keeps the attr after a link whose outcome is unknown, and
// only the replay of the link's log entry takes it away
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8505-L8507 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9251-L9253 at v20.2.4),
// or its expiry, which check_pending_olh_entries takes for the
// modification's failure
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8904-L8934 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9650-L9680 at v20.2.4).
// bucket_link_olh writes its log entry and the version's instance and list
// entries in one class call, and answers ENOENT for a version whose instance
// entry is gone
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1668-L1688
// and https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1806-L1827 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1809-L1829
// and https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1947-L1968 at v20.2.4).
// So a link rgw-go has in flight leaves its pending attr, and one that
// landed its list entry, which the caller reads after this, and its log
// entry until it is replayed. radosgw's set_olh cancels the attr after any
// failed link, a timeout included (set_olh above), so a radosgw link still
// in flight after a timeout is not seen here; the removal refuses one that
// lands before the version's instance entry is gone, and one after it fails
// with ENOENT (removeUnlinkedRecorded).
//
// The class answers ECANCELED for a log whose tag is not the head's, which is
// not decided, and for a name without an OLH entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2039-L2050 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2180-L2191 at v20.2.4),
// as one no version of which was ever linked. The second is settled, since
// every link writes that entry in the call that writes the version's: a link
// in flight still shows its pending attr above, and one that landed before
// the entry was cleared shows in the version's own entries, which the caller
// reads after this.
func (s *Store) linkSettled(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (bool, error) {
	olh, err := s.readOLHHead(ctx, rec, olhHeadKey(key))
	switch {
	case err != nil:
		return false, err
	case !olh.Exists:
		return true, nil
	}
	if _, pending := s.checkPendingOLHEntries(ctx, olh); len(pending) > 0 {
		return false, nil
	}
	idx := s.newOLHIndex(rec, key)
	for marker := uint64(0); ; {
		ret, err := idx.readLog(ctx, olh, marker)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return true, nil
		case errors.Is(err, radosclient.ErrCanceled):
			_, err = idx.getOLH(ctx, olh)
			if errors.Is(err, radosclient.ErrNotFound) {
				return true, nil
			}
			return false, err
		case err != nil:
			return false, err
		}
		for ver, entries := range ret.Log {
			for _, e := range entries {
				if e.Key.Instance == key.Instance {
					return false, nil
				}
			}
			marker = max(marker, ver)
		}
		if !ret.IsTruncated || len(ret.Log) == 0 {
			return true, nil
		}
	}
}

// errUploadStands marks the NoSuchUpload of an upload whose parts the key's
// object names, which a bucket delete skips without having aborted it.
var errUploadStands = errors.New("the upload's parts back the key's object")

// abortErr is abort's answer to a failed removal of the meta object: a meta
// object already gone is NoSuchUpload
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3262);
// ECANCELED stays as it is for the caller's retry.
func abortErr(up *op.Upload, err error) error {
	if errors.Is(err, radosclient.ErrNotFound) {
		return fmt.Errorf("%w: the meta object of upload %s is gone", op.ErrNoSuchUpload, up.ID)
	}
	return err
}

// abortMultipartsPage is abort_multiparts' max, the uploads one listing
// returns.
const abortMultipartsPage = 1000

// abortMultiparts is RadosBucket::abort_multiparts
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L958-L1013 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L978-L1033 at v20.2.4),
// which RadosBucket::remove runs for its own zonegroup's bucket after the
// emptiness check
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L395-L400 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L412-L417 at v20.2.4):
// the multipart namespace listed by meta object name, MultipartMetaFilter, in
// pages of 1000 without a prefix or a delimiter, each upload aborted through
// Abort. NoSuchUpload, which radosgw's -ENOENT and -ERR_NO_SUCH_UPLOAD both
// reach here as, is logged and skipped; an upload refused because its parts
// back the key's object is skipped with a warning, and counted, as radosgw
// counts the abort it makes of it; any other error is returned, and the
// bucket delete fails with it. aborted is num_deleted, which counts the
// skipped uploads too. Each upload is aborted once, where radosgw, whose
// list_multiparts appends each page to the one vector, aborts every earlier
// page's uploads again on each later page (docs/ceph-upstream-bugs.md,
// "radosgw's bucket delete aborts each page of multipart uploads again on
// every later page"), and under the RGWCompleteMultipart lock, which
// abort_multiparts does not take (docs/differences.md, "A bucket delete aborts
// its multipart uploads under their completion lock"). A purge's hold, nil for
// any other caller, answers the bucket before each page, and its error ends the
// pass with nothing more aborted. allowed, when not nil, judges the bucket as read
// past the cache once a page has uploads to abort, so that none started for an
// owner the bucket went to is aborted for a request of the former one's.
func (s *Store) abortMultiparts(ctx context.Context, rec *op.BucketRecord, hold op.BucketHold, allowed func(*op.BucketRecord) error) (aborted int, err error) {
	var marker string
	for {
		if hold != nil {
			var herr error
			if rec, herr = hold(ctx); herr != nil {
				return aborted, herr
			}
		}
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{NS: meta.NSMultipart, NameFilter: meta.IsMultipartMeta, Marker: marker, MaxKeys: abortMultipartsPage})
		if err != nil {
			return aborted, err
		}
		if allowed != nil && len(res.Entries) > 0 {
			rec, err = s.rereadInstance(ctx, rec.Info.Bucket)
			if errors.Is(err, op.ErrNoSuchBucket) {
				return aborted, fmt.Errorf("%w: %w", op.ErrNoSuchKey, err)
			}
			if err != nil {
				return aborted, err
			}
			if aerr := allowed(rec); aerr != nil {
				return aborted, aerr
			}
		}
		for i := range res.Entries {
			e := &res.Entries[i]
			key, id, ok := meta.ParseMultipartMeta(e.Key.Name)
			if !ok {
				continue
			}
			err := s.Abort(ctx, &op.Upload{ID: id, Bucket: rec, Key: meta.ObjKey{Name: key}})
			switch {
			case errors.Is(err, errUploadStands):
				// radosgw's abort frees such an upload's parts and counts it.
				slog.WarnContext(ctx, "not aborting a multipart upload whose parts back an object; its meta object and parts stay",
					slog.String("bucket", rec.Info.Bucket.Name), slog.String("meta", e.Key.Name), slog.Any("error", err))
			case errors.Is(err, op.ErrNoSuchUpload):
				slog.InfoContext(ctx, "multipart upload not found for cleanup on bucket delete",
					slog.String("bucket", rec.Info.Bucket.Name), slog.String("meta", e.Key.Name), slog.Any("error", err))
			case err != nil:
				return aborted, fmt.Errorf("aborting multipart upload %s of bucket %s: %w", e.Key.Name, rec.Info.Bucket.Name, err)
			}
			aborted++
		}
		if !res.Truncated {
			return aborted, nil
		}
		if res.NextMarker == marker {
			return aborted, fmt.Errorf("%w: listing the multipart uploads of bucket %s made no progress past %q", op.ErrInternalError, rec.Info.Bucket.Name, marker)
		}
		marker = res.NextMarker
	}
}
