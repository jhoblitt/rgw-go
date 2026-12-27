package op

import (
	"context"
	"errors"
	"fmt"
	"maps"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// PutObjectACL is RGWPutACLs at object scope
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5738-L5928 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6316-L6590 at v20.2.4).
// Build is the handler's closure over the authorizer's policy builder: it
// receives the object's stored policy once Init has read the head, and
// returns the new policy, or its refusal already mapped to an S3 error.
type PutObjectACL struct {
	// Versioned is that the request names a version instance, which selects
	// the action. Init sets it from the request.
	Versioned bool
	Build     func(existing acl.Policy) (acl.Policy, error)
}

var _ Op = (*PutObjectACL)(nil)

// Name is RGWPutACLs::name, which the bucket ACL shares.
func (o *PutObjectACL) Name() string { return "put_acls" }

// Action is the action RGWPutACLs::verify_permission authorizes for an
// object.
func (o *PutObjectACL) Action() policy.Action {
	if o.Versioned {
		return policy.S3PutObjectVersionAcl
	}
	return policy.S3PutObjectAcl
}

// OpMask is RGW_OP_TYPE_WRITE.
func (o *PutObjectACL) OpMask() uint32 { return OpTypeWrite }

// Init loads the bucket and the object's head, which read_permissions reads
// for an object update op
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1910-L1913 at v19.2.6).
func (o *PutObjectACL) Init(ctx context.Context, r *Request) error {
	o.Versioned = r.Object.Instance != ""
	return statHead(ctx, r)
}

// VerifyPermission is RGWPutACLs::verify_permission for an object.
func (o *PutObjectACL) VerifyPermission(ctx context.Context, r *Request) error {
	a := o.Action()
	return VerifyObjectPermission(ctx, r, a, acl.PermFor(a))
}

// Execute is RGWPutACLs::execute for an object
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5821-L5928 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6467-L6590 at v20.2.4):
// Build from s->object_acl, the head's policy or its owner's default
// (ObjectACLFor); the refusal of a public policy under a block of public
// ACLs; and modify_obj_attrs, which writes the object's attrs back whole with
// the ACL replaced
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L2401-L2419 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2994 at v20.2.4).
// radosgw answers a lost race with success and leaves the ACL unwritten
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5925-L5927 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6587-L6589 at v20.2.4;
// docs/ceph-upstream-bugs.md, "radosgw's PutBucketAcl answers success when
// its write loses a race"). rgw-go retries it through
// RetryRacedWriteReauthorized, reading the head again and authorizing the
// requester against it before each retry, and refuses a new owner and a
// public policy under a block of public ACLs against the ACL and the bucket
// each try read, so a retry never writes back an owner a concurrent change
// replaced, nor writes for a requester a concurrent change refused. A retry
// that passes them and finds the requested ACL in place writes nothing and
// succeeds; once the retries are spent it answers ConcurrentModification
// (docs/differences.md). An object in a bucket whose ownership setting is
// BucketOwnerEnforced refuses the write first, before Build reads the body,
// and so does each try against the bucket it read (aclsDisabled).
func (o *PutObjectACL) Execute(ctx context.Context, r *Request) error {
	if err := aclsDisabled(r.BucketRec); err != nil {
		return err
	}
	existing, err := ObjectACLFor(ctx, r.ObjState, r.BucketRec)
	if err != nil {
		return err
	}
	p, err := o.Build(existing)
	if err != nil {
		return err
	}
	encoded := encodeAt(p, r.Env.Zone.Release())
	a := o.Action()
	reread := func() error {
		st, err := r.Env.Objects.StatObject(ctx, r.BucketRec, r.Object)
		if err != nil {
			return err
		}
		r.ObjState = st
		return nil
	}
	verify := func() error { return VerifyObjectPermission(ctx, r, a, acl.PermFor(a)) }
	raced := false
	return RetryRacedWriteReauthorized(ctx, r, reread, verify, func() error {
		if err := aclsDisabled(r.BucketRec); err != nil {
			return err
		}
		current, err := ObjectACLFor(ctx, r.ObjState, r.BucketRec)
		if err != nil {
			return err
		}
		if aclOwnerChanged(current.Owner.ID, p.Owner.ID) {
			return ErrAccessDenied.WithMessage("Cannot modify ACL Owner")
		}
		if blockPublicACLs(r.BucketRec) && p.IsPublic() {
			return fmt.Errorf("%w: a public acl under a block of public acls", ErrAccessDenied)
		}
		if raced && aclInPlace(r.ObjState.Attrs, current, p) {
			return nil
		}
		raced = true
		return modifyObjAttr(ctx, r, meta.AttrACL, encoded)
	})
}

// RetryRacedWriteReauthorized is RetryRacedBucketWrite with the requester
// authorized again before every retry. Each retry first runs reread, which
// reads again whatever the write and its authorization depend on beyond the
// bucket RetryRacedBucketWrite has just read (an object's head, for an
// object's write), then verify, the op's permission check against what was
// read. A refusal ends the write with it, as Run would answer it: an admin
// is let through an access denial that is not marked BeforeVerify, as Run
// lets one through. radosgw authorizes a request once, before any retry
// (retry_raced_bucket_write,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.h#L183-L196 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L197-L210 at v20.2.4),
// so a retry can write for a requester whom the change it lost to refused;
// rgw-go writes nothing for them (docs/differences.md).
//
// Every write of a bucket's settings and of an object's ACL runs through here, and
// only here is its user judged again, before the first try: a suspension may have
// been answered while the request's body was on its way (refuseSuspended), and what
// such a write lets others do outlasts it. A write of an object, its tags, its
// retention or its legal hold is not judged again: one request's worth.
func RetryRacedWriteReauthorized(ctx context.Context, r *Request, reread, verify, f func() error) error {
	if err := refuseSuspended(ctx, r); err != nil {
		return err
	}
	retry := false
	return RetryRacedBucketWrite(ctx, r, func() error {
		if retry {
			if reread != nil {
				if err := reread(); err != nil {
					return err
				}
			}
			if err := reauthorize(r, verify); err != nil {
				return err
			}
		}
		retry = true
		return f()
	})
}

// reauthorize is verify, an op's permission check run again, as Run would answer
// it.
func reauthorize(r *Request, verify func() error) error {
	if err := verify(); err != nil && (IsBeforeVerify(err) || !r.Identity.Admin || !isAccessDenial(err)) {
		return err
	}
	return nil
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *PutObjectACL) Complete(context.Context, *Request) {}

// PutObjectTagging is RGWPutObjTags
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1076-L1109 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1275-L1327 at v20.2.4)
// with the tag set the handler parsed.
type PutObjectTagging struct {
	// Versioned is that the request names a version instance, which selects
	// the action. Init sets it from the request.
	Versioned bool
	Set       tags.Set
	// Params, when set, is the protocol's get_params, which reads and parses
	// the body into Set: Execute calls it first, once the requester is
	// authorized, as RGWPutObjTags::execute calls get_params
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1095 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1294 at v20.2.4),
	// unless the authorizer has asked for the tags. It is called once.
	Params func(ctx context.Context, o *PutObjectTagging) error

	paramsRead bool
	paramsErr  error
}

var _ Op = (*PutObjectTagging)(nil)

// Name is RGWPutObjTags::name.
func (o *PutObjectTagging) Name() string { return "put_obj_tags" }

// Action is the action RGWPutObjTags::verify_permission authorizes.
func (o *PutObjectTagging) Action() policy.Action {
	if o.Versioned {
		return policy.S3PutObjectVersionTagging
	}
	return policy.S3PutObjectTagging
}

// OpMask is RGW_OP_TYPE_WRITE.
func (o *PutObjectTagging) OpMask() uint32 { return OpTypeWrite }

// Init loads the bucket and the object's head, which read_permissions reads
// for an object update op.
func (o *PutObjectTagging) Init(ctx context.Context, r *Request) error {
	o.Versioned = r.Object.Instance != ""
	return statHead(ctx, r)
}

// params calls Params the first time, and answers what it answered from then on.
func (o *PutObjectTagging) params(ctx context.Context) error {
	if !o.paramsRead && o.Params != nil {
		o.paramsErr = o.Params(ctx, o)
	}
	o.paramsRead = true
	return o.paramsErr
}

// VerifyPermission is RGWPutObjTags::verify_permission, with the tags the
// request sets, which radosgw leaves out (docs/differences.md,
// "PutObjectTagging is judged with the tags its body sets"). They are in its
// body, and an x-amz-tagging header it sends sets none. The body is read here
// only where a policy asks for them and some tags would have the request allowed
// (TagConditions.Read), so that no other refusal waits for it. One that does not
// read or parse has tags that cannot be told, and its error is Execute's to
// answer.
func (o *PutObjectTagging) VerifyPermission(ctx context.Context, r *Request) error {
	a := o.Action()
	r.Tags = &TagConditions{Read: func() (*tags.Set, bool) {
		if err := o.params(ctx); err != nil {
			return nil, false
		}
		return &o.Set, true
	}}
	return VerifyObjectPermission(ctx, r, a, acl.PermFor(a))
}

// Execute is RGWPutObjTags::execute: Params, then modify_obj_attrs with the
// tag set as get_params encodes it, empty or not, where a lost race is 409
// OperationAborted
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1104-L1108 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1322-L1326 at v20.2.4).
// A missing object, which radosgw refuses while it reads the object before
// authorizing, is refused before Params reads the body.
func (o *PutObjectTagging) Execute(ctx context.Context, r *Request) error {
	if r.ObjState == nil || !r.ObjState.Exists {
		return fmt.Errorf("%w: %s", ErrNoSuchKey, r.Object.Name)
	}
	if err := o.params(ctx); err != nil {
		return err
	}
	err := modifyObjAttr(ctx, r, tags.Attr, encodeAt(o.Set, r.Env.Zone.Release()))
	if errors.Is(err, ErrConcurrentModification) {
		return ErrTagConflict
	}
	return err
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *PutObjectTagging) Complete(context.Context, *Request) {}

// DeleteObjectTagging is RGWDeleteObjTags
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1117-L1139 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1335-L1376 at v20.2.4).
type DeleteObjectTagging struct {
	// Versioned is that the request names a version instance, which selects
	// the action. Init sets it from the request.
	Versioned bool
}

var _ Op = (*DeleteObjectTagging)(nil)

// Name is RGWDeleteObjTags::name.
func (o *DeleteObjectTagging) Name() string { return "delete_obj_tags" }

// Action is the action RGWDeleteObjTags::verify_permission authorizes.
func (o *DeleteObjectTagging) Action() policy.Action {
	if o.Versioned {
		return policy.S3DeleteObjectVersionTagging
	}
	return policy.S3DeleteObjectTagging
}

// OpMask is RGW_OP_TYPE_DELETE.
func (o *DeleteObjectTagging) OpMask() uint32 { return OpTypeDelete }

// Init loads the bucket and the object's head, which read_permissions reads
// for a DELETE of ?tagging
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1920-L1923 at v19.2.6).
func (o *DeleteObjectTagging) Init(ctx context.Context, r *Request) error {
	o.Versioned = r.Object.Instance != ""
	return statHead(ctx, r)
}

// VerifyPermission is RGWDeleteObjTags::verify_permission.
func (o *DeleteObjectTagging) VerifyPermission(ctx context.Context, r *Request) error {
	a := o.Action()
	return VerifyObjectPermission(ctx, r, a, acl.PermFor(a))
}

// Execute is RGWDeleteObjTags::execute as v20.2.4 runs it, on both releases:
// the object's attrs loaded, then delete_obj_attrs, so that the store
// advances the mtime it read
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1351-L1376 at v20.2.4).
// v19.2.6 skips the load and stamps the object with the epoch plus a
// nanosecond (docs/ceph-upstream-bugs.md, "Squid's DeleteObjectTagging
// stamps the object with the epoch plus one nanosecond";
// docs/differences.md). The state is the version Init resolved, for a key
// named without a version the current one, where delete_obj_attrs writes
// the key as named, on a versioned key its OLH head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L2422-L2430 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3014-L3022 at v20.2.4;
// docs/ceph-upstream-bugs.md, "radosgw's DeleteObjectTagging naming no
// version writes the key's OLH head, not its current version";
// docs/differences.md, "DeleteObjectTagging naming no version removes the
// current version's tags").
func (o *DeleteObjectTagging) Execute(ctx context.Context, r *Request) error {
	if r.ObjState == nil || !r.ObjState.Exists {
		return fmt.Errorf("%w: %s", ErrNoSuchKey, r.Object.Name)
	}
	return r.Env.Objects.SetObjectAttrs(ctx, r.ObjState, nil, []string{tags.Attr})
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *DeleteObjectTagging) Complete(context.Context, *Request) {}

// modifyObjAttr is RadosObject::modify_obj_attrs: the object's attrs as Init
// read them, with name set to value, written back whole.
func modifyObjAttr(ctx context.Context, r *Request, name string, value []byte) error {
	attrs := maps.Clone(r.ObjState.Attrs)
	if attrs == nil {
		attrs = map[string][]byte{}
	}
	attrs[name] = value
	return r.Env.Objects.SetObjectAttrs(ctx, r.ObjState, attrs, nil)
}
