package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// errNotOLH ends a follow whose second head read found the head no longer
// an OLH head.
var errNotOLH = errors.New("the head the olh update left is no olh head")

// StatObject implements op.ObjectStore: objectState without prefetch.
func (s *Store) StatObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return s.objectState(ctx, rec, key, false)
}

// noVersion is the state of a key whose instance names no version of it
// (meta.AliasedInstance), and nil for every other key: a state that does not
// exist, made without one RADOS op, so that each op answers such an instance
// as it answers a version that does not exist, on the key it is authorized
// on, and no head the instance spells is read and no entry of it looked up.
// A lifecycle pass and a listing's read again of an entry another gateway
// left at such an instance meet it here, and skip the version as they skip
// one whose head is gone (docs/differences.md, "A version id holding an
// underscore names no version").
//
// The refusal is repeated where a head's name is built (headRef), as the
// upload id's is (metaRef), so a caller that reads no state first is covered
// too.
func noVersion(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) *op.ObjectState {
	if !meta.AliasedInstance(key.Instance) {
		return nil
	}
	slog.DebugContext(ctx, "a version id holding an underscore names no version; answering as a version that does not exist",
		slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance))
	return &op.ObjectState{Bucket: rec, Key: key}
}

// StatForRemoval implements op.ObjectStore: objectState without prefetch,
// and for the null version named on a versioned key's OLH head that holds
// the null version's data, the entry the removal unlinks, which the class
// resolves in read_key_entry's order, the null delete marker first
// (getInstanceEntry). headState answers that head as the null data, as
// radosgw's get_obj_state does, and a null delete marker linked over the data
// leaves it there until the marker's replay removes it, for good where a
// refusal or a lock kept it, a state radosgw's unguarded replay never leaves
// (docs/differences.md, "A refused versioned removal re-links the version,
// unless a newer null write owns the null key"). A marker there is answered
// as namedVersion answers one. Its removal leaves the data while the index
// holds the data's record marked as existing, the replay's clear then
// trimming in its place (finishOLHLog); the record is read, one index read
// more, and where it is absent or not marked existing the marker's removal
// would clear the head and the data with it, so the head's state is the
// marker's NullData, whose lock a check of the removal judges as for a
// removal of the data. Anything else is answered as the head. The index is
// read only there: a head without OLH attrs has no version marker and so no
// null delete marker, and an OLH head without a manifest already goes to
// namedVersion.
func (s *Store) StatForRemoval(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	st, err := s.objectState(ctx, rec, key, false)
	if err != nil || key.Instance != meta.NullInstance || !st.Exists || !rec.Info.Versioned() {
		return st, err
	}
	if _, olh := st.Attrs[meta.AttrOLHVer]; !olh {
		return st, nil
	}
	v := key
	v.Instance = ""
	en, err := s.getInstanceEntry(ctx, rec, v)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return st, nil
	case err != nil:
		st.ReleaseHead()
		return nil, fmt.Errorf("looking up %s: %w", versionName(rec, key), err)
	case en.Flags&rgw.FlagDeleteMarker == 0:
		return st, nil
	}
	marker := &op.ObjectState{Bucket: rec, Key: key}
	recorded, err := s.nullDataRecorded(ctx, rec, v)
	switch {
	case err != nil:
		st.ReleaseHead()
		return nil, fmt.Errorf("looking up the record of the null data of %s: %w", versionName(rec, key), err)
	case recorded:
		st.ReleaseHead()
	default:
		marker.NullData = st
	}
	return s.markerState(ctx, marker, en)
}

// nullDataRecorded reports whether the index holds the record of the null
// version's data of key's name marked as existing, key's plain entry being
// the version marker: one bi_get of the null data key, which the class's
// link and unlink read behind it (nullDataEntry), and the read the replay's
// clear makes before it keeps the head (nullDataStored).
func (s *Store) nullDataRecorded(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (bool, error) {
	x := s.newOLHIndex(rec, key).x
	k := versionKey(olhHeadKey(key))
	var en rgw.DirEntry
	err := x.readShard(ctx, func(sh indexShard) error {
		var err error
		en, err = x.dirEntry(ctx, sh, rgw.ObjKey{Name: rgw.InstanceIndexKey(k, false)}, rgw.BIIndexPlain)
		return err
	})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	return en.Exists, nil
}

// PrefetchObject implements op.ObjectStore: objectState with prefetch.
func (s *Store) PrefetchObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return s.objectState(ctx, rec, key, true)
}

// objectState is get_obj_state_impl with follow_olh set, as
// Read::prepare reads an object's state
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6260-L6437 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6874-L7051 at v20.2.4):
// headState, and for a key named without an instance whose head carries
// olh.ver, the OLH head of a versioned key, followHead. A named version
// whose head is missing is looked up in the index (namedVersion). An
// instance that names no version is answered before either read
// (noVersion), so StatObject, StatForRemoval and PrefetchObject all answer
// it as a version that does not exist.
func (s *Store) objectState(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, prefetch bool) (*op.ObjectState, error) {
	if st := noVersion(ctx, rec, key); st != nil {
		return st, nil
	}
	st, err := s.headState(ctx, rec, key, prefetch)
	if err != nil {
		return nil, err
	}
	if _, olh := st.Attrs[meta.AttrOLHVer]; olh && key.Instance == "" {
		return s.statFollowed(ctx, rec, st, prefetch)
	}
	if !st.Exists && key.Instance != "" {
		return s.namedVersion(ctx, st)
	}
	return st, nil
}

// headState is get_obj_state_impl without following the OLH: statHead, but
// the null version named on an OLH head without a manifest does not exist,
// "read null version, and the head object only have olh info"
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6427-L6433 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7041-L7047 at v20.2.4).
func (s *Store) headState(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, prefetch bool) (*op.ObjectState, error) {
	st, err := s.statHead(ctx, rec, key, prefetch)
	if err != nil {
		return nil, err
	}
	if _, olh := st.Attrs[meta.AttrOLHVer]; olh && key.Instance == meta.NullInstance && st.Manifest == nil {
		st.ReleaseHead()
		return &op.ObjectState{Bucket: rec, Key: key}, nil
	}
	return st, nil
}

// followHead is get_olh_target_state
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6238-L6258 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6852-L6872 at v20.2.4):
// followOLH on head, a versioned key's OLH head as read, and the headState
// of the version it resolves, with the prefetch head was read with. A
// version whose key is head's, the null version, is head itself, as
// radosgw's object context hands back the state it already read for that
// key. A follow that answers not found, a current delete marker's among
// them, is a state that does not exist under head's key, with DeleteMarker
// set for the marker.
//
// When the follow runs the update for a pending modification, the head is
// read again once the update has run and the version resolved from that
// read, without a second update, where radosgw resolves it from the head as
// read before the update (docs/differences.md, "A read that replays a
// pending modification answers the version current after it"). A head that
// read finds gone, or no longer an OLH head, is the key's state as found.
//
// A version whose instance names no version is read through aliased, or, when
// that is nil, answers headRef's refusal.
func (s *Store) followHead(ctx context.Context, rec *op.BucketRecord, head *op.ObjectState, prefetch bool, aliased aliasedRead) (*op.ObjectState, error) {
	var found *op.ObjectState
	update := func(ctx context.Context, h *op.ObjectState) error {
		if err := s.updateOLH(ctx, rec, h); err != nil {
			return err
		}
		fresh, err := s.statHead(ctx, rec, h.Key, prefetch)
		if err != nil {
			return err
		}
		if _, olh := fresh.Attrs[meta.AttrOLHVer]; !olh {
			found = fresh
			return errNotOLH
		}
		h.ReleaseHead()
		*h = *fresh
		return nil
	}
	target, deleteMarker, err := s.followOLH(ctx, head, update)
	switch {
	case errors.Is(err, errNotOLH):
		head.ReleaseHead()
		return found, nil
	case errors.Is(err, radosclient.ErrNotFound):
		head.ReleaseHead()
		return &op.ObjectState{Bucket: rec, Key: head.Key, DeleteMarker: deleteMarker}, nil
	case err != nil:
		head.ReleaseHead()
		return nil, err
	}
	if target == head.Key {
		return head, nil
	}
	head.ReleaseHead()
	if aliased != nil && meta.AliasedInstance(target.Instance) {
		return aliased(ctx, rec, target)
	}
	return s.headState(ctx, rec, target, prefetch)
}

// namedVersion is the index lookup of st, the state of a version a request
// named whose head is missing, null included, on a bucket whose versioning
// was ever enabled: its entry as getInstanceEntry resolves it, which for the
// null version finds its delete marker behind the version marker. A delete
// marker's entry sets st's DeleteMarker when the marker is listed, which its
// list entry says: an unlink at an epoch below the OLH entry's takes a
// marker's list entry and leaves its instance entry
// (docs/ceph-upstream-bugs.md, "cls_rgw's bucket_unlink_instance at an older
// epoch leaves a delete marker's instance entry"). radosgw makes no such
// lookup, answering 404 for a marker as for a missing version. A listed
// marker's state carries its index entry's mtime and versioned_epoch, which
// tell it from any other marker, as a versioned delete's Expect compares them
// (expectRemoval): every marker's entry carries the tag "delete-marker"
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1350-L1358 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484 at v20.2.4).
func (s *Store) namedVersion(ctx context.Context, st *op.ObjectState) (*op.ObjectState, error) {
	rec := st.Bucket
	if !rec.Info.Versioned() {
		return st, nil
	}
	key := st.Key
	if key.Instance == meta.NullInstance {
		key.Instance = ""
	}
	en, err := s.getInstanceEntry(ctx, rec, key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return st, nil
	case err != nil:
		return nil, fmt.Errorf("looking up %s: %w", versionName(rec, st.Key), err)
	}
	if en.Flags&rgw.FlagDeleteMarker == 0 {
		return st, nil
	}
	return s.markerState(ctx, st, en)
}

// markerState is st, the state of a version a request named, as en, its
// index entry, a delete marker's, makes it: DeleteMarker set, with en's
// mtime and versioned_epoch, when en is listed.
func (s *Store) markerState(ctx context.Context, st *op.ObjectState, en rgw.DirEntry) (*op.ObjectState, error) {
	key := st.Key
	if key.Instance == meta.NullInstance {
		key.Instance = ""
	}
	listed, err := s.listed(ctx, st.Bucket, key, en)
	if err != nil {
		return nil, fmt.Errorf("looking up the list entry of %s: %w", versionName(st.Bucket, st.Key), err)
	}
	st.DeleteMarker = listed
	if listed {
		st.Mtime, st.VersionedEpoch = en.Meta.Mtime, en.VersionedEpoch
	}
	return st, nil
}

// listed reports whether en, the instance entry of key's version, has its
// list entry, the key get_list_index_key gives it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L302-L315 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L352-L365 at v20.2.4),
// read through bi_get on the shard of key's name.
func (s *Store) listed(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, en rgw.DirEntry) (bool, error) {
	_, ok, err := s.listEntry(ctx, rec, key, en)
	return ok, err
}

// listEntry is listed's read, answering the list entry itself.
func (s *Store) listEntry(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, en rgw.DirEntry) (rgw.DirEntry, bool, error) {
	x := s.newOLHIndex(rec, key).x
	list := rgw.ObjKey{Name: rgw.ListIndexKey(en.Key, en.VersionedEpoch)}
	var le rgw.DirEntry
	err := x.readShard(ctx, func(sh indexShard) error {
		var err error
		le, err = x.dirEntry(ctx, sh, list, rgw.BIIndexPlain)
		return err
	})
	if errors.Is(err, radosclient.ErrNotFound) {
		return rgw.DirEntry{}, false, nil
	}
	return le, err == nil, err
}

// unfollowedHead is the head a listing checks a pending entry against, read
// as get_obj_state reads it for check_disk_state, without following an OLH
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L10552 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L11280 at v20.2.4),
// so the null version's is the OLH head itself. An instance that names no
// version answers noVersion, as every other read of a state does: the listing's
// check of a pending or absent entry at such an instance is a reconciliation,
// not a request, and it must find no head rather than the refusal headRef
// would give it — an error there fails the whole listing, and with it every
// purge and every bucket removal, since each starts with a listing
// (checkDiskState, internal/driver/list.go).
//
// What that costs: told there is no head, the check suggests the entry away,
// so an entry whose head does exist is dropped from the listing, and the
// bypass-gc purge, which lists the same way, never sees it. Its head and
// tails are then reclaimed by nothing, where the refusal's predecessor freed
// them, and the purged bucket delete succeeds over them. Reading this head
// through purgeRef, as the purge's own read does, would keep the entry listed
// and let the purge free it; that is a numbered task, not this change
// (docs/differences.md, "A version id holding an underscore names no
// version").
func (s *Store) unfollowedHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	if st := noVersion(ctx, rec, key); st != nil {
		return st, nil
	}
	return s.readOLHHead(ctx, rec, key)
}

// readHead is statHead for the driver's own reads of a head it goes on to
// write or remove, which serve unversioned objects alone: it refuses the OLH
// head of a versioned object.
func (s *Store) readHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	st, err := s.statHead(ctx, rec, key, false)
	if err != nil {
		return nil, err
	}
	if _, ok := st.Attrs[meta.AttrOLHVer]; ok {
		slog.InfoContext(ctx, "refusing the olh head of a versioned object: versioning is not implemented",
			slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", st.Key.Name))
		return nil, fmt.Errorf("%w: %s/%s is the olh head of a versioned object", op.ErrNotImplemented, rec.Info.Bucket.Name, st.Key.Name)
	}
	return st, nil
}

// readOLHHead is get_obj_state without following the OLH, as set_olh and
// unlink_obj_instance read the key's OLH head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8694 at v19.2.7,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8793 at v19.2.7;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9440 at v20.2.4,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9539 at v20.2.4):
// statHead with no prefetch, which reads an OLH head as any other head.
func (s *Store) readOLHHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return s.statHead(ctx, rec, key, false)
}

// statHead is RGWRados::raw_obj_stat
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L8827-L8870 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L9771-L9814 at v20.2.4)
// followed by the decoding get_obj_state_impl does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6120-L6297 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6874-L7051 at v20.2.4):
// one RADOS op that reads the head's version, every xattr, the stat and,
// with prefetch, its first rgw_max_chunk_size bytes. A prefetch reads only
// while the memory budget has room for it now; without room the state has no
// Head, as a stat's has not, and a read takes the head's bytes with its data.
//
// A head longer than half the read request size (pooledRead) is served from
// the free list's buffer it was read into, which the state owns until
// st.HeadRelease runs, so it costs no copy. A shorter one is copied and its
// buffer goes back as statHead returns, so a small GET holds its few bytes
// and not a whole buffer. The release is the holder's alone, made once
// nothing can read Head, and the buffer never goes back for the end of a
// context, since a copy that outlives its client (context.WithoutCancel)
// writes Head as its data. A state never released leaves its buffer to the GC.
//
// The head keeps its share of the budget for as long as the request may hold
// the state, which it does to its end: until ctx ends, or until the release
// runs, the driver's discard of the state included. Writing the head to the
// client gives nothing back, since the head stays live. A head served from
// the buffer keeps the buffer's whole share; a copied one keeps its length,
// the rest going back as statHead returns.
func (s *Store) statHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, prefetch bool) (*op.ObjectState, error) {
	return s.statHeadVia(ctx, s.headRef, rec, key, prefetch)
}

// headRefOf names a head object, as headRef and the purge's purgeRef do.
type headRefOf func(context.Context, *op.BucketRecord, meta.ObjKey) (objRef, error)

// statHeadVia is statHead reading the head ref names: s.headRef for every
// caller but two, which read the head an instance naming no version spells
// (s.purgeRef): the admin bypass-gc purge, to free it, and uploadHead, to
// learn whether it names an upload's parts.
func (s *Store) statHeadVia(ctx context.Context, refOf headRefOf, rec *op.BucketRecord, key meta.ObjKey, prefetch bool) (*op.ObjectState, error) {
	ref, err := refOf(ctx, rec, key)
	if errors.Is(err, radosclient.ErrNotFound) {
		// radosgw's stat creates a missing data pool, opening it with create
		// set (rgw_get_rados_ref,
		// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_tools.cc#L107-L108 at v19.2.6,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_tools.cc#L108-L109 at v20.2.4),
		// and then finds no object in it. rgw-go creates no pool
		// (docs/differences.md).
		return &op.ObjectState{Bucket: rec, Key: key}, nil
	}
	if err != nil {
		return nil, err
	}
	rop := radosclient.NewReadOp()
	objv := version.Read(rop, s.release)
	xattrs := rop.GetXattrs()
	stat := rop.Stat()
	var (
		buf   *[]byte
		rd    *radosclient.ReadResult
		share int64
	)
	if prefetch {
		var ok bool
		if share, ok = s.mem.tryPrefetch(s.readCfg.chunk); ok {
			buf = s.headBuf()
			rd = rop.ReadInto(0, *buf)
		}
	}
	defer func() { s.mem.release(memPrefetch, share) }()
	settled := false
	defer func() {
		// A read that panicked, which the request's recovery survives, may
		// still fill the buffer: it never goes back, and leaves the lent bytes.
		if buf != nil && !settled {
			s.bufs.forget(buf)
		}
	}()
	ver, err := ref.pool.Read(ctx, ref.oid, rop, radosclient.OpFlagNone)
	settled = true
	// served is that st serves its head from buf, which then goes back with
	// st.HeadRelease and not as statHead returns.
	served := false
	if buf != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			// An op abandoned to its context may still fill the buffer, so
			// only one that ended goes back to the free list.
			s.bufs.forget(buf)
		} else {
			defer func() {
				if !served {
					s.bufs.put(buf)
				}
			}()
		}
	}
	st := &op.ObjectState{Bucket: rec, Key: key}
	if errors.Is(err, radosclient.ErrNotFound) {
		return st, nil
	}
	if err != nil {
		return nil, op.FromRADOS(err, op.ScopeObject)
	}
	st.Exists = true
	st.Epoch = ver
	// cls_version_read's completion leaves the version alone when its reply
	// does not decode
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/version/cls_version_client.cc#L66-L77 at v19.2.6
	// and v20.2.4).
	if v, verr := objv.Version(); verr == nil {
		st.Version = meta.ObjVersion(v)
	}
	st.Size, st.Mtime = stat.Size, stat.ModTime
	st.Attrs = filterAttrs(xattrs.Xattrs)
	handedOff := false
	if rd != nil {
		var kept int64
		if served = s.pooledRead(uint64(rd.N)); served { //nolint:gosec // a read count is never negative
			st.Head, kept = (*buf)[:rd.N], share
		} else {
			st.Head = slices.Clone(rd.Data[:rd.N])
			kept = min(share, int64(len(st.Head)))
		}
		st.HeadRelease, st.HeadForget = s.headRelease(ctx, kept, buf, served)
		share -= kept
		// A panic before the return hands the state to no one: the buffer is
		// forgotten, not put back, since the panic may have left it half read.
		defer func() {
			if !handedOff {
				st.ForgetHead()
			}
		}()
	}
	if err := decodeState(ctx, st); err != nil {
		st.ReleaseHead()
		return nil, &undecodableHead{err: err}
	}
	handedOff = true
	return st, nil
}

// headBuf returns a buffer of rgw_max_chunk_size bytes for a prefetch. The
// buffers come from the free list because a prefetch reads into a whole
// chunk however short the head is.
func (s *Store) headBuf() *[]byte { return s.bufs.get(s.readCfg.chunk) }

// headRelease is the HeadRelease of a head holding share w of the memory
// budget and, when lent, buf, the free list's buffer it is served from. The
// share goes back when ctx ends or the release runs; buf only when the
// release runs, and before the share, which covers it until it is back. The
// forget takes buf out of the free list's lent bytes without putting it back.
// One guard serves both, so buf is put back or forgotten, never both.
func (s *Store) headRelease(ctx context.Context, w int64, buf *[]byte, lent bool) (release, forget func()) {
	giveShare := s.mem.prefetchRelease(ctx, w)
	if !lent {
		return giveShare, nil
	}
	var once sync.Once
	release = func() {
		once.Do(func() { s.bufs.put(buf) })
		if giveShare != nil {
			giveShare()
		}
	}
	forget = func() { once.Do(func() { s.bufs.forget(buf) }) }
	return release, forget
}

// filterAttrs is rgw_filter_attrset over RGW_ATTR_PREFIX: the user.rgw. names
// only.
func filterAttrs(in map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(in))
	for k, v := range in {
		if strings.HasPrefix(k, meta.AttrPrefix) {
			out[k] = v
		}
	}
	return out
}

// undecodableHead is statHead's failure on a head it read and could not
// decode, which reading it again answers the same way, unlike a failed read.
type undecodableHead struct{ err error }

func (e *undecodableHead) Error() string { return e.err.Error() }

func (e *undecodableHead) Unwrap() error { return e.err }

// decodeState fills st's typed fields from its attrs in get_obj_state_impl's
// order, so a head that fails two ways fails as radosgw's does. An attr that
// does not decode is radosgw's -EIO, which its error table lacks, so it
// answers UnknownError (set_req_state_err,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L349-L353 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L362-L366 at v20.2.4).
func decodeState(ctx context.Context, st *op.ObjectState) error {
	rec := st.Bucket
	if etag, ok := st.Attrs[meta.AttrETag]; ok {
		// "get rid of extra null character at the end of the etag, as we used
		// to store it like that": radosgw drops it from the attr itself.
		if n := len(etag); n > 0 && etag[n-1] == 0 {
			etag = etag[:n-1]
			st.Attrs[meta.AttrETag] = etag
		}
		st.ETag = string(etag)
	}
	if b, ok := st.Attrs[meta.AttrCompression]; ok {
		ci, err := decodeAttr(b, meta.DecodeCompressionInfo)
		if err != nil {
			return fmt.Errorf("%w: decoding the compression info of %s/%s: %w", op.ErrUnknown, rec.Info.Bucket.Name, st.Key.Name, err)
		}
		st.Compression = &ci
	}
	st.Checksum = storedChecksum(ctx, st)
	st.WriteTag = string(st.Attrs[meta.AttrIDTag])
	if b, ok := st.Attrs[meta.AttrManifest]; ok {
		m, err := decodeAttr(b, meta.DecodeManifest)
		if err != nil {
			return fmt.Errorf("%w: decoding the manifest of %s/%s: %w", op.ErrUnknown, rec.Info.Bucket.Name, st.Key.Name, err)
		}
		// "patch manifest to reflect the head we just read, some manifests
		// might be broken due to old bugs"
		m = m.NameParts()
		setHead(&m, rec.Info.PlacementRule, meta.Obj{Bucket: rec.Info.Bucket, Key: st.Key}, st.Size)
		st.Size = m.ObjSize
		st.Manifest = &m
	}
	st.StorageClass = string(st.Attrs[meta.AttrStorageClass])
	st.ContentType = strings.TrimRight(string(st.Attrs[meta.AttrContentType]), "\x00")
	return nil
}

// storedChecksum is st's user.rgw.cksum, nil when there is none or
// cksum.DecodeAttr refuses it: radosgw reads the attr in the ops that show
// it, never in get_obj_state_impl, so a record it cannot read fails no read
// of the object. Such a record is logged at debug level, as radosgw's
// list_parts logs one it cannot decode
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2919-L2923 at v20.2.4).
// An attr with bytes past its record is one cksum.DecodeAttr refuses, where
// radosgw's checksum-mode GET aborts and its other readers take the record
// (docs/differences.md, "A stored checksum rgw-go cannot read whole is not
// shown").
func storedChecksum(ctx context.Context, st *op.ObjectState) *cksum.Cksum {
	b, ok := st.Attrs[meta.AttrCksum]
	if !ok {
		return nil
	}
	c, err := cksum.DecodeAttr(b)
	if err != nil {
		slog.DebugContext(ctx, "the stored checksum does not decode; the object shows none",
			slog.String("bucket", st.Bucket.Info.Bucket.Name), slog.String("key", st.Key.Name), slog.Any("error", err))
		return nil
	}
	return &c
}

// decodeAttr decodes an attr as radosgw's decode does, which leaves any
// bytes past the value unread.
func decodeAttr[T any](b []byte, decode func(*denc.Decoder) T) (T, error) {
	d := denc.NewDecoder(b)
	v := decode(d)
	return v, d.Err()
}

// setHead is RGWObjManifest::set_head
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_obj_manifest.h#L406-L415 at v19.2.6
// and v20.2.4). Its objs[0] inserts an empty piece where there is none, which
// the assignment here reproduces.
func setHead(m *meta.Manifest, rule meta.PlacementRule, obj meta.Obj, size uint64) {
	m.HeadPlacementRule = rule
	m.Obj = obj
	m.HeadSize = size
	if m.ExplicitObjs && size > 0 {
		if m.Objs == nil {
			m.Objs = map[uint64]meta.ManifestPart{}
		}
		p := m.Objs[0]
		p.Loc, p.Size = obj, size
		m.Objs[0] = p
	}
}
