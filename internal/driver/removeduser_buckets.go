package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"

	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// RefuseUnlistedBuckets implements op.UserStore. An unlink takes a bucket off its
// owner's list and leaves the owner in both of its records, a chown of radosgw's
// that stopped leaves the old one in one of them, and nothing else tells which
// buckets those are: so it reads every bucket's entry point and instance, past
// the metadata cache.
func (s *Store) RefuseUnlistedBuckets(ctx context.Context, id meta.UserID) error {
	owner := meta.UserOwner(id)
	ents, _, _, err := s.ListUserBuckets(ctx, owner, "", math.MaxInt32)
	if err != nil {
		return mapUserErr(err)
	}
	listed := make(map[string]string, len(ents))
	for i := range ents {
		listed[ents[i].Bucket.EntryPointOID()] = ents[i].Bucket.ID
	}
	err = s.eachKey(ctx, sectionBucket, func(ctx context.Context, key string) error {
		tenant, name, ok := entryPointKey(key)
		if _, has := listed[key]; has || !ok {
			return nil
		}
		e, rerr := s.readEntryPointFrom(ctx, tenant, name, true)
		if rerr != nil || e.ep.Owner.String() != owner.String() {
			return rerr
		}
		return refuseUnlisted(ctx, owner, e.ep.Bucket)
	})
	if err != nil {
		return err
	}
	return s.eachKey(ctx, sectionBucketInstance, func(ctx context.Context, key string) error {
		b, err := parseInstanceKey(key)
		if err != nil {
			return nil //nolint:nilerr // no name or id leads to it
		}
		at, has := listed[b.EntryPointOID()]
		if has && (at == "" || at == b.ID) {
			return nil
		}
		in, err := s.readInstanceFrom(ctx, b, true)
		if err != nil || in.info.Owner.String() != owner.String() {
			return err
		}
		loads, err := s.nameLoads(ctx, &b, b.ID)
		switch {
		case err != nil:
			return err
		case loads && has:
			return nil // the name's own instance is the listed bucket, whichever id the list has
		case loads:
			return refuseUnlisted(ctx, owner, b)
		}
		// What a creation that stopped left holds nobody's removal back. A young one
		// may be radosgw's under way, which does not look at its instance again.
		if s.sysobj.now().Sub(in.info.CreationTime.Time) >= aheadLife {
			if ended, err := s.EndCreation(ctx, owner, b); err != nil || ended {
				return err
			}
		}
		return refuseUnnamed(ctx, owner, b)
	})
}

// refuseUnlisted is RefuseUnlistedBuckets' refusal for b.
func refuseUnlisted(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	slog.WarnContext(ctx, "refusing to remove a user whom a bucket names as its owner, which the user's list lacks; link the bucket to another user first",
		slog.String("user", owner.String()), slog.String("bucket", b.Name), slog.String("instance", b.ID))
	return op.ErrBucketAlreadyExists.WithMessage(fmt.Sprintf("bucket %s still names user %s as its owner; link it to another user first", b.EntryPointOID(), owner))
}

// refuseUnnamed is RefuseUnlistedBuckets' refusal for an instance b that b's name
// does not load. Another bucket may have the name, so the link that takes the
// instance from the user names it by its id and gives it a name of its own.
func refuseUnnamed(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	slog.WarnContext(ctx, "refusing to remove a user whom a bucket instance without a name names as its owner; link it by its id to another user under a new name first",
		slog.String("user", owner.String()), slog.String("bucket", b.Name), slog.String("instance", b.ID))
	return op.ErrBucketAlreadyExists.WithMessage(fmt.Sprintf("instance %s of bucket %s, which its name does not load, still names user %s as its owner; "+
		"link it to another user first, with bucket-id=%s and an unused new-bucket-name", b.ID, b.EntryPointOID(), owner, b.ID))
}

// eachKey calls fn with every key of a metadata section, several at a time, and
// ends with its first error. A bucket that has gone since the listing is no
// error.
func (s *Store) eachKey(ctx context.Context, section string, fn func(ctx context.Context, key string) error) error {
	marker := ""
	for {
		keys, next, more, err := s.List(ctx, section, marker, listPage)
		if err != nil {
			return err
		}
		g, gctx := errgroup.WithContext(ctx)
		g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
		for _, k := range keys {
			g.Go(func() error {
				if err := fn(gctx, k); !errors.Is(err, op.ErrNoSuchBucket) {
					return err
				}
				return nil
			})
		}
		if err := g.Wait(); err != nil || !more {
			return err
		}
		marker = next
	}
}
