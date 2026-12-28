package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// nullRemoval removes the null version of a key with versions on a bucket
// never versioned, whose data the key's OLH head holds.
//
// The class's unlink of a version that holds data logs its removal in the
// key's OLH log, and a writer that replays the log before it is trimmed
// carries the removal out. For the null version that removes whatever the OLH
// head then holds, the data of a write acknowledged since included, and
// radosgw's replay checks neither the head's write tag nor a later link of the
// same version
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8464-L8541 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9209-L9287 at v20.2.4).
// So this removal is never logged. It goes in three steps:
//
//  1. The head's data goes as a plain object's does, under the write tag the
//     delete's conditions were checked on. A head whose olh.info names the
//     null version has it say removed in the same op, so the key reads as
//     deleted from then on
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L9003-L9006 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9749-L9752 at v20.2.4).
//     The attr itself stays: a modification of an OLH without one, once
//     canceled, removes the head
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7784-L7793 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8447-L8456 at v20.2.4).
//  2. The op that completes the removal in the index also makes the version's
//     entries those of a delete marker (mark).
//  3. The marker is unlinked, which the class logs as no removal
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1970-L1979 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2117-L2126 at v20.2.4),
//     or, when the key has no other version, dropped with the key's OLH entry
//     marked as holding none (retire): the class would log the OLH's own
//     removal, which removes the head too.
//
// The key's OLH stays, its entry in the index and its head without data. A
// write on such a bucket links its version only while the head carries the
// OLH, and the index files its entry behind the version marker while the OLH
// entry stays. So with the head removed first, a write before the entry goes is
// acknowledged and never listed; and with the entry removed first, the class
// starts a new one at epoch 2 under a head whose olh.ver is higher, and a
// radosgw refuses to replay that write's link, then answers its reads 404
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8434-L8435 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9180-L9181 at v20.2.4).
// Two objects cannot go in one op, and a delete can stop between two.
//
// mark's and retire's changes are raw writes, which a v20 shard's reshard log
// misses, since the class has no op that makes them. A reshard that copied the
// key before one leaves the new shard as the delete stopped before that step
// would, which the key's next delete finishes.
//
// A delete that stops leaves the version listed, over a head without data or
// as a delete marker, and the next delete of the key goes on from there, as it
// does from what radosgw's own delete leaves (docs/ceph-upstream-bugs.md,
// "radosgw's delete of a null version on a bucket never versioned leaves it
// listed and served empty"). Each index op compares the entries it was
// decided on, so a write in between refuses it, and the write's version stays.
//
// The null version is indexed without an instance, or at the instance "null"
// where a radosgw's write naming versionId=null filed it
// (docs/ceph-upstream-bugs.md, "radosgw indexes a PutObject naming
// versionId=null on an unversioned bucket under the null instance"), or at
// both; the head's data is that of either.
type nullRemoval struct {
	s    *Store
	rec  *op.BucketRecord
	key  meta.ObjKey // the key, without an instance
	idx  *bucketOLHIndex
	dels [2]*nullDel // the removal prepared on each of nullInstances
	// tags are the write tags of the entries read before the head's removal,
	// by omap key.
	tags map[string]string
	// cleared is set when the index had no OLH entry for the key before the
	// head's removal.
	cleared bool
	// backoffs is the waits spent on another write's link (yield).
	backoffs int
	// asked is set once the class was asked to remove an entry whose pending
	// ops this gateway's clock has expired (remark).
	asked bool
}

// nullInstances are the instances the null version is indexed at.
var nullInstances = [2]string{"", meta.NullInstance}

// nullDel is a prepared index removal and the version it completes at.
type nullDel struct {
	x     *indexOp
	ver   rgw.EntryVer
	mtime time.Time
}

// removeNull removes key's null version, as nullRemoval says. st is the OLH
// head the delete was checked on. Without null data in it there is only what
// an earlier delete left to finish.
func (s *Store) removeNull(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, st *op.ObjectState, assertEpoch uint64) error {
	ctx = withRemovalDeadline(ctx)
	for range olhAttempts {
		now, err := s.removeNullOnce(ctx, rec, key, st, assertEpoch)
		if now == nil {
			return err
		}
		st = now
	}
	return fmt.Errorf("%w: other writes of %s/%s keep changing its olh", op.ErrSlowDown, rec.Info.Bucket.Name, key.Name)
}

// removeNullOnce is one attempt of removeNull. It answers the head for the next
// attempt when what stopped this one is no write of the null version's data:
// as it is now, when only its OLH changed since st was read, or st, when the
// entry at "null" did.
func (s *Store) removeNullOnce(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, st *op.ObjectState, assertEpoch uint64) (*op.ObjectState, error) {
	n := &nullRemoval{s: s, rec: rec, key: olhHeadKey(key), idx: s.newOLHIndex(rec, olhHeadKey(key))}
	if !storesNull(st) {
		return nil, n.settle(ctx)
	}
	info, null, err := nullInfo(st)
	if err != nil {
		return nil, err
	}
	switch err = n.prepareNamed(ctx); {
	case errors.Is(err, radosclient.ErrCanceled):
		return st, nil
	case err != nil:
		return nil, op.FromRADOS(err, op.ScopeObject)
	}
	w := radosclient.NewWriteOp()
	if assertEpoch != 0 {
		w.AssertVersion(assertEpoch)
	}
	w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, expectTag(st))
	var removedInfo []byte
	if null {
		info.Removed = true
		if n.cleared {
			// The class starts the key's next OLH entry at epoch 2, below the
			// head's olh.ver, and a replay then applies a link of "null" over a
			// target without an instance and not over "null" itself
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8484-L8485 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9230-L9231 at v20.2.4).
			info.Target.Key.Instance = ""
		}
		removedInfo = encodeAt(info, s.release)
		w.CmpXattr(meta.AttrOLHInfo, radosclient.CmpEQ, st.Attrs[meta.AttrOLHInfo])
	}
	removed := false
	err = s.removeHeadFlagged(ctx, rec, key, "", st, w, true, headRemoval{olhInfo: removedInfo, finish: func(ctx context.Context, x *indexOp, ver rgw.EntryVer) error {
		removed = true
		n.dels[0] = &nullDel{x: x, ver: ver, mtime: st.Mtime}
		if n.dels[1] != nil {
			n.dels[1].ver, n.dels[1].mtime = ver, st.Mtime
		}
		return n.settle(ctx)
	}})
	if err == nil || removed {
		return nil, err
	}
	if n.dels[1] != nil && !outcomeUnknown(err) {
		n.dels[1].x.cancel()
		n.dels[1] = nil
	}
	if !errors.Is(err, op.ErrConcurrentModification) {
		return nil, err
	}
	now, rerr := s.readOLHHead(ctx, rec, key)
	switch {
	case rerr != nil:
		return nil, rerr
	case !storesNull(now):
		return nil, n.settle(ctx)
	case assertEpoch == 0 && bytes.Equal(expectTag(now), expectTag(st)):
		return now, nil
	}
	return nil, err
}

// nullInfo is head's olh.info, and whether it names the null version as the
// key's current one.
func nullInfo(head *op.ObjectState) (meta.OLHInfo, bool, error) {
	b, ok := head.Attrs[meta.AttrOLHInfo]
	if !ok {
		return meta.OLHInfo{}, false, nil
	}
	info, err := decodeOLHInfo(head, b)
	return info, err == nil && slices.Contains(nullInstances[:], info.Target.Key.Instance), err
}

// prepareNamed prepares the removal of the entry at the instance "null", when
// there is one. A write of it still under way over a version already listed is
// SlowDown, with nothing written: the version could be marked only over the
// write's own pending entry.
//
// An entry that another delete made a marker's is left to settle: a cancel of
// a removal prepared on it, the last op pending on an entry that does not
// exist, has the class drop it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1095-L1109 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1230-L1244 at v20.2.4),
// and the key's OLH then names a version without one, over which the class
// refuses every link. The entry's own flag says so: the listing is read before
// it. An entry that changed since it was read is ErrCanceled, nothing prepared.
func (n *nullRemoval) prepareNamed(ctx context.Context) error {
	if n.idx.x.blind() {
		return nil
	}
	e, err := n.read(ctx)
	if err != nil {
		return err
	}
	n.cleared = e.olh == nil
	n.tags = map[string]string{}
	for i := range nullInstances {
		for k, en := range e.filed(n, i) {
			n.tags[k] = en.Tag
		}
	}
	if e.data[1] == nil {
		return nil
	}
	if len(e.listed[1]) > 0 {
		if live, err := n.writeUnderway(ctx, e.data[1]); err != nil {
			return err
		} else if live {
			return n.busy()
		}
	}
	if e.data[1].Flags&rgw.FlagDeleteMarker != 0 {
		return nil
	}
	return n.prepare(ctx, e, 1)
}

// prepare prepares the removal of the entry at nullInstances[i], while it is as
// e has it, or answers ErrCanceled. Until the head's removal gives it a version
// it completes at none, which no entry is newer than, so it is only ever
// completed with the entry compared.
func (n *nullRemoval) prepare(ctx context.Context, e *nullEntries, i int) error {
	v := n.key
	v.Instance = nullInstances[i]
	x := n.s.newIndexOp(n.rec, v, "")
	for _, k := range []string{rgw.InstanceIndexKey(n.versionKey(i), false), n.key.IndexKeyName()} {
		x.prepareCmps = append(x.prepareCmps, rgw.BIEntry{Idx: k, Data: e.raw[k]})
	}
	if err := x.prepare(ctx, rgw.OpDel); err != nil {
		return err
	}
	n.dels[i] = &nullDel{x: x, ver: rgw.EntryVer{Pool: -1}}
	return nil
}

// busy is the answer to a write of the null version that is under way.
func (n *nullRemoval) busy() error {
	return fmt.Errorf("%w: another write of the null version of %s/%s is under way", op.ErrSlowDown, n.rec.Info.Bucket.Name, n.key.Name)
}

// moving is the answer when other writes of the key, of any version, changed
// its entries under each of olhAttempts tries.
func (n *nullRemoval) moving() error {
	return fmt.Errorf("%w: other writes of %s/%s keep changing its index entries", op.ErrSlowDown, n.rec.Info.Bucket.Name, n.key.Name)
}

// writeUnderway reports whether en has a write pending that the index does not
// yet take for dead.
func (n *nullRemoval) writeUnderway(ctx context.Context, en *rgw.DirEntry) (bool, error) {
	var last time.Time
	if en != nil {
		for _, p := range en.PendingMap {
			if rgw.ModifyOp(p.Info.Op) == rgw.OpAdd && p.Info.Timestamp.After(last) {
				last = p.Info.Timestamp
			}
		}
	}
	if last.IsZero() {
		return false, nil
	}
	timeout, err := n.s.indexTagTimeout(ctx, n.idx.x)
	return !n.s.now().After(last.Add(timeout)), err
}

// deadRemoval reports whether en is only what removals that stopped after
// their prepare left: it names no data, and all that is pending on it is DELs
// the index takes for dead. A link of the null version gives way to a pending
// DEL whatever its age (linkEntry), so left there it would refuse every later
// write.
func (n *nullRemoval) deadRemoval(ctx context.Context, en *rgw.DirEntry) (bool, error) {
	if en == nil || en.Exists || en.Flags&rgw.FlagDeleteMarker != 0 || len(en.PendingMap) == 0 {
		return false, nil
	}
	var last time.Time
	for _, p := range en.PendingMap {
		if rgw.ModifyOp(p.Info.Op) != rgw.OpDel {
			return false, nil
		}
		if p.Info.Timestamp.After(last) {
			last = p.Info.Timestamp
		}
	}
	timeout, err := n.s.indexTagTimeout(ctx, n.idx.x)
	return err == nil && n.s.now().After(last.Add(timeout)), err
}

// nullEntries is a key's index entries as one read found them: raw the omap
// values, nil for a key with none, and the rest decoded from them.
type nullEntries struct {
	raw    map[string][]byte
	olh    *rgw.OLHEntry
	marked bool             // the key's plain entry is its version marker
	plain  *rgw.DirEntry    // that entry, or a plain object's
	data   [2]*rgw.DirEntry // the version's entry at each of nullInstances
	marker *rgw.DirEntry    // the null delete marker's
	listed [2][]rgw.DirEntry
	others int // the key's other versions listed, the first of them in raw
}

// filed are the entries, by omap key, that a removal of the null version's data
// at nullInstances[i] changes: the version's own, and for the instance ""
// without a version marker the key's plain entry too, at which the class then
// files every prepare and completion of that instance, a new write's among them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L946-L978 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1076-L1108 at v20.2.4).
// Whatever decides on a removal decides on all of them.
func (e *nullEntries) filed(n *nullRemoval, i int) map[string]*rgw.DirEntry {
	m := map[string]*rgw.DirEntry{}
	if e.data[i] != nil {
		m[rgw.InstanceIndexKey(n.versionKey(i), false)] = e.data[i]
	}
	if i == 0 && !e.marked && e.plain != nil {
		m[n.key.IndexKeyName()] = e.plain
	}
	return m
}

// exists reports whether one of filed's entries names data.
func (e *nullEntries) exists(n *nullRemoval, i int) bool {
	for _, en := range e.filed(n, i) {
		if en.Exists {
			return true
		}
	}
	return false
}

func (n *nullRemoval) versionKey(i int) rgw.ObjKey {
	return rgw.ObjKey{Name: n.key.IndexKeyName(), Instance: nullInstances[i]}
}

// read reads the key's entries. The versions are listed first and their list
// entries read again with the rest, so one gone in between reads the key again.
// So does one linked in between, which the listing misses: the entries other
// than the list's are read before the listing too, and a link of the null
// version writes its data entry. A removal decided without the list entry
// would leave it naming nothing.
// A v20 shard whose reshard records its writes in a log is SlowDown: only the
// class writes that log, and the new shards would miss mark's and retire's.
func (n *nullRemoval) read(ctx context.Context) (*nullEntries, error) {
	name := n.key.IndexKeyName()
	dataKeys := [2]string{nullDataKey(n.key), rgw.InstanceIndexKey(n.versionKey(1), false)}
	markerKey, olhKey := rgw.InstanceIndexKey(n.versionKey(0), true), rgw.OLHDataKey(name)
	for range olhAttempts {
		h, err := n.s.shardHeader(ctx, n.idx.x)
		if err != nil {
			return nil, err
		}
		if h.NewInstance.ReshardStatus == rgw.ReshardInLogRecord {
			return nil, fmt.Errorf("%w: the bucket index of %s is resharding", op.ErrSlowDown, n.rec.Info.Bucket.Name)
		}
		e := &nullEntries{}
		keys := []string{name, dataKeys[0], dataKeys[1], markerKey, olhKey}
		before, err := n.idx.rawEntries(ctx, keys)
		if err != nil {
			return nil, fmt.Errorf("reading the index entries of %s/%s: %w", n.rec.Info.Bucket.Name, n.key.Name, err)
		}
		err = n.idx.listVersions(ctx, func(en rgw.DirEntry) bool {
			i := slices.Index(nullInstances[:], en.Key.Instance)
			if i < 0 {
				e.others++
				if e.others == 1 {
					keys = append(keys, rgw.ListIndexKey(en.Key, en.VersionedEpoch))
				}
				return true
			}
			e.listed[i] = append(e.listed[i], en)
			keys = append(keys, rgw.ListIndexKey(en.Key, en.VersionedEpoch))
			return true
		})
		if err != nil {
			return nil, err
		}
		found, err := n.idx.rawEntries(ctx, keys)
		if err != nil {
			return nil, fmt.Errorf("reading the index entries of %s/%s: %w", n.rec.Info.Bucket.Name, n.key.Name, err)
		}
		if slices.ContainsFunc(keys[:5], func(k string) bool { return !bytes.Equal(before[k], found[k]) }) ||
			slices.ContainsFunc(keys[5:], func(k string) bool { return found[k] == nil }) {
			continue
		}
		e.raw = make(map[string][]byte, len(keys))
		for _, k := range keys {
			e.raw[k] = found[k] // nil for an absent key, which is compared as absent
		}
		if e.plain, err = n.decode(e.raw[name]); err != nil {
			return nil, err
		}
		e.marked = e.plain != nil && e.plain.Flags&rgw.FlagVerMarker != 0
		for i := range dataKeys {
			if e.data[i], err = n.decode(e.raw[dataKeys[i]]); err != nil {
				return nil, err
			}
		}
		if e.marker, err = n.decode(e.raw[markerKey]); err != nil {
			return nil, err
		}
		if b := e.raw[olhKey]; b != nil {
			d := denc.NewDecoder(b)
			olh := rgw.DecodeOLHEntry(d)
			if err := d.Err(); err != nil {
				return nil, n.undecodable(err)
			}
			e.olh = &olh
		}
		return e, nil
	}
	return nil, n.moving()
}

func (n *nullRemoval) decode(b []byte) (*rgw.DirEntry, error) {
	if b == nil {
		return nil, nil
	}
	en, err := decodeDirEntry(b)
	if err != nil {
		return nil, fmt.Errorf("an index entry of %s/%s: %w", n.rec.Info.Bucket.Name, n.key.Name, err)
	}
	return &en, nil
}

func (n *nullRemoval) undecodable(err error) error {
	return fmt.Errorf("%w: %w: an index entry of %s/%s: %w", op.ErrUnknown, errUndecodable, n.rec.Info.Bucket.Name, n.key.Name, err)
}

// settle takes the null version out of the index once the head holds no data
// of it. When it fails, it cancels the removals it still has pending, which
// would refuse every link of the null version until a delete finds them dead
// (deadRemoval). The entries stay as they are for the next delete of the key.
//
// An op of its own whose outcome is unknown, landing after the cancel, compares
// entries the cancel changed. A cancel that fails is not sent again, unless a
// reshard refused it: it leaves the removal pending, as a delete that stopped
// does.
func (n *nullRemoval) settle(ctx context.Context) error {
	if n.idx.x.blind() {
		return nil
	}
	err := n.steps(ctx)
	if err == nil {
		return nil
	}
	for _, d := range n.dels {
		if d != nil {
			d.x.cancel()
		}
	}
	return err
}

// steps runs settle's steps, each decided on a fresh read of the key.
func (n *nullRemoval) steps(ctx context.Context) error {
	for range olhAttempts {
		done, err := n.step(ctx)
		switch {
		case errors.Is(err, radosclient.ErrCanceled):
		case err != nil:
			return op.FromRADOS(err, op.ScopeObject)
		case done:
			return nil
		}
	}
	return n.moving()
}

// step is one step of settle, and reports whether it was the last. The head is
// read after the entries: a write of the null version prepares its entry
// before it writes the head, so a head without data means every write since
// shows in the entries, or changes them and refuses the step's op.
func (n *nullRemoval) step(ctx context.Context) (bool, error) {
	e, err := n.read(ctx)
	if err != nil {
		return false, err
	}
	head, err := n.s.readOLHHead(ctx, n.rec, n.key)
	if err != nil {
		return false, err
	}
	if storesNull(head) {
		return n.yield(ctx, e)
	}
	if unmarked, err := n.unmarked(ctx, e, head); err != nil {
		return false, err
	} else if unmarked {
		return false, n.remark(ctx, e)
	}
	for i := range nullInstances {
		switch {
		case n.dels[i] != nil:
			return false, n.mark(ctx, e, i)
		case e.exists(n, i):
			return false, n.prepare(ctx, e, i)
		case len(e.listed[i]) > 0 && !e.isMarker(i):
			return false, n.mark(ctx, e, i)
		}
	}
	for i := range nullInstances {
		for k, en := range e.filed(n, i) {
			if dead, err := n.deadRemoval(ctx, en); err != nil {
				return false, err
			} else if dead {
				return false, n.write(ctx, e, func(w *radosclient.WriteOp) { w.OmapRmKeys([]string{k}) })
			}
		}
	}
	null := slices.Concat(e.listed[0], e.listed[1])
	if e.others == 0 {
		return n.retire(ctx, e, head, len(null) > 0)
	}
	if len(null) == 0 {
		return true, nil
	}
	// The marker at "null" shares its entry with a write there: with the entry
	// gone the write's completion and link fail.
	live, lerr := n.writeUnderway(ctx, e.data[1])
	if lerr != nil {
		return false, lerr
	} else if live && len(e.listed[1]) > 0 {
		return false, n.busy()
	}
	if e.olh == nil {
		return false, n.write(ctx, e, func(w *radosclient.WriteOp) {
			keys := e.nullKeys(n)
			if live {
				keys = slices.DeleteFunc(keys, func(k string) bool { return k == rgw.InstanceIndexKey(n.versionKey(1), false) })
			}
			w.OmapRmKeys(keys)
		})
	}
	if !e.marked && head.Exists {
		return false, n.busy() // a write is on the entry the version marker would take (unmarked)
	}
	return false, n.unlinkMarker(ctx, e, null[0].Key.Instance)
}

// unmarked reports whether the key has lost the version marker its OLH entry goes
// with, and no write of it is under way on the entry in its place. A listing's
// late repair of the plain object the key once was put that entry there
// (docs/ceph-upstream-bugs.md, "radosgw's listing repair of a key's plain entry
// lands after a delete and overwrites the version marker"), and a removal of the
// null version takes it with nothing in its place. Without the marker the class
// does not find the null version's delete marker, logs its unlink as the OLH's
// removal, and refuses the next link.
//
// A key without a head is to lose its OLH entry (retire): a marker put back until
// then would hide a write that read the key before it.
func (n *nullRemoval) unmarked(ctx context.Context, e *nullEntries, head *op.ObjectState) (bool, error) {
	if e.olh == nil || e.marked || !head.Exists {
		return false, nil
	}
	var last time.Time
	if e.plain != nil {
		for _, p := range e.plain.PendingMap {
			if p.Info.Timestamp.After(last) {
				last = p.Info.Timestamp
			}
		}
	}
	if last.IsZero() {
		return true, nil
	}
	if n.asked {
		return false, nil // the class kept the entry: by its clock an op is live
	}
	timeout, err := n.s.indexTagTimeout(ctx, n.idx.x)
	return err == nil && n.s.now().After(last.Add(timeout)), err
}

// remark puts the version marker back, in the place of the entry a listing's
// repair left there and its count in the bucket's stats, if there is one.
//
// The class removes no entry with an op pending that its own clock has not
// expired, and answers success all the same. A marker written in that op would
// take the op of a live write whenever this gateway's clock is ahead, so such an
// entry is asked for alone, and the next step puts the marker back once it is
// gone.
func (n *nullRemoval) remark(ctx context.Context, e *nullEntries) error {
	pending := e.plain != nil && len(e.plain.PendingMap) > 0
	err := n.write(ctx, e, func(w *radosclient.WriteOp) {
		if e.plain != nil {
			rgw.SuggestChanges(w, []rgw.Suggestion{{Op: rgw.SuggestRemove, Log: n.idx.x.logOp(), Entry: *e.plain}}, n.s.release)
		}
		if !pending {
			n.idx.putMarker(w)
		}
	})
	n.asked = n.asked || pending && err == nil
	return err
}

// yield ends the removals still prepared when another write's data is on the
// head: its version stays, and so do its entries. The write may have filed its
// version at the other of nullInstances. The entries of the version removed
// then become a marker's, and not nothing, since the write's link fails on a
// key whose current version has no entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1778-L1790 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1919-L1931 at v20.2.4),
// and go once the key's OLH names another. The write links straight after its
// head, so yield waits for that a little; past the wait the marker stays listed
// for the next delete of the key.
//
// A removal whose entry the write has filed, or prepared, is canceled: a
// radosgw's cancel leaves the entry at no version, where the class takes any
// completion for newer and would remove the write's entry. The entries are
// compared where it completes, since the write may have come after they were
// read.
func (n *nullRemoval) yield(ctx context.Context, e *nullEntries) (bool, error) {
	for i, d := range n.dels {
		if d == nil {
			continue
		}
		var err error
		switch {
		case n.overtaken(e, i):
			d.x.cancel()
		case e.data[i] != nil && len(e.listed[i]) > 0:
			return false, n.mark(ctx, e, i)
		default:
			err = n.write(ctx, e, func(w *radosclient.WriteOp) { n.complete(w, e, i) })
		}
		if err != nil && !errors.Is(err, radosclient.ErrInvalid) {
			return false, err
		}
		n.dels[i] = nil
	}
	for i := range nullInstances {
		switch {
		case !e.isMarker(i) || pendingAdd(e.markerAt(i)):
		case e.olh != nil && e.olh.Exists && e.olh.Key.Instance != nullInstances[i]:
			return false, n.write(ctx, e, func(w *radosclient.WriteOp) {
				w.OmapRmKeys(append(e.markerListKeys(i), rgw.InstanceIndexKey(n.versionKey(i), i == 0)))
			})
		case n.backoffs < olhCondBackoffs:
			n.backoffs++
			return false, n.s.condBackoff(ctx, olhCondBackoff(n.backoffs-1))
		}
	}
	return true, nil
}

// overtaken reports whether a write has filed, or prepared, an entry that a
// completion of the removal prepared at nullInstances[i] would change.
func (n *nullRemoval) overtaken(e *nullEntries, i int) bool {
	for k, en := range e.filed(n, i) {
		if en.Tag != n.tags[k] || pendingAdd(en) {
			return true
		}
	}
	return false
}

// pendingAdd reports whether a write of en's version is pending on it.
func pendingAdd(en *rgw.DirEntry) bool {
	return slices.ContainsFunc(en.PendingMap, func(p rgw.PendingEntry) bool { return rgw.ModifyOp(p.Info.Op) == rgw.OpAdd })
}

// complete adds to w, which compares the entries of e, the completion of the
// removal prepared at nullInstances[i].
//
// The class reaches the null data's entry through the key's version marker,
// which a radosgw's clear_olh takes with the OLH entry after a head removal
// that failed, whatever a write linked since (docs/ceph-upstream-bugs.md,
// "radosgw's clear_olh clears the index's OLH entry after a failed head
// removal"). The completion then names the entry's own omap key for the class
// to remove as well. The name goes in this completion alone and never in
// indexOp.removeObjs: the class removes what a cancel names too, and compares
// nothing for it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1213-L1227 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1344-L1358 at v20.2.4),
// so the cancel of a removal that gives way to a write would take the write's
// entry.
func (n *nullRemoval) complete(w *radosclient.WriteOp, e *nullEntries, i int) {
	d := n.dels[i]
	c := d.x.completion(rgw.OpDel, d.ver, rgw.DirEntryMeta{Category: rgw.CategoryNone, Mtime: d.mtime})
	if i == 0 && !e.marked && e.data[0] != nil {
		c.RemoveObjs = []rgw.ObjKey{{Name: nullDataKey(n.key)}}
	}
	if en := e.own(i); en != nil {
		if d.ver.Pool < 0 {
			c = removing(c, *en)
		} else {
			c = unlowered(c, *en)
		}
	}
	rgw.BucketCompleteOp(w, c, n.s.release)
}

// own is the entry that the class finds for the version at nullInstances[i], nil
// for none.
func (e *nullEntries) own(i int) *rgw.DirEntry {
	if i == 0 && !e.marked {
		return e.plain
	}
	return e.data[i]
}

// isMarker reports whether the version at nullInstances[i] is listed as the
// delete marker its entry is.
func (e *nullEntries) isMarker(i int) bool {
	en := e.markerAt(i)
	return len(e.listed[i]) > 0 && en != nil && en.Flags&rgw.FlagDeleteMarker != 0 && en.VersionedEpoch == e.listed[i][0].VersionedEpoch &&
		e.listed[i][0].Flags&rgw.FlagDeleteMarker != 0
}

// markerAt is the entry a delete marker at nullInstances[i] has.
func (e *nullEntries) markerAt(i int) *rgw.DirEntry {
	if i == 0 {
		return e.marker
	}
	return e.data[i]
}

// nullKeys are the omap keys of the null version's entries, whichever exist.
func (e *nullEntries) nullKeys(n *nullRemoval) []string {
	keys := []string{rgw.InstanceIndexKey(n.versionKey(0), true), rgw.InstanceIndexKey(n.versionKey(1), false)}
	return append(append(keys, e.listKeys(0)...), e.listKeys(1)...)
}

// listKeys are the omap keys of the list entries of the version at
// nullInstances[i].
func (e *nullEntries) listKeys(i int) []string {
	var keys []string
	for j := range e.listed[i] {
		keys = append(keys, rgw.ListIndexKey(e.listed[i][j].Key, e.listed[i][j].VersionedEpoch))
	}
	return keys
}

// markerListKeys are those of listKeys whose entry is a delete marker's. A
// write that linked the version again after a clear of the key's OLH entry,
// which starts its epochs anew, is listed beside the marker.
func (e *nullEntries) markerListKeys(i int) []string {
	var keys []string
	for j := range e.listed[i] {
		if en := &e.listed[i][j]; en.Flags&rgw.FlagDeleteMarker != 0 {
			keys = append(keys, rgw.ListIndexKey(en.Key, en.VersionedEpoch))
		}
	}
	return keys
}

// mark completes the removal prepared at nullInstances[i], if there is one,
// and in the same op, when the version is listed, makes its entries those of a
// delete marker at the epoch it was last linked at, dropping any other list
// entry it has: a write over what radosgw's delete leaves lists it twice. The
// class keeps the null marker's entry apart from the null data's, so a write
// still pending on the data's is kept; at the instance "null" they are one, and
// a write pending there, found once the data is gone, is SlowDown.
func (n *nullRemoval) mark(ctx context.Context, e *nullEntries, i int) error {
	listed := e.listed[i]
	if i == 1 && len(listed) > 0 {
		if live, err := n.writeUnderway(ctx, e.data[i]); err != nil {
			return err
		} else if live {
			_, err := n.yield(ctx, e)
			return errors.Join(n.busy(), err)
		}
	}
	del := n.dels[i]
	err := n.write(ctx, e, func(w *radosclient.WriteOp) {
		if del != nil {
			n.complete(w, e, i)
		}
		if len(listed) == 0 {
			return
		}
		m := listed[0]
		m.Flags |= rgw.FlagDeleteMarker
		m.Tag, m.Exists, m.PendingMap = "delete-marker", false, nil
		m.Meta = rgw.DirEntryMeta{Mtime: m.Meta.Mtime, Owner: m.Meta.Owner, OwnerDisplayName: m.Meta.OwnerDisplayName}
		b := encodeAt(m, n.s.release)
		if len(listed) > 1 {
			w.OmapRmKeys(e.listKeys(i)[1:])
		}
		w.OmapSet(map[string][]byte{rgw.InstanceIndexKey(n.versionKey(i), i == 0): b, rgw.ListIndexKey(m.Key, m.VersionedEpoch): b})
	})
	switch {
	case err == nil:
		n.dels[i] = nil
	case del != nil && errors.Is(err, radosclient.ErrInvalid):
		n.dels[i] = nil // the pending removal is gone: another delete marked or removed the entry
		return nil
	}
	return err
}

// unlinkMarker unlinks the marker at instance, while every entry of e is as
// read: another version among them, so that the marker is not the last one,
// whose unlink the class would log as the OLH's removal.
func (n *nullRemoval) unlinkMarker(ctx context.Context, e *nullEntries, instance string) error {
	v := n.key
	v.Instance = instance
	u := olhUnlink{NullVersion: true, Marker: true}
	olhKey := rgw.OLHDataKey(n.key.IndexKeyName())
	for k, b := range e.raw {
		if k == olhKey {
			u.OLH = &rgw.BIEntry{Idx: k, Data: b}
		} else {
			u.Held = append(u.Held, rgw.BIEntry{Idx: k, Data: b})
		}
	}
	err := n.s.unlinkObjInstance(ctx, n.rec, v, u)
	switch {
	case errors.Is(err, errOLHEntryMoved):
		return nil
	case errors.Is(err, op.ErrNoSuchKey):
		// The head and the marker are gone, or the version to make current has
		// lost its own entry, as a delete naming it on such a bucket leaves it.
		if _, gerr := n.s.getInstanceEntry(ctx, n.rec, v); errors.Is(gerr, radosclient.ErrNotFound) {
			return nil
		}
		if removed, rerr := n.s.RemoveDamagedVersions(ctx, n.rec, n.key); rerr != nil || removed > 0 {
			return rerr
		}
	}
	return err
}

// retire ends a key left with no version but the null one, if that: its
// entries go in the op that marks the key's OLH entry as holding no version,
// once the head says so too.
// The next write links at the epoch after the entry's. A version logged for
// removal is removed first, by a replay. With the head gone, as a radosgw's
// clear_olh that stopped leaves it, the OLH entry and the version marker go
// too: a head made anew would not match them. The entry of a plain write
// prepared behind the marker since goes to the plain key in the same op, as in
// a clear (unfileNull), or no listing would name the write. That entry names no
// data that is gone: step removes one that does first.
func (n *nullRemoval) retire(ctx context.Context, e *nullEntries, head *op.ObjectState, listed bool) (bool, error) {
	if live, err := n.writeUnderway(ctx, e.data[1]); err != nil {
		return false, err
	} else if live && listed {
		return false, n.busy()
	} else if live {
		return true, nil
	}
	if e.olh != nil && len(e.olh.PendingLog) > 0 {
		return false, n.s.updateOLH(ctx, n.rec, head)
	}
	if !listed && e.olh == nil {
		return n.removeUnlinkedHead(ctx, head)
	}
	name := n.key.IndexKeyName()
	if !head.Exists && e.olh != nil {
		return false, n.write(ctx, e, func(w *radosclient.WriteOp) {
			keys := append(e.nullKeys(n), rgw.OLHDataKey(name))
			dataKey := nullDataKey(n.key)
			moved, _ := unfiled(e.raw[name], e.raw[dataKey], n.s.release)
			switch {
			case moved != nil:
				keys = append(keys, dataKey)
				w.OmapSet(map[string][]byte{name: moved})
			case e.marked:
				keys = append(keys, name)
			}
			w.OmapRmKeys(keys)
		})
	}
	if marked, err := n.markHead(ctx, head); err != nil || marked {
		return false, err
	}
	if !listed && !e.olh.Exists {
		return true, nil
	}
	return false, n.write(ctx, e, func(w *radosclient.WriteOp) {
		w.OmapRmKeys(e.nullKeys(n))
		if e.olh != nil {
			olh := *e.olh
			olh.Exists, olh.PendingRemoval = false, false
			w.OmapSet(map[string][]byte{rgw.OLHDataKey(name): encodeAt(olh, n.s.release)})
		}
	})
}

// markHead makes the olh.info of head, which holds no data, say that the null
// version it names is removed, and reports whether it had to. A write whose
// data a delete took before the write linked its version names it again. Any
// write of the head since it was read refuses this one, and the next step
// reads the head again.
func (n *nullRemoval) markHead(ctx context.Context, head *op.ObjectState) (bool, error) {
	info, null, err := nullInfo(head)
	if err != nil || !null || info.Removed {
		return false, err
	}
	info.Removed = true
	w := radosclient.NewWriteOp()
	w.AssertVersion(head.Epoch)
	w.SetXattr(meta.AttrOLHInfo, encodeAt(info, n.s.release))
	keepHeadMtime(w)
	err = n.s.writeOLHHead(ctx, head, w)
	if headMoved(err) {
		err = nil
	}
	return true, err
}

// headMoved reports whether err refuses a write of a head held to the RADOS
// version it was read at.
func headMoved(err error) bool {
	en := errno(err)
	return en == syscall.ERANGE || en == syscall.EOVERFLOW || errors.Is(err, radosclient.ErrNotFound)
}

// removeUnlinkedHead removes head, an OLH head as read that holds no data,
// when the index has neither an OLH entry nor a version marker for its key: a
// write gave it the OLH and never linked its version. Every write since head
// was read changes the head, so the entries are read again after it and the
// removal is held to the head's RADOS version: a head whose key the index
// knows must stay (nullRemoval).
func (n *nullRemoval) removeUnlinkedHead(ctx context.Context, head *op.ObjectState) (bool, error) {
	if !isOLHHead(head) || olhPendingLeft(head) {
		return true, nil
	}
	e, err := n.read(ctx)
	if err != nil || e.olh != nil || e.marked {
		return true, err
	}
	w := radosclient.NewWriteOp()
	w.AssertVersion(head.Epoch)
	w.Remove()
	err = n.s.writeOLHHead(ctx, head, w)
	if err != nil && !headMoved(err) {
		slog.WarnContext(ctx, "the olh head of a deleted key stays, with no version",
			slog.String("bucket", n.rec.Info.Bucket.Name), slog.String("key", n.key.Name), slog.Any("error", err))
	}
	return true, nil
}

// write sends change to the key's shard while every entry of e is as read, or
// answers ErrCanceled.
func (n *nullRemoval) write(ctx context.Context, e *nullEntries, change func(w *radosclient.WriteOp)) error {
	return n.idx.x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
		for k, v := range e.raw {
			w.OmapCmp(k, radosclient.CmpEQ, v)
		}
		change(w)
	})
}
