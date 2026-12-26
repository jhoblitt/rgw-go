package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"syscall"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Two completions of one upload, the first of which stalled past its lock, each
// write a version of their own where versioning is enabled, so neither meets the
// other's head. A radosgw then answers 200 for both, and what is freed of one is
// the other's data (docs/ceph-upstream-bugs.md, "radosgw completes one upload
// into two versions once the first completion's lock lapses"). It cannot be kept
// from being the second. An rgw-go is not (earlierCompletion), and does not stay
// the first (retireUpload, withdraw).

// errPartGone is that an object of a stored version is no more, and errWriteUnderway
// that another write of a key may yet store a version. op.ErrCompletionInProgress,
// which answers for the second, cannot tell it: every InternalError is one.
var (
	errPartGone      = errors.New("an object of a completed upload's parts is gone")
	errWriteUnderway = errors.New("a write of a version is underway")
)

// madeVersion is the version a completion wrote: its write tag, the object
// version of its head as written, the prefixes of its upload and its manifest.
// sole says that it has references of its own (ownParts) and that no other
// version needs the reference the parts had before or can come to, so that that
// one goes with the upload (dropFirstRef).
type madeVersion struct {
	tag      string
	epoch    uint64
	prefixes map[string]bool
	manifest *meta.Manifest
	sole     bool
}

// earlierCompletion is a stored version of up's key that names an object of up,
// written under one of prefixes, or nil. up's completion under tag, empty while it
// has none, holds the lock, and was not the first to: its own version, if made,
// counts for nothing, and beside it neither does another with references of its own
// (otherNaming).
//
// Another version's write that may yet land is errWriteUnderway, since the index
// does not say of which request it is. One past the shard's tag timeout is
// ended (endDeadWrites): the completion that sent it answers an error, for a
// version nothing lists. Of the null version's writes only a young one counts, and
// beside a named version alone: nothing ends such a write, and a completion that
// writes the null version replaces what the other wrote, as the other does its.
func (s *Store) earlierCompletion(ctx context.Context, up *op.Upload, prefixes map[string]bool, tag string) (*op.ObjectState, error) {
	up, err := s.freshUpload(ctx, up)
	if err != nil {
		return nil, err
	}
	v, err := s.scanKeyVersions(ctx, up, tag)
	if err != nil {
		return nil, err
	}
	if other, oerr := s.otherNaming(ctx, v, up.Key, tag, prefixes); oerr != nil || other != nil {
		return other, oerr
	}
	rec, key := up.Bucket, olhHeadKey(up.Key)
	inProgress := fmt.Errorf("%w: %s: %w", op.ErrCompletionInProgress, versionName(rec, key), errWriteUnderway)
	if up.Key.Instance != "" {
		if young, yerr := s.youngWrite(ctx, rec, key, &v.null, tag); yerr != nil || young {
			return nil, cmpErr(yerr, inProgress)
		}
	}
	// An entry that was completed or linked before is of no completion, whose
	// instance is its own, and nobody removes a version that is yet to be written.
	stalled := slices.DeleteFunc(slices.Clone(v.headless), func(w instanceEntry) bool {
		return w.en.Exists || w.en.VersionedEpoch != 0 || len(pendingDels(w.en)) > 0
	})
	if len(stalled) > 0 {
		if ended, eerr := s.endDeadWrites(ctx, rec, key, stalled); eerr != nil || !ended {
			return nil, cmpErr(eerr, inProgress)
		}
	}
	return nil, nil
}

// cmpErr is err, or other when that is nil.
func cmpErr(err, other error) error {
	if err != nil {
		return err
	}
	return other
}

// youngWrite reports whether a write other than tag's, no older than the shard's
// tag timeout, is prepared on en, an entry of key.
func (s *Store) youngWrite(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, en *rgw.DirEntry, tag string) (bool, error) {
	writes := slices.DeleteFunc(slices.Clone(en.PendingMap), func(p rgw.PendingEntry) bool {
		return p.Tag == tag || p.Info.Op == uint8(rgw.OpDel)
	})
	if len(writes) == 0 {
		return false, nil
	}
	timeout, err := s.indexTagTimeout(ctx, s.newIndexOp(rec, key, ""))
	if err != nil {
		return false, err
	}
	now := s.now()
	return slices.ContainsFunc(writes, func(p rgw.PendingEntry) bool { return !now.After(p.Info.Timestamp.Add(timeout)) }), nil
}

// otherNaming is naming for a completion under tag of key. Once that has made its
// version, that one is passed over, and so is any with references of its own on its
// parts, as a client's copy of a version onto its key has (ownsParts): neither
// loses anything by the other's removal.
func (s *Store) otherNaming(ctx context.Context, v keyVersions, key meta.ObjKey, tag string, prefixes map[string]bool) (*op.ObjectState, error) {
	if tag == "" {
		return v.naming(prefixes), nil
	}
	refs := map[string][]string{}
	for _, st := range v.heads {
		if !st.Exists || st.Key.Instance == key.Instance || !namesUploadObjects(st.Manifest, prefixes) {
			continue
		}
		if owns, err := s.ownsParts(ctx, st, refs); err != nil || !owns {
			return st, err
		}
	}
	return nil, nil
}

// lostUpload judges made, the version of up's completion under hold, where the
// removal of the upload does not show that the completion was the only one: the
// removal found the meta object gone (cause ErrNotFound) or the lock no longer
// held (EBUSY), or failed, or check took a lapsed lock back before it (nil).
//
// A success then rests on made having references of its own on every object of its
// parts, never on who holds the upload: a holder may stop, and a radosgw complete
// the upload after it. A version that stays has them whatever the answer. Where
// another version names the parts, or a radosgw is about to store one, made goes
// instead (giveWay). It goes also where a part of it is gone.
//
// again says that the hold stands again, so that the removal may be tried again.
// Otherwise the completion ends with err, and released reports that the upload is
// gone.
func (s *Store) lostUpload(ctx context.Context, up *op.Upload, hold *completionHold, made *madeVersion, cause error) (again, released bool, err error) {
	failed := cause != nil && !errors.Is(cause, radosclient.ErrNotFound) && errno(cause) != syscall.EBUSY
	state, serr := uploadStateOf(ctx, hold, cause)
	released, made.sole = state == uploadEnded, false
	if state == uploadRadosgws {
		return false, released, s.giveWay(ctx, up, hold, made, released)
	}
	other, lerr := s.earlierCompletion(ctx, up, made.prefixes, made.tag)
	underway := errors.Is(lerr, errWriteUnderway)
	if other != nil || underway && !released {
		return false, released, s.giveWay(ctx, up, hold, made, released)
	}
	sole := lerr == nil
	if underway {
		lerr = nil
	}
	// One that a client removed needs none. It may have had them from a retry, so
	// the reference before them goes with the upload all the same.
	if head, herr := s.readOLHHead(ctx, up.Bucket, up.Key); herr != nil || head.Exists {
		if err := s.keepOwn(ctx, up, hold, made, released); err != nil {
			return false, released, err
		}
	}
	if qerr := cmp.Or(lerr, serr); qerr != nil {
		return false, released, qerr
	}
	made.sole = sole
	if state == uploadOurs && !failed {
		return true, false, nil
	}
	// The removal may have landed, or whoever else ended the upload left the
	// reference for this version.
	if released && sole {
		s.dropFirstRef(ctx, up, made.manifest)
	}
	return false, released, nil
}

// keepOwn gives made, the version of up's completion under hold, the references a
// success rests on (ownParts), or removes it where a part of it is gone. An error
// is the completion's answer. released is lostUpload's.
func (s *Store) keepOwn(ctx context.Context, up *op.Upload, hold *completionHold, made *madeVersion, released bool) error {
	gone, err := s.ownParts(ctx, up, made.manifest, made.tag)
	if err != nil {
		slog.ErrorContext(ctx, "a version stays without references of its own, and deleting another of the same upload may lose its data",
			slog.String("upload", up.ID), slog.String("version", versionName(up.Bucket, up.Key)), slog.Any("error", err))
		return fmt.Errorf("%w: keeping the parts of upload %s: %w", op.ErrInternalError, up.ID, err)
	}
	if gone > 0 {
		return s.giveWay(ctx, up, hold, made, released)
	}
	return nil
}

// giveWay removes made (withdraw), and, unless the upload is gone, its record, for
// a retry to complete the upload should the other completion fail.
func (s *Store) giveWay(ctx context.Context, up *op.Upload, hold *completionHold, made *madeVersion, released bool) error {
	removed, err := s.withdraw(ctx, up, made, !released)
	if removed && !released {
		s.clearRecord(ctx, hold.ref, made.tag)
	}
	return err
}

// uploadState is what became of a completion's upload.
type uploadState int

const (
	uploadUnknown uploadState = iota
	uploadOurs
	uploadEnded
	uploadRadosgws
	uploadRGWGos
)

// uploadStateOf is what became of the upload under hold, once its removal ended
// with cause, or was not tried yet (nil). The error is why it is not known.
func uploadStateOf(ctx context.Context, hold *completionHold, cause error) (uploadState, error) {
	if errors.Is(cause, radosclient.ErrNotFound) {
		return uploadEnded, nil
	}
	err := hold.check(ctx)
	if errors.Is(err, errUploadHeld) {
		who, herr := holderOf(ctx, hold.ref)
		switch {
		case errors.Is(herr, radosclient.ErrNotFound):
			return uploadEnded, nil
		case herr != nil:
			return uploadUnknown, herr
		case who == heldByRGWGo:
			return uploadRGWGos, nil
		case who == heldByRadosgw:
			return uploadRadosgws, nil
		}
		err = hold.check(ctx)
	}
	switch {
	case err == nil:
		return uploadOurs, nil
	case errors.Is(err, errUploadGone):
		return uploadEnded, nil
	}
	return uploadUnknown, err
}

// lockHolder is who holds an upload's completion lock.
type lockHolder int

const (
	heldByNone lockHolder = iota
	heldByRadosgw
	heldByRGWGo
)

// holderOf is who holds the completion lock on ref, a meta object, told by the
// cookie, which a radosgw's lock lacks (newLockCookie). The error is ErrNotFound
// for a meta object that is gone.
func holderOf(ctx context.Context, ref mpRef) (lockHolder, error) {
	r := radosclient.NewReadOp()
	attrs := r.GetXattrs()
	if _, err := ref.pool.Read(ctx, ref.oid, r, radosclient.OpFlagNone); err != nil {
		if errors.Is(err, radosclient.ErrNotFound) {
			return heldByNone, err
		}
		return heldByNone, op.FromRADOS(err, op.ScopeUpload)
	}
	raw := attrs.Xattrs[lockXattrPrefix+completeLockName]
	if len(raw) == 0 {
		return heldByNone, nil
	}
	d := denc.NewDecoder(raw)
	info := lock.DecodeInfo(d)
	if err := d.Err(); err != nil {
		return heldByNone, fmt.Errorf("%w: the lock on %s: %w", op.ErrInternalError, ref.oid, err)
	}
	who := heldByNone
	for id := range info.Lockers { // one, as the lock is exclusive
		if who = heldByRadosgw; id.Cookie != "" {
			who = heldByRGWGo
		}
	}
	return who, nil
}

// besideStored gives cur, a version that a completion of up stored and a retry or
// an abort finds, references of its own on its parts, whatever else it then finds:
// a client may have been answered 200 for it, or for another version beside it, and
// either may be deleted.
//
// sole reports that no other version needs the reference the parts had before
// (otherNaming), so that it goes with the upload. The upload stands on an error,
// errWriteUnderway among them: the write may need that reference, which would else
// stay for good. Only errPartGone, that a part of cur is gone, comes with sole. It
// refuses every retry, and no abort, which alone ends such an upload.
func (s *Store) besideStored(ctx context.Context, up *op.Upload, cur *op.ObjectState, prefixes map[string]bool) (sole bool, err error) {
	tag := rgwBlStr([]byte(gcTag(cur)))
	at := *up
	at.Key = cur.Key
	fail := func(err error) error {
		return fmt.Errorf("%w: finishing %s, which an earlier completion of upload %s wrote: %w", op.ErrInternalError, versionName(cur.Bucket, cur.Key), up.ID, err)
	}
	gone, err := s.ownParts(ctx, &at, cur.Manifest, tag)
	if err != nil {
		return false, fail(err)
	}
	other, err := s.earlierCompletion(ctx, &at, prefixes, tag)
	if errors.Is(err, errWriteUnderway) {
		return false, err
	}
	if err != nil {
		return false, fail(err)
	}
	if other != nil {
		slog.WarnContext(ctx, "two completions of an upload each stored a version", slog.String("upload", up.ID), slog.String("version", versionName(cur.Bucket, cur.Key)), slog.String("other", versionName(other.Bucket, other.Key)))
	}
	if gone > 0 {
		err = fail(fmt.Errorf("%w: %d of them", errPartGone, gone))
	}
	return other == nil, err
}

// vouch makes cur, a current version whose manifest names up, safe to answer a
// completion of up 200 for once up is gone. The version alone does not say whether
// its own completion ended the upload, or a radosgw's abort, which queued its parts,
// or another completion, whose version shares them. So cur gets references of its
// own, and its head is moved, so that a completion that stalled since it wrote cur
// does not remove it (withdraw). A part that is gone is an error.
//
// It looks for other versions first, where besideStored does so last: nobody comes
// after it to drop the reference the parts had before.
func (s *Store) vouch(ctx context.Context, up *op.Upload, cur *op.ObjectState) error {
	tag := rgwBlStr([]byte(gcTag(cur)))
	at := *up
	at.Key = cur.Key
	other, err := s.earlierCompletion(ctx, &at, manifestPrefixes(cur.Manifest), tag)
	if err != nil {
		return err
	}
	gone, err := s.ownParts(ctx, &at, cur.Manifest, tag)
	if err != nil {
		return err
	}
	if other == nil {
		s.dropFirstRef(ctx, &at, cur.Manifest)
	}
	if gone > 0 {
		return fmt.Errorf("%w: %d of them", errPartGone, gone)
	}
	return s.takeOverHead(ctx, cur, cur.Attrs[meta.AttrIDTag])
}

// ownParts gives the version at up.Key that a completion wrote under tag a
// reference of its own on every object of its manifest m, as a copy has on the
// tails it shares (refTails). An object without references has one that the first
// removal takes, whoever's it is
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/refcount/cls_refcount.cc#L123-L142 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/refcount/cls_refcount.cc#L123-L142 at v20.2.4).
// From here on the version's removal, by its tag, takes the version's own, and a
// second one under the same tag takes nothing, so it leaves the parts to any
// other version that names them, whichever gateway carries it out and whatever
// that gateway read before. The other's removal leaves them to this version.
//
// Without another version to take the first one, the parts would outlive this
// one's removal, so whoever then ends the upload drops it (dropFirstRef). They are
// a request to each object, so the first completion to lock the upload makes none
// if it removed it under a lock that never lapsed. The references are kept on an
// error, as the version's removal takes them, and a client that left stops none.
// gone is the number of objects that are no more. The first object's is taken last,
// where ownsParts looks.
func (s *Store) ownParts(ctx context.Context, up *op.Upload, m *meta.Manifest, tag string) (gone int, err error) {
	ctx = context.WithoutCancel(ctx)
	src := &op.ObjectState{Bucket: up.Bucket, Key: up.Key, Manifest: m}
	first, ok, err := s.firstTail(ctx, src)
	if err != nil || !ok {
		return 0, err
	}
	refs, err := s.takeRefs(ctx, src, true, tag, true)
	if err != nil {
		return 0, err
	}
	if werr := s.walkTails(src, true, func(meta.Obj, meta.PlacementRule) error {
		gone++
		return nil
	}); werr != nil {
		return 0, werr
	}
	gone -= len(refs)
	w := radosclient.NewWriteOp()
	refcount.Get(w, tag+"\x00", true, s.release)
	switch _, err = first.pool.Write(s.w.completions.ctx, first.oid, w, radosclient.OpFlagNone); {
	case errors.Is(err, radosclient.ErrNotFound):
		return gone + 1, nil
	case err != nil:
		return 0, op.FromRADOS(err, op.ScopeObject)
	}
	return gone, nil
}

// ownsParts reports whether st, a stored version, has references of its own on the
// objects of its manifest: whether its first one holds it, on which ownParts takes
// it last. A copy, by either gateway, has them all before its head is written. read
// keeps the references of each first object, which many copies may share.
func (s *Store) ownsParts(ctx context.Context, st *op.ObjectState, read map[string][]string) (bool, error) {
	first, ok, err := s.firstTail(ctx, st)
	if err != nil || !ok {
		return false, err
	}
	refs, ok := read[first.oid]
	if !ok {
		r := radosclient.NewReadOp()
		res := refcount.Read(r, false, s.release)
		if _, err = first.pool.Read(ctx, first.oid, r, radosclient.OpFlagNone); err == nil {
			refs, err = res.Refs()
		}
		if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
			return false, op.FromRADOS(fmt.Errorf("reading the references of %s: %w", versionName(st.Bucket, st.Key), err), op.ScopeObject)
		}
		read[first.oid] = refs
	}
	return slices.Contains(refs, rgwBlStr([]byte(gcTag(st)))+"\x00"), nil
}

// firstTail is the first object of st's manifest, if it has any.
func (s *Store) firstTail(ctx context.Context, st *op.ObjectState) (ref objRef, ok bool, err error) {
	err = s.walkTails(st, false, func(obj meta.Obj, rule meta.PlacementRule) error {
		if ref, err = s.rawRef(ctx, rule, obj); err != nil {
			return err
		}
		ok = true
		return errStopRefs
	})
	if errors.Is(err, errStopRefs) {
		err = nil
	}
	return ref, ok, err
}

// dropFirstRef drops the reference that the objects of m had before a version got
// its own (ownParts). No other version may need it (otherNaming), and up must be
// gone, so that no other can come: the first reference would then keep the objects
// for good once the version is deleted.
func (s *Store) dropFirstRef(ctx context.Context, up *op.Upload, m *meta.Manifest) {
	s.putRef(ctx, up, m, "")
}

// putRef drops the reference tag, as the class stores it, on each object of m that
// holds one so named. The class refuses the put on an object without references.
func (s *Store) putRef(ctx context.Context, up *op.Upload, m *meta.Manifest, tag string) {
	pass := func(err error) bool {
		return errors.Is(err, radosclient.ErrNotFound) || errors.Is(err, radosclient.ErrInvalid)
	}
	_, err := s.onTails(context.WithoutCancel(ctx), &op.ObjectState{Bucket: up.Bucket, Key: up.Key, Manifest: m}, false, pass,
		func(w *radosclient.WriteOp) { refcount.Put(w, tag, false, s.release) })
	if err != nil {
		slog.WarnContext(ctx, "a reference on a completed upload's parts stays, and keeps them once every version is deleted", slog.String("upload", up.ID), slog.Any("error", err))
	}
}

// withdraw removes made, the version of up's completion, which another
// completion of up has made or is making a version beside, or a part of which is
// gone, and answers ErrCompletionInProgress. The other's parts stay, as made first
// gets references of its own (ownParts). Where it cannot get them it stays.
//
// The head goes before the version's index entries, asserted to be the one the
// completion wrote. It goes only so, whatever locks its upload gave it: no client
// was told of it, though one may have seen it listed. A removal without an answer
// is sent once more. A head written since stays, and the answer is the same. A
// retry that took the version over (takeOverHead) may have answered 200 for it, and
// a client's change, which may replace the write tag, hides whether one did. A
// listing may show the version for a moment with nothing to read, and does so for
// good where this stops halfway.
//
// halfway says that a radosgw may yet link a version. The replay of the removal is
// then left to it, or to the next reader of the key: it would take the key's OLH
// away with its one version, and a radosgw that has yet to write its head would
// answer NoSuchKey.
func (s *Store) withdraw(ctx context.Context, up *op.Upload, made *madeVersion, halfway bool) (removed bool, err error) {
	key := up.Key
	attrs := []any{slog.String("upload", up.ID), slog.String("bucket", up.Bucket.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance)}
	twice := fmt.Errorf("%w: another completion of upload %s stored a version, or a part is gone", op.ErrCompletionInProgress, up.ID)
	if _, err = s.ownParts(ctx, up, made.manifest, made.tag); err != nil {
		slog.ErrorContext(ctx, "a version stays beside another of the same upload, and deleting either loses the other's data", append(attrs, slog.Any("error", err))...)
		return false, twice
	}
	// The index a reshard left, which a zone that logs data keeps, refuses the
	// removal's writes for good.
	if up, err = s.freshUpload(ctx, up); err != nil {
		return false, err
	}
	rec := up.Bucket
	ref, err := s.headRef(ctx, rec, key)
	if err != nil {
		return false, err
	}
	var head, unanswered *op.ObjectState
	for try := 1; ; try++ {
		if head, err = s.readOLHHead(ctx, rec, key); err != nil {
			return false, err
		}
		if !head.Exists {
			if unanswered != nil {
				head = unanswered
			}
			break
		}
		if head.Epoch != made.epoch {
			slog.WarnContext(ctx, "another completion of the upload stored a version or is about to; this one was written since, and stays", attrs...)
			return false, twice
		}
		w := radosclient.NewWriteOp()
		w.AssertVersion(head.Epoch)
		rgw.ObjRemove(w, headKeptAttrs(key), s.release)
		_, err = ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagFullTry)
		if e := errno(err); (e == syscall.ERANGE || e == syscall.EOVERFLOW) && try < olhAttempts {
			continue
		}
		if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
			if unanswered == nil {
				unanswered = head
				continue
			}
			return false, op.FromRADOS(err, op.ScopeObject)
		}
		break
	}
	if head.Exists {
		s.completeAtomicModification(ctx, rec, key, head)
	}
	slog.WarnContext(ctx, "another completion of the upload of a multipart completion stored a version, or a part is gone; its own version is removed again", attrs...)
	if err = s.unlinkObjInstance(ctx, rec, key, olhUnlink{SkipUpdate: halfway}); err != nil && !errors.Is(err, op.ErrNoSuchKey) {
		slog.WarnContext(ctx, "a version stays listed without its data", append(attrs, slog.Any("error", err))...)
		return true, twice
	}
	if head.Exists {
		s.newOLHIndex(rec, key).dropHeadless(ctx, key, strings.TrimSuffix(string(head.Attrs[meta.AttrIDTag]), "\x00"))
		if err = s.AdjustStats(ctx, rec, rec.Info.Owner, -1, 0, 0); err != nil {
			slog.WarnContext(ctx, "quota cache adjustment failed", append(attrs, slog.Any("error", err))...)
		}
	}
	return true, twice
}
