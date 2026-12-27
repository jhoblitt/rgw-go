package op

import (
	"context"
	"errors"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// UserRecord is a user as stored: the info object, its xattrs and the
// cls_version the metadata cache tracks.
type UserRecord struct {
	Info    meta.UserInfo
	Attrs   map[string][]byte
	Version meta.ObjVersion
	Mtime   time.Time
}

// PutUserOptions guards a PutUser.
type PutUserOptions struct {
	// Exclusive fails with ErrUserAlreadyExists when the user exists.
	Exclusive bool
	// Create stores the user only when no user of the id is there, compared in
	// the op that writes it: ErrUserAlreadyExists. Unlike Exclusive it is a
	// condition of the user's object alone, so an index a gone user of the id
	// left is written over. A refusal, joined with ErrUserNotStored, gives up
	// what the write claimed, but for what the user who is there holds.
	Create bool
	// Named is the key the request names. Its index is written though the stored
	// user has the key: an earlier write may have stored the user and failed
	// before the index.
	Named NamedKey
	// IfVersion, when non-nil with a non-zero Ver, fails with
	// ErrConcurrentModification unless the stored version matches.
	IfVersion *meta.ObjVersion
	// Mtime is stored as given, as store_user_info's mtime argument is
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L300 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L281-L282 at v20.2.4);
	// zero stores the current time
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_core.cc#L508-L510 at both tags),
	// as for every admin write, since RadosUser::store_user passes none
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L269-L276 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L286-L293 at v20.2.4).
	Mtime time.Time
	// SharedEmail lets the user take an email another user's index names,
	// as radosgw lets it when rgw_user_unique_email is false: the index is
	// then written over after the user, as radosgw writes it. An email an
	// account's index names is refused whatever SharedEmail says, as
	// account emails are unique (account::write,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L312-L322 at v19.2.6
	// and v20.2.4).
	SharedEmail bool
}

// NamedKey is the access key id or the Swift key's name a request names.
type NamedKey struct{ Access, Swift string }

// ErrUserNotStored marks an error of a PutUser under PutUserOptions.Create that
// stored nothing. Without it the user may be there.
var ErrUserNotStored = errors.New("the user was not stored")

// UserStore reads and writes users and their index objects.
type UserStore interface {
	GetUser(ctx context.Context, id meta.UserID) (*UserRecord, error)
	// GetUserUncached is GetUser past the store's cache, which can miss another
	// gateway's write: for a decision that must rest on the user as stored.
	GetUserUncached(ctx context.Context, id meta.UserID) (*UserRecord, error)
	GetUserByAccessKey(ctx context.Context, key string) (*UserRecord, error)
	GetUserByEmail(ctx context.Context, email string) (*UserRecord, error)
	// PutUser writes the user, maintains the email index and the active
	// access keys' index objects, and sends the cache notify, leaving rec at
	// the version and mtime written. rec.Version and rec.Mtime are not read;
	// the version written is IfVersion's plus one under its tag, or a fresh
	// one when IfVersion is nil or its Tag empty (PutOperation::prepare,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L234-L241 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L213-L220 at v20.2.4),
	// and the mtime is opts.Mtime's. The stored version, ver and tag both, is
	// checked only when IfVersion is non-nil with a non-zero Ver, so a zero
	// IfVersion overwrites unchecked
	// (RGWObjVersionTracker::version_for_check,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L950-L955 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L974-L979 at v20.2.4;
	// obj_version's compare,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/version/cls_version_types.h#L46-L49 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/version/cls_version_types.h#L54-L57 at v20.2.4).
	// An active access key another user holds is ErrKeyExists
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L257-L270 at v19.2.6),
	// and so is any access key FindKeyHolder gives another user; each of the
	// record's access keys is claimed for the user before the user is
	// written, so of two writes giving one key id to two users one fails, and
	// a key the record drops is released after. Once the user is written, the
	// rest is done though ctx ends.
	PutUser(ctx context.Context, rec *UserRecord, opts PutUserOptions) error
	// RemoveUser removes the user's active access keys' and Swift keys' index
	// objects, its email index, its claims of its access keys and, for a user
	// outside an account, its bucket list, then the user (remove_user_info,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L551-L630 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L526-L604 at v20.2.4),
	// each index only while it names the user. What the user holds is the
	// store's own, not rec's or a cache's. A missing user is ErrNoSuchUser, and
	// one not at rec.Version, when its Ver is not 0, or written while the
	// removal runs, ErrConcurrentModification, and one whose list names a
	// bucket whose instance or entry point names the user, as a user's in an
	// account can too, ErrBucketAlreadyExists, both with the user's keys left
	// working. On any other error the user is still there, without the keys
	// already removed, and a second removal finishes.
	RemoveUser(ctx context.Context, rec *UserRecord) error
	// RefuseUnlistedBuckets is ErrBucketAlreadyExists, with the bucket's name,
	// when a record of a bucket names the user as its owner and the user's list
	// does not hold the bucket, as after an unlink. It reads every bucket. One
	// that cannot be read is the store's error.
	RefuseUnlistedBuckets(ctx context.Context, id meta.UserID) error
	// FindKeyHolder returns the user holding the access key id among its
	// keys, active or not: the user PutUser claimed it for, else, since
	// those claims do not cover every user, the user radosgw's active-key
	// index names or a stored user whose record holds the key. No holder is
	// ErrNoSuchUser.
	FindKeyHolder(ctx context.Context, id string) (meta.UserID, error)
	// ListUserBuckets pages the owner's bucket list from marker, maxEntries
	// entries, which must not be negative. A page holds fewer only when the
	// list has ended, so more, which reports whether entries remain past
	// next, comes only with a full page, and next is then not empty and past
	// marker. What remains may be entries that do not decode, which no page
	// holds, so a last page can be empty. A maxEntries of 0 lists nothing and
	// more is false, whatever remains: radosgw's listing then ends with an
	// empty next marker
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2604 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2836 at v20.2.4).
	ListUserBuckets(ctx context.Context, owner meta.Owner, marker string, maxEntries int) (ents []meta.BucketEnt, next string, more bool, err error)
	// CountUserBuckets counts the buckets in the owner's list, atMost of them
	// at the most, for a limit CreateBucketParams.Limit then carries.
	CountUserBuckets(ctx context.Context, owner meta.Owner, atMost int) (BucketCount, error)
}

// BucketCount is how many buckets an owner's list held when it was read. At is
// the store's own mark of what it read, which is of use to the store alone.
type BucketCount struct {
	N  int
	At uint64
}
