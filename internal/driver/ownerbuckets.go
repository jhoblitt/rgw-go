package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// An owner's bucket list is the cls_user omap of its buckets object, which
// rgwrados::buckets (driver/rados/buckets.cc) reads and writes straight
// through RADOS, past the metadata cache. The buckets.cc lines the v19.2.6
// links below cite are the same lines at v20.2.4. An op that carries a time
// carries the gateway's clock, as cls_user_set_buckets and
// cls_user_complete_stats_sync stamp radosgw's
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/user/cls_user_client.cc#L25
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/user/cls_user_client.cc#L34 at both tags).

// clsBucket is rgw_bucket::convert
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_basic_types.cc#L52-L60 at both tags):
// the name, marker and id, and the explicit placement's pools in their
// string form.
func clsBucket(b meta.BucketID) user.Bucket {
	p := b.ExplicitPlacement
	return user.Bucket{
		Name: b.Name, Marker: b.Marker, BucketID: b.ID,
		DataPool: p.DataPool.String(), DataExtraPool: p.DataExtraPool.String(), IndexPool: p.IndexPool.String(),
	}
}

// ownerBucketsPool opens the pool of owner's buckets object and names it.
func (s *Store) ownerBucketsPool(ctx context.Context, owner meta.Owner) (radosclient.Pool, string, error) {
	o := s.ownerBucketsObj(owner)
	p, err := s.pools.get(ctx, o.pool)
	return p, o.oid, err
}

// ownerEntry is owner's list entry for b's name and its stored bytes, nil when
// the list has none.
func (s *Store) ownerEntry(ctx context.Context, owner meta.Owner, b meta.BucketID) (ent *user.BucketEntry, val []byte, err error) {
	l, err := s.readList(ctx, owner, b.Name)
	return l.ent, l.val, err
}

// listRead is an owner's list as one op read it: whether it is there, the
// version RADOS keeps for it, and the entry under the name asked for, nil for
// none, with its stored bytes.
type listRead struct {
	there bool
	at    uint64
	ent   *user.BucketEntry
	val   []byte
}

// readList reads owner's list and the entry under name.
func (s *Store) readList(ctx context.Context, owner meta.Owner, name string) (listRead, error) {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return listRead{}, err
	}
	rop := radosclient.NewReadOp()
	res := rop.OmapGetValsByKeys([]string{name})
	at, err := pool.Read(ctx, oid, rop, radosclient.OpFlagNone)
	if errors.Is(err, radosclient.ErrNotFound) {
		return listRead{}, nil
	}
	if err != nil {
		return listRead{}, err
	}
	l := listRead{there: true, at: at}
	if l.val = res.Values[name]; l.val == nil {
		return l, nil
	}
	d := denc.NewDecoder(l.val)
	e := user.DecodeBucketEntry(d)
	if err := d.Err(); err != nil {
		return listRead{}, fmt.Errorf("%w: the entry of bucket %s in %s: %w", op.ErrUnknown, name, oid, err)
	}
	l.ent = &e
	return l, nil
}

// setOwnerBucket is buckets.cc's set
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L27-L43):
// cls_user_set_buckets of the one entry.
func (s *Store) setOwnerBucket(ctx context.Context, owner meta.Owner, entry user.BucketEntry, add bool) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	wop := radosclient.NewWriteOp()
	user.SetBucketsInfo(wop, []user.BucketEntry{entry}, add, s.sysobj.now(), s.release)
	_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	return err
}

// linkBucket is buckets::add
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L45-L60):
// the class creates the owner's entry for b, or gives an existing one b's
// bucket id and created, keeping its stats. A zero created is the clock's
// time.
func (s *Store) linkBucket(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time) error {
	if created.IsZero() {
		created = s.sysobj.now()
	}
	return s.setOwnerBucket(ctx, owner, user.BucketEntry{Bucket: clsBucket(b), CreationTime: created}, true)
}

// linkWithin is linkBucket for an owner who may have limit.Max buckets, nil for
// any number (enter).
func (s *Store) linkWithin(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time, limit *op.BucketLimit) error {
	if limit == nil {
		return s.linkBucket(ctx, owner, b, created)
	}
	return s.enter(ctx, owner, b, created, limit, false)
}

// maxListTries bounds the times enter starts over on a list that others write,
// with another creation of the owner's or a sync of a bucket's stats.
const maxListTries = 200

// listNew is linkWithin for a new bucket whose entry point is not written yet.
// It leaves an entry under b's name that is there already, in the op that would
// write over it: that of a bucket the name loads is ErrBucketAlreadyExists, and
// one that names nothing, which a creation or a delete that stopped left, is
// written over as it was read.
func (s *Store) listNew(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time, limit *op.BucketLimit) error {
	return s.enter(ctx, owner, b, created, limit, true)
}

// enter writes b's entry into the list of an owner who may have limit.Max
// buckets, nil for any number. With a limit it does so only over the list whose
// buckets were counted, so of two that count at the same moment the second
// counts again: whichever gateways they run on, the list never takes a bucket
// past the limit, and one of two that want its last place has it. One that finds
// no place left is ErrTooManyBuckets. The count leaves out an entry under b's
// name, which b's takes the place of. With fresh it is listNew.
//
// The first try rests on what the caller counted, so a creation nothing
// interferes with sends no more than one without a limit.
func (s *Store) enter(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time, limit *op.BucketLimit, fresh bool) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	entries := []user.BucketEntry{{Bucket: clsBucket(b), CreationTime: created}}
	create, over, at := false, false, uint64(0)
	if limit != nil {
		at = limit.Counted.At
		create = at == 0
	}
	for range maxListTries {
		wop := radosclient.NewWriteOp()
		if create {
			wop.Create(true)
		} else {
			if at != 0 {
				wop.AssertVersion(at)
			}
			if fresh && !over {
				wop.OmapCmp(b.Name, radosclient.CmpEQ, nil)
			}
		}
		user.SetBucketsInfo(wop, entries, true, s.sysobj.now(), s.release)
		_, err := pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
		if err == nil || !radosclient.ReplyVersion(err) {
			return err
		}
		l, err := s.readList(ctx, owner, b.Name)
		if err != nil {
			return err
		}
		if l.ent != nil && l.ent.Bucket.BucketID == b.ID {
			return nil
		}
		create, over, at = !l.there, false, 0
		if fresh && l.ent != nil {
			switch _, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true); {
			case err == nil:
				return op.ErrBucketAlreadyExists
			case !errors.Is(err, op.ErrNoSuchBucket):
				return err
			}
			over, at = true, l.at
		}
		if limit != nil {
			c, err := s.countPlaces(ctx, owner, limit.Max, b.Name)
			if err != nil {
				return err
			}
			if c.N >= limit.Max {
				return fmt.Errorf("%s has %d buckets and may have %d: %w", owner, c.N, limit.Max, op.ErrTooManyBuckets)
			}
			if at != 0 && c.At != at {
				over = false // the entry judged above may be another now
			}
			at, create = c.At, c.At == 0
		}
	}
	return fmt.Errorf("the bucket list of %s keeps changing: %w", owner, op.ErrConcurrentModification)
}

// CountUserBuckets implements op.UserStore. A list that is not there is at
// version 0, and holds none.
func (s *Store) CountUserBuckets(ctx context.Context, owner meta.Owner, atMost int) (op.BucketCount, error) {
	return s.countPlaces(ctx, owner, atMost, "")
}

// countPlaces counts the entries of owner's list, atMost of them at the most, and
// leaves out one under name. Before it answers atMost it takes off the list what
// a creation that stopped left there (freePlaces).
func (s *Store) countPlaces(ctx context.Context, owner meta.Owner, atMost int, name string) (op.BucketCount, error) {
	c, err := s.countEntries(ctx, owner, atMost, name)
	if err != nil || c.N < atMost || atMost <= 0 {
		return c, err
	}
	freed, err := s.freePlaces(ctx, owner, atMost, name)
	if err != nil || !freed {
		return c, err
	}
	return s.countEntries(ctx, owner, atMost, name)
}

// countEntries is countPlaces without freePlaces. At is the version RADOS keeps
// for the list as its first page was read, 0 when it is not there.
func (s *Store) countEntries(ctx context.Context, owner meta.Owner, atMost int, name string) (op.BucketCount, error) {
	var c op.BucketCount
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return c, err
	}
	marker := ""
	for more := true; more && c.N < atMost; {
		rop := radosclient.NewReadOp()
		res := user.ListBuckets(rop, marker, "", int32(min(atMost-c.N+1, math.MaxInt32)), s.release) //nolint:gosec // within [0, MaxInt32]
		at, err := pool.Read(ctx, oid, rop, radosclient.OpFlagNone)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return c, nil
		case err != nil:
			return op.BucketCount{}, err
		case c.At == 0:
			c.At = at
		}
		entries, next, truncated, err := res.Entries()
		if err != nil {
			return op.BucketCount{}, fmt.Errorf("%w: listing %s: %w", op.ErrUnknown, oid, err)
		}
		for i := range entries {
			if name == "" || entries[i].Bucket.Name != name {
				c.N++
			}
		}
		marker, more = next, truncated && next != ""
	}
	c.N = min(c.N, atMost)
	return c, nil
}

// freeLook is how many entries of a full list one creation looks at.
const freeLook = 1000

// freePlaces takes off the full list of an owner the buckets that are not there:
// those of a creation that stopped before the entry point, and those of a delete
// that stopped after the instance. Each would keep the owner from a bucket for
// good. It reports whether it took any.
//
// Only an entry whose bucket was created op.RemovalClaimLife ago or before is
// one: the creation of a younger one may be about to write its entry point,
// which would then be of a bucket no list holds. Only one whose name loads
// nothing is, and whose instance is gone, or has not been written since the
// creation and counts no object: a rename lists its new name before that loads,
// too, and a bucket whose entry point an operator removed holds its objects.
// Only the entry goes: a rename that stopped can leave such an instance under
// its old name, whose index is that of the bucket under the new one. A creation
// that takes half as long lists its bucket again (CreateBucket). A list longer
// than freeLook is looked at from a place taken at random, so that creations sent
// again get to all of it. The names' entry points come from the metadata cache,
// and one it lacks is read again past it.
func (s *Store) freePlaces(ctx context.Context, owner meta.Owner, length int, name string) (freed bool, err error) {
	marker := ""
	if length > freeLook {
		marker = strings.ToLower(randAlnum(2))
	}
	ents, _, _, err := s.ListUserBuckets(ctx, owner, marker, freeLook)
	if err != nil {
		return false, err
	}
	for i := range ents {
		b := ents[i].Bucket
		if b.Name == name || b.ID == "" || s.sysobj.now().Sub(ents[i].CreationTime.Time) < op.RemovalClaimLife {
			continue
		}
		if e, err := s.readEntryPoint(ctx, b.Tenant, b.Name); err == nil && e.ep.Bucket.ID == b.ID {
			continue
		}
		gone, err := s.neverMade(ctx, owner, b)
		if err != nil {
			slog.WarnContext(ctx, "could not tell whether a bucket in its owner's full list is there", slog.String("bucket", b.Name), slog.Any("error", err))
			continue
		}
		if !gone {
			continue
		}
		slog.WarnContext(ctx, "taking a bucket that was never made, or is gone, off its owner's full list", slog.String("bucket", b.Name), slog.String("id", b.ID))
		if err := s.unlinkInstance(ctx, owner, b); err != nil {
			return freed, err
		}
		freed = true
	}
	return freed, nil
}

// neverMade is freePlaces's judgement of one entry, on what RADOS holds.
func (s *Store) neverMade(ctx context.Context, owner meta.Owner, b meta.BucketID) (bool, error) {
	e, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	switch {
	case err == nil:
		// The owner's own bucket of the name needs the entry, whichever id it has.
		return e.ep.Bucket.ID != b.ID && e.ep.Owner.String() != owner.String(), nil
	case !errors.Is(err, op.ErrNoSuchBucket):
		return false, err
	}
	in, err := s.readInstanceFrom(ctx, b, true)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		return true, nil
	case err != nil:
		return false, err
	}
	if in.v.read.Ver != 1 || !in.mtime.Equal(in.info.CreationTime.Time) || in.info.Owner.String() != owner.String() {
		return false, nil
	}
	n, err := s.indexEntries(ctx, &in.info)
	return err == nil && n == 0, err
}

// unlinkBucket is buckets::remove
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L62-L78):
// the class removes the owner's entry for b, a missing one being no
// failure.
func (s *Store) unlinkBucket(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	wop := radosclient.NewWriteOp()
	user.RemoveBucket(wop, clsBucket(b), s.release)
	_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	return err
}

// writeOwnerBucketStats is buckets::write_stats
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L142-L151):
// ent's stats replace those of the owner's entry for its bucket, which the
// class skips when the list no longer holds it.
func (s *Store) writeOwnerBucketStats(ctx context.Context, owner meta.Owner, ent meta.BucketEnt) error {
	return s.setOwnerBucket(ctx, owner, user.BucketEntry{
		Bucket: clsBucket(ent.Bucket), Size: ent.Size, SizeRounded: ent.SizeRounded,
		Count: ent.Count, CreationTime: ent.CreationTime.Time,
	}, false)
}

// readOwnerStats is buckets::read_stats
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L153-L184):
// the owner's summed stats and the header's last sync and last update,
// all zero when the owner has no buckets object.
func (s *Store) readOwnerStats(ctx context.Context, owner meta.Owner) (stats op.Stats, lastSync, lastUpdate time.Time, err error) {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return op.Stats{}, time.Time{}, time.Time{}, err
	}
	rop := radosclient.NewReadOp()
	res := user.GetHeader(rop, s.release)
	_, err = pool.Read(ctx, oid, rop, radosclient.OpFlagNone)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return op.Stats{}, time.Time{}, time.Time{}, nil
	case err != nil:
		return op.Stats{}, time.Time{}, time.Time{}, err
	}
	h, err := res.Header()
	if err != nil {
		return op.Stats{}, time.Time{}, time.Time{}, fmt.Errorf("%w: the header of %s: %w", op.ErrUnknown, oid, err)
	}
	st := h.Stats
	return op.Stats{Size: st.TotalBytes, SizeRounded: st.TotalBytesRounded, NumObjects: st.TotalEntries}, h.LastStatsSync, h.LastStatsUpdate, nil
}

// completeOwnerStatsSync is buckets::complete_flush_stats
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L261-L273):
// the header's last sync becomes the clock's time when that is later.
func (s *Store) completeOwnerStatsSync(ctx context.Context, owner meta.Owner) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	wop := radosclient.NewWriteOp()
	user.CompleteStatsSync(wop, s.sysobj.now(), s.release)
	_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	return err
}

// syncOwnerStats is RGWBucketCtl::sync_owner_stats
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L3474-L3501 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L3556-L3583 at v20.2.4):
// the bucket's Main-category index stats, written into its owner's entry.
// It returns the stats it read.
func (s *Store) syncOwnerStats(ctx context.Context, owner meta.Owner, info *meta.BucketInfo) (meta.BucketEnt, error) {
	ent, err := s.readIndexStats(ctx, info)
	if err != nil {
		return meta.BucketEnt{}, err
	}
	return ent, s.writeOwnerBucketStats(ctx, owner, ent)
}

// ownerTenant is the tenant an owner's listed buckets belong to: the
// user's, or the account's. radosgw takes the requester's tenant
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2567-L2568 at v19.2.6),
// which for an account's user is its account's.
func (s *Store) ownerTenant(ctx context.Context, owner meta.Owner) (string, error) {
	if owner.User != nil {
		return owner.User.Tenant, nil
	}
	acct, err := s.readAccount(ctx, owner.Account)
	if err != nil {
		return "", err
	}
	return acct.Tenant, nil
}

// ListUserBuckets implements op.UserStore as rgwrados::buckets::list
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L80-L140):
// cls_user_bucket_list from marker for what maxEntries leaves, again
// while the class's page is truncated and fewer than maxEntries are
// listed. Each entry is a bucket of the owner's tenant with the stats it
// last synced. A missing buckets object ends the listing without error.
//
// next is the class's marker when the class truncated its page, and more
// is that truncation. radosgw's listing carries the marker alone, and an
// empty one ends it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_sal.h#L244-L249
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2604 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_sal.h#L229-L234
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2836 at v20.2.4),
// so a truncation without a marker is not more. A maxEntries of 0, which
// radosgw is asked for when rgw_list_buckets_max_chunk is 0, is one class
// call of 0 entries, which the OSD truncates before the first key
// (https://github.com/ceph/ceph/blob/v19.2.6/src/osd/PrimaryLogPG.cc#L7744 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/osd/PrimaryLogPG.cc#L7821 at v20.2.4)
// and the class answers with no marker. radosgw's maximum is unsigned
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L83),
// so a negative maxEntries is a caller's bug and an InternalError.
func (s *Store) ListUserBuckets(ctx context.Context, owner meta.Owner, marker string, maxEntries int) (ents []meta.BucketEnt, next string, more bool, err error) {
	if maxEntries < 0 {
		return nil, "", false, fmt.Errorf("%w: listing the buckets of %s with a negative maximum %d", op.ErrInternalError, owner, maxEntries)
	}
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return nil, "", false, readErr(err)
	}
	var tenant string
	resolved := false
	for {
		// The class takes the count as an int and caps it at 1000.
		count := min(maxEntries-len(ents), math.MaxInt32)
		rop := radosclient.NewReadOp()
		res := user.ListBuckets(rop, marker, "", int32(count), s.release) //nolint:gosec // within [0, MaxInt32]: maxEntries is not negative and the loop stops at it
		if _, err := pool.Read(ctx, oid, rop, radosclient.OpFlagNone); err != nil {
			if errors.Is(err, radosclient.ErrNotFound) {
				return ents, "", false, nil
			}
			return nil, "", false, readErr(err)
		}
		entries, page, truncated, err := res.Entries()
		if err != nil {
			return nil, "", false, fmt.Errorf("%w: listing %s: %w", op.ErrUnknown, oid, err)
		}
		if len(entries) > 0 && !resolved {
			if tenant, err = s.ownerTenant(ctx, owner); err != nil {
				return nil, "", false, err
			}
			resolved = true
		}
		for i := range entries {
			e := &entries[i]
			ents = append(ents, meta.BucketEnt{
				Bucket:       meta.BucketID{Tenant: tenant, Name: e.Bucket.Name, Marker: e.Bucket.Marker, ID: e.Bucket.BucketID},
				Size:         e.Size,
				SizeRounded:  e.SizeRounded,
				CreationTime: meta.Time{Time: e.CreationTime},
				Count:        e.Count,
			})
		}
		marker, more = page, truncated
		if !more || len(ents) >= maxEntries {
			break
		}
	}
	if !more || marker == "" {
		return ents, "", false, nil
	}
	return ents, marker, true, nil
}
