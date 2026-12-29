package op

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// msgForbiddenByLock is the s->err.message DeleteObject sets when object lock
// refuses it with -EACCES
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5213-L5219 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5603-L5609 at v20.2.4).
const msgForbiddenByLock = "forbidden by object lock"

// removalRetries is how many later rounds deleteUnderLock gives a delete.
const removalRetries = 3

// deleteUnderLock is the store's delete of key, with p, as DeleteObject and
// each key of DeleteObjects make it, with radosgw's object-lock check where it
// applies (lockTarget): the version the delete removes for good is read,
// following the key's OLH as get_obj_state does, and a state that exists is
// checked by objectlock.VerifyDelete at r.Env.Clock(). A delete naming a
// version reads it as its removal resolves it (ObjectStore.StatForRemoval),
// so the null delete marker above null data a refused removal kept, the
// version a delete naming null unlinks, is read as the marker, which holds
// no lock, and the removal is held to the marker, which leaves the data.
// Where no record of that data is marked as existing, the marker's removal
// would clear the data with the head, so the data's lock is checked as for
// a removal of the data (ObjectState.NullData, verifyDeleteLock). A delete
// naming no version on a suspended bucket reads the null version through
// StatObject: its null delete marker replaces the null version's entry, a
// marker's included, and logs the removal of the null data, whose lock it
// checks. bypass is that the request asks for the governance bypass,
// x-amz-bypass-governance-retention, for a requester whose bypass permission
// may be evaluated, and only then is it (bypassAllowed). A state that does
// not exist, a delete marker's own version among them, is not checked, as
// radosgw skips the check on -ENOENT
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5186-L5221 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6852-L6879 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5576-L5611 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7780-L7807 at v20.2.4).
// A read that fails is the delete's error. A locked version is 403
// AccessDenied, "forbidden by object lock", and a lock attr that does not
// decode is radosgw's -EIO, 500 UnknownError.
//
// check, when not nil, is the delete's permission check, already made. Where
// it judged the version removed by its tags, the removal is held to the state
// it judged, or, under object lock, to the state read for the lock, once it is
// judged again on that.
//
// The removal is held to the state the checks read, so that a tag, a retention
// or a legal hold written after the read refuses it: on a versioned bucket as
// DeleteParams.Expect, whatever the read found, a delete marker or no
// version at all, and on a bucket whose versioning was never enabled as
// DeleteParams.AssertEpoch of a version that exists and the Expect of one that
// does not (guardRemoval). A removal refused so, ConcurrentModification, left
// the version as it was, and so did a delete the store answers ErrVersioningSet,
// whose bucket's versioning, MFA delete or object lock is not as the request
// loaded it, and one it answers ErrLockUnchecked, whose version carries a lock
// that the request's record, older than it perhaps, says nothing of. Each begins
// a later round, up to removalRetries of them. Past them
// the delete is SlowDown, with nothing removed (docs/differences.md,
// "DeleteObjects checks s3:BypassGovernanceRetention for each key, on the key's
// ARN"). A delete held to no state has its later rounds in the store, which has
// each judged here (DeleteParams.Again).
//
// A later round is a new decision on a new state. It reads the version it
// removes and then the bucket's stored record, and judges on them all that the
// first round's permission rested on (judgeAgain), the lock, and, in the store,
// the delete's conditions. It is held to the version read, and the record is the
// newer of the two: whatever forbade the delete when the version came to be as
// it is, refuses it (docs/differences.md, "A delete that begins again is judged
// again"). So where that record has no object lock, no check protects a lock the
// version carries, and the round removes it (DeleteParams.LockDecided).
//
// r is left as it is, since other keys of a DeleteObjects read it.
func deleteUnderLock(ctx context.Context, r *Request, key meta.ObjKey, p DeleteParams, bypass bool, check *deleteCheck, stored *storedBucket) (*DeleteObjectResult, error) {
	p.Again = func(ctx context.Context, rec *BucketRecord, st *ObjectState) error {
		return judgeAgain(ctx, stored.under(r, rec), key, st, check)
	}
	cur := r
	unread := true // no round has judged cur's record since it was read
	var lost error
	for try := range removalRetries + 1 {
		target, locked := lockTarget(cur.BucketRec, key)
		_, removes := removalTarget(cur.BucketRec, key)
		var st *ObjectState
		switch {
		case try == 0 && !locked && check.tagged():
			st = check.removed
		case locked, try > 0 && removes:
			read := r.Env.Objects.StatObject
			if key.Instance != "" {
				read = r.Env.Objects.StatForRemoval
			}
			var err error
			if st, err = read(ctx, cur.BucketRec, target); err != nil {
				return nil, err
			}
		}
		switch {
		case try > 0:
			if st != nil || !unread {
				was := cur.BucketRec
				var err error
				if cur, err = stored.read(ctx, r); err != nil {
					return nil, err
				}
				if !SameDeleteRules(was, cur.BucketRec) {
					lost, unread = ErrVersioningSet, true
					continue
				}
			}
			if err := judgeAgain(ctx, cur, key, st, check); err != nil {
				return nil, err
			}
		case locked && check.tagged():
			if err := check.verifyAgain(ctx, r, st); err != nil {
				return nil, err
			}
		}
		if locked {
			if err := verifyDeleteLock(ctx, cur, target, st, bypass); err != nil {
				return nil, err
			}
		}
		q, guarded := p, false
		if st != nil {
			q, guarded = guardRemoval(cur.BucketRec, p, st, try > 0)
		}
		res, err := r.Env.Objects.DeleteObject(ctx, cur.BucketRec, key, q)
		switch {
		case errors.Is(err, ErrVersioningSet), errors.Is(err, ErrLockUnchecked):
			var rerr error
			if cur, rerr = stored.read(ctx, r); rerr != nil {
				return nil, rerr
			}
			unread = true
		case guarded && errors.Is(err, ErrConcurrentModification):
			unread = false
		default:
			return res, err
		}
		lost = err
		slog.DebugContext(ctx, "a delete found the version it removes, or its bucket, changed since its check; checking it again",
			slog.String("bucket", cur.BucketRec.Info.Bucket.Name), slog.String("key", target.Name), slog.String("instance", target.Instance))
	}
	return nil, fmt.Errorf("%w: other requests keep changing %s, or its bucket, under its delete: %s", ErrSlowDown, versionName(cur.BucketRec, key), lost.Error())
}

// judgeAgain judges, for a later round of a delete of key, what the first
// round's permission rested on, r's record being the bucket's as stored and st
// the version the round removes, nil for none:
//   - the requester: a user whose record is not the one the request
//     authenticated with, whose policies, keys and MFA devices are in it, is
//     SlowDown, since the request sent again authenticates as the user is now;
//   - check, the delete's permission: on r's record it reads the bucket's
//     policy, ACL, object ownership and public-access block, its owner, who pays
//     and whether it is suspended, and the key's tags anew, st's among them;
//   - MFA delete, for a delete that names a version.
//
// An object's ACL permits no delete. An admin, whom no policy stops, has no
// check.
func judgeAgain(ctx context.Context, r *Request, key meta.ObjKey, st *ObjectState, check *deleteCheck) error {
	if err := sameRequester(ctx, r); err != nil {
		return err
	}
	if check != nil {
		if err := check.verify(ctx, r); err != nil {
			return err
		}
		if st != nil && check.tagged() {
			if err := check.verifyAgain(ctx, r, st); err != nil {
				return err
			}
		}
	}
	if key.Instance != "" && r.BucketRec.Info.MFAEnabled() && !OwnerMFAVerified(r) {
		return fmt.Errorf("%w: deleting %s needs the bucket owner's verified x-amz-mfa", ErrMFARequired, versionName(r.BucketRec, key))
	}
	return nil
}

// sameRequester refuses a request whose user's record has changed since it
// authenticated. The record is read as a request sent now would read it.
func sameRequester(ctx context.Context, r *Request) error {
	u := r.Identity.User
	if r.Identity.Anonymous || u == nil {
		return nil
	}
	now, err := r.Env.Users.GetUser(ctx, u.UserID)
	switch {
	case errors.Is(err, ErrNoSuchUser):
	case err != nil:
		return fmt.Errorf("reading the requester again: %w", err)
	case reflect.DeepEqual(now.Info, *u) && maps.EqualFunc(now.Attrs, r.Identity.Attrs, bytes.Equal):
		return nil
	}
	return fmt.Errorf("%w: the requester's record changed during the request", ErrSlowDown)
}

// SameDeleteRules reports whether a and b, two records of one bucket, have the
// versioning, MFA delete and object lock that decide what a delete checks and
// does the same.
func SameDeleteRules(a, b *BucketRecord) bool {
	const flags = meta.BucketVersioned | meta.BucketVersionsSuspended | meta.BucketMFAEnabled | meta.BucketObjLockEnabled
	return a.Info.Flags&flags == b.Info.Flags&flags
}

// storedBucket is the last stored record of a request's bucket that a later
// round of its deletes read. Each round reads the record itself, after the
// version it judges, but rounds that find it unchanged share one, and with it
// one parse of its policy.
type storedBucket struct {
	mu  sync.Mutex
	rec *BucketRecord
}

// read is r under its bucket's record, read past the cache.
func (s *storedBucket) read(ctx context.Context, r *Request) (*Request, error) {
	rec, err := r.Env.Buckets.GetBucketInstanceUncached(ctx, r.BucketRec.Info.Bucket)
	if err != nil {
		return nil, fmt.Errorf("reading bucket %s again: %w", r.BucketRec.Info.Bucket.Name, err)
	}
	return s.under(r, rec), nil
}

// under is a copy of r under rec, or the record of the same content held.
func (s *storedBucket) under(r *Request, rec *BucketRecord) *Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	switch {
	case s.rec == nil:
		s.rec = rec
	case !reflect.DeepEqual(s.rec, rec):
		r.policies().forgetBucket(s.rec)
		s.rec = rec
	}
	fresh := *r
	fresh.BucketRec = s.rec
	return &fresh
}

// lockTarget is the version a delete of key in rec removes for good
// (removalTarget), whose retention and legal hold it checks, and false when
// there is none to check, on a bucket without object lock among others. A
// delete naming a version, null included, removes it, as radosgw checks it
// (check_obj_lock = have_instance() && obj_lock_enabled()); radosgw checks no
// lock for a delete naming none (docs/differences.md, "A delete that removes a
// version for good on an object-lock bucket checks its lock").
func lockTarget(rec *BucketRecord, key meta.ObjKey) (meta.ObjKey, bool) {
	target, removes := removalTarget(rec, key)
	return target, removes && rec.Info.ObjLockEnabled()
}

// removalTarget is the version a delete of key in rec removes for good, and
// false when it removes none: a delete naming no version on a bucket whose
// versioning is enabled writes a delete marker. A delete naming a version,
// null included, removes it. One naming none removes the null version: on a
// bucket whose versioning was never enabled outright, a plain object being
// one, whatever version of the key a radosgw's write left current above it,
// and on one whose versioning is suspended by the null delete marker that
// replaces it.
func removalTarget(rec *BucketRecord, key meta.ObjKey) (meta.ObjKey, bool) {
	switch {
	case key.Instance != "":
		return key, true
	case !rec.Info.VersioningEnabled():
		key.Instance = meta.NullInstance
		return key, true
	}
	return key, false
}

// verifyDeleteLock is verify_object_lock on st, the version target as read,
// when it exists, with deleteUnderLock's bypass, and otherwise on the null
// data a null delete marker read so lies above, which the marker's removal
// would clear with it (ObjectState.NullData): the marker holds no lock.
func verifyDeleteLock(ctx context.Context, r *Request, target meta.ObjKey, st *ObjectState, bypass bool) error {
	if !st.Exists {
		if st.NullData == nil || !st.NullData.Exists {
			return nil
		}
		st = st.NullData
	}
	allowed := bypass && bypassAllowed(ctx, r, target, st)
	err := objectlock.VerifyDelete(st.Attrs, r.Env.Clock(), bypass, allowed)
	switch {
	case errors.Is(err, objectlock.ErrLocked):
		return fmt.Errorf("%w: %s: %w", ErrAccessDenied.WithMessage(msgForbiddenByLock), versionName(r.BucketRec, target), err)
	case err != nil:
		return fmt.Errorf("%w: the lock of %s: %w", ErrUnknown, versionName(r.BucketRec, target), err)
	}
	return nil
}

// bypassAllowed is bypass_perm for a delete of target, whose state st the
// check read: s3:BypassGovernanceRetention on target's object ARN, with the
// request's identity and its bucket's block, authorized by the identity's or
// the bucket's policies, or else for the bucket's owner alone
// (VerifyBucketPermissionOwnerOrPolicy), the object's tags read from st.
// radosgw's verify_bucket_permission falls back to the bucket's ACL, whose
// WRITE grant, everyone's under public-read-write, passes the bypass
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5153-L5156 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5543-L5546 at v20.2.4),
// where Amazon S3 maps no ACL permission to the action (docs/differences.md,
// "No ACL grant authorizes a delete's governance bypass"). Any refusal is
// "not allowed" and fails nothing, as bypass_perm is a bool; one that is no
// access denial, a fault, is logged. The check reads a copy of r, which
// for a DeleteObjects key is the copy Execute took before the keys, as
// another key's response writes the request itself meanwhile.
func bypassAllowed(ctx context.Context, r *Request, target meta.ObjKey, st *ObjectState) bool {
	kr := *r
	kr.Object, kr.ObjState = target, st
	a := policy.S3BypassGovernanceRetention
	err := VerifyBucketPermissionOwnerOrPolicy(ctx, &kr, a, acl.PermFor(a))
	if err != nil && !isAccessDenial(err) {
		slog.WarnContext(ctx, "the governance bypass check failed; the delete is checked without the bypass",
			slog.String("bucket", r.BucketRec.Info.Bucket.Name), slog.String("key", target.Name), slog.String("code", ErrorCode(err)))
	}
	return err == nil
}

// guardRemoval is p held to st, the version the check read, and whether it
// is held: on a versioned bucket st is p's Expect whatever it found, so a
// version written where the read found none, a null version above all,
// refuses the removal as one changed since would. On any other bucket the
// RADOS version of a state that exists is its AssertEpoch, and a state that
// does not exist its Expect. decided says that the lock of st was checked on
// the bucket's stored record, which only a removal held to st may rest on.
func guardRemoval(rec *BucketRecord, p DeleteParams, st *ObjectState, decided bool) (DeleteParams, bool) {
	switch {
	case rec.Info.Versioned() || !st.Exists:
		p.Expect = st
	case st.Epoch != 0:
		p.AssertEpoch = st.Epoch
	default:
		return p, false
	}
	p.LockDecided = decided
	return p, true
}

// verifyLockHeaders is the permission a write naming an object lock needs
// beside s3:PutObject, on the object's ARN: s3:PutObjectRetention when its
// request names a retention, x-amz-object-lock-mode or
// x-amz-object-lock-retain-until-date, and s3:PutObjectLegalHold when it
// names a legal hold, x-amz-object-lock-legal-hold, the actions
// PutObjectRetention and PutObjectLegalHold check. radosgw checks neither
// for a write (docs/ceph-upstream-bugs.md, "radosgw's writes set an object
// lock without s3:PutObjectRetention or s3:PutObjectLegalHold"), so a write
// there stores a lock its requester's policies do not allow, or deny. The
// identity's and the bucket's policies decide, and where neither does, the
// bucket's owner alone passes (VerifyBucketPermissionOwnerOrPolicy): Amazon
// S3 maps no ACL permission to these actions, and the object a write makes
// holds no ACL yet (docs/differences.md, "A write's object-lock headers need
// s3:PutObjectRetention and s3:PutObjectLegalHold"). The write's own
// permission check calls it once s3:PutObject has passed, so Run lets an
// admin through its refusal as through that check's.
func verifyLockHeaders(ctx context.Context, r *Request) error {
	_, hasMode := HeaderValue(r.Header, "X-Amz-Object-Lock-Mode")
	_, hasDate := HeaderValue(r.Header, "X-Amz-Object-Lock-Retain-Until-Date")
	_, hasHold := HeaderValue(r.Header, "X-Amz-Object-Lock-Legal-Hold")
	for _, c := range []struct {
		named bool
		a     policy.Action
	}{{hasMode || hasDate, policy.S3PutObjectRetention}, {hasHold, policy.S3PutObjectLegalHold}} {
		if !c.named {
			continue
		}
		if err := VerifyBucketPermissionOwnerOrPolicy(ctx, r, c.a, acl.PermFor(c.a)); err != nil {
			return fmt.Errorf("%w: the object-lock headers need %s", err, c.a)
		}
	}
	return nil
}

// versionName names key's version in rec for an error.
func versionName(rec *BucketRecord, key meta.ObjKey) string {
	if key.Instance == "" {
		return fmt.Sprintf("%s/%s", rec.Info.Bucket.Name, key.Name)
	}
	return fmt.Sprintf("%s/%s version %q", rec.Info.Bucket.Name, key.Name, key.Instance)
}

// overwriteCheck is the OverwriteCheck of r, a write naming no version: the
// lock decides as it does for a delete naming no version, with no governance
// bypass, which no write asks for. radosgw's writes read no lock.
//
// A record without object lock may be older than the lock, so the bucket's
// record is then read past the cache. When its versioning is enabled the
// version is not r's to replace: the answer is ErrSlowDown, and the client's
// next attempt writes a version of its own. When it has no object lock either,
// nothing protects the attributes and the write goes on, as radosgw's does.
func overwriteCheck(r *Request) OverwriteCheck {
	return func(ctx context.Context, st *ObjectState) error {
		cur := r
		if !r.BucketRec.Info.ObjLockEnabled() {
			var err error
			if cur, err = new(storedBucket).read(ctx, r); err != nil {
				return err
			}
			switch info := &cur.BucketRec.Info; {
			case info.VersioningEnabled():
				return fmt.Errorf("%w: versioning was enabled since the write's bucket was read, and the version it would replace is locked", ErrSlowDown)
			case !info.ObjLockEnabled():
				return nil
			}
		}
		return verifyDeleteLock(ctx, cur, st.Key, st, false)
	}
}
