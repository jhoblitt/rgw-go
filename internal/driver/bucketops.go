package driver

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"golang.org/x/sync/errgroup"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Bucket creation and removal are RGWRados::create_bucket and
// RGWRados::delete_bucket (driver/rados/rgw_rados.cc) under
// RadosBucket::create and RadosBucket::remove (driver/rados/rgw_sal_rados.cc).

// maxCreateRetries is MAX_CREATE_RETRIES
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2371;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2476).
const maxCreateRetries = 20

// bucketID is create_bucket_id
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2344-L2352;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2447-L2455):
// "<zone id>.<instance id>.<n>", n counting from 1 per process as
// next_bucket_id does.
func (s *Store) bucketID() string {
	return fmt.Sprintf("%s.%d.%d", s.zone.Params.ID, s.cluster.InstanceID(), s.nextBucketID.Add(1))
}

// defaultLayout is init_default_bucket_layout
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L2781-L2801;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L2895-L2919)
// on a fresh layout: generation 0 of indexType, hashed by Mod, with
// rgw_override_bucket_index_max_shards shards when it is set and the
// zone's bucket_index_max_shards otherwise, neither bounded
// (docs/ceph-upstream-bugs.md, "radosgw clamps a copy of
// rgw_override_bucket_index_max_shards that bucket creation never reads"),
// and the in-index log of a Normal index.
func (s *Store) defaultLayout(indexType meta.IndexType) meta.BucketLayout {
	l := meta.NewBucketLayout()
	l.Current.Gen = 0
	l.Current.Layout.Normal.HashType = meta.HashMod
	l.Current.Layout.Type = indexType
	l.Current.Layout.Normal.NumShards = s.zone.Zone.BucketIndexMaxShards
	if s.opts.overrideIndexMaxShards > 0 {
		l.Current.Layout.Normal.NumShards = s.opts.overrideIndexMaxShards
	}
	if indexType == meta.IndexNormal {
		l.Logs = []meta.LogLayoutGen{meta.LogLayoutFromIndex(0, l.Current)}
	}
	return l
}

// hasIndexObjects reports whether init_index and clean_index act on info's
// current index: Squid's create and remove its shard objects whatever the
// index type, and Tentacle's only for a Normal index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_bi_rados.cc#L354-L393 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L456-L458
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L521-L523 at v20.2.4).
func (s *Store) hasIndexObjects(info *meta.BucketInfo) bool {
	return s.release < denc.Tentacle || info.Layout.Current.Layout.Type == meta.IndexNormal
}

// initIndex is init_index for the current index: an exclusive create and
// bucket_init_index on every shard, at most rgw_bucket_index_max_aio in
// flight, a shard already there counting as initialized
// (CLSRGWIssueBucketIndexInit,
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_client.cc#L196-L242
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_client.h#L305-L314 at v19.2.6;
// IndexInitWriter,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L411-L492 at v20.2.4).
// The first failure, or the caller's end, stops further shards. The answer of
// each one already sent is waited for, since the OSD carries out what it was
// sent whoever still waits, and then every shard this call made is removed
// before the first error is returned; neither ends with ctx, and each ends
// after settleBound. A shard that was there before stays, whatever the others
// answered, and so does one written since this call made it.
//
// fresh says that no other bucket has had info's id. A shard whose write may
// have landed is then this call's and removed with the rest; else it may have
// been there with its entries, and is left and logged.
func (s *Store) initIndex(ctx context.Context, info *meta.BucketInfo, fresh bool) error {
	if !s.hasIndexObjects(info) {
		return nil
	}
	pool, err := s.indexPool(ctx, info)
	if err != nil {
		return err
	}
	var (
		mu      sync.Mutex
		first   error
		made    = map[string]uint64{}
		unknown []string
	)
	launch, stop := context.WithCancel(ctx)
	defer stop()
	wctx, release := outlast(launch, s.settleFor())
	defer release()
	var g errgroup.Group
	g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
	for _, oid := range shardOIDs(info, info.Layout.Current) {
		g.Go(func() error {
			if launch.Err() != nil {
				return nil
			}
			wop := radosclient.NewWriteOp()
			wop.Create(true)
			rgwcls.BucketInitIndex(wop)
			ver, werr := pool.Write(wctx, oid, wop, radosclient.OpFlagNone)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case werr == nil:
				made[oid] = ver
				return nil
			case errors.Is(werr, radosclient.ErrExists):
				return nil
			case mayHaveLanded(werr):
				unknown = append(unknown, oid)
			}
			if first == nil {
				first = fmt.Errorf("initializing index shard %s: %w", oid, op.FromRADOS(werr, op.ScopeBucket))
			}
			stop()
			return nil
		})
	}
	_ = g.Wait() //nolint:errcheck // no goroutine of it returns an error
	if first == nil {
		first = ctx.Err()
	}
	if first == nil {
		return nil
	}
	if fresh {
		for _, oid := range unknown {
			made[oid] = 0
		}
	} else if len(unknown) > 0 {
		slog.WarnContext(ctx, "leaving index shards whose initialization did not answer, as they may have been there before",
			slog.String("bucket", info.Bucket.Key()), slog.Any("oids", unknown))
	}
	s.removeShards(ctx, pool, made)
	return first
}

// removeShards removes the index shards a failed initialization made, each at
// the version it was made at, or whatever its version is for one whose version
// is 0. It does not end with ctx, and logs what it cannot remove.
func (s *Store) removeShards(ctx context.Context, pool radosclient.Pool, made map[string]uint64) {
	sctx, cancel := s.settling(ctx)
	defer cancel()
	var g errgroup.Group
	g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
	for oid, ver := range made {
		g.Go(func() error {
			wop := radosclient.NewWriteOp()
			if ver != 0 {
				wop.AssertVersion(ver)
			}
			wop.Remove()
			if _, err := pool.Write(sctx, oid, wop, radosclient.OpFlagNone); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
				slog.WarnContext(ctx, "could not remove an index shard after a failed initialization", slog.String("oid", oid), slog.Any("error", err))
			}
			return nil
		})
	}
	_ = g.Wait() //nolint:errcheck // no goroutine of it returns an error
}

// cleanIndex is clean_index for the current index: every shard removed, at
// most rgw_bucket_index_max_aio in flight, a missing one being no failure
// (CLSRGWIssueBucketIndexClean at v19.2.6; IndexCleanWriter,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L494-L558 at v20.2.4).
// It returns the first failure.
func (s *Store) cleanIndex(ctx context.Context, info *meta.BucketInfo) error {
	if !s.hasIndexObjects(info) {
		return nil
	}
	pool, err := s.indexPool(ctx, info)
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
	for _, oid := range shardOIDs(info, info.Layout.Current) {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			wop := radosclient.NewWriteOp()
			wop.Remove()
			if _, err := pool.Write(gctx, oid, wop, radosclient.OpFlagNone); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
				return fmt.Errorf("removing index shard %s: %w", oid, err)
			}
			return nil
		})
	}
	return g.Wait()
}

// newBucketInfo is the bucket info one try of create_bucket writes
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2372-L2408;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2477-L2516):
// a new bucket id as marker and id, the owner, zonegroup and placement
// asked for, requester-pays off, created now, and the default layout. A
// zero p.Quota is S3's quota that is not given, which keeps RGWBucketInfo's
// unlimited default. A bucket with object lock gets BUCKET_VERSIONED and
// BUCKET_OBJ_LOCK_ENABLED, its obj_lock left RGWObjectLock()
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L2404-L2406 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2496-L2498 at v20.2.4).
func (s *Store) newBucketInfo(p op.CreateBucketParams, indexType meta.IndexType) meta.BucketInfo {
	id := s.bucketID()
	info := meta.NewBucketInfo()
	info.Bucket = meta.BucketID{Tenant: p.Tenant, Name: p.Name, Marker: id, ID: id}
	info.Owner, info.Zonegroup, info.PlacementRule = p.Owner, p.Zonegroup, p.Placement
	if p.ObjectLock {
		info.Flags |= meta.BucketVersioned | meta.BucketObjLockEnabled
	}
	info.CreationTime = meta.Time{Time: s.sysobj.now()}
	if p.Quota != (meta.Quota{}) {
		info.Quota = p.Quota
	}
	info.Layout = s.defaultLayout(indexType)
	return info
}

// discardInstance removes the instance and index of a try that lost, logging
// what it cannot remove
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2434-L2447;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2542-L2555).
// It does not end with ctx (settling). The instance goes first, as v says the try
// wrote it: one that another has written since, as an operator's link by the
// bucket's id does, is a bucket of theirs, and stays with its index and
// its owner's entry. It reports whether it left it so.
func (s *Store) discardInstance(ctx context.Context, info *meta.BucketInfo, v *objv) (taken bool) {
	ctx, cancel := s.settling(ctx)
	defer cancel()
	if err := s.removeInstance(ctx, info.Bucket, &objv{read: v.read}); err != nil && !errors.Is(err, op.ErrNoSuchBucket) {
		slog.WarnContext(ctx, "failed to remove bucket instance info", slog.String("instance", info.Bucket.InstanceOID()), slog.Any("error", err))
		return errors.Is(err, op.ErrConcurrentModification)
	}
	s.discardIndex(ctx, info)
	return false
}

// discardListed is discardInstance for a try listNew may have listed for owner,
// whose creation ends at err before its entry point is there: its entry goes
// last, and the one it wrote over, over, comes back in its place. Then its note,
// note, goes, unless anything of it is left, which the note's settling takes.
func (s *Store) discardListed(ctx context.Context, owner meta.Owner, info *meta.BucketInfo, v *objv, over *user.BucketEntry, note *changeNote, err error) {
	if s.discardInstance(ctx, info, v) {
		return
	}
	b := info.Bucket
	if uerr := s.takeBack(ctx, owner, b, over); uerr != nil {
		slog.WarnContext(ctx, "failed to unlink a bucket that was not created", slog.String("bucket", b.Name), slog.String("id", b.ID),
			slog.Any("creation", err), slog.Any("error", uerr))
		return
	}
	note.done(ctx)
}

// discardIndex removes the index of a try without an instance, logging what it
// cannot remove. It does not end with ctx (settling).
func (s *Store) discardIndex(ctx context.Context, info *meta.BucketInfo) {
	ctx, cancel := s.settling(ctx)
	defer cancel()
	if err := s.cleanIndex(ctx, info); err != nil {
		slog.WarnContext(ctx, "could not remove bucket index", slog.String("bucket", info.Bucket.Name), slog.String("id", info.Bucket.ID), slog.Any("error", err))
	}
}

// createInstance writes the instance of a new bucket whose index is there, and
// answers with ctx's error once ctx has ended. A failure removes the index when
// the instance was not stored, and the instance too when ctx ended after it was.
// One that does not say whether the instance was stored leaves both, as radosgw
// leaves the index on every failure, and logs the bucket's id.
func (s *Store) createInstance(ctx context.Context, info *meta.BucketInfo, attrs map[string][]byte, v *objv) error {
	if err := ctx.Err(); err != nil {
		s.discardIndex(ctx, info)
		return err
	}
	wctx, release := outlast(ctx, s.settleFor())
	defer release()
	err := s.writeInstance(wctx, info, attrs, true, info.CreationTime.Time, v)
	switch {
	case err == nil && ctx.Err() == nil:
		return nil
	case err == nil:
		s.discardInstance(ctx, info, v)
		return ctx.Err()
	case mayHaveLanded(err):
		slog.WarnContext(ctx, "leaving the index of a new bucket whose instance may have been stored",
			slog.String("bucket", info.Bucket.Name), slog.String("id", info.Bucket.ID), slog.Any("error", err))
	default:
		s.discardIndex(ctx, info)
	}
	return err
}

// CreateBucket implements op.BucketStore as RGWRados::create_bucket
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2354-L2458;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2457-L2566)
// with put_linked_bucket_info
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L9039-L9075)
// under RadosBucket::create
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L159-L231;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L168-L248).
// Each try initializes the index, writes the instance exclusively, adds the
// bucket to its owner's list (listNew) and then writes the entry point
// exclusively, the two records each under a fresh version. radosgw lists the
// bucket after its entry point
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L190 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L207 at v20.2.4).
// The entry point makes the bucket: nobody reaches it before. A creation that is
// slow may be taken for one that stopped, so it reads its instance once the entry
// point is there, and starts again without it (keepNew, EndCreation). What one
// that stopped left is found by the note it made first (listchange.go). So a bucket that
// can be used is in its owner's list, where a suspension of the owner finds it,
// wherever a create stops, and one that is refused holds nothing of anybody's.
// From the list's write on a create runs past the end of ctx; before it, a try
// whose caller left is removed (initIndex, createInstance). When the entry
// point exists, the bucket is read by name: when that finds none, the try is
// abandoned and another made with a new id, and after twenty tries the create
// fails with radosgw's -ENOENT, NoSuchKey with no message
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2455-L2457 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2563-L2565 at v20.2.4);
// otherwise this try's instance and index are removed and the existing record
// is returned with ErrBucketAlreadyExists. That existing bucket is linked to
// p.Owner when it is p.Owner's and its list lacks it, repairing a creation that
// died before its link, but not while another name has the bucket
// (restoreEntry), and never when it is another owner's; when a concurrent delete
// has removed its entry point by then, it is unlinked again (unlinkIfRemoved).
// A new bucket whose link or whose entry point is refused is unlinked and
// removed. Every unlink removes only an owner's entry naming the bucket's own
// instance.
//
// With p.Exists none of that is tried: the bucket is read past the metadata
// cache and answered as one that refused the entry point, its owner's link
// restored too, and a bucket that has gone is ErrNoSuchBucket. radosgw's floors
// initialize an index and an instance first, and v21 answers from its cache
// and links nothing (docs/differences.md, "CreateBucket of a bucket that exists
// creates nothing").
//
// An entry point whose write did not answer leaves the bucket as it is, listed
// and logged: it may be there.
//
// radosgw leaves an abandoned try's instance and index behind and carries
// its layout's log into the next try, and it reports a new bucket whose link
// failed as created; rgw-go removes the abandoned try's objects and returns
// the link's failure (docs/ceph-upstream-bugs.md, "radosgw's bucket creation
// retry leaks the abandoned instance and repeats its log layout" and
// "radosgw reports a bucket whose owner link failed as created").
func (s *Store) CreateBucket(ctx context.Context, p op.CreateBucketParams) (*op.BucketRecord, error) {
	if p.Exists {
		existing, err := s.GetBucketUncached(ctx, p.Tenant, p.Name)
		if err != nil {
			return nil, err
		}
		return s.existingBucket(ctx, p, existing)
	}
	pl, err := s.Placement(p.Placement)
	if err != nil {
		return nil, err
	}
	indexType := meta.IndexType(s.zone.Params.PlacementPools[pl.Rule.Name].IndexType)
	var notes []*changeNote // one a try
	defer func() {
		for _, note := range notes {
			note.left(ctx)
		}
	}()
	for range maxCreateRetries {
		info := s.newBucketInfo(p, indexType)
		if err := s.initIndex(ctx, &info, true); err != nil {
			return nil, err
		}
		mtime := info.CreationTime.Time
		v := &objv{write: newWriteVersion()}
		note, err := s.noteChange(ctx, listChange{Owner: p.Owner.String(), Name: info.Bucket.EntryPointOID(), ID: info.Bucket.ID}, nil)
		if err != nil {
			s.discardIndex(ctx, &info)
			return nil, err
		}
		notes = append(notes, note)
		err = s.createInstance(ctx, &info, p.Attrs, v)
		if err != nil {
			return nil, err
		}
		kept := context.WithoutCancel(ctx)
		over, err := s.listNew(kept, p.Owner, info.Bucket, mtime, p.Limit)
		if err != nil && !errors.Is(err, op.ErrBucketAlreadyExists) {
			s.discardListed(kept, p.Owner, &info, v, over, note, err)
			return nil, fmt.Errorf("linking bucket %s to %s: %w", p.Name, p.Owner, op.FromRADOS(err, op.ScopeBucket))
		}
		ep := meta.NewBucketEntryPoint()
		ep.Bucket, ep.Owner, ep.CreationTime, ep.Linked = info.Bucket, p.Owner, info.CreationTime, true
		epv := &objv{write: newWriteVersion()}
		if err == nil {
			err = s.writeEntryPoint(kept, ep, nil, true, mtime, epv)
			if err == nil {
				rec := &op.BucketRecord{EntryPoint: ep, Info: info, Attrs: p.Attrs, Version: v.read, EPVersion: epv.read, Mtime: mtime}
				there, kerr := s.keepNew(kept, rec)
				if kerr != nil {
					return nil, kerr
				}
				if !there {
					// Another took the creation for one that stopped (EndCreation).
					if rerr := s.removeEntryPoint(kept, p.Tenant, p.Name, epv); rerr != nil && !errors.Is(rerr, op.ErrNoSuchBucket) && !errors.Is(rerr, op.ErrConcurrentModification) {
						return nil, rerr
					}
					if derr := s.dropEntry(kept, p.Owner, info.Bucket, nil); derr != nil {
						return nil, op.FromRADOS(derr, op.ScopeBucket)
					}
					note.done(kept)
					continue
				}
				// The note goes last: until then a gateway that dies leaves the bucket
				// to be suspended by whoever settles it.
				why, failed := s.suspendWithOwner(kept, p.Owner, rec)
				if failed == nil {
					note.done(kept)
				}
				if why != nil || failed != nil {
					return nil, errors.Join(why, failed)
				}
				return rec, nil
			}
			if mayHaveLanded(err) {
				slog.WarnContext(kept, "leaving a new bucket whose entry point may have been stored",
					slog.String("bucket", p.Name), slog.String("id", info.Bucket.ID), slog.Any("error", err))
				return nil, err
			}
		}
		if !errors.Is(err, op.ErrBucketAlreadyExists) && !errors.Is(err, op.ErrConcurrentModification) {
			s.discardListed(kept, p.Owner, &info, v, over, note, err)
			return nil, err
		}
		existing, rerr := s.existingRecord(kept, p.Tenant, p.Name)
		if rerr == nil && existing.Info.Bucket.ID == info.Bucket.ID {
			return existing, nil
		}
		if rerr == nil {
			// This gives an entry the try wrote over the one of the owner's own
			// bucket back to that bucket, which so stays listed throughout.
			existing, rerr = s.existingBucket(kept, p, existing)
		}
		s.discardListed(kept, p.Owner, &info, v, over, note, err)
		if errors.Is(rerr, op.ErrNoSuchBucket) {
			continue
		}
		return existing, rerr
	}
	slog.ErrorContext(ctx, "could not create bucket, continuously raced with bucket creation and removal", slog.String("bucket", p.Name))
	return nil, fmt.Errorf("%w: bucket %s: every try lost to a creation and removal", op.ErrNoSuchKey, p.Name)
}

// existingRecord is the bucket whose entry point refused a create's. That
// refusal dropped the entry point from the metadata cache, so it is read from
// RADOS, but the instance may still be cached from before another gateway gave
// the bucket away. The two then name different owners, and only then is the
// bucket read past the cache, so that the creator is not told it is still its
// own, nor linked to it.
func (s *Store) existingRecord(ctx context.Context, tenant, name string) (*op.BucketRecord, error) {
	rec, err := s.GetBucket(ctx, tenant, name)
	if err != nil || rec.Info.Owner.String() == rec.EntryPoint.Owner.String() {
		return rec, err
	}
	return s.GetBucketUncached(ctx, tenant, name)
}

// existingBucket is RadosBucket::create's answer for a name that exists
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L173-L228;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L183-L245):
// another owner's bucket as it is; p.Owner's own linked to it when its list
// lacks it and no other name has the bucket (restoreEntry), where radosgw always
// links it, which a link the class refuses as existing leaves alone, then
// unlinked again when its entry point has since gone. Either way the record comes back with
// ErrBucketAlreadyExists, which the op decides on by owner.
func (s *Store) existingBucket(ctx context.Context, p op.CreateBucketParams, existing *op.BucketRecord) (*op.BucketRecord, error) {
	exists := fmt.Errorf("bucket %s: %w", p.Name, op.ErrBucketAlreadyExists)
	if existing.Info.Owner.String() != p.Owner.String() {
		return existing, exists
	}
	b := existing.Info.Bucket
	linked, err := s.restoreEntry(ctx, p.Owner, b, existing.Info.CreationTime.Time, p.Limit)
	if err != nil {
		if errors.Is(err, radosclient.ErrExists) {
			return existing, exists
		}
		return nil, fmt.Errorf("linking bucket %s to %s: %w", p.Name, p.Owner, op.FromRADOS(err, op.ScopeBucket))
	}
	if linked {
		ctx = context.WithoutCancel(ctx)
		s.unlinkIfRemoved(ctx, p.Owner, b)
		if err := errors.Join(s.suspendWithOwner(ctx, p.Owner, existing)); err != nil {
			return nil, err
		}
	}
	return existing, exists
}

// suspendWithOwner suspends rec's bucket, which has just come into the list of
// owner under a name that loads, when owner is a user who is suspended. why is
// then ErrUserSuspended, and failed the error of a bucket it left open. A
// suspension writes the user before it walks the list, so it finds the bucket
// there, or this read, past the cache, finds the suspension. It skips a name that
// does not load yet, so the read comes after the entry point as well as after the
// list. A user who cannot be read, or is gone, leaves the bucket suspended too. An
// account's bucket is left alone, as a suspension leaves it.
func (s *Store) suspendWithOwner(ctx context.Context, owner meta.Owner, rec *op.BucketRecord) (why, failed error) {
	if owner.User == nil {
		return nil, nil
	}
	u, err := s.GetUserUncached(ctx, *owner.User)
	if err == nil && u.Info.Suspended == 0 {
		return nil, nil
	}
	if err == nil {
		err = op.ErrUserSuspended
	}
	b := rec.Info.Bucket
	err = fmt.Errorf("suspending the new bucket %s of %s: %w", b.Name, owner, err)
	cur := *rec
	for range maxRemoveRetries {
		if cur.Info.Bucket.ID != b.ID || cur.Info.Owner.String() != owner.String() || cur.Info.Flags&meta.BucketSuspended != 0 {
			return err, nil
		}
		cur.Info.Flags |= meta.BucketSuspended
		werr := s.PutBucketInfo(ctx, &cur)
		if werr == nil {
			return err, nil
		}
		if errors.Is(werr, op.ErrConcurrentModification) {
			next, rerr := s.GetBucketUncached(ctx, b.Tenant, b.Name)
			if errors.Is(rerr, op.ErrNoSuchBucket) {
				return err, nil
			}
			if rerr == nil {
				cur = *next
				continue
			}
			werr = rerr
		}
		logChange(ctx, slog.LevelError, "a new bucket of a suspended user stays open to whomever its ACL lets in; suspend the user again",
			slog.String("bucket", b.Name), slog.String("owner", owner.String()), slog.Any("error", werr))
		return err, werr
	}
	return err, fmt.Errorf("bucket %s kept changing: %w", b.Name, op.ErrConcurrentModification)
}

// suspendMoved suspends rec's bucket, which a change has just given to owner or to
// a name, when owner is suspended: a suspension of theirs may have walked the list
// before the bucket was in it. The user is read past the cache after the last
// record is written, so one that comes later finds the bucket. A suspended bucket
// stays so whoever gets it: nothing tells one that was closed with its owner from
// one an administrator closed. Enabling the new owner opens it.
func (s *Store) suspendMoved(ctx context.Context, owner meta.Owner, rec *op.BucketRecord) error {
	why, failed := s.suspendWithOwner(ctx, owner, rec)
	return errors.Join(ignoring(why, op.ErrUserSuspended), failed)
}

// ignoring is err, or nil when it is not's.
func ignoring(err, not error) error {
	if errors.Is(err, not) {
		return nil
	}
	return err
}

// unlinkIfRemoved reads the entry point of b once its link is written and,
// when a concurrent DELETE has removed it, unlinks b from owner, logging a
// failure
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L200-L227;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L217-L244).
// The read goes past the metadata cache, where radosgw's goes through it, since
// a link or a chown of another gateway's may have taken b from owner before the
// entry was back, and found nothing to remove. The
// unlink removes only an entry naming b. An entry point naming another
// instance is a bucket created under the name after b was deleted. Another
// owner's bucket leaves b's entry stale, so b is unlinked, where radosgw
// keeps the entry. The same owner's bucket shares b's entry, which this
// link may have pointed back at b after that bucket's own link, so the
// entry point's instance is linked again, unless another name has it too
// (restoreEntry), and the owner's list names the live bucket.
func (s *Store) unlinkIfRemoved(ctx context.Context, owner meta.Owner, b meta.BucketID) {
	e, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	drop := func() error { return s.dropEntry(ctx, owner, b, nil) }
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		logChange(ctx, slog.LevelWarn, "the bucket entry point has been deleted by a concurrent delete bucket request; unlinking the bucket", slog.String("bucket", b.Name))
		drop = func() error { return s.dropNameless(ctx, owner, b) }
	case err != nil || e.ep.Bucket.ID == b.ID && e.ep.Owner.String() == owner.String():
		return
	case e.ep.Bucket.ID == b.ID:
		logChange(ctx, slog.LevelWarn, "the bucket has another owner by now; unlinking it from the one before", slog.String("bucket", b.Name))
	case e.ep.Owner.String() == owner.String():
		logChange(ctx, slog.LevelWarn, "the bucket entry point names the owner's newer instance; linking it again", slog.String("bucket", b.Name),
			slog.String("instance", b.ID), slog.String("entry_point", e.ep.Bucket.ID))
		if _, lerr := s.restoreEntry(ctx, owner, e.ep.Bucket, e.ep.CreationTime.Time, nil); lerr != nil {
			logChange(ctx, slog.LevelWarn, "failed to link bucket", slog.String("bucket", b.Name), slog.Any("error", lerr))
		}
		return
	default:
		logChange(ctx, slog.LevelWarn, "the bucket entry point names another owner's instance; unlinking this one", slog.String("bucket", b.Name),
			slog.String("instance", b.ID), slog.String("entry_point", e.ep.Bucket.ID))
	}
	if err := drop(); err != nil {
		logChange(ctx, slog.LevelWarn, "failed to unlink bucket", slog.String("bucket", b.Name), slog.Any("error", err))
	}
}

// emptinessPage is check_bucket_empty's NUM_ENTRIES.
const emptinessPage = 1000

// checkBucketEmpty is RGWRados::check_bucket_empty
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5186-L5231;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5723-L5768):
// the unordered listing, versions included, from the start, pages of a
// thousand, until an entry parses into the empty namespace, which is
// BucketNotEmpty. radosgw checks nothing for a bucket whose zonegroup id is
// not this one's; DeleteBucket, which calls this, refuses such a bucket
// first, and checks one whose empty id RGWZoneGroup::equals takes for this
// zonegroup.
func (s *Store) checkBucketEmpty(ctx context.Context, rec *op.BucketRecord) error {
	var marker listPos
	for {
		entries, truncated, last, err := s.listUnordered(ctx, rec, marker, "", emptinessPage, true)
		if err != nil {
			return err
		}
		for i := range entries {
			if k, ok := meta.ParseIndexKeyName(entries[i].Key.Name); ok && k.NS == "" {
				return fmt.Errorf("bucket %s: %w", rec.Info.Bucket.Name, op.ErrBucketNotEmpty)
			}
		}
		if !truncated || len(entries) == 0 {
			return nil
		}
		marker = last
	}
}

// checkIndexCount refuses, as BucketNotEmpty, a bucket whose index still
// holds an entry once its listing has read empty and its multipart uploads
// are aborted. listed is the index generation the listing read and cur the
// instance the removal's claim wrote, whose generation the removal removes:
// a generation that moved in between, a reshard's commit, is refused, and a
// retry lists the new one. A version whose instance entry stays while its
// list entry is gone is in no listing, and removing the index would leave its
// head and tails in the data pool.
//
// Each shard is judged on the class's own recount, check_index's calculated
// header, which counts a plain entry that exists with no flags and an
// instance entry that exists
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L3035-L3114 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L3361-L3432 at v20.2.4),
// a read that writes nothing
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L4694 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L5111 at v20.2.4).
// The stored header is not used: it can count more than the shard holds, as
// a null delete marker's instance entry keeps the exists flag of the entry
// it replaced, which the header never counted but a recount, a reshard or
// the admin index fix does, and its removal uncounts nothing
// (docs/ceph-upstream-bugs.md, "cls_rgw counts a null delete marker that
// replaced existing data once its header is recounted"). Every category is
// summed. A shard that cannot be read refuses the bucket; one the OSD does
// not find is BucketNotEmpty, as a retry reads the generation again. An
// indexless bucket has no index to read.
func (s *Store) checkIndexCount(ctx context.Context, cur *op.BucketRecord, listed meta.IndexLayoutGen) error {
	info := &cur.Info
	name := info.Bucket.Name
	if info.Layout.Current.Gen != listed.Gen {
		return generationRefusal(info.Bucket, listed, info.Layout.Current)
	}
	n, err := s.indexEntries(ctx, info)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	slog.WarnContext(ctx, "refusing to delete a bucket whose index holds entries no listing shows; a version left so is removed by its id, and the admin bucket removal with purge-objects removes the bucket without this check",
		slog.String("bucket", name), slog.Uint64("entries", n))
	return fmt.Errorf("bucket %s: its index holds %d entries no listing shows: %w", name, n, op.ErrBucketNotEmpty)
}

// relistBeforeDelete lists again, once rec's listing reads empty, the
// versions a replay left unlisted whose records have settled
// (relistUnlisted), starting none after indexAwaitCap, and refuses the bucket
// as BucketNotEmpty when it listed any: the listing then shows each to the
// bucket's owner, who can remove it by its id, where radosgw deletes the
// bucket and leaves its objects. A read of the records that fails otherwise
// than by ctx's end is logged and left to the index check, which refuses a
// bucket whose index still counts such a version (checkIndexCount).
func (s *Store) relistBeforeDelete(ctx context.Context, rec *op.BucketRecord) error {
	name := rec.Info.Bucket.Name
	deadline := s.now().Add(indexAwaitCap)
	n, err := s.relistUnlisted(ctx, rec, unlistedSettle, false, func() bool { return s.now().After(deadline) })
	switch {
	case err != nil && ctx.Err() != nil:
		return err
	case err != nil:
		slog.WarnContext(ctx, "could not read the versions a replay left unlisted; the index check decides", slog.String("bucket", name), slog.Any("error", err))
	}
	if n == 0 {
		return nil
	}
	return fmt.Errorf("bucket %s: %d versions no listing showed are listed again: %w", name, n, op.ErrBucketNotEmpty)
}

// indexEntries is the number of entries the class's recount finds in the
// shards of info's current index generation (checkIndexCount).
func (s *Store) indexEntries(ctx context.Context, info *meta.BucketInfo) (uint64, error) {
	n, _, err := s.countShards(ctx, info, false)
	return n, err
}

// countShards is indexEntries that answers too at which version it read each
// shard. With gone, a shard that is not there is left out, and is else
// ErrBucketNotEmpty.
func (s *Store) countShards(ctx context.Context, info *meta.BucketInfo, gone bool) (n uint64, at map[string]uint64, err error) {
	if info.Layout.Current.Layout.Type != meta.IndexNormal {
		return 0, nil, nil
	}
	pool, err := s.indexPool(ctx, info)
	if err != nil {
		return 0, nil, err
	}
	oids := shardOIDs(info, info.Layout.Current)
	var mu sync.Mutex
	at = make(map[string]uint64, len(oids))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
	for _, oid := range oids {
		g.Go(func() error {
			rop := radosclient.NewReadOp()
			res := rgwcls.BucketCheckIndex(rop, s.release)
			ver, err := pool.Read(gctx, oid, rop, radosclient.OpFlagNone)
			if err != nil {
				if errors.Is(err, radosclient.ErrNotFound) {
					if gone {
						return nil
					}
					return fmt.Errorf("bucket %s: index shard %s is gone: %w", info.Bucket.Name, oid, op.ErrBucketNotEmpty)
				}
				return fmt.Errorf("checking index shard %s: %w", oid, op.FromRADOS(err, op.ScopeBucket))
			}
			ret, err := res.Result()
			if err != nil {
				return fmt.Errorf("%w: checking index shard %s: %w", op.ErrUnknown, oid, err)
			}
			mu.Lock()
			defer mu.Unlock()
			at[oid] = ver
			for _, st := range ret.CalculatedHeader.Stats {
				n += st.NumEntries
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return 0, nil, err
	}
	return n, at, nil
}

// indexAwaitCap bounds a bucket delete's wait for its index completions
// (awaitIndexCompletions) at the cap on a relist's retries, relistCap.
const indexAwaitCap = relistCap

// awaitIndexCompletions waits for the index completions this gateway sent
// for b's entries before the call (completionManager.awaitBucket): they run
// unordered, so the last object's delete, answered just before, may not yet
// have reached its shard. The wait ends at indexAwaitCap, for a completion
// held behind a reshard or a call that never answers, as BucketNotEmpty,
// which a retry clears once the completion lands; the end of ctx is its own
// error.
func (s *Store) awaitIndexCompletions(ctx context.Context, b meta.BucketID) error {
	limit := cmp.Or(s.indexAwaitTimeout, indexAwaitCap)
	wctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	err := s.w.completions.awaitBucket(wctx, b.Key())
	if err != nil && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("bucket %s: index completions sent for it did not answer within %s; retry: %w", b.Name, limit, op.ErrBucketNotEmpty)
	}
	return err
}

// maxRemoveRetries bounds the instance removals a delete or a rename
// retries after another write changed the instance.
const maxRemoveRetries = 20

// DeleteBucket implements op.BucketStore as RGWDeleteBucket's own-bucket
// steps
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3759-L3772;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3968-L3981)
// and RadosBucket::remove with delete_children false
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L350-L468;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L367-L489)
// through RGWRados::delete_bucket
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5238-L5302;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5936-L6018).
// It first reads the instance again by its id, as remove's load_bucket does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L356-L360;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L373-L377):
// one already gone is radosgw's -ENOENT, NoSuchKey, and the delete stops
// there. A bucket of another zonegroup, as RGWZoneGroup::equals tells it, is
// PermanentRedirect before the index is read or anything removed. radosgw
// reaches its delete with another zonegroup's bucket only for a system
// request to the master zonegroup
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L565 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L595 at v20.2.4):
// the delete the owning zonegroup's zone forwarded to the metadata master
// after checking emptiness itself
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3759-L3783
// and rgw_forward_request_to_master,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L126-L134;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3968-L3992
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L161-L169).
// rgw-go forwards nothing (docs/differences.md). For a bucket of this
// zonegroup it syncs the owner's stats, logging a failure, refuses a bucket
// with objects or one another name may load (refuseOtherNames), lists again
// the versions a replay left unlisted, refusing a bucket where it listed any
// (relistBeforeDelete), and aborts the bucket's multipart uploads
// (abortMultiparts,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L395-L400;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L412-L417),
// stopping at an abort that fails; radosgw compares the raw id there and so
// skips all three for a bucket with an empty zonegroup id on the master
// zonegroup (docs/ceph-upstream-bugs.md). It then waits for this gateway's
// index completions of the bucket (awaitIndexCompletions), claims the
// removal, refuses a bucket whose index still holds an entry
// (checkIndexCount), clearing the claim, reads the instance again and
// refuses the same way when a reshard moved its index past the generation
// counted, reads the entry point afresh, as remove's new tracker does, and leaves it when the read fails or
// it names another instance; otherwise it removes it under the version read,
// and a failure there is returned before anything else is removed, a lost
// race as op.ErrRemovalRaced once the removal's claim is cleared
// (releaseRemoval). The instance follows, under
// the version read and held to the generation counted, a reshard that moved
// the index in between, or any other failure of the removal, writing the
// entry point back and clearing the claim (restoreRemoval), then the index of
// the generation that read names, whose
// failure is logged, the bucket's unlisted-version object
// (removeUnlistedRecords), the owner's list entry, whose failure is returned, and
// last the bucket's lifecycle entry (removeLCEntry). The steps from the
// entry point's read through the owner's list entry run past the end of
// ctx; the lifecycle entry's removal does not.
//
// radosgw answers a delete whose instance removal lost to another write
// with success, leaving the instance, the index and the owner's entry
// (docs/ceph-upstream-bugs.md, "radosgw's bucket delete answers success when
// its instance removal loses a race"); rgw-go reads the instance again and
// removes it under that version. radosgw unlinks the owner's entry by the
// bucket's name, the entry of a bucket re-created under it included
// (docs/ceph-upstream-bugs.md, "radosgw's bucket delete unlinks a bucket
// re-created under the same name from its owner"); rgw-go removes only an
// entry naming this instance. radosgw deletes a bucket whose listing reads
// empty though its index counts a version no listing shows, leaving that
// version's head and tails in the data pool (docs/ceph-upstream-bugs.md,
// "radosgw's bucket delete leaves the objects of a version no listing
// shows"); rgw-go answers BucketNotEmpty (docs/differences.md, "A bucket
// delete refuses a bucket whose index counts an entry no listing shows").
func (s *Store) DeleteBucket(ctx context.Context, rec *op.BucketRecord) error {
	return s.deleteBucket(ctx, rec, nil, nil, nil)
}

// DeleteBucketAuthorized implements op.BucketStore. A record other than rec that
// the delete goes on from is judged by allowed first: the instance as first
// read, and as read again when the claim loses to another write (claimRemoval).
// Under the claim no rgw-go gateway gives the bucket away, and removalStill
// judges a link of radosgw's.
func (s *Store) DeleteBucketAuthorized(ctx context.Context, rec *op.BucketRecord, allowed func(now *op.BucketRecord) error) error {
	return s.deleteBucket(ctx, rec, nil, nil, func(now *op.BucketRecord) error {
		if now.Version == rec.Version {
			return nil
		}
		judged := *now
		judged.EntryPoint = rec.EntryPoint
		judged.EPVersion = rec.EPVersion
		return allowed(&judged)
	})
}

// DeleteBucketPurged implements op.BucketStore as DeleteBucket for a bucket a
// purge has claimed (ClaimRemoval) and emptied, going on under that claim from
// the bucket as hold reads it past the metadata cache, again before each page of
// uploads and, last, once they are aborted and what the index alone still
// knows is removed (finishPurge). The index check is skipped
// (checkIndexCount), so an entry no listing shows goes with the index
// (docs/differences.md, "A bucket delete refuses a bucket whose index counts an
// entry no listing shows"), once the OLH heads finishPurge kept are removed
// (removeKeptHeads). An entry point written or removed since that last read, and
// an instance that no longer carries the claim or, with owner, names another, end
// the removal with op.ErrRemovalRaced and the bucket as it was.
func (s *Store) DeleteBucketPurged(ctx context.Context, hold op.BucketHold, owner *meta.Owner) error {
	rec, err := hold(ctx)
	if err != nil {
		return err
	}
	if len(rec.Attrs[op.RemovingAttr]) == 0 {
		return fmt.Errorf("%w: the purge of bucket %s holds no claim on it", op.ErrInternalError, rec.Info.Bucket.Name)
	}
	return s.deleteBucket(ctx, rec, hold, owner, nil)
}

// UnlinkRemovedBucket implements op.BucketStore.
func (s *Store) UnlinkRemovedBucket(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	return op.FromRADOS(s.unlinkInstance(ctx, owner, b), op.ScopeBucket)
}

// errClaimLost marks a removal whose bucket changed hands: the instance no
// longer carries its claim, or names another owner.
var errClaimLost = errors.New("the bucket is no longer the removal's to remove")

// errGenerationMoved marks a removal a reshard overtook: the bucket's index
// moved past the generation checkIndexCount judged.
var errGenerationMoved = errors.New("the bucket's index moved to another generation")

// generationRefusal is checkIndexCount's refusal of a bucket whose index
// moved from generation counted to now, which a retry lists and counts.
func generationRefusal(b meta.BucketID, counted, now meta.IndexLayoutGen) error {
	return fmt.Errorf("bucket %s: its index moved from generation %d to %d during the delete; retry: %w",
		b.Name, counted.Gen, now.Gen, op.ErrBucketNotEmpty)
}

// heldGeneration reads b's instance past the cache and answers it, or
// errGenerationMoved with it when its index is no longer generation counted.
func (s *Store) heldGeneration(ctx context.Context, b meta.BucketID, counted meta.IndexLayoutGen) (*op.BucketRecord, error) {
	next, err := s.rereadInstance(ctx, b)
	if err != nil {
		return nil, err
	}
	if next.Info.Layout.Current.Gen != counted.Gen {
		return next, errGenerationMoved
	}
	return next, nil
}

// refuseMoved ends a removal a reshard overtook (errGenerationMoved), next
// the instance as read since, as restoreRemoval does, and answers the
// refusal a retry clears by counting the new generation.
func (s *Store) refuseMoved(ctx context.Context, cur, next *op.BucketRecord, ep *entryPoint, counted meta.IndexLayoutGen) error {
	s.restoreRemoval(ctx, cur, next, ep)
	return generationRefusal(cur.Info.Bucket, counted, next.Info.Layout.Current)
}

// restoreRemoval undoes a removal of cur that stops once it may have taken
// the entry point, so the bucket stands named, as it was, for a retry: the
// entry point the removal took, ep when not nil, is written back, and the
// claim cleared while the instance still carries this removal's. next is the
// instance as read since, or nil to read it again. An instance gone by then,
// a removal whose outcome the caller could not tell having landed, gets no
// entry point back. The write is exclusive, so a bucket another owner
// created under the name in between keeps it; the failure is logged with the
// instance's id, as is an instance that cannot be read.
func (s *Store) restoreRemoval(ctx context.Context, cur, next *op.BucketRecord, ep *entryPoint) {
	b := cur.Info.Bucket
	if next == nil {
		n, err := s.rereadInstance(ctx, b)
		if err != nil {
			if !errors.Is(err, op.ErrNoSuchBucket) {
				slog.ErrorContext(ctx, "could not read the instance of a bucket whose removal stopped; its entry point stays removed",
					slog.String("bucket", b.Name), slog.String("instance", b.ID), slog.Any("error", err))
			}
			return
		}
		next = n
	}
	if ep != nil {
		if err := s.writeEntryPoint(ctx, ep.ep, ep.attrs, true, ep.mtime, &objv{write: newWriteVersion()}); err != nil {
			slog.ErrorContext(ctx, "could not restore the entry point of a bucket whose removal stopped; its instance and index stay",
				slog.String("bucket", b.Name), slog.String("instance", b.ID), slog.Any("error", err))
		} else if err := s.keepEntry(ctx, ep.ep.Owner, b, ep.ep.CreationTime.Time); err != nil {
			slog.ErrorContext(ctx, "could not make sure a bucket whose removal stopped is in its owner's list",
				slog.String("bucket", b.Name), slog.String("instance", b.ID), slog.Any("error", err))
		}
	}
	if sameClaim(next, cur) {
		s.dropClaim(ctx, next)
	}
}

// removalStill is what a removal of claimed judges its instance by, read again
// past another write to it (removeCurrentInstance). The purge's must carry its
// claim and, with owner, name it.
//
// Any other removal's must be at the index generation it counted, name the
// owner it did, and be claimed: a link or a chown that took a dead claim over
// (op.RemovalClaimDead) leaves none, and the bucket is then its new owner's. A
// second removal's claim does not stop the first, which would put back the name
// under the second, while the index still counts nothing.
func (s *Store) removalStill(ctx context.Context, claimed *op.BucketRecord, purged bool, owner *meta.Owner) func(*op.BucketRecord) error {
	if purged {
		return func(next *op.BucketRecord) error {
			if !sameClaim(next, claimed) || owner != nil && next.Info.Owner.String() != owner.String() {
				return errClaimLost
			}
			return nil
		}
	}
	return func(next *op.BucketRecord) error {
		switch counted := claimed.Info.Layout.Current; {
		case next.Info.Layout.Current.Gen != counted.Gen:
			return errGenerationMoved
		case len(next.Attrs[op.RemovingAttr]) == 0 || next.Info.Owner.String() != claimed.Info.Owner.String():
			return errClaimLost
		case !sameClaim(next, claimed) && s.checkIndexCount(ctx, next, counted) != nil:
			return errClaimLost
		}
		return nil
	}
}

// deleteBucket is DeleteBucket, or with a purge's hold DeleteBucketPurged,
// whose owner is then owner. allowed, when not nil, judges each record of the
// bucket the removal would claim, or whose uploads it would abort.
func (s *Store) deleteBucket(ctx context.Context, rec *op.BucketRecord, hold op.BucketHold, owner *meta.Owner, allowed func(*op.BucketRecord) error) error {
	cur, purged := rec, hold != nil
	if !purged {
		var lerr error
		cur, lerr = s.GetBucketInstance(ctx, rec.Info.Bucket)
		if errors.Is(lerr, op.ErrNoSuchBucket) {
			return fmt.Errorf("%w: %w", op.ErrNoSuchKey, lerr)
		}
		if lerr != nil {
			return lerr
		}
		if allowed != nil {
			if aerr := allowed(cur); aerr != nil {
				return aerr
			}
		}
	}
	b := cur.Info.Bucket
	if !s.zone.ZoneGroup.Equals(cur.Info.Zonegroup) {
		return fmt.Errorf("%w: bucket %s belongs to zonegroup %q", op.ErrPermanentRedirect, b.Name, cur.Info.Zonegroup)
	}
	if _, err := s.syncOwnerStats(ctx, cur.Info.Owner, &cur.Info); err != nil {
		slog.WarnContext(ctx, "failed to sync user stats before bucket delete", slog.String("bucket", b.Name), slog.Any("error", err))
	}
	if err := s.checkBucketEmpty(ctx, cur); err != nil {
		return err
	}
	if !purged {
		// Before the abort, whose uploads may be another name's too.
		if err := s.refuseOtherNames(ctx, cur, false); err != nil {
			return err
		}
		if err := s.relistBeforeDelete(ctx, cur); err != nil {
			return err
		}
	}
	n, err := s.abortMultiparts(ctx, cur, hold, allowed)
	if err != nil {
		return err
	}
	if n > 0 {
		slog.WarnContext(ctx, "aborted incomplete multipart uploads", slog.String("bucket", b.Name), slog.Int("count", n))
	}
	listed := cur.Info.Layout.Current
	var kept bool
	if purged {
		var ferr error
		if cur, kept, ferr = s.finishPurge(ctx, cur, hold); ferr != nil {
			return ferr
		}
	} else {
		if aerr := s.awaitIndexCompletions(ctx, b); aerr != nil {
			return aerr
		}
		var lerr error
		if cur, lerr = s.claimRemoval(ctx, cur, allowed); lerr != nil {
			return lerr
		}
		// Again, as a rename of radosgw's heeds no claim and may have run since
		// the first check. Before the count, which is to be the later of the two.
		if oerr := s.refuseOtherNames(ctx, cur, false); oerr != nil {
			s.dropClaim(context.WithoutCancel(ctx), cur)
			return oerr
		}
		if cerr := s.checkIndexCount(ctx, cur, listed); cerr != nil {
			s.dropClaim(context.WithoutCancel(ctx), cur)
			return cerr
		}
	}
	// From the entry point's read on, the removal runs to its end, as
	// radosgw's does: a request that ended between its steps would leave the
	// owner's list naming a bucket that is gone, and its index, and a read
	// failing for an ended request would leave the entry point while the
	// instance went.
	rctx := context.WithoutCancel(ctx)
	counted := cur.Info.Layout.Current
	still := s.removalStill(rctx, cur, purged, owner)
	if !purged {
		if next, herr := s.heldGeneration(rctx, b, counted); errors.Is(herr, errGenerationMoved) {
			return s.refuseMoved(rctx, cur, next, nil, counted)
		} else if herr != nil {
			s.dropClaim(rctx, cur)
			return herr
		}
	}
	var taken *entryPoint
	// Past the cache: an entry point cached from before the bucket would leave its
	// own behind, the name taken by a bucket that is gone, and one cached from
	// before a link would lose the removal, on every retry until it expired.
	e, err := s.readEntryPointFrom(rctx, b.Tenant, b.Name, true)
	switch {
	case purged && (errors.Is(err, op.ErrNoSuchBucket) || err == nil && e.v.read != cur.EPVersion):
		s.dropClaim(rctx, cur)
		return op.ErrRemovalRaced
	case err != nil:
		if !errors.Is(err, op.ErrNoSuchBucket) {
			slog.ErrorContext(rctx, "could not read the bucket entry point; leaving it", slog.String("bucket", b.Name), slog.Any("error", err))
		}
	case b.ID != "" && e.ep.Bucket.ID != b.ID:
	default:
		if rerr := s.removeEntryPoint(rctx, b.Tenant, b.Name, &objv{read: e.v.read}); rerr != nil {
			return s.releaseRemoval(rctx, cur, rerr)
		}
		taken = e
	}
	prev := cur
	cur, err = s.removeCurrentInstance(rctx, cur, still)
	switch {
	case errors.Is(err, errGenerationMoved):
		return s.refuseMoved(rctx, prev, cur, taken, counted)
	case errors.Is(err, errClaimLost):
		s.restoreRemoval(rctx, prev, cur, taken)
		return op.ErrRemovalRaced
	case err != nil:
		s.restoreRemoval(rctx, prev, nil, taken)
		return err
	}
	if kept {
		s.removeKeptHeads(rctx, cur)
	}
	if err := s.cleanIndex(rctx, &cur.Info); err != nil {
		slog.WarnContext(rctx, "could not remove bucket index", slog.String("bucket", b.Name), slog.Any("error", err))
	}
	s.removeUnlistedRecords(rctx, &cur.Info)
	// Last, as in radosgw: a gateway that dies here leaves only the owner's list
	// naming a bucket that is gone, and the user's next removal takes that entry
	// off (UnlinkRemovedBucket). After an unlink made first, the same death would
	// leave the kept heads and the index as well. The order does nothing for a
	// death before them: no removal goes back for either.
	if err := s.unlinkInstance(rctx, cur.Info.Owner, b); err != nil {
		return fmt.Errorf("unlinking bucket %s from %s: %w", b.Name, cur.Info.Owner, op.FromRADOS(err, op.ScopeBucket))
	}
	s.removeLCEntry(ctx, cur)
	return nil
}

// removeLCEntry is remove's removal of the bucket's lifecycle entry, made
// when rec, the instance the delete removed, carries user.rgw.lc. A failure
// is logged and ignored, as remove casts it to void
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L402-L407 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L419-L424 at v20.2.4):
// the entry left names a bucket its name no longer loads, or loads with
// another marker, which a lifecycle pass drops as radosgw's
// bucket_lc_process does
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L1697-L1718 at v19.2.7
// and https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2430-L2440,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L1753-L1774 at v20.2.4
// and https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2497-L2506),
// and rgw-go's lifecycle worker drops it too (lcLoadBucket and
// lcShard.postState, internal/driver/lc_worker.go).
//
// radosgw removes the entry before delete_bucket, which can still fail and
// leave the bucket with its configuration and without its entry
// (docs/ceph-upstream-bugs.md, "radosgw's bucket delete drops the
// lifecycle entry of a bucket it then fails to remove"), so DeleteBucket
// removes it as its last step, once the bucket is gone, and on the
// request's context, unlike the removal before it: its wait for a shard
// another holder locked lasts up to 50 s, which a client that leaves or a
// drain that expires must be able to end, and ending it leaves only the
// entry.
func (s *Store) removeLCEntry(ctx context.Context, rec *op.BucketRecord) {
	if _, ok := rec.Attrs[op.AttrLC]; !ok {
		return
	}
	if err := s.RemoveEntry(ctx, rec); err != nil {
		slog.WarnContext(ctx, "could not remove the removed bucket's lifecycle entry", slog.String("bucket", rec.Info.Bucket.Name), slog.Any("error", err))
	}
}

// removeCurrentInstance removes cur's instance under the version cur was
// read with and, when another write changed it since, reads it again from
// RADOS and retries, returning the record it removed under. The read skips
// the metadata cache, which keeps the version the removal lost to until the
// writer's notify arrives. An instance already gone is no failure. An instance
// read again that still refuses is not removed: it is returned with still's
// error. Every write of the instance changes its version, a reshard's commit,
// which names the new generation, included, so the removal's version check
// fails on it.
func (s *Store) removeCurrentInstance(ctx context.Context, cur *op.BucketRecord, still func(next *op.BucketRecord) error) (*op.BucketRecord, error) {
	for range maxRemoveRetries {
		err := s.removeInstance(ctx, cur.Info.Bucket, &objv{read: cur.Version})
		if !errors.Is(err, op.ErrConcurrentModification) {
			return cur, err
		}
		next, rerr := s.rereadInstance(ctx, cur.Info.Bucket)
		if errors.Is(rerr, op.ErrNoSuchBucket) {
			return cur, nil
		}
		if rerr != nil {
			return nil, rerr
		}
		if serr := still(next); serr != nil {
			return next, serr
		}
		cur = next
	}
	return nil, fmt.Errorf("%w: bucket instance %s kept changing during its removal", op.ErrInternalError, cur.Info.Bucket.InstanceOID())
}

// maxUnlinkRetries bounds the unlinks unlinkInstance retries after the
// owner's entry changed between its read and its removal.
const maxUnlinkRetries = 5

// unlinkInstance removes owner's list entry for b's name only while that
// entry names b's bucket id: it reads the entry, and removes it in an op
// that first compares the entry with what was read, reading again when it
// changed in between. An entry naming another instance, a bucket re-created
// under the name, stays. radosgw removes the entry by name alone
// (cls_user_remove_bucket,
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/user/cls_user.cc#L239-L276 at both tags).
// An entry that keeps changing is left after maxUnlinkRetries reads, with a
// warning (docs/differences.md).
func (s *Store) unlinkInstance(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	for range maxUnlinkRetries {
		ent, val, err := s.ownerEntry(ctx, owner, b)
		if err != nil || ent == nil {
			return err
		}
		if ent.Bucket.BucketID != b.ID {
			slog.InfoContext(ctx, "leaving the owner's entry of another instance of the bucket",
				slog.String("bucket", b.Name), slog.String("instance", b.ID), slog.String("entry", ent.Bucket.BucketID))
			return nil
		}
		wop := radosclient.NewWriteOp()
		wop.OmapCmp(b.Name, radosclient.CmpEQ, val)
		user.RemoveBucket(wop, clsBucket(b), s.release)
		_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			// The owner's object went since the read, and its entries with it.
			return nil
		case !errors.Is(err, radosclient.ErrCanceled):
			return err
		}
	}
	slog.WarnContext(ctx, "the owner's entry of the bucket kept changing; leaving it", slog.String("bucket", b.Name), slog.String("instance", b.ID))
	return nil
}
