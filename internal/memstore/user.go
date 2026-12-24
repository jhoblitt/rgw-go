package memstore

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// AddUser stores info as a user with a fresh version and index entries, for
// test setup; an access key's empty ID is filled from its map key.
func (s *Store) AddUser(info meta.UserInfo) *op.UserRecord {
	s.mu.Lock()
	defer s.mu.Unlock()
	info = cloneUserInfo(info)
	for id, k := range info.AccessKeys {
		if k.ID == "" {
			k.ID = id
			info.AccessKeys[id] = k
		}
	}
	rec := &op.UserRecord{
		Info:    info,
		Attrs:   map[string][]byte{},
		Version: meta.ObjVersion{Ver: 1, Tag: s.newTag()},
		Mtime:   s.now(),
	}
	s.storeUser(rec, false)
	return copyUser(rec)
}

// GetUser implements op.UserStore.
func (s *Store) GetUser(_ context.Context, id meta.UserID) (*op.UserRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.user(id.String())
}

// GetUserByAccessKey implements op.UserStore.
func (s *Store) GetUserByAccessKey(_ context.Context, key string) (*op.UserRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.keys[key]
	if !ok {
		return nil, fmt.Errorf("access key %s: %w", key, op.ErrNoSuchUser)
	}
	return s.user(id)
}

// GetUserByEmail implements op.UserStore. radosgw keys its email index by
// the lowercased email and lowercases the one it looks up
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L318-L320,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L737-L738 at v19.2.6).
func (s *Store) GetUserByEmail(_ context.Context, email string) (*op.UserRecord, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.emails[lowerASCII(email)]
	if !ok {
		return nil, fmt.Errorf("email %s: %w", email, op.ErrNoSuchUser)
	}
	return s.user(id)
}

// PutUser implements op.UserStore as RGWSI_User_RADOS's PutOperation writes a
// user
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L229-L351 at v19.2.6).
// An active access key that another user's index holds, and that the stored
// record (read unless Exclusive) did not already hold active, is ErrKeyExists
// before anything is written
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L257-L270),
// and so is a key the write gains, one the stored record lacks or one it makes
// active, whose id another user holds, active or not, as the RADOS driver's
// key holder index refuses it. A new email an account holds is ErrEmailExists,
// and so is one another user holds unless opts.SharedEmail, as the driver's
// claim of the email index refuses it. IfVersion is checked unless its Ver is
// 0, and the version written is IfVersion's plus one under its tag, or a fresh
// one without IfVersion or its tag, unless WriteVersion has a tag, which is
// written as given
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L234-L241;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L950-L955).
// The mtime stored is opts.Mtime, or the clock's time when that is zero.
func (s *Store) PutUser(_ context.Context, rec *op.UserRecord, opts op.PutUserOptions) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := rec.Info.UserID.String()
	old, exists := s.users[id]
	var stored *meta.UserInfo
	if exists && !opts.Exclusive {
		stored = &old.Info
	}
	for key, k := range rec.Info.AccessKeys {
		was, held := meta.AccessKey{}, false
		if stored != nil {
			was, held = stored.AccessKeys[key]
		}
		gained := !held || k.Active && !was.Active
		if holder, ok := s.holders[key]; ok && holder != id && gained {
			return fmt.Errorf("a key of user %s: %w", id, op.ErrKeyExists)
		}
		if !k.Active || (stored != nil && stored.AccessKeys[key].Active) {
			continue
		}
		if holder, ok := s.keys[key]; ok && holder != id {
			return fmt.Errorf("a key of user %s: %w", id, op.ErrKeyExists)
		}
	}
	if e := rec.Info.Email; e != "" && (stored == nil || lowerASCII(e) != lowerASCII(stored.Email)) {
		if holder, ok := s.emails[lowerASCII(e)]; ok && holder != id && (!opts.SharedEmail || meta.ValidAccountID(holder)) {
			return fmt.Errorf("the email of user %s: %w", id, op.ErrEmailExists)
		}
	}
	if exists && opts.Exclusive {
		return fmt.Errorf("user %s: %w", id, op.ErrUserAlreadyExists)
	}
	var cur meta.ObjVersion
	if exists {
		cur = old.Version
	}
	if opts.IfVersion != nil && opts.IfVersion.Ver != 0 && *opts.IfVersion != cur {
		return fmt.Errorf("user %s: %w", id, op.ErrConcurrentModification)
	}
	next := meta.ObjVersion{Ver: 1, Tag: s.newTag()}
	if opts.IfVersion != nil && opts.IfVersion.Tag != "" {
		next = meta.ObjVersion{Ver: opts.IfVersion.Ver + 1, Tag: opts.IfVersion.Tag}
	}
	if opts.WriteVersion.Tag != "" {
		next = opts.WriteVersion
	}
	rec.Version = next
	rec.Mtime = opts.Mtime
	if rec.Mtime.IsZero() {
		rec.Mtime = s.now()
	}
	s.storeUser(copyUser(rec), opts.SharedEmail)
	return nil
}

// RemoveUser implements op.UserStore. It checks rec.Version unless its Ver
// is 0, and removes nothing when the user is missing or changed, or owns a
// bucket.
func (s *Store) RemoveUser(_ context.Context, rec *op.UserRecord) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := rec.Info.UserID.String()
	cur, ok := s.users[id]
	if !ok {
		return fmt.Errorf("user %s: %w", id, op.ErrNoSuchUser)
	}
	if rec.Version.Ver != 0 && rec.Version != cur.Version {
		return fmt.Errorf("user %s: %w", id, op.ErrConcurrentModification)
	}
	owner := meta.UserOwner(rec.Info.UserID).String()
	for _, b := range s.buckets {
		if b.rec.Info.Owner.String() == owner {
			return fmt.Errorf("user %s, who holds bucket %s: %w", id, b.rec.Info.Bucket.Name, op.ErrBucketAlreadyExists)
		}
	}
	s.unindexUser(id)
	delete(s.users, id)
	return nil
}

// FindKeyHolder implements op.UserStore: the user holding the access key
// id, active or not, else the user the active-key index names. Every user
// the store holds is written through storeUser, which records each of its
// keys' holders, so a key no entry names is held by no user.
func (s *Store) FindKeyHolder(_ context.Context, key string) (meta.UserID, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	id, ok := s.holders[key]
	if !ok {
		id, ok = s.keys[key]
	}
	if !ok {
		return meta.UserID{}, fmt.Errorf("the holder of a key: %w", op.ErrNoSuchUser)
	}
	return meta.ParseUserID(id), nil
}

// ListUserBuckets implements op.UserStore over the owner's buckets in name
// order, as cls_user keys a user's bucket list by name
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/user/cls_user.cc#L45-L48 at v19.2.6).
// Each entry carries the bucket's creation time, placement and current
// totals.
func (s *Store) ListUserBuckets(_ context.Context, owner meta.Owner, marker string, maxEntries int) (ents []meta.BucketEnt, next string, more bool, err error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var owned []*bucket
	for _, b := range s.buckets {
		if b.rec.Info.Owner.String() == owner.String() && b.rec.Info.Bucket.Name > marker {
			owned = append(owned, b)
		}
	}
	slices.SortFunc(owned, func(a, b *bucket) int { return strings.Compare(a.rec.Info.Bucket.Name, b.rec.Info.Bucket.Name) })
	next = marker
	for _, b := range owned[:min(max(maxEntries, 0), len(owned))] {
		st := stats(b)
		ents = append(ents, meta.BucketEnt{
			Bucket:        b.rec.Info.Bucket,
			Size:          st.Size,
			SizeRounded:   st.SizeRounded,
			CreationTime:  b.rec.Info.CreationTime,
			Count:         st.NumObjects,
			PlacementRule: b.rec.Info.PlacementRule,
		})
		next = b.rec.Info.Bucket.Name
	}
	return ents, next, len(owned) > len(ents), nil
}

// user returns a copy of the user stored under id.
func (s *Store) user(id string) (*op.UserRecord, error) {
	rec, ok := s.users[id]
	if !ok {
		return nil, fmt.Errorf("user %s: %w", id, op.ErrNoSuchUser)
	}
	return copyUser(rec), nil
}

// storeUser stores rec, which the store now owns, and rewrites its index
// entries: the access keys that are active, as PutOperation indexes only
// those
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L328-L339,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_user_rados.cc#L424-L432 at v19.2.6),
// every access key's holder, an id another user already holds keeping that
// user, as the RADOS driver never takes a holder entry from a user, and
// the email's entry only when the email changes, as the RADOS driver's
// PutUser claims a new email alone: the old email's entry goes while it
// names the user, and the new one is taken when free or the user's, or,
// with shared, from another user, never from an account.
func (s *Store) storeUser(rec *op.UserRecord, shared bool) {
	id := rec.Info.UserID.String()
	var oldEmail string
	if old, ok := s.users[id]; ok {
		oldEmail = lowerASCII(old.Info.Email)
	}
	s.unindexKeys(id)
	s.users[id] = rec
	for key, k := range rec.Info.AccessKeys {
		if k.Active {
			s.keys[key] = id
		}
		if _, held := s.holders[key]; !held {
			s.holders[key] = id
		}
	}
	email := lowerASCII(rec.Info.Email)
	if email == oldEmail {
		return
	}
	if oldEmail != "" && s.emails[oldEmail] == id {
		delete(s.emails, oldEmail)
	}
	if email == "" {
		return
	}
	if holder, taken := s.emails[email]; !taken || holder == id || shared && !meta.ValidAccountID(holder) {
		s.emails[email] = id
	}
}

// unindexKeys drops the access key and holder entries that name the user
// stored under id.
func (s *Store) unindexKeys(id string) {
	old, ok := s.users[id]
	if !ok {
		return
	}
	for key := range old.Info.AccessKeys {
		if s.keys[key] == id {
			delete(s.keys, key)
		}
		if s.holders[key] == id {
			delete(s.holders, key)
		}
	}
}

// unindexUser drops the index entries that name the user stored under id,
// its email's among them while it names the user, as the RADOS driver's
// releaseEmail removes it.
func (s *Store) unindexUser(id string) {
	old, ok := s.users[id]
	if !ok {
		return
	}
	s.unindexKeys(id)
	if email := lowerASCII(old.Info.Email); s.emails[email] == id {
		delete(s.emails, email)
	}
}

// lowerASCII is boost::to_lower in the C locale radosgw runs in: ASCII
// letters only, every other byte kept.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
