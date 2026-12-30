package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// objectTags is how an op adds an object's tags: as policies need them
// (rgw_check_policy_condition's pair), as s3:ExistingObjectTag alone, or under
// both keys whatever the policies name.
type objectTags uint8

const (
	noObjectTags objectTags = iota
	objectTagsAsNeeded
	objectTagsExisting
	objectTagsAlways
)

// bucketTags is how an op adds its bucket's tags, under s3:ResourceTag: when
// a policy needs them, or always.
type bucketTags uint8

const (
	noBucketTags bucketTags = iota
	bucketTagsAsNeeded
	bucketTagsAlways
)

// tagRule is which tags the op whose check this is adds before it
// authorizes. Each case is a verify_permission that calls
// rgw_iam_add_objtags or rgw_iam_add_buckettags, cited in rgw_op.cc at
// v19.2.6 unless noted; v20.2.4 makes the same calls at its own lines, and
// adds the bucket logging ops of rgw_rest_bucket_logging.cc.
func tagRule(f form, r *op.Request, a policy.Action) (objectTags, bucketTags) {
	switch f {
	case formBucketIn, formObjectIn:
		// The copy sources of RGWCopyObj
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5446-L5448)
		// and RGWPutObj
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3948-L3950),
		// and a DeleteObjects key, judged as a DeleteObject of it is.
		// radosgw's check of each key has no object's tags, as its request
		// names no object
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6774-L6786 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7707-L7719 at v20.2.4;
		// docs/differences.md, "DeleteObjects judges each key with the key's
		// tags").
		switch a {
		case policy.S3GetObject, policy.S3GetObjectVersion, policy.S3DeleteObject, policy.S3DeleteObjectVersion:
			return objectTagsAsNeeded, noBucketTags
		}
		return noObjectTags, noBucketTags
	case formObject:
		switch a {
		case policy.S3PutObjectTagging, policy.S3PutObjectVersionTagging:
			// RGWPutObjTags
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1076-L1087).
			return objectTagsExisting, bucketTagsAsNeeded
		case policy.S3PutObjectAcl, policy.S3PutObjectVersionAcl:
			// RGWPutACLs
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5738-L5750).
			return objectTagsAlways, noBucketTags
		}
		if objectTagActions[a] {
			return objectTagsAsNeeded, noBucketTags
		}
		return noObjectTags, noBucketTags
	}
	switch a {
	case policy.S3DeleteObject, policy.S3DeleteObjectVersion, policy.S3AbortMultipartUpload, policy.S3BypassGovernanceRetention:
		// RGWDeleteObj
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5138-L5156),
		// RGWAbortMultipart
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6595-L6599),
		// and RGWDeleteMultiObj
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6768-L6775),
		// whose request names no object.
		return objectTagsAsNeeded, noBucketTags
	case policy.S3PutObject, policy.S3PutObjectAcl, policy.S3PutObjectTagging:
		// An object write's checks of the ACL and the tags it sets, which
		// radosgw does not make, see the tags its s3:PutObject check sees.
		// The ACL and tagging ops check theirs as object checks.
		switch {
		case r.PostForm != nil, r.Method == http.MethodPut:
			// RGWPutObj
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3978-L3980)
			// and RGWCopyObj's destination
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5478-L5480).
			// radosgw's RGWPostObj adds no tag
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4592-L4605 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4885-L4898 at v20.2.4),
			// and so a Deny on the bucket's stops a PutObject and not a
			// form's upload (docs/differences.md, "A POST object is judged
			// with the bucket's tags").
			return noObjectTags, bucketTagsAsNeeded
		case r.Method == http.MethodPost && (hasQuery(r, "uploads") || hasQuery(r, "uploadId")):
			// RGWInitMultipart
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6271-L6275)
			// and RGWCompleteMultipart
			// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6345-L6349),
			// which add the object's tags alone, and so a Deny on the bucket's
			// stops a PutObject and not an upload's creation or completion.
			// tagAdder keeps the object's for a Deny (docs/differences.md, "A
			// multipart upload is created and completed under the bucket's
			// tags").
			return objectTagsAsNeeded, bucketTagsAsNeeded
		}
	case policy.S3PutBucketAcl:
		// RGWPutACLs
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5750).
		return noObjectTags, bucketTagsAlways
	case policy.S3PutObjectRetention, policy.S3PutObjectLegalHold:
		// RGWPutObjRetention
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L8321-L8337)
		// and RGWPutObjLegalHold
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L8473-L8477),
		// which rgw-go authorizes as bucket checks with no ACL grant, of
		// the version their Init loaded into r.ObjState. A write's
		// object-lock headers, whose op loads no version, add no tags.
		if r.ObjState != nil {
			return objectTagsAsNeeded, noBucketTags
		}
	}
	if bucketTagActions[a] {
		return noObjectTags, bucketTagsAsNeeded
	}
	return noObjectTags, noBucketTags
}

// objectTagActions are the actions an object op checks once it has added the
// object's tags as policies need them: RGWGetObj
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L977-L987,
// which at v20.2.4 also checks the GetObjectAcl and
// GetObjectVersionForReplication actions of a replication request,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L1132-L1180),
// RGWGetObjTags
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1037-L1045),
// RGWDeleteObjTags
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1117-L1126),
// RGWGetACLs
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5695-L5704),
// RGWListMultipart
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6652-L6656),
// RGWGetObjRetention
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L8424-L8428),
// RGWGetObjLegalHold
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L8528-L8532),
// and v20.2.4's RGWGetObjAttrs
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6361-L6379).
// RGWPutObjRetention, its bypass and RGWPutObjLegalHold add the object's tags
// too, but rgw-go checks them as bucket checks (tagRule's
// S3PutObjectRetention and S3PutObjectLegalHold case, and
// S3BypassGovernanceRetention's).
var objectTagActions = map[policy.Action]bool{
	policy.S3GetObject: true, policy.S3GetObjectVersion: true,
	policy.S3GetObjectTorrent: true, policy.S3GetObjectVersionTorrent: true,
	policy.S3GetObjectVersionForReplication: true,
	policy.S3GetObjectTagging:               true, policy.S3GetObjectVersionTagging: true,
	policy.S3DeleteObjectTagging: true, policy.S3DeleteObjectVersionTagging: true,
	policy.S3GetObjectAcl: true, policy.S3GetObjectVersionAcl: true,
	policy.S3ListMultipartUploadParts: true,
	policy.S3GetObjectRetention:       true, policy.S3GetObjectLegalHold: true,
	policy.S3GetObjectAttributes: true, policy.S3GetObjectVersionAttributes: true,
}

// bucketTagActions are the actions a bucket op checks once it has added the
// bucket's tags as policies need them, every bucket op that calls
// rgw_iam_add_buckettags: the tagging, replication, versioning, website,
// logging, location, lifecycle, CORS, request-payment, policy, object-lock,
// policy-status and public-access-block ops, HEAD bucket and the listings
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L1141-L1321,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2729-L2942,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2983-L3140,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3709-L3713,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5759-L5791,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6046-L6111,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6206-L6233,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6696-L6700,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L8060-L8304,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L8582-L8718),
// RGWGetACLs for a bucket
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5710-L5711),
// and v20.2.4's Get, Put and PostBucketLogging
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_bucket_logging.cc#L53-L56,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_bucket_logging.cc#L197-L208,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_bucket_logging.cc#L401-L406).
// CreateBucket and the encryption ops add none.
var bucketTagActions = map[policy.Action]bool{
	policy.S3GetBucketTagging: true, policy.S3PutBucketTagging: true,
	policy.S3GetReplicationConfiguration: true, policy.S3PutReplicationConfiguration: true,
	policy.S3DeleteReplicationConfiguration: true,
	policy.S3GetBucketVersioning:            true, policy.S3PutBucketVersioning: true,
	policy.S3GetBucketWebsite: true, policy.S3PutBucketWebsite: true, policy.S3DeleteBucketWebsite: true,
	policy.S3ListBucket: true, policy.S3ListBucketVersions: true,
	policy.S3GetBucketLogging: true, policy.S3PutBucketLogging: true, policy.S3PostBucketLogging: true,
	policy.S3GetBucketLocation: true, policy.S3DeleteBucket: true,
	policy.S3GetBucketAcl:              true,
	policy.S3GetLifecycleConfiguration: true, policy.S3PutLifecycleConfiguration: true,
	policy.S3GetBucketCORS: true, policy.S3PutBucketCORS: true,
	policy.S3GetBucketRequestPayment: true, policy.S3PutBucketRequestPayment: true,
	policy.S3ListBucketMultipartUploads: true,
	policy.S3PutBucketPolicy:            true, policy.S3GetBucketPolicy: true, policy.S3DeleteBucketPolicy: true,
	policy.S3PutBucketObjectLockConfiguration: true, policy.S3GetBucketObjectLockConfiguration: true,
	policy.S3GetBucketPolicyStatus:      true,
	policy.S3PutBucketPublicAccessBlock: true, policy.S3GetBucketPublicAccessBlock: true,
}

// tagAdder returns what adds the tags the op adds before it authorizes a,
// for buildEnv to run at the op's own point, or nil for none. A policy
// decides what is needed (rgw_check_policy_condition over the resource's
// policy and the identity's). An object's tags come from obj when given and
// the op loaded it for the key r names, and otherwise from a stat of the key,
// made only when needed, as radosgw reads the object's attrs then
// (rgw_iam_add_objtags,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L727-L745 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L757-L775 at v20.2.4).
// A missing object adds no keys. When a policy needs the tags, a failed read
// or a tag set that does not decode is an error: radosgw ignores either and
// evaluates without the tags, which skips a tag-conditioned Deny
// (docs/ceph-upstream-bugs.md, "radosgw evaluates a tag-conditioned policy
// without the tags it fails to read"). The ACL ops add tags whatever the
// policies name; when none needs them, a tag set they cannot read adds nothing
// and refuses nothing, as in radosgw.
//
// Tags that only a variable of a Deny names, which radosgw does not look for, are
// loaded by the same rule and given to the Deny alone (denyNamesTags).
//
// Where a rule names both the object's tags and the bucket's under
// s3:ResourceTag, the key is the bucket's, and a Deny is judged on the object's
// as well (withObjectForDeny).
func (e *Evaluator) tagAdder(ctx context.Context, r *op.Request, a policy.Action, b bucketInputs, key meta.ObjKey,
	obj *op.ObjectState, ids []*policy.Policy, f form,
) (envTags, error) {
	objRule, bucketRule := tagRule(f, r, a)
	policies := append([]*policy.Policy{b.policy}, ids...)
	existing, resource := needsTags(policies...)
	denyExisting, denyResource := denyNamesTags(a, policies...)
	var existingObj, resourceObj, ofBucket tagReach
	switch objRule {
	case objectTagsAsNeeded:
		existingObj, resourceObj = reach(existing, denyExisting), reach(resource, denyResource)
	case objectTagsExisting:
		existingObj = reach(existing, denyExisting)
	case objectTagsAlways:
		existingObj, resourceObj = toAll, toAll
	}
	switch bucketRule {
	case bucketTagsAsNeeded:
		ofBucket = reach(resource, denyResource)
	case bucketTagsAlways:
		ofBucket = toAll
	}
	needed := existing || resource || denyExisting || denyResource
	var objSet, bucketSet *tags.Set
	if existingObj != toNone || resourceObj != toNone {
		st, err := e.objectFor(ctx, r, a, b.rec, key, obj, f)
		if err == nil && st != nil && st.Exists {
			objSet, err = tagSet(st.Attrs)
		}
		if err != nil && needed {
			return envTags{}, fmt.Errorf("reading the tags of %.256s: %w", key.Name, err)
		}
	}
	if ofBucket != toNone {
		var err error
		if bucketSet, err = tagSet(b.rec.Attrs); err != nil && needed {
			return envTags{}, fmt.Errorf("reading the tags of bucket %s: %w", b.rec.Info.Bucket.Name, err)
		}
	}
	switch {
	case objSet == nil && bucketSet == nil:
		return envTags{}, nil
	case objSet != nil && resourceObj != toNone && ofBucket != toNone:
		return withObjectForDeny(objSet, bucketSet, existingObj, ofBucket), nil
	}
	return envTags{add: func(env *policy.Env) {
		addTags(env, objSet, existingObj, resourceObj)
		addTags(env, bucketSet, toNone, ofBucket)
	}}, nil
}

// withObjectForDeny are the tag keys of a check whose s3:ResourceTag is the
// bucket's, with the object's tags beside them for a Deny: in the second
// environment s3:ResourceTag is the object's, and the bucket's for each key the
// object lacks. So a Deny the object's tags make hold keeps holding, and an
// Allow never reads them. The two sets are not one key's values, since a Null
// or a ForAllValues condition may hold on the object's alone and not on both. A
// key the object holds in another ASCII case is not lacking, as a Deny's
// condition finds a key whatever its case. The object's tags go under
// s3:ExistingObjectTag in both as existing has it, and s3:ResourceTag's reach is
// resource.
func withObjectForDeny(obj, bucket *tags.Set, existing, resource tagReach) envTags {
	return envTags{
		add: func(env *policy.Env) {
			// The object's s3:ResourceTag keys are added and removed, so that
			// the values of a repeated s3:ExistingObjectTag keep the order they
			// have in radosgw's environment, which holds both (policy.Env).
			if resource == toAll {
				addTags(env, obj, existing, toAll)
				for _, t := range obj.Tags {
					env.Remove(resourceTagPrefix+"/"+t.Key, t.Value)
				}
			} else {
				addTags(env, obj, existing, toNone)
			}
			addTags(env, bucket, toNone, resource)
		},
		addForDeny: func(env *policy.Env) {
			addTags(env, obj, existing, resource)
			if bucket == nil {
				return
			}
			lacking := slices.DeleteFunc(slices.Clone(bucket.Tags), func(b tags.Tag) bool {
				return slices.ContainsFunc(obj.Tags, func(o tags.Tag) bool { return rgwtext.EqualFold(o.Key, b.Key) })
			})
			addTags(env, &tags.Set{Tags: lacking}, toNone, resource)
		},
	}
}

// objectFor is the object whose tags a check adds: obj, the head the object
// op loaded, except for ListParts, whose loaded head is the upload's meta
// object and which reads the object under the upload's key; for a delete that
// sets r.StatForTags, the version that reads; for any other bucket check,
// r.ObjState when it is the key's, and otherwise a stat of the key, of its
// current version for a multipart upload's op.
// A missing object is a state that does not exist. A stat that fails with
// NoSuchKey gives no state, so the check adds no tags. The driver fails so in
// a bucket removed since the request loaded it, for a named version and for a
// key whose OLH head has a pending entry, and for a key whose current
// version's id holds an underscore, which must not pass for a key without
// tags (plan task S45). Any other failure is an error.
func (e *Evaluator) objectFor(ctx context.Context, r *op.Request, a policy.Action, rec *op.BucketRecord,
	key meta.ObjKey, obj *op.ObjectState, f form,
) (*op.ObjectState, error) {
	if (f == formObject || f == formObjectIn) && a != policy.S3ListMultipartUploadParts {
		return obj, nil
	}
	if key.Name == "" {
		return nil, nil
	}
	switch a {
	case policy.S3PutObject, policy.S3PutObjectAcl, policy.S3PutObjectTagging,
		policy.S3AbortMultipartUpload, policy.S3ListMultipartUploadParts:
		// A multipart upload's ops act on no version the request names, so
		// its versionId must not choose the tags they are judged by, where
		// radosgw's does (docs/differences.md, "A versionId does not choose
		// the tags a multipart upload is judged by").
		key.Instance = ""
	}
	stat := r.StatForTags
	switch {
	case stat != nil:
	case f == formBucket && r.ObjState != nil && loadedFor(r.ObjState, key):
		return r.ObjState, nil
	case r.Env == nil || r.Env.Objects == nil:
		return nil, errors.New("no object store")
	default:
		stat = func(ctx context.Context) (*op.ObjectState, error) { return r.Env.Objects.StatObject(ctx, rec, key) }
	}
	st, err := stat(ctx)
	switch {
	case errors.Is(err, op.ErrNoSuchKey):
		slog.DebugContext(ctx, "no object to read tags from", slog.String("key", key.Name))
		return nil, nil
	case err != nil:
		return nil, fmt.Errorf("stat: %w", err)
	}
	return st, nil
}

// loadedFor reports whether st is the state of key: read for key itself, or,
// for key named without an instance, followed through its OLH to a version,
// whose key StatObject then carries.
func loadedFor(st *op.ObjectState, key meta.ObjKey) bool {
	if st.Key == key {
		return true
	}
	return key.Instance == "" && st.Key.Name == key.Name && st.Key.NS == key.NS
}
