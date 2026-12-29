package op

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// purgePage is the page RadosBucket::remove lists the bucket in.
const purgePage = 1000

// claimTries bounds how often a purge judges a bucket again whose claim it
// lost to another write.
const claimTries = 10

// errOtherOwner ends a purge of one owner's bucket that another owner's name
// is on.
var errOtherOwner = errors.New("another owner holds the bucket")

// BucketHold is what a purge calls before each page it deletes, objects or
// uploads, with every delete of the last page done: the bucket as the store
// holds it now, read past its metadata cache, or the error that must end the
// purge with nothing more deleted.
type BucketHold func(ctx context.Context) (*BucketRecord, error)

// purge is one admin removal that deletes what a bucket holds. rec is the
// bucket as the purge claimed it (BucketStore.ClaimRemoval). owner, when not
// nil, is whose bucket it must be, as for the removal of a user.
type purge struct {
	env   *Env
	rec   *BucketRecord
	owner *meta.Owner
	// page, when not zero, replaces purgePage.
	page int
}

// removePurged is RadosBucket::remove with delete_children
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L350-L468 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L367-L489 at v20.2.4),
// after the driver's data pass with bypass, RadosBucket::remove_bypass_gc
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L470-L608 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L491-L629 at v20.2.4),
// whose failure ends the removal before anything else runs. rec is the bucket
// read past the store's cache.
//
// The bucket is claimed before anything is deleted (claim), so that no
// link or chown of rgw-go's gives it away while it is purged, and read again
// before each page (hold), which bounds what goes after a link or a chown of
// radosgw's, which knows no claim, to the page in hand. A purge that stops
// releases its claim and leaves what it has not deleted. The claim refuses a
// bucket another name loads (ErrNamedElsewhere), whose owner would lose what the
// purge deletes. One that dies leaves
// the claim, which the next removal of the bucket takes over, and which holds
// off nothing else once it is dead (RemovalClaimDead).
//
// The purge ends in DeleteBucketPurged, which aborts the in-flight uploads as
// remove's abort_multiparts does, so the multipart namespace is never deleted
// entry by entry, and refuses a bucket an object reached after the listing,
// where radosgw's delete_bucket does not check. It skips the store's index
// check and removes the objects of a version no listing shows before its index
// entry goes with the index, where radosgw's purge leaves them: the operator's
// way to remove a bucket whose index holds an entry no request reaches.
func removePurged(ctx context.Context, env *Env, rec *BucketRecord, owner *meta.Owner, bypass bool) error {
	p := &purge{env: env, owner: owner}
	return p.remove(ctx, rec, bypass)
}

func (p *purge) remove(ctx context.Context, rec *BucketRecord, bypass bool) error {
	if err := p.claim(ctx, rec); err != nil {
		return err
	}
	if err := p.run(ctx, bypass); err != nil {
		p.env.Buckets.ReleaseRemoval(context.WithoutCancel(ctx), p.rec)
		return err
	}
	return nil
}

// load reads the bucket b again past the store's cache, by its name. A name
// that now loads another bucket is ErrRemovalRaced.
func (p *purge) load(ctx context.Context, b meta.BucketID) (*BucketRecord, error) {
	rec, err := p.env.Buckets.GetBucketUncached(ctx, b.Tenant, b.Name)
	if err == nil && rec.Info.Bucket.ID != b.ID {
		return nil, ErrRemovalRaced
	}
	return rec, err
}

// claim judges rec and claims it on the version judged. A claim another write
// beat judges the bucket again as it is then.
func (p *purge) claim(ctx context.Context, rec *BucketRecord) error {
	b := rec.Info.Bucket
	for range claimTries {
		if err := p.judgeOwner(rec); err != nil {
			return err
		}
		if err := refuseUnfinishedRename(ctx, p.env, rec); err != nil {
			return err
		}
		if err := refuseForeignPurge(p.env, rec); err != nil {
			return err
		}
		var err error
		if p.rec, err = p.env.Buckets.ClaimRemoval(ctx, rec); err == nil {
			return nil
		}
		if !lostRace(err) {
			return err
		}
		if rec, err = p.load(ctx, b); err != nil {
			return err
		}
	}
	return ErrRemovalRaced
}

// judgeOwner is errOtherOwner when rec's instance or its entry point names an
// owner other than the one the purge is of. Both are judged because a change of owner writes the
// two one after the other, radosgw's chown the entry point first and its link
// the instance first
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L704-L750
// and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1137-L1159 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L722-L768
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1288-L1310 at v20.2.4).
func (p *purge) judgeOwner(rec *BucketRecord) error {
	if p.owner == nil {
		return nil
	}
	want := p.owner.String()
	if rec.Info.Owner.String() != want || rec.EntryPoint.Owner.String() != want {
		return errOtherOwner
	}
	return nil
}

// hold is the purge's BucketHold: the bucket as the store holds it, while its
// name loads it, the claim on it is this purge's and its owner is the one
// judged. A claim that is another removal's means that removal took the bucket
// over, and one that is gone that nothing holds the bucket for this purge: a
// link, a chown, a rename or a metadata put took it once the claim looked dead
// (RemovalClaimDead). So that none does while the purge runs, hold renews the
// claim as it grows old, and judges the bucket again when that write loses to
// another.
func (p *purge) hold(ctx context.Context) (*BucketRecord, error) {
	for range claimTries {
		cur, lerr := p.load(ctx, p.rec.Info.Bucket)
		if lerr != nil {
			return nil, lerr
		}
		if !SameRemovalClaim(cur.Attrs[RemovingAttr], p.rec.Attrs[RemovingAttr]) {
			return nil, ErrRemovalRaced
		}
		if err := p.judgeOwner(cur); err != nil {
			return nil, err
		}
		renewed, err := p.env.Buckets.RenewRemoval(ctx, cur)
		if !errors.Is(err, ErrConcurrentModification) {
			return renewed, err
		}
	}
	return nil, ErrRemovalRaced
}

// run deletes what the claimed bucket holds and then the bucket. Before
// PurgeObjects, the versions the store recorded as left in no listing are
// listed again (BucketStore.RelistUnlisted), however recent their records, so
// that the purge removes them too, where radosgw's purge leaves their objects;
// a failure there is logged and the purge goes on, leaving such a version to
// DeleteBucketPurged.
func (p *purge) run(ctx context.Context, bypass bool) error {
	env := p.env
	if bypass {
		if err := env.BucketAdmin.PurgeBypassGC(ctx, p.hold); err != nil {
			return err
		}
	}
	if _, err := env.Buckets.RelistUnlisted(ctx, p.rec); err != nil {
		slog.WarnContext(ctx, "could not list again the versions left unlisted before a purge; it leaves them", slog.String("bucket", p.rec.Info.Bucket.Name), slog.Any("error", err))
	}
	if err := p.objects(ctx, p.hold); err != nil {
		return err
	}
	return env.Buckets.DeleteBucketPurged(ctx, p.hold, p.owner)
}

// purgeEntries deletes a page's entries from rec's bucket, naming the null
// version of a versioned one, and returns how many were still there. A version
// the page lists and the delete does not find has its name's damaged versions
// removed (BucketStore.RemoveDamagedVersions), once a name's run of entries,
// and is then deleted again, as one of them may have hidden it.
func purgeEntries(ctx context.Context, env *Env, rec *BucketRecord, entries []ObjectEntry) (deleted int, err error) {
	versioned := rec.Info.Versioned()
	var repaired *meta.ObjKey // the entry whose name was last searched
	for i := range entries {
		key := entries[i].Key
		if versioned && key.Instance == "" {
			key.Instance = meta.NullInstance
		}
		_, err := env.Objects.DeleteObject(ctx, rec, key, DeleteParams{Unjudged: true, LockDecided: true})
		if versioned && errors.Is(err, ErrNoSuchKey) && (repaired == nil || repaired.Name != key.Name || repaired.NS != key.NS) {
			repaired = &key
			n, rerr := env.Buckets.RemoveDamagedVersions(ctx, rec, key)
			deleted += n
			if rerr != nil {
				return deleted, rerr
			}
			if n > 0 {
				_, err = env.Objects.DeleteObject(ctx, rec, key, DeleteParams{Unjudged: true, LockDecided: true})
			}
		}
		switch {
		case err == nil:
			deleted++
		case !errors.Is(err, ErrNoSuchKey):
			return deleted, err
		}
	}
	return deleted, nil
}

// PurgeObjects is RadosBucket::remove's delete_children pass
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L362-L393 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L379-L410 at v20.2.4):
// every entry of the plain namespace, versions included, listed unordered a
// page at a time and deleted, an entry already gone skipped as -ENOENT is.
// It checks nothing about the bucket but what hold does before each page, and
// reads no object's retention or legal hold, as rgw_remove_object passes the
// delete no object-lock check
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L148-L161 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L149-L162 at v20.2.4;
// docs/differences.md, "Admin removals ignore object lock").
//
// On a bucket whose flags hold BUCKET_VERSIONED each entry is deleted by
// its exact version, so the pass writes no delete marker: an entry listed
// without an instance, the null version or an object written before
// versioning was enabled, is named null, as radosgw's lifecycle names it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L498-L505 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L506-L513 at v20.2.4),
// where radosgw's purge deletes its plain key and so writes a delete marker
// (docs/ceph-upstream-bugs.md, "radosgw's bucket purge writes a delete
// marker in place of a versioned bucket's null version"). Each next page of
// such a bucket starts at the first version left of the name the page ended
// on (ListObjectsParams.RelistMarker): the next marker names the version
// the page deleted last, and a marker whose version is gone starts past the
// rest of its name (ListObjectsResult.NextMarkerInstance), so paging by it
// would leave those versions behind, as radosgw's purge does
// (docs/differences.md, "A purging removal resumes each page of a versioned
// bucket at its last key's remaining versions"). Two pages in a row that
// delete nothing and start at the same entry are a key holding more
// versions the pass cannot remove than a page, and the next page starts
// past every version of that key, as radosgw's next marker passes it. The
// pass ends with the listing, the entries it could not remove left for
// DeleteBucket to refuse. Any other bucket is paged by the next marker, as
// radosgw pages it: a marker without an instance starts after its name
// whether or not the entry is still there.
//
// Each page is listed and deleted under the record hold answers for it. A
// bucket whose versioning was enabled or whose index was resharded since the
// last page is listed again from its start, which pages it as the record now
// says. So is one whose record says versioning was never enabled, once hold
// answers that it was, when a page of it lists a version, before any of the
// page is deleted, or a delete is refused: deleted under the old record, a
// version would lose its data and keep its OLH and its list entry, and a key
// written as a version since refuses the delete.
func PurgeObjects(ctx context.Context, env *Env, hold BucketHold) error {
	return (&purge{env: env}).objects(ctx, hold)
}

// objects is PurgeObjects in pages of p.page.
func (p *purge) objects(ctx context.Context, hold BucketHold) error {
	env := p.env
	start := ListObjectsParams{ListVersions: true, AllowUnordered: true, MaxKeys: cmp.Or(p.page, purgePage)}
	params := start
	var (
		last      *BucketRecord
		idle      bool // the last page deleted nothing
		idleFirst meta.ObjKey
	)
	for {
		rec, err := hold(ctx)
		if err != nil {
			return err
		}
		versioned := rec.Info.Versioned()
		if last != nil && (versioned != last.Info.Versioned() || rec.Info.Layout.Current.Gen != last.Info.Layout.Current.Gen) {
			params, idle = start, false
		}
		last = rec
		res, err := env.Buckets.ListObjects(ctx, rec, params)
		if err != nil {
			return err
		}
		if !versioned && slices.ContainsFunc(res.Entries, func(e ObjectEntry) bool { return e.Key.Instance != "" }) {
			now, herr := hold(ctx)
			if herr != nil {
				return herr
			}
			if now.Info.Versioned() {
				continue
			}
		}
		deleted, err := purgeEntries(ctx, env, rec, res.Entries)
		if err != nil && !versioned {
			if now, herr := hold(ctx); herr == nil && now.Info.Versioned() {
				continue
			}
		}
		if err != nil {
			return err
		}
		if !res.Truncated {
			return nil
		}
		if !versioned {
			params.Marker, params.MarkerInstance = res.NextMarker, res.NextMarkerInstance
			continue
		}
		var first meta.ObjKey
		if len(res.Entries) > 0 {
			first = res.Entries[0].Key
		}
		if deleted == 0 && idle && first == idleFirst {
			idle = false
			params.Marker, params.MarkerInstance, params.RelistMarker = first.Name, "", false
			continue
		}
		idle, idleFirst = deleted == 0, first
		params.Marker, params.MarkerInstance, params.RelistMarker = res.NextMarker, "", true
	}
}

// refuseForeignPurge answers PermanentRedirect for a bucket of another
// zonegroup, as RGWZoneGroup::equals tells it, before a purge deletes
// anything. radosgw's remove neither lists nor deletes such a bucket's
// objects, which it leaves to the zonegroup that owns them, and removes the
// bucket
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L366-L369 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L383-L386 at v20.2.4);
// rgw-go knows no other zonegroup to leave them to, and the RADOS store
// refuses the removal (docs/differences.md).
func refuseForeignPurge(env *Env, rec *BucketRecord) error {
	if env.Zone.ZoneGroup().Equals(rec.Info.Zonegroup) {
		return nil
	}
	return fmt.Errorf("%w: bucket %s belongs to zonegroup %q", ErrPermanentRedirect, rec.Info.Bucket.Name, rec.Info.Zonegroup)
}
