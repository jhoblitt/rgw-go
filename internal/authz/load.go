package authz

import (
	"fmt"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// The attrs the loaders read, from rgw_common.h
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L155-L157 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L174-L176 at v20.2.4).
// The ACLs are op.BucketACLFor's and op.ObjectACLFor's, the bucket policy
// op.Request.BucketPolicy's, and the tags tags.Attr.
const (
	attrUserPolicy    = meta.AttrPrefix + "user-policy"
	attrManagedPolicy = meta.AttrPrefix + "managed-policy"
	attrPublicAccess  = meta.AttrPrefix + "public-access"
)

// identityPolicies are the identity's own policies as
// load_account_and_policies loads them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_auth.cc#L135-L187 at v19.2.6
// and v20.2.4): its inline policies, parsed with PolicyTenant, then the
// managed policies it attaches. The policies of the IAM groups it belongs to
// are not among them. An attr that does not decode, or a policy that does
// not parse, is an error, where radosgw fails the authentication.
func identityPolicies(id *op.Identity, r denc.Release) ([]*policy.Policy, error) {
	var ps []*policy.Policy
	if b, ok := id.Attrs[attrUserPolicy]; ok {
		inline, err := policy.DecodeUserPolicies(b, PolicyTenant(id), r)
		if err != nil {
			return nil, fmt.Errorf("loading identity policies: %w", err)
		}
		ps = append(ps, inline...)
	}
	if b, ok := id.Attrs[attrManagedPolicy]; ok {
		managed, err := policy.DecodeManagedPolicies(b, r)
		if err != nil {
			return nil, fmt.Errorf("loading identity policies: %w", err)
		}
		ps = append(ps, managed...)
	}
	return ps, nil
}

// publicAccess is get_public_access_conf_from_attr
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L340-L355 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L370-L385 at v20.2.4):
// the bucket's public-access block, nil when absent. radosgw takes a block
// that does not decode for none, which turns off IgnorePublicAcls,
// BlockPublicPolicy and RestrictPublicBuckets; rgw-go refuses the request
// instead with AccessDenied, as radosgw refuses one whose stored bucket
// policy does not parse
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L598-L615 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L628-L645 at v20.2.4;
// docs/differences.md).
func publicAccess(rec *op.BucketRecord) (*acl.PublicAccessBlock, error) {
	if rec == nil {
		return nil, nil
	}
	b, ok := rec.Attrs[attrPublicAccess]
	if !ok {
		return nil, nil
	}
	d := denc.NewDecoder(b)
	pab := acl.DecodePublicAccessBlock(d)
	if err := d.Err(); err != nil {
		return nil, fmt.Errorf("%w: decoding the public access block of bucket %s: %w",
			op.ErrAccessDenied, rec.Info.Bucket.Name, err)
	}
	return &pab, nil
}

// The condition key prefixes rgw_check_policy_condition looks for
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L109-L111 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L120-L122 at v20.2.4).
const (
	existingObjectTagPrefix = "s3:ExistingObjectTag"
	resourceTagPrefix       = "s3:ResourceTag"
	runtimeResourceTag      = "${s3:ResourceTag"
)

// needsTags is rgw_check_policy_condition
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L776-L821 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L812-L857 at v20.2.4)
// over policies, nil ones skipped: existing when a condition key starts with
// s3:ExistingObjectTag, which a caller that does not check existing tags
// ignores, and resource when one starts with s3:ResourceTag or a condition
// value with ${s3:ResourceTag, each prefix matched without regard to ASCII
// case.
func needsTags(policies ...*policy.Policy) (existing, resource bool) {
	for _, p := range policies {
		if p == nil {
			continue
		}
		existing = existing || p.HasConditionKeyPrefix(existingObjectTagPrefix)
		resource = resource || p.HasConditionKeyPrefix(resourceTagPrefix) ||
			p.HasConditionValuePrefix(runtimeResourceTag)
	}
	return existing, resource
}

// denyNamesTags is whether a Deny of one of policies, nil ones skipped, that
// covers a names a tag of the object's, existing, or an s3:ResourceTag,
// resource, as a variable or as a condition's key, whatever its case and wherever
// a value holds it. needsTags, as radosgw, finds no variable but an
// s3:ResourceTag that a value starts with (docs/differences.md, "A Deny reads the
// tags its policy variables name").
func denyNamesTags(a policy.Action, policies ...*policy.Policy) (existing, resource bool) {
	for _, p := range policies {
		if p == nil {
			continue
		}
		existing = existing || p.DenyReadsUnder(existingObjectTagPrefix+"/", a)
		resource = resource || p.DenyReadsUnder(resourceTagPrefix+"/", a)
	}
	return existing, resource
}

// tagSet is the tag set attrs carries, as rgw_iam_add_tags_from_bl decodes
// it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L708-L725 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L738-L755 at v20.2.4);
// nil when attrs carries none. A tag set that does not decode is an error.
// radosgw returns -EIO before adding a key, and every caller ignores it.
func tagSet(attrs map[string][]byte) (*tags.Set, error) {
	b, ok := attrs[tags.Attr]
	if !ok {
		return nil, nil
	}
	set, err := tags.DecodeAttr(b)
	if err != nil {
		return nil, fmt.Errorf("decoding a tag set: %w", err)
	}
	return &set, nil
}

// tagReach is which statements read the tags a check adds under a key.
type tagReach uint8

const (
	// toNone adds no key.
	toNone tagReach = iota
	// toDeny gives the keys to a Deny alone, where radosgw adds none.
	toDeny
	// toAll adds the keys radosgw adds.
	toAll
)

// reach is toAll where radosgw adds the tags, and otherwise toDeny where a Deny
// names them.
func reach(added, denied bool) tagReach {
	switch {
	case added:
		return toAll
	case denied:
		return toDeny
	}
	return toNone
}

func (t tagReach) add(env *policy.Env, key, value string) {
	switch t {
	case toAll:
		env.Add(key, value)
	case toDeny:
		env.AddForDeny(key, value)
	}
}

// addTags is rgw_iam_add_tags_from_bl's loop: each tag of set, in its order,
// under s3:ExistingObjectTag/<key> as existing has it and then
// s3:ResourceTag/<key> as resource does. A nil set adds nothing.
func addTags(env *policy.Env, set *tags.Set, existing, resource tagReach) {
	if set == nil {
		return
	}
	for _, t := range set.Tags {
		existing.add(env, existingObjectTagPrefix+"/"+t.Key, t.Value)
		resource.add(env, resourceTagPrefix+"/"+t.Key, t.Value)
	}
}
