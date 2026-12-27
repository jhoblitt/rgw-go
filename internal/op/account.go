package op

import (
	"context"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// AccountRecord is an account as the metadata store returns it:
// RGWAccountInfo with the object's xattrs and version.
type AccountRecord struct {
	Info    meta.AccountInfo
	Attrs   map[string][]byte
	Version meta.ObjVersion
	Mtime   time.Time
}

// PutAccountOptions is store_account's exclusive flag.
type PutAccountOptions struct{ Exclusive bool }

// AccountStore is the account reads, the admin API's writes and indexes
// (driver/rados/account.cc), and the AccountName authz.AccountLookup needs.
type AccountStore interface {
	// GetAccount returns the account with id, or ErrNoSuchEntity.
	GetAccount(ctx context.Context, id string) (*AccountRecord, error)
	// GetAccountUncached is GetAccount past the store's cache.
	GetAccountUncached(ctx context.Context, id string) (*AccountRecord, error)
	// GetAccountByName and GetAccountByEmail follow the name and email index
	// objects
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L200-L240),
	// the email matched case-insensitively; an index that names no account
	// is ErrNoSuchEntity.
	GetAccountByName(ctx context.Context, tenant, name string) (*AccountRecord, error)
	GetAccountByEmail(ctx context.Context, email string) (*AccountRecord, error)
	// PutAccount is rgwrados::account::write
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L242-L392):
	// old is the record before the change (nil on create). Each refusal comes
	// before anything is written:
	//   - an id that differs from old's is ErrInvalidArgument;
	//   - a name (in its tenant) or an email that differs from old's and that
	//     any index entry holds is ErrAccountAlreadyExists, whoever the entry
	//     names: another account, a user (users and accounts share the email
	//     index,
	//     https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L102-L114),
	//     or this account when old does not list it. An entry naming an account
	//     that no longer holds that name or email counts as none, and the name
	//     and email rec holds, changed or not, are refused when another holds
	//     them. Both are claimed before the account is written, and a create
	//     first writes the account with neither, which it removes on a refused
	//     claim (docs/differences.md);
	//   - Exclusive over a stored id is ErrAccountAlreadyExists;
	//   - a non-zero rec.Version that differs from the stored version is
	//     ErrConcurrentModification; a zero one writes only as a create.
	// The write leaves rec.Version at {2, a fresh tag} for a new account, which
	// a create writes twice, and at {Ver+1, the same tag} over a stored one, as
	// cls_version_inc counts, and drops old's name and email entries only where they still name this account.
	PutAccount(ctx context.Context, rec *AccountRecord, old *meta.AccountInfo, opts PutAccountOptions) error
	// RemoveAccount is
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L394-L438.
	// It refuses with ErrBucketNotEmpty and radosgw's message while the account
	// has a role, a group, an OpenID Connect provider or a topic, and refuses a
	// zero rec.Version or a name or email redirect it cannot read.
	RemoveAccount(ctx context.Context, rec *AccountRecord) error
	// The users index "users.<account>" (driver/rados/users.cc): AddAccountUser
	// is add with exclusive=false and no limit, keyed by the display name;
	// RemoveAccountUser removes that key; ListAccountUsers returns user ids.
	// cls_user keys the index by the display name lowercased
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/user/cls_user.cc#L511-L518),
	// so names differing only in case share an entry. Removing a key the index
	// lacks is ErrNoSuchKey, the ENOENT radosgw's remove_user does not ignore.
	// A listing returns the entries after marker, at most maxIDs and never more
	// than cls_user's 1000; next is the last key returned when more remain,
	// else "".
	AddAccountUser(ctx context.Context, accountID string, info meta.UserInfo) error
	RemoveAccountUser(ctx context.Context, accountID, displayName string) error
	// KeepAccountUser adds the entry AddAccountUser wrote again when a refused
	// create of the user, which rested on the same entry, has removed it since.
	// ReleaseAccountUser is such a create's: it removes info's entry, unless the
	// user who is there is in the account under that display name.
	KeepAccountUser(ctx context.Context, accountID string, info meta.UserInfo) error
	ReleaseAccountUser(ctx context.Context, accountID string, info meta.UserInfo) error
	ListAccountUsers(ctx context.Context, accountID, marker string, maxIDs uint32) (ids []string, next string, err error)
	// AccountName is GetAccount(ctx, id).Info.Name: what an ACL owner or
	// grantee naming an account resolves to.
	AccountName(ctx context.Context, id string) (string, error)
}
