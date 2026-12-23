package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A purge that takes a versioned bucket for one that was never versioned
// deletes each version as a plain object: its head goes, and its instance
// entry with the delete's index completion, while its list entry, the key's
// version marker and its OLH stay (docs/ceph-upstream-bugs.md, "radosgw's
// bucket purge on a record from before versioning leaves the OLH heads
// behind"). A delete of such a version by its id finds no instance entry and
// answers NoSuchKey, and one of a newer version that is whole does too, as the
// class makes the next version current through its instance entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1946-L1952 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2093-L2099 at v20.2.4).

// damagedVersion is a version an index shard lists and holds no instance entry
// for: the list entry's key and value as stored.
type damagedVersion struct {
	en      rgw.DirEntry
	listKey string
	listed  []byte
}

// RemoveDamagedVersions implements op.BucketStore. The versions go oldest
// first, so that no removal makes a damaged version current:
//   - under a key with an OLH entry, the instance entry is written back as the
//     list entry holds it, the version is removed as any other, the last with
//     the key's OLH, and the instance entry is then removed again, as the
//     removal of a version with no head completes nothing in the index: the
//     bucket's stats lost the version when its head went;
//   - under one without, for which the class looks for the version's list entry
//     at another epoch than its own, the list entry is removed.
//
// Each write compares the list entry, and that the instance entry is missing,
// with what was read, so a version another writer changed since is left.
func (s *Store) RemoveDamagedVersions(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (int, error) {
	idx := s.newOLHIndex(rec, key)
	what := rec.Info.Bucket.Name + "/" + key.Name
	damaged, err := s.damagedVersions(ctx, rec, idx)
	if err != nil || len(damaged) == 0 {
		return 0, err
	}
	removed := 0
	for i := range slices.Backward(damaged) {
		d := &damaged[i]
		_, _, err := idx.getOLHBI(ctx, &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)})
		orphan := errors.Is(err, radosclient.ErrNotFound)
		if err != nil && !orphan {
			return removed, fmt.Errorf("reading the olh entry of %s: %w", what, err)
		}
		if err := idx.writeDamaged(ctx, d, orphan); errors.Is(err, radosclient.ErrCanceled) {
			continue
		} else if err != nil {
			return removed, fmt.Errorf("repairing the index entries of %s version %s: %w", what, d.en.Key.Instance, err)
		}
		if !orphan {
			v := meta.ObjKey{Name: key.Name, NS: key.NS, Instance: d.en.Key.Instance}
			if _, err := s.removeVersion(ctx, rec, v, op.DeleteParams{}, nil); err != nil && !errors.Is(err, op.ErrNoSuchKey) {
				return removed, err
			}
			if err := idx.dropWritten(ctx, d); err != nil && !errors.Is(err, radosclient.ErrCanceled) {
				return removed, fmt.Errorf("removing the index entry of %s version %s: %w", what, d.en.Key.Instance, err)
			}
		}
		removed++
	}
	return removed, nil
}

// damagedVersions is the versions of idx's name listed without an instance
// entry whose head is gone, newest first.
func (s *Store) damagedVersions(ctx context.Context, rec *op.BucketRecord, idx *bucketOLHIndex) ([]damagedVersion, error) {
	var (
		out  []damagedVersion
		verr error
	)
	err := idx.listVersions(ctx, func(en rgw.DirEntry) bool {
		var d *damagedVersion
		if d, verr = s.damagedVersion(ctx, rec, idx, en); d != nil {
			out = append(out, *d)
		}
		return verr == nil
	})
	return out, cmp.Or(err, verr)
}

// damagedVersion is the version en lists as damagedVersions has it, or nil.
func (s *Store) damagedVersion(ctx context.Context, rec *op.BucketRecord, idx *bucketOLHIndex, en rgw.DirEntry) (*damagedVersion, error) {
	if en.Key.Instance == "" {
		return nil, nil
	}
	v := meta.ObjKey{Name: idx.x.obj.Key.Name, NS: idx.x.obj.Key.NS, Instance: en.Key.Instance}
	_, err := s.getInstanceEntry(ctx, rec, v)
	if err == nil {
		return nil, nil
	}
	if !errors.Is(err, radosclient.ErrNotFound) {
		return nil, fmt.Errorf("reading the index entry of %s: %w", versionName(rec, v), err)
	}
	head, err := s.readOLHHead(ctx, rec, v)
	if err != nil {
		return nil, fmt.Errorf("reading the head of %s: %w", versionName(rec, v), err)
	}
	if head.Exists {
		return nil, nil
	}
	d := damagedVersion{en: en, listKey: rgw.ListIndexKey(en.Key, en.VersionedEpoch)}
	if d.listed, err = idx.rawEntry(ctx, d.listKey); err != nil {
		return nil, fmt.Errorf("reading the list entry of %s: %w", versionName(rec, v), err)
	}
	if d.listed == nil {
		return nil, nil
	}
	return &d, nil
}

// rawEntry is the value stored at key on b's shard, or nil.
func (b *bucketOLHIndex) rawEntry(ctx context.Context, key string) ([]byte, error) {
	vals, err := b.rawEntries(ctx, []string{key})
	return vals[key], err
}

// rawEntries are the values stored at keys on b's shard, as one read finds
// them. A key with none is absent.
func (b *bucketOLHIndex) rawEntries(ctx context.Context, keys []string) (map[string][]byte, error) {
	vals := map[string][]byte{}
	err := b.x.readShard(ctx, func(sh indexShard) error {
		rop := radosclient.NewReadOp()
		res := rop.OmapGetValsByKeys(keys)
		if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		vals = maps.Clone(res.Values)
		return nil
	})
	return vals, err
}

// writeDamaged writes d's instance entry back, or with orphan removes its list
// entry, while the entries are as d has them; ErrCanceled when they are not.
func (b *bucketOLHIndex) writeDamaged(ctx context.Context, d *damagedVersion, orphan bool) error {
	instKey := rgw.InstanceIndexKey(d.en.Key, false)
	return b.x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
		w.OmapCmp(d.listKey, radosclient.CmpEQ, d.listed)
		w.OmapCmp(instKey, radosclient.CmpEQ, nil)
		if orphan {
			w.OmapRmKeys([]string{d.listKey})
			return
		}
		w.OmapSet(map[string][]byte{instKey: d.listed})
	})
}

// dropWritten removes the instance entry writeDamaged wrote, once d is not
// listed, while it is as written; ErrCanceled when either is not so.
func (b *bucketOLHIndex) dropWritten(ctx context.Context, d *damagedVersion) error {
	instKey := rgw.InstanceIndexKey(d.en.Key, false)
	return b.x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
		w.OmapCmp(d.listKey, radosclient.CmpEQ, nil)
		w.OmapCmp(instKey, radosclient.CmpEQ, d.listed)
		w.OmapRmKeys([]string{instKey})
	})
}
