package op

import (
	"context"
	"errors"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// deleteCheck is the permission check of one delete, as DeleteObject and each
// key of DeleteObjects make it, on the tags of every version the delete takes
// away. radosgw's check reads the tags of the version the key names, the
// current one for a key naming none
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5138-L5151 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L727-L738 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5528-L5541 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L757-L768 at v20.2.4).
// But a delete naming none, on a bucket whose versioning is not enabled,
// removes the null version for good, whatever version is current
// (removalTarget), so the check is made again with the null version's tags
// when that is not the current one, and either refusal is the delete's
// (docs/differences.md, "A delete is checked with the tags of the version it
// removes").
//
// The check keeps the version removed as it read it, and deleteUnderLock holds
// the removal to that state, reading and judging the version again when it
// has changed. A version the delete's marker only hides is not held: a delete
// marker removes nothing.
type deleteCheck struct {
	// key is what the delete names.
	key meta.ObjKey
	// permit is the op's permission check of the key for a request, whose
	// StatForTags is set.
	permit func(ctx context.Context, r *Request) error
	// removed is the version the delete removes, as the last check judged it,
	// a state that does not exist for none; nil when no policy in play names
	// an object's tag, and when the delete removes no version.
	removed *ObjectState
}

// verify makes the check for r. It reads a version only when a policy in play
// names an object's tag, and a second one only for a delete that removes a
// null version that is not current: a key whose current version is no other and
// no delete marker has none below it.
func (c *deleteCheck) verify(ctx context.Context, r *Request) error {
	c.removed = nil
	var st *ObjectState
	err := c.judge(ctx, r, func(ctx context.Context) (*ObjectState, error) {
		var err error
		st, err = statVersion(ctx, r, c.key)
		return st, err
	})
	if err != nil || st == nil {
		return err
	}
	target, removes := removalTarget(r.BucketRec, c.key)
	if !removes {
		return nil
	}
	below := st.DeleteMarker || st.Exists && st.Key.Instance != "" && st.Key.Instance != meta.NullInstance
	if c.key.Instance == "" && below {
		var unread error
		if st, unread = statVersion(ctx, r, target); unread != nil || st.Exists {
			err = c.judge(ctx, r, func(context.Context) (*ObjectState, error) { return st, unread })
		}
		if err != nil {
			return err
		}
	}
	c.removed = st
	return nil
}

// verifyAgain makes the check for r on st, the version the delete removes,
// read again: on the null data below a null delete marker too, which the
// marker's removal would clear with it (ObjectState.NullData). A delete naming
// no version that no longer finds one to remove stays as it was judged.
func (c *deleteCheck) verifyAgain(ctx context.Context, r *Request, st *ObjectState) error {
	judged := st
	switch {
	case st.Exists:
	case st.NullData != nil && st.NullData.Exists:
		judged = st.NullData
	case c.key.Instance == "":
		return nil
	}
	return c.judge(ctx, r, func(context.Context) (*ObjectState, error) { return judged, nil })
}

// tagged reports whether the last check judged the version the delete removes
// by its tags, so that the removal is held to it.
func (c *deleteCheck) tagged() bool { return c != nil && c.removed != nil }

// judge is c.permit for a copy of r whose tags stat reads: other keys of a
// DeleteObjects read r itself.
func (c *deleteCheck) judge(ctx context.Context, r *Request, stat func(context.Context) (*ObjectState, error)) error {
	kr := *r
	kr.StatForTags = stat
	return c.permit(ctx, &kr)
}

// statVersion is StatObject of key in r's bucket, with a missing object a state
// that does not exist, however the store reports it.
func statVersion(ctx context.Context, r *Request, key meta.ObjKey) (*ObjectState, error) {
	st, err := r.Env.Objects.StatObject(ctx, r.BucketRec, key)
	if errors.Is(err, ErrNoSuchKey) {
		return &ObjectState{Bucket: r.BucketRec, Key: key}, nil
	}
	return st, err
}
