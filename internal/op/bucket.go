package op

import (
	"context"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// BucketRecord is a bucket as stored: entry point, instance, the instance's
// xattrs (ACL, policy and tags among them) and both cls_versions.
type BucketRecord struct {
	EntryPoint meta.BucketEntryPoint
	Info       meta.BucketInfo
	Attrs      map[string][]byte
	Version    meta.ObjVersion // of the instance
	EPVersion  meta.ObjVersion // of the entry point
	Mtime      time.Time
}

// CreateBucketParams is what CreateBucket needs to lay a bucket out.
type CreateBucketParams struct {
	Tenant, Name string
	Owner        meta.Owner
	Zonegroup    string
	Placement    meta.PlacementRule
	// Attrs are the instance xattrs to write, the ACL among them.
	Attrs map[string][]byte
	Quota meta.Quota
	// ObjectLock is create_bucket's obj_lock_enabled: the instance is
	// written with BUCKET_VERSIONED and BUCKET_OBJ_LOCK_ENABLED, and its
	// object lock is RGWObjectLock(), enabled with no rule.
	ObjectLock bool
	// Exclusive asks for an exclusive create, which every create is: see
	// BucketStore.CreateBucket for an existing name.
	Exclusive bool
	// Exists is that the caller has read a bucket of the name. Nothing is
	// created then: a store with a metadata cache reads the bucket past it, and
	// answers as for any name that exists, or ErrNoSuchBucket when the bucket
	// has gone since.
	Exists bool
	// Limit is the most buckets the owner may have, nil for no limit.
	Limit *BucketLimit
}

// BucketLimit is an owner's limit of Max buckets, which had room for one more
// when Counted was taken. The store holds the new bucket to it as it lists it
// for the owner, before anybody can use the bucket, so that creations that
// counted at the same moment cannot all have the room: one that finds none left
// is ErrTooManyBuckets, with nothing of its bucket kept.
type BucketLimit struct {
	Max     int
	Counted BucketCount
}

// ListObjectsParams is one page of a listing over the bucket index.
type ListObjectsParams struct {
	Prefix    string
	Delimiter string
	// Marker is the key name, in NS, to start after; "" starts at the
	// beginning.
	Marker string
	// MarkerInstance is the version of Marker to start after, a
	// version-id-marker as sent. In a versions listing with a Marker, ""
	// starts past every version of Marker, as S3 does for a key-marker
	// alone, where radosgw lists them again (docs/differences.md, "A versions
	// listing starts after every version of a key-marker given alone");
	// "null" starts after the null version, a null delete marker included
	// (docs/differences.md, "A versions listing resumes after the null delete
	// marker its version-id-marker names"), or past every version when there
	// is none; an instance starts after that version, or past every version
	// of Marker when it is gone, as cls_rgw resolves its start key
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L358-L390 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L408-L440 at v20.2.4).
	MarkerInstance string
	// RelistMarker starts a versions listing whose Marker has no
	// MarkerInstance at Marker's first version, as cls_rgw starts after the
	// plain key of a start key without an instance, rather than past every
	// version of Marker. radosgw's list-type=2 form with versions reads its
	// continuation-token so and no version token
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L1771-L1777 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L1874-L1880 at v20.2.4).
	RelistMarker bool
	MaxKeys      int
	// NS is the index namespace: "" for objects, "multipart" for uploads.
	NS string
	// ListVersions returns every version and delete marker.
	ListVersions bool
	// AllowUnordered is radosgw's non-standard allow-unordered: the shards
	// are listed one after another rather than merged, which no delimiter
	// can accompany (ErrInvalidArgument) and which yields no common
	// prefixes.
	AllowUnordered bool
	// NameFilter, when set, is RGWRados::Bucket::ListParams::
	// access_list_filter: a name in NS it refuses is skipped, uncounted, after
	// the page's next marker has moved past it, as list_objects_ordered and
	// list_objects_unordered skip it
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2003-L2009
	// and
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2297-L2303 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2106-L2112
	// and
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2400-L2406 at v20.2.4).
	// A name the delimiter rolls into a common prefix still forms it, where
	// radosgw refuses the prefix itself (docs/differences.md,
	// "ListMultipartUploads keeps the common prefixes radosgw drops").
	// ListUploads passes meta.IsMultipartMeta, radosgw's MultipartMetaFilter.
	NameFilter func(name string) bool
}

// ObjectEntry is one bucket index entry as a listing returns it.
type ObjectEntry struct {
	Key              meta.ObjKey
	Size             uint64
	Mtime            time.Time
	ETag             string
	Owner            meta.Owner
	OwnerDisplayName string
	StorageClass     string
	// IsLatest, DeleteMarker and Exists are the versioned-listing flags.
	IsLatest     bool
	DeleteMarker bool
	Exists       bool
	// Appendable is that the object was written by AppendObject, which the
	// listings render as its Type.
	Appendable bool
	// VersionedEpoch is the entry's versioned_epoch, the OLH epoch its
	// version was linked at, 0 for an unversioned object.
	VersionedEpoch uint64
	// Category is the entry's RGWObjCategory, as cls/rgw names them.
	Category uint8
	// WriteTag is the write tag of the object's head where the listing read it
	// for the other fields, and the index entry's otherwise.
	WriteTag string
	// Indexed is the write the bucket index holds for the entry, also where
	// the listing answered the other fields from the object's head.
	Indexed IndexedWrite
}

// IndexedWrite is what a bucket index entry says of the write it indexes: the
// write tag the object's head carries as user.rgw.idtag until its attrs or
// its data are written again, the ETag and the mtime. An entry whose first
// write has prepared and not completed does not exist, and has none of them.
type IndexedWrite struct {
	Exists bool
	Tag    string
	ETag   string
	Mtime  time.Time
	// Pending is the write tags of the ops pending on the entry.
	Pending []string
}

// ListObjectsResult is one page of a listing.
type ListObjectsResult struct {
	Entries        []ObjectEntry
	CommonPrefixes []string
	Truncated      bool
	// NextMarker is the marker for the next page when Truncated: the name,
	// in ListObjectsParams.NS, of the last entry the listing visited before
	// the page filled, a name rolled into a common prefix already counted
	// included, or of the last common prefix counted, as radosgw records it
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L2011-L2014 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2101-L2104 at v20.2.4).
	NextMarker string
	// NextMarkerInstance is that entry's instance: "null" for the null
	// version, as S3's NextVersionIdMarker names it
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L1817-L1825 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L1920-L1928 at v20.2.4),
	// and empty for an unversioned object and a common prefix. A listing
	// resumes after the page with NextMarker and NextMarkerInstance copied
	// back unchanged as Marker and MarkerInstance. A caller that deletes what
	// it lists restarts each page from an empty marker instead, or lists until
	// a pass finds nothing: a marker whose version is gone starts past the
	// rest of its name.
	NextMarkerInstance string
}

// BucketStore reads and writes bucket entry points and instances and lists
// the bucket index.
type BucketStore interface {
	GetBucket(ctx context.Context, tenant, name string) (*BucketRecord, error)
	// GetBucketUncached is GetBucket read past the store's metadata cache, for
	// a decision nothing undoes: a gateway that missed another's change keeps
	// the old record cached until the entry expires.
	GetBucketUncached(ctx context.Context, tenant, name string) (*BucketRecord, error)
	GetBucketInstance(ctx context.Context, id meta.BucketID) (*BucketRecord, error)
	// GetBucketInstanceUncached is GetBucketInstance as GetBucketUncached is
	// GetBucket. A cached record of another version than it reads is dropped, so
	// that the next request has the current one.
	GetBucketInstanceUncached(ctx context.Context, id meta.BucketID) (*BucketRecord, error)
	// CreateBucket writes the instance and the entry point exclusively, as
	// RGWRados::create_bucket always does. When the name exists, Exclusive or
	// not, it returns the EXISTING record together with ErrBucketAlreadyExists,
	// as create_bucket re-reads and returns the bucket it lost to
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2417-L2449 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L2525-L2557 at v20.2.4),
	// so the op can compare owners; it never re-links the name to a new
	// instance.
	CreateBucket(ctx context.Context, p CreateBucketParams) (*BucketRecord, error)
	// DeleteBucket removes the instance, the entry point and the user's list
	// entry; a bucket with objects fails with ErrBucketNotEmpty, and one
	// whose zonegroup meta.ZoneGroup.Equals does not take for this one with
	// ErrPermanentRedirect, before the store reads its index or removes
	// anything: rgw-go has no zonegroup to leave its objects to. A bucket the
	// store finds another name of is ErrNamedElsewhere, with nothing deleted; it
	// may look only where the bucket's own records give it cause. An upload whose
	// abort loses to its arriving parts on every try is ErrConcurrentModification:
	// the bucket stays, without the uploads aborted before that one. Only success,
	// ErrNoSuchKey and ErrNoSuchBucket say that the bucket is gone. A refusal does
	// not say that it is there: beside another removal that removes the bucket
	// whole, this one can end with ErrNamedElsewhere, ErrBucketNotEmpty or
	// ErrRemovalRaced (docs/differences.md, "A bucket delete refuses a bucket whose
	// index counts an entry no listing shows").
	DeleteBucket(ctx context.Context, rec *BucketRecord) error
	// DeleteBucketAuthorized is DeleteBucket for a request that was let through
	// on rec: a bucket found changed since is deleted only once allowed lets the
	// record read again through, and allowed's error is the answer otherwise,
	// with nothing deleted. The bucket may be another owner's by then.
	DeleteBucketAuthorized(ctx context.Context, rec *BucketRecord, allowed func(now *BucketRecord) error) error
	// ClaimRemoval claims rec for a removal that deletes what the bucket
	// holds first, and returns it carrying the claim, RemovingAttr, whose
	// value is new to each. It writes the claim under rec.Version, so a
	// bucket changed since rec was read is ErrConcurrentModification with
	// nothing claimed, and one a live rename marks ErrRenamePending. While the
	// bucket is claimed, ChangeBucketOwner and ChownBucket refuse it, until the
	// claim is dead (RemovalClaimDead). A claim another removal left is taken
	// over, and that removal, if it still runs, must find its own gone. A bucket
	// whose id another name loads, or may, is ErrNamedElsewhere and unclaimed.
	ClaimRemoval(ctx context.Context, rec *BucketRecord) (*BucketRecord, error)
	// RenewRemoval writes the claim rec carries again at the time now, once it
	// is RemovalClaimRenew old, under rec.Version, and returns the bucket as
	// written, or rec while the claim is younger. A bucket changed since rec was
	// read is ErrConcurrentModification.
	RenewRemoval(ctx context.Context, rec *BucketRecord) (*BucketRecord, error)
	// ReleaseRemoval clears the claim rec carries while it is still the
	// bucket's, logging what it cannot clear.
	ReleaseRemoval(ctx context.Context, rec *BucketRecord)
	// RemoveDamagedVersions removes the versions of key's name that rec's
	// index lists and holds no other entry of, whose data is gone, as a purge
	// that took the versioned bucket for an unversioned one leaves them, and
	// returns how many it removed. DeleteObject finds no such version, nor,
	// while one is next below it, a version that is whole.
	RemoveDamagedVersions(ctx context.Context, rec *BucketRecord, key meta.ObjKey) (int, error)
	// DeleteBucketPurged is DeleteBucket for a bucket a purge has claimed and
	// emptied, which hold answers before each page of uploads it aborts and
	// before the bucket goes, its error ending the removal: the bucket goes
	// without DeleteBucket's check of the index for entries no listing shows, once
	// the store has removed the objects those entries name, which radosgw's removal
	// leaves. A bucket whose claim is no longer the one hold
	// answered, or, with owner, that another owner has been given since, is
	// ErrRemovalRaced and stays.
	DeleteBucketPurged(ctx context.Context, hold BucketHold, owner *meta.Owner) error
	// EndCreation ends the creation of b for owner that has not given the bucket
	// its name, and reports whether nothing of b is left but the entry in owner's
	// list. A creation that still runs starts again with another instance. One
	// that has its name, and a bucket without an index, written since its creation or
	// of another owner, is left, and one that another is ending is
	// ErrConcurrentModification.
	EndCreation(ctx context.Context, owner meta.Owner, b meta.BucketID) (bool, error)
	// UnlinkRemovedBucket removes owner's list entry for b, a bucket whose
	// instance is gone. An entry naming another instance stays.
	UnlinkRemovedBucket(ctx context.Context, owner meta.Owner, b meta.BucketID) error
	// RelistUnlisted lists again, for a purge, every version the store
	// recorded as left in no listing, however recent its record, so that
	// the purge's listing deletes it, and returns how many it listed.
	RelistUnlisted(ctx context.Context, rec *BucketRecord) (int, error)
	// PutBucketInfo rewrites the instance from rec.Info, guarded by rec.Version.
	PutBucketInfo(ctx context.Context, rec *BucketRecord) error
	// PutBucketAttrs sets and removes instance xattrs, guarded by rec.Version.
	PutBucketAttrs(ctx context.Context, rec *BucketRecord, set map[string][]byte, rm []string) error
	ListObjects(ctx context.Context, rec *BucketRecord, p ListObjectsParams) (ListObjectsResult, error)
}
