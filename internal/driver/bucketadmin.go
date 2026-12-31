package driver

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"

	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The admin bucket ops' storage steps are RGWBucketAdminOp's and
// RGWBucketCtl's (driver/rados/rgw_bucket.cc) and RadosBucket's
// (driver/rados/rgw_sal_rados.cc). Each fact a v19.2.6 link cites holds at
// v20.2.4 too.

// categoryName is to_string(RGWObjCategory)
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.cc#L133-L143 at v19.2.6
// and v20.2.4).
func categoryName(c uint8) string {
	switch c {
	case rgwcls.CategoryNone:
		return "rgw.none"
	case rgwcls.CategoryMain:
		return "rgw.main"
	case rgwcls.CategoryShadow:
		return "rgw.shadow"
	case rgwcls.CategoryMultiMeta:
		return "rgw.multimeta"
	case rgwcls.CategoryCloudTiered:
		return "rgw.cloudtiered"
	}
	return "unknown"
}

// shardString is BucketIndexShardsManager::to_string (cls/rgw/cls_rgw_client.h
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_client.h#L190-L207 at v19.2.6
// and v20.2.4): "<shard>#<value>" for shards 0 on, joined by ",".
func shardString(values []string) string {
	items := make([]string, len(values))
	for i, v := range values {
		items[i] = strconv.Itoa(i) + "#" + v
	}
	return strings.Join(items, ",")
}

// IndexStats implements op.BucketAdminStore as RGWRados::get_bucket_stats
// over every shard
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L8872-L8914 at v19.2.6):
// each header's categories summed as accumulate_raw_stats sums them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5464-L5479),
// and the headers' versions, master versions and max markers in shard
// order. An unsharded index is its one header at shard 0.
// Categories radosgw keys apart but names alike, every value past
// CloudTiered, are summed under "unknown". An indexless bucket has no
// headers to read.
func (s *Store) IndexStats(ctx context.Context, rec *op.BucketRecord) (op.BucketIndexStats, error) {
	st := op.BucketIndexStats{Categories: map[string]op.CategoryStats{}}
	if rec.Info.Layout.Current.Layout.Type != meta.IndexNormal {
		return st, nil
	}
	headers, err := s.readShardHeaders(ctx, &rec.Info)
	if err != nil {
		return op.BucketIndexStats{}, readErr(err)
	}
	vers, masters, markers := make([]string, len(headers)), make([]string, len(headers)), make([]string, len(headers))
	for i, h := range headers {
		accumulateStats(st.Categories, h)
		vers[i] = strconv.FormatUint(h.Ver, 10)
		masters[i] = strconv.FormatUint(h.MasterVer, 10)
		markers[i] = h.MaxMarker
	}
	st.Ver, st.MasterVer, st.MaxMarker = shardString(vers), shardString(masters), shardString(markers)
	return st, nil
}

// accumulateStats is accumulate_raw_stats
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5464-L5479 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6196-L6211 at v20.2.4):
// h's categories added into cats.
func accumulateStats(cats map[string]op.CategoryStats, h rgwcls.DirHeader) {
	for c, hs := range h.Stats {
		name := categoryName(c)
		cs := cats[name]
		cs.Size += hs.TotalSize
		cs.SizeRounded += hs.TotalSizeRounded
		cs.SizeUtilized += hs.ActualSize
		cs.NumObjects += hs.NumEntries
		cats[name] = cs
	}
}

// eachShard runs fn on every shard object of rec's current index
// generation, at most rgw_bucket_index_max_aio at once, as radosgw's
// CLSRGWConcurrentIO does (cls_rgw_client.cc at v19.2.6; shard_io's
// async_reads and async_writes at v20.2.4). radosgw opens the index without
// looking at its layout, so an indexless bucket's calls go to the
// ".dir.<id>" object it never created.
func (s *Store) eachShard(ctx context.Context, rec *op.BucketRecord, fn func(ctx context.Context, pool radosclient.Pool, i int, oid string) error) error {
	pool, oids, err := s.indexShards(ctx, rec)
	if err != nil {
		return err
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(max(s.opts.bucketIndexMaxAIO, 1))
	for i, oid := range oids {
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			return fn(gctx, pool, i, oid)
		})
	}
	return g.Wait()
}

// CheckIndex implements op.BucketAdminStore as RGWRados::bucket_check_index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5481-L5514 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6213-L6237
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L851-L882 at v20.2.4):
// one bucket_check_index on every shard, both headers each returns summed
// per category. A shard the OSD
// does not find is radosgw's -ENOENT, NoSuchKey, and a reply that does not
// decode its -EIO.
func (s *Store) CheckIndex(ctx context.Context, rec *op.BucketRecord) (existing, calculated map[string]op.CategoryStats, err error) {
	rets := make([]rgwcls.CheckIndexRet, len(shardOIDs(&rec.Info, rec.Info.Layout.Current)))
	err = s.eachShard(ctx, rec, func(ctx context.Context, pool radosclient.Pool, i int, oid string) error {
		rop := radosclient.NewReadOp()
		res := rgwcls.BucketCheckIndex(rop, s.release)
		if _, rerr := pool.Read(ctx, oid, rop, radosclient.OpFlagNone); rerr != nil {
			return fmt.Errorf("checking index shard %s: %w", oid, op.FromRADOS(rerr, op.ScopeObject))
		}
		ret, derr := res.Result()
		if derr != nil {
			return fmt.Errorf("%w: checking index shard %s: %w", op.ErrUnknown, oid, derr)
		}
		rets[i] = ret
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	existing, calculated = map[string]op.CategoryStats{}, map[string]op.CategoryStats{}
	for _, r := range rets {
		accumulateStats(existing, r.ExistingHeader)
		accumulateStats(calculated, r.CalculatedHeader)
	}
	return existing, calculated, nil
}

// RebuildIndex implements op.BucketAdminStore as
// RGWRados::bucket_rebuild_index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5516-L5527 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L894-L925 at v20.2.4):
// one bucket_rebuild_index on every shard, which writes the header its
// entries make in place of the stored one.
func (s *Store) RebuildIndex(ctx context.Context, rec *op.BucketRecord) error {
	return s.eachShard(ctx, rec, func(ctx context.Context, pool radosclient.Pool, _ int, oid string) error {
		wop := radosclient.NewWriteOp()
		rgwcls.BucketRebuildIndex(wop)
		if _, err := pool.Write(ctx, oid, wop, radosclient.OpFlagNone); err != nil {
			return fmt.Errorf("rebuilding index shard %s: %w", oid, op.FromRADOS(err, op.ScopeObject))
		}
		return nil
	})
}

// RemoveIndexEntries implements op.BucketAdminStore as
// RGWRados::remove_objs_from_index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L10247-L10321 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L11171-L11245 at v20.2.4),
// which removes the omap keys directly, without cls_rgw, so the shard
// headers keep counting what it removes. An indexless layout is EINVAL.
// Each key goes to the shard bucket_shard_index names
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_bi_rados.h#L109-L122 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.h#L110-L123 at v20.2.4):
// by the object name for a multipart entry, the name with its last two
// "."-components removed as RGWMPObj::from_meta splits it, and the empty
// key when it cannot; by the name itself otherwise. The key removed is
// rgw_obj_key(name, instance, ns).get_oid(); the shard's keys go in one
// omap_rm_keys, in order, the shards one after another.
func (s *Store) RemoveIndexEntries(ctx context.Context, rec *op.BucketRecord, keys []meta.ObjKey) error {
	gen := rec.Info.Layout.Current
	if gen.Layout.Type == meta.IndexIndexless {
		return op.ErrInvalidArgument
	}
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return err
	}
	if rec.Info.Bucket.ID == "" {
		return fmt.Errorf("%w: bucket %s has no bucket id", op.ErrUnknown, rec.Info.Bucket.Name)
	}
	byShard := map[uint32][]string{}
	for _, k := range keys {
		hashKey := k.Name
		if k.NS == meta.NSMultipart {
			hashKey, _, _ = meta.ParseMultipartMeta(k.Name)
		}
		shard, _ := meta.IndexShard(hashKey, gen.Layout.Normal.NumShards)
		byShard[shard] = append(byShard[shard], k.OID())
	}
	for _, shard := range slices.Sorted(maps.Keys(byShard)) {
		if err := ctx.Err(); err != nil {
			return err
		}
		oid := rec.Info.IndexShardOID(gen, shard)
		names := slices.Compact(slices.Sorted(slices.Values(byShard[shard])))
		wop := radosclient.NewWriteOp()
		wop.OmapRmKeys(names)
		if _, err := pool.Write(ctx, oid, wop, radosclient.OpFlagNone); err != nil {
			return fmt.Errorf("removing %d entries from index shard %s: %w", len(names), oid, op.FromRADOS(err, op.ScopeObject))
		}
	}
	return nil
}

// ownerOf is the owner an ACL's owner id names, nothing for an empty id.
func ownerOf(id string) (meta.Owner, bool) {
	if id == "" {
		return meta.Owner{}, false
	}
	return meta.ParseOwner(id), true
}

// ChangeBucketOwner implements op.BucketAdminStore as RGWBucketAdminOp::link's
// storage steps
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1093-L1184;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1244-L1335).
// A bucket without an ACL is radosgw's EINVAL, and one whose ACL does not
// decode its -EIO, UnknownError. Before anything is written, the entry point
// of the name the bucket ends under is read: one naming another bucket is
// BucketAlreadyExists, whether the link renames the bucket or loaded it by
// its id, where radosgw overwrites it (docs/ceph-upstream-bugs.md, "radosgw's
// bucket link overwrites the entry point of the bucket it renames onto" and
// "radosgw's bucket link by bucket id takes the name from the live bucket").
//
// Without a rename the writes are radosgw's, but for their order: owner's list
// is linked first, then the instance is written, with a default ACL for owner
// and owner in it, under the version rec holds, then the entry point naming
// owner, under the version read, or created when there was none, and the former
// owners' list entries for the bucket are removed last. So whoever a record
// names has the bucket in their list wherever a link stops, which is what a
// removal of that user goes by (refuseHeld). From the first write on the link
// runs whether or not its client waits. radosgw
// removes the list entry before the instance
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1117-L1159 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1268-L1310 at v20.2.4).
// The instance's write is what a link and a removal's claim contend for
// (claimRemoval), each under the version it read, so a link the claim beat has
// changed no record and takes its list entry back, and a bucket already claimed
// is refused with ConcurrentModification until the claim is dead
// (refuseClaimed). The entry point names the old owner until it is written, and
// carries the former owners from then until their lists let the bucket go
// (formerOwnersAttr), so the retry of a link that stopped finds whom to take it
// from. A failed entry point write leaves the owner's list as it is, where
// do_link_bucket's done_err unlinks it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L3397-L3401):
// the instance names the owner by then.
//
// A rename runs renameBucket. A bucket an unfinished rename marks
// (op.RenameIntentAttr) is refused with ConcurrentModification unless the
// link is that rename's retry, which completes it. When the user it was for is
// gone, the same rename for any other owner completes it. So is one a name that is
// neither the link's old nor its new one loads (refuseSecondName), as after a
// rename of radosgw's that stopped midway, whose retry takes both names. Each
// refusal says why and what to do (refuseLink).
func (s *Store) ChangeBucketOwner(ctx context.Context, rec *op.BucketRecord, owner meta.Owner, displayName string, newName *meta.BucketID) error {
	return s.changeBucketOwner(ctx, rec, owner, displayName, newName, nil)
}

// changeBucketOwner is ChangeBucketOwner, under the note held when a pass carries
// a change on (settleChange).
func (s *Store) changeBucketOwner(ctx context.Context, rec *op.BucketRecord, owner meta.Owner, displayName string, newName *meta.BucketID, held *changeNote) error {
	raw, ok := rec.Attrs[meta.AttrACL]
	if !ok {
		return op.ErrInvalidArgument
	}
	d := denc.NewDecoder(raw)
	pol := acl.DecodePolicy(d)
	if d.Err() != nil {
		return op.ErrUnknown
	}
	src := rec.Info.Bucket
	dst := src
	if newName != nil {
		dst.Tenant, dst.Name = newName.Tenant, newName.Name
	}
	intent, live, err := s.liveRename(ctx, rec)
	if err != nil {
		return err
	}
	var orphaned string
	if live {
		if intent.DstTenant != dst.Tenant || intent.DstName != dst.Name {
			return refuseBegun(ctx, rename{src: src, dst: dst}, intent)
		}
		if intent.Owner != owner.String() {
			// A pass finishes a rename for whom its bucket was given to since (finishRename).
			if gone, gerr := s.ownerGone(ctx, intent.Owner); gerr != nil {
				return gerr
			} else if !gone && held == nil {
				return refuseBegun(ctx, rename{src: src, dst: dst}, intent)
			}
			orphaned = intent.Owner
			intent.From = append(slices.Clone(intent.From), orphaned)
		}
		src.Tenant, src.Name = intent.SrcTenant, intent.SrcName
	}
	if cerr := s.refuseRemoval(ctx, rename{src: src, dst: dst}, rec); cerr != nil {
		return cerr
	}
	other := dst
	if rec.Info.Bucket.Tenant == dst.Tenant && rec.Info.Bucket.Name == dst.Name {
		other = src
	}
	switch third, nerr := s.secondName(ctx, rec.Info.Bucket, other); {
	case nerr != nil:
		return refuseLink(ctx, rename{src: src, dst: dst}, "it cannot be told whether another name loads the bucket: link again once the zone's bucket metadata can be read", nerr)
	case third != nil:
		return refuseLink(ctx, rename{src: src, dst: dst}, fmt.Sprintf("the name %s loads the bucket too, as after a rename that stopped: "+
			"finish that rename first, by a link of its old name with its new one as new-bucket-name, then link the name that is left", nameOf(*third)), op.ErrNamedElsewhere)
	}
	if src.Tenant != dst.Tenant || src.Name != dst.Name {
		from := intent.From
		if !live {
			named, nerr := s.namedOwners(ctx, src)
			if nerr != nil {
				return nerr
			}
			from = append(previousOwners(rec, pol), named...)
			slices.Sort(from)
			from = slices.Compact(from)
		}
		return s.renameBucket(ctx, rec, pol, rename{
			src: src, dst: dst, owner: owner, displayName: displayName, retry: live, orphaned: orphaned, held: held,
			intent: op.RenameIntent{SrcTenant: src.Tenant, SrcName: src.Name, DstTenant: dst.Tenant, DstName: dst.Name, Owner: owner.String(), From: from},
		})
	}

	named, epv, exclusive, err := s.claimName(ctx, src)
	if err != nil {
		return err
	}
	from := previousOwners(rec, pol)
	if named != nil {
		from = append(from, named.ep.Owner.String())
		from = append(from, formerOwners(named.attrs)...)
	}
	from = movedFrom(from, owner)
	ctx = context.WithoutCancel(ctx)
	note, err := s.noteChange(ctx, listChange{Owner: owner.String(), Name: src.EntryPointOID(), ID: src.ID, Moved: true, From: from}, held)
	if err != nil {
		return err
	}
	defer note.left(ctx)
	entry, err := s.enterOwner(ctx, owner, src, rec.Info.CreationTime.Time, false, exclusive)
	if err != nil {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	lists, err := s.ownerLists(ctx, from, src)
	if err != nil {
		return err
	}
	cur := withOwner(rec, owner, displayName, nil, s.release)
	delete(cur.Attrs, op.RenameIntentAttr)
	if err := s.PutBucketInfo(ctx, &cur); err != nil {
		if (errors.Is(err, op.ErrConcurrentModification) || errors.Is(err, op.ErrNoSuchBucket)) && s.leaveOwner(ctx, entry) {
			note.done(ctx)
		}
		return err
	}
	ep := meta.NewBucketEntryPoint()
	ep.Bucket, ep.Owner, ep.CreationTime, ep.Linked = src, owner, cur.Info.CreationTime, true
	if err := s.writeEntryPoint(ctx, ep, formerOwnersAttrs(from), exclusive, s.sysobj.now(), epv); err != nil {
		if errors.Is(err, op.ErrBucketAlreadyExists) {
			// A bucket created meanwhile has the name.
			s.leaveOwner(ctx, entry)
		}
		return err
	}
	cur.EntryPoint, cur.EPVersion = ep, epv.read
	if exclusive {
		// While the bucket had no name, an operator's unlink of one that is gone
		// may have taken the entry (UnlinkGoneBucket). None does from here on.
		if _, err := s.enterOwner(ctx, owner, src, cur.Info.CreationTime.Time, false, false); err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
	}
	if err := s.unlinkBefore(ctx, lists, from, src); err != nil {
		return err
	}
	if len(from) > 0 {
		err := s.sysobj.setAttrs(ctx, s.epObj(src.Tenant, src.Name), nil, []string{formerOwnersAttr}, false, epv)
		if err != nil && !radosclient.ReplyVersion(err) {
			return mapBucketErr(err)
		}
		cur.EPVersion = epv.read
	}
	*rec = cur
	if err := s.suspendMoved(ctx, owner, rec); err != nil {
		return err
	}
	note.done(ctx)
	return nil
}

// formerOwnersAttr is the xattr a link writes the entry point with, and removes
// again once the lists of the owners it names no longer have the bucket. One
// left tells the link's retry of a list that may still have it. It is a JSON
// list of owners. radosgw neither writes nor reads it.
const formerOwnersAttr = meta.AttrPrefix + "rgw-go-former-owners"

// formerOwnersAttrs are the xattrs of an entry point whose bucket was taken from
// owners, none without any.
func formerOwnersAttrs(owners []string) map[string][]byte {
	if len(owners) == 0 {
		return nil
	}
	b, err := json.Marshal(owners)
	if err != nil { // a list of strings always encodes
		panic(err)
	}
	return map[string][]byte{formerOwnersAttr: b}
}

// formerOwners are the owners attrs, an entry point's, names, none when it does
// not decode.
func formerOwners(attrs map[string][]byte) []string {
	var owners []string
	if json.Unmarshal(attrs[formerOwnersAttr], &owners) != nil {
		return nil
	}
	return owners
}

// ownerGone reports whether owner, as a rename's record names it, is a user who
// is gone.
func (s *Store) ownerGone(ctx context.Context, owner string) (bool, error) {
	o := meta.ParseOwner(owner)
	if o.User == nil {
		return false, nil
	}
	_, err := s.GetUserUncached(ctx, *o.User)
	if errors.Is(err, op.ErrNoSuchUser) {
		return true, nil
	}
	return false, err
}

// liveRename is the rename rec's instance records and whether it is live:
// the new name has no entry point, or one naming the bucket. One naming
// another bucket means the rename lost the name, and its record is void. The
// entry point is read past the metadata cache, as a purge follows a record
// found void.
func (s *Store) liveRename(ctx context.Context, rec *op.BucketRecord) (op.RenameIntent, bool, error) {
	i, ok := op.DecodeRenameIntent(rec.Attrs)
	if !ok {
		return op.RenameIntent{}, false, nil
	}
	e, err := s.readEntryPointFrom(ctx, i.DstTenant, i.DstName, true)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		return i, true, nil
	case err != nil:
		return op.RenameIntent{}, false, err
	}
	return i, e.ep.Bucket.ID == rec.Info.Bucket.ID, nil
}

// refuseClaimed is ConcurrentModification for b, whose instance carries attrs,
// while a removal's claim on it is not dead (op.RemovalClaimDead). A caller it
// lets past a dead claim takes the bucket over: its first write of the instance
// is guarded by the version read and carries no claim.
func (s *Store) refuseClaimed(b meta.BucketID, attrs map[string][]byte) error {
	if claim, removing := attrs[op.RemovingAttr]; removing && !op.RemovalClaimDead(claim, s.sysobj.now()) {
		return fmt.Errorf("bucket %s is being removed: %w", b.Name, op.ErrConcurrentModification)
	}
	return nil
}

// claimName reads the entry point of b's name, past the metadata cache, as
// its write comes after others: one naming another bucket is
// BucketAlreadyExists; one naming b, which it answers, is written under the
// version read, and a missing one is created exclusively.
func (s *Store) claimName(ctx context.Context, b meta.BucketID) (e *entryPoint, epv *objv, exclusive bool, err error) {
	e, err = s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		return nil, &objv{write: newWriteVersion()}, true, nil
	case err != nil:
		return nil, nil, false, err
	case e.ep.Bucket.ID != b.ID:
		return nil, nil, false, op.ErrBucketAlreadyExists
	}
	return e, &objv{read: e.v.read}, false, nil
}

// previousOwners are the owners a rename takes the bucket from: the
// instance's, and the ACL's when it differs.
func previousOwners(rec *op.BucketRecord, pol acl.Policy) []string {
	from := []string{rec.Info.Owner.String()}
	if o, ok := ownerOf(pol.Owner.ID); ok && o.String() != rec.Info.Owner.String() {
		from = append(from, o.String())
	}
	return from
}

// namedOwners are the owners b's entry point, read past the metadata cache,
// names, its own and the former ones of a link that stopped, whom only it may
// tell of. None without one of b's.
func (s *Store) namedOwners(ctx context.Context, b meta.BucketID) ([]string, error) {
	e, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	if errors.Is(err, op.ErrNoSuchBucket) || err == nil && e.ep.Bucket.ID != b.ID {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return append(formerOwners(e.attrs), e.ep.Owner.String()), nil
}

// unlinkOwners removes, under name b, the list entries naming the bucket of each
// of the owners, one without an id among them (unvouch), but one a record of the
// name still vouches for (dropEntry), and returns a failure.
// radosgw removes the ACL owner's entry by name and logs a failure
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1118-L1122).
func (s *Store) unlinkOwners(ctx context.Context, owners []string, b meta.BucketID) error {
	for _, o := range owners {
		if err := s.dropEntry(ctx, meta.ParseOwner(o), b, nil); err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
	}
	return nil
}

// withOwner is rec with owner in its instance and no removal's claim, the caller
// having found it dead (refuseClaimed). Its ACL is kept when that names owner as
// its owner, whomever else it grants, and else, or when kept does not decode, a
// default one for owner: the owner of an ACL left from another user keeps every
// right to the bucket that its grant gives.
func withOwner(rec *op.BucketRecord, owner meta.Owner, displayName string, kept []byte, rel denc.Release) op.BucketRecord {
	if !ownACL(kept, owner) {
		e := denc.NewEncoder()
		acl.DefaultPolicy(owner, displayName).Encode(e, rel)
		kept = e.Bytes()
	}
	cur := *rec
	cur.Attrs = maps.Clone(rec.Attrs)
	if cur.Attrs == nil {
		cur.Attrs = map[string][]byte{}
	}
	cur.Attrs[meta.AttrACL] = kept
	delete(cur.Attrs, op.RemovingAttr)
	cur.Info.Owner = owner
	return cur
}

// ownACL reports whether the ACL raw names owner as its owner.
func ownACL(raw []byte, owner meta.Owner) bool {
	d := denc.NewDecoder(raw)
	pol := acl.DecodePolicy(d)
	return d.Err() == nil && pol.Owner.ID == owner.String()
}

// renameBucket moves the bucket rec holds, its instance under src or dst,
// from src to dst under owner, as r describes it, each step done again or
// found done by a retry:
//  1. the entry point of dst is read: one naming another bucket is
//     BucketAlreadyExists; then the instances under src and dst are read
//     past the cache, rec, one of them, refused when RADOS holds another
//     version (readCopies), and one of the two is taken, or the rename is
//     refused, before anything is written (reconcile);
//  2. the entry point of dst is created naming the bucket, or rewritten
//     under the version step 1 read, which secures the name before the
//     bucket changes: a rename that loses the name to a bucket created
//     since step 1 has written nothing. It carries the rename's record
//     too, so RemoveDanglingEntryPoint knows the rename that reserved it;
//  3. the instance under src, while there is one, gets owner, a default
//     ACL, or on a retry the ACL of owner's it holds, and the rename's record
//     (op.RenameIntentAttr), under the version read: a rename that loses
//     this write to a removal's claim, to RemoveDanglingEntryPoint's
//     rewrite or to a write made through src since has changed nothing of
//     the bucket;
//  4. the instance under dst is written the same, under the version read,
//     or created when there was none (writeCopy);
//  5. owner's entry for dst gets the bucket's id, and the lists of those who
//     had dst lose it (unlinkHolders);
//  6. the entry point of src is read, and the instance under src removed
//     under the version step 3 wrote, step 4 done again from it while
//     another write has changed it since (dropSource);
//  7. that entry point is removed while it names the bucket, under the
//     version step 6 read;
//  8. the list entries naming the bucket under src go, those of the owners
//     the record names it was taken from and of its current owners (from),
//     and of the one its entry point named;
//  9. the record is removed from the instance under dst.
//
// Owner's list names dst before step 2 does, and those of the former owners
// name src until step 8, so whoever a record names has the bucket in their list
// wherever the rename stops (refuseHeld). Owner's entry carries no id until step
// 5 (enterOwner): it would vouch for dst while src loads the bucket too. A
// removal of owner that read the list before the entry was in it looks at a dst
// without an entry point, and finds nothing there to make step 2 fail by, so
// step 2 is followed by a look for such a removal (keepOwner), and undone when
// owner is gone. From step 2 on the rename runs whether or not its client waits.
//
// A rename that keeps the instance it found under dst (copies.keep) runs
// keepCopy in place of steps 2 to 8.
//
// Each record the rename writes onto an instance holds the versions its
// attempt leaves on both instances (op.RenameLeft), which the next retry
// compares (recorded).
//
// Before step 2 the bucket's metadata claim is moved to dst, keeping src
// as its old name, and after step 9 the old name is dropped from it
// (moveClaim and settleClaim, bucketclaim.go), so the metadata sections
// answer for the bucket under either name while the rename runs.
//
// Every instance carrying the bucket's id gets the new owner before a
// second one exists, and each is named by an entry point naming the id
// while it exists, so no two owners reach the bucket's data, and radosgw's
// stale-instance cleanup, which purges the index of an instance its name
// no longer loads (docs/ceph-upstream-bugs.md, "radosgw's stale-instance
// cleanup purges a live bucket's index"), never meets one. radosgw writes
// the instance under dst before its entry point, writes the new owner into
// that instance alone, and removes the old entry point before the old
// instance, so a failure leaves the old name to the old owner and an
// instance only the retry removes (docs/ceph-upstream-bugs.md, "radosgw's
// failed bucket rename leaves the old name to the old owner").
func (s *Store) renameBucket(ctx context.Context, rec *op.BucketRecord, pol acl.Policy, r rename) error {
	named, epv, exclusive, err := s.claimName(ctx, r.dst)
	if err != nil {
		return err
	}
	r.named = named
	return s.moveBucket(ctx, rec, pol, r, epv, exclusive)
}

// rename is one rename of a bucket: from src to dst for owner, as intent
// records it, and whether it is the retry of an unfinished one.
type rename struct {
	src, dst    meta.BucketID
	intent      op.RenameIntent
	owner       meta.Owner
	displayName string
	retry       bool
	// orphaned is the owner the rename was for that r completes for another, as
	// that user is gone, empty for none.
	orphaned string
	// held is the note of the pass that carries r on, nil for none.
	held *changeNote
	// named is dst's entry point as step 1 read it, nil for none.
	named *entryPoint
}

// from are the owners whose lists may name the bucket under src: those r takes it
// from, and that of old, src's instance, which radosgw may have given away since
// r began.
func (r rename) from(old *op.BucketRecord) []string {
	if old == nil {
		return r.intent.From
	}
	return append(slices.Clone(r.intent.From), old.Info.Owner.String())
}

// holders are the owners other than r's whose lists may name the bucket under
// dst: those dst's entry point, and prev, the instance under it, name, prev's ACL
// among them, and those an earlier attempt found there, whose record is on dst's
// entry point or on an instance. Each has dst no more once r has run.
func (r rename) holders(old, prev *op.BucketRecord) []string {
	var held []string
	recorded := func(attrs map[string][]byte) {
		if i, ok := op.DecodeRenameIntent(attrs); ok {
			held = append(held, i.Held...)
		}
	}
	if r.named != nil {
		held = append(held, r.named.ep.Owner.String())
		recorded(r.named.attrs)
	}
	if old != nil {
		recorded(old.Attrs)
	}
	if prev != nil {
		recorded(prev.Attrs)
		d := denc.NewDecoder(prev.Attrs[meta.AttrACL])
		pol := acl.DecodePolicy(d)
		if d.Err() != nil {
			pol = acl.Policy{}
		}
		held = append(held, previousOwners(prev, pol)...)
	}
	slices.Sort(held)
	return slices.DeleteFunc(slices.Compact(held), func(o string) bool { return o == r.owner.String() })
}

// unlinkHolders takes the bucket under dst off the lists of the owners r's
// record holds (holders). It runs once dst's instance and entry point are r's
// owner's, so a rename refused or stopped before then leaves dst in the list of
// the user who has it, and one stopped after finds them in its record.
func (s *Store) unlinkHolders(ctx context.Context, r rename) error {
	for _, o := range r.intent.Held {
		if err := s.unlinkInstance(ctx, meta.ParseOwner(o), r.dst); err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
	}
	return nil
}

// moveBucket is renameBucket past the entry point read of step 1, which
// read dst's entry point version into epv, or found none, exclusive.
func (s *Store) moveBucket(ctx context.Context, rec *op.BucketRecord, pol acl.Policy, r rename, epv *objv, exclusive bool) error {
	old, prev, rerr := s.readCopies(ctx, rec, r)
	if rerr != nil {
		return rerr
	}
	if r.held != nil {
		other := prev
		if rec == prev {
			other = old
		}
		if now := versionOf(other); (now == nil) != (r.held.other == nil) || now != nil && *now != *r.held.other {
			return fmt.Errorf("bucket %s changed since a pass read it: %w", nameOf(r.src), op.ErrConcurrentModification)
		}
	}
	c, rerr := s.reconcile(ctx, r, old, prev)
	if rerr != nil {
		return rerr
	}
	r.intent.Held = r.holders(old, prev)
	cur := withOwner(c.content, r.owner, r.displayName, c.acl, s.release)
	cur.Attrs[op.RenameIntentAttr] = r.intent.Encode()

	ctx = context.WithoutCancel(ctx)
	from := append(append(r.from(old), previousOwners(rec, pol)...), r.intent.Held...)
	note, err := s.noteChange(ctx, listChange{
		Owner: r.owner.String(), Name: r.dst.EntryPointOID(), ID: r.dst.ID,
		Moved: true, Old: r.src.EntryPointOID(), From: movedFrom(from, r.owner),
	}, r.held)
	if err != nil {
		return err
	}
	defer note.left(ctx)
	if c.keep {
		err = s.keepCopy(ctx, &cur, rec, old, prev, pol, r, epv, exclusive)
	} else {
		err = s.moveCopies(ctx, &cur, rec, old, prev, pol, r, c.found, epv, exclusive)
	}
	if err == nil {
		delete(cur.Attrs, op.RenameIntentAttr)
		err = s.PutBucketInfo(ctx, &cur)
	}
	if errors.Is(err, errNothingMoved) {
		note.done(ctx)
	}
	if !r.retry && prev != nil && errors.Is(err, op.ErrConcurrentModification) {
		return refuseLink(ctx, r, fmt.Sprintf("bucket %s was changed, or its removal begun, by one of its names while the link ran: link again", nameOf(r.src)), err)
	}
	if err != nil {
		return err
	}
	s.settleClaim(ctx, r.dst)
	s.moveLCEntry(ctx, &cur, r.src)
	*rec = cur
	if err := s.suspendMoved(ctx, r.owner, rec); err != nil {
		return err
	}
	note.done(ctx)
	return nil
}

// errNothingMoved marks the failure of a rename that has taken back what it
// wrote, so that nothing is left to settle.
var errNothingMoved = errors.New("the rename changed nothing")

// moveCopies is renameBucket's steps 2 to 8. The claim of dst's entry point
// records found (copies.found).
func (s *Store) moveCopies(ctx context.Context, cur, rec, old, prev *op.BucketRecord, pol acl.Policy, r rename, found *op.RenameLeft, epv *objv, exclusive bool) error {
	if err := s.moveClaim(ctx, r.src, r.dst); err != nil {
		return err
	}
	ep := meta.NewBucketEntryPoint()
	ep.Bucket, ep.Owner, ep.CreationTime, ep.Linked = r.dst, r.owner, cur.Info.CreationTime, true
	claim := r.intent
	claim.Left = found
	attrs := map[string][]byte{op.RenameIntentAttr: claim.Encode()}
	entry, err := s.enterOwner(ctx, r.owner, r.dst, cur.Info.CreationTime.Time, true, exclusive)
	if err != nil {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	if err = s.writeEntryPoint(ctx, ep, attrs, exclusive, s.sysobj.now(), epv); err != nil {
		if (errors.Is(err, op.ErrConcurrentModification) || errors.Is(err, op.ErrBucketAlreadyExists)) && s.leaveOwner(ctx, entry) {
			return fmt.Errorf("%w: %w", errNothingMoved, err)
		}
		return err
	}
	// Until the entry point is there nothing vouches for the entry. It is written
	// again under it, so that dst is in the list before anybody can use it there.
	if _, err = s.enterOwner(ctx, r.owner, r.dst, cur.Info.CreationTime.Time, true, false); err != nil {
		if exclusive && errors.Is(err, op.ErrNoSuchUser) {
			if rerr := s.removeEntryPoint(ctx, r.dst.Tenant, r.dst.Name, epv); rerr != nil {
				logChange(ctx, slog.LevelWarn, "leaving the entry point of a rename whose user is gone", slog.String("bucket", nameOf(r.dst)), slog.Any("error", rerr))
			} else {
				s.leaveOwner(ctx, entry)
			}
		}
		return op.FromRADOS(err, op.ScopeBucket)
	}
	cur.EntryPoint, cur.EPVersion = ep, epv.read
	srcv, err := s.markSource(ctx, cur, old, prev, r)
	if err != nil {
		if errors.Is(err, op.ErrConcurrentModification) {
			// Whoever took this rename for one that stopped may have taken the entry
			// point back before the entry was written again (settleChange).
			s.leaveOwner(ctx, entry)
		}
		return err
	}

	cur.Info.Bucket = r.dst
	err = s.writeCopy(ctx, cur, prev, srcv, r.intent)
	if err != nil {
		return err
	}
	if err = s.linkBucket(ctx, r.owner, r.dst, cur.Info.CreationTime.Time); err != nil {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	err = s.unlinkHolders(ctx, r)
	if err != nil {
		return err
	}
	from := append(r.from(old), previousOwners(rec, pol)...)
	last, err := s.removeSource(ctx, cur, r, srcv, false)
	if err != nil {
		return err
	}
	return s.unlinkSource(ctx, r, append(from, last...))
}

// unlinkSource is renameBucket's step 8: owners' list entries for src go. A list
// has one entry of a name, whichever tenant it is in, so that of the rename's
// owner stays when only the tenant changed.
func (s *Store) unlinkSource(ctx context.Context, r rename, owners []string) error {
	slices.Sort(owners)
	return s.unlinkOwners(ctx, slices.DeleteFunc(slices.Compact(owners), func(o string) bool {
		return r.src.Name == r.dst.Name && o == r.owner.String()
	}), r.src)
}

// keepCopy finishes a rename that keeps prev, dst's instance, whose content cur
// is, and only removes old, src's:
//  1. owner's list names dst, and the list entries naming the bucket under src
//     lose its id (unvouch), and then old is read again. An entry with the id
//     vouches for the bucket to the removal of an empty one, which deletes the
//     index both names have (refuseOtherNames) and which claims the instance
//     before it reads the list. So either that removal finds no such entry, and
//     then dst, or its claim is found here;
//  2. the record goes onto prev, with the owner and the ACL of cur, and then
//     dst's entry point is written, naming the owner, under the version step 1 of
//     renameBucket read. The record refuses an unlink, a chown and a removal that
//     begin after it, and the entry point's write fails one that read it before.
//     The lists of those who had dst lose it then (unlinkHolders);
//  3. old is removed under the version compared, and src's entry point then: a
//     write made through src that beats this fails the rename. Until then old is
//     as it was found, never written with dst's index layout, so a link that
//     stopped finds the two layouts apart again and settles them afresh
//     (reconcile), whichever name was resharded in between;
//  4. owner's entry for dst gets the bucket's id. That comes after src has gone,
//     as the entry of a bucket moved to another tenant of the same owner under
//     one name vouches for src too. Then the entries for src go.
//
// Each write that loses to another writer's is ConcurrentModification.
func (s *Store) keepCopy(ctx context.Context, cur, rec, old, prev *op.BucketRecord, pol acl.Policy, r rename, epv *objv, exclusive bool) error {
	if err := s.moveClaim(ctx, r.src, r.dst); err != nil {
		return err
	}
	entry, err := s.enterOwner(ctx, r.owner, r.dst, cur.Info.CreationTime.Time, r.named != nil, false)
	if err != nil {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	from := append(r.from(old), previousOwners(rec, pol)...)
	for _, o := range from {
		if err = s.unvouch(ctx, meta.ParseOwner(o), r.src); err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
	}
	now, err := s.rereadInstance(ctx, r.src)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket) || err == nil && now.Version != old.Version:
		return fmt.Errorf("%w: bucket instance %s changed since the rename read it", op.ErrConcurrentModification, r.src.InstanceOID())
	case err != nil:
		return err
	}
	cur.Info.Bucket = r.dst
	if err = s.writeCopy(ctx, cur, prev, old.Version, r.intent); err != nil {
		if errors.Is(err, op.ErrConcurrentModification) {
			s.leaveOwner(ctx, entry)
		}
		return err
	}
	ep, attrs := meta.NewBucketEntryPoint(), map[string][]byte(nil)
	ep.CreationTime = cur.Info.CreationTime
	if r.named != nil {
		ep, attrs = r.named.ep, r.named.attrs
	}
	ep.Bucket, ep.Owner, ep.Linked = r.dst, r.owner, true
	err = s.writeEntryPoint(ctx, ep, attrs, exclusive, s.sysobj.now(), epv)
	if err != nil {
		return err
	}
	cur.EntryPoint, cur.EPVersion = ep, epv.read
	err = s.unlinkHolders(ctx, r)
	if err != nil {
		return err
	}
	last, err := s.removeSource(ctx, cur, r, old.Version, true)
	if err != nil {
		return err
	}
	if err = s.linkBucket(ctx, r.owner, r.dst, cur.Info.CreationTime.Time); err != nil {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	return s.unlinkSource(ctx, r, append(from, last...))
}

// moveLCEntry files the lifecycle entry of cur, a renamed bucket carrying
// user.rgw.lc, under its new name, and removes the one under src, its old
// name, logging a failure of either: the rename is done by then. An entry's
// key holds the bucket's name, and radosgw's rename moves no entry, so the
// renamed bucket's rules stop running (docs/ceph-upstream-bugs.md,
// "radosgw's bucket rename leaves the renamed bucket out of the lifecycle
// index").
func (s *Store) moveLCEntry(ctx context.Context, cur *op.BucketRecord, src meta.BucketID) {
	if _, ok := cur.Attrs[op.AttrLC]; !ok {
		return
	}
	if err := s.SetEntry(ctx, cur); err != nil {
		slog.WarnContext(ctx, "could not file the renamed bucket's lifecycle entry", slog.String("bucket", cur.Info.Bucket.Name), slog.Any("error", err))
	}
	if err := s.RemoveEntry(ctx, &op.BucketRecord{Info: meta.BucketInfo{Bucket: src}}); err != nil {
		slog.WarnContext(ctx, "could not remove the renamed bucket's old lifecycle entry", slog.String("bucket", src.Name), slog.Any("error", err))
	}
}

// removeSource is renameBucket's steps 6 and 7: src's entry point read, past the
// metadata cache, which can lack it or name an owner it no longer has, the
// instance under src removed by dropSource, then that entry point removed while
// it named the bucket, under the version read. It answers the owners it found
// there whose lists may have src: the one the entry point names, whom a link
// that stopped before it wrote the entry point leaves named there alone, and
// dropSource's. With keep the instance under src is only removed, never copied
// onto cur.
func (s *Store) removeSource(ctx context.Context, cur *op.BucketRecord, r rename, srcv meta.ObjVersion, keep bool) (owners []string, err error) {
	src := r.src
	oldEP, err := s.readEntryPointFrom(ctx, src.Tenant, src.Name, true)
	if err != nil && !errors.Is(err, op.ErrNoSuchBucket) {
		return nil, err
	}
	if keep {
		err = s.removeInstance(ctx, src, &objv{read: srcv})
	} else {
		owners, err = s.dropSource(ctx, cur, r, srcv)
	}
	if err != nil {
		return nil, err
	}
	if oldEP == nil {
		return owners, nil
	}
	owners = append(owners, oldEP.ep.Owner.String())
	if oldEP.ep.Bucket.ID != src.ID {
		return owners, nil
	}
	rerr := s.removeEntryPoint(ctx, src.Tenant, src.Name, &objv{read: oldEP.v.read})
	if rerr != nil && !errors.Is(rerr, op.ErrNoSuchBucket) {
		return nil, rerr
	}
	return owners, nil
}

// dropSource removes the instance under src under srcv, the version
// markSource wrote. The old name loads that instance until it goes, so a
// bucket config write made through it since is acknowledged and fails the
// removal: the instance is then read again and written whole over cur, the
// instance under dst, under the version cur holds, with a record of the
// versions read and written, and its removal tried again under the version
// read. Only what a link of radosgw's to another user changed is not taken: the
// owner stays the rename's, and an ACL of another's is replaced (withOwner); a pass
// (finishRename) leaves such a bucket to the next, which takes the rename back. A write through the new name since this attempt last wrote cur
// fails that copy, and maxRemoveRetries lost removals fail the rename, both
// with ConcurrentModification and both instances left, each holding what
// was written through its name; the retry then refuses until both names
// hold the same configuration (reconcile). An instance already gone when it
// is read again counts as removed. It answers the owners the instances it copied
// named. radosgw removes the old instance
// unchecked
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1175-L1179 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1326-L1330 at v20.2.4),
// losing such a write (docs/ceph-upstream-bugs.md, "radosgw's bucket rename
// loses a bucket config write made through the old name").
func (s *Store) dropSource(ctx context.Context, cur *op.BucketRecord, r rename, srcv meta.ObjVersion) (owners []string, err error) {
	src := r.src
	for range maxRemoveRetries {
		err := s.removeInstance(ctx, src, &objv{read: srcv})
		if !errors.Is(err, op.ErrConcurrentModification) {
			return owners, err
		}
		old, err := s.rereadInstance(ctx, src)
		if errors.Is(err, op.ErrNoSuchBucket) {
			return owners, nil
		}
		if err != nil {
			return nil, err
		}
		if r.held != nil && old.Info.Owner.String() != r.owner.String() {
			return nil, fmt.Errorf("bucket %s was given to %s as a pass finished its rename: %w", nameOf(src), old.Info.Owner, op.ErrConcurrentModification)
		}
		next, own := *cur, withOwner(old, r.owner, r.displayName, old.Attrs[meta.AttrACL], s.release)
		next.Info, next.Attrs = own.Info, own.Attrs
		next.Info.Bucket = cur.Info.Bucket
		record(&next, r.intent, &old.Version, afterWrite(cur.Version))
		if err := s.PutBucketInfo(ctx, &next); err != nil {
			return nil, err
		}
		owners = append(owners, old.Info.Owner.String())
		*cur, srcv = next, old.Version
	}
	return nil, fmt.Errorf("%w: bucket instance %s kept changing as the rename removed it", op.ErrConcurrentModification, src.InstanceOID())
}

// markSource writes cur, the bucket's content with the rename's owner, ACL
// and record, into old, the instance under src, under the version old was
// read at, recording the version the mark leaves on old and the one prev,
// the instance read under dst, holds, and returns the version it wrote,
// none when no instance is left under src.
func (s *Store) markSource(ctx context.Context, cur, old, prev *op.BucketRecord, r rename) (meta.ObjVersion, error) {
	if old == nil {
		return meta.ObjVersion{}, nil
	}
	marked := *cur
	marked.Attrs = maps.Clone(cur.Attrs)
	marked.Info.Bucket = r.src
	marked.Version = old.Version
	record(&marked, r.intent, afterWrite(old.Version), versionOf(prev))
	if err := s.PutBucketInfo(ctx, &marked); err != nil {
		return meta.ObjVersion{}, err
	}
	return marked.Version, nil
}

// writeCopy writes cur, the bucket under dst, over prev, the instance read
// under dst, under the version prev was read at, or creates it when prev is
// nil, recording srcv, the version the mark left on the instance under src,
// none when there is none, and the version the write leaves: a write made
// through the new name since that read fails it rather than being
// overwritten, and so does an instance another attempt of the rename
// created since, where radosgw's exclusive write of the new instance takes
// that instance as its own
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_bucket_sobj.cc#L548-L557 at v19.2.6;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bucket_sobj.cc#L488-L497).
func (s *Store) writeCopy(ctx context.Context, cur, prev *op.BucketRecord, srcv meta.ObjVersion, intent op.RenameIntent) error {
	var oldv *meta.ObjVersion
	if srcv.Ver != 0 {
		oldv = &srcv
	}
	if prev != nil {
		cur.Version = prev.Version
		record(cur, intent, oldv, afterWrite(prev.Version))
		return s.PutBucketInfo(ctx, cur)
	}
	now := s.sysobj.now()
	v := &objv{write: newWriteVersion()}
	record(cur, intent, oldv, &v.write)
	_, err := s.sysobj.write(ctx, s.instanceObj(cur.Info.Bucket), encodeAt(cur.Info, s.release), cur.Attrs, true, now, v)
	switch {
	case errors.Is(err, radosclient.ErrExists):
		return fmt.Errorf("%w: bucket instance %s was created since the rename read it", op.ErrConcurrentModification, cur.Info.Bucket.InstanceOID())
	case err != nil:
		return mapBucketErr(err)
	}
	cur.Version, cur.Mtime = v.read, now
	return nil
}

// record sets rec's rename record to intent with the versions an attempt
// leaves on the instance under the old name, oldv, and under the new, newv,
// each nil for a name without one.
func record(rec *op.BucketRecord, intent op.RenameIntent, oldv, newv *meta.ObjVersion) {
	intent.Left = &op.RenameLeft{Old: oldv, New: newv}
	rec.Attrs[op.RenameIntentAttr] = intent.Encode()
}

// afterWrite is the version a write guarded by v leaves: cls_version's inc
// keeps the tag and advances the counter
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/version/cls_version.cc#L148-L170 at v19.2.6
// and v20.2.4; obj_version::inc,
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/version/cls_version_types.h#L33-L34 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/version/cls_version_types.h#L41-L42 at v20.2.4),
// as objv.applyWrite takes it. The zero version guards nothing, and what
// such a write leaves is not known: nil.
func afterWrite(v meta.ObjVersion) *meta.ObjVersion {
	if v.Ver == 0 {
		return nil
	}
	return &meta.ObjVersion{Ver: v.Ver + 1, Tag: v.Tag}
}

// versionOf is the version rec was read at, nil for no instance.
func versionOf(rec *op.BucketRecord) *meta.ObjVersion {
	if rec == nil {
		return nil
	}
	return &rec.Version
}

// copies is what a rename does with the instances it read under both names
// (reconcile).
type copies struct {
	// content is the one the rename leaves the bucket with, under dst.
	content *op.BucketRecord
	// acl is the ACL the bucket keeps when it names the new owner (withOwner),
	// nil for that owner's default.
	acl []byte
	// keep is whether content is dst's own, whose settings and index layout stay
	// as they are while the one under src is only removed.
	keep bool
	// found is what the claim of dst's entry point records of a dst that did
	// not load its instance for the new owner, which that write changes: the
	// versions of both instances, or dst's alone when dst had no entry point.
	// A link that stops there finds it on its next run (rename.found).
	found *op.RenameLeft
}

// reconcile decides, before anything is written, which of the bucket's
// instances, old under src and prev under dst, r goes on with. Each is written
// or removed later under the version read here.
//
// A retry goes on with the only instance there is, or with the one whose record
// still holds for both (recorded), and its ACL. When that is the new name's and
// the layouts differ, the attempt was removing the old one, and so does the retry.
//
// Otherwise what the two hold is compared. A rename that finds both and is no
// retry, or whose old instance carries no record of it (marked), finishes one of
// radosgw's, which gives the new instance the new name, the owner and a default
// ACL, and nothing else that differs
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1117-L1183 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1268-L1334 at v20.2.4).
// Neither instance says whether it changed since: the new one starts at a
// version of its own, so no record is left of the version copied, the mtimes
// are the writing hosts' clocks, and radosgw's metadata put writes the version
// its document holds over whatever it changes
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_metadata.cc#L521-L544 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_metadata.cc#L316-L339 at v20.2.4).
// So what they hold decides it, as it does for a retry either of whose instances
// a client, a reshard or another gateway wrote since. They must agree on all but
// the name, the owner, the ACL and the index layout, or it is
// ConcurrentModification, and then:
//   - with one layout, nothing is lost either way;
//   - with two, one must be spent (spentLayout), so that whoever changed it, a
//     name that holds it reaches nothing through it, and the other is taken;
//     neither or both is ConcurrentModification.
//
// When dst's entry point already loads the instance radosgw wrote for r's owner,
// the new name's instance keeps its ACL, and is kept as it is unless its layout is
// the spent one.
//
// A retry whose old instance is marked keeps the new one the same way. The old
// one was given r's owner, and an ACL of that owner's, before the new one was
// written, so that ACL stands while the new instance is another's. Once the new
// one is that owner's, both must be, with one ACL: two are two writes the owner
// was told were kept.
//
// Before dst had an entry point no client could change its instance, and src's
// is the bucket's, as long as its index is there.
func (s *Store) reconcile(ctx context.Context, r rename, old, prev *op.BucketRecord) (copies, error) {
	if r.retry {
		if content := recorded(old, prev); content != nil {
			keep := old != nil && content == prev && !sameLayout(old.Info.Layout, prev.Info.Layout)
			return copies{content: content, acl: content.Attrs[meta.AttrACL], keep: keep}, nil
		}
	}
	if prev == nil {
		return copies{content: old}, nil
	}
	src, dst := nameOf(r.src), nameOf(r.dst)
	for _, rec := range []*op.BucketRecord{prev, old} {
		if err := s.refuseRemoval(ctx, r, rec); err != nil {
			return copies{}, err
		}
	}
	i, live, err := s.liveRename(ctx, prev)
	if err != nil {
		return copies{}, err
	}
	if live && (i.SrcTenant != r.src.Tenant || i.SrcName != r.src.Name || i.Owner != r.intent.Owner && i.Owner != r.orphaned) {
		return copies{}, refuseBegun(ctx, r, i)
	}

	// A version of zero guards no write.
	for _, rec := range []*op.BucketRecord{old, prev} {
		if rec.Version.Ver == 0 {
			return copies{}, refuseLink(ctx, r, fmt.Sprintf("the bucket instance of %s has no version, so a change made while the link runs could be lost: "+
				"set the bucket's configuration by that name once, as it is, which gives it one, then link again", nameOf(rec.Info.Bucket)), nil)
		}
	}

	o, p := old.Info.Layout, prev.Info.Layout
	oneLayout := sameLayout(o, p)
	marked, found := r.marked(old), r.found(prev)
	if !marked && (r.named == nil || found != nil && found.Old == nil) {
		if !oneLayout {
			n, total, err := s.shardsThere(ctx, old)
			if err != nil {
				return copies{}, err
			}
			if n != total {
				return copies{}, refuseLink(ctx, r, fmt.Sprintf("the index layouts of %s and %s differ, %s has no entry point, and %d of the %d index shards of %s are missing: "+
					"find the bucket's index before anything else is done to it", src, dst, dst, total-n, total, src), nil)
			}
		}
		return copies{content: old, found: &op.RenameLeft{New: &prev.Version}}, nil
	}

	owns := prev.Info.Owner.String() == r.owner.String()
	loads := !marked && found == nil && r.named.ep.Linked && r.named.ep.Owner.String() == r.owner.String() && owns
	c := copies{content: old, found: &op.RenameLeft{Old: &old.Version, New: &prev.Version}}
	switch {
	case loads:
		c = copies{content: prev, acl: prev.Attrs[meta.AttrACL], keep: true}
	case marked:
		c = copies{content: prev, acl: old.Attrs[meta.AttrACL], keep: true}
	}
	if marked && owns && old.Info.Owner.String() != r.owner.String() {
		return copies{}, refuseLink(ctx, r, fmt.Sprintf("%s was given to %s since the rename to %s for %s began: link bucket %s to %s with radosgw, without a new name, then link again",
			src, old.Info.Owner, dst, r.owner, src, r.owner), nil)
	}
	differ := differingSettings(old, prev)
	if marked && owns && !bytes.Equal(old.Attrs[meta.AttrACL], prev.Attrs[meta.AttrACL]) {
		differ = append([]string{"acl"}, differ...)
	}
	if len(differ) > 0 {
		return copies{}, refuseLink(ctx, r, fmt.Sprintf("%s and %s hold different settings (%s): set them alike by both names, then link again",
			src, dst, strings.Join(differ, ", ")), nil)
	}
	if oneLayout {
		return c, nil
	}
	if loads || marked {
		spent, err := s.spentLayout(ctx, old, prev)
		if err != nil || spent {
			return c, err
		}
	}
	// A reshard under way by the old name would lose its instance to the
	// rename.
	if o.Resharding == meta.ReshardNone && o.Target == nil {
		spent, err := s.spentLayout(ctx, prev, old)
		if err != nil {
			return copies{}, err
		}
		if spent {
			c.content, c.keep = old, false
			return c, nil
		}
	}
	why, werr := s.whyLayouts(ctx, r, old, prev, live)
	if werr != nil {
		return copies{}, werr
	}
	return copies{}, refuseLink(ctx, r, why, nil)
}

// refuseLink answers a link with ConcurrentModification, why in its message and in
// the log, as an administrator learns from neither instance what stands in the
// way. why holds the names of settings and no value. cause, which may be nil, is
// logged alone.
func refuseLink(ctx context.Context, r rename, why string, cause error) error {
	attrs := []any{slog.String("bucket", nameOf(r.src)), slog.String("new_name", nameOf(r.dst)), slog.String("reason", why)}
	if cause != nil {
		attrs = append(attrs, slog.Any("error", cause))
	}
	logChange(ctx, slog.LevelWarn, "refused a bucket link; see docs/differences.md for the ways out", attrs...)
	refused := op.ErrConcurrentModification.WithMessage(why)
	if cause != nil {
		return fmt.Errorf("%w: %w", refused, cause)
	}
	return refused
}

// refuseBegun refuses r, as the rename i of the bucket has begun and is not r.
func refuseBegun(ctx context.Context, r rename, i op.RenameIntent) error {
	return refuseLink(ctx, r, fmt.Sprintf("a rename of the bucket from %s to %s for %s has begun: run that one again, for any user if that one is gone",
		nameOf(meta.BucketID{Tenant: i.SrcTenant, Name: i.SrcName}), nameOf(meta.BucketID{Tenant: i.DstTenant, Name: i.DstName}), i.Owner), nil)
}

// refuseRemoval refuses r while a removal's claim on rec, one of the bucket's
// instances, is not dead (refuseClaimed).
func (s *Store) refuseRemoval(ctx context.Context, r rename, rec *op.BucketRecord) error {
	err := s.refuseClaimed(rec.Info.Bucket, rec.Attrs)
	if err == nil {
		return nil
	}
	return refuseLink(ctx, r, fmt.Sprintf("the bucket is being removed by the name %s: link again once that has ended, or %s after it stopped",
		nameOf(rec.Info.Bucket), op.RemovalClaimLife), err)
}

// nameOf is b's name, with its tenant when it has one.
func nameOf(b meta.BucketID) string {
	if b.Tenant == "" {
		return b.Name
	}
	return b.Tenant + "/" + b.Name
}

// whyLayouts says why reconcile takes neither index of old and prev, the
// bucket's instances under src and dst, whose layouts differ while their
// settings do not, and what an administrator does then. begun is whether an
// earlier run of the link left its record on prev, which refuses every other
// link of dst.
func (s *Store) whyLayouts(ctx context.Context, r rename, old, prev *op.BucketRecord, begun bool) (string, error) {
	src, dst := nameOf(r.src), nameOf(r.dst)
	differ := fmt.Sprintf("the index layouts of %s and %s differ, and ", src, dst)
	for _, rec := range []*op.BucketRecord{old, prev} {
		if l := rec.Info.Layout; l.Resharding != meta.ReshardNone || l.Target != nil {
			return differ + fmt.Sprintf("a reshard is under way by the name %s: let it end or cancel it, then link again", nameOf(rec.Info.Bucket)), nil
		}
	}
	spent, err := s.spentLayout(ctx, old, prev)
	switch {
	case err != nil:
		return "", err
	case spent && begun:
		// The link by the new name alone is a retry, which takes that name's
		// instance while the record holds for both.
		if recorded(old, prev) == nil {
			return differ + fmt.Sprintf("the bucket's index is the one of %s, which was changed since this link began: finish the rename of %s to %s with radosgw for %s, who has %s now, then link bucket %s to %s, without a new name",
				dst, src, dst, prev.Info.Owner, dst, dst, r.owner), nil
		}
		return differ + fmt.Sprintf("the bucket's index is the one of %s, whose entry point changed since this link began: link bucket %s to the same user, without a new name", dst, dst), nil
	case spent:
		return differ + fmt.Sprintf("the bucket's index is the one of %s, which is unlinked or not wholly %s's: rename %s to %s for %s, which drops the ACL of %s, then link again",
			dst, r.owner, dst, src, old.Info.Owner, dst), nil
	}

	first, last := old, prev
	if first.Info.Layout.Current.Gen > last.Info.Layout.Current.Gen {
		first, last = last, first
	}
	left, _, err := s.shardsThere(ctx, first)
	if err != nil {
		return "", err
	}
	n, total, err := s.shardsThere(ctx, last)
	if err != nil {
		return "", err
	}
	if left > 0 && n == total && first.Info.Layout.Current.Gen != last.Info.Layout.Current.Gen {
		why := differ + fmt.Sprintf("%d index shards of %s's older layout are left, as in a zone that keeps its logs for other zones: link again once they are trimmed", left, nameOf(first.Info.Bucket))
		if last == old {
			return why + "; do not finish the rename with radosgw, which would leave the bucket on the older index", nil
		}
		return why, nil
	}
	return differ + "it cannot be told which index is the bucket's: compare the two instances and the index objects each names before anything else is done to the bucket", nil
}

// marked reports whether old, the instance under src, carries r's record, which
// markSource writes with r's owner before the instance under dst.
func (r rename) marked(old *op.BucketRecord) bool {
	i, ok := op.DecodeRenameIntent(old.Attrs)
	return r.retry && ok && i.SrcTenant == r.src.Tenant && i.SrcName == r.src.Name &&
		i.DstTenant == r.dst.Tenant && i.DstName == r.dst.Name && i.Owner == r.intent.Owner
}

// found is what an earlier attempt that stopped once it had written dst's entry
// point found there before (copies.found), nil when there was none or prev, the
// instance under dst, has changed since.
func (r rename) found(prev *op.BucketRecord) *op.RenameLeft {
	if r.named == nil {
		return nil
	}
	i, ok := op.DecodeRenameIntent(r.named.attrs)
	if !ok || i.Left == nil || !sameVersion(i.Left.New, prev) {
		return nil
	}
	return i.Left
}

// settingsOf is rec without what the bucket's instances under its two names may
// differ in: the owner, the ACL, rgw-go's own attrs and the index layout, but
// for the least number of shards an administrator sets.
func settingsOf(rec *op.BucketRecord) *op.BucketRecord {
	r := *rec
	r.Info.Owner, r.Info.Layout = meta.Owner{}, meta.NewBucketLayout()
	r.Info.Layout.Current.Layout.Normal.MinNumShards = rec.Info.Layout.Current.Layout.Normal.MinNumShards
	r.Attrs = maps.Clone(rec.Attrs)
	delete(r.Attrs, meta.AttrACL)
	delete(r.Attrs, op.RemovingAttr)
	delete(r.Attrs, op.RenameIntentAttr)
	return &r
}

// differingSettings names the settings (settingsOf) that a and b, the bucket's
// instances under its two names, differ in, sorted, and never their values: an
// attr by its name without user.rgw., the bucket's own metadata, whose names a
// client chooses, as one. It is nil when they hold the same.
func differingSettings(a, b *op.BucketRecord) []string {
	a, b = settingsOf(a), settingsOf(b)
	if sameConfig(a, b) {
		return nil
	}
	var names []string
	for k := range maps.Keys(a.Attrs) {
		if v, ok := b.Attrs[k]; !ok || !bytes.Equal(a.Attrs[k], v) {
			names = append(names, settingName(k))
		}
	}
	for k := range maps.Keys(b.Attrs) {
		if _, ok := a.Attrs[k]; !ok {
			names = append(names, settingName(k))
		}
	}
	i, j := a.Info, b.Info
	flags := i.Flags ^ j.Flags
	const known = meta.BucketVersioned | meta.BucketVersionsSuspended | meta.BucketMFAEnabled | meta.BucketObjLockEnabled | meta.BucketSuspended
	for name, differ := range map[string]bool{
		"versioning":      flags&(meta.BucketVersioned|meta.BucketVersionsSuspended) != 0,
		"mfa-delete":      flags&meta.BucketMFAEnabled != 0,
		"object-lock":     flags&meta.BucketObjLockEnabled != 0 || !bytes.Equal(i.ObjLock, j.ObjLock),
		"suspended":       flags&meta.BucketSuspended != 0,
		"flags":           flags&^known != 0,
		"request-payment": i.RequesterPays != j.RequesterPays,
		"website":         !reflect.DeepEqual(i.Website, j.Website),
		"quota":           i.Quota != j.Quota,
		"placement":       i.PlacementRule != j.PlacementRule,
		"swift-versions":  i.SwiftVersioning != j.SwiftVersioning || i.SwiftVerLocation != j.SwiftVerLocation,
		"mdsearch":        !maps.Equal(i.MDSearchConfig, j.MDSearchConfig),
		"sync-policy":     !bytes.Equal(i.SyncPolicy, j.SyncPolicy),
		"min_num_shards":  i.Layout.Current.Layout.Normal.MinNumShards != j.Layout.Current.Layout.Normal.MinNumShards,
	} {
		if differ {
			names = append(names, name)
		}
	}
	if len(names) == 0 {
		return []string{"a field of the bucket info"}
	}
	slices.Sort(names)
	return slices.Compact(names)
}

// settingName is the bucket attr k as an administrator reads it.
func settingName(k string) string {
	k = strings.TrimPrefix(k, meta.AttrPrefix)
	if strings.HasPrefix(k, "x-amz-meta-") {
		return "bucket metadata"
	}
	return k
}

// sameLayout reports whether a and b are one index layout, reshard state
// included.
func sameLayout(a, b meta.BucketLayout) bool {
	return bytes.Equal(encodeAt(a, denc.Tentacle), encodeAt(b, denc.Tentacle))
}

// spentLayout reports whether the index layout of spent, one of the bucket's
// two instances, holds nothing that of live, the other, lacks: no reshard of it
// is under way, and
//   - both name one index and one log, and only live's reshard state differs; or
//   - live's index is a later generation, whose shards are all there, while
//     none of spent's is. A reshard copies the index to a new generation and
//     removes the old one
//     (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_reshard.cc#L667-L677 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_reshard.cc#L894-L904 at v20.2.4),
//     and writes only the instance of the name it ran by, which leaves the
//     other name listing nothing and storing nothing.
//
// A zone that logs its data for others keeps the old shards for their log.
// Those are not spent: a client of the name still on them takes the mark the
// finished reshard left for a stale one, clears it and writes there
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L8081-L8096 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8827-L8842 at v20.2.4).
func (s *Store) spentLayout(ctx context.Context, spent, live *op.BucketRecord) (bool, error) {
	a, b := spent.Info.Layout, live.Info.Layout
	if a.Resharding != meta.ReshardNone || a.Target != nil {
		return false, nil
	}
	if a.Current == b.Current {
		return slices.Equal(a.Logs, b.Logs), nil
	}
	an, bn := a.Current.Layout, b.Current.Layout
	an.Normal.NumShards, bn.Normal.NumShards = 0, 0
	if an != bn || a.Current.Gen >= b.Current.Gen {
		return false, nil
	}
	n, _, err := s.shardsThere(ctx, spent)
	if err != nil || n != 0 {
		return false, err
	}
	n, total, err := s.shardsThere(ctx, live)
	return n == total, err
}

// shardsThere counts the shard objects of rec's current index that exist, and
// those its layout names.
func (s *Store) shardsThere(ctx context.Context, rec *op.BucketRecord) (n, total int, err error) {
	var there atomic.Int64
	err = s.eachShard(ctx, rec, func(ctx context.Context, pool radosclient.Pool, _ int, oid string) error {
		rop := radosclient.NewReadOp()
		rop.Stat()
		_, rerr := pool.Read(ctx, oid, rop, radosclient.OpFlagNone)
		switch {
		case errors.Is(rerr, radosclient.ErrNotFound):
			return nil
		case rerr != nil:
			return fmt.Errorf("index shard %s: %w", oid, op.FromRADOS(rerr, op.ScopeBucket))
		}
		there.Add(1)
		return nil
	})
	return int(there.Load()), len(shardOIDs(&rec.Info, rec.Info.Layout.Current)), err
}

// readCopies are the bucket's instances under src, old, and under dst,
// prev, each nil when there is none, for r, read past the metadata cache, which
// keeps a copy another gateway has changed until that gateway's notify
// arrives: rec where it is the one, else the one read, whose version
// guards the rename's write of it. rec is what the request loaded, through
// the cache, and checked, so one RADOS no longer holds is
// ConcurrentModification before anything is written; the read drops the
// cached copy, so a retry loads the instance afresh. radosgw's link loads
// the bucket through its cache and writes nothing under its version
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1044
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1138-L1144 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1195
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1289-L1295 at v20.2.4).
func (s *Store) readCopies(ctx context.Context, rec *op.BucketRecord, r rename) (old, prev *op.BucketRecord, err error) {
	read := func(b meta.BucketID) (*op.BucketRecord, error) {
		now, rerr := s.rereadInstance(ctx, b)
		if rec.Info.Bucket.Tenant != b.Tenant || rec.Info.Bucket.Name != b.Name {
			if errors.Is(rerr, op.ErrNoSuchBucket) {
				return nil, nil
			}
			return now, rerr
		}
		switch {
		case errors.Is(rerr, op.ErrNoSuchBucket), rerr == nil && now.Version != rec.Version:
			return nil, refuseLink(ctx, r, fmt.Sprintf("bucket %s was changed or removed since this gateway last read it: link again", nameOf(b)), nil)
		case rerr != nil:
			return nil, rerr
		}
		return rec, nil
	}
	if old, err = read(r.src); err != nil {
		return nil, nil, err
	}
	if prev, err = read(r.dst); err != nil {
		return nil, nil, err
	}
	return old, prev, nil
}

// recorded is the instance a retry of the rename goes on with, of old, the
// bucket's under the old name, and prev, the one under the new name: the only one
// there is, as nothing can be lost then, or, when one record either carries names
// the versions both hold now, so that neither has changed since that attempt left
// it, prev when the record is prev's, whose write is the attempt's last, over a
// copy of old or over the instance it kept (reconcile), and else old. It is nil
// when either has changed since every record, by a config write, an ACL or an attr
// through either name, a reshard or a concurrent retry's write. radosgw checks
// nothing: its retry writes the new instance exclusively and, finding it, leaves
// it as it is
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1138-L1144,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_bucket_sobj.cc#L548-L557 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1289-L1295
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bucket_sobj.cc#L488-L497 at v20.2.4),
// then removes the old one unchecked
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1175-L1179 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1326-L1330 at v20.2.4),
// losing a write made through the old name between the attempts
// (docs/ceph-upstream-bugs.md, "radosgw's bucket rename loses a bucket config
// write made through the old name").
func recorded(old, prev *op.BucketRecord) *op.BucketRecord {
	if old == nil || prev == nil {
		return cmp.Or(old, prev)
	}
	for _, rec := range []*op.BucketRecord{prev, old} {
		i, ok := op.DecodeRenameIntent(rec.Attrs)
		if ok && i.Left != nil && sameVersion(i.Left.Old, old) && sameVersion(i.Left.New, prev) {
			return rec
		}
	}
	return nil
}

// sameVersion reports whether v is the version rec holds.
func sameVersion(v *meta.ObjVersion, rec *op.BucketRecord) bool {
	return v != nil && *v == rec.Version
}

// sameConfig reports whether a and b, the bucket's instances under its two
// names, hold the same configuration: the info but for the name, encoded at
// the newest release, whose encoding carries every field, and the attrs.
func sameConfig(a, b *op.BucketRecord) bool {
	ai, bi := a.Info, b.Info
	ai.Bucket.Tenant, ai.Bucket.Name = "", ""
	bi.Bucket.Tenant, bi.Bucket.Name = "", ""
	return bytes.Equal(encodeAt(ai, denc.Tentacle), encodeAt(bi, denc.Tentacle)) && maps.EqualFunc(a.Attrs, b.Attrs, bytes.Equal)
}

// RemoveDanglingEntryPoint implements op.BucketAdminStore. The entry point
// of tenant/name is read; when it records the rename that reserved it, the
// instance under that rename's old name is read: one carrying a live record
// is the rename's, ErrRenamePending, and any other is rewritten under the
// version read, so a resumed rename that read it before fails its guarded
// mark, and one that marks it first fails this rewrite. Then the instance
// the entry point names must not exist, and the entry point is removed
// under the version read, which a rename claiming the name after the read
// fails. Each is read past the metadata cache, which can hold a miss of an
// instance stored since: the entry point's version, which guards the removal,
// does not move when an instance is stored. Then the owner's entry goes
// (dropEntry): a rename that finds the name free after that writes the entry again
// once it has the name (moveCopies). radosgw frees no such name
// (docs/differences.md, "Bucket link and unlink write differently from
// radosgw").
func (s *Store) RemoveDanglingEntryPoint(ctx context.Context, tenant, name string) error {
	e, err := s.readEntryPointFrom(ctx, tenant, name, true)
	if err != nil {
		return err
	}
	if i, ok := op.DecodeRenameIntent(e.attrs); ok {
		src := meta.BucketID{Tenant: i.SrcTenant, Name: i.SrcName, ID: e.ep.Bucket.ID}
		old, gerr := s.rereadInstance(ctx, src)
		switch {
		case gerr == nil:
			if _, live, lerr := s.liveRename(ctx, old); lerr != nil || live {
				return cmp.Or(lerr, op.ErrRenamePending)
			}
			if perr := s.PutBucketInfo(ctx, old); perr != nil {
				return perr
			}
		case !errors.Is(gerr, op.ErrNoSuchBucket):
			return gerr
		}
	}
	_, err = s.readInstanceFrom(ctx, e.ep.Bucket, true)
	switch {
	case err == nil:
		return op.ErrConcurrentModification
	case !errors.Is(err, op.ErrNoSuchBucket):
		return err
	}
	if err := s.removeEntryPoint(ctx, tenant, name, &objv{read: e.v.read}); err != nil {
		return err
	}
	return op.FromRADOS(s.dropEntry(context.WithoutCancel(ctx), e.ep.Owner, e.ep.Bucket, nil), op.ScopeBucket)
}

// ClaimRemoval implements op.BucketStore: the bucket's instance, which must
// carry no live rename record, rewritten with op.RemovingAttr under the
// version rec holds. A rename, a link or a chown that read the instance before
// fails its guarded write of it, the first each makes to the bucket, and one
// that reads it after refuses the bucket, so a removal and another owner's
// taking it never both change it; one that wrote the instance first fails this
// write. The attr's value is new to each removal, so ReleaseRemoval tells its
// own claim from a later removal's, which takes the bucket over by writing
// its own. Once claimed, the bucket is looked for under other names
// (refuseOtherNames), after every write of rgw-go's that could give it one, and
// the claim cleared when it has one.
func (s *Store) ClaimRemoval(ctx context.Context, rec *op.BucketRecord) (*op.BucketRecord, error) {
	marked, err := s.markRemoval(ctx, rec)
	if err != nil {
		return nil, err
	}
	if err := s.refuseOtherNames(ctx, marked, true); err != nil {
		s.dropClaim(context.WithoutCancel(ctx), marked)
		return nil, err
	}
	return marked, nil
}

// markRemoval is ClaimRemoval's write.
func (s *Store) markRemoval(ctx context.Context, rec *op.BucketRecord) (*op.BucketRecord, error) {
	return s.claimInstance(ctx, rec, "")
}

// claimInstance is markRemoval with a claim whose tag starts with prefix.
func (s *Store) claimInstance(ctx context.Context, rec *op.BucketRecord, prefix string) (*op.BucketRecord, error) {
	if _, live, err := s.liveRename(ctx, rec); err != nil || live {
		return nil, cmp.Or(err, op.ErrRenamePending)
	}
	marked := *rec
	marked.Attrs = maps.Clone(rec.Attrs)
	if marked.Attrs == nil {
		marked.Attrs = map[string][]byte{}
	}
	marked.Attrs[op.RemovingAttr] = op.NewRemovalClaim(prefix+randAlnum(writeTagLen), s.sysobj.now())
	if err := s.putInfoOver(ctx, &marked, nil); err != nil {
		return nil, err
	}
	return &marked, nil
}

// RenewRemoval implements op.BucketStore.
func (s *Store) RenewRemoval(ctx context.Context, rec *op.BucketRecord) (*op.BucketRecord, error) {
	claim, due := op.RenewedRemovalClaim(rec.Attrs[op.RemovingAttr], s.sysobj.now())
	if !due {
		return rec, nil
	}
	renewed := *rec
	renewed.Attrs = maps.Clone(rec.Attrs)
	renewed.Attrs[op.RemovingAttr] = claim
	if err := s.putInfoOver(ctx, &renewed, rec.Attrs[op.RemovingAttr]); err != nil {
		return nil, err
	}
	return &renewed, nil
}

// ReleaseRemoval implements op.BucketStore over dropClaim, from the instance
// as RADOS holds it: a removal that stopped after it took the instance has no
// claim left to clear.
func (s *Store) ReleaseRemoval(ctx context.Context, rec *op.BucketRecord) {
	cur, err := s.rereadInstance(ctx, rec.Info.Bucket)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
	case err != nil:
		slog.WarnContext(ctx, "could not read a removal's claim", slog.String("bucket", rec.Info.Bucket.Name), slog.Any("error", err))
	case sameClaim(cur, rec):
		s.dropClaim(ctx, cur)
	}
}

// sameClaim reports whether a and b carry the claim of the same removal.
func sameClaim(a, b *op.BucketRecord) bool {
	return op.SameRemovalClaim(a.Attrs[op.RemovingAttr], b.Attrs[op.RemovingAttr])
}

// claimRemoval is a removal's first write, the claim of an empty bucket
// (markRemoval), read again past another writer's change, and judged again by
// allowed when it is not nil: the change may have given the bucket to another
// owner. It returns cur at the version written.
func (s *Store) claimRemoval(ctx context.Context, cur *op.BucketRecord, allowed func(*op.BucketRecord) error) (*op.BucketRecord, error) {
	for range maxRemoveRetries {
		marked, err := s.markRemoval(ctx, cur)
		if !errors.Is(err, op.ErrConcurrentModification) || errors.Is(err, op.ErrRenamePending) {
			return marked, err
		}
		next, err := s.rereadInstance(ctx, cur.Info.Bucket)
		if errors.Is(err, op.ErrNoSuchBucket) {
			return nil, fmt.Errorf("%w: %w", op.ErrNoSuchKey, err)
		}
		if err != nil {
			return nil, err
		}
		if allowed != nil {
			if err := allowed(next); err != nil {
				return nil, err
			}
		}
		cur = next
	}
	return nil, fmt.Errorf("%w: bucket instance %s kept changing as its removal began", op.ErrInternalError, cur.Info.Bucket.InstanceOID())
}

// rereadInstance is the instance of b read past the cache, after a guarded
// write of it lost to another writer.
func (s *Store) rereadInstance(ctx context.Context, b meta.BucketID) (*op.BucketRecord, error) {
	o := s.instanceObj(b)
	s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
	return s.GetBucketInstance(ctx, b)
}

// releaseRemoval is a removal that failed after claimRemoval at err: one
// that lost its entry point to another write clears its claim from the
// instance and answers op.ErrRemovalRaced, as the bucket stays; any other
// failure leaves the claim for the removal's retry. The claim is removed
// under the version read, starting from the one the claim wrote, so the
// winner's own write of the instance, a link's or a chown's new owner, is
// kept; past such a write the instance is read again, and its claim removed
// while it is still this removal's, and left when a later removal's or
// none is there.
func (s *Store) releaseRemoval(ctx context.Context, cur *op.BucketRecord, err error) error {
	if !errors.Is(err, op.ErrConcurrentModification) {
		return err
	}
	s.dropClaim(ctx, cur)
	return op.ErrRemovalRaced
}

// dropClaim clears the claim of cur, a removal that will not go on, as
// releaseRemoval describes, logging what it cannot clear: a claim left on
// the instance fences the bucket's metadata writes (busyBucket).
func (s *Store) dropClaim(ctx context.Context, cur *op.BucketRecord) {
	claimed := cur
	for range maxRemoveRetries {
		released := *cur
		released.Attrs = maps.Clone(cur.Attrs)
		delete(released.Attrs, op.RemovingAttr)
		perr := s.PutBucketInfo(ctx, &released)
		if perr == nil {
			return
		}
		if !errors.Is(perr, op.ErrConcurrentModification) {
			slog.WarnContext(ctx, "could not clear a removal's claim", slog.String("bucket", cur.Info.Bucket.Name), slog.Any("error", perr))
			return
		}
		next, gerr := s.rereadInstance(ctx, cur.Info.Bucket)
		if gerr != nil {
			if !errors.Is(gerr, op.ErrNoSuchBucket) {
				slog.WarnContext(ctx, "could not read a removal's claim", slog.String("bucket", cur.Info.Bucket.Name), slog.Any("error", gerr))
			}
			return
		}
		if !sameClaim(next, claimed) {
			return
		}
		cur = next
	}
	slog.WarnContext(ctx, "a removal's claim kept changing; leaving it", slog.String("bucket", cur.Info.Bucket.Name))
}

// UnlinkBucketOwner implements op.BucketAdminStore as
// RGWBucketCtl::unlink_bucket with update_entrypoint (do_unlink_bucket,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L3416-L3460;
// v20.2.4 unlink_bucket
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L3506-L3540):
// the entry point written with linked false under the version read, a missing or
// already unlinked one being done and one another owner holds EINVAL, and owner's
// list entry for the bucket's name removed. radosgw removes the entry first; an
// unlink that stops here leaves the bucket listed. The entry is removed by name, as radosgw removes it, so an unlink
// also clears an entry a re-created bucket of the name left behind; radosgw
// logs a failure to remove it and goes on, where rgw-go returns it. A
// bucket an unfinished rename marks is ConcurrentModification until a retry
// completes it.
//
// rec, which the request loaded through the metadata cache, only names the
// bucket. The entry point and the instance are read past the cache, before
// anything is written: judged on a record from before another gateway's link,
// an unlink takes the new owner's list entry and leaves the entry point linked
// to that owner, on every retry. An entry point whose instance is gone is
// ErrNoSuchBucket.
//
// The entry goes at the version the list had before the two were read. A link that
// is giving owner the bucket has written the list since, or loses the write it has
// yet to make: where the entry point is not owner's to write, the instance is
// written as it is, or once that names owner the entry point. An unlink that finds
// such a link has taken its entry, and is ErrConcurrentModification.
func (s *Store) UnlinkBucketOwner(ctx context.Context, rec *op.BucketRecord, owner meta.Owner) error {
	b := rec.Info.Bucket
	held := ""
	for round := range maxMarkRounds {
		l, err := s.readList(ctx, owner, b.Name)
		if err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
		loads := b
		e, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
		switch {
		case err == nil:
			loads = e.ep.Bucket
		case !errors.Is(err, op.ErrNoSuchBucket):
			return err
		}
		cur, err := s.GetBucketInstanceUncached(ctx, loads)
		switch {
		case err == nil:
			if _, live, lerr := s.liveRename(ctx, cur); lerr != nil || live {
				return cmp.Or(lerr, op.ErrRenamePending)
			}
			if round == 0 {
				held = cur.Info.Owner.String()
			}
		case e != nil || !errors.Is(err, op.ErrNoSuchBucket):
			return err
		}
		mine := e != nil && e.ep.Owner.String() == owner.String()
		switch {
		case mine && e.ep.Linked:
			ep := e.ep
			ep.Linked = false
			err = s.writeEntryPoint(ctx, ep, e.attrs, false, s.sysobj.now(), &objv{read: e.v.read})
		case l.ent == nil || cur == nil || cur.Version.Ver == 0:
			err = nil
		case cur.Info.Owner.String() != owner.String():
			err = mapBucketErr(s.touchInstance(ctx, cur))
		case e != nil:
			err = mapBucketErr(s.sysobj.setAttrs(ctx, s.epObj(b.Tenant, b.Name), nil, nil, false, &objv{read: e.v.read}))
		default:
			err = nil
		}
		if errors.Is(err, op.ErrConcurrentModification) && (!mine || !e.ep.Linked) {
			continue
		}
		if err != nil {
			return err
		}
		if l.ent != nil {
			if err := s.takeEntry(ctx, owner, b, l.at); radosclient.ReplyVersion(err) {
				continue
			} else if err != nil {
				return op.FromRADOS(err, op.ScopeBucket)
			}
		}
		switch {
		case e != nil && e.ep.Linked && !mine:
			if held != owner.String() && cur.Info.Owner.String() == owner.String() {
				break
			}
			return op.ErrInvalidArgument
		case mine || cur == nil || held == owner.String() || cur.Info.Owner.String() != owner.String():
			return nil
		}
		return fmt.Errorf("bucket %s was linked to %s during the unlink; unlink it again: %w", b.Name, owner, op.ErrConcurrentModification)
	}
	return fmt.Errorf("the bucket list of %s keeps changing: %w", owner, op.ErrConcurrentModification)
}

// takeEntry takes the entry of b's name off owner's list while that is at the
// version at.
func (s *Store) takeEntry(ctx context.Context, owner meta.Owner, b meta.BucketID, at uint64) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	wop := radosclient.NewWriteOp()
	wop.AssertVersion(at)
	user.RemoveBucket(wop, clsBucket(b), s.release)
	_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	return err
}

// UnlinkGoneBucket implements op.BucketAdminStore. An entry whose bucket is one
// that a creation has not given its name yet ends that creation, which starts
// again with a new instance and lists that (EndCreation). A removal that is under
// way and fails gives the bucket back its name, and then writes the entry again,
// whether it is there or not (restoreRemoval).
//
// The entry goes at the version the list had before the records were read, and
// once the instance that may be left has been written as it is, so that a change
// that is giving the bucket back its name loses the one or the other, or writes
// the entry again under the name (ChangeBucketOwner). The name is read once more
// after that, for radosgw's link and rename, which write the list before the
// entry point: a bucket of owner's gets its entry back, and is suspended with its
// owner, whose suspension may have walked the list meanwhile. An entry whose name
// cannot be read then is put back. A client that leaves stops none of it once the
// entry's removal is sent.
func (s *Store) UnlinkGoneBucket(ctx context.Context, owner meta.Owner, tenant, name string) error {
	gone := fmt.Errorf("bucket %s in the list of %s: %w", name, owner, op.ErrNoSuchBucket)
	exists := fmt.Errorf("unlinking only a bucket that is gone: bucket %s exists: %w", name, op.ErrBucketAlreadyExists)
	listed, err := s.ownerTenant(ctx, owner)
	if err != nil {
		return err
	}
	if listed != tenant {
		return gone
	}
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, name)
		if err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
		if l.ent == nil {
			return gone
		}
		switch _, err = s.GetBucketUncached(ctx, tenant, name); {
		case err == nil:
			return exists
		case !errors.Is(err, op.ErrNoSuchBucket):
			return err
		}
		if err = ctx.Err(); err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
		kept := context.WithoutCancel(ctx)
		b := meta.BucketID{Tenant: tenant, Name: name, ID: l.ent.Bucket.BucketID, Marker: l.ent.Bucket.Marker}
		if err = s.endOrTouch(kept, owner, b); err != nil {
			if errors.Is(err, errInstanceMoved) {
				continue
			}
			return err
		}
		err = s.takeEntry(kept, owner, b, l.at)
		switch {
		case radosclient.ReplyVersion(err):
			continue
		case errors.Is(err, radosclient.ErrNotFound):
			return gone
		case err != nil:
			return op.FromRADOS(err, op.ScopeBucket)
		}
		rec, err := s.GetBucketUncached(kept, tenant, name)
		switch {
		case err == nil && rec.Info.Owner.String() == owner.String():
			if err = s.linkBucket(kept, owner, rec.Info.Bucket, rec.Info.CreationTime.Time); err != nil {
				return op.FromRADOS(err, op.ScopeBucket)
			}
			if serr := s.suspendMoved(kept, owner, rec); serr != nil {
				return serr
			}
			return exists
		case err != nil && !errors.Is(err, op.ErrNoSuchBucket):
			return errors.Join(err, s.putBackEntry(kept, pool, oid, *l.ent))
		}
		s.logInstanceLeft(kept, b)
		return nil
	}
	return fmt.Errorf("the entry of bucket %s in the list of %s kept changing: %w", name, owner, op.ErrConcurrentModification)
}

// errInstanceMoved is endOrTouch's answer for an instance another wrote meanwhile.
var errInstanceMoved = errors.New("the bucket's instance changed meanwhile")

// endOrTouch ends the creation of b, whose name loads nothing (EndCreation), or
// writes the instance that is left as it is, under the version read.
func (s *Store) endOrTouch(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	if ended, err := s.EndCreation(ctx, owner, b); err != nil || ended || b.ID == "" {
		return err
	}
	rec, err := s.GetBucketInstanceUncached(ctx, b)
	if err != nil {
		return ignoring(err, op.ErrNoSuchBucket)
	}
	if _, live, lerr := s.liveRename(ctx, rec); lerr != nil || live {
		return cmp.Or(lerr, op.ErrRenamePending)
	}
	if s.refuseClaimed(b, rec.Attrs) != nil {
		return nil //nolint:nilerr // a removal has it, and refuses every change that would give it a name
	}
	if err := s.touchInstance(ctx, rec); radosclient.ReplyVersion(err) {
		return errInstanceMoved
	} else if err != nil {
		return mapBucketErr(err)
	}
	return nil
}

// putBackEntry puts ent, just taken off the list oid, back on it, unless the list
// has gone or names the bucket again.
func (s *Store) putBackEntry(ctx context.Context, pool radosclient.Pool, oid string, ent user.BucketEntry) error {
	wop := radosclient.NewWriteOp()
	wop.AssertExists()
	wop.OmapCmp(ent.Bucket.Name, radosclient.CmpEQ, nil)
	user.SetBucketsInfo(wop, []user.BucketEntry{ent}, true, s.sysobj.now(), s.release)
	_, err := pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	if err == nil || errors.Is(err, radosclient.ErrCanceled) || errors.Is(err, radosclient.ErrNotFound) {
		return nil
	}
	return op.FromRADOS(err, op.ScopeBucket)
}

// logInstanceLeft logs b's instance when it exists: the list entry just removed
// was the last record that led to it.
func (s *Store) logInstanceLeft(ctx context.Context, b meta.BucketID) {
	if b.ID == "" {
		return
	}
	at := []any{slog.String("bucket", b.Name), slog.String("instance", b.ID)}
	switch _, err := s.GetBucketInstanceUncached(ctx, b); {
	case err == nil:
		slog.WarnContext(ctx, "took a bucket that has no entry point off its owner's list; its instance is left", at...)
	case !errors.Is(err, op.ErrNoSuchBucket):
		slog.WarnContext(ctx, "took a bucket that is gone off its owner's list; its instance may be left", append(at, slog.Any("error", err))...)
	}
}

// maxChownRounds is adopt_user_bucket's retry count
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1681-L1712 at v19.2.6).
const maxChownRounds = 10

// ChownBucket implements op.BucketAdminStore as RadosBucket::chown
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L699-L751 at v19.2.6;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L717-L769)
// under adopt_user_bucket's retries: each round loads the bucket by name,
// writes the instance with owner and an ACL whose old owner's grant becomes
// owner's FULL_CONTROL grant, other grants kept, then links owner, unlinks the
// old owner and writes the entry point naming owner; an ACL that does not
// decode is left as it is. A round that loses a version race starts over.
//
// radosgw writes the instance last. Here it is the first record written, under
// the version the round read, so that a chown and a removal's claim contend for
// one write (ClaimRemoval): a round the claim beat has changed no record, and a
// round that finds the bucket claimed ends the chown with
// ConcurrentModification. Owner's list has the bucket before that, and the old
// owner's until the entry point is written, so whoever a record names has the
// bucket in their list wherever a chown stops, which is what a removal of that
// user goes by (refuseHeld), and a retry finds it there: a round that finds the
// instance owner's already does what is left. A radosgw that removes the old
// owner until then removes the bucket, whose instance names owner by then
// (docs/differences.md, "Bucket link and unlink write differently from
// radosgw"). From the first write on the chown runs whether or not its client
// waits.
//
// rec names the instance to chown and the owner it is taken from, for an
// adoption the instance the owner's list entry names by its id. Every round
// loads the bucket by its name, past the metadata cache, and refuses with
// ErrNoSuchBucket a name that now loads an instance other than rec's, or
// rec's instance under a third owner; radosgw's adopt_user_bucket loads that
// instance by its id in each round and chowns it from whoever holds it,
// pointing the name at it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L119-L130
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1681-L1742 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L1687-L1748 at v20.2.4).
// The entry point is written under the version the round read, where
// radosgw writes it unchecked, and a bucket an unfinished rename marks is
// ConcurrentModification, without another round. So is one its owner's list does
// not vouch for and another name loads (refuseSecondName); one the list names
// pays no listing, as the chown gives the new owner's list no more than the old
// one's said.
func (s *Store) ChownBucket(ctx context.Context, rec *op.BucketRecord, owner meta.Owner, displayName string) error {
	return s.chownBucket(ctx, rec, owner, displayName, nil)
}

// chownBucket is ChownBucket, or with held, the note of the pass that calls it, the
// rest of a chown whose instance is owner's already (finishLink): one that is not
// any more has been given away since, and stays with whom it was given to.
func (s *Store) chownBucket(ctx context.Context, rec *op.BucketRecord, owner meta.Owner, displayName string, held *changeNote) error {
	id, from := rec.Info.Bucket, rec.Info.Owner
	var (
		entry ownerEntryWrite
		note  *changeNote
	)
	for range maxChownRounds {
		cur, err := s.GetBucketUncached(ctx, id.Tenant, id.Name)
		if err != nil {
			return err
		}
		if cur.Info.Bucket.ID != id.ID || !chownable(cur, from, owner) || held != nil && cur.Info.Owner.String() != owner.String() {
			// The note stays: a round before may have written the instance, and
			// whoever took the bucket from owner since knows nothing of from's list.
			s.leaveOwner(ctx, entry)
			return op.ErrNoSuchBucket
		}
		if _, live, lerr := s.liveRename(ctx, cur); lerr != nil || live {
			return cmp.Or(lerr, op.ErrRenamePending)
		}
		if cerr := s.refuseClaimed(cur.Info.Bucket, cur.Attrs); cerr != nil {
			return cerr
		}
		if !s.listedUnderACL(ctx, cur) {
			if nerr := s.refuseSecondName(ctx, cur.Info.Bucket, cur.Info.Bucket); nerr != nil {
				return nerr
			}
		}
		ctx = context.WithoutCancel(ctx) //nolint:fatcontext // a few layers at most, a retry each
		if note == nil {
			note, err = s.noteChange(ctx, listChange{Owner: owner.String(), Name: id.EntryPointOID(), ID: id.ID, Moved: true, From: []string{from.String()}}, held)
			if err != nil {
				return err
			}
			defer note.left(ctx) //nolint:gocritic // once: the note is nil in the first round alone
		}
		entry, err = s.enterOwner(ctx, owner, cur.Info.Bucket, cur.Info.CreationTime.Time, false, false)
		if err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
		err = s.chownRound(ctx, cur, from, owner, displayName)
		if errors.Is(err, op.ErrConcurrentModification) {
			continue
		}
		if err != nil {
			return err
		}
		*rec = *cur
		if err := s.suspendMoved(ctx, owner, rec); err != nil {
			return err
		}
		note.done(ctx)
		return nil
	}
	return op.ErrConcurrentModification
}

// chownable reports whether a chown of cur from from to owner may go on: the
// instance is from's, or owner's already with an entry point that names one
// of the two, as an earlier round or a chown that stopped leaves it.
func chownable(cur *op.BucketRecord, from, owner meta.Owner) bool {
	if cur.Info.Owner.String() == from.String() {
		return true
	}
	named := cur.EntryPoint.Owner.String()
	return cur.Info.Owner.String() == owner.String() && (named == from.String() || named == owner.String())
}

// chownRound is one RadosBucket::chown over cur, whom owner's list names, which
// it leaves at the bucket as written, skipping a write an earlier round made. The
// instance is written all the same before the entry point is: a rename under way to
// the name, which has written that and not the instance, then fails. cur was loaded
// by its name, so the old owner's entry without an id names it too.
func (s *Store) chownRound(ctx context.Context, cur *op.BucketRecord, from, owner meta.Owner, displayName string) error {
	b := cur.Info.Bucket
	olds := movedFrom([]string{from.String()}, owner)
	lists, err := s.ownerLists(ctx, olds, b)
	if err != nil {
		return err
	}
	_, claimed := cur.Attrs[op.RemovingAttr]
	entered := cur.EntryPoint.Linked && cur.EntryPoint.Owner.String() == owner.String()
	if owned := cur.Info.Owner.String() == owner.String(); !owned || claimed || !entered {
		if !owned {
			cur.Info.Owner = owner
			cur.Attrs = s.chownACL(cur.Attrs, owner, displayName)
		}
		cur.Attrs = maps.Clone(cur.Attrs)
		delete(cur.Attrs, op.RemovingAttr)
		if err := s.PutBucketInfo(ctx, cur); err != nil {
			return err
		}
	}
	if !entered {
		ep := meta.NewBucketEntryPoint()
		ep.Bucket, ep.Owner, ep.CreationTime, ep.Linked = b, owner, cur.Info.CreationTime, true
		epv := &objv{read: cur.EPVersion}
		if err := s.writeEntryPoint(ctx, ep, nil, false, s.sysobj.now(), epv); err != nil {
			s.unlinkIfRemoved(ctx, owner, b)
			return err
		}
		cur.EntryPoint, cur.EPVersion = ep, epv.read
	}
	return s.unlinkBefore(ctx, lists, olds, b)
}

// chownACL is attrs with the ACL's owner and its FULL_CONTROL grant given to
// owner, or as they are when the ACL is missing or does not decode.
func (s *Store) chownACL(attrs map[string][]byte, owner meta.Owner, displayName string) map[string][]byte {
	raw, ok := attrs[meta.AttrACL]
	if !ok {
		return attrs
	}
	d := denc.NewDecoder(raw)
	pol := acl.DecodePolicy(d)
	if d.Err() != nil {
		return attrs
	}
	pol.ACL.RemoveCanonUserGrant(pol.Owner.ID)
	pol.ACL.AddGrant(acl.Grant{Type: acl.GranteeCanonUser, ID: owner.String(), Name: displayName, Permission: acl.PermFullControl})
	pol.Owner = acl.Owner{ID: owner.String(), DisplayName: displayName}
	e := denc.NewEncoder()
	pol.Encode(e, s.release)
	attrs = maps.Clone(attrs)
	attrs[meta.AttrACL] = e.Bytes()
	return attrs
}

// SyncOwnerStats implements op.BucketAdminStore as rgw_sync_all_stats.
func (s *Store) SyncOwnerStats(ctx context.Context, owner meta.Owner) error {
	return readErr(s.syncAllStats(ctx, owner))
}
