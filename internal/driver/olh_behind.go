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

// A failed clear leaves a name's OLH head with its olh.ver and no OLH entry, and
// the next writer's link makes the entry again at epoch 2. When that writer is a
// radosgw the entry is there again but behind olh.ver, and a replay passes over
// the links it logs until their epochs have passed olh.ver. The class puts a
// link that names no epoch above every epoch the entry has logged
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1503-L1517 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1630-L1644 at v20.2.4),
// and olh.ver is one of those on any other key, so a link logged at or below the
// olh.ver its writer read before it is how the writer knows such a key.

// errLinkBehind ends a replay that found its writer's link or unlink logged at or
// below olhReplay.floor, before anything of the log is applied.
var errLinkBehind = errors.New("the link was logged at an epoch the olh head has passed")

// olhLinked is a link of a named version, key, whose epoch the class chose, as
// its writer hands it to finishOLHModification. conditional is set when the
// write had a condition. An unlink's has no key and is conditional: it has no
// version of its own to link again. writer is set by a completion's retry alone,
// to the completion's write tag (showLinked).
type olhLinked struct {
	key         meta.ObjKey
	conditional bool
	writer      string
}

// ownEpoch is the last epoch opTag has an entry at in a page of the pending log,
// 0 for none.
func ownEpoch(log map[uint64][]rgw.OLHLogEntry, opTag string) uint64 {
	var last uint64
	for epoch, entries := range log {
		for _, e := range entries {
			if e.OpTag == opTag {
				last = max(last, epoch)
			}
		}
	}
	return last
}

// markerWaits reports whether a page of the pending log holds a delete marker's
// link under another tag than opTag.
func markerWaits(log map[uint64][]rgw.OLHLogEntry, opTag string) bool {
	for _, entries := range log {
		if slices.ContainsFunc(entries, func(e rgw.OLHLogEntry) bool {
			return e.Op == rgw.OLHOpLinkOLH && e.DeleteMarker && e.OpTag != opTag
		}) {
			return true
		}
	}
	return false
}

// liftLink links again, above olh.ver and above every version the name lists
// (aboveLost), when every replay of head's name has passed over the link that
// made the version its OLH entry names current: the OLH head names another, and
// the log holds no later link of it that a replay is still to take. It reports
// whether it linked one; a replay is then to follow. For a completion's retry it
// links only a version isCurrent holds for, and reports too that a replay is
// still to take an earlier link of it.
//
// linked is the link whose writer asks. A writer without a condition has its own
// version linked again, unless a delete has taken it off the list: a write whose
// link came after is not answered before that writer began, so either may be the
// later one. Were it to link that other write's version, and that write had a
// condition, the condition would hold over a write it was not checked on. For
// the same reason a conditional writer has the version the entry names linked,
// which is its own or one linked after it.
//
// The op compares the OLH entry as read, which every link and unlink of the name
// that names no epoch rewrites, so whatever lands in between refuses it and is
// read again, a delete of the version included. A null version or null delete
// marker is not linked again: a replay takes its link at any epoch.
func (s *Store) liftLink(ctx context.Context, idx *bucketOLHIndex, head *op.ObjectState, opTag string, linked *olhLinked) (bool, error) {
	fail := func(err error) (bool, error) {
		return false, fmt.Errorf("linking the current version of %s above its olh head's epoch: %w", idx.x.obj.Key.Name, err)
	}
	for range olhAttempts {
		e, bi, err := idx.getOLHBI(ctx, head)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return false, nil
		case err != nil:
			return fail(err)
		case e.Key.Instance == "": // a null version, or none
			return false, nil
		case linked.writer != "" && !linked.isCurrent(e):
			return false, nil
		}
		// Read after the entry: a replay writes the head before it trims the log.
		cur, err := s.readOLHHead(ctx, idx.x.rec, olhHeadKey(head.Key))
		if err != nil {
			return fail(err)
		}
		shown, ok, err := shownVersion(cur)
		switch {
		case err != nil:
			return fail(err)
		case ok && shown == e.Key.Instance:
			return false, nil
		case !ok || linkWaits(e, olhVer(cur)):
			return linked.writer != "", nil
		}
		target := indexToObjKey(e.Key)
		if !linked.conditional {
			target = linked.key
		}
		en, err := idx.listedInstance(ctx, target)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			if target.Instance != e.Key.Instance {
				return false, nil
			}
			continue
		case err != nil:
			return fail(err)
		}
		f := olhLinkFields{deleteMarker: en.Flags&rgw.FlagDeleteMarker != 0, cmps: []rgw.BIEntry{bi}}
		if f.deleteMarker {
			f.meta = en.Meta
		}
		if f, err = idx.aboveLost(ctx, cur, f); err != nil {
			return fail(err)
		}
		switch err = idx.linkOLH(ctx, cur, target, opTag, f); {
		case err == nil:
			slog.InfoContext(ctx, "linked a key's version again, its olh entry having been behind its olh head",
				slog.String("bucket", idx.x.obj.Bucket.Name), slog.String("key", target.Name), slog.String("instance", target.Instance))
			return true, nil
		case !errors.Is(err, radosclient.ErrCanceled) && !errors.Is(err, radosclient.ErrNotFound):
			return fail(err)
		}
	}
	return fail(fmt.Errorf("%w: every one of %d attempts lost to another writer, or found no index entry of the version", op.ErrUnknown, olhAttempts))
}

// showLinked finishes the link of key, a version that writer, a completion,
// linked before it stopped: it makes the completion's second link where the
// first is behind the OLH head, and the replay. A retry then answers success for
// a key that reads as written.
//
// It does so only while the OLH entry names key and its log holds a link of
// writer's. This entry then took that link, so every version linked after key is
// listed above it, and the entry names key only once deletes have taken them
// all. An entry that names key without the link may be one made since the first
// was lost, for which a delete by version id chose key from the list: the head
// may name a later version. One that names another version may have it from such
// a delete too, and one a delete made logs an unlink that a replay takes at any
// epoch. There the retry sends nothing more, and the key reads as it did, though
// key may be the later version: a replay takes the link off the log.
//
// A null version needs neither: the first replay to come takes its link.
func (s *Store) showLinked(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, writer string) error {
	if isNullVersion(key) {
		return nil
	}
	fail := func(err error) error {
		return fmt.Errorf("%w: showing %s, which is linked: %w", op.ErrInternalError, versionName(rec, key), err)
	}
	idx := s.newOLHIndex(rec, key)
	linked := &olhLinked{key: key, conditional: true, writer: writer}
	e, err := idx.getOLH(ctx, &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return nil
	case err != nil:
		return fail(err)
	case !linked.isCurrent(e):
		return nil
	}
	head, err := s.readOLHHead(ctx, rec, olhHeadKey(key))
	if err != nil {
		return fail(err)
	}
	if !olhTagged(head) {
		return nil
	}
	due, err := s.liftLink(ctx, idx, head, meta.NewOLHOpTagOf(s.now(), writer), linked)
	if err == nil && due {
		err = s.updateOLH(ctx, rec, head)
	}
	if err != nil && (!errors.Is(err, radosclient.ErrCanceled) || errors.Is(err, errReplayOvertaken)) {
		return fail(err)
	}
	return nil
}

// isCurrent reports whether e names l's version and its log holds a link of it
// that l.writer made.
func (l *olhLinked) isCurrent(e rgw.OLHEntry) bool {
	if indexToObjKey(e.Key) != l.key {
		return false
	}
	for _, entries := range e.PendingLog {
		if slices.ContainsFunc(entries, func(en rgw.OLHLogEntry) bool {
			return en.Op == rgw.OLHOpLinkOLH && en.Key == e.Key && meta.OLHOpTagIsOf(en.OpTag, l.writer)
		}) {
			return true
		}
	}
	return false
}

// shownVersion is the instance of the version head, an OLH head, names, one
// since removed included. ok is unset for a head no replay has written.
func shownVersion(head *op.ObjectState) (instance string, ok bool, err error) {
	b, named := head.Attrs[meta.AttrOLHInfo]
	if !named || !olhApplied(head) {
		return "", false, nil
	}
	info, err := decodeOLHInfo(head, b)
	return info.Target.Key.Instance, err == nil, err
}

// linkWaits reports whether e's log holds a link of the version e names above
// ver, which the next replay takes.
func linkWaits(e rgw.OLHEntry, ver uint64) bool {
	for epoch, entries := range e.PendingLog {
		for _, l := range entries {
			if epoch > ver && l.Op == rgw.OLHOpLinkOLH && l.Key == e.Key {
				return true
			}
		}
	}
	return false
}

// listedInstance is the instance entry of key, a named version of b's name, or
// radosclient.ErrNotFound when it has none or no list entry: an unlink takes the
// list entry of a version of data, and its instance entry goes later, with its
// head.
func (b *bucketOLHIndex) listedInstance(ctx context.Context, key meta.ObjKey) (en rgw.DirEntry, err error) {
	k := rgw.InstanceIndexKey(versionKey(key), false)
	err = b.x.readShard(ctx, func(sh indexShard) error {
		val, rerr := omapValue(ctx, sh, k)
		if rerr != nil {
			return rerr
		}
		if en, rerr = decodeDirEntry(val); rerr != nil {
			return fmt.Errorf("the instance entry %q on index shard %s: %w", k, sh.oid, rerr)
		}
		_, rerr = omapValue(ctx, sh, rgw.ListIndexKey(versionKey(key), en.VersionedEpoch))
		return rerr
	})
	return en, err
}

// omapValue is the value sh holds under k, or radosclient.ErrNotFound.
func omapValue(ctx context.Context, sh indexShard, k string) ([]byte, error) {
	rop := radosclient.NewReadOp()
	vals := rop.OmapGetValsByKeys([]string{k})
	if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
		return nil, err
	}
	val, ok := vals.Values[k]
	if !ok {
		return nil, radosclient.ErrNotFound
	}
	return val, nil
}
