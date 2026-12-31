package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"

	"golang.org/x/sync/errgroup"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// endingTag starts the tag of EndCreation's claims, by which it knows the one of
// an EndCreation that died.
const endingTag = "ending-"

// aheadLife is the age at which a list entry whose bucket has no name yet is
// taken for what a gateway that stopped left. It only keeps the gateways out of
// each other's way: a creation or a change that is ended while it still runs,
// however long it took and whatever the clocks say, is told so by the records it
// writes next (EndCreation, dropEntry).
const aheadLife = 2 * op.RemovalClaimRenew

// EndCreation implements op.BucketStore. It ends the creation of b for owner that
// has written the bucket's instance and not its entry point, whether its gateway
// died there or still runs, and reports whether nothing of b is left but the
// entry in owner's list, which is the caller's to take. It is false for a bucket
// that a name loads, that another owner has, that has no index, or that was written
// or filled since its creation, as by the claim of its removal; one that another EndCreation is at
// is ErrConcurrentModification.
//
// The creation and this meet in the instance. This claims it as a removal does,
// under the version the creation wrote, and only then reads the entry point; the
// creation writes the entry point and only then reads the instance (keepNew). So
// either this finds the entry point and lets the bucket be, or the creation finds
// the claim, or no instance. A creation that finds the claim writes the instance
// without it, which fails the removal of the instance here, made under the
// claim's version; one that finds no instance takes its entry point back, and an
// entry point it leaves names nothing anybody can use.
//
// A client that finds the entry point meanwhile can write an object, and every
// such write needs its index shard to be there, on both gateways. So this reads
// the version of each empty shard, then the entry point, and then removes each
// shard at that version, before the instance: an object written since fails that,
// and one that comes later has no shard and is refused. The shards stay when
// another name has an instance of the id, as a rename of radosgw's that stopped
// leaves it, and the objects stay that name's.
//
// An indexless bucket has no shard that a write of an object goes through, so
// nothing here could tell of an object written after the read of the entry point.
// Its creation is never ended.
func (s *Store) EndCreation(ctx context.Context, owner meta.Owner, b meta.BucketID) (bool, error) {
	if b.ID == "" {
		return false, nil
	}
	if loads, err := s.nameLoads(ctx, &b, b.ID); err != nil || loads {
		return false, err
	}
	rec, err := s.GetBucketInstanceUncached(ctx, b)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		return true, nil
	case err != nil:
		return false, err
	case rec.Info.Owner.String() != owner.String(), rec.Info.Layout.Current.Layout.Type != meta.IndexNormal:
		return false, nil
	}
	if !virgin(rec) {
		if !beingEnded(rec) {
			return false, nil
		}
		if cerr := s.refuseClaimed(b, rec.Attrs); cerr != nil {
			return false, cerr
		}
	}
	if n, _, cerr := s.countShards(ctx, &rec.Info, true); cerr != nil || n > 0 {
		return false, cerr
	}
	ctx = context.WithoutCancel(ctx)
	marked, err := s.claimInstance(ctx, rec, endingTag)
	if err != nil {
		return false, ignoring(err, op.ErrConcurrentModification)
	}
	others, err := s.otherNames(ctx, marked.Info.Bucket)
	if err != nil {
		return false, err
	}
	n, shards, err := s.countShards(ctx, &marked.Info, true)
	if err != nil {
		return false, err
	}
	loads, err := s.nameLoads(ctx, &b, b.ID)
	if err != nil {
		return false, err
	}
	if loads {
		_, err = s.keepNew(ctx, marked)
		return false, err
	}
	if n > 0 {
		return false, nil
	}
	if len(others) == 0 {
		err = s.takeShards(ctx, &marked.Info, shards)
	}
	if err == nil {
		err = s.removeInstance(ctx, b, &objv{read: marked.Version})
	}
	if err != nil {
		return false, s.notEnded(ctx, b, err)
	}
	slog.WarnContext(ctx, "ended a bucket creation that had not given the bucket its name", slog.String("bucket", b.Name),
		slog.String("instance", b.ID), slog.String("owner", owner.String()))
	if len(others) == 0 {
		s.removeUnlistedRecords(ctx, &marked.Info)
	}
	return true, nil
}

// notEnded is EndCreation's answer when it failed at err after it may have removed
// shards: a bucket that has its name by now gets them back.
func (s *Store) notEnded(ctx context.Context, b meta.BucketID, err error) error {
	loads, lerr := s.nameLoads(ctx, &b, b.ID)
	if lerr != nil {
		return errors.Join(err, lerr)
	}
	if !loads {
		return ignoring(err, op.ErrConcurrentModification)
	}
	_, kerr := s.keepNew(ctx, &op.BucketRecord{Info: meta.BucketInfo{Bucket: b}})
	return kerr
}

// takeShards removes the shards of a new bucket's index, each at the version it
// had when it was found empty. One written since is ErrConcurrentModification.
func (s *Store) takeShards(ctx context.Context, info *meta.BucketInfo, at map[string]uint64) error {
	pool, err := s.indexPool(ctx, info)
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
	for oid, ver := range at {
		g.Go(func() error {
			wop := radosclient.NewWriteOp()
			wop.AssertVersion(ver)
			wop.Remove()
			_, err := pool.Write(gctx, oid, wop, radosclient.OpFlagNone)
			if radosclient.ReplyVersion(err) {
				return fmt.Errorf("index shard %s was written: %w", oid, op.ErrConcurrentModification)
			}
			if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
				return fmt.Errorf("removing index shard %s: %w", oid, op.FromRADOS(err, op.ScopeBucket))
			}
			return nil
		})
	}
	return g.Wait()
}

// restoreShards makes the shards of info's index that are gone, and moves the
// version of the others on, so that no EndCreation removes one any more.
func (s *Store) restoreShards(ctx context.Context, info *meta.BucketInfo) error {
	pool, err := s.indexPool(ctx, info)
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
	for _, oid := range shardOIDs(info, info.Layout.Current) {
		g.Go(func() error {
			for range maxRemoveRetries {
				touch := radosclient.NewWriteOp()
				touch.AssertExists()
				touch.Create(false)
				_, err := pool.Write(gctx, oid, touch, radosclient.OpFlagNone)
				if errors.Is(err, radosclient.ErrNotFound) {
					fresh := radosclient.NewWriteOp()
					fresh.Create(true)
					rgwcls.BucketInitIndex(fresh)
					_, err = pool.Write(gctx, oid, fresh, radosclient.OpFlagNone)
				}
				if !errors.Is(err, radosclient.ErrExists) {
					return op.FromRADOS(err, op.ScopeBucket)
				}
			}
			return fmt.Errorf("index shard %s kept changing: %w", oid, op.ErrConcurrentModification)
		})
	}
	return g.Wait()
}

// beingEnded reports whether rec's instance has the claim of an EndCreation.
func beingEnded(rec *op.BucketRecord) bool {
	return bytes.HasPrefix(rec.Attrs[op.RemovingAttr], []byte(endingTag))
}

// virgin reports whether rec's instance is as its creation wrote it.
func virgin(rec *op.BucketRecord) bool {
	return rec.Version.Ver == 1 && rec.Mtime.Equal(rec.Info.CreationTime.Time)
}

// keepNew reads the instance of rec, a new bucket whose entry point has been
// written, past the cache, and reports whether it is there: EndCreation may have
// taken it. A claim of EndCreation's that has not is written over, which fails the
// removal of the instance, then the index gets back the shards that are gone, and
// only then the claim goes: whoever finds it on a bucket with a name does the rest
// (agree).
func (s *Store) keepNew(ctx context.Context, rec *op.BucketRecord) (bool, error) {
	for range maxRemoveRetries {
		now, err := s.GetBucketInstanceUncached(ctx, rec.Info.Bucket)
		if errors.Is(err, op.ErrNoSuchBucket) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		claim, claimed := now.Attrs[op.RemovingAttr]
		if !claimed {
			return true, nil
		}
		if beingEnded(now) {
			now.Attrs[op.RemovingAttr] = op.NewRemovalClaim(endingTag+randAlnum(writeTagLen), s.sysobj.now())
			err = s.putInfoOver(ctx, now, claim)
			if err == nil {
				err = s.restoreShards(ctx, &now.Info)
			}
		}
		if err == nil {
			claim = now.Attrs[op.RemovingAttr]
			delete(now.Attrs, op.RemovingAttr)
			err = s.putInfoOver(ctx, now, claim)
		}
		if err == nil {
			rec.Info, rec.Attrs, rec.Version, rec.Mtime = now.Info, now.Attrs, now.Version, now.Mtime
			return true, nil
		}
		if !errors.Is(err, op.ErrConcurrentModification) {
			return false, ignoring(err, op.ErrNoSuchBucket)
		}
	}
	return false, fmt.Errorf("the new bucket %s kept changing: %w", rec.Info.Bucket.Name, op.ErrConcurrentModification)
}
