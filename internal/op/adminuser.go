package op

import (
	"context"
	"errors"
	"log/slog"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
)

// KeyType is RGWUserAdminOpState's key_type (rgw_user.h at v19.2.6 and
// v20.2.4): KEY_TYPE_SWIFT, KEY_TYPE_S3 or KEY_TYPE_UNDEFINED.
type KeyType int8

// The key types.
const (
	KeyTypeSwift     KeyType = 0
	KeyTypeS3        KeyType = 1
	KeyTypeUndefined KeyType = -1
)

// ParseKeyType is the key-type argument as the RGWOp_User_* bodies map it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L225-L233 at v19.2.6):
// "swift", "s3", and anything else undefined.
func ParseKeyType(s string) KeyType {
	switch s {
	case "swift":
		return KeyTypeSwift
	case "s3":
		return KeyTypeS3
	}
	return KeyTypeUndefined
}

// UserKeyParams is the key part of RGWUserAdminOpState
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.h#L212-L230
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.h#L340-L356 at v19.2.6).
// GenerateKey is set_generate_key, which generates whichever of AccessKey
// and SecretKey is empty. An undefined Type is Swift when a subuser is
// named and S3 otherwise (RGWAccessKeyPool::check_op,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L474-L483).
type UserKeyParams struct {
	AccessKey, SecretKey string
	Type                 KeyType
	GenerateKey          bool
	Subuser              string
	// Active is the key's active flag when the request names one.
	Active *bool
	// GenAccess and GenSecret are set_gen_access and set_gen_secret, which
	// generate the access key or the secret even when the request names one.
	GenAccess, GenSecret bool
	// subuserSet is subuser_specified: the request named a subuser, which
	// may be empty past its "<uid>:".
	subuserSet bool
}

// hasKeyOp is RGWUserAdminOpState::has_key_op: set_access_key,
// set_secret_key, set_generate_key, set_gen_access and set_gen_secret each
// set key_op.
func (p UserKeyParams) hasKeyOp() bool {
	return p.AccessKey != "" || p.SecretKey != "" || p.GenerateKey || p.GenAccess || p.GenSecret
}

// genAccess and genSecret are will_gen_access and will_gen_secret: the
// request asked for a key and named no access key or no secret, or asked
// for a generated one outright.
func (p UserKeyParams) genAccess() bool { return p.GenAccess || p.GenerateKey && p.AccessKey == "" }
func (p UserKeyParams) genSecret() bool { return p.GenSecret || p.GenerateKey && p.SecretKey == "" }

// hasSubuser is has_subuser.
func (p UserKeyParams) hasSubuser() bool { return p.subuserSet || p.Subuser != "" }

// anonymousUser is rgw_user(RGW_USER_ANON_ID).
var anonymousUser = meta.UserID{ID: AnonymousUserID}

// opUserID is the uid RGWUserAdminOpState holds once set_user_id(uid) ran:
// set_user_id ignores an id rgw_user::empty() calls empty, leaving the
// anonymous user the op state starts with
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L268-L283).
func opUserID(uid meta.UserID) meta.UserID {
	if uid.ID == "" {
		return anonymousUser
	}
	return uid
}

// userLookup is what RGWUser::init found and through which index.
type userLookup struct {
	rec                                  *UserRecord
	foundByUID, foundByEmail, foundByKey bool
}

// lookupUser is RGWUser::init's search
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1389-L1440 at v19.2.6):
// by uid unless it is the anonymous user; then, when none was found, by
// email if rgw_user_unique_email is set; then by access key. A Swift key
// is looked up through no index here: init's get_user_by_swift finds the
// key's user for the subuser and key ops, which keep Swift keys. radosgw
// treats every failed read as "not found"; a failure other than a missing
// user fails the lookup here, as its S3 error alone (storeErr).
func lookupUser(ctx context.Context, env *Env, uid meta.UserID, email, accessKey string, swift bool) (userLookup, error) {
	var l userLookup
	if uid.ID != "" && uid != anonymousUser {
		rec, err := env.Users.GetUser(ctx, uid)
		switch {
		case err == nil:
			l.rec, l.foundByUID = rec, true
			return l, nil
		case !errors.Is(err, ErrNoSuchUser):
			return l, storeErr(err)
		}
	}
	if email != "" && uniqueEmails(env) {
		rec, err := env.Users.GetUserByEmail(ctx, email)
		switch {
		case err == nil:
			l.rec, l.foundByEmail = rec, true
			return l, nil
		case !errors.Is(err, ErrNoSuchUser):
			return l, storeErr(err)
		}
	}
	if accessKey != "" && !swift {
		rec, err := env.Users.GetUserByAccessKey(ctx, accessKey)
		switch {
		case err == nil:
			l.rec, l.foundByKey = rec, true
		case !errors.Is(err, ErrNoSuchUser):
			return l, storeErr(err)
		}
	}
	return l, nil
}

// storeErr is a user store's failure as its S3 error alone. A store's error
// text can name the object it failed on, and the user stores name their
// index objects by the email or the access key id, so the chain is dropped
// before it can reach WriteError's log.
func storeErr(err error) error { return AsError(err) }

// uniqueEmails is rgw_user_unique_email, its default, true, when it cannot be
// read.
func uniqueEmails(env *Env) bool {
	if env.Conf == nil {
		return true
	}
	unique, err := env.Conf.Bool("rgw_user_unique_email")
	return err != nil || unique
}

// confInt reads an integer option, def when it cannot be read.
func confInt(env *Env, name string, def int64) int64 {
	if env.Conf == nil {
		return def
	}
	v, err := env.Conf.Int64(name)
	if err != nil {
		return def
	}
	return v
}

// DefaultMaxBuckets is rgw_user_max_buckets, the max-buckets a created user
// gets when the request names none (RGW_DEFAULT_MAX_BUCKETS by default).
func DefaultMaxBuckets(env *Env) int32 {
	return int32(confInt(env, "rgw_user_max_buckets", meta.DefaultMaxBuckets)) //nolint:gosec // radosgw narrows the int64 option to int32 too
}

// defaultQuota is rgw_apply_default_bucket_quota and
// rgw_apply_default_user_quota
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_quota.cc#L998-L1020 at v19.2.6):
// the rgw_<kind>_default_quota_max_objects and _max_size options, each set
// and enabling the quota when it is not negative.
func defaultQuota(env *Env, kind string) meta.Quota {
	q := meta.Quota{MaxSize: -1, MaxObjects: -1}
	if v := confInt(env, "rgw_"+kind+"_default_quota_max_objects", -1); v >= 0 {
		q.MaxObjects, q.Enabled = v, true
	}
	if v := confInt(env, "rgw_"+kind+"_default_quota_max_size", -1); v >= 0 {
		q.MaxSize, q.Enabled = v, true
	}
	return q
}

// listChunk is rgw_list_buckets_max_chunk, the page the user ops list a
// user's buckets in.
func listChunk(env *Env) int {
	return int(max(confInt(env, "rgw_list_buckets_max_chunk", 1000), 1))
}

// validTenant is rgw_validate_tenant_name
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_user.cc#L91-L101 at v19.2.6):
// every byte alphanumeric in the C locale, or '_'.
func validTenant(t string) bool {
	for _, c := range []byte(t) {
		if !isAlnum(c) && c != '_' {
			return false
		}
	}
	return true
}

func isAlnum(c byte) bool { return isCAlpha(c) || isCDigit(c) }

// maxIAMUserName is MAX_USER_NAME_LEN
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_iam.cc#L170 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_iam.cc#L173 at v20.2.4).
const maxIAMUserName = 64

// validIAMUserName is validate_iam_user_name
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_iam.cc#L172-L188 at v19.2.6):
// non-empty, at most 64 bytes, and matching [\w+=,.@-]+, where
// std::regex's \w is [A-Za-z0-9_].
func validIAMUserName(name string) bool {
	if name == "" || len(name) > maxIAMUserName {
		return false
	}
	for _, c := range []byte(name) {
		switch {
		case isAlnum(c):
		case c == '_' || c == '+' || c == '=' || c == ',' || c == '.' || c == '@' || c == '-':
		default:
			return false
		}
	}
	return true
}

// requesterIsSystem is s->user->get_info().system, which the create and
// modify bodies require before a request may set the system flag.
func requesterIsSystem(r *Request) bool {
	return r.Identity.User != nil && r.Identity.User.System != 0
}

// checkPlacement is driver->valid_placement over the default-placement
// argument: a rule the zone has no placement or storage class for is
// EINVAL
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L253-L261 at v19.2.6).
func checkPlacement(env *Env, rule *meta.PlacementRule) error {
	if rule == nil {
		return nil
	}
	if _, err := env.Zone.Placement(*rule); err != nil {
		return ErrInvalidArgument
	}
	return nil
}

// accountLink is users_entry, what decides whether a write links or
// unlinks the user in its account's users index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L157-L171 at v19.2.6):
// the account, the path and the display name.
type accountLink struct{ account, path, name string }

func linkOf(info *meta.UserInfo) accountLink {
	if info == nil || info.AccountID == "" {
		return accountLink{}
	}
	return accountLink{info.AccountID, info.Path, info.DisplayName}
}

// accountNameTaken is PutOperation::prepare's check before a user is
// linked under a display name
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L272-L290 at v19.2.6):
// some other user of the account holds the name, compared as cls_user keys
// it, lowercased. The AccountStore names no user by display name, so the
// account's users are read one by one, past the store's cache.
func accountNameTaken(ctx context.Context, env *Env, info *meta.UserInfo) (bool, error) {
	marker := ""
	for {
		ids, next, err := env.Accounts.ListAccountUsers(ctx, info.AccountID, marker, 1000)
		if err != nil {
			return false, storeErr(err)
		}
		for _, id := range ids {
			if id == info.UserID.ID {
				continue
			}
			rec, err := env.Users.GetUserUncached(ctx, meta.UserID{Tenant: info.UserID.Tenant, ID: id})
			if errors.Is(err, ErrNoSuchUser) {
				continue
			}
			if err != nil {
				return false, storeErr(err)
			}
			if rgwtext.EqualFold(rec.Info.DisplayName, info.DisplayName) {
				return true, nil
			}
		}
		if next == "" {
			return false, nil
		}
		marker = next
	}
}

// writeUser stores rec.Info over old, a modify checked against the version it
// read, and without old only where no user is (PutUserOptions.Create). radosgw's
// RGWUser::update stores a new user without a condition, over one that another
// create made since it looked
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1500 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L1505 at v20.2.4;
// docs/differences.md, "A user create never writes over a user"). A
// display name another user of the account holds refuses the write with exists,
// radosgw's EEXIST as the op translates it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L272-L290 at v19.2.6).
//
// The account users index is written around the user, in an order a write
// that stops anywhere leaves safe and a later write completes: the user's
// entry is added before the user is stored, on every write that leaves it
// in an account, and the old entry is removed after, only when its key,
// the display name lower-cased, changed. So an account member always has
// an entry, which holds off the account's removal, and a retry, or any
// later write of the user, adds a missing one. radosgw links the user
// after storing it and only when the link changed
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L295
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L360-L375;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L274
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L340-L355 at v20.2.4),
// so a write that stops between leaves a member without an entry for good
// (docs/ceph-upstream-bugs.md, "radosgw's user write can leave an account
// member out of the account's users index"). A stop between the user's
// store and the old entry's removal leaves that entry naming the user
// under its old name; it holds nothing off but the account's removal,
// which the user's membership holds off anyway, and every reader skips it
// once the user is gone. Nothing is undone on a failure, but for a create that
// was refused: its entry goes (ReleaseAccountUser), so a create that stores the
// user looks at its own again. A create goes on without its client, as what it
// would have to give up may land after it has. Every error is storeErr's.
func writeUser(ctx context.Context, env *Env, rec *UserRecord, old *meta.UserInfo, exists *Error, named NamedKey) error {
	opts := PutUserOptions{Named: named, SharedEmail: !uniqueEmails(env)}
	if old != nil {
		opts.IfVersion = &rec.Version
	} else {
		opts.Create = true
	}
	return writeUserWith(ctx, env, rec, old, exists, opts)
}

// writeUserWith is writeUser with the user's write under opts.
func writeUserWith(ctx context.Context, env *Env, rec *UserRecord, old *meta.UserInfo, exists *Error, opts PutUserOptions) error {
	if opts.Create {
		if err := ctx.Err(); err != nil {
			return storeErr(err)
		}
		ctx = context.WithoutCancel(ctx)
	}
	newLink, oldLink := linkOf(&rec.Info), linkOf(old)
	joins := opts.Create && newLink != (accountLink{})
	release := func() {
		if !joins {
			return
		}
		if err := env.Accounts.ReleaseAccountUser(ctx, rec.Info.AccountID, rec.Info); err != nil {
			slog.WarnContext(ctx, "leaving the entry of a refused create in its account's list of users",
				slog.String("user", rec.Info.UserID.String()), slog.String("account", rec.Info.AccountID), slog.Any("error", storeErr(err)))
		}
	}
	if newLink != (accountLink{}) {
		taken, err := accountNameTaken(ctx, env, &rec.Info)
		if err != nil {
			return err
		}
		if taken {
			return exists
		}
		if err := env.Accounts.AddAccountUser(ctx, rec.Info.AccountID, rec.Info); err != nil {
			release()
			return storeErr(err)
		}
	}
	if err := env.Users.PutUser(ctx, rec, opts); err != nil {
		if errors.Is(err, ErrUserNotStored) {
			release()
		}
		return storeErr(err)
	}
	if joins {
		if err := env.Accounts.KeepAccountUser(ctx, rec.Info.AccountID, rec.Info); err != nil {
			return storeErr(err)
		}
	}
	if oldLink != (accountLink{}) && (oldLink.account != newLink.account || !rgwtext.EqualFold(oldLink.name, newLink.name)) {
		err := env.Accounts.RemoveAccountUser(ctx, old.AccountID, old.DisplayName)
		if err != nil && !errors.Is(err, ErrNoSuchKey) {
			return storeErr(err)
		}
	}
	return nil
}

// CreateUser is RGWOp_User_Create and RGWUserAdminOp_User::create
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L133-L285,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1744-L1918
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2410-L2442 at v19.2.6).
// Cap users=write.
type CreateUser struct {
	AdminOp
	// UID carries the tenant argument already, as the handler applies it.
	UID         meta.UserID
	DisplayName string
	Email       string
	Key         UserKeyParams
	// Caps is the user-caps argument, ';'-separated.
	Caps      string
	Suspended *bool
	// MaxBuckets is nil for DefaultMaxBuckets; the REST body sets it only
	// when it differs from that, a negative value as -1.
	MaxBuckets  *int32
	System      *bool
	AccountRoot *bool
	// UserOpMask is the op-mask argument; the field cannot be OpMask, the
	// Op method.
	UserOpMask       *uint32
	DefaultPlacement *meta.PlacementRule
	// PlacementTags is nil when the request names none.
	PlacementTags []string
	AccountID     string
	Path          string
	Result        meta.UserInfo
}

// NewCreateUser returns a CreateUser with no key type named.
func NewCreateUser() *CreateUser { return &CreateUser{Key: UserKeyParams{Type: KeyTypeUndefined}} }

// Name is create_user.
func (o *CreateUser) Name() string { return "create_user" }

// VerifyPermission is RGWOp_User_Create::check_caps.
func (o *CreateUser) VerifyPermission(_ context.Context, r *Request) error {
	return CheckCaps(r, "users", meta.CapWrite)
}

// Execute runs the body's own refusals, then RGWUser::init, add's
// user_add_helper and check_op, and execute_add. radosgw sends no message
// with these errors, as create passes add no message sink.
func (o *CreateUser) Execute(ctx context.Context, r *Request) error {
	env := r.Env
	if o.System != nil && *o.System && !requesterIsSystem(r) {
		return ErrInvalidArgument
	}
	if err := checkPlacement(env, o.DefaultPlacement); err != nil {
		return err
	}
	uid := opUserID(o.UID)
	l, err := lookupUser(ctx, env, uid, o.Email, o.Key.AccessKey, o.Key.Type == KeyTypeSwift)
	if err != nil {
		return err
	}
	switch {
	case l.rec != nil && l.rec.Info.UserID == uid:
		if err := finishKey(ctx, env, l.rec, o.Key); err != nil {
			return err
		}
		return ErrUserAlreadyExists
	case l.foundByEmail:
		return ErrEmailExists
	case l.foundByKey:
		return ErrKeyExists
	}
	if o.DisplayName == "" || uid == anonymousUser {
		return ErrInvalidArgument
	}
	if !validTenant(uid.Tenant) {
		return ErrInvalidTenantName
	}
	if meta.ValidAccountID(uid.ID) || meta.ValidAccountID(uid.Tenant) {
		return ErrInvalidArgument
	}

	info := meta.NewUserInfo()
	info.UserID = uid
	info.DisplayName = o.DisplayName
	info.Type = meta.IdentityRGW
	info.Email = o.Email
	info.MaxBuckets = DefaultMaxBuckets(env)
	if o.MaxBuckets != nil {
		info.MaxBuckets = *o.MaxBuckets
	}
	if o.Suspended != nil && *o.Suspended {
		info.Suspended = 1
	}
	if o.System != nil && *o.System {
		info.System = 1
	}
	if o.UserOpMask != nil {
		info.OpMask = *o.UserOpMask
	}
	info.BucketQuota = defaultQuota(env, "bucket")
	info.UserQuota = defaultQuota(env, "user")
	if o.DefaultPlacement != nil {
		info.DefaultPlacement = *o.DefaultPlacement
	}
	if o.PlacementTags != nil {
		info.PlacementTags = o.PlacementTags
	}
	if o.AccountID != "" {
		if err := joinAccount(ctx, env, &info, o.AccountID, ErrNoSuchKey); err != nil {
			return err
		}
	}
	if o.AccountRoot != nil && *o.AccountRoot {
		if info.AccountID == "" {
			return ErrInvalidArgument
		}
		info.Type = meta.IdentityRoot
	}
	if info.AccountID != "" && !validIAMUserName(info.DisplayName) {
		return ErrInvalidArgument
	}
	if o.Path != "" {
		info.Path = o.Path
	}
	info.CreateDate = meta.Time{Time: env.Clock()}

	var named NamedKey
	if o.Key.hasKeyOp() {
		key := o.Key
		if key.Type == KeyTypeUndefined {
			key.Type = KeyTypeS3 // RGWUser::check_op's type "set by context"
		}
		var err error
		if named, err = addKey(ctx, env, &info, key); err != nil {
			if holder, herr := env.Users.GetUserByAccessKey(ctx, key.AccessKey); errors.Is(err, ErrKeyExists) && herr == nil && holder.Info.UserID == uid {
				return ErrUserAlreadyExists
			}
			return err
		}
	}
	if o.Caps != "" {
		if err := info.Caps.AddString(o.Caps); err != nil {
			return ErrInvalidCapability
		}
	}
	rec := &UserRecord{Info: info}
	if err := writeUser(ctx, env, rec, nil, ErrUserAlreadyExists, named); err != nil {
		return err
	}
	o.Result = rec.Info
	return nil
}

// finishKey indexes the key a create of the user rec names, when rec holds it
// active with the secret the create names and its access key finds nobody: a create
// that stored the user and failed at the key's index leaves it so, and the client
// sends that create again. A Swift key's index is written without a look, which
// this store has none for.
func finishKey(ctx context.Context, env *Env, rec *UserRecord, key UserKeyParams) error {
	if key.Type == KeyTypeUndefined {
		key.Type = KeyTypeS3
	}
	id, held, err := keyCheck(&rec.Info, key, key.Type)
	if err != nil || !held || key.SecretKey == "" {
		return nil //nolint:nilerr // a request that names no key the user holds has none to finish
	}
	k, named := rec.Info.AccessKeys[id], NamedKey{Access: id}
	if key.Type == KeyTypeSwift {
		k, named = rec.Info.SwiftKeys[id], NamedKey{Swift: id}
	}
	if !k.Active || k.Secret != key.SecretKey {
		return nil
	}
	if named.Access != "" {
		if _, err := env.Users.GetUserByAccessKey(ctx, id); !errors.Is(err, ErrNoSuchUser) {
			return nil //nolint:nilerr // the key is indexed, or an unread index is left to a request that names it
		}
	}
	return putUser(ctx, env, rec, named)
}

// joinAccount is execute_add's and execute_modify's account step: a valid
// id (rgw::account::validate_id) of an account in the user's tenant
// (validate_account_tenant,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1658-L1679 at v19.2.6).
// A missing account is radosgw's -ENOENT, which create answers as the
// NoSuchKey row and modify maps to NoSuchUser; missing is that answer.
func joinAccount(ctx context.Context, env *Env, info *meta.UserInfo, accountID string, missing *Error) error {
	if !meta.ValidAccountID(accountID) {
		return ErrInvalidArgument
	}
	acct, err := env.Accounts.GetAccountUncached(ctx, accountID)
	if errors.Is(err, ErrNoSuchEntity) {
		return missing
	}
	if err != nil {
		return err
	}
	if acct.Info.Tenant != info.UserID.Tenant {
		return ErrInvalidArgument
	}
	info.AccountID = accountID
	return nil
}

// ModifyUser is RGWOp_User_Modify and RGWUserAdminOp_User::modify
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L287-L438,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2017-L2228
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2444-L2475 at v19.2.6).
// Cap users=write.
type ModifyUser struct {
	AdminOp
	UID         meta.UserID
	DisplayName string
	// Email is nil when the request names none; "" clears the email.
	Email       *string
	Key         UserKeyParams
	Suspended   *bool
	MaxBuckets  *int32
	System      *bool
	AccountRoot *bool
	// UserOpMask is the op-mask argument; the field cannot be OpMask, the
	// Op method.
	UserOpMask       *uint32
	DefaultPlacement *meta.PlacementRule
	PlacementTags    []string
	AccountID        string
	Path             string
	// UserQuota and BucketQuota are set_quota_info's.
	UserQuota   *meta.Quota
	BucketQuota *meta.Quota
	Result      meta.UserInfo
}

// NewModifyUser returns a ModifyUser with no key type named.
func NewModifyUser() *ModifyUser { return &ModifyUser{Key: UserKeyParams{Type: KeyTypeUndefined}} }

// Name is modify_user.
func (o *ModifyUser) Name() string { return "modify_user" }

// VerifyPermission is RGWOp_User_Modify::check_caps.
func (o *ModifyUser) VerifyPermission(_ context.Context, r *Request) error {
	return CheckCaps(r, "users", meta.CapWrite)
}

// Execute runs the body's own refusals, then RGWUser::init, check_op and
// execute_modify; a missing user is NoSuchUser, as modify maps -ENOENT.
func (o *ModifyUser) Execute(ctx context.Context, r *Request) error {
	env := r.Env
	if o.System != nil && *o.System && !requesterIsSystem(r) {
		return ErrInvalidArgument
	}
	if err := checkPlacement(env, o.DefaultPlacement); err != nil {
		return err
	}
	uid := opUserID(o.UID)
	email := ""
	if o.Email != nil {
		email = *o.Email
	}
	l, err := lookupUser(ctx, env, uid, email, o.Key.AccessKey, o.Key.Type == KeyTypeSwift)
	if err != nil {
		return err
	}
	if err := checkFound(uid, l); err != nil {
		return err
	}
	if l.rec == nil {
		return ErrNoSuchUser
	}
	rec := l.rec
	old := rec.Info
	info := rec.Info

	if email != "" {
		if old.Email != email {
			dup, err := env.Users.GetUserByEmail(ctx, email)
			switch {
			case err == nil && dup.Info.UserID != info.UserID:
				return ErrEmailExists
			case err != nil && !errors.Is(err, ErrNoSuchUser):
				return AsError(err)
			}
		}
		info.Email = email
	} else if o.Email != nil {
		info.Email = ""
	}
	if o.DisplayName != "" {
		info.DisplayName = o.DisplayName
	}
	if o.MaxBuckets != nil {
		info.MaxBuckets = *o.MaxBuckets
	}
	if o.System != nil {
		info.System = boolU8(*o.System)
	}
	if o.UserOpMask != nil {
		info.OpMask = *o.UserOpMask
	}
	if o.BucketQuota != nil {
		info.BucketQuota = *o.BucketQuota
	}
	if o.UserQuota != nil {
		info.UserQuota = *o.UserQuota
	}
	if o.Suspended != nil {
		info.Suspended = boolU8(*o.Suspended)
		// radosgw writes the user after its buckets. Writing the suspension first
		// stops the user's requests whatever the user's own bucket list holds, and
		// whatever fails after it. Enabling a user keeps radosgw's order, so that a
		// failure leaves the user suspended.
		if *o.Suspended && old.Suspended == 0 {
			first := *rec
			first.Info.Suspended = 1
			if err := env.Users.PutUser(ctx, &first, PutUserOptions{
				IfVersion: &rec.Version, SharedEmail: !uniqueEmails(env),
			}); err != nil {
				return storeErr(err)
			}
			rec.Version = first.Version
		}
		if err := suspendBuckets(ctx, env, info.UserID, *o.Suspended); err != nil {
			return err
		}
	}
	if o.DefaultPlacement != nil {
		info.DefaultPlacement = *o.DefaultPlacement
	}
	if o.PlacementTags != nil {
		info.PlacementTags = o.PlacementTags
	}
	if o.AccountID != "" {
		if !meta.ValidAccountID(o.AccountID) {
			return ErrInvalidArgument
		}
		if info.AccountID != o.AccountID {
			if info.AccountID != "" {
				return ErrInvalidArgument // radosgw: users cannot be moved out of their account
			}
			if err := joinAccount(ctx, env, &info, o.AccountID, ErrNoSuchUser); err != nil {
				return err
			}
			// Stopped by its client between two buckets, or before the user is
			// written, an adoption would leave the account with a part of them.
			if err := ctx.Err(); err != nil {
				return storeErr(err)
			}
			ctx = context.WithoutCancel(ctx)
			if err := adoptBuckets(ctx, env, info.UserID, info.AccountID); err != nil {
				return err
			}
		}
	}
	if o.AccountRoot != nil {
		if *o.AccountRoot && info.AccountID == "" {
			return ErrInvalidArgument
		}
		info.Type = meta.IdentityRGW
		if *o.AccountRoot {
			info.Type = meta.IdentityRoot
		}
	}
	if info.AccountID != "" && !validIAMUserName(info.DisplayName) {
		return ErrInvalidArgument
	}
	if o.Path != "" {
		info.Path = o.Path
	}
	var named NamedKey
	if o.Key.hasKeyOp() {
		key := o.Key
		if key.Type == KeyTypeUndefined {
			key.Type = KeyTypeS3
		}
		var err error
		if named, err = addKey(ctx, env, &info, key); err != nil {
			return err
		}
	}
	rec.Info = info
	if err := writeUser(ctx, env, rec, &old, ErrBucketAlreadyExists, named); err != nil {
		return err
	}
	o.Result = rec.Info
	return nil
}

// checkFound is RGWUser::check_op past what init found
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1515-L1546 at v19.2.6):
// the op state's uid, which init replaced with the user it found, must not be the
// anonymous user and must be the uid asked for, so a user found only through another
// user's email or access key is EINVAL; its tenant must be a valid tenant name.
func checkFound(uid meta.UserID, l userLookup) error {
	opUID := uid
	if l.rec != nil {
		opUID = l.rec.Info.UserID
	}
	if opUID == anonymousUser || opUID != uid {
		return ErrInvalidArgument
	}
	if !validTenant(opUID.Tenant) {
		return ErrInvalidTenantName
	}
	return nil
}

func boolU8(b bool) uint8 {
	if b {
		return 1
	}
	return 0
}

// eachUserBucket pages the buckets uid's own list holds,
// rgw_list_buckets_max_chunk at a time, and calls fn with each page, as the
// user ops' list_buckets loops do. The last page may be empty, and the only
// one of a list that holds no bucket is.
func eachUserBucket(ctx context.Context, env *Env, uid meta.UserID, fn func([]meta.BucketEnt) error) error {
	return eachOwnerBucket(ctx, env, meta.UserOwner(uid), fn)
}

func eachOwnerBucket(ctx context.Context, env *Env, owner meta.Owner, fn func([]meta.BucketEnt) error) error {
	marker := ""
	for {
		ents, next, more, err := env.Users.ListUserBuckets(ctx, owner, marker, listChunk(env))
		if err != nil {
			return err
		}
		if err := fn(ents); err != nil {
			return err
		}
		if !more {
			return nil
		}
		marker = next
	}
}

// suspendBuckets is the suspension step of execute_modify over
// RGWRados::set_buckets_enabled
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5332-L5368 at v19.2.6):
// every bucket gets BUCKET_SUSPENDED set or cleared, a bucket that fails is
// logged and skipped, and the last failure is the answer. radosgw ends the listing
// at a page with a failure, and leaves the later pages' buckets as they were.
//
// A bucket whose instance and entry point both name another owner is left as it
// is, where radosgw judges no owner: a rename or a link of radosgw's that stopped
// can leave the entry in the list of a user who no longer has the bucket. One
// that either names uid for is changed, as radosgw leaves the two apart as well.
// The store's cache can still name the old owner of a bucket just given to uid, so
// a bucket is left only on a record read past it. So is a listed name that loads
// no bucket, which has nothing to suspend: radosgw answers NoSuchBucket, and such
// an entry would keep its user from being suspended, or enabled, for good.
func suspendBuckets(ctx context.Context, env *Env, uid meta.UserID, suspended bool) error {
	user := meta.UserOwner(uid).String()
	foreign := func(rec *BucketRecord) bool {
		return rec.Info.Owner.String() != user && rec.EntryPoint.Owner.String() != user
	}
	var last error
	if err := eachUserBucket(ctx, env, uid, func(ents []meta.BucketEnt) error {
		for i := range ents {
			ent := &ents[i]
			rec, err := env.Buckets.GetBucket(ctx, ent.Bucket.Tenant, ent.Bucket.Name)
			if errors.Is(err, ErrNoSuchBucket) || err == nil && foreign(rec) {
				rec, err = env.Buckets.GetBucketUncached(ctx, ent.Bucket.Tenant, ent.Bucket.Name)
			}
			if errors.Is(err, ErrNoSuchBucket) {
				slog.WarnContext(ctx, "the user's bucket list names a bucket that does not exist, skipping it",
					slog.String("bucket", ent.Bucket.Name))
				continue
			}
			if err == nil && foreign(rec) {
				slog.WarnContext(ctx, "the user's bucket list names a bucket another owner holds, leaving its suspension",
					slog.String("bucket", ent.Bucket.Name))
				continue
			}
			if err == nil {
				if suspended {
					rec.Info.Flags |= meta.BucketSuspended
				} else {
					rec.Info.Flags &^= meta.BucketSuspended
				}
				err = env.Buckets.PutBucketInfo(ctx, rec)
			}
			if err != nil {
				slog.WarnContext(ctx, "could not change a bucket's suspension, skipping it",
					slog.String("bucket", ent.Bucket.Name), slog.Any("error", err))
				last = err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return last
}

// adoptBuckets is adopt_user_buckets
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1714-L1742 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L1720-L1748 at v20.2.4):
// every bucket of uid's own list chowned to the account, each loaded as
// adopt_user_bucket loads the entry's bucket
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1681-L1712,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L1687-L1718;
// loadListedBucket), and skipped when it is gone or another owner holds it.
// ChownBucket retries a lost race as adopt_user_bucket does, and refuses, so
// this skips, a round that finds the name loading another instance or the
// instance under another owner: a stale entry never hands the account
// another owner's bucket.
//
// A chown an earlier adoption stopped in has the bucket in the account's list
// alone once it took it off uid's, with the entry point still naming uid. So
// the account's list is read too, and a bucket whose entry point names uid is
// chowned again, which finishes it.
//
// Every bucket is read past the store's cache, which can still name another
// owner of one just given to uid: uid has left for the account once the move is
// done, so a bucket skipped here is adopted by no retry.
func adoptBuckets(ctx context.Context, env *Env, uid meta.UserID, accountID string) error {
	acct, err := env.Accounts.GetAccount(ctx, accountID)
	if err != nil {
		return err
	}
	owner := meta.AccountOwner(accountID)
	if err := eachUserBucket(ctx, env, uid, func(ents []meta.BucketEnt) error {
		for i := range ents {
			rec, err := loadListedBucket(ctx, env, uid, ents[i].Bucket, owner)
			if err == nil {
				err = env.BucketAdmin.ChownBucket(ctx, rec, owner, acct.Info.Name)
				// radosgw logs a failed chown at level 1
				// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1705 at v19.2.6,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L1711 at v20.2.4).
				// A refused round may have left an earlier round's writes for
				// an operator to clear.
				if errors.Is(err, ErrNoSuchBucket) {
					slog.WarnContext(ctx, "the bucket changed while it was being adopted, leaving it",
						slog.String("bucket", rec.Info.Bucket.Name), slog.String("instance", rec.Info.Bucket.ID),
						slog.Any("error", err))
				}
			}
			if err != nil && !errors.Is(err, ErrNoSuchBucket) {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	user := meta.UserOwner(uid)
	return eachOwnerBucket(ctx, env, owner, func(ents []meta.BucketEnt) error {
		for i := range ents {
			rec, err := env.Buckets.GetBucketUncached(ctx, ents[i].Bucket.Tenant, ents[i].Bucket.Name)
			if err == nil && rec.EntryPoint.Owner.String() == user.String() {
				rec.Info.Owner = user
				err = env.BucketAdmin.ChownBucket(ctx, rec, owner, acct.Info.Name)
			}
			if err != nil && !errors.Is(err, ErrNoSuchBucket) {
				return err
			}
		}
		return nil
	})
}

// loadListedBucket is RadosBucket::load_bucket over an entry of uid's bucket
// list
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L610-L637 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L631-L655 at v20.2.4):
// the instance the entry names by its id, or, for an entry that carries no
// id, the bucket its name loads. A bucket uid does not hold is
// ErrNoSuchBucket, where radosgw takes whatever it loads: a link whose
// removal of the old owner's entry failed, which radosgw logs and goes past
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L1118
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_bucket.cc#L3424-L3432 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1269
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L3510-L3518 at v20.2.4),
// leaves an entry naming the instance its new owner holds. ChownBucket
// checks the owner again in each of its rounds.
//
// A bucket to already holds, to being the owner uid's buckets go to, is one an
// adoption gave it and stopped before it removed the entry: it is answered as
// uid's, for ChownBucket to finish.
func loadListedBucket(ctx context.Context, env *Env, uid meta.UserID, b meta.BucketID, to meta.Owner) (*BucketRecord, error) {
	var rec *BucketRecord
	var err error
	if b.ID != "" {
		rec, err = env.Buckets.GetBucketInstanceUncached(ctx, b)
	} else {
		rec, err = env.Buckets.GetBucketUncached(ctx, b.Tenant, b.Name)
	}
	if err != nil {
		return nil, err
	}
	if rec.Info.Owner.String() == to.String() {
		rec.Info.Owner = meta.UserOwner(uid)
	}
	if rec.Info.Owner.User == nil || *rec.Info.Owner.User != uid {
		slog.WarnContext(ctx, "the user's bucket list names a bucket another owner holds, leaving it",
			slog.String("bucket", b.Name))
		return nil, ErrNoSuchBucket
	}
	return rec, nil
}

// GetUserInfo is RGWOp_User_Info and RGWUserAdminOp_User::info
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L72-L131,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2347-L2408 at v19.2.6).
// Cap user-info-without-keys=read or users=read.
type GetUserInfo struct {
	AdminOp
	// UID or AccessKey names the user.
	UID        meta.UserID
	AccessKey  string
	FetchStats bool
	SyncStats  bool
	Result     meta.UserInfo
	// Stats is set when FetchStats.
	Stats *Stats
	// DumpKeys says the document may show the user's keys: the requester
	// holds users=read, or is a system request or an admin
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L121-L128 at v19.2.6;
	// Squid's is_admin_of is admin || system,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L1048-L1051,
	// Tentacle's is_admin the same).
	DumpKeys bool
}

// NewGetUserInfo returns a GetUserInfo.
func NewGetUserInfo() *GetUserInfo { return &GetUserInfo{} }

// Name is get_user_info.
func (o *GetUserInfo) Name() string { return "get_user_info" }

// VerifyPermission is RGWOp_User_Info::check_caps: either cap admits.
func (o *GetUserInfo) VerifyPermission(_ context.Context, r *Request) error {
	if CheckCaps(r, "user-info-without-keys", meta.CapRead) == nil {
		return nil
	}
	return CheckCaps(r, "users", meta.CapRead)
}

// Execute is the body's check that a uid or an access key is named, then
// RGWUserAdminOp_User::info.
func (o *GetUserInfo) Execute(ctx context.Context, r *Request) error {
	env := r.Env
	if o.UID == (meta.UserID{}) && o.AccessKey == "" {
		return ErrInvalidArgument
	}
	uid := opUserID(o.UID)
	l, err := lookupUser(ctx, env, uid, "", o.AccessKey, false)
	if err != nil {
		return err
	}
	switch {
	case l.rec == nil && uid == anonymousUser:
		// init_members' keys.init refuses the anonymous op uid with EINVAL
		// before info asks whether a user was found
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L246-L264
		// and
		// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1454-L1456 at v19.2.6,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L252-L270
		// and
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L1458-L1460 at v20.2.4).
		return ErrInvalidArgument
	case l.rec == nil:
		return ErrNoSuchUser
	}
	info := l.rec.Info
	owner := meta.UserOwner(info.UserID)
	if info.AccountID != "" {
		owner = meta.AccountOwner(info.AccountID)
	}
	if o.SyncStats {
		if err := env.BucketAdmin.SyncOwnerStats(ctx, owner); err != nil {
			return err
		}
	}
	if o.FetchStats {
		st, err := env.Stats.UserStats(ctx, owner)
		if err != nil && !errors.Is(err, ErrNoSuchKey) && !errors.Is(err, ErrNotFound) {
			return err
		}
		o.Stats = &st
	}
	o.DumpKeys = CheckCaps(r, "users", meta.CapRead) == nil || r.Identity.System || r.Identity.Admin
	o.Result = info
	return nil
}

// RemoveUser is RGWOp_User_Remove and RGWUserAdminOp_User::remove
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L440-L479,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1940-L2015
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2477-L2492 at v19.2.6).
// Cap users=write.
type RemoveUser struct {
	AdminOp
	UID       meta.UserID
	PurgeData bool
}

// NewRemoveUser returns a RemoveUser.
func NewRemoveUser() *RemoveUser { return &RemoveUser{} }

// Name is remove_user.
func (o *RemoveUser) Name() string { return "remove_user" }

// VerifyPermission is RGWOp_User_Remove::check_caps.
func (o *RemoveUser) VerifyPermission(_ context.Context, r *Request) error {
	return CheckCaps(r, "users", meta.CapWrite)
}

// Execute is RGWUser::init by uid, check_op and execute_remove: the
// buckets of the user's own list refuse the removal with radosgw's EEXIST,
// the 409 BucketAlreadyExists, unless PurgeData, which removes each with
// its objects first. A bucket the list names that another owner now holds
// is left alone, and refuses the removal as well while its instance or its
// entry point names the user, as a change of owner that is under way or
// stopped leaves it. So does a bucket that names the user and is not in the list,
// PurgeData or not, before anything is removed: an unlink took it off, which is
// no leave to delete it (RefuseUnlistedBuckets). Then the user goes, and after it the user's entry in the
// account users index, an entry already gone taken as removed. radosgw
// unlinks the entry first
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L601-L610
// before
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L624 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L575-L584
// before
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L598 at v20.2.4),
// so a removal that stops between leaves a user its account's removal no
// longer sees; here a stop leaves only an entry naming a gone user, which
// every reader skips.
func (o *RemoveUser) Execute(ctx context.Context, r *Request) error {
	env := r.Env
	uid := opUserID(o.UID)
	l, err := lookupUser(ctx, env, uid, "", "", false)
	if err != nil {
		return err
	}
	if err := checkFound(uid, l); err != nil {
		return err
	}
	if l.rec == nil {
		return ErrNoSuchUser
	}
	rec := l.rec
	if o.PurgeData {
		// Before the purge takes anything.
		if err := env.Users.RefuseUnlistedBuckets(ctx, rec.Info.UserID); err != nil {
			return storeErr(err)
		}
	}
	if err := eachUserBucket(ctx, env, rec.Info.UserID, o.removeBuckets(ctx, env, rec.Info.UserID)); err != nil {
		return err
	}
	if !o.PurgeData {
		if err := env.Users.RefuseUnlistedBuckets(ctx, rec.Info.UserID); err != nil {
			return storeErr(err)
		}
	}
	if err := env.Users.RemoveUser(ctx, rec); err != nil {
		return storeErr(err)
	}
	if rec.Info.AccountID != "" {
		err := env.Accounts.RemoveAccountUser(ctx, rec.Info.AccountID, rec.Info.DisplayName)
		if err != nil && !errors.Is(err, ErrNoSuchKey) {
			return storeErr(err)
		}
	}
	return nil
}

// removeBuckets is execute_remove's handling of one page of uid's buckets.
// A listed bucket that is gone is radosgw's ENOENT from load_bucket or
// remove, which RGWUserAdminOp_User::remove answers as NoSuchUser
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L1968-L1981
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2488-L2492 at v19.2.6);
// nothing of the user is removed yet, so a retry, listing again, goes on. Here
// that is left for a bucket whose name does not load it, and a listed bucket
// that is gone is taken off the list (removeListed).
//
// Each bucket is read past the store's cache, and is left when its instance or
// its entry point names another owner, then or before any page of its purge
// (removePurged): the list still names a bucket whose link to a new owner has
// not removed the entry, or failed to.
func (o *RemoveUser) removeBuckets(ctx context.Context, env *Env, uid meta.UserID) func([]meta.BucketEnt) error {
	owner := meta.UserOwner(uid)
	return func(ents []meta.BucketEnt) error {
		if !o.PurgeData && len(ents) > 0 {
			return ErrBucketAlreadyExists
		}
		for i := range ents {
			ent := &ents[i]
			err := removeListed(ctx, env, owner, ent.Bucket)
			switch {
			case errors.Is(err, errOtherOwner):
				slog.WarnContext(ctx, "the user's bucket list names a bucket another owner holds, leaving it",
					slog.String("bucket", ent.Bucket.Name))
			case errors.Is(err, ErrNoSuchBucket):
				return ErrNoSuchUser
			case err != nil:
				return err
			}
		}
		return nil
	}
}

// removeListed removes the bucket an entry b of owner's bucket list names, its
// objects first, as its name loads it. An entry whose instance is gone, and
// which the name no longer loads either, is taken off the list.
//
// An instance of owner's that the entry names by its id and the name does not
// load is left, with ErrNoSuchBucket and a warning, whether a removal that died
// after it took the name left it or not. Its index and objects may be another
// bucket's: radosgw's rename writes the bucket, under its id, to the new name,
// of any tenant and owner, before it removes the instance under the old one
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_bucket.cc#L1137-L1183 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_bucket.cc#L1288-L1334 at v20.2.4),
// and only a read of every entry point of the zone tells whether one names the
// id. The link of the bucket by its id, which gives it back its name, makes
// that check (refuseNamedElsewhere).
//
// radosgw loads the instance by the entry's id alone, and one that is gone ends
// the user's removal each time
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_user.cc#L1970-L1981 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_user.cc#L1976-L1987 at v20.2.4).
func removeListed(ctx context.Context, env *Env, owner meta.Owner, b meta.BucketID) error {
	named, err := env.Buckets.GetBucketUncached(ctx, b.Tenant, b.Name)
	if err != nil && !errors.Is(err, ErrNoSuchBucket) {
		return err
	}
	if b.ID != "" && (named == nil || named.Info.Bucket.ID != b.ID) {
		left, lerr := env.Buckets.GetBucketInstanceUncached(ctx, b)
		switch {
		case errors.Is(lerr, ErrNoSuchBucket):
			if uerr := env.Buckets.UnlinkRemovedBucket(ctx, owner, b); uerr != nil || named == nil {
				return uerr
			}
		case lerr != nil:
			return lerr
		case left.Info.Owner.String() == owner.String():
			ended, eerr := env.Buckets.EndCreation(ctx, owner, b)
			if eerr != nil {
				return eerr
			}
			if ended {
				if uerr := env.Buckets.UnlinkRemovedBucket(ctx, owner, b); uerr != nil || named == nil {
					return uerr
				}
				break
			}
			slog.WarnContext(ctx, "the user's bucket list names a bucket its name does not load, leaving it and the user; "+
				"link the bucket by its id first, 10 minutes after a removal of it stopped, with a new bucket name if another bucket has its name; "+
				"if an unused new name is refused with BucketAlreadyExists too, another name loads the bucket: see docs/differences.md",
				slog.String("bucket", b.Name), slog.String("instance", b.ID))
			return ErrNoSuchBucket
		case named == nil:
			return errOtherOwner
		}
	}
	if err != nil {
		return err
	}
	return removePurged(ctx, env, named, &owner, false)
}

// maxListUsers is RGWUser::list's cap on max-entries.
const maxListUsers = 1000

// ListUsers is RGWOp_User_List and RGWUser::list
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rest_user.cc#L44-L70,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_user.cc#L2276-L2329 at v19.2.6):
// the keys of the "user" metadata section from Marker. Cap users=read.
type ListUsers struct {
	AdminOp
	Marker string
	// MaxEntries is 1000 by default and at most 1000.
	MaxEntries uint32
	Keys       []string
	Truncated  bool
	Count      uint64
	// NextMarker is the metadata lister's marker when Truncated, raw.
	NextMarker string
}

// NewListUsers returns a ListUsers for max-entries' default.
func NewListUsers() *ListUsers { return &ListUsers{MaxEntries: maxListUsers} }

// Name is list_user.
func (o *ListUsers) Name() string { return "list_user" }

// VerifyPermission is RGWOp_User_List::check_caps.
func (o *ListUsers) VerifyPermission(_ context.Context, r *Request) error {
	return CheckCaps(r, "users", meta.CapRead)
}

// Execute lists one page of the limit, and when the lister reports more asks
// it for none, which tells whether a user follows.
func (o *ListUsers) Execute(ctx context.Context, r *Request) error {
	left := int(min(o.MaxEntries, maxListUsers))
	marker := o.Marker
	o.Keys = nil
	for {
		keys, next, more, err := r.Env.Metadata.List(ctx, "user", marker, left)
		if err != nil && !errors.Is(err, ErrNotFound) {
			return err
		}
		o.Keys = append(o.Keys, keys...)
		o.Truncated = more
		marker = next
		if !more || left == 0 {
			break
		}
		left = 0
	}
	o.Count = uint64(len(o.Keys))
	o.NextMarker = ""
	if o.Truncated {
		o.NextMarker = marker
	}
	return nil
}
