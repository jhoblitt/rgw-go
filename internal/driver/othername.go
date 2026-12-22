package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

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
// which costs one read. The list can vouch for a bucket with two names: the
// rename goes on when its removal of the entry fails, and the old owner's
// CreateBucket of the name writes the entry again, in radosgw
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L173-L190 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L183-L207 at v20.2.4)
// and here (existingBucket).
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
			e, err := s.readEntryPointFrom(ctx, o.Tenant, o.Name, true)
			if errors.Is(err, op.ErrNoSuchBucket) || err == nil && e.ep.Bucket.ID != b.ID {
				continue
			}
		}
		slog.WarnContext(ctx, "a bucket rename that did not finish left the bucket's index and objects to two names, so it is not removed; "+
			"retry the rename with radosgw-admin first: see docs/differences.md",
			slog.String("bucket", b.Key()), slog.String("other", o.Key()))
		return fmt.Errorf("bucket %s has an instance under another name, %s: %w", b.Key(), o.Key(), op.ErrNamedElsewhere)
	}
	return nil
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
		slog.WarnContext(ctx, "could not read the owner's list entry of a bucket about to be removed", slog.String("bucket", b.Key()), slog.Any("error", err))
		return false
	}
	return ent != nil && ent.Bucket.BucketID == b.ID
}

// otherNames is every name but b's own that an instance carries b's id under,
// from one pass over the names of the zone's bucket metadata objects, which
// hold the id: the entry point a rename writes names such an instance. One that
// names b's own instance from another key, which only a metadata put of
// radosgw's writes (putEntryPoint refuses it), is not found. A listing without b's own instance, which the caller has just read, is an
// error, as it cannot be trusted for the others.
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
