package driver

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The null version's data entry is one entry for every write of that version,
// and the class's DEL completion takes it whoever made it last: a completion
// is refused only when its epoch is not above the entry's
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1080-L1094 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1215-L1229 at v20.2.4),
// and any stale completion, or a radosgw's cancel, puts the entry's epoch back
// (docs/ceph-upstream-bugs.md, "cls_rgw complete_op writes a stale epoch back
// when it cancels"). So a removal that ended before a null write could take the
// entry that write made, and leave its data in no listing. A replay's removal
// therefore ends its index op on the entry as it read it (completeNullDel).

// completeNullDel is completeDelSync for the null version's data: x's prepared
// DEL ends in an op that compares the data entry with the entry it was decided
// on, and a refused compare decides again.
//
// The entry decides alone while it is the one x's prepare compared but for its
// pending ops: no write has completed on it since, and the DEL's completion
// leaves a write still pending its op, whose completion makes the entry again.
// Any other entry is judged by the head, read after it. A null write prepares
// its entry before it writes the head, so a head without data means that every
// later write changes the entry, which refuses the op, or has its op pending on
// it. Data on the head is a write's that landed since the removal, or whose
// entry may be this one, and the DEL is canceled, at the entry's own version
// (canceling).
//
// An entry that x's op is no longer pending on was settled by a reader of the
// version's record (finishNullRemoval, clearStaleRemovals), and nothing is
// left to send.
func (x *indexOp) completeNullDel(ctx context.Context, ver rgw.EntryVer, removedMtime time.Time) error {
	var prepared *rgw.DirEntry
	if len(x.prepareCmps) > 0 {
		en, err := decodeDirEntry(x.prepareCmps[0].Data)
		if err != nil {
			return err
		}
		prepared = &en
	}
	b := &bucketOLHIndex{x: x}
	for i := range olhAttempts {
		var en rgw.DirEntry
		var bi rgw.BIEntry
		var err error
		if i == 0 && x.readback != nil {
			bi = *x.readback
			en, err = decodeDirEntry(bi.Data)
		} else {
			en, bi, err = b.dataEntry(ctx, x.obj.Key)
		}
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return nil
		case err != nil:
			return err
		case !pendingUnder(en, x.tag):
			return nil
		}
		c := x.completion(rgw.OpDel, ver, rgw.DirEntryMeta{Category: rgw.CategoryNone, Mtime: removedMtime})
		if prepared == nil || !unchangedButPending(en, *prepared) {
			head, herr := x.s.readOLHHead(ctx, x.rec, x.obj.Key)
			if herr != nil {
				return fmt.Errorf("reading the head over a changed index entry: %w", herr)
			}
			if storesNull(head) {
				c = canceling(c, en)
			}
		}
		if err = x.completeComparing(ctx, []rgw.BIEntry{bi}, unlowered(c, en)); !errors.Is(err, radosclient.ErrCanceled) {
			return err
		}
	}
	return fmt.Errorf("%w: the index entry changed under each of %d completions", radosclient.ErrCanceled, olhAttempts)
}

// readBack reads the null version's data entry as x's prepare left it, at the
// key the prepare compared, one read where dataEntry takes two, for
// completeNullDel to compare. It runs beside the removal's head op, so that it
// adds no step to a replay nothing raced: until the replay has trimmed the log,
// another replay that read the removal there can carry it out again, on a null
// write that landed since. Whichever of the two ends first, an entry read after
// a write completed on it is not the one the prepare compared, and is judged by
// the head. A read that fails leaves the completion to read the entry itself.
func (x *indexOp) readBack(ctx context.Context) {
	if x.blind() || len(x.prepareCmps) == 0 {
		return
	}
	err := x.readShard(ctx, func(sh indexShard) error {
		en, bi, err := x.dirEntryBI(ctx, sh, rgw.ObjKey{Name: x.prepareCmps[0].Idx}, rgw.BIIndexPlain)
		if err == nil && pendingUnder(en, x.tag) {
			x.readback = &bi
		}
		return err
	})
	if err != nil {
		slog.DebugContext(ctx, "reading an index entry back after its removal's prepare failed; the completion reads it",
			slog.String("bucket", x.rec.Info.Bucket.Name), slog.String("key", x.obj.Key.Name), slog.Any("error", err))
	}
}

// completeComparing sends c, a completion or cancel on x's shard, in an op that
// compares cmps, index entries as read, one without a value as absent, and
// answers ErrCanceled, nothing written, when one changed.
func (x *indexOp) completeComparing(ctx context.Context, cmps []rgw.BIEntry, c rgw.CompleteOp) error {
	return x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
		for _, e := range cmps {
			w.OmapCmp(e.Idx, radosclient.CmpEQ, e.Data)
		}
		rgw.BucketCompleteOp(w, c, x.s.release)
	})
}

// nullDataTaken answers a removal of key's null data that another replay's has
// carried out already: st, the head as read since the removal was read from the
// log, holds none. It answers nil when the caller's removal is to go on, as for
// an entry that exists with no DEL pending on it, and otherwise the caller sends
// none:
//   - op.ErrNoSuchKey: the data is gone, and so is its entry, or the entry does
//     not exist or has the other replay's DEL pending, whose completion takes it
//     out. An entry that exists is first made one that does not, or a replay
//     that stopped there would leave the bucket charged for the data once this
//     one has trimmed the log. The entry is read before the head and compared,
//     as completeNullDel's is.
//   - errRemovalRelisted: the head holds null data again, a later write's, or
//     the version is listed again. The logged removal names neither.
func (b *bucketOLHIndex) nullDataTaken(ctx context.Context, key meta.ObjKey, st *op.ObjectState) error {
	if key.Instance != "" || storesNull(st) {
		return nil
	}
	s, rec := b.x.s, b.x.rec
	what := versionName(rec, key)
	gone := fmt.Errorf("%w: another replay has taken the data of %s", op.ErrNoSuchKey, what)
	taken := false
	for range olhAttempts {
		en, bi, err := b.dataEntry(ctx, key)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return gone
		case err != nil:
			return fmt.Errorf("reading the index entry of %s before its removal: %w", what, err)
		case en.Exists && !taken && len(pendingDels(en)) == 0:
			return nil
		}
		taken = true
		head, err := s.readOLHHead(ctx, rec, key)
		switch {
		case err != nil:
			return fmt.Errorf("reading the head of %s again before its removal: %w", what, err)
		case storesNull(head):
			return fmt.Errorf("%s: a write since its removal: %w", what, errRemovalRelisted)
		case !en.Exists:
			return gone
		}
		if err = b.dropNullEntry(ctx, key, head, entryCmps(en, bi)); err == nil {
			return gone
		}
		if !errors.Is(err, radosclient.ErrCanceled) {
			return fmt.Errorf("ending the index entry of %s, whose data another removal took: %w", what, err)
		}
		listed, err := b.dataListed(ctx, key)
		switch {
		case err != nil:
			return fmt.Errorf("reading the index entries of %s again: %w", what, err)
		case listed:
			return fmt.Errorf("%s: %w", what, errRemovalRelisted)
		}
	}
	return gone
}

// takenRounds is how many backoffs a replay spends before it removes null data
// another replay's removal may have left there (perhapsTaken), 17-35 ms. A live
// replay has the entry's completion, a GC enqueue and its head op between its
// removal and the record of it, and mostly gets there in that time. One that
// takes longer is taken for one that stopped, and the removal is carried out:
// writtenSince has judged that the data is what it is for.
const takenRounds = 3

// perhapsTaken reports whether the logged removal of null data still on the
// head may have been carried out already, on older data, so that what the head
// holds is a later write's: cmps, the data entry a prepare of the removal
// compares, is gone, has another removal's DEL pending, does not exist, or was
// never linked, as one a write made after the removal took the old one. The log
// names the version and not its data, so only the removal's going from the log
// tells, and the caller waits for that. It is no proof: a remover that stopped
// before its head op, or is slow to send it, leaves such a DEL, and a write that
// stopped before its link such an entry. A prepare over an entry that is gone
// would also write a placeholder a null write's link can land on.
func perhapsTaken(cmps []rgw.BIEntry) (bool, error) {
	if len(cmps) == 0 {
		return true, nil
	}
	en, err := decodeDirEntry(cmps[0].Data)
	if err != nil {
		return false, err
	}
	return len(pendingDels(en)) > 0 || !en.Exists || en.Flags&rgw.FlagVer == 0 && en.VersionedEpoch == 0, nil
}

// nullSeen is the null data a replay has seen on its key's head, for each
// logged removal of the null version it knew of by then, by op tag. The log
// names the version and not its data, but a removal read before the data was
// seen was logged before any data that replaced it since: that data is not
// the removal's, in whichever round or pass of the replay it is met, and a
// removal of it is logged under an op tag of its own.
//
// The head may also record that the removal is over (recorded), and the removal's
// op tag or the data entry may tell the data from what it is for (writtenSince).
type nullSeen struct {
	data     map[string]*op.ObjectState
	olh      string          // the tag of the OLH the page was read under, empty before the first
	read     []string        // the null removals of the page being applied
	removing rgw.OLHLogEntry // the removal under way
	own      bool            // the replay's own writer logged it
	marker   bool            // the link of a null delete marker logged it
	// ownRecorded says that the replay passed over a removal its own writer
	// logged, since the head shows it as carried out (recorded).
	ownRecorded bool
	// ownPassed says that the replay left a removal that its own writer logged,
	// for a later link of null data: one in the log, or one that listed the
	// version again since.
	ownPassed bool
	// relist says that the class took the list entry of null data the replay
	// kept, which the replay has to list again.
	relist bool
	// left is the write tag of the head without null data that the removal under
	// way read last.
	left []byte
}

// page starts the apply of a page of the log that holds removals, read under
// the OLH of head.
func (n *nullSeen) page(head *op.ObjectState, removals []rgw.OLHLogEntry) {
	n.olh, n.read, n.removing = headOLHTag(head), nil, rgw.OLHLogEntry{}
	for _, e := range removals {
		if e.Key.Instance == "" {
			n.read = append(n.read, e.OpTag)
		}
	}
}

// replaced reports whether the null data of now, the head as read, took the
// place of the data the removal under way was logged for: of data seen since
// that removal was read. It notes now for each removal no data has been seen for.
//
// A rewrite of that data is the same data (sameNullData).
func (n *nullSeen) replaced(now *op.ObjectState) bool {
	n.note(now)
	was := n.data[n.removing.OpTag]
	return was != nil && otherNullData(was, now) && !sameNullData(was, now)
}

// note keeps the null data of now for each removal of the page that no data has
// been seen for.
func (n *nullSeen) note(now *op.ObjectState) {
	if n.data == nil {
		n.data = map[string]*op.ObjectState{}
	}
	for _, tag := range n.read {
		if n.data[tag] == nil {
			n.data[tag] = now
		}
	}
}

// noteLeft keeps the write tag of now where it holds no null data.
func (n *nullSeen) noteLeft(now *op.ObjectState) {
	if !storesNull(now) {
		n.left = expectTag(now)
	}
}

// recorded reports whether now, the head as read, shows the removal under way as
// carried out.
//
// A head that has the OLH the log was read under does where it records the
// removal. A replay's head op, after its removals, sets olh.ver to the last
// epoch it read and takes the pending attr of each writer it read an entry of,
// in one op (applyOLHLog). So the replay that wrote the record had taken the
// data the removal was for, or left it on purpose, and null data beside the
// record is no data of the removal's.
//
// A head that has another OLH, or none, counts as one that does. Mostly the old
// OLH went with its whole head and the data there. That is no proof that the
// removal is over: tagOLHHead gives a head another tag in place, data and all,
// and the class's unlink compares no tag, so a removal can be logged once the
// head is gone
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1896-L1929 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2043-L2076 at v20.2.4).
// Keeping the data is safe all the same, since the pass does not end the
// removal: its head op compares the tag that the log was read under and is
// refused, and the replay reads the head and the log again (replayOLH). A
// removal still logged under the head's new tag is judged there, by the record.
// n.olh is empty before the first page, which tells nothing.
//
// Neither half of the record is enough alone. The class logs a removal that names
// an old epoch below olh.ver, and starts a cleared name's entry again at epoch 2:
// the writer's attr then says that it is owed. And an attr goes unreplayed once
// it expires (expireOLHPending): the epoch then says so. A removal of the first
// kind whose attr expired reads as recorded, and its version stays stored. No
// delete of rgw-go's names an epoch, so it takes a radosgw's, or an entry that a
// radosgw's clear left behind its head (healOLH).
func (n *nullSeen) recorded(now *op.ObjectState) bool {
	if headOLHTag(now) != n.olh {
		return n.olh != ""
	}
	return removalRecorded(now, n.removing)
}

// removalRecorded reports whether head, which has the OLH that logged e, a
// removal, shows it as carried out (nullSeen.recorded).
func removalRecorded(head *op.ObjectState, e rgw.OLHLogEntry) bool {
	_, pending := head.Attrs[meta.AttrOLHPendingPrefix+e.OpTag]
	return e.Epoch <= olhVer(head) && !pending
}

// nullDataNames is what an op tag names the null data of head by
// (meta.NewOLHOpTagFor): the root of its tail tag (meta.TailRoot), which attribute
// writes, copies onto itself and rgw-go's lifecycle transitions keep and every
// other write of data draws, and its mtime and ETag, which a radosgw's transition
// keeps. Both are empty where head holds none.
func nullDataNames(head *op.ObjectState) meta.OLHData {
	if !storesNull(head) {
		return meta.OLHData{}
	}
	return meta.OLHData{
		Tail:    meta.TailRoot(tailTag(head)),
		Written: fmt.Sprintf("%d %s", head.Mtime.UnixNano(), head.Attrs[meta.AttrETag]),
	}
}

// writtenSince reports whether the null data of st, the head of key as read,
// was written after the modification that logged the removal under way began,
// and so is not what that removal is for. relist reports data that has to be
// listed again besides: the class took its list entry with the removal, which it
// logs for whatever data the entry then names.
//
// The replay of the removal's own writer takes linked data for its own: its delete
// is still under way and counts as the later of the two, and one that is held to a
// state compares the write tag. Other data that no link has listed came after
// another replay had taken what the removal is for, and a client may have found the
// version gone by then.
//
// The op tag of an rgw-go removal tells the data it was logged for
// (meta.NewOLHOpTagFor), whatever the clocks say. Linked data is removed all the
// same where a null delete marker took its place in the listing, which has shown
// the marker since.
//
// A radosgw's op tag tells nothing, and only data no link has listed can be told
// from what the removal is for: a removal takes the data entry along, so the next
// write makes one that is not linked. It is later when its mtime is after the
// time the removal began, in the pending attr of its writer while the head has
// that, and otherwise in the second the op tag opens with, where a tie keeps the
// data. Linked data is left to the removal, as radosgw's replay does. By time
// alone, a DELETE that a radosgw whose clock is behind answers 204 would be
// undone here (docs/differences.md, "A replay's removal of the null version ends
// on the index entry it read").
func (b *bucketOLHIndex) writtenSince(ctx context.Context, key meta.ObjKey, st *op.ObjectState) (since, relist bool, err error) {
	n := &b.nullSeen
	same, told := meta.OLHOpTagData(n.removing.OpTag, nullDataNames(st))
	if same || n.own && !told {
		return false, false, nil
	}
	written := st.Mtime
	linked := false
	en, _, err := b.dataEntry(ctx, key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
	case err != nil:
		return false, false, err
	case en.Exists:
		written, linked = en.Meta.Mtime, listsData(en)
	}
	switch {
	case n.own:
		return !linked, false, nil
	case told:
		return !linked || !n.marker, linked && !n.marker, nil
	case linked:
		return false, false, nil
	}
	if v, ok := st.Attrs[meta.AttrOLHPendingPrefix+n.removing.OpTag]; ok {
		info, derr := decodeAttr(v, meta.DecodeOLHPendingInfo)
		if derr != nil {
			return false, false, fmt.Errorf("the pending olh modification %s: %w", n.removing.OpTag, derr)
		}
		return written.After(info.Time), false, nil
	}
	began, ok := opTagTime(n.removing.OpTag)
	return ok && written.Unix() >= began.Unix(), false, nil
}

// tailTag is the tag head's data goes by: its tail tag, or its write tag where it
// has none, as radosgw's garbage collection takes it (gcTag).
func tailTag(head *op.ObjectState) string {
	return cmp.Or(rgwBlStr(head.Attrs[meta.AttrTailTag]), rgwBlStr(head.Attrs[meta.AttrIDTag]))
}

// otherNullData reports whether now, the null data on a key's head, is another
// write's than was, that of an earlier read. An attribute write and a
// transition keep the data (replacedData); a write that stamps the same mtime
// is told by its ETag.
func otherNullData(was, now *op.ObjectState) bool {
	etag := was.Attrs[meta.AttrETag]
	return replacedData(was, now, etag) || !bytes.Equal(etag, now.Attrs[meta.AttrETag])
}

// sameNullData reports whether the null data of now, a key's OLH head, is that of
// was, an earlier read, or that data written back since: by an attribute write, a
// lifecycle transition, or a copy of the version onto itself. Such a write lands
// on the head it read alone (headWrite.expect), so a removal that is to take was
// has not taken it yet. The same bytes under another name are another write's.
func sameNullData(was, now *op.ObjectState) bool {
	a, b := nullDataNames(was), nullDataNames(now)
	return a.Tail != "" && a.Tail == b.Tail || a.Written != "" && a.Written == b.Written
}

// storesNull reports whether st, the head of a key named without an instance as
// read, holds the null version's data: by its ETag, its manifest or its size, or
// because it is no OLH head, and so there for nothing else.
func storesNull(st *op.ObjectState) bool {
	return st.Exists && (holdsNullData(st) || st.Manifest != nil || st.Size > 0 || !isOLHHead(st) && !olhTagged(st))
}

// dropNullEntry makes the null version's data entry one that does not exist,
// or removes one with no op pending, while the entries of cmps are as given:
// head, read since, holds none of its data. The completion has no tag, as
// radosgw's delete_obj_index sends one
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6173-L6190 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6787-L6804 at v20.2.4),
// so it leaves every pending op as it is, and carries head's version, above
// that of every write whose data is gone and below any later one's.
func (b *bucketOLHIndex) dropNullEntry(ctx context.Context, key meta.ObjKey, head *op.ObjectState, cmps []rgw.BIEntry) error {
	s, rec := b.x.s, b.x.rec
	ref, err := s.headRef(ctx, rec, key)
	if err != nil {
		return err
	}
	x := s.newIndexOp(rec, key, "")
	x.tag = ""
	x.bilogFlags = rgw.BILogFlagVersionedOp | rgw.BILogNullVersion
	c := x.completion(rgw.OpDel, rgw.EntryVer{Pool: ref.pool.ID(), Epoch: head.Epoch}, rgw.DirEntryMeta{Category: rgw.CategoryNone, Mtime: head.Mtime})
	return x.completeComparing(ctx, cmps, c)
}

// pendingUnder reports whether an op under tag is pending on en.
func pendingUnder(en rgw.DirEntry, tag string) bool {
	return slices.ContainsFunc(en.PendingMap, func(p rgw.PendingEntry) bool { return p.Tag == tag })
}

// unchangedButPending reports whether a and b, one index entry read twice, are equal
// but for their pending ops: no op completed on it, and no link rewrote it,
// between the reads.
func unchangedButPending(a, b rgw.DirEntry) bool {
	a.PendingMap, b.PendingMap = nil, nil
	return reflect.DeepEqual(a, b)
}
