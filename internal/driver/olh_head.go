package driver

import (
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
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// The OLH head operations are the OLH protocol's steps on a versioned key's
// head object, the key with no instance, which RGWRados runs around the
// bucket index's link, unlink, log, trim and clear. Each takes the head as
// get_obj_state read it without following the OLH, as radosgw's take its
// RGWObjState, and guards its writes on what that read saw.

const (
	// olhPendingTimeoutDefault is rgw_olh_pending_timeout_sec's default,
	// 1_hr
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/rgw.yaml.in#L2389-L2399 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L2483-L2493 at v20.2.4).
	olhPendingTimeoutDefault = time.Hour
	// olhPendingRemoveBatch is remove_olh_pending_entries' max_entries, the
	// most pending attrs one op removes.
	olhPendingRemoveBatch = 1000
)

// errRemovalRefused marks an olhIndex.removeInstance that its expected
// write tag refused.
var errRemovalRefused = errors.New("the version's write tag is not the one expected; its removal was refused")

// errRefusalUnsettled marks a refused removal that is not final and that
// running the replay's tail again cannot settle: the writer's entries are
// still in the pending log of an OLH entry another writer's link re-tagged.
var errRefusalUnsettled = errors.New("the refused removal is still in an OLH log under another writer's tag, whose replay can remove the version")

// errRemovalLocked marks an olhIndex.removeInstance that kept a version its
// object lock holds, for a replay removing it on another writer's behalf.
var errRemovalLocked = errors.New("the version's object lock holds; a removal logged by another writer is left to that writer")

// errRemovalRelisted marks an olhIndex.removeInstance that kept a version a
// link listed again after the unlink that logged its removal, or null data a
// write stored once that removal had been carried out (nullDataTaken).
var errRemovalRelisted = errors.New("the version was written or listed again since its removal was logged; it is kept")

// errRemovalRecorded marks, beside errRemovalRelisted, null data kept because
// the key's head shows its removal as carried out (nullSeen.recorded).
var errRemovalRecorded = errors.New("the key's head shows the removal as carried out")

// olhIndex is what the OLH head operations ask of the bucket index, on the
// shard of the head's name and with the head's OLH tag: the pending log's
// read after marker, its trim up to ver, the clear of the name's OLH entry,
// and bi_get of that entry, which answers not found when the name has none.
// nullDataStored reports whether the index holds the record of the null
// version's data of head's name marked as existing, the record the clear
// leaves behind (finishOLHLog).
// removeInstance removes the version key names as the unversioned delete
// does, guarded on its head's write tag or, when expectTag is not nil, on
// expectTag; a version already gone answers not found. With keepLocked a
// version under a lock no delete passes, the governance bypass included
// (lockHolds), is kept, answering an error wrapping errRemovalLocked, and any
// other is removed guarded on the write tag its head carries as read, absent
// read as empty, so that a lock written since that read refuses the
// removal. A version a link has listed again by the removal's first index
// op is kept, answering an error wrapping errRemovalRelisted.
//
// A removal that expectTag refuses removes nothing and answers an error
// wrapping errRemovalRefused: the version's head and instance entry stay,
// though the unlink that logged the removal has taken its list entry.
// applyOLHLog passes over such a removal and returns the refusal once its
// replay has landed: its head op removes the entry's pending attr, and its
// trim or clear drops the entry from the log. The refusal comes back one of
// three ways:
//   - alone: final;
//   - joined with an olhTailError, a trim, index clear or clear expiry that
//     failed, with the entry still in the log: the caller runs the tail it
//     names again through finishOLHLog, with the same head, before it acts
//     on the refusal;
//   - joined with errRefusalUnsettled: the entry is still in the pending log
//     of an OLH entry another writer's link re-tagged. Running the tail
//     again cannot restore the old tag, so the caller does not retry it, and
//     that writer's replay can remove the version.
//
// Once the writer's own replay has landed with its trim or clear, no later
// replay meets the entry. Until then another replay can meet it, one by a
// reader running alongside the writer's own, one after the writer's head op
// failed and its retry never landed, the replay of a re-tagged entry's kept
// log, none of which knows expectTag. Such a replay keeps a version under a
// lock no delete passes (keepLocked), so a legal hold or a COMPLIANCE
// retention written after the writer's check is not removed with it, and
// removes any other guarded only on the write tag it reads, as radosgw's
// replay removes it.
//
// recordUnlisted records vs, versions of head's name whose removals the
// replay refused or kept, each with its writer's op tag and which, in the
// bucket's unlisted-version object, with the OLH tag head carries
// (Store.recordUnlisted), and pruneUnlisted, once the replay's head op and
// trim are done, removes records of versions no longer unlisted from that
// object (Store.pruneUnlisted).
type olhIndex interface {
	readLog(ctx context.Context, head *op.ObjectState, marker uint64) (rgw.ReadOLHLogRet, error)
	trimLog(ctx context.Context, head *op.ObjectState, ver uint64) error
	clear(ctx context.Context, head *op.ObjectState) error
	removeInstance(ctx context.Context, key meta.ObjKey, expectTag []byte, keepLocked bool) error
	getOLH(ctx context.Context, head *op.ObjectState) (rgw.OLHEntry, error)
	nullDataStored(ctx context.Context, head *op.ObjectState) (bool, error)
	recordUnlisted(ctx context.Context, head *op.ObjectState, vs []unlistedVersion) error
	pruneUnlisted(ctx context.Context, keys []meta.ObjKey)
}

// olhCondGuard makes an init commit only on the OLH its caller evaluated a
// condition on: info is olh.info as that read saw it, empty when absent, and
// noPending also refuses the init while another writer's pending attr
// remains. radosgw's writers guard on the OLH tag alone, so this serializes
// rgw-go's conditional writers only. With checkVer the init also requires
// olh.ver to be ver, the bytes the same read saw, so that a replay applied
// since, one that left olh.info as it was included, refuses it too.
type olhCondGuard struct {
	info      []byte
	noPending bool
	ver       []byte
	checkVer  bool
}

// olhInitModification is olh_init_modification
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7799-L7910 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8462-L8573 at v20.2.4):
// one op on head that records a pending modification under a new op tag,
// creating the head exclusively when it is missing and otherwise asserting
// it and keeping its mtime (keepHeadMtime). A head with an OLH tag is
// guarded on it. A head without one, a plain object becoming versioned, is
// guarded on having none and gets an olh.info naming itself, so the change
// is not seen; it and a missing head get fresh write and OLH tags and an
// empty olh.ver. A lost
// exclusive create is ECANCELED. cond, when not nil, adds its guard ahead of
// every set, so that it sees other writers only, and expectTag, when not
// nil, adds there cmpxattr(user.rgw.idtag, EQ, expectTag), which init itself
// sets on a head without an OLH tag. A missing head needs neither: the
// exclusive create refuses whatever another writer made, where a cmpxattr
// on a missing object answers ENOENT rather than reading the xattr as empty
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L6403-L6408 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L6472-L6477 at v20.2.4).
// On success head is updated as radosgw updates its state: it exists, holds
// the pending attr, and holds the new tags it was given, but not the
// olh.info or olh.ver written. It returns the op tag and the olh.ver head
// was read with. writer, when set, is the write tag the op tag is made of
// (olhLink.Writer).
func (s *Store) olhInitModification(ctx context.Context, head *op.ObjectState, cond *olhCondGuard, expectTag []byte, writer string) (opTag string, ver []byte, err error) {
	if head.Key.Instance != "" {
		return "", nil, fmt.Errorf("initializing an olh modification of %s: the head names instance %q", head.Key.Name, head.Key.Instance)
	}
	hasTag := olhTagged(head)
	w := radosclient.NewWriteOp()
	if !head.Exists {
		w.Create(true)
	} else {
		w.AssertExists()
		keepHeadMtime(w)
		if expectTag != nil {
			w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, expectTag)
		}
		if cond != nil {
			w.CmpXattr(meta.AttrOLHInfo, radosclient.CmpEQ, cond.info)
			if cond.noPending {
				rgw.ObjCheckAttrsPrefix(w, meta.AttrOLHPendingPrefix, true, s.release)
			}
			if cond.checkVer {
				w.CmpXattr(meta.AttrOLHVer, radosclient.CmpEQ, cond.ver)
			}
		}
	}
	switch {
	case hasTag:
		guardOLHTag(w, head)
	case head.Exists:
		w.CmpXattr(meta.AttrOLHIDTag, radosclient.CmpEQ, nil)
		self := meta.OLHInfo{Target: meta.Obj{Bucket: head.Bucket.Info.Bucket, Key: head.Key}}
		w.SetXattr(meta.AttrOLHInfo, encodeAt(self, s.release))
	}
	var idTag, olhTag []byte
	if !hasTag {
		idTag, olhTag = []byte(meta.NewOLHTag()), []byte(meta.NewOLHTag())
		w.SetXattr(meta.AttrIDTag, idTag)
		w.SetXattr(meta.AttrOLHIDTag, olhTag)
		w.SetXattr(meta.AttrOLHVer, []byte{})
	}
	now := s.now()
	opTag = meta.NewOLHOpTagFor(now, nullDataNames(head))
	if writer != "" {
		opTag = meta.NewOLHOpTagOf(now, writer)
	}
	name := meta.AttrOLHPendingPrefix + opTag
	pending := encodeAt(meta.OLHPendingInfo{Time: now}, s.release)
	w.SetXattr(name, pending)
	ver = slices.Clone(head.Attrs[meta.AttrOLHVer])
	if err = s.writeOLHHead(ctx, head, w); err != nil {
		if errors.Is(err, radosclient.ErrExists) {
			return "", nil, fmt.Errorf("initializing an olh modification of %s/%s: another writer created the head: %w", head.Bucket.Info.Bucket.Name, head.Key.Name, radosclient.ErrCanceled)
		}
		return "", nil, err
	}
	if head.Attrs == nil {
		head.Attrs = map[string][]byte{}
	}
	if !hasTag {
		head.Attrs[meta.AttrIDTag] = idTag
		head.WriteTag = string(idTag)
		head.Attrs[meta.AttrOLHIDTag] = olhTag
	}
	head.Exists = true
	head.Attrs[name] = pending
	return opTag, ver, nil
}

// olhTagged reports whether head exists with an OLH tag, which
// olhInitModification guards on and keeps; it gives any other head fresh
// write and OLH tags.
func olhTagged(head *op.ObjectState) bool {
	_, ok := head.Attrs[meta.AttrOLHIDTag]
	return ok && head.Exists
}

// olhCancelModification is olh_cancel_modification
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7754-L7797 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8417-L8460 at v20.2.4):
// it removes opTag's pending attr under the OLH tag guard, keeping the head's
// mtime (keepHeadMtime), and then, when head was read without olh.info,
// removes the head unless it has gained one or a pending attr remains, or the
// name's OLH entry stands under its tag (olhEntryStands). It is best effort: a
// failure is logged, and the pending attr expires.
func (s *Store) olhCancelModification(ctx context.Context, idx olhIndex, head *op.ObjectState, opTag string) {
	w := radosclient.NewWriteOp()
	guardOLHTag(w, head)
	keepHeadMtime(w)
	w.RmXattr(meta.AttrOLHPendingPrefix + opTag)
	err := s.writeOLHHead(ctx, head, w)
	if err == nil {
		if _, ok := head.Attrs[meta.AttrOLHInfo]; !ok && !s.olhEntryStands(ctx, idx, head) {
			rm := radosclient.NewWriteOp()
			guardOLHTag(rm, head)
			rm.CmpXattr(meta.AttrOLHInfo, radosclient.CmpEQ, nil)
			rgw.ObjCheckAttrsPrefix(rm, meta.AttrOLHPendingPrefix, true, s.release)
			rm.Remove()
			err = s.writeOLHHead(ctx, head, rm)
		}
	}
	if err != nil && !errors.Is(err, radosclient.ErrNotFound) && !errors.Is(err, radosclient.ErrCanceled) {
		slog.WarnContext(ctx, "olh modification cancel failed; its pending attr is left to expire",
			slog.String("bucket", head.Bucket.Info.Bucket.Name), slog.String("key", head.Key.Name), slog.String("op_tag", opTag), slog.Any("error", err))
	}
}

// olhEntryStands reports whether the index's OLH entry of head's name carries
// head's tag and is not marked for removal, or cannot be read. The class then
// refuses the link of any other head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1768-L1777 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1909-L1918 at v20.2.4),
// so head must stay. It has no olh.info when no replay has taken the entry's
// link, whose writer died, say, and whose pending attr has expired since. A
// link that lands after the read has its writer's pending attr on head, which
// keeps it.
func (s *Store) olhEntryStands(ctx context.Context, idx olhIndex, head *op.ObjectState) bool {
	e, err := idx.getOLH(ctx, head)
	switch {
	case errors.Is(err, radosclient.ErrNotFound), errors.Is(err, op.ErrNoSuchKey): // no entry, or no bucket
		return false
	case err != nil:
		slog.WarnContext(ctx, "could not read the olh entry of a head without a version; the head is kept",
			slog.String("bucket", head.Bucket.Info.Bucket.Name), slog.String("key", head.Key.Name), slog.Any("error", err))
		return true
	}
	return !e.PendingRemoval && e.Tag == headOLHTag(head)
}

// checkPendingOLHEntries is check_pending_olh_entries
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8904-L8934 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9650-L9680 at v20.2.4):
// it walks head's pending attrs in name order, which is the order of the
// seconds their op tags start with, and expires each stamped at least
// rgw_olh_pending_timeout_sec before the gateway's clock until the first that
// is not. An attr that does not decode is logged and stays pending. It
// returns the expired names and those still pending, each in name order.
func (s *Store) checkPendingOLHEntries(ctx context.Context, head *op.ObjectState) (expired, pending []string) {
	names := slices.Sorted(func(yield func(string) bool) {
		for name := range head.Attrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) && !yield(name) {
				return
			}
		}
	})
	now, timeout := s.now(), s.olhPendingTimeout()
	for i, name := range names {
		info, err := decodeAttr(head.Attrs[name], meta.DecodeOLHPendingInfo)
		if err != nil {
			slog.ErrorContext(ctx, "pending olh entry does not decode; skipping it",
				slog.String("bucket", head.Bucket.Info.Bucket.Name), slog.String("key", head.Key.Name), slog.String("attr", name), slog.Any("error", err))
			pending = append(pending, name)
			continue
		}
		if now.Sub(info.Time) < timeout {
			pending = append(pending, names[i:]...)
			break
		}
		expired = append(expired, name)
	}
	return expired, pending
}

// olhPendingTimeout is rgw_olh_pending_timeout_sec as the configuration holds
// it now, as radosgw reads it on each check, or its default when it cannot be
// read.
func (s *Store) olhPendingTimeout() time.Duration {
	if s.conf == nil {
		return olhPendingTimeoutDefault
	}
	d, err := s.conf.Seconds("rgw_olh_pending_timeout_sec")
	if err != nil {
		return olhPendingTimeoutDefault
	}
	return d
}

// removeOLHPendingEntries is remove_olh_pending_entries
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8936-L8967 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9682-L9713 at v20.2.4):
// it removes names from head in ops of up to olhPendingRemoveBatch, each
// under the OLH tag guard and keeping the head's mtime (keepHeadMtime). A
// batch that finds the head gone or its tag changed ends the removal as
// success: another writer has moved the head on.
func (s *Store) removeOLHPendingEntries(ctx context.Context, head *op.ObjectState, names []string) error {
	for batch := range slices.Chunk(names, olhPendingRemoveBatch) {
		w := radosclient.NewWriteOp()
		guardOLHTag(w, head)
		keepHeadMtime(w)
		for _, name := range batch {
			w.RmXattr(name)
		}
		err := s.writeOLHHead(ctx, head, w)
		if errors.Is(err, radosclient.ErrNotFound) || errors.Is(err, radosclient.ErrCanceled) {
			return nil
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// keepHeadMtime makes w, a write of an existing OLH head's attrs alone, keep
// the mtime the head holds when w lands, the Last-Modified of the null
// version whose data the head holds. radosgw's olh_cancel_modification and
// remove_olh_pending_entries send no mtime, so librados gives their ops the
// client's clock
// (https://github.com/ceph/ceph/blob/v19.2.7/src/librados/IoCtxImpl.cc#L642-L643 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/librados/IoCtxImpl.cc#L648-L649 at v20.2.4),
// which the OSD stores as the head's mtime (docs/ceph-upstream-bugs.md,
// "radosgw's removal of an OLH head's pending attr moves the null version's
// mtime"). Its OLH init, log apply and repair_olh send the mtime they read
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7811-L7812,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8442-L8443 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8297-L8298 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8474-L8475,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9188-L9189 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9043-L9044 at v20.2.4),
// which sets back the mtime of a null write landing after the read
// (docs/ceph-upstream-bugs.md, "radosgw's OLH init, replay and repair set
// back the mtime of a null write landing after their read"). The OSD leaves
// the stored mtime as it is for a zero op mtime
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L8978-L8984 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L9084-L9090 at v20.2.4),
// so a null write landing after the head was read keeps its own.
func keepHeadMtime(w *radosclient.WriteOp) { w.SetMtime(time.Time{}) }

// expireOLHPending removes head's expired pending attrs and returns the
// names still pending.
func (s *Store) expireOLHPending(ctx context.Context, head *op.ObjectState) ([]string, error) {
	expired, pending := s.checkPendingOLHEntries(ctx, head)
	if len(expired) > 0 {
		if err := s.removeOLHPendingEntries(ctx, head, expired); err != nil {
			return nil, err
		}
	}
	return pending, nil
}

// followOLH is follow_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8969-L9021 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9715-L9769 at v20.2.4):
// it expires head's old pending attrs, runs update when any remains, and
// resolves the current version from head: its key, or not found with the
// delete-marker flag set when that version is a delete marker, as v20.2.4
// sets is_dm. update's ECANCELED, the OLH tag changed in the index or on the
// head, means the OLH was removed, so it answers not found. A replay that ran
// out of passes, other writers having overtaken each (errReplayOvertaken),
// proves nothing of the OLH, and answers SlowDown, 503, which a client
// retries, where radosgw's single pass answers the version, or not found
// when another writer's guard refused it (docs/differences.md, "A replay
// keeps a version a link lists again after it read the log"). Without olh.ver
// head is no OLH (EINVAL); without olh.info it has no current version. The
// version is resolved from head as given, which radosgw's update_olh leaves
// as read, so a follow that ran update answers the version current before
// it.
func (s *Store) followOLH(ctx context.Context, head *op.ObjectState, update func(context.Context, *op.ObjectState) error) (meta.ObjKey, bool, error) {
	pending, err := s.expireOLHPending(ctx, head)
	if err != nil {
		return meta.ObjKey{}, false, err
	}
	what := head.Bucket.Info.Bucket.Name + "/" + head.Key.Name
	if len(pending) > 0 {
		switch err = update(ctx, head); {
		case errors.Is(err, errReplayOvertaken):
			return meta.ObjKey{}, false, fmt.Errorf("%w: following the olh of %s: %w", op.ErrSlowDown, what, err)
		case errors.Is(err, radosclient.ErrCanceled):
			return meta.ObjKey{}, false, fmt.Errorf("following the olh of %s: it was replaced while it was updated: %w", what, radosclient.ErrNotFound)
		case err != nil:
			return meta.ObjKey{}, false, err
		}
	}
	if _, ok := head.Attrs[meta.AttrOLHVer]; !ok {
		return meta.ObjKey{}, false, fmt.Errorf("following the olh of %s: the head has no olh.ver: %w", what, radosclient.ErrInvalid)
	}
	b, ok := head.Attrs[meta.AttrOLHInfo]
	if !ok {
		return meta.ObjKey{}, false, fmt.Errorf("following the olh of %s: the head has no olh.info: %w", what, radosclient.ErrNotFound)
	}
	info, err := decodeOLHInfo(head, b)
	if err != nil {
		return meta.ObjKey{}, false, err
	}
	if info.Removed {
		return meta.ObjKey{}, true, fmt.Errorf("following the olh of %s: the current version is a delete marker: %w", what, radosclient.ErrNotFound)
	}
	return info.Target.Key, false, nil
}

// applyOLHLog is apply_olh_log
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8409-L8566 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9155-L9312 at v20.2.4):
// it replays log, the pending log by epoch, onto head in one op that sets
// olh.ver to the last epoch, keeps the head's mtime (keepHeadMtime) and
// removes each entry's pending attr. In epoch order a LINK_OLH takes the
// current version when its epoch is above that of the link last taken, at
// first head's olh.ver, when the current version has no instance, or when its
// own instance sorts before the current one, and always after an UNLINK_OLH.
// The epoch compared with moves to each link taken, as main's does since
// 8ef9dd9ab27, and main takes every link after an unlink since 75c7b8ece79
// (https://github.com/ceph/ceph/blob/v22.0.0/src/rgw/driver/rados/rgw_rados.cc#L10063-L10078),
// where both floors compare every link with olh.ver, so that a replay of
// links another replay has applied and not yet trimmed ends on the newest
// rather than on an older one whose instance sorts first
// (docs/differences.md, "A replay compares each link with the epoch of the
// last link it took"). An UNLINK_OLH marks
// the OLH for removal until a later link; a REMOVE_INSTANCE names a version
// to remove. Those versions are removed through idx before the head op, the
// entries carrying opTag guarded on expectTag when it is not nil and every
// other writer's with keepLocked; one already gone is passed over, and any
// other failure stops the replay before the head op, as radosgw's does.
//
// A removal of a version that a later LINK_OLH of that version's data
// follows, in log or, through linkedLater, on a later page of the replay
// (replayPass), is dropped, whether or not the link is taken. The class
// logs such a link only once it has found the version's instance entry,
// and lists the version again
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1682-L1688 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1823-L1827 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1823-L1829 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1964-L1968 at v20.2.4).
// The null version's removal names its key, not the data it replaced
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1806-L1810 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1970-L1971 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1947-L1951 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2117-L2118 at v20.2.4),
// and a null link's write has put its own data in the head the two share.
// radosgw's replay removes every version its log names
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8479-L8481 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9225-L9227 at v20.2.4),
// and main's spares only a key it links after an UNLINK_OLH
// (https://github.com/ceph/ceph/blob/75c7b8ece796b813ce734a14b7354593d03d3cfc/src/rgw/driver/rados/rgw_rados.cc#L9355-L9358),
// each leaving the OLH naming a version that is gone (docs/differences.md, "A
// replay keeps the null data a later null link names" and "A replay keeps a
// named version that a later link in the same log names"). A delete
// marker's link drops nothing: the class logs a removal of its own after a
// marker that lands on a version's data. A link that lands after the replay
// read the log is not in log: the removal then finds the version listed
// again and keeps it (errRemovalRelisted, olhIndex), and the replay passes it
// over as it passes over a dropped removal. It does the same for null data
// written since it read the removal, and for null data on a head that shows
// the removal as carried out (nullSeen), which keeps the head unless a later
// removal in the log takes it. A removal another replay has
// carried out and trimmed from the log since this one read it
// (errRemovalLeftLog) shows the read overtaken: the apply ends there, with no
// later removal sent and no head op, answering 0 and ECANCELED, and the
// replay reads the log again as for an apply another writer's guard refused
// (replayOLH). After the head op, finishOLHLog
// clears the OLH marked for removal, and otherwise trims the log to the last
// epoch; it trims in place of the clear, too, while the head holds null data
// that none of the replay's removals took and whose record the index still
// holds (olhLogTail.heldNull). It returns the last epoch whenever the head op
// landed, and 0 when the replay wrote nothing; a tail that did not finish
// comes with the last epoch and an olhTailError naming the step left.
//
// A removal expectTag refuses, or the tag a record's reader holds null
// removals to (bucketOLHIndex.nullGuard; errRemovalRefused), does not stop the
// replay: it is passed over, and once the head op and the clear or trim have
// landed the refusal is returned, with the last epoch. A head op that fails
// returns its own error alone: another writer's guard refused it, and the
// entry stays in the log for the retry, or the head is gone, below. A tail
// that did not finish is returned joined with the refusal, which is then not
// final. Whatever the apply returns, it also names the versions whose removal
// it refused, so that a writer whose pass met that refusal and then lost its
// head op still answers it (finishOLHModification): the write tag the guard
// found moved never comes back.
//
// Another writer's removal of a version under a lock no delete passes
// (errRemovalLocked) is passed over in the same way, logged at Info so that
// an operator can find a version no writer comes back for, and reported to
// no one: that writer checked the lock and the write tag it holds the
// removal to, which this replay does not know, and its own check after its
// replay finishes the removal (checkRemoval). radosgw's replay removes such
// a version (docs/differences.md, "A replay keeps another writer's version
// whose object lock holds").
//
// Each version so refused or kept stays unlisted unless its writer lists it
// again or removes it, and the trim takes the only record of it from the OLH
// log. So the replay records them in the bucket's unlisted-version object
// before its head op (olhIndex.recordUnlisted), each under the op tag of the
// writer whose removal it left: refused, the writer's own removal, which its
// guard refused, or pending, another writer's, whose check after its replay
// may still remove the version and reads the record to learn that its
// removal was kept (checkRemoval). A relist lists again first only a version
// whose removals were refused and none is pending (heldNewer). A record that
// fails stops the replay there, as a removal that fails does, its log left
// for a later replay; a lifecycle pass or a bucket delete lists such a
// version again (relistUnlisted). Once the head op and the trim or clear
// have run, the replay prunes that object (olhIndex.pruneUnlisted), on a
// context its caller's end does not cut, so that its reads and writes stay
// off the head op's path; whatever it meets is logged and changes no answer.
//
// The head op is guarded on head's OLH tag and on olh.ver equal to the bytes
// head was read with, where radosgw compares olh.ver in the OSD's u64 mode,
// which librados' C API cannot send (docs/cgo-limitations.md). An apply that
// another writer has moved past answers ECANCELED and writes nothing, and so
// does one whose head another writer has removed, which the OSD answers
// ENOENT for the compares on a missing object (errOLHHeadMissing, the OSD's
// answer alone, not a pool that does not open)
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L6403-L6408 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L6472-L6477 at v20.2.4).
// A head goes only once no pending attr is left on it (clearOLHHead,
// olhCancelModification), so another replay has applied the entries this one
// read, its writer's own among them, unless they expired, and cleared the
// OLH. radosgw's apply_olh_log returns that ENOENT
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8543-L8548 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9289-L9294 at v20.2.4),
// which its set_olh and unlink_obj_instance return where they take the
// ECANCELED of the same race for success (docs/differences.md, "A versioned
// write or delete whose replay finds the OLH head removed succeeds").
func (s *Store) applyOLHLog(ctx context.Context, idx olhIndex, head *op.ObjectState, log map[uint64][]rgw.OLHLogEntry, opTag string, expectTag []byte, linkedLater map[string]bool) (uint64, []meta.ObjKey, error) {
	if len(log) == 0 {
		return 0, nil, nil
	}
	what := head.Bucket.Info.Bucket.Name + "/" + head.Key.Name
	epochs := slices.Sorted(maps.Keys(log))
	last := epochs[len(epochs)-1]
	w := radosclient.NewWriteOp()
	guardOLHTag(w, head)
	w.CmpXattr(meta.AttrOLHVer, radosclient.CmpEQ, head.Attrs[meta.AttrOLHVer])
	w.SetXattr(meta.AttrOLHVer, []byte(strconv.FormatUint(last, 10)))
	keepHeadMtime(w)

	// strict_strtoll reads olh.ver through c_str(), up to a NUL, and gives 0
	// for anything it refuses; the C++ stores the long long in a u64.
	digits, _, _ := strings.Cut(string(head.Attrs[meta.AttrOLHVer]), "\x00")
	n, _ := rgwtext.StrictStrtoll(digits)
	linkEpoch := uint64(n) //nolint:gosec // as link_epoch takes strict_strtoll's long long
	var cur rgw.ObjKey
	var deleteMarker bool
	if b, ok := head.Attrs[meta.AttrOLHInfo]; ok {
		info, err := decodeOLHInfo(head, b)
		if err != nil {
			return 0, nil, err
		}
		cur = rgw.ObjKey{Name: info.Target.Key.IndexKeyName(), Instance: info.Target.Key.Instance}
		deleteMarker = info.Removed
	}
	var removals []rgw.OLHLogEntry
	var ownNull bool
	var link, remove bool
	for _, epoch := range epochs {
		for _, e := range log[epoch] {
			switch e.Op {
			case rgw.OLHOpRemoveInstance:
				removals = append(removals, e)
				ownNull = ownNull || opTag != "" && e.OpTag == opTag && e.Key.Instance == ""
			case rgw.OLHOpLinkOLH:
				if dataLink(e) {
					removals = slices.DeleteFunc(removals, func(r rgw.OLHLogEntry) bool { return r.Key.Instance == e.Key.Instance })
				}
				if remove || linkEpoch < epoch || cur.Instance == "" || cur.Instance > e.Key.Instance {
					link, remove = true, false
					cur, deleteMarker, linkEpoch = e.Key, e.DeleteMarker, epoch
				}
			case rgw.OLHOpUnlinkOLH:
				link, remove = false, true
			default:
				return 0, nil, fmt.Errorf("%w: replaying the olh log of %s: epoch %d has op %d", op.ErrUnknown, what, epoch, e.Op)
			}
			w.RmXattr(meta.AttrOLHPendingPrefix + e.OpTag)
		}
	}
	removals = slices.DeleteFunc(removals, func(r rgw.OLHLogEntry) bool { return linkedLater[r.Key.Instance] })
	if b, ok := idx.(*bucketOLHIndex); ok && ownNull {
		b.nullSeen.ownPassed = !slices.ContainsFunc(removals, func(r rgw.OLHLogEntry) bool { return r.OpTag == opTag && r.Key.Instance == "" })
	}
	if b, ok := idx.(*bucketOLHIndex); ok && b.nullGuard != nil && slices.ContainsFunc(removals, func(r rgw.OLHLogEntry) bool {
		return r.Key.Instance == "" && !b.judged[r.OpTag]
	}) {
		return 0, nil, fmt.Errorf("replaying the olh log of %s: %w", what, errRemovalUnjudged)
	}
	if link {
		target := meta.OLHInfo{Target: meta.Obj{Bucket: head.Bucket.Info.Bucket, Key: indexToObjKey(cur)}, Removed: deleteMarker}
		w.SetXattr(meta.AttrOLHInfo, encodeAt(target, s.release))
	}
	var refused error
	var keepHead, keepNew, nullTaken, relist bool
	tag := append([]byte{}, head.Attrs[meta.AttrIDTag]...)
	var unlisted, ownRefused []meta.ObjKey
	var recorded []unlistedVersion
	if b, ok := idx.(*bucketOLHIndex); ok {
		b.nullSeen.page(head, removals)
	}
	for _, e := range removals {
		own := opTag != "" && e.OpTag == opTag
		var guard []byte
		if expectTag != nil && own {
			guard = expectTag
		}
		key := indexToObjKey(e.Key)
		gone := false
		if b, ok := idx.(*bucketOLHIndex); ok && b.nullGuard != nil && key.Instance == "" {
			guard, gone = b.nullGuard, b.nullGone && !storesNull(head)
		}
		if b, ok := idx.(*bucketOLHIndex); ok {
			b.nullSeen.removing, b.nullSeen.own, b.nullSeen.relist = e, own, false
			b.nullSeen.marker = slices.ContainsFunc(log[e.Epoch], func(l rgw.OLHLogEntry) bool {
				return l.Op == rgw.OLHOpLinkOLH && l.DeleteMarker && l.OpTag == e.OpTag
			})
		}
		var err error
		if !gone {
			err = idx.removeInstance(ctx, key, guard, !own)
		}
		switch {
		case err == nil, errors.Is(err, radosclient.ErrNotFound), errors.Is(err, op.ErrNoSuchKey):
			if key.Instance == "" {
				nullTaken, keepNew = true, false
				if !gone {
					tag = []byte{}
				}
				if b, ok := idx.(*bucketOLHIndex); ok && err != nil {
					tag = b.nullSeen.left
				}
			}
		case guard != nil && errors.Is(err, errRemovalRefused):
			refused = errors.Join(refused, fmt.Errorf("replaying the olh log of %s: removing version %q: %w", what, key.Instance, err))
			keepHead = keepHead || key.Instance == ""
			unlisted, ownRefused = append(unlisted, key), append(ownRefused, key)
			recorded = append(recorded, unlistedVersion{key: key, opTag: e.OpTag, state: removalRefused})
		case errors.Is(err, errRemovalRelisted):
			if b, ok := idx.(*bucketOLHIndex); ok && own && errors.Is(err, errRemovalRecorded) {
				b.nullSeen.ownRecorded = true
			}
			slog.DebugContext(ctx, "a replay passes over a removal a link has listed the version again since",
				slog.Any("error", err),
				slog.String("bucket", head.Bucket.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance),
				slog.String("op_tag", e.OpTag))
			keepNew = keepNew || key.Instance == ""
			if b, ok := idx.(*bucketOLHIndex); ok && own && key.Instance == "" {
				b.nullSeen.ownPassed = true
			}
			if b, ok := idx.(*bucketOLHIndex); ok && b.nullSeen.relist {
				unlisted, relist = append(unlisted, key), true
				recorded = append(recorded, unlistedVersion{key: key, opTag: e.OpTag, state: removalRefused})
			}
		case errors.Is(err, errRemovalLeftLog):
			// Another replay has trimmed the log this one read, so the rest
			// of what it read may be gone too: the pass ends before its next
			// removal, writing nothing more, and the replay reads the log
			// again (replayOLH).
			return 0, ownRefused, fmt.Errorf("replaying the olh log of %s: removing version %q: %w: %w", what, key.Instance, err, radosclient.ErrCanceled)
		case !own && errors.Is(err, errRemovalLocked):
			slog.InfoContext(ctx, "a replay keeps another writer's version under a lock no delete passes, leaving its removal to that writer",
				slog.String("bucket", head.Bucket.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance),
				slog.String("op_tag", e.OpTag))
			keepHead = keepHead || key.Instance == ""
			unlisted = append(unlisted, key)
			recorded = append(recorded, unlistedVersion{key: key, opTag: e.OpTag, state: removalPending})
		default:
			return 0, ownRefused, fmt.Errorf("replaying the olh log of %s: removing version %q: %w", what, key.Instance, err)
		}
	}
	if len(unlisted) > 0 {
		if err := idx.recordUnlisted(ctx, head, recorded); err != nil {
			return 0, ownRefused, fmt.Errorf("replaying the olh log of %s: %w", what, err)
		}
	}
	if err := s.writeOLHHead(ctx, head, w); err != nil {
		if errors.Is(err, errOLHHeadMissing) {
			// The replay that cleared the OLH removed every version this
			// one's expectTag refused but one whose object lock it kept,
			// which the writer's check after its replay finds
			// (checkRemoval), so the refusal dropped here leaves no other
			// version stored, unless this writer's pending attr expired
			// first: that replay then never applied this one's entries,
			// and the refused version stays (docs/ceph-upstream-bugs.md,
			// "cls_rgw's bucket_clear_olh drops a pending log no replay
			// read"). Only a delete given DeleteParams.Expect sets
			// expectTag.
			return 0, ownRefused, fmt.Errorf("replaying the olh log of %s: another replay removed its head: %w", what, radosclient.ErrCanceled)
		}
		return 0, ownRefused, err
	}
	keepHead = keepHead || keepNew
	t := olhLogTail{
		last: last, clear: remove, keep: refused != nil, keepHead: keepHead,
		heldNull: !keepHead && !nullTaken && (holdsNullData(head) || head.Manifest != nil), tag: tag, opTag: opTag,
	}
	err := s.finishOLHLog(ctx, idx, head, t)
	if relist && err == nil {
		s.relistKept(ctx, head)
	}
	if len(unlisted) > 0 {
		idx.pruneUnlisted(context.WithoutCancel(ctx), unlisted)
	}
	if err != nil {
		return last, ownRefused, errors.Join(err, refused)
	}
	return last, ownRefused, refused
}

// olhLogTail is the step that ends a replay once its head op has written
// last to olh.ver: the clear of an OLH the replay left without a version,
// or otherwise the log's trim to last. keep is set while a removal the
// writer's expected write tag refused is pending, keepHead when that
// removal, or another writer's the replay passed over for its object lock,
// was the null version's, whose data is the OLH head's, heldNull when the
// head as the replay read it holds null data that none of its removals
// took, by its manifest or its ETag, and opTag is the writer's op tag, which its
// entries in the log carry. tag is the head's write tag once the removals are
// over: none where one took the null version's data, which takes the tag with
// it, and as it was read last where the data was gone.
type olhLogTail struct {
	last     uint64
	clear    bool
	keep     bool
	keepHead bool
	heldNull bool
	tag      []byte
	opTag    string
}

// olhTailError is a replay whose head op landed but whose tail did not
// finish: tail is the step left, which finishOLHLog runs again.
type olhTailError struct {
	tail olhLogTail
	err  error
}

func (e *olhTailError) Error() string { return e.err.Error() }

func (e *olhTailError) Unwrap() error { return e.err }

// finishOLHLog runs t on head's log, the tail of a replay whose head op has
// landed, and is how a caller runs again the tail an olhTailError names. A
// clear or trim that answers ECANCELED, another writer having moved on
// first, is success, but for a clear that another writer's pending attr
// refuses while t.keep is set: the trim follows it, which radosgw's replay,
// with no refusal to keep, never runs after a clear_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8550-L8563 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9296-L9309 at v20.2.4).
// The head op holds every entry up to t.last, and the class refuses the
// trim only on an olh_tag the index entry no longer carries
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2102-L2105 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2243-L2246 at v20.2.4),
// which does not prove the writer's entries left: settleOLHRefusal decides
// such a refused trim while t.keep is set. A clear or trim that fails
// otherwise, the clear's expiry included, returns an olhTailError naming
// the step left: the clear, or the trim. With t.keepHead the trim takes the
// clear's place: the clear removes the OLH head object, which holds the null
// version's data the refusal or its object lock kept, where radosgw's replay
// has removed that data before its clear.
//
// With t.heldNull the clear first reads the null data's record
// (nullDataStored), and while the index holds it the trim takes the clear's
// place too, the head kept: no removal left in the log names such data, as
// none does once an earlier delete's refusal has been trimmed, and the
// clear's removal of the head would take it and leave its record counted in
// the index, where no request reaches it. Whatever the record says, the clear
// keeps null data under a lock no delete passes (clearOLHHead). A clear refused
// where the head held null data is followed by the trim, the head kept. Null
// data with no record marked as existing and no such lock, which a write whose
// index completion failed leaves, goes with the head, as radosgw's clear takes
// it.
//
// radosgw never reaches that state: the class's link of a null delete
// marker over null data logs the data's removal in the same call
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1705-L1734 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1806-L1810 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1846-L1875 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1947-L1951 at v20.2.4),
// which its replay carries out unguarded
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8530-L8541 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9276-L9287 at v20.2.4).
// A read that fails returns an olhTailError naming the clear, whose run
// again reads once more.
func (s *Store) finishOLHLog(ctx context.Context, idx olhIndex, head *op.ObjectState, t olhLogTail) error {
	what := head.Bucket.Info.Bucket.Name + "/" + head.Key.Name
	if t.keepHead {
		t.clear = false
	}
	if t.clear && t.heldNull {
		stored, err := idx.nullDataStored(ctx, head)
		if err != nil {
			return &olhTailError{tail: t, err: fmt.Errorf("replaying the olh log of %s: reading the record of the null data its head holds before clearing it: %w", what, err)}
		}
		if stored {
			t.clear = false
		}
	}
	if t.clear {
		err := s.clearOLHHead(ctx, idx, head, t.last, t.heldNull, t.tag)
		switch {
		case err == nil:
			return nil
		case !errors.Is(err, radosclient.ErrCanceled):
			return &olhTailError{tail: t, err: fmt.Errorf("replaying the olh log of %s: clearing it at epoch %d: %w", what, t.last, err)}
		case !t.keep && !t.heldNull:
			return nil
		}
		// Another writer came between the head op and the clear, so the
		// refused entry is still in the log, where the next replay would
		// remove the version unguarded; or the head holds null data the clear
		// keeps, which the trim leaves.
		t.clear = false
	}
	err := idx.trimLog(ctx, head, t.last)
	switch {
	case err == nil:
		return nil
	case !errors.Is(err, radosclient.ErrCanceled):
		return &olhTailError{tail: t, err: fmt.Errorf("replaying the olh log of %s: trimming it to epoch %d: %w", what, t.last, err)}
	case !t.keep:
		return nil
	}
	return s.settleOLHRefusal(ctx, idx, head, t)
}

// settleOLHRefusal decides a trim that the class refused, while a refused
// removal is pending, because the index's OLH entry no longer carries head's
// OLH tag. The class's set_tag replaces only the tag
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1563-L1565 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1690-L1692 at v20.2.4),
// and a link re-tags an OLH entry whose pending_removal is set, keeping its
// pending log
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1768-L1777 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1909-L1918 at v20.2.4),
// so the writer's entries may still be in it, where the new writer's
// replay removes the version unguarded. The refusal is final when getOLH
// finds no entry, or an entry whose pending log holds nothing carrying
// t.opTag; otherwise it is errRefusalUnsettled. A getOLH that fails returns
// an olhTailError naming the trim, whose run again checks once more.
func (s *Store) settleOLHRefusal(ctx context.Context, idx olhIndex, head *op.ObjectState, t olhLogTail) error {
	what := head.Bucket.Info.Bucket.Name + "/" + head.Key.Name
	e, err := idx.getOLH(ctx, head)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return nil
	case err != nil:
		return &olhTailError{tail: t, err: fmt.Errorf("replaying the olh log of %s: reading its olh entry after a refused trim: %w", what, err)}
	}
	for _, entries := range e.PendingLog {
		for _, le := range entries {
			if le.OpTag == t.opTag {
				return fmt.Errorf("replaying the olh log of %s: its olh entry carries tag %q: %w", what, e.Tag, errRefusalUnsettled)
			}
		}
	}
	return nil
}

// clearOLHHead is clear_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8583-L8634 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9329-L9380 at v20.2.4),
// which removes an OLH left with no version: it expires head's old pending
// attrs, removes the head under its OLH tag, olh.ver equal to ver and no
// pending attr, then clears the name's OLH entry from the index. A removal
// those guards refuse is ECANCELED, the index left alone, and so is one that
// fails otherwise or whose outcome is unknown: the head may still be there,
// and a writer's link that landed on it since would go with the entry. The
// log stays, and the next replay carries out the clear. clear_olh clears the
// index after any failure but ECANCELED (docs/ceph-upstream-bugs.md,
// "radosgw's clear_olh clears the index's OLH entry after a failed head
// removal"). A head already gone still clears it. The decimal ver is the bytes
// radosgw's u64 compare matches, as an apply writes olh.ver.
//
// The head goes only while it carries tag, the write tag it was read with, or
// none, given as empty, once the caller's removal of the null version took the
// tag with the data. So null data stored since, whose write answered 503 and has
// taken its pending attr back, refuses the removal, as does a lock written since,
// and that is ECANCELED too.
//
// data is that head, as read, holds null data the caller leaves to the
// clear. Data under a lock no delete passes (lockHolds) is never removed,
// whatever its index record says: the clear answers ECANCELED with nothing
// written. The tails of any other go to the GC once the head is gone. radosgw's
// clear compares neither lock nor tag, removes the head whatever it holds, and
// queues nothing.
func (s *Store) clearOLHHead(ctx context.Context, idx olhIndex, head *op.ObjectState, ver uint64, data bool, tag []byte) error {
	if data && s.lockHolds(head) {
		return fmt.Errorf("%w: %s/%s holds null data under an object lock, which the clear keeps",
			radosclient.ErrCanceled, head.Bucket.Info.Bucket.Name, head.Key.Name)
	}
	if _, err := s.expireOLHPending(ctx, head); err != nil {
		return err
	}
	rm := radosclient.NewWriteOp()
	guardOLHTag(rm, head)
	rm.CmpXattr(meta.AttrOLHVer, radosclient.CmpEQ, []byte(strconv.FormatUint(ver, 10)))
	rgw.ObjCheckAttrsPrefix(rm, meta.AttrOLHPendingPrefix, true, s.release)
	rm.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, tag)
	rm.Remove()
	err := s.writeOLHHead(ctx, head, rm)
	if errors.Is(err, radosclient.ErrCanceled) {
		return err
	}
	if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		slog.WarnContext(ctx, "olh head removal failed; leaving its index entry to the next replay",
			slog.String("bucket", head.Bucket.Info.Bucket.Name), slog.String("key", head.Key.Name), slog.Any("error", err))
		return fmt.Errorf("removing the olh head of %s/%s: %w: %w", head.Bucket.Info.Bucket.Name, head.Key.Name, radosclient.ErrCanceled, err)
	}
	if err == nil && data && head.Manifest != nil {
		s.completeAtomicModification(ctx, head.Bucket, head.Key, head)
	}
	// With the head gone no replay comes back for the entry, so a request that
	// ends here still clears it.
	if err = idx.clear(context.WithoutCancel(ctx), head); err != nil {
		return fmt.Errorf("clearing the olh index entry of %s/%s: %w", head.Bucket.Info.Bucket.Name, head.Key.Name, err)
	}
	return nil
}

// repairOLH is repair_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8275-L8324 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9021-L9070 at v20.2.4),
// for a head whose OLH tag the index no longer has, as a multisite sync
// defect once left heads (https://tracker.ceph.com/issues/37792): unless the
// index's OLH entry already carries head's tag, it rewrites olh.idtag and
// olh.info from that entry under the old tag's guard, keeping the head's
// mtime (keepHeadMtime), and in the same op removes the pending attr of opTag,
// when not "". head then carries both. An entry that holds no version gives the
// head its tag alone. It reports whether it wrote the head.
func (s *Store) repairOLH(ctx context.Context, idx olhIndex, head *op.ObjectState, opTag string) (bool, error) {
	e, err := idx.getOLH(ctx, head)
	if err != nil {
		return false, fmt.Errorf("repairing the olh of %s/%s: reading its index entry: %w", head.Bucket.Info.Bucket.Name, head.Key.Name, err)
	}
	if e.Tag == rgwBlStr(head.Attrs[meta.AttrOLHIDTag]) {
		return false, nil
	}
	if err := s.tagOLHHead(ctx, head, e, opTag, 0); err != nil {
		return false, err
	}
	return true, nil
}

// tagOLHHead is repairOLH's op: it gives head e's OLH tag and version, and
// removes opTag's pending attr when not "". A version other than 0 is the object
// version the op requires of the head.
func (s *Store) tagOLHHead(ctx context.Context, head *op.ObjectState, e rgw.OLHEntry, opTag string, version uint64) error {
	w := radosclient.NewWriteOp()
	if version != 0 {
		w.AssertVersion(version)
	}
	guardOLHTag(w, head)
	keepHeadMtime(w)
	w.SetXattr(meta.AttrOLHIDTag, []byte(e.Tag))
	var info []byte
	if e.Exists {
		info = encodeAt(meta.OLHInfo{Target: meta.Obj{Bucket: head.Bucket.Info.Bucket, Key: indexToObjKey(e.Key)}, Removed: e.DeleteMarker}, s.release)
		w.SetXattr(meta.AttrOLHInfo, info)
	}
	if opTag != "" {
		w.RmXattr(meta.AttrOLHPendingPrefix + opTag)
	}
	if err := s.writeOLHHead(ctx, head, w); err != nil {
		return err
	}
	head.Attrs[meta.AttrOLHIDTag] = []byte(e.Tag)
	if info != nil {
		head.Attrs[meta.AttrOLHInfo] = info
	}
	return nil
}

// guardOLHTag is bucket_index_guard_olh_op
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8178-L8182 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8924-L8928 at v20.2.4):
// the head's olh.idtag must still be what head was read with, absent read as
// empty.
func guardOLHTag(w *radosclient.WriteOp, head *op.ObjectState) {
	w.CmpXattr(meta.AttrOLHIDTag, radosclient.CmpEQ, head.Attrs[meta.AttrOLHIDTag])
}

// errOLHHeadMissing marks an ENOENT the OSD answered for an op on an OLH
// head, which is then missing, apart from one a pool that does not open
// answers.
var errOLHHeadMissing = errors.New("the olh head is missing")

// writeOLHHead runs w on head's object. An ENOENT the op answers wraps
// errOLHHeadMissing too.
func (s *Store) writeOLHHead(ctx context.Context, head *op.ObjectState, w *radosclient.WriteOp) error {
	ref, err := s.headRef(ctx, head.Bucket, head.Key)
	if err != nil {
		return err
	}
	if _, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone); err != nil {
		if errors.Is(err, radosclient.ErrNotFound) {
			err = fmt.Errorf("%w: %w", errOLHHeadMissing, err)
		}
		return fmt.Errorf("writing the olh head of %s/%s: %w", head.Bucket.Info.Bucket.Name, head.Key.Name, err)
	}
	return nil
}

// decodeOLHInfo is decode_olh_info
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8397-L8407 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9143-L9153 at v20.2.4),
// whose failure is radosgw's -EIO.
func decodeOLHInfo(head *op.ObjectState, b []byte) (meta.OLHInfo, error) {
	info, err := decodeAttr(b, meta.DecodeOLHInfo)
	if err != nil {
		return meta.OLHInfo{}, fmt.Errorf("%w: decoding the olh info of %s/%s: %w", op.ErrUnknown, head.Bucket.Info.Bucket.Name, head.Key.Name, err)
	}
	return info, nil
}

// indexToObjKey is rgw_obj_key's constructor from an index key, which an
// rgw_obj built from one runs: the name through parse_index_key, the
// instance as it is.
func indexToObjKey(k rgw.ObjKey) meta.ObjKey {
	name, ns := parseIndexKey(k.Name)
	return meta.ObjKey{Name: name, Instance: k.Instance, NS: ns}
}

// relistKept lists again the null data of head's key, which a replay kept from a
// removal logged for older data and has recorded (recordUnlisted): the class
// took its list entry with the removal. A relist that fails leaves the record to
// a lifecycle pass.
func (s *Store) relistKept(ctx context.Context, head *op.ObjectState) {
	rec := head.Bucket
	v := olhHeadKey(head.Key)
	if err := s.runRelist(ctx, rec, v, s.relistNull); err != nil {
		slog.WarnContext(ctx, "listing again null data that a removal logged for older data took off the listing failed; a lifecycle pass or a bucket delete lists it",
			slog.String("version", versionName(rec, v)), slog.Any("error", err))
	}
}
