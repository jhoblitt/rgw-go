package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// refuseOtherNames ends a removal of cur, before it deletes anything, with
// op.ErrNamedElsewhere when another name loads the bucket's id, and so its
// index and objects, or when that cannot be told. radosgw's rename makes such
// a name: it removes the bucket from its ACL owner's list, writes the instance
// under the new name, the new owner's list entry and the new name's entry
// point, and only then removes the old entry point and instance
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1117-L1183 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1268-L1334 at v20.2.4),
// so one that stopped leaves nothing on the old name to tell it by.
//
// The other names are found by their instances (otherNames), at the cost of a
// listing of the zone's bucket metadata. A purge, which destroys what the other
// name's owner holds, always pays it. The removal of an empty bucket pays it
// only when the owner's list does not vouch for the bucket (listedUnderACL),
// which costs one read, and is checked twice: before the removal aborts an
// upload, and once it has its claim, as a rename may have run in between. The
// list can vouch for a bucket with two names: the
// rename goes on when its removal of the entry fails, and the old owner's
// CreateBucket of the name writes the entry again in radosgw
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L173-L190 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L183-L207 at v20.2.4).
// rgw-go itself puts no entry back for such a bucket (restoreEntry,
// refuseSecondName).
//
// An instance under another name whose entry point does not load the id is a
// rename's too: one that has not written the entry point yet, or one that
// stopped before it removed the old instance. In the second cur is the renamed
// bucket, which its owner's list names, and its purge goes on.
func (s *Store) refuseOtherNames(ctx context.Context, cur *op.BucketRecord, purge bool) error {
	b := cur.Info.Bucket
	listed := s.listedUnderACL(ctx, cur)
	if listed && !purge {
		return nil
	}
	others, err := s.otherNames(ctx, b)
	if err != nil {
		slog.WarnContext(ctx, "could not tell whether another name loads a bucket, so it is not removed",
			slog.String("bucket", b.Key()), slog.Any("error", err))
		return fmt.Errorf("%w: %w", op.ErrNamedElsewhere, err)
	}
	for i := range others {
		o := &others[i]
		if listed {
			if loads, err := s.nameLoads(ctx, o, b.ID); err == nil && !loads {
				continue
			}
		}
		slog.WarnContext(ctx, "a bucket rename that did not finish left the bucket's index and objects to two names, so it is not removed; "+
			"see docs/differences.md for the ways out",
			slog.String("bucket", b.Key()), slog.String("other", o.Key()))
		return fmt.Errorf("bucket %s has an instance under another name, %s: %w", b.Key(), o.Key(), op.ErrNamedElsewhere)
	}
	return nil
}

// nameLoads reports whether the entry point of o's name loads the bucket id,
// read past the metadata cache.
func (s *Store) nameLoads(ctx context.Context, o *meta.BucketID, id string) (bool, error) {
	e, err := s.readEntryPointFrom(ctx, o.Tenant, o.Name, true)
	if errors.Is(err, op.ErrNoSuchBucket) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return e.ep.Bucket.ID == id, nil
}

// refuseSecondName ends a change that would write b into an owner's list, and
// so vouch for it to the removal of an empty bucket (refuseOtherNames), with
// op.ErrNamedElsewhere when a name other than b's own and dst loads its id, or
// when that cannot be told. An instance no entry point loads does not refuse
// it, so that a link gives up a rename that stopped before its entry point.
func (s *Store) refuseSecondName(ctx context.Context, b, dst meta.BucketID) error {
	o, err := s.secondName(ctx, b, dst)
	if err != nil {
		return err
	}
	if o != nil {
		return fmt.Errorf("bucket %s is also loaded by %s: %w", b.Key(), o.Key(), op.ErrNamedElsewhere)
	}
	return nil
}

// secondName is the name refuseSecondName finds, nil for none, and
// op.ErrNamedElsewhere when it cannot be told.
func (s *Store) secondName(ctx context.Context, b, dst meta.BucketID) (*meta.BucketID, error) {
	others, err := s.otherNames(ctx, b)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", op.ErrNamedElsewhere, err)
	}
	for i := range others {
		o := &others[i]
		if o.Tenant == dst.Tenant && o.Name == dst.Name {
			continue
		}
		loads, err := s.nameLoads(ctx, o, b.ID)
		if err != nil {
			return nil, fmt.Errorf("%w: reading the entry point of %s: %w", op.ErrNamedElsewhere, o.Key(), err)
		}
		if loads {
			return o, nil
		}
	}
	return nil, nil
}

// restoreEntry links b to owner unless owner's list names it already, and
// reports whether it did. It leaves out, with a warning, a bucket another name
// has an instance of, or may have: radosgw's rename takes the entry away first,
// and putting it back would vouch for the bucket to its removal by this name
// (refuseOtherNames). limit is linkWithin's.
func (s *Store) restoreEntry(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time, limit *op.BucketLimit) (bool, error) {
	ent, _, err := s.ownerEntry(ctx, owner, b)
	if err != nil || ent != nil && ent.Bucket.BucketID == b.ID {
		return false, err
	}
	others, err := s.otherNames(ctx, b)
	if err != nil || len(others) > 0 {
		names := make([]string, len(others))
		for i := range others {
			names[i] = others[i].Key()
		}
		logChange(ctx, slog.LevelWarn, "the owner's list lacks a bucket another name has or may have, so it is not put back",
			slog.String("bucket", b.Key()), slog.String("owner", owner.String()), slog.Any("others", names), slog.Any("error", err))
		return false, nil
	}
	return true, s.linkWithin(ctx, owner, b, created, limit)
}

// keepEntry is restoreEntry that writes an entry the list has as it is, which moves
// the list's version: an unlink of a bucket that is gone, which read the list
// before b had its name again, then does not take it (UnlinkGoneBucket).
func (s *Store) keepEntry(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time) error {
	ent, _, err := s.ownerEntry(ctx, owner, b)
	if err != nil {
		return err
	}
	if ent != nil && ent.Bucket.BucketID == b.ID {
		return s.linkBucket(ctx, owner, b, ent.CreationTime)
	}
	_, err = s.restoreEntry(ctx, owner, b, created, nil)
	return err
}

// listedUnderACL reports whether the bucket list of cur's owner names it by
// its id and its ACL names the same owner. radosgw's rename first removes the
// bucket from the list of its ACL's owner. A list that cannot be read and an
// ACL that does not decode vouch for nothing.
func (s *Store) listedUnderACL(ctx context.Context, cur *op.BucketRecord) bool {
	d := denc.NewDecoder(cur.Attrs[meta.AttrACL])
	pol := acl.DecodePolicy(d)
	if o, ok := ownerOf(pol.Owner.ID); d.Err() != nil || !ok || o.String() != cur.Info.Owner.String() {
		return false
	}
	b := cur.Info.Bucket
	ent, _, err := s.ownerEntry(ctx, cur.Info.Owner, b)
	if err != nil {
		logChange(ctx, slog.LevelWarn, "could not read the owner's list entry of a bucket about to be removed", slog.String("bucket", b.Key()), slog.Any("error", err))
		return false
	}
	return ent != nil && ent.Bucket.BucketID == b.ID
}

// otherNames is every name but b's own that an instance carries b's id under,
// from one pass over the names of the zone's bucket metadata objects, which
// hold the id: the entry point a rename writes names such an instance. One that
// names b's own instance from another key, which only a metadata put of
// radosgw's writes (putEntryPoint refuses it), is not found. A name that does
// not parse is no instance of b's and is passed over. A listing without b's own
// instance, which the caller has just read, is an error, as it cannot be
// trusted for the others.
func (s *Store) otherNames(ctx context.Context, b meta.BucketID) (others []meta.BucketID, err error) {
	sec := instanceSection{}
	pool, err := s.pools.get(ctx, sec.pool(s))
	if err != nil {
		return nil, err
	}
	own := false
	err = pool.ListObjects(ctx, func(oid, _ string) error {
		key, ok := sec.oidKey(oid)
		if !ok {
			return nil
		}
		if o, perr := parseInstanceKey(key); perr == nil && o.ID == b.ID {
			if o.Tenant == b.Tenant && o.Name == b.Name {
				own = true
			} else {
				others = append(others, o)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if !own {
		return nil, fmt.Errorf("%w: the bucket instance listing lacks %s", op.ErrInternalError, b.InstanceOID())
	}
	return others, nil
}
