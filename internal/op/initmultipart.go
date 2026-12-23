package op

import (
	"context"
	"fmt"
	"maps"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// InitMultipart is RGWInitMultipart, CreateMultipartUpload
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6271-L6343 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6941-L7019 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3969-L4062 at v19.2.6).
// The handler fills the inputs; Execute creates the upload through
// MultipartStore.CreateUpload.
type InitMultipart struct {
	// Attrs are the handler's request attrs, each NUL-terminated.
	Attrs map[string][]byte
	// ACL is create_s3_policy's: the canned ACL, the grant headers or the
	// default.
	ACL acl.Policy
	// Tags is x-amz-tagging, nil when absent.
	Tags *tags.Set
	// StorageClass is x-amz-storage-class, "" when absent.
	StorageClass string
	// Retention and LegalHold are the upload's, which its completion writes
	// as the object's (UploadParams), each nil for none.
	Retention *meta.ObjectRetention
	LegalHold *meta.ObjectLegalHold
	// Precheck, when set, refuses from the request alone what rgw-go refuses
	// before the requester is authorized, where radosgw reads every parameter
	// once authorized (Params): Init calls it once the bucket is loaded.
	Precheck func(ctx context.Context, o *InitMultipart) error
	// AskedEncryption is each encryption name the request sends with its
	// value, which Execute gives EncryptionDefaults once the placement is
	// checked, as get_encryption_defaults is the first thing get_params does
	// and so the first thing RGWInitMultipart::execute reads.
	AskedEncryption map[string]string
	// Secure is rgw_transport_is_secure, for Encryption.Refusal.
	Secure func(*Request) bool
	// Params, when set, is the protocol's get_params, which
	// RGWInitMultipart::execute runs once the requester is authorized
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6299 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6968 at v20.2.4):
	// Execute calls it once the placement and what EncryptionDefaults refuses
	// are checked, ahead of the block of public ACLs. It fills the inputs it
	// reads, the ACL among them.
	Params func(ctx context.Context, o *InitMultipart) error
	// Metadata, when set, is the protocol's rgw_get_request_metadata, which
	// RGWInitMultipart::execute runs once it has prepared the encryption
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6318-L6328 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6984-L6994 at v20.2.4).
	// It fills Attrs.
	Metadata func(ctx context.Context, o *InitMultipart) error
	// ChecksumField is the request's checksum fields, which
	// ChecksumForCreate reads (ChecksumInput).
	ChecksumField func(name string) (string, bool)

	UploadID string
	Upload   *Upload

	dest meta.PlacementRule
}

var _ Op = (*InitMultipart)(nil)

// Name is RGWInitMultipart::name.
func (o *InitMultipart) Name() string { return "init_multipart" }

// Action is the action RGWInitMultipart::verify_permission authorizes.
func (o *InitMultipart) Action() policy.Action { return policy.S3PutObject }

// OpMask is RGW_OP_TYPE_WRITE.
func (o *InitMultipart) OpMask() uint32 { return OpTypeWrite }

// Init is init_permissions' load of the bucket, a missing one NoSuchBucket,
// then Precheck. Its check of the destination placement waits for the
// requester to be authorized, as nothing the bucket holds is checked before
// (Execute; docs/differences.md).
func (o *InitMultipart) Init(ctx context.Context, r *Request) error {
	if err := loadBucket(ctx, r); err != nil {
		return err
	}
	if o.Precheck != nil {
		return o.Precheck(ctx, o)
	}
	return nil
}

// VerifyPermission is RGWInitMultipart::verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6271-L6286 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6941-L6956 at v20.2.4),
// then the permissions the request's object-lock, ACL and tag headers need,
// which the upload's completion stores on the object (verifyWriteHeaders);
// radosgw checks none.
func (o *InitMultipart) VerifyPermission(ctx context.Context, r *Request) error {
	if err := VerifyBucketPermission(ctx, r, policy.S3PutObject, acl.PermFor(policy.S3PutObject)); err != nil {
		return err
	}
	return verifyWriteHeaders(ctx, r, namesTags(r.Header))
}

// Execute is RGWInitMultipart::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6293-L6343 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6963-L7019 at v20.2.4):
// the destination placement, the bucket's rule with the request's storage
// class, must be one the zone has
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L576-L583 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L606-L613 at v20.2.4),
// which radosgw checks before verify_permission and so before anything
// get_params reads; get_encryption_defaults' refusals come first in
// get_params, of the bucket's default (Encryption.DefaultRefusal) before that
// of the request's names (EncryptionDefaults); Params runs, then the
// checksum fields get_params reads last (ChecksumForCreate); an upload that
// is to be encrypted is refused, as prepare_encryption comes next
// (Encryption.Refusal); Metadata runs, and a
// public ACL under the bucket's block of public ACLs is refused, as
// PutObject refuses one, where radosgw checks no block for
// CreateMultipartUpload, whose ACL the completed object takes
// (docs/differences.md). The upload's attrs are the request's with the policy
// and, when the request tags the object with any tag, the tag set, and the
// upload is created for the requester on the destination placement, holding
// Retention and LegalHold, as RGWInitMultipart::execute hands obj_retention
// and obj_legal_hold to the upload
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6336-L6338 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7004-L7012 at v20.2.4). radosgw
// ends a request without a key there with success and no upload, where no S3
// route reaches it; rgw-go answers InvalidArgument.
func (o *InitMultipart) Execute(ctx context.Context, r *Request) error {
	if err := checkDestPlacement(r, o.StorageClass); err != nil {
		return err
	}
	enc, namesErr := EncryptionDefaults(r, o.AskedEncryption)
	if err := enc.DefaultRefusal(); err != nil {
		return err
	}
	if namesErr != nil {
		return namesErr
	}
	o.dest = meta.PlacementRule{StorageClass: o.StorageClass}.InheritFrom(r.BucketRec.Info.PlacementRule)
	if o.Params != nil {
		if err := o.Params(ctx, o); err != nil {
			return err
		}
	}
	uc, err := ChecksumForCreate(ChecksumInput{Field: o.ChecksumField}, r.Env.Zone.Release())
	if err != nil {
		return err
	}
	if refusal := enc.Refusal(r, o.Secure); refusal != nil {
		return refusal
	}
	if o.Metadata != nil {
		if metaErr := o.Metadata(ctx, o); metaErr != nil {
			return metaErr
		}
	}
	if blockPublicACLs(r.BucketRec) && o.ACL.IsPublic() {
		return fmt.Errorf("%w: a public acl under a block of public acls", ErrAccessDenied)
	}
	if r.Object.Name == "" {
		return ErrInvalidArgument
	}
	release := r.Env.Zone.Release()
	attrs := maps.Clone(o.Attrs)
	if attrs == nil {
		attrs = map[string][]byte{}
	}
	attrs[meta.AttrACL] = encodeAt(o.ACL, release)
	if o.Tags != nil && o.Tags.Len() > 0 {
		attrs[tags.Attr] = encodeAt(*o.Tags, release)
	}
	var ownerName string
	if r.Identity.User != nil {
		ownerName = r.Identity.User.DisplayName
	}
	up, err := r.Env.Multipart.CreateUpload(ctx, r.BucketRec, r.Object, UploadParams{
		Owner: r.Identity.Owner, OwnerName: ownerName, Placement: o.dest, Attrs: attrs, Checksum: uc,
		Retention: o.Retention, LegalHold: o.LegalHold,
	})
	if err != nil {
		return err
	}
	o.UploadID, o.Upload = up.ID, up
	return nil
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *InitMultipart) Complete(context.Context, *Request) {}
