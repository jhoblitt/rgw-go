package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// olhLoss is what healOLH found of a name: lost, that it has no OLH entry, or
// that the read of it failed, either way that a link or an unlink cannot
// require one; healed, that its version is linked again; and err, set for a
// delete by version id alone, why it cannot tell that the version needs no
// link, or could not link it.
type olhLoss struct {
	lost, healed bool
	err          error
}

// olhPendingLead is how long after a version's mtime its writer may have
// begun the version's link for healOLH to take a pending attr for that
// writer's. radosgw takes the mtime as it starts the head write and the attr's
// time in olh_init_modification, on one clock, with three RADOS ops awaited
// between them, the index prepare, the head write and the read of the OLH head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3207-L3209 at v19.2.7,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3324-L3372 at v19.2.7,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8694-L8699 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9440-L9445 at v20.2.4),
// milliseconds each; rgw-go awaits the index completion as well. A writer
// slower than this, one that waited out a reshard or whose link began again,
// leaves a key that is not repaired.
const olhPendingLead = 2 * time.Second

// healOLH links again the current version of idx's name when a clear_olh took
// the name's OLH entry with that version's link in it: radosgw's clear_olh
// clears the entry after a head removal that failed, whatever a writer has
// linked on the head since (docs/ceph-upstream-bugs.md, "radosgw's clear_olh
// clears the index's OLH entry after a failed head removal"). The version
// stays listed and flagged current, and the key's reads, writes and deletes
// no longer see it.
//
// It writes only where what it reads proves that the version is current and
// that nobody removed it, which the index alone cannot show: an unlink that
// finds no OLH entry changes neither entry of the version, and a second clear
// can take the log that names it. So all of these hold, or the key is left
// as it is:
//
//   - The name has no OLH entry and no plain entry, lists one version, a named
//     one flagged current, and holds that version's instance entry, at the
//     same epoch and with no index op pending (readLost). A removal carried
//     out takes the instance entry, as the class's unlink of a delete marker
//     itself does.
//   - Every op the version's own link was followed by has left its pending
//     attr on the head: an op inits before it links or unlinks, a replay that
//     applies it takes the attr, and any other attr stays for
//     rgw_olh_pending_timeout_sec. The version is younger than a quarter of
//     that, so no attr of an op after it has expired. Four clocks are in that,
//     the version's writer's, the later op's, the one that would expire the
//     attr and this gateway's, and the two differences between them add up:
//     the other three quarters allow each to be three eighths of the timeout.
//     A gateway set to a shorter timeout than this one's takes from that.
//   - A head that names the version has no pending attr but own, the caller's
//     op tag. Any other head, its olh.ver below the version's epoch, never
//     applied the version's link, and holds one attr, set within
//     olhPendingLead of the version's mtime: that link's writer's. The attr
//     alone does not say whose it is, since a radosgw cancels its own after a
//     link that failed, one that landed all the same included, and then a
//     delete's is the one left.
//   - A version of data has its head.
//
// The link is one op, not sent again, which asserts the version the shard was
// read at: any write of the shard since refuses it, another gateway's repair
// and a reshard's included. It carries the op tag of the attr already on the
// head, the version's writer's or the caller's, so that the replay that
// applies it takes that attr too, whichever gateway runs it, and a repair
// that is refused has written nothing. Its epoch is above the version's and
// above the head's olh.ver, which radosgw's replay requires.
//
// removing, when not "", is the instance of the version the caller is
// deleting. When that is the one version listed, it is linked again without
// the proof, under own when the proof gives no other tag, for the caller to
// unlink: an unlink that finds no OLH entry leaves the version's list entry,
// and the class then fails every unlink of the version listed above it, whose
// next it cannot read
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1936-L1952 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2083-L2100 at v20.2.4).
// That link compares the OLH entry as absent and the version's instance entry
// as read, not the whole shard. A caller that stops before its unlink leaves
// the version current, for the client that got no answer to delete again.
//
// head is the name's OLH head as the caller read it, for its key alone.
// Whatever the repair meets is logged and, but to a delete, answered as a key
// not repaired.
func (s *Store) healOLH(ctx context.Context, idx *bucketOLHIndex, head *op.ObjectState, own, removing string) olhLoss {
	if idx.x.blind() {
		return olhLoss{}
	}
	ctx = context.WithoutCancel(ctx)
	v, err := idx.readLost(ctx)
	v.lost = v.lost || err != nil
	if err == nil && v.en != nil {
		var h *op.ObjectState
		if h, err = s.readOLHHead(ctx, idx.x.rec, olhHeadKey(head.Key)); err == nil {
			v.healed, err = s.relinkLost(ctx, idx, h, v, own, removing)
		}
	}
	if removing != "" && !v.healed {
		v.err = err
	}
	attrs := []any{slog.String("bucket", idx.x.rec.Info.Bucket.Name), slog.String("key", head.Key.Name)}
	switch {
	case err != nil:
		slog.WarnContext(ctx, "could not repair a key whose olh entry the bucket index may have lost", append(attrs, slog.Any("error", err))...)
	case v.healed:
		slog.InfoContext(ctx, "linked again a key's current version, whose olh entry the bucket index had lost",
			append(attrs, slog.String("instance", v.en.Key.Instance))...)
	}
	return v.olhLoss
}

// lostOLH is a name's entries as readLost read them: en, the instance entry
// of its one version when that may be repaired, inst its bytes, on the shard
// sh at version ver.
type lostOLH struct {
	olhLoss
	en   *rgw.DirEntry
	inst rgw.BIEntry
	sh   indexShard
	ver  uint64
}

// readLost reads what a repair of b's name decides on, straight from the
// shard's omap, whose version the reads answer and the class's calls do not
// need: the OLH and plain entries and the first two of its list, and, when
// they leave one version to repair, that version's instance entry. The link
// asserts the first read's version, so no write came between the two.
func (b *bucketOLHIndex) readLost(ctx context.Context) (lostOLH, error) {
	var v lostOLH
	name := b.olhKey().Name
	olh := rgw.OLHDataKey(name)
	err := b.x.readShard(ctx, func(sh indexShard) error {
		v = lostOLH{sh: sh}
		rop := radosclient.NewReadOp()
		keys := rop.OmapGetValsByKeys([]string{olh, name})
		// The name's list entries are the first keys after the plain one: a
		// filter cannot hold the NUL that sets them apart.
		list := rop.OmapGetVals(name, name, 2)
		var err error
		if v.ver, err = sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		if _, ok := keys.Values[olh]; ok {
			return nil
		}
		v.lost = true
		maps.DeleteFunc(list.Values, func(k string, _ []byte) bool { return !strings.HasPrefix(k, name+"\x00v") })
		if _, plain := keys.Values[name]; plain || len(list.Values) != 1 {
			return nil
		}
		var listed rgw.DirEntry
		for k, val := range list.Values {
			if listed, err = decodeDirEntry(val); err != nil {
				return fmt.Errorf("the list entry %q on index shard %s: %w", k, sh.oid, err)
			}
		}
		if listed.Key.Instance == "" || listed.Flags&rgw.FlagCurrent == 0 {
			return nil
		}
		k := rgw.InstanceIndexKey(listed.Key, false)
		rop = radosclient.NewReadOp()
		inst := rop.OmapGetValsByKeys([]string{k})
		if _, err = sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		val, ok := inst.Values[k]
		if !ok {
			return nil
		}
		en, err := decodeDirEntry(val)
		if err != nil {
			return fmt.Errorf("the instance entry %q on index shard %s: %w", k, sh.oid, err)
		}
		marker := en.Flags&rgw.FlagDeleteMarker != 0
		if en.VersionedEpoch == listed.VersionedEpoch && len(en.PendingMap) == 0 && (marker || en.Exists) {
			v.en, v.inst = &en, rgw.BIEntry{Type: rgw.BIIndexInstance, Idx: k, Data: val}
		}
		return nil
	})
	return v, err
}

// decodeDirEntry decodes an index entry of a version as its shard's omap
// holds it.
func decodeDirEntry(b []byte) (rgw.DirEntry, error) {
	d := denc.NewDecoder(b)
	en := rgw.DecodeDirEntry(d)
	if err := d.Err(); err != nil {
		return rgw.DirEntry{}, fmt.Errorf("%w: %w: %w", op.ErrUnknown, errUndecodable, err)
	}
	return en, nil
}

// relinkLost links v.en again when head, read after v, proves what healOLH
// says it must, or when v.en is the version removing names, and replays the
// link. It reports whether the link landed.
func (s *Store) relinkLost(ctx context.Context, idx *bucketOLHIndex, head *op.ObjectState, v lostOLH, own, removing string) (bool, error) {
	removes := v.en.Key.Instance == removing
	tag, err := s.lostOpTag(head, *v.en, own)
	if removes && (err != nil || tag == "") {
		tag, err = own, nil
	}
	if err != nil || tag == "" {
		return false, err
	}
	key, marker := indexToObjKey(v.en.Key), v.en.Flags&rgw.FlagDeleteMarker != 0
	if !marker && !removes {
		switch st, herr := s.readOLHHead(ctx, idx.x.rec, key); {
		case herr != nil:
			return false, herr
		case !st.Exists:
			return false, nil
		}
	}
	f := olhLinkFields{deleteMarker: marker, epoch: max(v.en.VersionedEpoch, olhVer(head)) + 1}
	if marker {
		f.meta = v.en.Meta
	}
	if removes {
		f.cmps = []rgw.BIEntry{{Type: rgw.BIIndexOLH, Idx: rgw.OLHDataKey(idx.olhKey().Name)}, v.inst}
		err = idx.linkOLH(ctx, head, key, tag, f)
	} else {
		_, err = v.sh.pool.Write(ctx, v.sh.oid, idx.x.guardedOp(func(w *radosclient.WriteOp) {
			w.AssertVersion(v.ver)
			idx.addLink(w, head, key, tag, f)
		}), radosclient.OpFlagNone)
	}
	if err != nil {
		return false, fmt.Errorf("linking version %q: %w", key.Instance, err)
	}
	if err := s.updateOLH(ctx, idx.x.rec, head); err != nil && !errors.Is(err, radosclient.ErrCanceled) {
		return true, fmt.Errorf("replaying the link of version %q: %w", key.Instance, err)
	}
	return true, nil
}

// deadLooks is the listed versions one write looks for the data of, before it
// calls one dead (versionDead): the most aboveLost removes in its link's op.
const deadLooks = 16

// aboveLost is f, a link of a version of b's name that names no epoch, as it
// is sent once the name was found without an OLH entry, or with one behind head
// (liftLink). The class starts an entry it makes at epoch 2, while head, the name's OLH head, keeps the olh.ver
// its old entry had brought it to, and a replay passes over a link at or below
// olh.ver. So while the name has no entry, or one that a writer that chose no
// epoch started since, below olh.ver or below a version the name lists, the
// link names the epoch above all of them, never 1, which is a converted plain
// entry's, and its op compares the entry as read, an absent one as empty: a
// link or an unlink landing after the read refuses it. The class takes a named
// epoch at or above its entry's, and counts on from there for the next link
// that names none
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1503-L1517 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1630-L1644 at v20.2.4).
// Over any other entry the class's next epoch is high enough, and the link
// only requires that there is one.
//
// The class cannot unlink a version while the one listed right below it has no
// instance entry, so the link's op leaves none such below the new version:
//   - It takes the dead versions listed first (versionDead) off the list, up to
//     deadLooks of them, each list entry compared as read and each instance
//     entry as absent. A data write prepares its version's instance entry before
//     it writes the head, so data that lands after the look refuses the op,
//     unless a listing has expired the prepared entry in between.
//   - The first version that stays, stored, not looked for or its look failed,
//     has its instance entry required as read. An absent one is written again
//     from the list entry: the class writes the two alike (write_obj_entries,
//     https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1296-L1315 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1421-L1441 at v20.2.4).
//     A radosgw's delete of that version that begins and ends after the read,
//     its clear included, refuses the op too, where the name's OLH entry alone
//     would again be as read.
//
// Of a null version listed twice, as a null write under way or ended since the
// loss leaves it, the op leaves one list entry (nullConversion).
func (b *bucketOLHIndex) aboveLost(ctx context.Context, head *op.ObjectState, f olhLinkFields) (olhLinkFields, error) {
	k := rgw.OLHDataKey(b.olhKey().Name)
	floor := max(olhVer(head), 1)
	top, err := b.readTop(ctx, k)
	if err == nil && !top.ranked {
		err = b.instanceEntries(ctx, func(e instanceEntry) { floor = max(floor, e.en.VersionedEpoch) })
	}
	if err != nil {
		return f, fmt.Errorf("reading the epochs of %s, whose olh entry is gone or behind: %w", b.olhKey().Name, err)
	}
	floor = max(floor, top.epoch)
	f.cmps = slices.Concat(f.cmps, top.cmps)
	f.unlist, f.restore, f.null = top.dead, top.restore, top.null
	if top.olh != nil {
		d := denc.NewDecoder(top.olh)
		e := rgw.DecodeOLHEntry(d)
		if err := d.Err(); err != nil {
			return f, fmt.Errorf("%w: %w: the olh entry of %s: %w", op.ErrUnknown, errUndecodable, b.olhKey().Name, err)
		}
		if e.Epoch >= floor {
			f.hasOLH = true
			return f, nil
		}
	}
	if floor == math.MaxUint64 {
		return f, fmt.Errorf("%w: no epoch is left above those of %s, whose olh entry is gone or behind", op.ErrUnknown, b.olhKey().Name)
	}
	f.epoch, f.hasOLH = floor+1, false
	f.cmps = append(f.cmps, rgw.BIEntry{Type: rgw.BIIndexOLH, Idx: k, Data: top.olh})
	return f, nil
}

// olhTop is what readTop read of a name: olh, its OLH entry as stored, nil for
// none; dead, the keys of the list entries of the dead versions listed first,
// and of the null version's where its instance entry has it listed elsewhere;
// epoch, that of the first version after them, 0 for none; restore, that
// version's instance entry where it has none, by its key; null, as
// nullConversion has it; cmps, the entries all of this rests on, as read; and
// ranked, unset where epoch may not be the highest of the name's, as the list's
// order shows it only below 2^32 (rgw.DecreasingStr), and not past an entry that
// does not decode.
type olhTop struct {
	olh     []byte
	dead    []string
	epoch   uint64
	restore map[string][]byte
	null    map[string][]byte
	cmps    []rgw.BIEntry
	ranked  bool
}

// readTop reads the OLH entry of b's name, under k, and the versions it lists
// first, down to the first that is not dead, as olhTop says.
func (b *bucketOLHIndex) readTop(ctx context.Context, k string) (olhTop, error) {
	name := b.olhKey().Name
	var (
		top    olhTop
		keys   []string
		ents   []rgw.DirEntry
		list   map[string][]byte
		stored map[string][]byte
		// The name's plain entry, and the null version's instance and list entries.
		plain, null, listed rgw.BIEntry
	)
	err := b.x.readShard(ctx, func(sh indexShard) error {
		top, keys, ents = olhTop{ranked: true}, nil, nil
		rop := radosclient.NewReadOp()
		plain = rgw.BIEntry{Type: rgw.BIIndexPlain, Idx: name}
		null = rgw.BIEntry{Type: rgw.BIIndexInstance, Idx: rgw.InstanceIndexKey(b.olhKey(), false)}
		olh := rop.OmapGetValsByKeys([]string{k, plain.Idx, null.Idx})
		vals := rop.OmapGetVals(name, name, deadLooks+1)
		if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		top.olh, plain.Data, null.Data, list = olh.Values[k], olh.Values[plain.Idx], olh.Values[null.Idx], vals.Values
		for _, lk := range slices.Sorted(maps.Keys(list)) {
			if !strings.HasPrefix(lk, name+"\x00v") {
				break
			}
			en, err := decodeDirEntry(list[lk])
			if err != nil {
				top.ranked = false
				break
			}
			keys, ents = append(keys, lk), append(ents, en)
		}
		listed = rgw.BIEntry{Type: rgw.BIIndexPlain}
		var more []string
		if en, err := decodeDirEntry(null.Data); err == nil {
			listed.Idx = rgw.ListIndexKey(b.olhKey(), en.VersionedEpoch)
			more = []string{listed.Idx}
		}
		var err error
		stored, err = storedInstances(ctx, sh, ents, more...)
		listed.Data = stored[listed.Idx]
		return err
	})
	if err != nil {
		return top, err
	}
	for i := range ents {
		ik := instanceKey(&ents[i])
		data, ok := stored[ik]
		if ok && ik == null.Idx && listed.Data != nil && listed.Idx != keys[i] {
			// A null write linked since the loss, and left this one (nullConversion).
			top.dead = append(top.dead, keys[i])
			top.cmps = append(top.cmps, rgw.BIEntry{Type: rgw.BIIndexPlain, Idx: keys[i], Data: list[keys[i]]}, null, listed)
			continue
		}
		top.cmps = append(top.cmps, rgw.BIEntry{Type: rgw.BIIndexInstance, Idx: ik, Data: data})
		if !ok {
			top.cmps = append(top.cmps, rgw.BIEntry{Type: rgw.BIIndexPlain, Idx: keys[i], Data: list[keys[i]]})
			dead, lookErr := i < deadLooks, error(nil)
			if dead {
				dead, lookErr = b.versionDead(ctx, &ents[i])
			}
			switch {
			case ctx.Err() != nil:
				return top, ctx.Err()
			case lookErr != nil:
				slog.WarnContext(ctx, "could not look for the data of a version listed without its instance entry; it stays listed",
					slog.String("bucket", b.x.obj.Bucket.Name), slog.String("key", name), slog.String("instance", ents[i].Key.Instance), slog.Any("error", lookErr))
			case dead:
				top.dead = append(top.dead, keys[i])
				continue
			}
			top.restore = map[string][]byte{ik: list[keys[i]]}
			if ik == null.Idx {
				listed.Idx, listed.Data = keys[i], list[keys[i]]
			}
		}
		top.epoch, top.ranked = ents[i].VersionedEpoch, ents[i].VersionedEpoch < 1<<32
		break
	}
	if top.olh == nil && listed.Data != nil {
		top.cmps = append(top.cmps, plain)
		if top.null, err = b.nullConversion(plain, null, listed); err != nil {
			return top, err
		}
		if top.null != nil {
			top.cmps = append(top.cmps, null, listed)
		}
	}
	return top, nil
}

// nullConversion is the null version's instance and list entries, by key, as a
// link that finds no OLH entry is to leave them, given plain, the name's plain
// entry, and null and listed, the null version's instance entry, which may be
// gone, and its list entry; nil where the class leaves them right. A clear takes
// the name's version marker with its OLH entry, so a null write prepared since is
// on a plain entry, which the class converts to the null version's entries at
// epoch 1
// (convert_plain_entry_to_versioned,
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1587-L1634 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1715-L1763 at v20.2.4).
// It leaves listed where it was, and a later link or unlink of the null version
// takes only the new one off the list. Once the null version is deleted, nothing
// is behind listed, and the version linked above it cannot be unlinked. So the
// null version is converted at the epoch it is listed at, and keeps its place.
// Where a null write's own link came first, listed is stale already, and readTop
// has it taken off.
//
// A plain entry only prepared does not exist, and the class removes such an entry
// once its last op cancels
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1095-L1109 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1230-L1244 at v20.2.4),
// with the null version still stored and listed. So the null version keeps its
// own entry until a null write completes. The ops pending on either entry go to
// its instance entry, where each completes or cancels, and not to its list entry,
// which none would clear: a radosgw's listing repairs a pending one over the
// name's version marker (docs/ceph-upstream-bugs.md, "radosgw's listing repair of
// a null version's list entry overwrites or removes the key's version marker").
func (b *bucketOLHIndex) nullConversion(plain, null, listed rgw.BIEntry) (map[string][]byte, error) {
	if plain.Data == nil {
		return nil, nil
	}
	en, err := decodeDirEntry(plain.Data)
	if err != nil {
		return nil, err
	}
	was, err := decodeDirEntry(listed.Data)
	if err != nil {
		return nil, err
	}
	if (en.Flags|was.Flags)&(rgw.FlagVerMarker|rgw.FlagDeleteMarker) != 0 || was.VersionedEpoch <= 1 {
		return nil, nil
	}
	own := was
	if null.Data != nil {
		if own, err = decodeDirEntry(null.Data); err != nil {
			return nil, err
		}
	}
	pending := slices.Concat(own.PendingMap, en.PendingMap)
	if !en.Exists {
		en = own
	}
	en.PendingMap = pending
	en.VersionedEpoch, en.Flags = was.VersionedEpoch, en.Flags&^rgw.FlagCurrent|rgw.FlagVer
	inst := encodeAt(en, b.x.s.release)
	en.PendingMap = nil
	return map[string][]byte{rgw.InstanceIndexKey(b.olhKey(), false): inst, listed.Idx: encodeAt(en, b.x.s.release)}, nil
}

// instanceKey is the omap key of the instance entry behind en, a version's list
// entry: a null delete marker's is not the null version's.
func instanceKey(en *rgw.DirEntry) string {
	return rgw.InstanceIndexKey(en.Key, en.Key.Instance == "" && en.Flags&rgw.FlagDeleteMarker != 0)
}

// storedInstances is the instance entries sh holds behind ents, and its entry
// under each of more, by omap key; none without ents.
func storedInstances(ctx context.Context, sh indexShard, ents []rgw.DirEntry, more ...string) (map[string][]byte, error) {
	if len(ents) == 0 {
		return nil, nil
	}
	keys := make([]string, len(ents))
	for i := range ents {
		keys[i] = instanceKey(&ents[i])
	}
	keys = append(keys, more...)
	rop := radosclient.NewReadOp()
	res := rop.OmapGetValsByKeys(keys)
	_, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone)
	return res.Values, err
}

// versionDead reports whether nothing is stored of the version en lists, a list
// entry of b's name found with no instance entry: a named delete marker, which
// is its index entries alone, or a named version whose head is absent. Such an
// entry is what an unlink that found no OLH entry leaves of a version deleted
// (docs/ceph-upstream-bugs.md, "cls_rgw's unlink of a version fails when the
// next one listed has no instance entry"). An index can also lose the instance
// entry of a version still stored. A null version is never called dead: a
// write of one may be prepared on the plain entry, and leave no instance entry.
// Nor is a version whose id names no head of its own (meta.AliasedInstance),
// whose look fails.
func (b *bucketOLHIndex) versionDead(ctx context.Context, en *rgw.DirEntry) (bool, error) {
	switch {
	case en.Key.Instance == "":
		return false, nil
	case en.Flags&rgw.FlagDeleteMarker != 0:
		return true, nil
	}
	key := b.x.obj.Key
	key.Instance = en.Key.Instance
	stored, err := b.x.s.versionStored(ctx, b.x.rec, key)
	return err == nil && !stored, err
}

// anyLive reports whether any of ents, list entries of b's name, is not dead:
// one has an instance entry, or is not found dead (versionDead), or is past the
// deadLooks it looks at. A look that fails is returned.
func (b *bucketOLHIndex) anyLive(ctx context.Context, ents []rgw.DirEntry) (bool, error) {
	indexed := false
	err := b.x.readShard(ctx, func(sh indexShard) error {
		stored, err := storedInstances(ctx, sh, ents)
		indexed = len(stored) > 0
		return err
	})
	if err != nil {
		return false, fmt.Errorf("reading the instance entries behind the versions of %s listed: %w", b.olhKey().Name, err)
	}
	if indexed || len(ents) > deadLooks {
		return true, nil
	}
	for i := range ents {
		if dead, err := b.versionDead(ctx, &ents[i]); err != nil || !dead {
			return true, err
		}
	}
	return false, nil
}

// lostOpTag is the op tag to link en again under, that of a pending attr on
// head, or "" when head does not prove that nothing followed en's link
// (healOLH). own is the caller's op tag, whose attr is on head too, or "".
func (s *Store) lostOpTag(head *op.ObjectState, en rgw.DirEntry, own string) (string, error) {
	window := s.olhPendingTimeout() / 4
	if age := s.now().Sub(en.Meta.Mtime); !head.Exists || age >= window || age <= -window {
		return "", nil
	}
	var others []string
	for name := range head.Attrs {
		if tag, ok := strings.CutPrefix(name, meta.AttrOLHPendingPrefix); ok && tag != own {
			others = append(others, tag)
		}
	}
	info, err := decodeOLHInfo(head, head.Attrs[meta.AttrOLHInfo])
	if err != nil {
		return "", err
	}
	if versionKey(info.Target.Key) == en.Key {
		if len(others) == 0 {
			return own, nil
		}
		return "", nil
	}
	if olhVer(head) >= en.VersionedEpoch || len(others) != 1 {
		return "", nil
	}
	d := denc.NewDecoder(head.Attrs[meta.AttrOLHPendingPrefix+others[0]])
	begun := meta.DecodeOLHPendingInfo(d).Time
	if err := d.Err(); err != nil {
		return "", fmt.Errorf("the pending attr of op %q on the olh head of %s: %w", others[0], head.Key.Name, err)
	}
	if lead := begun.Sub(en.Meta.Mtime); lead < 0 || lead > olhPendingLead {
		return "", nil
	}
	return others[0], nil
}

// olhVer is head's olh.ver, 0 when no replay has written one.
func olhVer(head *op.ObjectState) uint64 {
	ver, err := strconv.ParseUint(string(head.Attrs[meta.AttrOLHVer]), 10, 64)
	if err != nil {
		return 0
	}
	return ver
}

// olhApplied reports whether a replay has written head, whose name then has
// an OLH entry in the index until a clear removes both.
func olhApplied(head *op.ObjectState) bool { return head.Exists && olhVer(head) > 0 }

// pendingOLHOps is the number of pending attrs on head.
func pendingOLHOps(head *op.ObjectState) int {
	n := 0
	for name := range head.Attrs {
		if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
			n++
		}
	}
	return n
}

// statFollowed is followHead for a request's read of head, a versioned key's
// OLH head as read. A read that finds neither a version nor a delete marker
// behind a head with one pending attr, which a writer whose link was lost
// leaves (healOLH), looks for that loss, and reads the key again once it is
// repaired.
func (s *Store) statFollowed(ctx context.Context, rec *op.BucketRecord, head *op.ObjectState, prefetch bool) (*op.ObjectState, error) {
	key, pending := head.Key, pendingOLHOps(head)
	st, err := s.followHead(ctx, rec, head, prefetch, nil)
	if err != nil || st.Exists || st.DeleteMarker || pending != 1 {
		return st, err
	}
	if !s.healOLH(ctx, s.newOLHIndex(rec, key), head, "", "").healed {
		return st, nil
	}
	again, err := s.headState(ctx, rec, key, prefetch)
	if err != nil {
		return nil, err
	}
	if _, olh := again.Attrs[meta.AttrOLHVer]; !olh {
		return again, nil
	}
	return s.followHead(ctx, rec, again, prefetch, nil)
}
