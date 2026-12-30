package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The user store is RGWSI_User_RADOS (services/svc_user_rados.cc). A bare
// line number is v19.2.6's, and each fact cited holds at v20.2.4 too.

// userObj is a user's info object in users.uid, named by the user id
// (RGWSI_User_Module,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L41-L48;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L113-L114).
func (s *Store) userObj(id meta.UserID) sysObj {
	return sysObj{pool: s.zone.Params.UserUIDPool, oid: id.String()}
}

// keyIndexObj is an access key's index object in users.keys
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L335,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L517).
func (s *Store) keyIndexObj(key string) sysObj {
	return sysObj{pool: s.zone.Params.UserKeysPool, oid: key}
}

// keyHolderPool is the pool of rgw-go's key holder index: the key index's
// pool, in a namespace of its own beside the key index's.
func keyHolderPool(keys meta.Pool) meta.Pool {
	return meta.Pool{Name: keys.Name, NS: keys.NS + radosclient.KeyHolderNSSuffix}
}

// keyHolderObj is an access key's entry in rgw-go's key holder index,
// which holds the encoded RGWUID of the user holding the key, active or
// not. radosgw's key index names active keys alone
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L329-L339),
// so it cannot tell who holds a deactivated key.
func (s *Store) keyHolderObj(key string) sysObj {
	return sysObj{pool: keyHolderPool(s.zone.Params.UserKeysPool), oid: key}
}

// emailIndexObj is an email's index object in users.email, named by the
// lower-cased email so that a lookup matches any case
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L318-L321,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L529-L531).
func (s *Store) emailIndexObj(email string) sysObj {
	return sysObj{pool: s.zone.Params.UserEmailPool, oid: lowerASCII(email)}
}

// swiftIndexObj is a Swift key's index object in users.swift
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L347,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L540).
func (s *Store) swiftIndexObj(name string) sysObj {
	return sysObj{pool: s.zone.Params.UserSwiftPool, oid: name}
}

// bucketsSuffix is RGW_BUCKETS_OBJ_SUFFIX
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L29).
const bucketsSuffix = ".buckets"

// ownerBucketsObj is an owner's bucket list: "<uid>.buckets" in users.uid
// for a user
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L109-L113),
// "buckets.<id>" in the account pool for an account
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L44-L50 at both tags).
func (s *Store) ownerBucketsObj(owner meta.Owner) sysObj {
	if owner.User != nil {
		return sysObj{pool: s.zone.Params.UserUIDPool, oid: owner.User.String() + bucketsSuffix}
	}
	return sysObj{pool: s.zone.Params.AccountPool, oid: "buckets." + owner.Account}
}

// accountObj is an account's info object, "account.<id>" in the account
// pool
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L84-L90 at both tags).
func (s *Store) accountObj(id string) sysObj {
	return sysObj{pool: s.zone.Params.AccountPool, oid: "account." + id}
}

// mapUserErr maps a seam error from a user's objects as op.FromRADOS does
// at user scope: ENOENT is NoSuchUser, EEXIST UserAlreadyExists and
// ECANCELED, a lost version race, ConcurrentModification.
func mapUserErr(err error) error { return op.FromRADOS(err, op.ScopeUser) }

// lowerASCII is boost::to_lower in the C locale radosgw runs in, which
// lower-cases ASCII letters alone.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}

// GetUser implements op.UserStore as read_user_info
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L115-L156;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L96-L137):
// the anonymous user is NoSuchUser without a read, and a uid object
// that does not decode or names another user is radosgw's -EIO.
func (s *Store) GetUser(ctx context.Context, id meta.UserID) (*op.UserRecord, error) {
	rec, _, err := s.readUser(ctx, id, false)
	return rec, err
}

// getUserUncached is GetUser past the metadata cache, which it leaves alone.
func (s *Store) getUserUncached(ctx context.Context, id meta.UserID) (*op.UserRecord, error) {
	rec, _, err := s.readUser(ctx, id, true)
	return rec, err
}

// readUser is GetUser, past the metadata cache when past is set, with the
// version RADOS keeps for the uid object then.
func (s *Store) readUser(ctx context.Context, id meta.UserID, past bool) (*op.UserRecord, uint64, error) {
	if id.ID == op.AnonymousUserID {
		return nil, 0, fmt.Errorf("user %s: %w", id, op.ErrNoSuchUser)
	}
	v := &objv{}
	res, err := s.sysobj.read(ctx, s.userObj(id), readParams{data: true, attrs: true, meta: true, objv: v, past: past})
	if err != nil {
		return nil, 0, mapUserErr(err)
	}
	d := denc.NewDecoder(res.data)
	uo := meta.DecodeUserObject(d)
	if err := d.Err(); err != nil {
		return nil, 0, fmt.Errorf("%w: decoding user %s: %w", op.ErrInternalError, id, err)
	}
	if meta.ParseUserID(string(uo.UID)) != id {
		return nil, 0, fmt.Errorf("%w: the object of user %s names %q", op.ErrInternalError, id, uo.UID)
	}
	return &op.UserRecord{Info: uo.Info, Attrs: res.attrs, Version: v.read, Mtime: res.mtime}, res.rados, nil
}

// GetUserByAccessKey implements op.UserStore through the access key's index
// object (get_user_info_by_access_key,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L765-L777).
func (s *Store) GetUserByAccessKey(ctx context.Context, key string) (*op.UserRecord, error) {
	return s.userFromIndex(ctx, s.keyIndexObj(key))
}

// GetUserByEmail implements op.UserStore through the email's index object
// (get_user_info_by_email,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L730-L741).
func (s *Store) GetUserByEmail(ctx context.Context, email string) (*op.UserRecord, error) {
	return s.userFromIndex(ctx, s.emailIndexObj(email))
}

// userFromIndex is get_user_info_from_index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L670-L724;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L646-L700):
// the user an index object names. Accounts share users.email with users, so
// an index naming an account is NoSuchUser.
func (s *Store) userFromIndex(ctx context.Context, o sysObj) (*op.UserRecord, error) {
	uid, err := s.readIndex(ctx, o)
	if err != nil {
		return nil, err
	}
	owner := meta.ParseOwner(string(uid))
	if owner.User == nil {
		return nil, fmt.Errorf("index %s names account %s: %w", s.sysobj.hidden.name(o.pool, o.oid), uid, op.ErrNoSuchUser)
	}
	return s.GetUser(ctx, *owner.User)
}

// readIndex is read_index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L650-L668;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L626-L644):
// the RGWUID an index object holds.
func (s *Store) readIndex(ctx context.Context, o sysObj) (meta.UID, error) {
	res, err := s.sysobj.read(ctx, o, readParams{data: true})
	if err != nil {
		return "", mapUserErr(err)
	}
	d := denc.NewDecoder(res.data)
	uid := meta.DecodeUID(d)
	if err := d.Err(); err != nil {
		return "", fmt.Errorf("%w: decoding index %s: %w", op.ErrInternalError, s.sysobj.hidden.name(o.pool, o.oid), err)
	}
	return uid, nil
}

// activeKeys is the ids of the active keys in m.
func activeKeys(m map[string]meta.AccessKey) map[string]bool {
	out := make(map[string]bool, len(m))
	for id, k := range m {
		if k.Active {
			out[id] = true
		}
	}
	return out
}

// PutUser implements op.UserStore as store_user_info's PutOperation
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L189-L511;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L171-L486),
// whose old_info is the stored record unless the put is exclusive. The
// account and group user indexes it also keeps are the admin API's. Before
// the uid object, each of the record's access keys is claimed in rgw-go's
// key holder index (claimKey), a key the write gains being refused where
// another user holds it, and a new email's index object is claimed
// (claimEmail); after the uid object, each is looked at again (recheckClaim,
// recheckEmail); after the indexes, each key the stored record held that the
// new one drops is released (releaseIndex). A write that fails after a claim
// leaves the claim, which names the user and is its own to a retry; one of a
// user that was stored releases what it claimed when the user is gone
// (releaseRemoved). Under opts.Create, a write refused before it stored the user
// gives up its claims, but for what the user who is there holds
// (releaseClaims); one whose storing failed any other way keeps them, as the
// user may be there. The key opts.Named names is checked and indexed as one the
// write gains, where radosgw writes no index for a key the stored user has. What
// the write gains and drops is told from the stored
// record, read again past the cache unless the cached one is at opts.IfVersion,
// which the write checks. From the uid object's write on, a client that leaves
// does not stop the write, as it does not stop radosgw's.
func (s *Store) PutUser(ctx context.Context, rec *op.UserRecord, opts op.PutUserOptions) (failed error) {
	id := rec.Info.UserID
	var old *meta.UserInfo
	checked := opts.IfVersion != nil && opts.IfVersion.Ver != 0
	refused := opts.Create
	defer func() {
		if refused && failed != nil {
			s.releaseClaims(ctx, rec.Info)
			failed = errors.Join(failed, op.ErrUserNotStored)
		}
	}()
	if !opts.Exclusive && !opts.Create {
		cur, err := s.GetUser(ctx, id)
		if !checked || err != nil || cur.Version != *opts.IfVersion {
			cur, err = s.getUserUncached(ctx, id)
		}
		switch {
		case err == nil:
			old = &cur.Info
		case !errors.Is(err, op.ErrNoSuchUser):
			return err
		}
	}
	var oldKeys, oldSwift map[string]bool
	if old != nil {
		oldKeys, oldSwift = activeKeys(old.AccessKeys), activeKeys(old.SwiftKeys)
		delete(oldKeys, opts.Named.Access)
		delete(oldSwift, opts.Named.Swift)
	}
	if err := s.checkKeys(ctx, id, rec.Info.SwiftKeys, oldSwift, s.swiftIndexObj); err != nil {
		return err
	}
	if err := s.checkKeys(ctx, id, rec.Info.AccessKeys, oldKeys, s.keyIndexObj); err != nil {
		return err
	}
	// The claims of a write that makes the user stay when it fails: no removal
	// took the user from it, and another write that makes the same user may
	// have found them its own.
	release := old != nil || checked
	defer func() {
		if release {
			s.releaseRemoved(ctx, rec.Info)
		}
	}()
	var gained []string
	for _, key := range slices.Sorted(maps.Keys(rec.Info.AccessKeys)) {
		if !gainsKey(old, key, rec.Info.AccessKeys[key]) {
			s.keepClaim(ctx, id, key)
			continue
		}
		if err := s.claimKey(ctx, id, key); err != nil {
			return err
		}
		gained = append(gained, key)
	}
	newEmail := rec.Info.Email != "" && (old == nil || lowerASCII(rec.Info.Email) != lowerASCII(old.Email))
	var overwriteEmail *meta.ObjVersion
	if newEmail {
		var err error
		if overwriteEmail, err = s.claimEmail(ctx, id, rec.Info.Email, opts.SharedEmail); err != nil {
			return err
		}
	}

	// prepare
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L234-L241;
	// v20.2.4
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L213-L220):
	// a read version with a tag moves on by one under it, and without one the
	// write version is fresh. A read version of 0 is not checked (version_for_check,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L950-L955;
	// v20.2.4
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L974-L979).
	v := &objv{write: newWriteVersion()}
	if opts.IfVersion != nil {
		v.read = *opts.IfVersion
		if v.read.Tag != "" {
			v.write = meta.ObjVersion{Ver: v.read.Ver + 1, Tag: v.read.Tag}
		}
	}
	// A user's write abandoned to a client that leaves may land all the same,
	// and what follows it has to follow: a gained key without its index does not
	// work, and nothing later releases the index of one dropped.
	if err := ctx.Err(); err != nil {
		return mapUserErr(err)
	}
	ctx = context.WithoutCancel(ctx)
	data := encodeAt(meta.UserObject{UID: meta.UID(id.String()), Info: rec.Info}, s.release)
	mtime, err := s.sysobj.write(ctx, s.userObj(id), data, rec.Attrs, opts.Exclusive || opts.Create, opts.Mtime, v)
	refused = refused && errors.Is(err, radosclient.ErrExists)
	if err != nil {
		return mapUserErr(err)
	}
	rec.Version, rec.Mtime = v.read, mtime
	release = overwriteEmail != nil
	for _, key := range gained {
		s.recheckClaim(ctx, id, key)
	}
	if newEmail && overwriteEmail == nil {
		s.recheckEmail(ctx, id, rec.Info.Email)
	}

	// complete
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L309-L358;
	// v20.2.4
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L289-L338):
	// each new key index holds the encoded RGWUID and is written as the uid
	// object was, exclusively under opts.Exclusive or not, without a version. The email's was
	// claimed before the uid object, and is written here only over another
	// user's, as opts.SharedEmail lets.
	link := encodeAt(meta.UID(id.String()), s.release)
	putIndex := func(o sysObj) error {
		release = true
		if _, err := s.sysobj.write(ctx, o, link, nil, opts.Exclusive, time.Time{}, nil); err != nil {
			return mapUserErr(err)
		}
		return nil
	}
	// A failed write over a shared email's index comes after the user is
	// written, so the rest of the completion still runs, and the email's
	// error is returned once it has; a later step's failure is then logged.
	var emailErr error
	if overwriteEmail != nil {
		emailErr = s.overwriteEmail(ctx, id, rec.Info.Email, *overwriteEmail)
	}
	fail := func(err error) error {
		if emailErr == nil {
			return err
		}
		slog.WarnContext(ctx, "a user's index write failed after its email's", slog.String("user", id.String()), slog.Any("error", err))
		return emailErr
	}
	for key := range activeKeys(rec.Info.AccessKeys) {
		if !oldKeys[key] {
			if err := putIndex(s.keyIndexObj(key)); err != nil {
				return fail(err)
			}
		}
	}
	for name := range activeKeys(rec.Info.SwiftKeys) {
		if !oldSwift[name] {
			if err := putIndex(s.swiftIndexObj(name)); err != nil {
				return fail(err)
			}
		}
	}
	if old != nil {
		if err := s.releaseOld(ctx, *old, rec.Info, false); err != nil {
			return fail(err)
		}
	}
	return emailErr
}

// FindKeyHolder implements op.UserStore: the user the key holder index
// names for key, else, the index holding no entry for it, the holder
// keyHolderOutsideIndex finds. An entry is read as claimKey reads it, so
// one in an account id's form still names a holder, which no user is.
func (s *Store) FindKeyHolder(ctx context.Context, key string) (meta.UserID, error) {
	uid, err := s.readIndex(ctx, s.keyHolderObj(key))
	switch {
	case errors.Is(err, op.ErrNoSuchUser):
		return s.keyHolderOutsideIndex(ctx, key, meta.UserID{})
	case err != nil:
		return meta.UserID{}, err
	}
	return meta.ParseUserID(string(uid)), nil
}

// holderWalkPage is the page keyHolderOutsideIndex lists users in.
var holderWalkPage = listPage

// keyHolderOutsideIndex is a holder of key, other than except, that the key
// holder index does not record: the user radosgw's key index names, which
// holds the key active, else the first stored user whose record holds the
// key, active or not, read from every page of the user section. A user
// radosgw or radosgw-admin wrote, or rgw-go wrote before the index, has no
// entry, nor has one whose removal has not ended or failed, so a missing entry
// is no proof that no user holds the key. The walk reads each user from RADOS,
// since a cache that missed a notify may hold one that has the key as gone. A
// user gone between the listing and its read, or a key index entry naming a
// user that is gone, is skipped; any other failure is returned, which refuses
// the key. No holder is ErrNoSuchUser.
func (s *Store) keyHolderOutsideIndex(ctx context.Context, key string, except meta.UserID) (meta.UserID, error) {
	rec, err := s.userFromIndex(ctx, s.keyIndexObj(key))
	switch {
	case err == nil && rec.Info.UserID != except:
		return rec.Info.UserID, nil
	case err != nil && !errors.Is(err, op.ErrNoSuchUser):
		return meta.UserID{}, err
	}
	marker := ""
	for {
		keys, next, more, err := s.List(ctx, sectionUser, marker, holderWalkPage)
		if err != nil {
			return meta.UserID{}, err
		}
		for _, k := range keys {
			uid := meta.ParseUserID(k)
			if uid == except {
				continue
			}
			rec, err := s.getUserUncached(ctx, uid)
			switch {
			case errors.Is(err, op.ErrNoSuchUser):
				continue
			case err != nil:
				return meta.UserID{}, err
			}
			if _, held := rec.Info.AccessKeys[key]; held {
				return rec.Info.UserID, nil
			}
		}
		if !more {
			return meta.UserID{}, fmt.Errorf("the holder of a key: %w", op.ErrNoSuchUser)
		}
		marker = next
	}
}

// gainsKey reports whether a write of key k over old, the stored record or
// nil, gains the key: a key old lacks, or one the write makes active. A key
// the user already holds and keeps, or deactivates, is no gain, so another
// user holding its id never refuses the write: a revocation always goes
// through.
func gainsKey(old *meta.UserInfo, key string, k meta.AccessKey) bool {
	if old == nil {
		return true
	}
	was, held := old.AccessKeys[key]
	return !held || k.Active && !was.Active
}

// readHolder is the user a key holder entry names and the entry's version.
// A missing entry is ErrNoSuchUser.
func (s *Store) readHolder(ctx context.Context, o sysObj) (meta.UserID, meta.ObjVersion, error) {
	v := &objv{}
	res, err := s.sysobj.read(ctx, o, readParams{data: true, objv: v})
	if err != nil {
		return meta.UserID{}, meta.ObjVersion{}, mapUserErr(err)
	}
	d := denc.NewDecoder(res.data)
	uid := meta.DecodeUID(d)
	if err := d.Err(); err != nil {
		return meta.UserID{}, meta.ObjVersion{}, fmt.Errorf("%w: decoding index %s: %w", op.ErrInternalError, s.sysobj.hidden.name(o.pool, o.oid), err)
	}
	return meta.ParseUserID(string(uid)), v.read, nil
}

// createHolder creates a key holder entry naming user id exclusively, with
// a version of its own for touchHolder to check.
func (s *Store) createHolder(ctx context.Context, o sysObj, id meta.UserID) error {
	_, err := s.sysobj.write(ctx, o, encodeAt(meta.UID(id.String()), s.release), nil, true, time.Time{}, &objv{write: newWriteVersion()})
	return err
}

// touchHolder moves an entry on by one version under v, the version read,
// so a release that read it before fails its check; it fails itself,
// ErrCanceled or ErrNotFound, once the entry has changed or gone.
func (s *Store) touchHolder(ctx context.Context, o sysObj, v meta.ObjVersion) error {
	if v.Ver == 0 {
		return fmt.Errorf("%w: index %s carries no version", op.ErrInternalError, s.sysobj.hidden.name(o.pool, o.oid))
	}
	return s.sysobj.setAttrs(ctx, o, nil, nil, false, &objv{read: v})
}

// claimKey claims key, which the write gains, for user id in the key holder
// index before the user is written. An entry naming id is the user's own,
// one a write that stopped before the user left, and is touched
// (touchHolder), so a release racing the write cannot remove it; one naming
// another user, or, with no entry, another holder keyHolderOutsideIndex
// finds, is ErrKeyExists, and a failure to find the holder is returned,
// which refuses the key. A missing entry is created exclusively, so of two
// writes claiming one key id for two users the second fails. An entry is
// never taken from another user, even one that no longer holds the key: no
// read of that user could tell it apart from one about to hold it again.
func (s *Store) claimKey(ctx context.Context, id meta.UserID, key string) error {
	o := s.keyHolderObj(key)
	for range 3 {
		holder, v, err := s.readHolder(ctx, o)
		switch {
		case err == nil && holder == id:
			err = s.touchHolder(ctx, o, v)
			if err == nil {
				return nil
			}
			if !errors.Is(err, radosclient.ErrCanceled) && !errors.Is(err, radosclient.ErrNotFound) {
				return mapUserErr(err)
			}
			s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
			continue
		case err == nil:
			return fmt.Errorf("a key of user %s is claimed for another: %w", id, op.ErrKeyExists)
		case !errors.Is(err, op.ErrNoSuchUser):
			return err
		}
		other, err := s.keyHolderOutsideIndex(ctx, key, id)
		switch {
		case err == nil:
			return fmt.Errorf("a key of user %s belongs to user %s: %w", id, other, op.ErrKeyExists)
		case !errors.Is(err, op.ErrNoSuchUser):
			return err
		}
		err = s.createHolder(ctx, o, id)
		if err == nil {
			return nil
		}
		if !errors.Is(err, radosclient.ErrExists) {
			return mapUserErr(err)
		}
		s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
	}
	return fmt.Errorf("a key of user %s: its holder entry keeps changing: %w", id, op.ErrConcurrentModification)
}

// keepClaim claims key, which user id already holds and keeps or
// deactivates, best effort: an entry naming id is touched, as claimKey
// touches it, and a missing one is created exclusively, without asking who
// else holds the key, since the user already does; an entry naming another
// user is left. Nothing here fails the write, so a revocation never waits on
// the index: a failure is logged, naming the index by its kind, and leaves
// the entry as it was.
func (s *Store) keepClaim(ctx context.Context, id meta.UserID, key string) {
	o := s.keyHolderObj(key)
	var err error
	for range 2 {
		var (
			holder meta.UserID
			v      meta.ObjVersion
		)
		holder, v, err = s.readHolder(ctx, o)
		switch {
		case err == nil && holder == id:
			err = s.touchHolder(ctx, o, v)
		case err == nil:
			return
		case errors.Is(err, op.ErrNoSuchUser):
			err = s.createHolder(ctx, o, id)
		}
		if err == nil {
			return
		}
		if !errors.Is(err, radosclient.ErrCanceled) && !errors.Is(err, radosclient.ErrNotFound) && !errors.Is(err, radosclient.ErrExists) {
			break
		}
		s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
	}
	slog.WarnContext(ctx, "leaving a kept access key's holder entry as it is",
		slog.String("pool", o.pool.String()), s.sysobj.hidden.attr(o.pool, o.oid),
		slog.String("user", id.String()), slog.Any("error", err))
}

// recheckClaim reads the entry of key, which the write of user id gained,
// again once the user is written, and creates it exclusively when a
// release removed it since the claim: a release that read the entry before
// the claim's touch removes it all the same. A created entry is checked
// against the user read again past the cache, and released as releaseIndex
// releases one when a later write of the user has dropped the key since,
// whose release this create came after. An entry naming
// another user, which claimed the id in between, is logged; the write
// stands, so both users then hold the id. Every failure is logged.
func (s *Store) recheckClaim(ctx context.Context, id meta.UserID, key string) {
	o := s.keyHolderObj(key)
	holder, _, err := s.readHolder(ctx, o)
	created := false
	if errors.Is(err, op.ErrNoSuchUser) {
		err = s.createHolder(ctx, o, id)
		created = err == nil
		if errors.Is(err, radosclient.ErrExists) {
			s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
			holder, _, err = s.readHolder(ctx, o)
		}
	}
	if created {
		err = s.releaseIndex(ctx, o, id, func(u meta.UserInfo) bool {
			_, held := u.AccessKeys[key]
			return held
		})
	}
	if err == nil && holder != (meta.UserID{}) && holder != id {
		err = fmt.Errorf("the entry names user %s", holder)
	}
	if err != nil {
		slog.WarnContext(ctx, "a gained access key's holder entry does not name the user written",
			slog.String("pool", o.pool.String()), s.sysobj.hidden.attr(o.pool, o.oid),
			slog.String("user", id.String()), slog.Any("error", err))
	}
}

// recheckEmail is recheckClaim for the index of email, which the write of user
// id claimed. A release that found the user gone takes a claim it meets, and
// the claim of a write that makes the user again may be one: nothing tells it
// from what the removed user left until the user is written.
func (s *Store) recheckEmail(ctx context.Context, id meta.UserID, email string) {
	o := s.emailIndexObj(email)
	holder, _, err := s.readIndexOwner(ctx, o)
	switch {
	case errors.Is(err, op.ErrNoSuchUser):
		err = s.createEmailIndex(ctx, o, id)
		if err == nil {
			err = s.releaseIndex(ctx, o, id, func(u meta.UserInfo) bool { return lowerASCII(u.Email) == lowerASCII(email) })
		}
	case err == nil && (holder.User == nil || *holder.User != id):
		err = fmt.Errorf("the index names %s", holder)
	}
	if err != nil {
		slog.WarnContext(ctx, "a new email's index does not name the user written",
			slog.String("pool", o.pool.String()), s.sysobj.hidden.attr(o.pool, o.oid),
			slog.String("user", id.String()), slog.Any("error", err))
	}
}

// releaseIndex removes o, the index object of an access key, a Swift key or an
// email, or a key holder entry, while it names user id. Which user it names is
// read past the cache and holds for the removal (removeIf), so one another
// user or an account holds, or takes between the two, or one a write of the
// user touched or created since, stays; a missing one is no failure, and one
// that cannot be read or decoded is. With held, the user must be gone too, or held
// false of the user, read past the cache after o, so a user made again before that
// keeps it; one made again between that read and the removal is what settleIndexes
// reads the user once more for.
// radosgw removes an index whoever it names (remove_old_indexes,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_user_rados.cc#L399-L443 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L379-L423 at v20.2.4;
// remove_user_info,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_user_rados.cc#L559-L590 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L533-L564 at v20.2.4).
func (s *Store) releaseIndex(ctx context.Context, o sysObj, id meta.UserID, held func(meta.UserInfo) bool) error {
	err := s.sysobj.removeIf(ctx, o, func(data []byte) (bool, error) {
		d := denc.NewDecoder(data)
		uid := meta.DecodeUID(d)
		if err := d.Err(); err != nil {
			return false, fmt.Errorf("%w: decoding index %s: %w", op.ErrInternalError, s.sysobj.hidden.name(o.pool, o.oid), err)
		}
		owner := meta.ParseOwner(string(uid))
		if owner.User == nil || *owner.User != id {
			return false, nil
		}
		if held == nil {
			return true, nil
		}
		rec, err := s.getUserUncached(ctx, id)
		if errors.Is(err, op.ErrNoSuchUser) {
			return true, nil
		}
		return err == nil && !held(rec.Info), err
	})
	if err != nil {
		return mapUserErr(err)
	}
	return nil
}

// claimEmail creates a new email's index object for user id exclusively,
// before the user is written, so of two writes giving one email to two
// owners the second fails. An index naming id is the user's own, one a
// write that stopped before the user left; one naming an account is
// ErrEmailExists, and so is one naming another user unless shared, whether
// or not that user still holds the email, as no read could tell one that
// dropped it from one about to hold it again. With shared, another user's
// index is left for overwriteEmail to write over after the user, under the
// version claimEmail returns. The index is written with a version of its
// own, for overwriteEmail to check. radosgw writes the index after
// the user, without a version, and exclusively only for an exclusive put.
func (s *Store) claimEmail(ctx context.Context, id meta.UserID, email string, shared bool) (*meta.ObjVersion, error) {
	o := s.emailIndexObj(email)
	for range 2 {
		err := s.createEmailIndex(ctx, o, id)
		if err == nil {
			return nil, nil
		}
		if !errors.Is(err, radosclient.ErrExists) {
			return nil, mapUserErr(err)
		}
		holder, v, err := s.readIndexOwner(ctx, o)
		switch {
		case errors.Is(err, op.ErrNoSuchUser):
			continue
		case err != nil:
			return nil, err
		}
		switch {
		case holder.User != nil && *holder.User == id:
			return nil, nil
		case holder.User != nil && shared:
			return &v, nil
		}
		return nil, fmt.Errorf("the email of user %s is another's: %w", id, op.ErrEmailExists)
	}
	return nil, fmt.Errorf("the email of user %s: its index keeps changing: %w", id, op.ErrConcurrentModification)
}

// overwriteEmail writes the index of email, which another user sharing it
// held when claimEmail read it at v, over to user id, under v. An index
// changed or gone since is claimed again: a missing one created
// exclusively, one naming id kept, another user's written over under the
// version read then, and an account's left, which is ErrEmailExists, the
// user just written holding the email unindexed, as a departing sharer
// leaves the others. An index without a version, which radosgw writes,
// cannot be checked, and is written over as radosgw writes it.
func (s *Store) overwriteEmail(ctx context.Context, id meta.UserID, email string, v meta.ObjVersion) error {
	o := s.emailIndexObj(email)
	for range 3 {
		_, err := s.sysobj.write(ctx, o, encodeAt(meta.UID(id.String()), s.release), nil, false, time.Time{}, &objv{read: v})
		if err == nil {
			return nil
		}
		if !errors.Is(err, radosclient.ErrCanceled) && !errors.Is(err, radosclient.ErrNotFound) {
			return mapUserErr(err)
		}
		s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
		err = s.createEmailIndex(ctx, o, id)
		if err == nil {
			return nil
		}
		if !errors.Is(err, radosclient.ErrExists) {
			return mapUserErr(err)
		}
		holder, hv, err := s.readIndexOwner(ctx, o)
		switch {
		case errors.Is(err, op.ErrNoSuchUser):
			continue
		case err != nil:
			return err
		case holder.User != nil && *holder.User == id:
			return nil
		case holder.User == nil:
			slog.WarnContext(ctx, "leaving an account's email index a user sharing the email was to write over",
				slog.String("pool", o.pool.String()), s.sysobj.hidden.attr(o.pool, o.oid), slog.String("user", id.String()))
			return fmt.Errorf("the email of user %s is an account's: %w", id, op.ErrEmailExists)
		}
		v = hv
	}
	return fmt.Errorf("the email of user %s: its index keeps changing: %w", id, op.ErrConcurrentModification)
}

// createEmailIndex creates the index object o naming user id exclusively,
// with a version of its own.
func (s *Store) createEmailIndex(ctx context.Context, o sysObj, id meta.UserID) error {
	_, err := s.sysobj.write(ctx, o, encodeAt(meta.UID(id.String()), s.release), nil, true, time.Time{}, &objv{write: newWriteVersion()})
	return err
}

// readIndexOwner is the owner the index object o names, read past the
// cache, and the version it was read at. A missing index is ErrNoSuchUser.
func (s *Store) readIndexOwner(ctx context.Context, o sysObj) (meta.Owner, meta.ObjVersion, error) {
	s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
	v := &objv{}
	res, err := s.sysobj.read(ctx, o, readParams{data: true, objv: v})
	if err != nil {
		return meta.Owner{}, meta.ObjVersion{}, mapUserErr(err)
	}
	d := denc.NewDecoder(res.data)
	uid := meta.DecodeUID(d)
	if err := d.Err(); err != nil {
		return meta.Owner{}, meta.ObjVersion{}, fmt.Errorf("%w: decoding index %s: %w", op.ErrInternalError, s.sysobj.hidden.name(o.pool, o.oid), err)
	}
	return meta.ParseOwner(string(uid)), v.read, nil
}

// checkKeys is prepare's check of each key newly active in keys
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L243-L270):
// one whose index names an existing other user is radosgw's -EEXIST. The
// check reads the user through the index, as get_user_info_by_swift and
// get_user_info_by_access_key do, and takes any failure to read it, a
// dangling index's NoSuchUser among them, as no other user.
func (s *Store) checkKeys(ctx context.Context, id meta.UserID, keys map[string]meta.AccessKey, old map[string]bool, index func(string) sysObj) error {
	for key := range activeKeys(keys) {
		if old[key] {
			continue
		}
		holder, err := s.userFromIndex(ctx, index(key))
		if err == nil && holder.Info.UserID != id {
			return fmt.Errorf("a key of user %s belongs to user %s: %w", id, holder.Info.UserID, op.ErrKeyExists)
		}
	}
	return nil
}

// releaseOld releases what old holds and cur does not: the indexes
// PutOperation::remove_old_indexes removes, the email's, each S3 key's and
// each Swift key's no longer active
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L399-L443),
// then the holder entry of each access key cur drops, each while it names the
// user, and with gone only once the user is gone (releaseIndex). A failure
// does not keep the rest, a key given up among it, and is returned once they
// have been released; only the end of ctx stops it. radosgw names an access
// key's index by the key's own id when it removes one (remove_key_index,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L513-L520),
// and by its map key when it writes one.
func (s *Store) releaseOld(ctx context.Context, old, cur meta.UserInfo, gone bool) error {
	var drop []sysObj
	if old.Email != "" && lowerASCII(old.Email) != lowerASCII(cur.Email) {
		drop = append(drop, s.emailIndexObj(old.Email))
	}
	curKeys, curSwift := activeKeys(cur.AccessKeys), activeKeys(cur.SwiftKeys)
	for _, key := range slices.Sorted(maps.Keys(activeKeys(old.AccessKeys))) {
		if !curKeys[key] {
			drop = append(drop, s.keyIndexObj(old.AccessKeys[key].ID))
		}
	}
	for _, name := range slices.Sorted(maps.Keys(activeKeys(old.SwiftKeys))) {
		if !curSwift[name] {
			drop = append(drop, s.swiftIndexObj(name))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(old.AccessKeys)) {
		if _, kept := cur.AccessKeys[key]; !kept {
			drop = append(drop, s.keyHolderObj(key))
		}
	}
	var (
		held   func(meta.UserInfo) bool
		failed error
	)
	if gone {
		held = func(meta.UserInfo) bool { return true }
	}
	for _, o := range drop {
		failed = errors.Join(failed, s.releaseIndex(ctx, o, old.UserID, held))
		if ctx.Err() != nil {
			break
		}
	}
	return failed
}

// releaseRemoved releases what a write of a user claimed or indexed, written
// being its record, when the user is gone: a removal that ran meanwhile may
// have ended before the claim or the index was there to release, which would
// keep the key or the email from every other user for good. It is best effort,
// and does not end with the client.
func (s *Store) releaseRemoved(ctx context.Context, written meta.UserInfo) {
	ctx = context.WithoutCancel(ctx)
	if _, err := s.getUserUncached(ctx, written.UserID); errors.Is(err, op.ErrNoSuchUser) {
		s.settleIndexes(ctx, written)
	}
}

// releaseClaims gives up what a refused create of info claimed, the email's index
// and each access key's holder entry, each only while the user who is there, if
// any, does not hold it. Another create of the user may rest on the same claim; it
// looks at its claims again once it has stored the user (recheckClaim,
// recheckEmail). It is best effort, and does not end with the client.
func (s *Store) releaseClaims(ctx context.Context, info meta.UserInfo) {
	ctx = context.WithoutCancel(ctx)
	release := func(o sysObj, held func(meta.UserInfo) bool) {
		if err := s.releaseIndex(ctx, o, info.UserID, held); err != nil {
			slog.WarnContext(ctx, "leaving what a refused create of a user claimed",
				slog.String("pool", o.pool.String()), s.sysobj.hidden.attr(o.pool, o.oid),
				slog.String("user", info.UserID.String()), slog.Any("error", err))
		}
	}
	for _, key := range slices.Sorted(maps.Keys(info.AccessKeys)) {
		release(s.keyHolderObj(key), func(u meta.UserInfo) bool {
			_, held := u.AccessKeys[key]
			return held
		})
	}
	if info.Email != "" {
		release(s.emailIndexObj(info.Email), func(u meta.UserInfo) bool { return lowerASCII(u.Email) == lowerASCII(info.Email) })
	}
}

// RemoveUser implements op.UserStore as remove_user_info
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L551-L630;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L526-L604):
// the indexes, the key holder entries and, for a user outside an account, its
// bucket list go first, then the uid object. The account and group unlinks it
// also makes
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L601-L622;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L575-L596)
// are the admin API's.
//
// The user is read past the cache before anything goes: one that is not at
// rec's version, when its Ver is not 0, is refused with every key as it was,
// and what goes is what that read holds, each index only while it names the
// user. The uid object goes last, at the version read, since it is the one
// list of what a removal that stopped between two steps left for the next.
// Once it is gone, what a write of the user claimed or indexed meanwhile is
// released (settleIndexes).
//
// radosgw takes a uid object that is gone, or whose version check fails,
// for success (remove_uid_index,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L639;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L614-L616);
// RemoveUser reports the first as NoSuchUser and the second, a write of the
// user since the read, as ConcurrentModification. That, and a bucket list the
// removal may not take or leave (checkBucketList), refuse the removal once
// settleIndexes has put back the keys and the email of the user as it now
// stands.
func (s *Store) RemoveUser(ctx context.Context, rec *op.UserRecord) error {
	id := rec.Info.UserID
	o := s.userObj(id)
	cur, ver, err := s.readUser(ctx, id, true)
	if err != nil {
		return err
	}
	if rec.Version.Ver != 0 && cur.Version != rec.Version {
		s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
		return fmt.Errorf("removing user %s, written since it was read: %w", id, op.ErrConcurrentModification)
	}
	err = s.releaseOld(ctx, cur.Info, meta.UserInfo{}, false)
	if err != nil {
		return err
	}
	if cur.Info.AccountID == "" {
		err = s.removeBucketList(ctx, id)
	} else {
		err = s.checkBucketList(ctx, id)
	}
	if errors.Is(err, op.ErrBucketAlreadyExists) || errors.Is(err, op.ErrConcurrentModification) {
		s.settleIndexes(ctx, cur.Info)
	}
	if err != nil {
		return err
	}
	err = s.sysobj.removeAt(ctx, o, ver)
	refused := radosclient.ReplyVersion(err)
	if err != nil && !refused {
		return mapUserErr(err)
	}
	gone := s.settleIndexes(ctx, cur.Info)
	switch {
	case !refused:
		return nil
	case gone:
		return fmt.Errorf("removing user %s: %w", id, op.ErrNoSuchUser)
	}
	return fmt.Errorf("removing user %s, written meanwhile: %w", id, op.ErrConcurrentModification)
}

// removeBucketList removes user id's bucket list, at the version whose entries
// checkBucketList passed. radosgw removes the list whatever it names
// (remove_user_info,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_user_rados.cc#L592-L599 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_user_rados.cc#L566-L573 at v20.2.4).
func (s *Store) removeBucketList(ctx context.Context, id meta.UserID) error {
	o := s.ownerBucketsObj(meta.UserOwner(id))
	for range maxUnlinkRetries {
		list, err := s.sysobj.read(ctx, o, readParams{past: true})
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return nil
		case err != nil:
			return mapUserErr(err)
		}
		err = s.checkBucketList(ctx, id)
		if err != nil {
			return err
		}
		err = s.sysobj.removeAt(ctx, o, list.rados)
		switch {
		case err == nil:
			return nil
		case !radosclient.ReplyVersion(err):
			return mapUserErr(err)
		}
	}
	return fmt.Errorf("removing user %s, whose bucket list keeps changing: %w", id, op.ErrConcurrentModification)
}

// checkBucketList is ErrBucketAlreadyExists when user id's own bucket list,
// which a user in an account can still have, names a bucket whose instance or
// entry point, read past the cache, names the user: the bucket would be left
// with an owner that is gone. One of the two is enough, as a change of owner
// writes them apart, and the order does not tell the new owner from the old:
// rgw-go's changes and radosgw's link write the instance first, radosgw's chown
// the entry point. A change that stopped between them refuses the user until a
// link of the bucket finishes it, which takes the entry off the list of the
// owner it is taken from. A bucket whose name is gone is judged by the instance
// the entry names: a delete under way may still put the name back, and a link by
// the bucket's id gives one that stopped its name again. An entry of a bucket
// that is gone, or that others hold by both, passes.
func (s *Store) checkBucketList(ctx context.Context, id meta.UserID) error {
	owner := meta.UserOwner(id)
	ents, _, _, err := s.ListUserBuckets(ctx, owner, "", math.MaxInt32)
	if err != nil {
		return mapUserErr(err)
	}
	for i := range ents {
		rec, err := s.GetBucketUncached(ctx, ents[i].Bucket.Tenant, ents[i].Bucket.Name)
		if errors.Is(err, op.ErrNoSuchBucket) {
			rec, err = s.GetBucketInstanceUncached(ctx, ents[i].Bucket)
		}
		switch {
		case errors.Is(err, op.ErrNoSuchBucket):
		case err != nil:
			return err
		case rec.Info.Owner.String() == owner.String() || rec.EntryPoint.Owner.String() == owner.String():
			return fmt.Errorf("removing user %s, whom bucket %s names as its owner (instance: %s, entry point: %s; a link of the bucket makes the two agree): %w",
				id, rec.Info.Bucket.Name, rec.Info.Owner, rec.EntryPoint.Owner, op.ErrBucketAlreadyExists)
		}
	}
	return nil
}

// settleRounds bounds the reads settleIndexes makes of a user that keeps
// changing.
const settleRounds = 4

// settleIndexes makes the indexes and the key holder entries of a user agree
// with the user as it now stands, whom a removal took those of taken from or a
// write that found it gone left those of taken to, and reports whether the user
// is gone. Those of a user that stands are created, each exclusively, so one
// another holder took meanwhile stays, and is logged; those of one that is gone
// are released (releaseOld). The user is read past the cache before each round,
// and a round that finds it as the last did ends the work: a write or a removal
// that lands while a round runs is settled by the next, and one that lands
// after the last settles its own. It is best effort: a failure is logged, and
// the user's next removal takes the rest. It does not end with the client.
func (s *Store) settleIndexes(ctx context.Context, taken meta.UserInfo) (gone bool) {
	ctx = context.WithoutCancel(ctx)
	id := taken.UserID
	failed := func(step string, err error) {
		if err != nil {
			slog.WarnContext(ctx, "settling a user's keys and email after a removal",
				slog.String("user", id.String()), slog.String("step", step), slog.Any("error", err))
		}
	}
	link := encodeAt(meta.UID(id.String()), s.release)
	create := func(step string, o sysObj, v *objv) {
		_, err := s.sysobj.write(ctx, o, link, nil, true, time.Time{}, v)
		if errors.Is(err, radosclient.ErrExists) {
			var holder meta.Owner
			holder, _, err = s.readIndexOwner(ctx, o)
			if err == nil && (holder.User == nil || *holder.User != id) {
				err = fmt.Errorf("it names %s", holder)
			}
		}
		failed(step, err)
	}
	var at uint64
	for round := range settleRounds {
		cur, ver, err := s.readUser(ctx, id, true)
		gone = errors.Is(err, op.ErrNoSuchUser)
		switch {
		case err != nil && !gone:
			failed("reading the user", err)
			return false
		case round > 0 && ver == at:
			return gone
		}
		at = ver
		if gone {
			failed("releasing what a removed user held", s.releaseOld(ctx, taken, meta.UserInfo{}, true))
			continue
		}
		for _, key := range slices.Sorted(maps.Keys(cur.Info.AccessKeys)) {
			s.keepClaim(ctx, id, key)
			if cur.Info.AccessKeys[key].Active {
				create("an access key's index", s.keyIndexObj(key), nil)
			}
		}
		for name := range activeKeys(cur.Info.SwiftKeys) {
			create("a Swift key's index", s.swiftIndexObj(name), nil)
		}
		if cur.Info.Email != "" {
			create("the email's index", s.emailIndexObj(cur.Info.Email), &objv{write: newWriteVersion()})
		}
		if round > 0 {
			failed("releasing what the user dropped", s.releaseOld(ctx, taken, cur.Info, false))
		}
		taken = cur.Info
	}
	failed("reading the user", errors.New("it keeps changing"))
	return gone
}

// missing reports whether a read of o from RADOS, past a cache entry that
// may be stale, finds it gone. A read that fails otherwise is logged and
// reports false.
func (s *Store) missing(ctx context.Context, o sysObj) bool {
	name := normalName(o.pool, o.oid)
	s.sysobj.cache.invalidateRemove(name)
	_, _, err := s.sysobj.readMiss(ctx, o, name, readParams{})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return true
	case err != nil:
		slog.WarnContext(ctx, "reading back an object whose version check failed",
			slog.String("pool", o.pool.String()), slog.String("oid", o.oid), slog.Any("error", err))
	}
	return false
}

// readAccount is rgwrados::account::read
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/account.cc#L163-L198 at both tags):
// the account's info, whose id must be the one asked for. A missing account
// is radosgw's raw ENOENT.
func (s *Store) readAccount(ctx context.Context, id string) (meta.AccountInfo, error) {
	res, err := s.sysobj.read(ctx, s.accountObj(id), readParams{data: true})
	if err != nil {
		return meta.AccountInfo{}, op.FromRADOS(err, op.ScopeService)
	}
	d := denc.NewDecoder(res.data)
	info := meta.DecodeAccountInfo(d)
	if err := d.Err(); err != nil {
		return meta.AccountInfo{}, fmt.Errorf("%w: decoding account %s: %w", op.ErrInternalError, id, err)
	}
	if info.ID != id {
		return meta.AccountInfo{}, fmt.Errorf("%w: the object of account %s names %q", op.ErrInternalError, id, info.ID)
	}
	return info, nil
}
