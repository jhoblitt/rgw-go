package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// Evaluator implements op.Authorizer: radosgw's verify_user_permission,
// verify_bucket_permission and verify_object_permission through the request
// state
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1250-L1637 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1263-L1699 at v20.2.4),
// preceded by the refusals radosgw makes before verify_permission, which it
// marks with op.BeforeVerify. The policy language follows the configured
// release; the checks outside it, the admin bypasses,
// x-amz-expected-bucket-owner and RestrictPublicBuckets, are v20.2.4's on
// both releases (docs/differences.md).
type Evaluator struct {
	cfg         Config
	sem         policy.Semantics
	groupWarned sync.Map // user id -> struct{}: IAM group members already logged
}

var _ op.Authorizer = (*Evaluator)(nil)

// New returns an Evaluator for cfg.
func New(cfg Config) *Evaluator {
	return &Evaluator{cfg: cfg, sem: policy.SemanticsFor(cfg.Release)}
}

// deniedAsGroupMember refuses an identity that belongs to an IAM group.
// radosgw loads each group's inline and managed policies with the user's
// own at authentication (load_account_and_policies,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L170-L184 at v19.2.6
// and v20.2.4) and evaluates them on every request, so a group's Deny
// refuses what the user's policies and the ACLs allow. With no group store
// to read them from, evaluating the rest could grant what radosgw denies;
// an admin identity still passes through op.Run's override, as it does
// after any policy denial
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L228-L239 at v20.2.4).
func (e *Evaluator) deniedAsGroupMember(ctx context.Context, id *op.Identity) error {
	if id.User == nil || len(id.User.GroupIDs) == 0 {
		return nil
	}
	uid := id.User.UserID.String()
	if _, logged := e.groupWarned.LoadOrStore(uid, struct{}{}); !logged {
		slog.WarnContext(ctx, "refusing an iam group member: group policies are not evaluated",
			slog.String("user", uid), slog.Int("groups", len(id.User.GroupIDs)))
	}
	return fmt.Errorf("%w: %s belongs to an iam group", op.ErrAccessDenied, uid)
}

// createBucketActions are the actions Amazon S3 requires beside
// s3:CreateBucket for a bucket created with object lock, an ACL other than
// private or an x-amz-object-ownership, which op.CreateBucket authorizes
// through VerifyUser on the new bucket. radosgw authorizes s3:CreateBucket
// alone (docs/differences.md, "CreateBucket with object lock is authorized as
// s3:PutBucketObjectLockConfiguration and s3:PutBucketVersioning too",
// "CreateBucket with an ACL other than private is authorized as
// s3:PutBucketAcl too" and "CreateBucket with x-amz-object-ownership is
// authorized as s3:PutBucketOwnershipControls too"), and so a subuser's
// access level limits that action alone.
var createBucketActions = map[policy.Action]bool{
	policy.S3PutBucketAcl:                     true,
	policy.S3PutBucketObjectLockConfiguration: true,
	policy.S3PutBucketVersioning:              true,
	policy.S3PutBucketOwnershipControls:       true,
}

// VerifyUser is verify_user_permission for an action on no bucket:
// ListAllMyBuckets (RGWListBuckets::verify_permission,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2489-L2500 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2721-L2732 at v20.2.4)
// and CreateBucket (RGWCreateBucket::verify_permission,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3215-L3245 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L3443-L3472 at v20.2.4,
// whose max-buckets check is the op's). s3:CreateBucket, and each action
// of createBucketActions, is evaluated on the ARN of the bucket the
// request creates, every other action on "*".
//
// Where no policy decides, a subuser's access level does, which radosgw reads
// only where it evaluates an ACL (docs/differences.md, "A subuser's access
// level limits creating and listing its user's buckets").
//
// The document of a CreateBucket is read here, where radosgw reads it once the
// request is authorized, and only for a Deny that asks for its location
// constraint, so that no other refusal waits for a body (docs/differences.md,
// "A Deny reads the condition keys Amazon S3 sets").
func (e *Evaluator) VerifyUser(ctx context.Context, r *op.Request, a policy.Action) error {
	ids, err := e.identityPolicies(r)
	if err != nil {
		return e.decided(ctx, a, "identity policies do not decode", err)
	}
	if err := e.deniedAsGroupMember(ctx, &r.Identity); err != nil {
		return e.decided(ctx, a, "iam group member", err)
	}
	id := identity{id: &r.Identity}
	arn := policy.ARN{Partition: policy.PartitionAWS, Service: policy.ServiceS3, Account: r.Identity.Tenant, Resource: "*"}
	if a == policy.S3CreateBucket {
		if id.IsAnonymous() {
			return e.decided(ctx, a, "anonymous", op.ErrAccessDenied)
		}
		arn = policy.BucketARN(r.Tenant, r.Bucket)
	}
	if createBucketActions[a] {
		arn = policy.BucketARN(r.Tenant, r.Bucket)
	}
	if a == policy.S3CreateBucket && r.ReadCreate != nil &&
		slices.ContainsFunc(ids, func(p *policy.Policy) bool { return p.DenyReads("s3:LocationConstraint", a) }) {
		r.Create = r.ReadCreate()
	}
	env := buildEnv(e.cfg, r, a, envTags{}, requestVersion(r))
	effect, rule := e.evaluate(ctx, r, env, id, false, id.IdentityType() == meta.IdentityRoot, a, arn, nil, ids)
	switch effect {
	case policy.Deny:
		return e.decided(ctx, a, rule, op.ErrAccessDenied)
	case policy.Pass:
		// verify_user_permission makes a policy mandatory for an account
		// user
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1305-L1308 at v19.2.6,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1318-L1321 at v20.2.4);
		// verify_user_permission_no_policy refuses a role and finds no user
		// ACL for S3, which allows
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1281-L1297,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1294-L1310).
		switch {
		case r.Identity.Account != nil:
			return e.decided(ctx, a, "no policy allows an account user", op.ErrAccessDenied)
		case id.IdentityType() == meta.IdentityRole:
			return e.decided(ctx, a, "no policy allows a role", op.ErrAccessDenied)
		case !createBucketActions[a] && id.levelLacks(acl.PermFor(a)):
			return e.decided(ctx, a, "subuser access level", op.ErrAccessDenied)
		}
		rule = "no user acl"
	}
	if a == policy.S3CreateBucket && r.Identity.Tenant != r.Tenant && id.IdentityType() != meta.IdentityRole {
		return e.decided(ctx, a, "bucket in another tenant", op.ErrAccessDenied)
	}
	return e.decided(ctx, a, rule, nil)
}

// VerifyBucket is verify_bucket_permission(s, op)
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1461-L1477 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1498-L1514 at v20.2.4)
// against r.BucketRec for the key r names, after the refusals
// init_permissions makes on the request's bucket.
func (e *Evaluator) VerifyBucket(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission) error {
	return e.verifyRequestBucket(ctx, r, a, perm, false)
}

// VerifyBucketOwnerOrPolicy is VerifyBucket with the bucket owner in place
// of the ACL fallback: where no identity or bucket policy decides, the
// bucket's owner passes and every other requester is refused, whatever the
// bucket's ACL grants. radosgw checks the public access block's ops through
// verify_bucket_permission, whose fallback lets any WRITE_ACP grantee put or
// delete the block and any READ_ACP grantee read it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1370-L1371 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1392-L1393 at v20.2.4),
// where Amazon S3 maps those ACL permissions to s3:PutBucketAcl and
// s3:GetBucketAcl alone
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/acl-overview.html#acl-access-policy-permission-mapping;
// docs/differences.md, "No ACL grant authorizes the public access block's
// ops"). Every other step is VerifyBucket's.
func (e *Evaluator) VerifyBucketOwnerOrPolicy(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission) error {
	return e.verifyRequestBucket(ctx, r, a, perm, true)
}

// verifyRequestBucket is VerifyBucket, with the bucket owner in place of the
// ACL fallback when ownerOnly.
func (e *Evaluator) verifyRequestBucket(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission, ownerOnly bool) error {
	ids, b, rule, err := e.requestPrelude(ctx, r)
	if err != nil {
		return e.decided(ctx, a, rule, err)
	}
	if err := e.deniedAsGroupMember(ctx, &r.Identity); err != nil {
		return e.decided(ctx, a, "iam group member", err)
	}
	return e.verifyBucket(ctx, r, a, perm, b, b.block, r.Object, ids, formBucket, ownerOnly)
}

// VerifyObject is verify_object_permission(s, op)
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1625-L1637 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1688-L1699 at v20.2.4)
// against r.ObjState, after objectPrelude's refusals.
func (e *Evaluator) VerifyObject(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission) error {
	p, err := e.objectPrelude(ctx, r, a)
	if err != nil {
		return err
	}
	if err := e.deniedAsGroupMember(ctx, &r.Identity); err != nil {
		return e.decided(ctx, a, "iam group member", err)
	}
	return e.verifyObject(ctx, r, a, perm, p.bucket, p.bucket.block, p.obj, p.acl, r.Object.Name, p.ids, formObject)
}

// VerifyObjectPrelude is objectPrelude alone: VerifyObject's refusals
// before the object's permission, which it never evaluates, so it refuses
// an IAM group member only where missingObject does. The refusal of a
// request that names no bucket, which VerifyObject leaves unmarked, is
// marked too: no object op meets it once its Init has loaded the bucket.
func (e *Evaluator) VerifyObjectPrelude(ctx context.Context, r *op.Request) error {
	_, err := e.objectPrelude(ctx, r, policy.ActionNone)
	if err != nil && !op.IsBeforeVerify(err) {
		return op.BeforeVerify(err)
	}
	return err
}

// objectInputs are what objectPrelude read for the object's permission.
type objectInputs struct {
	ids    []*policy.Policy
	bucket bucketInputs
	obj    *op.ObjectState
	acl    acl.Policy
}

// objectPrelude makes the refusals init_permissions and read_permissions
// make for an object op, each marked: requestPrelude's, which leaves a
// request that names no bucket unmarked; read_obj_policy's rule for a
// missing object; and an object ACL that does not decode
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L385-L447 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L415-L477 at v20.2.4).
// It logs each decision under a.
func (e *Evaluator) objectPrelude(ctx context.Context, r *op.Request, a policy.Action) (objectInputs, error) {
	ids, b, rule, err := e.requestPrelude(ctx, r)
	if err != nil {
		return objectInputs{}, e.decided(ctx, a, rule, err)
	}
	obj := r.ObjState
	if obj == nil || !obj.Exists {
		key := r.Object.Name
		if obj != nil {
			key = obj.Key.Name
		}
		return objectInputs{}, e.missingObject(ctx, r, a, b, b.block, key, ids, op.BeforeVerify)
	}
	oacl, err := op.ObjectACLFor(ctx, obj, b.rec)
	if err != nil {
		return objectInputs{}, e.decided(ctx, a, "object acl does not decode", op.BeforeVerify(err))
	}
	return objectInputs{ids: ids, bucket: b, obj: obj, acl: oacl}, nil
}

// VerifyBucketIn is VerifyBucket against an explicit bucket and the key its
// ARN carries, Name "" for the bucket ARN: CopyObject's source
// (RGWCopyObj::verify_permission,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5407-L5460 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5973-L6026 at v20.2.4)
// and DeleteObjects' per-key check
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6818-L6838 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7743-L7775 at v20.2.4).
// The resource's inputs are bucket's: its ACL, its object ownership, its
// owner, its policy parsed with its own tenant, and its public-access block,
// which applies with the request's bucket's. The request's bucket supplies
// requester pays and the x-amz-expected-bucket-owner comparison. A copy
// source's suspended bucket and undecodable ACL or block are refused
// unmarked, as radosgw reads a source inside verify_permission; a source
// policy that does not parse is refused marked, and for every requester.
func (e *Evaluator) VerifyBucketIn(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission, bucket *op.BucketRecord, key meta.ObjKey) error {
	ids, b, reqBlock, rule, err := e.explicitPrelude(ctx, r, bucket)
	if err != nil {
		return e.decided(ctx, a, rule, err)
	}
	if err := e.deniedAsGroupMember(ctx, &r.Identity); err != nil {
		return e.decided(ctx, a, "iam group member", err)
	}
	return e.verifyBucket(ctx, r, a, perm, b, reqBlock, key, ids, formBucketIn, false)
}

// VerifyObjectIn is VerifyObject against an explicit object in an explicit
// bucket, UploadPartCopy's source (RGWPutObj::verify_permission,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3920-L3963 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4129-L4172 at v20.2.4),
// with VerifyBucketIn's inputs; an object without an ACL of its own gets a
// default one owned by bucket's owner. A missing object takes
// read_obj_policy's rule on bucket, unmarked.
func (e *Evaluator) VerifyObjectIn(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission, bucket *op.BucketRecord, obj *op.ObjectState) error {
	ids, b, reqBlock, rule, err := e.explicitPrelude(ctx, r, bucket)
	if err != nil {
		return e.decided(ctx, a, rule, err)
	}
	if obj == nil || !obj.Exists {
		var key string
		if obj != nil {
			key = obj.Key.Name
		}
		return e.missingObject(ctx, r, a, b, reqBlock, key, ids, unmarked)
	}
	oacl, err := op.ObjectACLFor(ctx, obj, bucket)
	if err != nil {
		return e.decided(ctx, a, "object acl does not decode", err)
	}
	if err := e.deniedAsGroupMember(ctx, &r.Identity); err != nil {
		return e.decided(ctx, a, "iam group member", err)
	}
	return e.verifyObject(ctx, r, a, perm, b, reqBlock, obj, oacl, obj.Key.Name, ids, formObjectIn)
}

// VerifyMarkerIn is VerifyBucketIn on the ARN of key, a delete marker's
// version, with the bucket owner in place of the ACL fallback: Amazon S3
// says "A delete marker isn't associated with an access control list (ACL)
// value"
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/DeleteMarker.html),
// so where no identity or bucket policy decides, only bucket's owner passes.
// An admin passes whatever the policies say, as op.Run lets one through a
// policy's refusal. radosgw makes no such check: it answers a marker's
// version as a missing object.
func (e *Evaluator) VerifyMarkerIn(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission, bucket *op.BucketRecord, key meta.ObjKey) error {
	ids, b, reqBlock, rule, err := e.explicitPrelude(ctx, r, bucket)
	if err != nil {
		return e.decided(ctx, a, rule, err)
	}
	if err := e.deniedAsGroupMember(ctx, &r.Identity); err != nil {
		return e.decided(ctx, a, "iam group member", err)
	}
	if r.Identity.Admin {
		return e.decided(ctx, a, "delete marker, admin", nil)
	}
	return e.verifyBucket(ctx, r, a, perm, b, reqBlock, key, ids, formBucketIn, true)
}

func unmarked(err error) error { return err }

// decided logs which rule decided a check and returns err, nil when allowed.
func (e *Evaluator) decided(ctx context.Context, a policy.Action, rule string, err error) error {
	slog.DebugContext(ctx, "authorization decided", slog.String("op", a.String()), slog.String("rule", rule))
	return err
}

// identityPolicies are the identity's policies, refused as authentication
// refuses them, before any check: radosgw loads the user's account and its
// policies at authentication (load_account_and_policies,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L135-L187 at v19.2.6
// and v20.2.4) and fails it with -EPERM when one does not decode
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L548-L554 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth.cc#L563-L569 at v20.2.4).
// A user of an account that is not loaded is refused too, rather than
// judged by the ACLs as a user outside any account would be.
func (e *Evaluator) identityPolicies(r *op.Request) ([]*policy.Policy, error) {
	if u := r.Identity.User; u != nil && u.AccountID != "" && r.Identity.Account == nil {
		return nil, op.BeforeVerify(fmt.Errorf("%w: account %s of %s is not loaded", op.ErrAccessDenied, u.AccountID, u.UserID))
	}
	ids, err := r.IdentityPolicies(e.cfg.Release, []string{attrUserPolicy, attrManagedPolicy}, identityPolicies)
	if err != nil {
		return nil, op.BeforeVerify(fmt.Errorf("%w: %w", op.ErrAccessDenied, err))
	}
	return ids, nil
}

// requestPrelude is what VerifyBucket and VerifyObject read before the
// object: the identity's policies and the request's bucket, each refusal
// marked, with the rule that refused.
func (e *Evaluator) requestPrelude(ctx context.Context, r *op.Request) ([]*policy.Policy, bucketInputs, string, error) {
	ids, err := e.identityPolicies(r)
	if err != nil {
		return nil, bucketInputs{}, "identity refused", err
	}
	if r.BucketRec == nil {
		return nil, bucketInputs{}, "request names no bucket", op.ErrAccessDenied
	}
	b, err := e.requestBucket(ctx, r)
	if err != nil {
		return nil, bucketInputs{}, "request bucket refused", err
	}
	return ids, b, "", nil
}

// explicitPrelude is what VerifyBucketIn and VerifyObjectIn read before the
// object: the identity's policies, the explicit bucket, and the request's
// bucket's public-access block, which refuses unmarked when it does not
// decode.
func (e *Evaluator) explicitPrelude(ctx context.Context, r *op.Request, bucket *op.BucketRecord) ([]*policy.Policy, bucketInputs, *acl.PublicAccessBlock, string, error) {
	ids, err := e.identityPolicies(r)
	if err != nil {
		return nil, bucketInputs{}, nil, "identity refused", err
	}
	if bucket == nil {
		return nil, bucketInputs{}, nil, "no bucket", op.ErrAccessDenied
	}
	b, err := e.explicitBucket(ctx, r, bucket)
	if err != nil {
		return nil, bucketInputs{}, nil, "explicit bucket refused", err
	}
	reqBlock, err := publicAccess(r.BucketRec)
	if err != nil {
		return nil, bucketInputs{}, nil, "request bucket block does not decode", err
	}
	return ids, b, reqBlock, "", nil
}

// bucketInputs are what a check reads from the bucket that holds its
// resource: the record, its ACL, whose owner is radosgw's s->bucket_owner, its
// stored policy and its public-access block.
type bucketInputs struct {
	rec    *op.BucketRecord
	acl    acl.Policy
	policy *policy.Policy
	block  *acl.PublicAccessBlock
}

// enforced is whether the bucket's object ownership is BucketOwnerEnforced, as
// one that cannot be read counts: neither its ACL nor any of its objects'
// grants anything, and its owner owns every object in it, whoever the object's
// ACL names (op.ObjectACLFor). The setting is the bucket's that holds the
// resource, a copy source's own for its source, and comes with the bucket's
// record.
func (b *bucketInputs) enforced() bool {
	return acl.OwnershipOf(b.rec.Attrs) == acl.BucketOwnerEnforced
}

func suspended(rec *op.BucketRecord) bool { return rec.Info.Flags&meta.BucketSuspended != 0 }

// requestBucket reads r.BucketRec as rgw_build_bucket_policies does in
// init_permissions
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L494-L623 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L524-L653 at v20.2.4),
// marking each refusal. A policy that does not parse refuses all but an
// admin, and replaces a suspended bucket's or an undecodable ACL's refusal,
// as the policy's -EACCES overwrites read_bucket_policy's result
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L598-L615 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L628-L645 at v20.2.4);
// a public-access block that does not decode is refused the same way
// (docs/differences.md). For an admin the failed policy or block is none. A
// suspended bucket refuses all but an admin (read_bucket_policy,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L366-L370 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L396-L400 at v20.2.4).
func (e *Evaluator) requestBucket(ctx context.Context, r *op.Request) (bucketInputs, error) {
	rec := r.BucketRec
	admin := r.Identity.Admin
	bp, perr := r.BucketPolicy(ctx, rec, e.cfg.Release)
	block, berr := publicAccess(rec)
	if err := errors.Join(perr, berr); err != nil && !admin {
		return bucketInputs{}, op.BeforeVerify(fmt.Errorf("%w: %w", op.ErrAccessDenied, err))
	}
	if perr != nil {
		bp = nil
	}
	if berr != nil {
		block = nil
	}
	if suspended(rec) && !admin {
		return bucketInputs{}, op.BeforeVerify(fmt.Errorf("%w: bucket %s", op.ErrUserSuspended, rec.Info.Bucket.Name))
	}
	bacl, err := op.BucketACLFor(ctx, rec)
	if err != nil {
		return bucketInputs{}, op.BeforeVerify(err)
	}
	return bucketInputs{rec: rec, acl: bacl, policy: bp, block: block}, nil
}

// explicitBucket reads a copy source's bucket as read_obj_policy does inside
// verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L385-L419 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L415-L449 at v20.2.4):
// a suspended bucket refuses all but an admin, unmarked. Its policy is
// parsed there with no handler, and radosgw's process terminates when it
// does not parse (docs/ceph-upstream-bugs.md, "radosgw terminates on a copy
// source or system request whose bucket policy does not parse"); rgw-go
// refuses the request for every requester instead, marked. An ACL or block
// that does not decode is refused unmarked.
func (e *Evaluator) explicitBucket(ctx context.Context, r *op.Request, rec *op.BucketRecord) (bucketInputs, error) {
	if suspended(rec) && !r.Identity.Admin {
		return bucketInputs{}, fmt.Errorf("%w: bucket %s", op.ErrUserSuspended, rec.Info.Bucket.Name)
	}
	bp, err := r.BucketPolicy(ctx, rec, e.cfg.Release)
	if err != nil {
		return bucketInputs{}, op.BeforeVerify(fmt.Errorf("%w: %w", op.ErrAccessDenied, err))
	}
	block, err := publicAccess(rec)
	if err != nil {
		return bucketInputs{}, err
	}
	bacl, err := op.BucketACLFor(ctx, rec)
	if err != nil {
		return bucketInputs{}, err
	}
	return bucketInputs{rec: rec, acl: bacl, policy: bp, block: block}, nil
}

// form is which Authorizer method a check comes from, which with the action
// selects the op whose tag keys it adds.
type form uint8

const (
	formBucket form = iota
	formBucketIn
	formObject
	formObjectIn
)

// verifyBucket checks a against b's bucket, or the key it holds, with the
// bucket owner in place of the ACL fallback when ownerOnly.
func (e *Evaluator) verifyBucket(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission,
	b bucketInputs, reqBlock *acl.PublicAccessBlock, key meta.ObjKey, ids []*policy.Policy, f form, ownerOnly bool,
) error {
	bid := b.rec.Info.Bucket
	arn := policy.BucketARN(bid.Tenant, bid.Name)
	if key.Name != "" {
		arn = policy.ObjectARN(bid.Tenant, bid.Name, key.Name)
	}
	ts, err := e.tagAdder(ctx, r, a, b, key, nil, ids, f)
	if err != nil {
		return e.decided(ctx, a, "tags unreadable", tagReadError(ctx, r, err))
	}
	v := requestVersion(r)
	if f == formBucketIn {
		v = keyVersion(key)
	}
	return e.judge(ctx, r, ts, v, &check{
		a: a, perm: perm, arn: arn, ids: ids, bucket: b, reqBlock: reqBlock, ownerOnly: ownerOnly,
	})
}

func (e *Evaluator) verifyObject(ctx context.Context, r *op.Request, a policy.Action, perm acl.Permission,
	b bucketInputs, reqBlock *acl.PublicAccessBlock, obj *op.ObjectState, oacl acl.Policy, key string,
	ids []*policy.Policy, f form,
) error {
	ts, err := e.tagAdder(ctx, r, a, b, r.Object, obj, ids, f)
	if err != nil {
		return e.decided(ctx, a, "tags unreadable", tagReadError(ctx, r, err))
	}
	bid := b.rec.Info.Bucket
	v := requestVersion(r)
	if f == formObjectIn {
		v = stateVersion(obj)
	}
	return e.judge(ctx, r, ts, v, &check{
		a: a, perm: perm, arn: policy.ObjectARN(bid.Tenant, bid.Name, key), ids: ids,
		bucket: b, reqBlock: reqBlock, object: &oacl,
	})
}

// judge decides c in the environment of its request, whose tag keys ts adds,
// on version v. Tags the request sets that its op has yet to find
// (op.TagConditions.Read) are asked for only where a policy reads them and the
// request would be allowed for some set of them, which a first evaluation that
// leaves them open tells. Where a policy reads a copy's source whose version is
// not known yet, the op is told to have the check made again once it is
// (op.CopySource.JudgeAgain). An evaluation another follows has a budget of its
// own, so that a request keeps what it had left for the one that decides.
func (e *Evaluator) judge(ctx context.Context, r *op.Request, ts envTags, v objectVersion, c *check) error {
	apart := func() *op.Request {
		own := *r
		own.PolicyBudget = policy.NewBudget()
		return &own
	}
	if t := r.Tags; t != nil && t.Read != nil && holdsRequestTags(c.a) && c.reads(anyRequestTagKey) {
		c.env = buildEnv(e.cfg, r, c.a, ts, v)
		c.env.LeaveOpen(anyRequestTagKey)
		if ok, rule := e.permit(ctx, apart(), c); !ok {
			return e.decided(ctx, c.a, rule, denial(ok))
		}
		set, known := t.Read()
		t.Set, t.Unknown, t.Read = set, !known, nil
	}
	c.env = buildEnv(e.cfg, r, c.a, ts, v)
	on := r
	if s, ok := copySource(r, c.a); ok && s.Version == "" && c.reads(copySourceKey) {
		r.CopySource.JudgeAgain = true
		on = apart()
	}
	ok, rule := e.permit(ctx, on, c)
	return e.decided(ctx, c.a, rule, denial(ok))
}

// maxTagErrorLog bounds the cause tagReadError logs, in characters.
const maxTagErrorLog = 1024

// tagReadError is the refusal of a check whose policies name tags it could
// not read: InternalError, a fault the client sees as one and may retry, and
// which op.Run never overrides, so that no requester, an admin included, is
// served past a tag-conditioned Deny that could not be evaluated. The cause
// is logged and described, never wrapped, so that a stat that failed with an
// S3 error, AccessDenied among them, is not taken for that error. The line
// logged is cut to maxTagErrorLog characters, and the key in it to 256
// (tagAdder), since a DeleteObjects names its keys in its body, where one may
// run to nearly rgw_max_put_param_size bytes, 1 MiB by default.
//
// The line is a warning within r.TagWarnings, and otherwise at debug, as it
// is once ctx is canceled, when the client is gone and every read of what is
// left of its request fails.
func tagReadError(ctx context.Context, r *op.Request, err error) error {
	level := slog.LevelWarn
	if errors.Is(ctx.Err(), context.Canceled) || !r.TagWarnings.Allow() {
		level = slog.LevelDebug
	}
	slog.Log(ctx, level, "refusing a request whose policies need tags that cannot be read",
		slog.String("error", fmt.Sprintf("%.*s", maxTagErrorLog, err)))
	return fmt.Errorf("%w: %v", op.ErrInternalError, err) //nolint:errorlint // the cause stays out of the chain
}

func denial(ok bool) error {
	if ok {
		return nil
	}
	return op.ErrAccessDenied
}

// missingObject is read_obj_policy's rule for an object that does not exist
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L421-L447 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L451-L477 at v20.2.4):
// NoSuchKey to an admin, and otherwise NoSuchKey only when the requester may
// list the bucket under the key as s3:prefix, evaluated in
// rgw_build_iam_environment's keys and that one, so that a requester who may
// not list cannot learn whether the key exists. An IAM group member is refused
// before the evaluation, which its groups' policies would join. mark marks
// each outcome.
func (e *Evaluator) missingObject(ctx context.Context, r *op.Request, a policy.Action, b bucketInputs,
	reqBlock *acl.PublicAccessBlock, key string, ids []*policy.Policy, mark func(error) error,
) error {
	if r.Identity.Admin {
		return e.decided(ctx, a, "missing object, admin", mark(fmt.Errorf("%w: %s", op.ErrNoSuchKey, key)))
	}
	if err := e.deniedAsGroupMember(ctx, &r.Identity); err != nil {
		return e.decided(ctx, a, "missing object, iam group member", mark(err))
	}
	env := baseEnv(e.cfg, r)
	env.Add("s3:prefix", key)
	bid := b.rec.Info.Bucket
	c := check{
		a: policy.S3ListBucket, perm: acl.PermFor(policy.S3ListBucket), arn: policy.BucketARN(bid.Tenant, bid.Name),
		env: env, ids: ids, bucket: b, reqBlock: reqBlock,
	}
	if ok, rule := e.permit(ctx, r, &c); !ok {
		return e.decided(ctx, a, "missing object, may not list: "+rule, mark(op.ErrAccessDenied))
	}
	return e.decided(ctx, a, "missing object, may list", mark(fmt.Errorf("%w: %s", op.ErrNoSuchKey, key)))
}

// check is one verify_bucket_permission or verify_object_permission call
// through the request state.
type check struct {
	a    policy.Action
	perm acl.Permission
	arn  policy.ARN
	env  policy.Env
	ids  []*policy.Policy
	// bucket holds the resource; reqBlock is the request's bucket's
	// public-access block, which applies with bucket's own.
	bucket   bucketInputs
	reqBlock *acl.PublicAccessBlock
	// object is the object's ACL for an object check, nil for a bucket check.
	object *acl.Policy
	// ownerOnly puts the bucket owner in place of the ACL fallback, as
	// BucketOwnerEnforced does for every check.
	ownerOnly bool
}

// reads is whether a policy that decides c reads a condition key that begins with
// prefix.
func (c *check) reads(prefix string) bool {
	return slices.ContainsFunc(append([]*policy.Policy{c.bucket.policy}, c.ids...), func(p *policy.Policy) bool {
		return p != nil && p.ReadsUnder(prefix, c.a)
	})
}

// permit is verify_bucket_permission and verify_object_permission through
// the request state
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1374-L1410
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1518-L1558 at v19.2.6;
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1396-L1440
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1564-L1612 at v20.2.4),
// and the rule that decided. x-amz-expected-bucket-owner must name the
// request's bucket's owner. An account's identity is checked across accounts
// against the owner of the object's ACL, or the bucket's, needing an Allow
// from its identity policies and, separately, an Allow or a grant from the
// resource; within its account a policy must allow, and the ACLs are not
// consulted. Under BucketOwnerEnforced op.ObjectACLFor names the bucket's owner
// for an object too, where v21, the release with the setting, still takes the
// object's ACL's
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_common.cc#L1582-L1609 at v21.1.2;
// docs/differences.md, "rgw-go stores and enforces ownership controls a floor
// radosgw ignores").
func (e *Evaluator) permit(ctx context.Context, r *op.Request, c *check) (ok bool, rule string) {
	id := identity{id: &r.Identity}
	if v, present := op.HeaderValue(r.Header, "X-Amz-Expected-Bucket-Owner"); present {
		if r.BucketRec == nil || v != expectedOwner(r.BucketRec.Info.Owner) {
			return false, "expected bucket owner"
		}
	}
	if r.Identity.Account == nil {
		return e.permitOne(ctx, r, id, c, false, false, true, c.bucket.policy, c.ids)
	}
	accountRoot := id.IdentityType() == meta.IdentityRoot
	owner := c.bucket.acl.Owner.ID
	if c.object != nil && c.object.Owner.ID != "" {
		owner = c.object.Owner.ID
	}
	if id.IsOwnerOf(owner) {
		return e.permitOne(ctx, r, id, c, false, accountRoot, false, c.bucket.policy, c.ids)
	}
	if ok, rule = e.permitOne(ctx, r, id, c, true, accountRoot, false, nil, c.ids); !ok {
		return false, "cross-account identity: " + rule
	}
	ok, rule = e.permitOne(ctx, r, id, c, true, false, true, c.bucket.policy, nil)
	return ok, "cross-account resource: " + rule
}

// expectedOwner is to_expected_bucket_owner
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L232-L240 at v20.2.4):
// an account's id, or a user's id without its tenant.
func expectedOwner(o meta.Owner) string {
	if o.User != nil {
		return o.User.ID
	}
	return o.Account
}

// permitOne is the inner verify_bucket_permission or
// verify_object_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1342-L1372
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1490-L1516 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1355-L1394
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1528-L1562 at v20.2.4):
// requester pays, RestrictPublicBuckets when a resource policy is given,
// the policies, and when they pass and withACL, the ACLs, or for an
// ownerOnly check, and for every check under BucketOwnerEnforced, the bucket's
// owner. v21 skips only the object's ACL under that setting, and passes no
// owner in its place
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_common.cc#L1630-L1640 at v21.1.2;
// docs/differences.md, as for permit). A check that asks for acl.PermNone, as
// a write's for its ACL and tag headers (op's verifyACLAndTags), asks only
// whether a policy denies, so the setting does not change its answer.
func (e *Evaluator) permitOne(ctx context.Context, r *op.Request, id identity, c *check, crossAccount, accountRoot, withACL bool,
	resource *policy.Policy, ids []*policy.Policy,
) (ok bool, rule string) {
	if !requesterPays(r, id) {
		return false, "requester pays"
	}
	if resource != nil && restricted(r, id, c, resource) {
		return false, "restrict public buckets"
	}
	var effect policy.Effect
	switch effect, rule = e.evaluate(ctx, r, c.env, id, crossAccount, accountRoot, c.a, c.arn, resource, ids); effect {
	case policy.Deny:
		return false, rule
	case policy.Allow:
		return true, rule
	}
	if !withACL {
		return false, "no policy allows"
	}
	if c.ownerOnly || c.perm != acl.PermNone && c.bucket.enforced() {
		return bucketOwner(id, c)
	}
	if c.object != nil {
		return e.objectACL(r, id, c)
	}
	return bucketACL(r, id, c)
}

// evaluate is evaluate_iam_policies
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1170-L1248 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1183-L1261 at v20.2.4)
// without session policies, and the rule that decided. Identity policies
// are evaluated with no identity, as eval_identity_or_session_policies does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1146-L1168,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1159-L1181),
// so their Principal elements are ignored.
//
// A bucket policy's Allow that names the requester through its account or tenant
// alone grants nothing by itself, but for a requester of another account than
// the resource's owner: an identity policy has to allow too, or the requester be
// the account's root. That is Ceph's main's rule
// (https://github.com/ceph/ceph/blob/82e171eb7a8a9caa808d741ccaba5d7b96bd0f0f/src/rgw/rgw_common.cc#L1254-L1265),
// and neither floor's (docs/differences.md, "A bucket policy that allows the
// account does not let its users in by itself").
//
// The evaluations share r's PolicyBudget, and one that costs more than is left
// of it denies.
func (e *Evaluator) evaluate(ctx context.Context, r *op.Request, env policy.Env, id identity, crossAccount, accountRoot bool, a policy.Action,
	arn policy.ARN, resource *policy.Policy, ids []*policy.Policy,
) (effect policy.Effect, rule string) {
	budget := r.PolicyBudget
	if budget == nil {
		budget = policy.NewBudget()
	}
	env.SetBudget(budget)
	defer func() {
		if effect == policy.Deny && budget.Refused() {
			bucket, _, _ := strings.Cut(arn.Resource, "/")
			slog.WarnContext(ctx, "denying a request whose policies cost too much to match", slog.String("request_id", r.ID),
				slog.String("op", a.String()), slog.String("bucket", bucket), slog.String("rule", rule))
		}
	}()
	identityRes := policy.Pass
	for _, p := range ids {
		switch p.Eval(env, nil, a, &arn, e.sem) {
		case policy.Deny:
			return policy.Deny, "identity policy deny"
		case policy.Allow:
			identityRes = policy.Allow
		}
	}
	if resource != nil {
		effect, throughAccount := resource.EvalGrant(forResource(env, id, arn.Account), id, a, &arn, e.sem)
		switch {
		case effect == policy.Deny:
			return policy.Deny, "bucket policy deny"
		case effect == policy.Allow && (crossAccount || !throughAccount):
			return policy.Allow, "bucket policy allow"
		}
	}
	switch {
	case identityRes == policy.Allow:
		return policy.Allow, "identity policy allow"
	case accountRoot:
		return policy.Allow, "account root"
	}
	return policy.Pass, ""
}

// requesterPays is verify_requester_payer_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1322-L1340 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1335-L1353 at v20.2.4)
// on the request's bucket: the owner pays, an anonymous requester never, and
// anyone else only by sending x-amz-request-payer, as a header or else as a
// query parameter, equal to "requester" in any ASCII case.
func requesterPays(r *op.Request, id identity) bool {
	rec := r.BucketRec
	if rec == nil || !rec.Info.RequesterPays || id.IsOwnerOfOwner(rec.Info.Owner) {
		return true
	}
	if id.IsAnonymous() {
		return false
	}
	v, ok := op.HeaderValue(r.Header, "X-Amz-Request-Payer")
	if !ok {
		if !hasQuery(r, "x-amz-request-payer") {
			return false
		}
		v = query(r, "x-amz-request-payer")
	}
	return lowerASCII(v) == "requester"
}

// restricted is RestrictPublicBuckets
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1374-L1380
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1541-L1547 at v20.2.4):
// a public policy, judged as Amazon S3 judges one (policy.Policy.IsPublic),
// refuses everyone outside the bucket owner's account, each block judged
// against its own bucket's owner.
func restricted(r *op.Request, id identity, c *check, resource *policy.Policy) bool {
	if !resource.IsPublic() {
		return false
	}
	blocks := []struct {
		block *acl.PublicAccessBlock
		rec   *op.BucketRecord
	}{{c.reqBlock, r.BucketRec}, {c.bucket.block, c.bucket.rec}}
	for _, b := range blocks {
		if b.block != nil && b.rec != nil && b.block.RestrictPublicBuckets && !id.IsOwnerOfOwner(b.rec.Info.Owner) {
			return true
		}
	}
	return false
}

// ignorePublicACLs is whether either bucket's block sets IgnorePublicAcls.
func (c *check) ignorePublicACLs() bool {
	return c.reqBlock != nil && c.reqBlock.IgnorePublicACLs || c.bucket.block != nil && c.bucket.block.IgnorePublicACLs
}

// referer is the Referer the ACL's referer grants match, HTTP_REFERER, which
// beast sets from the last of a repeated header; "" when absent.
func referer(r *op.Request) string {
	v, _ := op.HeaderValue(r.Header, "Referer")
	return v
}

// bucketACL is verify_bucket_permission_no_policy
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1412-L1432 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1442-L1469 at v20.2.4):
// within the permission mask, a grant of the bucket's ACL. S3 has no user
// ACL, so it never grants.
func bucketACL(r *op.Request, id identity, c *check) (ok bool, rule string) {
	if c.perm&id.PermMask() != c.perm {
		return false, "permission mask"
	}
	if c.bucket.acl.Verify(id, c.perm, c.perm, referer(r), c.ignorePublicACLs()) {
		return true, "bucket acl"
	}
	return false, "bucket acl"
}

// bucketOwner passes the owner of the bucket's ACL, radosgw's s->bucket_owner
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L552 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L582 at v20.2.4),
// within the permission mask, as the ACL passes its owner
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl.cc#L171-L173 at v19.2.7 and v20.2.4),
// and no one else. IgnorePublicAcls sets an anonymous owner aside, as
// acl.Policy.Perm does, and so does BucketOwnerEnforced: an unauthenticated
// request never owns what others write to the bucket.
func bucketOwner(id identity, c *check) (ok bool, rule string) {
	switch {
	case c.perm&id.PermMask() != c.perm:
		return false, "permission mask"
	case !id.IsOwnerOf(c.bucket.acl.Owner.ID):
		return false, "not the bucket owner"
	case id.IsAnonymous() && (c.bucket.enforced() || c.ignorePublicACLs()):
		return false, "anonymous bucket owner"
	}
	return true, "bucket owner"
}

// objectACL is verify_object_permission_no_policy
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1560-L1608 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1614-L1671 at v20.2.4):
// a grant of the object's ACL within the permission mask, matched with no
// referer, or with rgw_enforce_swift_acls the Swift container flags of the
// bucket's ACL, which only a Swift client writes. Deferring to the bucket's
// ACLs is Swift's alone. IgnorePublicAcls sets the public grants of both
// ACLs aside, where radosgw's fallback, bucket_acl.verify_permission for
// swift_perm, leaves it off
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.cc#L1598-L1599 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L1655-L1656 at v20.2.4;
// docs/differences.md).
//
// WRITE, which op_to_perm gives the object-scope writes of an object's tags
// and restore, is granted to the object's owner alone, and never to the
// anonymous user: in Amazon S3 an object ACL's WRITE is "not applicable"
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/acl-overview.html#acl-access-policy-permission-mapping),
// where radosgw lets any grantee of it through, AllUsers' included
// (docs/differences.md, "An object ACL's WRITE grant authorizes nothing but
// its owner's own requests"). The owner still needs the ACL's grant. The
// writes of an object's retention and legal hold and the governance bypass,
// to which op_to_perm gives WRITE too, never reach this fallback: rgw-go
// checks them with no ACL grant (op's verifyLockWrite and bypassAllowed,
// through VerifyBucketOwnerOrPolicy).
func (e *Evaluator) objectACL(r *op.Request, id identity, c *check) (ok bool, rule string) {
	if c.perm&acl.PermWrite != 0 && (id.IsAnonymous() || !id.IsOwnerOf(c.object.Owner.ID)) {
		return false, "object acl write, not the object's owner"
	}
	mask := id.PermMask()
	if c.object.Verify(id, mask, c.perm, "", c.ignorePublicACLs()) {
		return true, "object acl"
	}
	if !e.cfg.EnforceSwiftACLs || c.perm&mask != c.perm {
		return false, "object acl"
	}
	var swift acl.Permission
	if c.perm&(acl.PermRead|acl.PermReadACP) != 0 {
		swift |= acl.PermReadObjs
	}
	if c.perm&acl.PermWrite != 0 {
		swift |= acl.PermWriteObjs
	}
	if swift != 0 && c.bucket.acl.Verify(id, swift, swift, referer(r), c.ignorePublicACLs()) {
		return true, "bucket acl swift flags"
	}
	return false, "object acl"
}
