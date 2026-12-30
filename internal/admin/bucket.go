package admin

import (
	"context"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/formatter"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// The bucket routes are driver/rados/rgw_rest_bucket.cc's RGWOp_* execute
// bodies, whose line numbers are the same at v19.2.6 and v20.2.4.

// newBucketHandlers are the bucket routes but the index check.
func newBucketHandlers() map[string]HandlerFunc {
	return map[string]HandlerFunc{
		"get_bucket_info":  getBucketInfo,
		"link_bucket":      linkBucket,
		"unlink_bucket":    unlinkBucket,
		"remove_bucket":    removeBucket,
		"set_bucket_quota": setBucketQuota,
		"get_policy":       getBucketPolicy,
		"remove_object":    removeObject,
	}
}

// destructive is flags.get for a flag that deletes: an empty value, which
// RESTArgs::get_bool reads as true, is refused with the unparsable ones.
func (f *flags) destructive(name string) bool {
	f.a.refuseEmpty(name)
	return f.get(name, false)
}

// getBucketInfo is RGWOp_Bucket_Info::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L33-L62):
// uid, bucket, stats, max-entries and marker, the readers unchecked as
// radosgw's are, so a value they refuse is the default. The body is
// RGWBucketAdminOp::info's, its flusher started, and a listing's goes out page by
// page (docs/differences.md, "The admin bucket listings are written as they are
// read")
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1649-L1650).
func getBucketInfo(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewBucketInfo()
	uid, bucket := a.userOrBucket()
	o.UID, o.Bucket = meta.ParseUserID(uid), bucket
	o.UIDGiven = o.UID.ID != ""
	o.Stats = boolArg(a, "stats", false)
	if n, _, err := a.Uint32("max-entries", 0); err == nil {
		o.MaxEntries = n
	}
	o.Marker = markerArg(a)
	rel := r.Env.Zone.Release()
	body := startBody(w, r, q)
	d := &bucketsDoc{f: body.f, o: o, rel: rel}
	o.Page = func(stats []op.BucketStatsData, names []string) error {
		d.page(stats, names)
		return body.flush()
	}
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	if o.Single != nil {
		return WriteBody(w, r, q, func(f formatter.Formatter) { dumpBucketStats(f, *o.Single, rel) })
	}
	d.close()
	return body.flush()
}

// bucketsDoc is info's document for a listing, written as its pages come: a
// "buckets" array of stats or of "bucket" names, inside a "result" section with
// truncated, count and, when truncated, marker for a user's listing given
// max-entries (list_owner_bucket_info,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1582-L1626).
type bucketsDoc struct {
	f      formatter.Formatter
	o      *op.BucketInfo
	rel    denc.Release
	opened bool
}

func (d *bucketsDoc) page(stats []op.BucketStatsData, names []string) {
	if !d.opened {
		d.opened = true
		if d.o.Paged {
			d.f.OpenObjectSection("result")
		}
		d.f.OpenArraySection("buckets")
	}
	for i := range stats {
		dumpBucketStats(d.f, stats[i], d.rel)
	}
	for _, name := range names {
		d.f.DumpString("bucket", name)
	}
}

func (d *bucketsDoc) close() {
	d.page(nil, nil)
	d.f.CloseSection()
	if d.o.Paged {
		d.f.DumpBool("truncated", d.o.Truncated)
		d.f.DumpUnsigned("count", d.o.Count)
		if d.o.Truncated {
			d.f.DumpString("marker", listedMarker(d.o.NextMarker))
		}
		d.f.CloseSection()
	}
}

// encodedMarker starts a marker that holds a bucket's name url-encoded. No name
// starts with it: what comes before a "/" is the bucket's tenant.
const encodedMarker = "/"

// listedMarker is what a listing answers for the marker name, a bucket's: name
// itself, or, for one that is not UTF-8, which the document cannot carry, its
// encoded form (docs/differences.md, "An admin JSON document is always UTF-8").
// A name that starts as that form does takes it too, so markerArg gives every
// name back.
func listedMarker(name string) string {
	if utf8.ValidString(name) && !strings.HasPrefix(name, encodedMarker) {
		return name
	}
	return encodedMarker + url.QueryEscape(name)
}

// markerArg is the name that a listing's marker argument holds, as listedMarker
// wrote it.
func markerArg(a Args) string {
	v, _ := a.String("marker", "")
	enc, ok := strings.CutPrefix(v, encodedMarker)
	if !ok {
		return v
	}
	name, ok := rgwtext.URLDecodeOK(enc, true)
	if !ok {
		a.refuse(undecodable("marker"))
	}
	return name
}

// bucketCategories is RGWObjCategory's enum order under to_string's names
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.cc#L133-L143 at v19.2.6
// and v20.2.4), the order the stats std::map iterates in.
var bucketCategories = []string{"rgw.none", "rgw.main", "rgw.shadow", "rgw.multimeta", "rgw.cloudtiered", "unknown"}

// dumpBucketUsage is dump_bucket_usage
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L298-L310;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L299-L311):
// one section per category present.
func dumpBucketUsage(f formatter.Formatter, cats map[string]op.CategoryStats) {
	f.OpenObjectSection("usage")
	for _, name := range bucketCategories {
		if s, ok := cats[name]; ok {
			f.OpenObjectSection(name)
			dumpCategoryStats(f, s)
			f.CloseSection()
		}
	}
	f.CloseSection()
}

// dumpCategoryStats is RGWStorageStats::dump with dump_utilized true
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L3102-L3115 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L3164-L3177 at v20.2.4).
func dumpCategoryStats(f formatter.Formatter, s op.CategoryStats) {
	f.DumpUnsigned("size", s.Size)
	f.DumpUnsigned("size_actual", s.SizeRounded)
	f.DumpUnsigned("size_utilized", s.SizeUtilized)
	f.DumpUnsigned("size_kb", roundedKB(s.Size))
	f.DumpUnsigned("size_kb_actual", roundedKB(s.SizeRounded))
	f.DumpUnsigned("size_kb_utilized", roundedKB(s.SizeUtilized))
	f.DumpUnsigned("num_objects", s.NumObjects)
}

// dumpBucketStats is bucket_stats' "stats" section
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1351-L1436;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1514-L1602,
// which adds reshard_status, judge_reshard_lock_time and read_tracker).
func dumpBucketStats(f formatter.Formatter, d op.BucketStatsData, rel denc.Release) {
	info := d.Rec.Info
	current := info.Layout.Current
	f.OpenObjectSection("stats")
	f.DumpString("bucket", info.Bucket.Name)
	f.DumpString("tenant", info.Bucket.Tenant)
	versioning := "off"
	if info.Flags&meta.BucketVersioned != 0 {
		versioning = "enabled"
		if info.Flags&meta.BucketVersionsSuspended != 0 {
			versioning = "suspended"
		}
	}
	f.DumpString("versioning", versioning)
	f.DumpString("zonegroup", info.Zonegroup)
	f.DumpString("placement_rule", info.PlacementRule.String())
	f.OpenObjectSection("explicit_placement")
	info.Bucket.ExplicitPlacement.Dump(f, rel)
	f.CloseSection()
	f.DumpString("id", info.Bucket.ID)
	f.DumpString("marker", info.Bucket.Marker)
	f.DumpStream("index_type", current.Layout.Type.String())
	f.DumpInt("index_generation", int64(current.Gen)) //nolint:gosec // dump_int of the u64 generation
	if rel >= denc.Tentacle {
		f.DumpString("reshard_status", info.Layout.Resharding.String())
		f.DumpStream("judge_reshard_lock_time", info.Layout.JudgeReshardLockTime.Gmtime())
	}
	f.DumpBool("object_lock_enabled", info.Flags&meta.BucketObjLockEnabled != 0)
	f.DumpBool("mfa_enabled", info.Flags&meta.BucketMFAEnabled != 0)
	f.DumpString("owner", info.Owner.String())
	if d.HasIndex {
		f.DumpInt("num_shards", int64(current.Layout.Normal.NumShards))
		f.DumpString("ver", d.Index.Ver)
		f.DumpString("master_ver", d.Index.MasterVer)
		f.DumpString("max_marker", d.Index.MaxMarker)
		dumpBucketUsage(f, d.Index.Categories)
	}
	f.DumpStream("mtime", meta.Time{Time: d.Rec.Mtime}.Gmtime())
	f.DumpStream("creation_time", info.CreationTime.Gmtime())
	f.OpenObjectSection("bucket_quota")
	info.Quota.Dump(f, rel)
	f.CloseSection()
	if d.Tags != nil {
		// RGWObjTags::dump
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_tag.cc#L59-L66 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_tag.cc#L59-L66 at v20.2.4):
		// each tag's key is its field name, in multimap order. A key is any
		// bytes a tagger chose, which the formatter escapes
		// (docs/ceph-upstream-bugs.md, "radosgw writes a bucket tag's key as a
		// member name, unescaped, in the admin bucket stats").
		f.OpenObjectSection("tagset")
		for _, t := range d.Tags.Tags {
			f.DumpString(t.Key, t.Value)
		}
		f.CloseSection()
	}
	if rel >= denc.Tentacle {
		f.DumpInt("read_tracker", int64(d.Rec.Version.Ver)) //nolint:gosec // dump_int of objv_tracker.read_version.ver
	}
	f.CloseSection()
}

// linkBucket is RGWOp_Bucket_Link::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L142-L170),
// which sends no body. Forwarding to the metadata master is multisite's.
func linkBucket(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewLinkBucket()
	o.UID = uidArg(a)
	o.AccountID, _ = a.String("account-id", "")
	o.Bucket, _ = a.String("bucket", "")
	o.BucketID = a.Selector("bucket-id")
	o.NewBucketName, _ = a.String("new-bucket-name", "")
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// unlinkBucket is RGWOp_Bucket_Unlink::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L186-L209),
// which sends no body. gone-only is rgw-go's own argument (UnlinkBucket.GoneOnly).
func unlinkBucket(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewUnlinkBucket()
	o.UID = uidArg(a)
	o.AccountID, _ = a.String("account-id", "")
	o.Bucket, _ = a.String("bucket", "")
	fl := &flags{a: a}
	o.GoneOnly = fl.destructive("gone-only")
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// removeBucket is RGWOp_Bucket_Remove::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L225-L248),
// which sends no body. purge-objects and bypass-gc delete, so a value
// get_bool cannot parse, which radosgw takes as false, and an empty one,
// which it takes as true, are refused after the cap check
// (docs/differences.md, "The admin bucket routes refuse a boolean argument
// they cannot parse").
func removeBucket(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewRemoveBucketAdmin()
	o.Bucket, _ = a.String("bucket", "")
	o.Tenant = a.Selector("tenant")
	fl := &flags{a: a}
	o.PurgeObjects = fl.destructive("purge-objects")
	o.BypassGC = fl.destructive("bypass-gc")
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// setBucketQuota is RGWOp_Set_Bucket_Quota::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L266-L328),
// which sends no body. The quota arguments are read whether or not the
// request has a body, and one that does not parse is refused after the cap
// check, as on the user quota route.
func setBucketQuota(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := op.NewSetBucketQuota()
	o.UID, o.UIDGiven = meta.ParseUserID(a.UserSelector("uid")), a.Has("uid")
	o.Bucket, o.BucketGiven = a.String("bucket", "")
	fl := &flags{a: a}
	o.Params.MaxObjects = quotaInt(a, fl, "max-objects")
	o.Params.MaxSize = quotaInt(a, fl, "max-size")
	o.Params.MaxSizeKB = quotaInt(a, fl, "max-size-kb")
	o.Params.Enabled = fl.ptr("enabled")
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// getBucketPolicy is RGWOp_Get_Policy::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L78-L92):
// the policy in a "policy" section, its flusher started
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L972-L978).
func getBucketPolicy(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	o := op.NewGetBucketPolicyAdmin()
	o.Bucket, _ = q.Args.String("bucket", "")
	o.Object, _ = q.Args.String("object", "")
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	rel := r.Env.Zone.Release()
	return WriteBody(w, r, q, func(f formatter.Formatter) {
		f.OpenObjectSection("policy")
		o.Result.Dump(f, rel)
		f.CloseSection()
	})
}

// removeObject is RGWOp_Object_Remove::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_bucket.cc#L376-L390),
// which sends no body.
func removeObject(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	o := op.NewRemoveObjectAdmin()
	o.Bucket, _ = q.Args.String("bucket", "")
	o.Object, _ = q.Args.String("object", "")
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}
