package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// errRemovalStillLogged ends a reader's replay that left the removal of its
// version in the key's OLH log (settleLogged).
var errRemovalStillLogged = errors.New("the version's removal is still logged after a replay of the olh log")

// nullKeptTag is the guard a reader's replay holds null removals to when the
// null data on the key's head is no data they name (settleLogged): no head
// carries it, so the replay refuses each and records it.
var nullKeptTag = []byte("rgw-go:null-data:written-after-its-removal")

// errRemovalUnjudged ends a reader's replay, before it writes anything of the
// page it met it in, at a removal of the null version its reader did not judge
// (bucketOLHIndex.judged).
var errRemovalUnjudged = errors.New("the olh log holds a removal of the null version logged since the reader judged the log")

// settleLogged settles the removals the OLH log of key's name still holds
// once clearStaleRemovals has canceled the DELs on key's version, a recorded
// one, and before the reader lists it again: a relist gives way to a logged
// removal of its version (relinkOLHEntry) and does not replay it, so a
// remover that stopped after its prepare would otherwise hold the version out
// of every listing for good. With no such removal logged it does nothing.
//
// It replays the log as any reader of the key does (replayOLH), which removes
// a named version and keeps one under a lock no delete passes. The null
// version's removal names a key and not the data it was logged for, and a
// null write replaces that data in place, so there the replay is held to a
// write tag (bucketOLHIndex.nullGuard), whichever writer logged the removal:
//   - Data written no later than the newest such removal was logged is what
//     that removal names. It is removed while the head carries the tag it was
//     read under, judged when clearStaleRemovals judged a head, so a write
//     landing from then on is kept.
//   - Data written later (nullWrittenAfter), or by a write that took the head
//     from judged, is no data the removal names. The replay refuses the
//     removal, records the refusal and trims it, and the reader's relist lists
//     the data.
//   - Data that by its time is the removal's, on a head that shows a
//     modification still in flight (modifiedSince), may be that
//     modification's own write, from a gateway whose clock is behind. Nothing
//     is replayed (removalsUnclear), but for a purge, which keeps the data
//     and lists it, for its own delete.
//
// The replay refuses or carries out only the null removals judged here, by op
// tag. One logged since, perhaps the delete of the very write judged later,
// which its replay would answer success for once it finds the log trimmed,
// ends the replay before it writes (errRemovalUnjudged): the reader leaves
// the version, and a purge judges the log again.
//
// A removal's time is the second its op tag opens with, the writer's clock at
// its init (meta.NewOLHOpTag), which both radosgw and rgw-go write; within
// one second, and for a tag that holds no time, the data is taken for the
// removal's.
//
// It answers removalsYoung, nothing replayed, while a removal in the log is
// younger than the shard's tag timeout, whose writer may be about to replay it
// itself, and removalsHeld while the null data the replay would remove is a
// recorded multipart completion's (recordedCompletionHeld): that upload's
// retry or abort needs the head as it is. A purge passes anyAge and asks
// neither. It answers versionGone, nothing replayed, when the head holds no
// null data, whose removal finishNullRemoval finishes; that passes gone.
// Where the head holds none the replay passes over the null removals, taking
// nothing, and trims them (bucketOLHIndex.nullGone). replayed reports that a
// replay ran, which may have removed the version, or recorded a refusal and so
// taken the reader's claim.
func (s *Store) settleLogged(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, judged []byte, gone, anyAge bool) (left staleRemovals, replayed bool, err error) {
	for range olhAttempts {
		var again bool
		left, again, err = s.replayJudged(ctx, rec, key, judged, gone, anyAge)
		replayed = replayed || again
		if err != nil || left != removalsUnjudged || !anyAge {
			return left, replayed, err
		}
	}
	return left, replayed, nil
}

// replayJudged is one attempt of settleLogged: it judges the removals logged,
// then replays the log held to them, answering removalsUnjudged when the
// replay met another.
func (s *Store) replayJudged(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, judged []byte, gone, anyAge bool) (left staleRemovals, replayed bool, err error) {
	what := versionName(rec, key)
	idx := s.newOLHIndex(rec, key)
	at := &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)}
	removals, logged, err := idx.loggedRemovals(ctx, at)
	if err != nil {
		return removalsCleared, false, fmt.Errorf("reading the olh log of %s before listing it again: %w", what, err)
	}
	if !namesRemoval(removals, key) {
		return removalsCleared, false, nil
	}
	if !anyAge {
		timeout, terr := s.indexTagTimeout(ctx, idx.x)
		if terr != nil {
			return removalsCleared, false, terr
		}
		now := s.now()
		for _, e := range removals {
			if t, ok := opTagTime(e.OpTag); ok && now.Before(t.Add(timeout)) {
				return removalsYoung, false, nil
			}
		}
	}
	head, err := s.readOLHHead(ctx, rec, at.Key)
	if err != nil {
		return removalsCleared, false, fmt.Errorf("reading the head of %s before replaying its olh log: %w", what, err)
	}
	holds := holdsNullData(head)
	if key.Instance == "" && holds == gone {
		if gone {
			return removalsYoung, false, nil
		}
		return versionGone, false, nil
	}
	idx.nullGuard, idx.nullGone = expectTag(head), !holds
	idx.judged = map[string]bool{}
	for _, e := range removals {
		if e.Key.Instance == "" {
			idx.judged[e.OpTag] = true
		}
	}
	if len(idx.judged) > 0 && holds {
		later := key.Instance == "" && judged != nil && !bytes.Equal(judged, idx.nullGuard)
		if !later {
			if later, err = s.nullWrittenAfter(ctx, idx, head, removals); err != nil {
				return removalsCleared, false, fmt.Errorf("reading the index entry of the null data of %s before replaying its olh log: %w", what, err)
			}
		}
		if !later && modifiedSince(head, logged) {
			if !anyAge {
				return removalsUnclear, false, nil
			}
			later = true
		}
		switch {
		case later:
			idx.nullGuard = nullKeptTag
		case !anyAge:
			held, herr := s.recordedCompletionHeld(ctx, rec, at.Key, head)
			if herr != nil || held {
				return removalsHeld, false, herr
			}
		}
	}
	slog.InfoContext(ctx, "replaying the olh log of a recorded version, whose removal no writer carried out",
		slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance))
	refused, err := s.replayOLH(withRemovalDeadline(ctx), idx, head, &olhReplay{})
	switch {
	case errors.Is(err, errRemovalUnjudged):
		return removalsUnjudged, true, nil
	case err != nil && !errors.Is(err, radosclient.ErrCanceled):
		return removalsCleared, true, errors.Join(err, refused)
	}
	if removals, _, err = idx.loggedRemovals(ctx, at); err != nil {
		return removalsCleared, true, fmt.Errorf("reading the olh log of %s after its replay: %w", what, err)
	}
	if namesRemoval(removals, key) {
		return removalsCleared, true, fmt.Errorf("%s: %w", what, errRemovalStillLogged)
	}
	return removalsCleared, true, nil
}

// modifiedSince reports whether head, an OLH head holding null data, shows a
// modification that logged, the op tags of the key's OLH log as read before
// it, does not name: a pending attr of another op tag, or no OLH tag at all. A
// null write of rgw-go's over an OLH head sets its pending attr in the op that
// writes its data (nullInit) and leaves it there until its link's replay or,
// the link given up, its cancel, so the data of one whose link is still to
// land is under such an attr whatever the clocks say; over a head without an
// OLH tag it has none yet, and no removal is logged under such a head. The
// attr may as well be another modification's, a named version's or a delete's,
// begun or left by a gateway that stopped, over data the removal does name:
// the two are not told apart. The attr's own time is not asked for, since the
// clock it would be judged by is the one in doubt. An attr a stopped gateway
// left goes at the first read of the key past rgw_olh_pending_timeout_sec.
//
// radosgw's null write inits only after its head write
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3375 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3490-L3496 at v20.2.4),
// so between the two its data shows nothing (docs/differences.md).
func modifiedSince(head *op.ObjectState, logged map[string]bool) bool {
	if !olhTagged(head) {
		return true
	}
	for name := range head.Attrs {
		if tag, ok := strings.CutPrefix(name, meta.AttrOLHPendingPrefix); ok && !logged[tag] {
			return true
		}
	}
	return false
}

// loggedRemovals is the removals the pending log of at's name still holds that
// no later link of their version's data drops (unpairedRemovals), and logged
// the op tags of all its entries, none for a name without an OLH entry.
func (b *bucketOLHIndex) loggedRemovals(ctx context.Context, at *op.ObjectState) (out []rgw.OLHLogEntry, logged map[string]bool, err error) {
	e, err := b.getOLH(ctx, at)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return nil, nil, nil
	case err != nil:
		return nil, nil, err
	}
	left := unpairedRemovals(e.PendingLog)
	logged = map[string]bool{}
	for _, epoch := range slices.Sorted(maps.Keys(e.PendingLog)) {
		for _, le := range e.PendingLog[epoch] {
			logged[le.OpTag] = true
			if le.Op == rgw.OLHOpRemoveInstance && left[le.Key.Instance] {
				out = append(out, le)
			}
		}
	}
	return out, logged, nil
}

// namesRemoval reports whether removals holds one of key's version.
func namesRemoval(removals []rgw.OLHLogEntry, key meta.ObjKey) bool {
	return slices.ContainsFunc(removals, func(e rgw.OLHLogEntry) bool { return e.Key.Instance == key.Instance })
}

// opTagTime is the second an OLH op tag opens with (meta.NewOLHOpTag), and
// whether tag holds one.
func opTagTime(tag string) (time.Time, bool) {
	const digits = 16
	if len(tag) < digits {
		return time.Time{}, false
	}
	n, err := strconv.ParseUint(tag[:digits], 16, 32)
	return time.Unix(int64(n), 0), err == nil //nolint:gosec // 32 bits
}

// nullWrittenAfter reports whether the null data head holds, the OLH head of
// idx's name as read, was written after the newest null removal of removals was
// logged. The op tag of an rgw-go removal tells the data it was logged for
// (meta.NewOLHOpTagFor); any other's tells its second, which the data's has to be
// later than. The time is the data entry's while that
// entry is the head's data by its ETag and size with no op pending, since
// radosgw's removal of an expired pending attr moves the head's own mtime
// (headShows), and otherwise the head's: a write whose index completion has
// not landed.
func (s *Store) nullWrittenAfter(ctx context.Context, idx *bucketOLHIndex, head *op.ObjectState, removals []rgw.OLHLogEntry) (bool, error) {
	var newest time.Time
	for _, e := range removals {
		if e.Key.Instance != "" {
			continue
		}
		switch same, told := meta.OLHOpTagData(e.OpTag, nullDataNames(head)); {
		case same:
			return false, nil
		case told:
			continue
		}
		t, ok := opTagTime(e.OpTag)
		if !ok {
			return false, nil
		}
		if t.After(newest) {
			newest = t
		}
	}
	if newest.IsZero() {
		return true, nil
	}
	written := head.Mtime
	en, _, err := idx.dataEntry(ctx, head.Key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
	case err != nil:
		return false, err
	case en.Exists && len(en.PendingMap) == 0 && en.Meta.ETag == rgwBlStr(head.Attrs[meta.AttrETag]) && en.Meta.Size == head.Size:
		written = en.Meta.Mtime
	}
	return written.Unix() > newest.Unix(), nil
}

// finishNullRemoval finishes, for the reader of the null version's record of
// key, a removal whose remover stopped once the null data was taken, by it or
// by another replay: the head holds no null data, and the removal's DEL stays
// on the entry, with the logged removal when no replay has trimmed it, so that
// every null write of the key would give way to that DEL. It completes each
// such DEL under its own tag, once older than the shard's tag timeout, or
// whatever its age with anyAge, and then trims the logged removal
// (settleLogged).
//
// Each completion compares the entry as read just before the head was found
// without data (completeStopped). A null write prepares its ADD on the entry
// before it writes the head and completes it after, so one whose data the head
// may hold by then has either changed the entry, which refuses the
// completion, or its ADD is pending on it and makes the entry anew.
//
// A replay's own removal of data that is not there is not sent. It would
// prepare and complete a DEL of its own, whose cancel can put the entry's
// epoch back (docs/ceph-upstream-bugs.md, "cls_rgw complete_op writes a stale
// epoch back when it cancels"): behind it, a radosgw replay's DEL older than a
// null write that has completed since, whose completion compares nothing,
// would take that write's entry and leave its data in no listing. rgw-go's
// own would not (completeNullDel).
//
// done reports that nothing of the removal is left for a later pass. An entry
// that is listed, or that exists with no DEL pending, is no stopped removal's
// and is left alone. replayed is settleLogged's.
func (s *Store) finishNullRemoval(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, anyAge bool) (done, replayed bool, err error) {
	what := versionName(rec, key)
	idx := s.newOLHIndex(rec, key)
	timeout, err := s.indexTagTimeout(ctx, idx.x)
	if err != nil {
		return false, false, err
	}
	for tries := 0; ; {
		en, bi, derr := idx.dataEntry(ctx, key)
		if errors.Is(derr, radosclient.ErrNotFound) {
			break
		}
		if derr != nil {
			return false, false, fmt.Errorf("reading the index entry of %s to finish its removal: %w", what, derr)
		}
		if listed, lerr := s.listed(ctx, rec, key, en); lerr != nil || listed {
			return listed, false, lerr
		}
		dels := slices.DeleteFunc(slices.Clone(en.PendingMap), func(p rgw.PendingEntry) bool { return rgw.ModifyOp(p.Info.Op) != rgw.OpDel })
		if len(dels) == 0 {
			if en.Exists {
				return true, false, nil
			}
			break
		}
		now := s.now()
		stale := slices.IndexFunc(dels, func(p rgw.PendingEntry) bool { return anyAge || now.After(p.Info.Timestamp.Add(timeout)) })
		if stale < 0 {
			return false, false, nil
		}
		head, herr := s.readOLHHead(ctx, rec, olhHeadKey(key))
		if herr != nil {
			return false, false, fmt.Errorf("reading the head of %s to finish its removal: %w", what, herr)
		}
		if holdsNullData(head) {
			return false, false, nil
		}
		slog.WarnContext(ctx, "completing the removal of a recorded null version, whose remover stopped once its data was gone",
			slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name),
			slog.String("tag", dels[stale].Tag), slog.Time("since", dels[stale].Info.Timestamp))
		cerr := s.completeStopped(ctx, rec, key, dels[stale].Tag, en, bi)
		switch {
		case errors.Is(cerr, radosclient.ErrCanceled):
			tries++
			if tries >= olhAttempts {
				return false, false, nil
			}
		case cerr != nil:
			return false, false, fmt.Errorf("completing the removal of %s: %w", what, cerr)
		}
	}
	left, replayed, err := s.settleLogged(ctx, rec, key, nil, true, anyAge)
	return err == nil && left == removalsCleared, replayed, err
}

// completeStopped completes the DEL pending under tag on the null version's
// data entry of key, comparing that entry with entry, its bytes as read, and
// answers ErrCanceled, nothing written, when it changed. en is entry decoded, whose
// version the completion goes above (removing).
func (s *Store) completeStopped(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, tag string, en rgw.DirEntry, entry rgw.BIEntry) error {
	x := s.newIndexOp(rec, key, tag)
	x.bilogFlags = rgw.BILogFlagVersionedOp | rgw.BILogNullVersion
	c := x.completion(rgw.OpDel, rgw.EntryVer{Pool: -1}, rgw.DirEntryMeta{Category: rgw.CategoryNone})
	return x.completeComparing(ctx, []rgw.BIEntry{entry}, removing(c, en))
}
