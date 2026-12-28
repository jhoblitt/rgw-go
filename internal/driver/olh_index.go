package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The OLH index operations are the OLH protocol's calls on the bucket index
// shard of a versioned key's name, which RGWRados makes beside the OLH head
// operations (olh_head.go): the link and unlink of a version under the
// name's OLH entry, the read, trim and clear of that entry's pending log,
// and bi_get of one entry. Link, unlink, trim and clear are guarded writes,
// the read-log and bi_get unguarded reads.

// errUndecodable marks, beside op.ErrUnknown, an index entry or a reply that
// does not decode, as bi_get_olh answers it -EIO
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L9465-L9485 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10214-L10234 at v20.2.4).
// It tells a stored entry's failure from a transport failure, which answers
// UnknownError too.
var errUndecodable = errors.New("the index entry does not decode")

// bucketOLHIndex is the bucket index side of the OLH protocol for one name
// of one bucket: the shard holding the name, found from the bucket record and
// found again when a reshard moves the name, and the request fields every
// call carries. Each call takes the name's OLH head as get_obj_state read it,
// and sends the head's olh.idtag whole as its olh_tag, as radosgw copies the
// tag's bufferlist (cls_rgw_bucket_link_olh's to_str,
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_client.cc#L513-L534 at v19.2.7)
// or a string of its whole length into each request
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8806 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9552 at v20.2.4).
// A call whose head or version names another name is refused before it is
// sent: its request would land on a shard that name's listing never reads.
// Like indexOp, it changes its shard and bucket record without a lock, so it
// serves one request and is never shared between goroutines.
//
// nullGuard, when not nil, is the write tag every removal of the null
// version's data in the log a replay reads through b must find on the key's
// head, whoever logged it (settleLogged). nullGone says that data is gone
// already: the replay then sends no removal of it. A pass that begins again over
// a head with null data since judges that data as any other. judged, read with nullGuard
// alone, is the op tags of the null version's removals nullGuard was judged
// for: at any other the replay stops (errRemovalUnjudged).
//
// nullSeen is the null data the replays through b have met on the key's head.
type bucketOLHIndex struct {
	x         *indexOp
	nullGuard []byte
	nullGone  bool
	judged    map[string]bool
	nullSeen  nullSeen
}

// newOLHIndex returns the OLH index of key's name in rec's bucket. The shard
// is the one the name hashes to, whatever the version, as get_hash_object
// hashes the name alone
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_types.h#L540-L542 at v19.2.7).
func (s *Store) newOLHIndex(rec *op.BucketRecord, key meta.ObjKey) *bucketOLHIndex {
	key.Instance = ""
	return &bucketOLHIndex{x: &indexOp{s: s, rec: rec, obj: meta.Obj{Bucket: rec.Info.Bucket, Key: key}}}
}

// olhLinkFields are the fields of a link its caller chooses: whether the
// version is a delete marker, the meta a marker's entry is written with, the
// zero meta of a null pointer otherwise, the epoch, 0 letting the class take
// the OLH entry's next, and unmod_since, compared in whole seconds unless
// highPrecision. cmps are the index entries the link's op requires
// unchanged, as an unlink's cmps (olhUnlinkFields), a missing entry given as
// its key with no value. unlist are the keys of list entries the op removes, and
// restore instance entries it writes, both before the link, each named in cmps
// too. null, set after the link, are the null version's entries, written over
// the ones the class converts it to (nullConversion). hasOLH has the op require
// that the name has an OLH entry.
type olhLinkFields struct {
	deleteMarker  bool
	meta          rgw.DirEntryMeta
	epoch         uint64
	unmodSince    time.Time
	highPrecision bool
	cmps          []rgw.BIEntry
	unlist        []string
	restore       map[string][]byte
	null          map[string][]byte
	hasOLH        bool
}

// olhUnlinkFields are the fields of an unlink its caller chooses: the epoch,
// as for a link, nullVersion for a request that named the null version, and
// cmps, the index entries the unlink's op requires unchanged, a missing entry
// given as its key with no value, and hasOLH, as a link's.
type olhUnlinkFields struct {
	epoch       uint64
	nullVersion bool
	cmps        []rgw.BIEntry
	hasOLH      bool
}

// requireOLH fails w unless the shard holds an OLH entry of b's name. The OSD
// compares a key that is absent as empty
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7845-L7863 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7922-L7940 at v20.2.4).
func (b *bucketOLHIndex) requireOLH(w *radosclient.WriteOp) {
	w.OmapCmp(rgw.OLHDataKey(b.olhKey().Name), radosclient.CmpGT, nil)
}

// headOLHTag is head's olh.idtag as the index calls send it: its bytes whole,
// absent read as empty.
func headOLHTag(head *op.ObjectState) string { return string(head.Attrs[meta.AttrOLHIDTag]) }

// olhKey is the index key of the name with no instance, the key the log
// calls and bi_get of the OLH entry send.
func (b *bucketOLHIndex) olhKey() rgw.ObjKey { return rgw.ObjKey{Name: b.x.obj.Key.IndexKeyName()} }

// ofName refuses key, a call's head or version, when it is not of the name
// whose shard b holds.
func (b *bucketOLHIndex) ofName(key meta.ObjKey) error {
	if key.Name == b.x.obj.Key.Name && key.NS == b.x.obj.Key.NS {
		return nil
	}
	return fmt.Errorf("%w: the olh index of %q in bucket %s was given key %q", op.ErrUnknown, b.x.obj.Key.Name, b.x.obj.Bucket.Name, key.Name)
}

// versionKey is the index key of a version, rgw_obj_key::get_index_key.
func versionKey(key meta.ObjKey) rgw.ObjKey {
	return rgw.ObjKey{Name: key.IndexKeyName(), Instance: key.Instance}
}

// linkOLH is bucket_index_link_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8130-L8176 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8876-L8922 at v20.2.4):
// bucket_link_olh of key, a version of the name, under opTag, with
// the zone's log_op and zones_trace. radosgw then adds a data log entry when
// it logs the op, which a single zone never does. The op compares each of
// f.cmps first, one OMAP_CMP each, as unlinkInstance's compare, so any
// changed entry answers ECANCELED with nothing linked.
func (b *bucketOLHIndex) linkOLH(ctx context.Context, head *op.ObjectState, key meta.ObjKey, opTag string, f olhLinkFields) error {
	if err := b.ofName(key); err != nil {
		return err
	}
	return b.x.guardedWrite(ctx, func(w *radosclient.WriteOp) { b.addLink(w, head, key, opTag, f) })
}

// addLink adds linkOLH's compares and call to w, f's removals and restored
// entries ahead of the call, and f.null after it, with the removal of the list
// entry the class made at epoch 1. An op's writes land in its order, so an entry
// the class writes under one of those keys stands over the first and not over
// the last. The class reads the omap as
// it was before the op, and sees none of them
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7779-L7800 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7856-L7877 at v20.2.4).
func (b *bucketOLHIndex) addLink(w *radosclient.WriteOp, head *op.ObjectState, key meta.ObjKey, opTag string, f olhLinkFields) {
	for _, c := range f.cmps {
		w.OmapCmp(c.Idx, radosclient.CmpEQ, c.Data)
	}
	if f.hasOLH {
		b.requireOLH(w)
	}
	if len(f.unlist) > 0 {
		w.OmapRmKeys(f.unlist)
	}
	if len(f.restore) > 0 {
		w.OmapSet(f.restore)
	}
	rgw.LinkOLH(w, rgw.LinkOLHOp{
		Key: versionKey(key), OLHTag: headOLHTag(head), DeleteMarker: f.deleteMarker, OpTag: opTag,
		Meta: f.meta, OLHEpoch: f.epoch, LogOp: b.x.logOp(), UnmodSince: f.unmodSince,
		HighPrecisionTime: f.highPrecision, ZonesTrace: b.x.zonesTrace(),
	}, b.x.s.release)
	if len(f.null) > 0 {
		w.OmapRmKeys([]string{rgw.ListIndexKey(b.olhKey(), 1)})
		w.OmapSet(f.null)
	}
}

// unlinkInstance is bucket_index_unlink_instance
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8184-L8223 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8930-L8969 at v20.2.4)
// with the bilog flags unlink_obj_instance gives it: VERSIONED_OP, and
// NULL_VERSION for a request that named the null version
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8814-L8818 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9560-L9564 at v20.2.4).
// The op compares each of f.cmps, an omap entry, with the bytes given before the
// class's call, in the same op as the reshard guard and the call, so a
// changed entry answers ECANCELED with nothing unlinked: the OSD runs an
// OMAP_CMP in a write op, a missing key reading as empty, and applies the op
// whole or not at all
// (https://github.com/ceph/ceph/blob/v19.2.7/src/osd/PrimaryLogPG.cc#L7802-L7874 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7879-L7951 at v20.2.4).
func (b *bucketOLHIndex) unlinkInstance(ctx context.Context, head *op.ObjectState, key meta.ObjKey, opTag string, f olhUnlinkFields) error {
	if err := b.ofName(key); err != nil {
		return err
	}
	flags := rgw.BILogFlagVersionedOp
	if f.nullVersion {
		flags |= rgw.BILogNullVersion
	}
	u := rgw.UnlinkInstanceOp{
		Key: versionKey(key), OpTag: opTag, OLHEpoch: f.epoch, LogOp: b.x.logOp(), BILogFlags: flags,
		OLHTag: headOLHTag(head), ZonesTrace: b.x.zonesTrace(),
	}
	return b.x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
		for _, c := range f.cmps {
			w.OmapCmp(c.Idx, radosclient.CmpEQ, c.Data)
		}
		if f.hasOLH {
			b.requireOLH(w)
		}
		rgw.UnlinkInstance(w, u, b.x.s.release)
	})
}

// readLog is bucket_index_read_olh_log
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8225-L8269 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8971-L9015 at v20.2.4):
// the name's pending log after marker, read without the reshard guard. A
// reply that does not decode is the -EIO cls_rgw_get_olh_log's callback
// answers, UnknownError.
func (b *bucketOLHIndex) readLog(ctx context.Context, head *op.ObjectState, marker uint64) (rgw.ReadOLHLogRet, error) {
	if err := b.ofName(head.Key); err != nil {
		return rgw.ReadOLHLogRet{}, err
	}
	q := rgw.ReadOLHLogOp{OLH: b.olhKey(), VerMarker: marker, OLHTag: headOLHTag(head)}
	var ret rgw.ReadOLHLogRet
	err := b.x.readShard(ctx, func(sh indexShard) error {
		rop := radosclient.NewReadOp()
		res := rgw.ReadOLHLog(rop, q, b.x.s.release)
		if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		var err error
		if ret, err = res.Result(); err != nil {
			return fmt.Errorf("%w: the olh log of %s on index shard %s: %w", op.ErrUnknown, b.x.obj.Key.Name, sh.oid, err)
		}
		return nil
	})
	return ret, err
}

// trimLog is bucket_index_trim_olh_log
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8326-L8363 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9072-L9109 at v20.2.4):
// bucket_trim_olh_log of the name's epochs up to ver.
func (b *bucketOLHIndex) trimLog(ctx context.Context, head *op.ObjectState, ver uint64) error {
	if err := b.ofName(head.Key); err != nil {
		return err
	}
	t := rgw.TrimOLHLogOp{OLH: b.olhKey(), Ver: ver, OLHTag: headOLHTag(head)}
	return b.x.guardedWrite(ctx, func(w *radosclient.WriteOp) { rgw.TrimOLHLog(w, t, b.x.s.release) })
}

// clearAttempts bounds the ops clear sends while other writers keep changing
// the key: it ends with the tail its caller may run again (olhTailError).
const clearAttempts = 10

// clear is bucket_index_clear_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8365-L8395 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9111-L9141 at v20.2.4):
// bucket_clear_olh of the name's OLH entry, which takes the version marker
// with it. The caller has removed the OLH head, so a write of the key since is
// a plain one, whose entry the class files behind the marker. Without the
// marker nothing would name it, so the clear is refused while there is an entry
// there, and unfileNull then clears the OLH and puts the entry at the plain key
// at once.
func (b *bucketOLHIndex) clear(ctx context.Context, head *op.ObjectState) error {
	for range clearAttempts {
		if again, err := b.clearOnce(ctx, head, olhClear{}); !again {
			return err
		}
	}
	return fmt.Errorf("%w: other writers changed the index entries of %s under each of %d attempts to clear its olh",
		op.ErrUnknown, b.x.obj.Key.Name, clearAttempts)
}

// olhClear is what the caller of a clear knows of the key: olh is the name's
// OLH entry, which the clear compares when it is given, and written says that a
// write of the key's plain object follows.
type olhClear struct {
	olh     *rgw.BIEntry
	written bool
}

// clearOnce is one attempt of clear, as c says. It is bucket_clear_olh in an op
// that also compares, ahead of the class call, that no entry of the null
// version's data is behind the version marker, a missing key reading as empty,
// as unlinkInstance's compare does. The OSD applies the op whole or not at all,
// so any of these changed, an OLH entry another writer logged to under the same
// tag included, answers ECANCELED with nothing cleared, where the class's own
// check compares the tag alone, and unfileNull says what then follows and what
// again means.
func (b *bucketOLHIndex) clearOnce(ctx context.Context, head *op.ObjectState, c olhClear) (again bool, _ error) {
	if err := b.ofName(head.Key); err != nil {
		return false, err
	}
	err := b.x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
		if c.olh != nil {
			w.OmapCmp(c.olh.Idx, radosclient.CmpEQ, c.olh.Data)
		}
		w.OmapCmp(nullDataKey(b.x.obj.Key), radosclient.CmpEQ, nil)
		b.addClear(w, head)
	})
	if errors.Is(err, radosclient.ErrCanceled) {
		return b.unfileNull(ctx, head, c)
	}
	return false, err
}

func (b *bucketOLHIndex) addClear(w *radosclient.WriteOp, head *op.ObjectState) {
	rgw.ClearOLH(w, rgw.ClearOLHOp{Key: b.olhKey(), OLHTag: headOLHTag(head)}, b.x.s.release)
}

// unfileNull clears the name's OLH as clear does and, in the same op, moves the
// null version's data entry from behind the version marker to the plain key,
// as it would be had the write that made it found no OLH: pending ops
// included, which their completions then find there, and with nothing of a
// version left on it. The bucket's stats count the entry the same at either key.
// It undoes the class's convert_plain_entry_to_versioned
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1587-L1634 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1715-L1763 at v20.2.4),
// for which the class has no call, so the op compares every entry it read.
//
// It answers ECANCELED when the OLH entry is gone, another writer's, no longer
// as c.olh has it, when that is given, or holds a version again: whoever changed
// it replays and clears it. again is set when the entries changed under it, or
// none is behind the marker, for the caller to clear anew.
//
// An entry that does not decode is left where it is and the OLH cleared, as
// radosgw's clear does, and so is one that names data the head, read after it,
// does not hold, with no op pending: at the plain key it would list an object
// that is gone. A removal whose index completion failed leaves such an entry. A
// write of the key replaces it, so c.written moves it.
//
// A Tentacle reshard that logs a shard's writes to copy them again reads that
// log for them, which only the class's own calls write, so the move waits for
// it to end as for one that blocks writes. One that begins between the read and
// the move logs the class's removal of the plain key's entry and not the entry
// moved there, so the new shard ends without it (docs/differences.md, "A clear of
// a key's OLH keeps the entry of a null write that lands beside it").
func (b *bucketOLHIndex) unfileNull(ctx context.Context, head *op.ObjectState, c olhClear) (bool, error) {
	name, olhKey, nullKey := b.olhKey().Name, rgw.OLHDataKey(b.olhKey().Name), nullDataKey(b.x.obj.Key)
	again := false
	err := b.x.guardReshard(ctx, func(sh indexShard) error {
		again = false
		if err := b.x.s.w.completions.awaitSent(ctx, b.x.waitKey()); err != nil {
			return err
		}
		rop := radosclient.NewReadOp()
		status := rgw.GetBucketResharding(rop, b.x.s.release)
		res := rop.OmapGetValsByKeys([]string{name, olhKey, nullKey})
		if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		st, err := status.Result()
		if err != nil {
			return fmt.Errorf("%w: the reshard status of index shard %s: %w", op.ErrUnknown, sh.oid, err)
		}
		if st.ReshardStatus == rgw.ReshardInLogRecord {
			return radosclient.ErrBusyResharding
		}
		raw := res.Values
		if c.olh != nil && !bytes.Equal(raw[olhKey], c.olh.Data) {
			return radosclient.ErrCanceled
		}
		d := denc.NewDecoder(raw[olhKey])
		if e := rgw.DecodeOLHEntry(d); d.Err() != nil || e.Tag != headOLHTag(head) || e.Exists {
			return radosclient.ErrCanceled
		}
		if raw[nullKey] == nil {
			again = true
			return nil
		}
		moved, stored := unfiled(raw[name], raw[nullKey], b.x.s.release)
		if stored && !c.written {
			cur, rerr := b.x.s.readOLHHead(ctx, b.x.rec, olhHeadKey(b.x.obj.Key))
			if rerr != nil {
				return rerr
			}
			if !storesNull(cur) {
				moved = nil
			}
		}
		_, err = sh.pool.Write(ctx, sh.oid, b.x.guardedOp(func(w *radosclient.WriteOp) {
			for _, k := range []string{name, olhKey, nullKey} {
				w.OmapCmp(k, radosclient.CmpEQ, raw[k])
			}
			b.addClear(w, head)
			if moved != nil {
				w.OmapRmKeys([]string{nullKey})
				w.OmapSet(map[string][]byte{name: moved})
			}
		}), radosclient.OpFlagNone)
		again = errors.Is(err, radosclient.ErrCanceled)
		return err
	})
	if again {
		return true, nil
	}
	return false, err
}

// unfiled is null, the omap value of a null version's data entry, as a plain
// object's, or nil when it cannot take the place of plain, the value at the
// plain key: that is an object's own, or null does not decode. stored says that
// the entry names data and has no op pending.
func unfiled(plain, null []byte, r denc.Release) (moved []byte, stored bool) {
	if plain != nil {
		if en, err := decodeDirEntry(plain); err != nil || en.Flags&rgw.FlagVerMarker == 0 {
			return nil, false
		}
	}
	en, err := decodeDirEntry(null)
	if err != nil {
		return nil, false
	}
	en.Flags &^= rgw.FlagVer | rgw.FlagCurrent
	en.VersionedEpoch = 0
	return encodeAt(en, r), en.Exists && len(en.PendingMap) == 0
}

// nullDataStored is olhIndex's: whether the null version's data entry of
// head's name, as the class's link and unlink read it (dataEntry), never the
// null delete marker's, is in the index marked as existing.
func (b *bucketOLHIndex) nullDataStored(ctx context.Context, head *op.ObjectState) (bool, error) {
	if err := b.ofName(head.Key); err != nil {
		return false, err
	}
	en, _, err := b.dataEntry(ctx, olhHeadKey(head.Key))
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return en.Exists, nil
}

// getOLH is bi_get_olh
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L9465-L9485 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10214-L10234 at v20.2.4):
// the name's OLH entry, or radosclient.ErrNotFound when the name has none,
// the class's ENOENT from cls_cxx_map_get_val
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2655-L2659 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2823-L2827 at v20.2.4),
// once the bucket, read again, names the shard that answered it. An entry
// that does not decode is bi_get_olh's -EIO, UnknownError.
func (b *bucketOLHIndex) getOLH(ctx context.Context, head *op.ObjectState) (rgw.OLHEntry, error) {
	e, _, err := b.getOLHBI(ctx, head)
	return e, err
}

// getOLHBI is getOLH, returning beside the decoded entry the raw entry
// bi_get answered: the omap key and value as stored, which a later op can
// compare unchanged (clearOnce).
func (b *bucketOLHIndex) getOLHBI(ctx context.Context, head *op.ObjectState) (rgw.OLHEntry, rgw.BIEntry, error) {
	if err := b.ofName(head.Key); err != nil {
		return rgw.OLHEntry{}, rgw.BIEntry{}, err
	}
	var e rgw.OLHEntry
	var bi rgw.BIEntry
	err := b.x.readShard(ctx, func(sh indexShard) (err error) {
		e, bi, err = b.olhOn(ctx, sh)
		return err
	})
	return e, bi, err
}

// olhMoved reports whether the name's OLH entry is no longer was, as getOLHBI
// read it, with no value for one that was not there.
func (b *bucketOLHIndex) olhMoved(ctx context.Context, was rgw.BIEntry) (bool, error) {
	_, bi, err := b.getOLHBI(ctx, &op.ObjectState{Bucket: b.x.rec, Key: olhHeadKey(b.x.obj.Key)})
	if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		return false, fmt.Errorf("reading the olh entry again: %w", err)
	}
	return !bytes.Equal(bi.Data, was.Data), nil
}

// olhOn is getOLHBI's read of the shard sh.
func (b *bucketOLHIndex) olhOn(ctx context.Context, sh indexShard) (rgw.OLHEntry, rgw.BIEntry, error) {
	res, err := b.x.biGet(ctx, sh, b.olhKey(), rgw.BIIndexOLH)
	if err != nil {
		return rgw.OLHEntry{}, rgw.BIEntry{}, err
	}
	undecodable := func(err error) error {
		return fmt.Errorf("%w: %w: the olh entry of %s on index shard %s: %w", op.ErrUnknown, errUndecodable, b.x.obj.Key.Name, sh.oid, err)
	}
	bi, err := res.Result()
	if err != nil {
		return rgw.OLHEntry{}, rgw.BIEntry{}, undecodable(err)
	}
	e, err := res.OLHEntry()
	if err != nil {
		return rgw.OLHEntry{}, rgw.BIEntry{}, undecodable(err)
	}
	return e, bi, nil
}

// getInstanceEntry is the index entry of key's version as the class's
// read_key_entry resolves it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L946-L978 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1076-L1108 at v20.2.4),
// through bi_get, which reads one entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2617-L2664 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2785-L2832 at v20.2.4).
// A named instance is one Instance read of its entry. The null version, the
// empty instance, is first the Instance read of the plain key, which bi_get
// answers for an empty instance; when that entry is a version marker, the
// version's entries are behind it, and Plain reads, which take the key as
// given, read the null delete marker's entry and, when it is absent, the
// null data entry. The last read's ENOENT, radosclient.ErrNotFound, is the
// answer once the bucket, read again, names the shard that gave it; on a
// shard a reshard moved the name to, the resolution starts again from the
// plain key (docs/differences.md, "An index read of a versioned key that finds
// its shard gone reads the shard the bucket now names"). radosgw's
// bi_get_instance reads the plain key alone, which on a converted key is the
// version marker, and reads once through its caller's bucket info. An entry
// that does not decode is bi_get_instance's -EIO, UnknownError.
func (s *Store) getInstanceEntry(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (rgw.DirEntry, error) {
	en, _, err := s.getInstanceEntryBI(ctx, rec, key)
	return en, err
}

// getInstanceEntryBI is getInstanceEntry, returning beside the decoded entry
// the raw entry its last bi_get answered: the omap key and value as stored,
// which a later op can compare unchanged (olhMarkerCmp).
func (s *Store) getInstanceEntryBI(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (rgw.DirEntry, rgw.BIEntry, error) {
	x := s.newOLHIndex(rec, key).x
	k := versionKey(key)
	var en rgw.DirEntry
	var bi rgw.BIEntry
	err := x.readShard(ctx, func(sh indexShard) error {
		var err error
		en, bi, err = x.readKeyEntry(ctx, sh, k)
		return err
	})
	return en, bi, err
}

// errNothingBehindMarker marks, beside radosclient.ErrNotFound, a null version
// that is not there though the key has a version marker.
var errNothingBehindMarker = errors.New("no null version is behind the version marker")

// readKeyEntry is getInstanceEntry's one to three reads of k on sh, with the
// raw entry of the last.
func (x *indexOp) readKeyEntry(ctx context.Context, sh indexShard, k rgw.ObjKey) (rgw.DirEntry, rgw.BIEntry, error) {
	en, bi, err := x.dirEntryBI(ctx, sh, k, rgw.BIIndexInstance)
	if err != nil || k.Instance != "" || en.Flags&rgw.FlagVerMarker == 0 {
		return en, bi, err
	}
	en, bi, err = x.dirEntryBI(ctx, sh, rgw.ObjKey{Name: rgw.InstanceIndexKey(k, true)}, rgw.BIIndexPlain)
	if !errors.Is(err, radosclient.ErrNotFound) {
		return en, bi, err
	}
	en, bi, err = x.dirEntryBI(ctx, sh, rgw.ObjKey{Name: rgw.InstanceIndexKey(k, false)}, rgw.BIIndexPlain)
	if errors.Is(err, radosclient.ErrNotFound) {
		err = fmt.Errorf("%w: %w", errNothingBehindMarker, err)
	}
	return en, bi, err
}

// biGet runs bi_get of key's entry of type typ on sh as a read op of its own.
func (x *indexOp) biGet(ctx context.Context, sh indexShard, key rgw.ObjKey, typ rgw.BIIndexType) (*rgw.BIGetResult, error) {
	rop := radosclient.NewReadOp()
	res := rgw.BIGet(rop, key, typ, x.s.release)
	if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
		return nil, err
	}
	return res, nil
}

// dirEntry is the index entry bi_get of key and typ reads on sh, decoded.
func (x *indexOp) dirEntry(ctx context.Context, sh indexShard, key rgw.ObjKey, typ rgw.BIIndexType) (rgw.DirEntry, error) {
	en, _, err := x.dirEntryBI(ctx, sh, key, typ)
	return en, err
}

// dirEntryBI is dirEntry with the raw entry bi_get answered.
func (x *indexOp) dirEntryBI(ctx context.Context, sh indexShard, key rgw.ObjKey, typ rgw.BIIndexType) (rgw.DirEntry, rgw.BIEntry, error) {
	res, err := x.biGet(ctx, sh, key, typ)
	if err != nil {
		return rgw.DirEntry{}, rgw.BIEntry{}, err
	}
	bi, err := res.Result()
	if err != nil {
		return rgw.DirEntry{}, rgw.BIEntry{}, fmt.Errorf("%w: %w: the index entry %q on index shard %s: %w", op.ErrUnknown, errUndecodable, key.Name, sh.oid, err)
	}
	en, err := res.DirEntry()
	if err != nil {
		return rgw.DirEntry{}, rgw.BIEntry{}, fmt.Errorf("%w: %w: the index entry %q on index shard %s: %w", op.ErrUnknown, errUndecodable, key.Name, sh.oid, err)
	}
	return en, bi, nil
}
