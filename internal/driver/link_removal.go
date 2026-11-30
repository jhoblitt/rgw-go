package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A replay's removal of a version brackets the removal of its head with two
// index ops on the version's data entry: its prepare adds a pending DEL, and
// its completion, awaited, takes the entry out, or writes it back as not
// existing while another op is still pending on it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1127-L1167 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1261-L1300 at v20.2.4).
// The class's link refuses only a missing data entry and never reads its
// exists flag
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1668-L1688 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1809-L1829 at v20.2.4),
// so it lands between the two, on the entry or on the placeholder a prepare
// writes where another removal took the entry first
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L851-L867 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L983-L999 at v20.2.4),
// and the completion then removes the entry from under the list entry the
// link wrote. Every rgw-go linker of an existing version therefore reads the
// version's data entry before its link (linkEntry) and compares it in the
// link's op (olhLink.Entry); radosgw's links do neither (docs/differences.md,
// "A replay keeps a version a link lists again after it read the log").

// errRemovalUnderway ends a link whose version a removal is taking
// (linkEntry). Its linker gives way, linking nothing.
var errRemovalUnderway = errors.New("a removal of the version is between its prepare and its index completion")

// removalUnderway is errRemovalUnderway naming dels, the tags of the DELs
// still pending on the version's data entry once its linker's wait had
// passed: none when the entry was not existing, a placeholder or a completed
// DEL with another op pending, or went during the wait.
type removalUnderway struct {
	dels []string
}

func (e *removalUnderway) Error() string {
	if len(e.dels) == 0 {
		return errRemovalUnderway.Error()
	}
	return fmt.Sprintf("%s, its DEL still pending past the wait", errRemovalUnderway)
}

func (e *removalUnderway) Is(target error) bool { return target == errRemovalUnderway }

// removalWait is a linker's wait on the removals pending on its version's
// data entry, shared by its rounds: the backoffs it has spent.
type removalWait struct {
	backoffs int
}

// linkEntry reads key's data entry through idx (dataEntry), the null data's
// for the null version, never its delete marker's, for a link of it that
// follows, after its linker's own last write to that entry, and returns the
// entry as read, which the link compares (olhLink.Entry):
//   - An entry missing at the first read answers radosclient.ErrNotFound,
//     each linker's own case of a version gone.
//   - An entry that does not exist names no data: the placeholder a
//     removal's prepare writes, or a completed DEL with another op still
//     pending. The linker gives way at once. A delete marker's entry, which
//     the class writes as not existing
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1350-L1358 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484 at v20.2.4),
//     is the marker's own, which a relist links again as the version a
//     null delete marker demoted, and no replay removes.
//   - A pending DEL is a removal between its prepare and its index
//     completion, which a live removal sends straight after its head
//     removal (removeVersion). The linker waits it out: a conditional link's
//     backoff (olhCondBackoff) and the entry read again, up to
//     olhCondBackoffs backoffs across its rounds (w), 318-635 ms. An entry
//     gone after a wait is the removal completed, and the linker gives way.
//     A DEL still pending after the last is given way to whatever its age:
//     a removal stalled in RADOS and one whose gateway stopped are not told
//     apart before the shard's tag timeout, 120 s by default, and waiting
//     that long would hold a CompleteMultipartUpload or a lifecycle pass two
//     minutes a version. No linker cancels it or links over it.
//   - A pending op of any other kind, such as an attribute write's, is no
//     reason to wait.
//
// A give-way answers removalUnderway, naming the DELs it gave way to when
// it waited for them to their bound.
func (s *Store) linkEntry(ctx context.Context, idx *bucketOLHIndex, key meta.ObjKey, w *removalWait) (*rgw.BIEntry, error) {
	waited := false
	for {
		en, bi, err := idx.dataEntry(ctx, key)
		switch {
		case errors.Is(err, radosclient.ErrNotFound) && waited:
			return nil, &removalUnderway{}
		case err != nil:
			return nil, err
		case !en.Exists && en.Flags&rgw.FlagDeleteMarker == 0:
			return nil, &removalUnderway{}
		}
		dels := pendingDels(en)
		switch {
		case len(dels) == 0:
			return &bi, nil
		case w.backoffs >= olhCondBackoffs:
			return nil, &removalUnderway{dels: dels}
		}
		d := olhCondBackoff(w.backoffs)
		w.backoffs++
		waited = true
		if err := s.condBackoff(ctx, d); err != nil {
			return nil, err
		}
	}
}

// pendingDels is the tags of the DELs pending on en, in order.
func pendingDels(en rgw.DirEntry) []string {
	var dels []string
	for _, p := range en.PendingMap {
		if rgw.ModifyOp(p.Info.Op) == rgw.OpDel {
			dels = append(dels, p.Tag)
		}
	}
	slices.Sort(dels)
	return dels
}

// recordGaveWay records key's version, of rec's bucket, once its linker gave
// way to err: when err names DELs still pending past the linker's wait
// (removalUnderway), each as a stalled removal under its own prepare tag, in
// the bucket's unlisted-version object (recordUnlisted). olhTag is the OLH
// tag the linker held when it decided to link, read before its link: the tag
// the relist lists the version under, the one the transition's epoch was read
// under, keepCurrent's round's. A record that exists keeps the tag it
// holds, as every writer of the record does.
// Where that DEL's remover stopped, the version stays as the removal leaves
// it: the relist's and the transition's stored and unlisted, which lifecycle
// and a bucket delete find only through its record; keepCurrent's listed and
// not current under the OLH that names it. Their reader cancels the DEL once
// it is stale and lists the version again, or for one listed links it current
// by keepCurrent's own link while the OLH names it under the record's tag
// (settleUnlisted). A stalled removal keeps the version from a relist listing
// it first (listableFirst), whose link would only give way to the same DEL,
// and its record from the prune while the version is stored; a DEL's prepare
// tag names no writer's op tag, so no writer's check after its replay reads it
// as its own (settleRemoval). A version recorded already keeps what its record
// holds, merged into. A record that fails is logged, and the version is left
// as the removal leaves it.
func (s *Store) recordGaveWay(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, err error, olhTag []byte) {
	var ru *removalUnderway
	if !errors.As(err, &ru) || len(ru.dels) == 0 {
		return
	}
	vs := make([]unlistedVersion, 0, len(ru.dels))
	for _, tag := range ru.dels {
		vs = append(vs, unlistedVersion{key: key, opTag: tag, state: removalStalled})
	}
	if rerr := s.recordUnlisted(ctx, rec, vs, olhTag); rerr != nil {
		slog.WarnContext(ctx, "could not record a version whose link gave way to a removal still pending past its wait; it stays as the removal leaves it",
			slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance), slog.Any("error", rerr))
	}
}

// clearStaleRemovals cancels, before a reader of key's record links the
// version (settleUnlisted), each DEL pending on its data entry that is older
// than the tag timeout of its shard, or with anyAge, a purge's, each DEL
// whatever its age. It is the abort's own cancel of the stale ops on an entry
// (cancelStaleOps), under the rule the class's dir_suggest_changes applies
// before it changes an entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2283-L2299 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2453-L2469 at v20.2.4),
// which never reaches an unlisted version, with the DELs picked and the fence
// below passed to it. The relist and keepCurrent's link would otherwise give
// way to that DEL (linkEntry).
//
// Before the first cancel it fences the DELs' removers (fenceHead): each read
// the head before its prepare, and every rgw-go removal of a version compares
// the head's write tag in its head removal, an absent one as absent, so a
// remover that resumes after the cancel removes nothing and answers
// ConcurrentModification, where without the fence it would remove the head
// from under the version the reader then lists. A fence that finds the head
// gone answers gone, nothing canceled: the remover has finished, its
// completion still to land, and the reader links nothing.
//
// young reports a DEL left for its age, a removal that may still be live: the
// reader then links nothing and leaves the record for the next pass.
// Otherwise every DEL on the entry is canceled or gone, those the record's
// stalled removals name among them, and the reader takes those out of the
// record once it has acted (takeListed, settleListed). A version with no data
// entry has nothing to cancel.
//
// A fence that answers gone stops the cancels where they are, so young then
// counts only the DELs examined before it: both callers test gone before young
// and remove the record either way, so the narrower count changes no outcome
// (settleUnlisted, settleListed).
func (s *Store) clearStaleRemovals(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, anyAge bool) (young, gone bool, err error) {
	en, _, err := s.newOLHIndex(rec, key).dataEntry(ctx, key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, false, nil
	case err != nil:
		return false, false, fmt.Errorf("reading the index entry of %s before listing it again: %w", versionName(rec, key), err)
	}
	x := s.newIndexOp(rec, key, "")
	x.bilogFlags = rgw.BILogFlagVersionedOp
	_, young, err = s.cancelStaleOps(ctx, rec, key, x, en, func(p rgw.PendingEntry) bool {
		return rgw.ModifyOp(p.Info.Op) == rgw.OpDel
	}, staleCancel{
		anyAge: anyAge,
		before: func(ctx context.Context) (bool, error) {
			gone, err = s.fenceHead(ctx, rec, key)
			return gone, err
		},
		logging: func(ctx context.Context, p rgw.PendingEntry) {
			slog.WarnContext(ctx, "canceling a removal pending on a recorded version's index entry, its remover fenced",
				slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance),
				slog.String("tag", p.Tag), slog.Time("since", p.Info.Timestamp), slog.Bool("any_age", anyAge))
		},
	})
	return young, gone, err
}

// fenceHead gives key's head, of rec's bucket, the OLH head for the null
// version, a fresh write tag, as an attribute write does, in one op that
// compares the tag as read, absent read as empty, and sets the head's mtime as
// read: it writes no data, no attr but user.rgw.idtag, no mtime of its own and
// no index op. It answers gone, nothing written, for a head that is
// not there or, for the null version, holds no null data. A compare refused
// means another write moved the tag since the read, which fences as well.
//
// The tag it moves is every rgw-go request's guard on the head state it read,
// a read of head bytes among them, so a fence refuses every request still
// holding the version's pre-fence state, as an attribute write of that version
// does: a read of its head bytes answers ConcurrentModification with no bytes,
// retryable from a fresh state (readPiece); a conditional attribute write and
// a delete given its expected state answer 409; and a CompleteMultipartUpload
// retry of a version its earlier completion recorded answers NoSuchUpload,
// since the tag that completion froze on the upload's meta object is no longer
// the head's and no retry refreshes it (replayRecorded). That refusal stands,
// and the upload's abort is what reclaims the version: it judges a recorded
// version on the index entries the completion left, which this op does not
// touch, so it removes an unlinked version with its entry and retires the
// parts rather than leaving a head no listing names (recordedCompleted). What
// a client reads of the version is otherwise unchanged: the data, the attrs,
// the mtime and the index entry are as they were.
func (s *Store) fenceHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (gone bool, err error) {
	st, err := s.readOLHHead(ctx, rec, key)
	if err != nil {
		return false, fmt.Errorf("reading the head of %s to fence its remover: %w", versionName(rec, key), err)
	}
	stored := st.Exists
	if key.Instance == "" {
		stored = holdsNullData(st)
	}
	if !stored {
		return true, nil
	}
	ref, err := s.headRef(ctx, rec, key)
	if err != nil {
		return false, err
	}
	w := radosclient.NewWriteOp()
	w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, st.Attrs[meta.AttrIDTag])
	w.SetXattr(meta.AttrIDTag, []byte(s.w.randTag()+"\x00"))
	w.SetMtime(st.Mtime)
	_, err = ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone)
	switch {
	case err == nil, errors.Is(err, radosclient.ErrCanceled):
		return false, nil
	case errors.Is(err, radosclient.ErrNotFound):
		return true, nil
	}
	return false, fmt.Errorf("fencing the remover of %s: %w", versionName(rec, key), err)
}
