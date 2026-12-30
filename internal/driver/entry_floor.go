package driver

import (
	"context"
	"fmt"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The class writes the version of every completion and cancel onto the entry,
// one it skips as stale included
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1080-L1094 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1215-L1229 at v20.2.4),
// and applies any that is newer than what it finds there. A cancel at radosgw's
// -1:0, or a stale completion, so clears the way for a completion older than one
// that has landed: a removed version's entry is made again without a head, or
// an older write is listed in place of the one stored (docs/ceph-upstream-bugs.md,
// "cls_rgw complete_op writes a stale epoch back when it cancels").
//
// So a cancel, the completion of a write that rewrites an entry in place
// (indexOp.inPlace) and one that can land among others that
// its head write knew nothing of (indexOp.onStored) are decided on the entry
// as read and sent in an op that compares it (settle). Nothing can land between
// the two: the op is refused then, and decided again.

// errVersionTaken ends the completion of a write in place whose version a
// removal took once the write's head had landed.
var errVersionTaken = fmt.Errorf("%w: a removal took the version before its index completion", op.ErrNoSuchKey)

// errNotPending ends a completion whose op the entry holds no more. It is the
// class's own answer to one.
var errNotPending = fmt.Errorf("%w: the index entry no longer holds the op", radosclient.ErrInvalid)

// ownEntry reads the entry that the class finds for x's key: the plain key's,
// or behind a version marker the null data's, or a version's own, and with header
// the shard's header. It is one read of the shard, and waits for no completion of
// the name's, so that one can call it.
func (x *indexOp) ownEntry(ctx context.Context, header bool) (e ownedEntry, err error) {
	k := x.clsKey()
	keys := []string{rgw.InstanceIndexKey(k, false)}
	if k.Instance == "" {
		keys = []string{k.Name, keys[0]}
	}
	stored, h, err := x.stored(ctx, keys, header)
	if err != nil {
		return e, err
	}
	e.header = h
	for _, idx := range keys {
		e.DirEntry, e.bi = rgw.DirEntry{}, rgw.BIEntry{Idx: idx, Data: stored[idx]}
		if len(e.bi.Data) == 0 {
			return e, nil
		}
		if e.DirEntry, err = decodeDirEntry(e.bi.Data); err != nil || e.Flags&rgw.FlagVerMarker == 0 {
			break
		}
	}
	return e, err
}

// listEntry reads the list entry that en, a version's, names, without a value
// where there is none.
func (x *indexOp) listEntry(ctx context.Context, en rgw.DirEntry) (rgw.BIEntry, error) {
	bi := rgw.BIEntry{Idx: rgw.ListIndexKey(en.Key, en.VersionedEpoch)}
	stored, _, err := x.stored(ctx, []string{bi.Idx}, false)
	bi.Data = stored[bi.Idx]
	return bi, err
}

// stored reads the omap values of keys on x's shard, and with header its header,
// nil without, in one op.
func (x *indexOp) stored(ctx context.Context, keys []string, header bool) (vals map[string][]byte, h *rgw.DirHeader, err error) {
	err = x.readMoved(ctx, func(sh indexShard) error {
		r := radosclient.NewReadOp()
		got := r.OmapGetValsByKeys(keys)
		var list *rgw.ListResult
		if header {
			list = rgw.GetDirHeader(r, x.s.release)
		}
		if _, rerr := sh.pool.Read(ctx, sh.oid, r, radosclient.OpFlagNone); rerr != nil {
			return rerr
		}
		vals = got.Values
		if !header {
			return nil
		}
		ret, rerr := list.Result()
		if rerr != nil {
			return fmt.Errorf("%w: the header of index shard %s: %w", op.ErrUnknown, sh.oid, rerr)
		}
		h = &ret.Dir.Header
		return nil
	})
	return vals, h, err
}

// settleSync is settle on the reshard-guarded path, behind the completions
// submitted for x's name before it, as sendSync sends its own.
func (x *indexOp) settleSync(ctx context.Context, c rgw.CompleteOp, landing bool) error {
	m := x.s.w.completions
	var comp *completion
	defer func() { m.answeredAwaited(comp) }()
	return x.guardReshard(ctx, func(indexShard) error {
		switch waited, err := m.awaitCompleted(ctx, x.waitKey()); {
		case err != nil:
			return err
		case waited:
			// One completion wakes all that wait for it. The schedules draw which of
			// them takes the entry's turn first.
			if err := x.s.condBackoff(ctx, 0); err != nil {
				return err
			}
		}
		if comp == nil {
			comp = m.awaited(x, c)
		}
		return x.settle(ctx, c, landing)
	})
}

// settled is what c goes as on en, the entry as read, which holds x's op.
//
// The ADD of a write in place goes as a cancel where the class would skip it.
// It does too where a removal took what the write rewrote. The entry tells while
// it has the removal's version. One that does not exist at an older version, or
// at none, tells nothing: the prepare makes such an entry where there was none,
// a write whose completion is on its way leaves it so, and a radosgw's cancel
// puts a removal's back to that. An entry of another pool's version is one that
// such a cancel put back, over a newer write perhaps. The head decides these. It
// is read after the entry, and a removal prepares its op before it takes the
// head, so one that the read of the head misses either is pending on the entry
// already, and its completion takes the entry later, or changes it and refuses
// the op.
//
// The head decides one of onStored too, whatever the entry has: the entry of a
// newer write can have been put back by an older completion. A DEL goes where the
// head holds no data, and an ADD where the data is its own (overtaken). A DEL that
// found nothing has the version of the removal before it, or a later one if others
// have written to the placement group since. Both are decided alike.
//
// taken is errVersionTaken when the version's data is gone. An ADD that a newer
// write has overtaken is no failure: the entry is that write's, whose head holds
// what this one wrote or replaced it.
func (x *indexOp) settled(c rgw.CompleteOp, en rgw.DirEntry, readHead func() (*op.ObjectState, error)) (send rgw.CompleteOp, taken, err error) {
	cancel := canceling(c, en)
	skipped := skips(c.Ver, en.Ver) && (!x.foundNothing || c.Ver != en.Ver)
	switch {
	case c.Op == rgw.OpCancel:
		return cancel, nil, nil
	case skipped && (en.Exists || !x.inPlace):
		return cancel, nil, nil
	case skipped:
		return cancel, errVersionTaken, nil
	case en.Exists && en.Ver.Pool == c.Ver.Pool && !x.onStored():
		return c, nil, nil
	}
	head, err := readHead()
	if err != nil {
		return c, nil, fmt.Errorf("reading the head over an index entry that does not tell whether it is there: %w", err)
	}
	gone := !head.Exists || x.obj.Key.Instance == "" && !storesNull(head)
	switch {
	case gone && c.Op == rgw.OpDel:
		return c, nil, nil
	case c.Op == rgw.OpDel:
		return cancel, nil, nil
	case gone && x.inPlace:
		return cancel, errVersionTaken, nil
	case gone:
		return cancel, nil, nil
	case x.inPlace && en.Exists && en.Ver.Pool != c.Ver.Pool && rawTag(head, meta.AttrIDTag) != x.tag+"\x00":
		return cancel, nil, nil
	case x.overtaken(head, en):
		return cancel, nil, nil
	}
	return c, nil, nil
}

// skips reports whether the class skips a completion at ver on an entry at has.
func skips(ver, has rgw.EntryVer) bool {
	return ver.Pool == has.Pool && ver.Epoch != 0 && ver.Epoch <= has.Epoch
}

// canceling is c as a cancel that leaves en, the entry it is sent on, its
// version. It keeps the entries that c removes besides (RemoveObjs), which the
// class removes for a cancel too.
func canceling(c rgw.CompleteOp, en rgw.DirEntry) rgw.CompleteOp {
	c.Op, c.Ver, c.Meta = rgw.OpCancel, en.Ver, rgw.DirEntryMeta{Category: rgw.CategoryNone}
	return c
}

// unlowered is c, a completion about to be sent on en with en compared, or the
// cancel that does what the class makes of c where it skips it, without c's
// lower version.
func unlowered(c rgw.CompleteOp, en rgw.DirEntry) rgw.CompleteOp {
	if skips(c.Ver, en.Ver) {
		return canceling(c, en)
	}
	return c
}

// removing is c, the DEL of an op whose removal left no version to complete it
// at, as it is sent on en with en compared: one above en's version, which leaves
// nothing older a way in while another op is pending. The removal of the data
// that en has came after the write en is of, and so did every write since come
// after the removal, so none has that version or a lower one. An entry that does
// not exist has nothing left to remove, and the DEL is a cancel.
func removing(c rgw.CompleteOp, en rgw.DirEntry) rgw.CompleteOp {
	switch {
	case !en.Exists:
		return canceling(c, en)
	case en.Ver.Epoch != 0:
		c.Ver = rgw.EntryVer{Pool: en.Ver.Pool, Epoch: en.Ver.Epoch + 1}
	}
	return c
}
