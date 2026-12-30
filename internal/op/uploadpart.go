package op

import (
	"context"
	"fmt"
	"io"
	"maps"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// UploadPart is RGWPutObj with an uploadId, UploadPart and UploadPartCopy
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3806-L3989
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4142-L4560 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4015-L4197
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4351-L4867 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2597-L2704 at v19.2.6).
// The handler fills the inputs. Without a copy source Execute streams Body
// through MultipartStore.PutPart, which reads it to its final Read, so the
// authenticator's verdict on it comes before the part is registered; with
// one it copies Range of the source through MultipartStore.CopyPart.
type UploadPart struct {
	UploadID   string
	PartNumber int
	// Body is r.Body, the authenticator's verifying reader; nil for a copy.
	Body io.Reader
	// Size is r.ContentLength, -1 for a chunked body of unknown length.
	Size int64
	// Attrs are the handler's request attrs, each NUL-terminated.
	Attrs map[string][]byte
	// ACL is create_s3_policy's for the part's head, for a request without an
	// ACL header.
	ACL acl.Policy
	// ContentMD5 is the decoded Content-MD5, nil when absent.
	ContentMD5 []byte
	// StorageClass is x-amz-storage-class, "" when absent: the part keeps the
	// upload's placement, but the class must be one the zone has.
	StorageClass string
	// Params, when set, is the part of the protocol's get_params that reads
	// the request alone: Init calls it where RGWPutObj::init_processing calls
	// get_params
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3911 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4120 at v20.2.4).
	// It fills the inputs it reads.
	Params func(ctx context.Context, o *UploadPart) error
	// Authorized, when set, is the rest of get_params and the checks
	// radosgw makes in execute, those that read stored state: Execute calls
	// it once the requester is authorized and neither the storage class nor
	// the bucket's default encryption refuses the part. It fills the inputs it
	// reads, the ACL among them.
	Authorized func(ctx context.Context, o *UploadPart) error
	// ChecksumField is the request's checksum fields, which ChecksumForPart
	// reads with the request's Trailers (ChecksumInput). A copy reads
	// neither: AWS defines no checksum request header for UploadPartCopy,
	// and its part takes its upload's type (MultipartStore.CopyPart).
	ChecksumField func(name string) (string, bool)
	// SSECAlgorithm is the x-amz-server-side-encryption-customer-algorithm
	// header, nil when it is not sent: one sent with no value is present
	// (sseCRequest). SSECKey and SSECKeyMD5 are the -key and -key-MD5
	// headers, "" when absent. With them a part of an SSE-C upload names the
	// upload's key (refuseEncrypted), and on Squid an UploadPartCopy names an
	// SSE-C source's key (refuseEncryptedSource).
	SSECAlgorithm       *string
	SSECKey, SSECKeyMD5 string
	// Encryption is what a request that names an encryption asks for, which
	// Params fills: EncryptionDefaults of its names, a customer's key refused.
	// When it is nil the bucket's default alone decides. A part of an upload
	// that stores a crypt mode answers by the mode and the SSE-C headers as
	// sent, whatever Encryption holds; only a part of an upload without one is
	// refused for it (Encryption.PartRefusal).
	Encryption *Encryption
	// Secure is rgw_transport_is_secure: TLS, or a forwarded protocol radosgw
	// trusts.
	Secure bool

	// SourceErr is the protocol's refusal of an x-amz-copy-source it cannot
	// parse, which Init returns where init_processing parses the source.
	SourceErr error
	// CopySource is set for UploadPartCopy, whose source the next fields name.
	CopySource           bool
	SrcTenant, SrcBucket string
	SrcKey               meta.ObjKey
	// Range is x-amz-copy-source-range as sent, nil when absent: a header
	// present with an empty value is a range, which the parse refuses
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3869-L3876 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4078-L4085 at v20.2.4).
	Range *string
	// IfMatch, IfNoneMatch, IfModifiedSince and IfUnmodifiedSince are the
	// x-amz-copy-source-if-* headers' values, nil when absent: a header
	// present with an empty value is a condition, as CopyObject takes it.
	IfMatch, IfNoneMatch               *string
	IfModifiedSince, IfUnmodifiedSince *string
	// CopySourceSSECAlgorithm is the
	// x-amz-copy-source-server-side-encryption-customer-algorithm header, nil
	// when it is not sent, as SSECAlgorithm is. CopySourceSSECKey and
	// CopySourceSSECKeyMD5 are the -key and -key-MD5 headers, "" when absent.
	// With them a Tentacle request names an SSE-C source's key
	// (refuseEncryptedSource).
	CopySourceSSECAlgorithm                 *string
	CopySourceSSECKey, CopySourceSSECKeyMD5 string

	ETag  string
	Mtime time.Time
	// Checksum is the checksum the store computed for the part, nil for
	// none.
	Checksum *cksum.Cksum

	srcRec      *BucketRecord
	src         *ObjectState
	first, last uint64
}

var _ Op = (*UploadPart)(nil)

// Name is RGWPutObj::name, the op name and usage category of both forms.
func (o *UploadPart) Name() string { return "put_obj" }

// Action is the destination's action; VerifyPermission also authorizes a
// copy source's read.
func (o *UploadPart) Action() policy.Action { return policy.S3PutObject }

// OpMask is RGW_OP_TYPE_WRITE.
func (o *UploadPart) OpMask() uint32 { return OpTypeWrite }

// Init is init_permissions' load of the bucket, a missing one NoSuchBucket,
// then what RGWPutObj::init_processing makes of the request alone
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3806-L3918 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4015-L4127 at v20.2.4):
// SourceErr, the copy source's parse; its range, parsed by
// ParseCopySourceRange; then Params. The checks of stored state radosgw
// makes there and in init_permissions wait for the requester to be
// authorized, so that a refused requester learns nothing of the bucket, the
// upload or the source: VerifyPermission checks a copy's storage class and
// reads its source once the destination and the op mask allow the request,
// and Execute checks the storage class of a part with a body
// (docs/differences.md).
func (o *UploadPart) Init(ctx context.Context, r *Request) error {
	err := loadBucket(ctx, r)
	if err != nil {
		return err
	}
	if o.SourceErr != nil {
		return o.SourceErr
	}
	if o.CopySource && o.Range != nil {
		if o.first, o.last, err = ParseCopySourceRange(*o.Range); err != nil {
			return err
		}
	}
	if o.Params != nil {
		return o.Params(ctx, o)
	}
	return nil
}

// VerifyPermission is RGWPutObj::verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3920-L3988 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4129-L4197 at v20.2.4):
// for a copy, read_obj_policy's rule for a missing source and its decode of
// the source's ACL, then the source's read; then s3:PutObject on the
// destination. The destination is checked first all the same, and a refusal
// there that Run would not let an admin through is answered before the
// source is touched. For a copy, the op mask comes next, which radosgw
// checks before verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_process.cc#L208 at v19.2.6
// and v20.2.4), then the request's storage class, which init_permissions
// checks first
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L576-L583 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L606-L613 at v20.2.4).
// Only then are the source's bucket, NoSuchBucket when missing, and its
// head read, the head with its first chunk, as read_obj_policy reads it
// with prefetch_data set
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3926-L3934 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4135-L4143 at v20.2.4),
// where radosgw loads the source bucket in init_processing
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3854-L3866 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4063-L4075 at v20.2.4),
// before the op mask, and reads the source before the destination's check.
//
// radosgw authorizes the source's read against the object's ACL, the
// source bucket's ACL taking part only through Swift's READ_OBJS
// (verify_object_permission_no_policy,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L1560-L1608 at v19.2.6).
// rgw-go needs READ on both, the bucket check then the object check, each
// with the source bucket's policy and the identity's, which decide before
// either ACL, as for CopyObject (docs/differences.md). A source naming a
// delete marker's version is refused ahead of the missing source's rule
// (copySourceMarker).
//
// Where a policy reads the source and the request names no version of it, the
// destination is checked again once the version read is known
// (CopySource.JudgeAgain).
func (o *UploadPart) VerifyPermission(ctx context.Context, r *Request) error {
	if o.CopySource {
		r.CopySource = &CopySource{Tenant: o.SrcTenant, Bucket: o.SrcBucket, Key: o.SrcKey}
	}
	verifyDest := func() error {
		return VerifyBucketPermission(ctx, r, policy.S3PutObject, acl.PermFor(policy.S3PutObject))
	}
	destErr := verifyDest()
	if !o.CopySource || IsBeforeVerify(destErr) {
		return destErr
	}
	if destErr != nil && (!r.Identity.Admin || !isAccessDenial(destErr)) {
		return destErr
	}
	if err := verifyOpMask(o, r); err != nil {
		return err
	}
	if err := checkDestPlacement(r, o.StorageClass); err != nil {
		return err
	}
	var err error
	if o.srcRec, err = r.Env.Buckets.GetBucket(ctx, o.SrcTenant, o.SrcBucket); err != nil {
		return err
	}
	if o.src, err = prefetchObject(ctx, r, o.srcRec, o.SrcKey); err != nil {
		return err
	}
	if o.src == nil {
		o.src = &ObjectState{Bucket: o.srcRec, Key: o.SrcKey}
	}
	a := policy.S3GetObject
	if o.SrcKey.Instance != "" {
		a = policy.S3GetObjectVersion
	}
	perm := acl.PermFor(a)
	if !o.src.Exists {
		if err := copySourceMarker(ctx, r, a, o.srcRec, o.src, o.SrcKey); err != nil {
			return err
		}
		if err := VerifyObjectPermissionIn(ctx, r, a, perm, o.srcRec, o.src); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrNoSuchKey, o.SrcKey.Name)
	}
	if _, err := ObjectACLFor(ctx, o.src, o.srcRec); err != nil {
		return err
	}
	if err := VerifyBucketPermissionIn(ctx, r, a, perm, o.srcRec, o.SrcKey); err != nil {
		return err
	}
	if err := VerifyObjectPermissionIn(ctx, r, a, perm, o.srcRec, o.src); err != nil {
		return err
	}
	if r.CopySource.found(o.src) {
		return verifyDest()
	}
	return destErr
}

// Execute is RGWPutObj_ObjStore::verify_params
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1049-L1059 at v19.2.6
// and v20.2.4), which runs after verify_permission, then RGWPutObj::execute
// for a part in its order
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4142-L4560 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4351-L4867 at v20.2.4):
// the key; the quota for the request's length, unless it is chunked or the
// request is a system request; the upload, a part of an encrypted one
// refused (refuseEncrypted); for a part with a body, the part's checksum
// request; then the part, whose head's attrs are the request's with the
// policy, written under the request id. First come the
// checks of stored state that radosgw makes before verify_permission, which
// rgw-go makes once the requester is authorized: the request's storage class
// must be one the zone has
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L576-L583 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L606-L613 at v20.2.4),
// which VerifyPermission has checked for a copy before it read the source; the
// bucket's default encryption, where get_encryption_defaults refuses it for a
// part too (Encryption.DefaultRefusal); then Authorized runs. The
// bucket's block of public ACLs has nothing to refuse, as a part that names
// an ACL never reaches here (docs/differences.md, "UploadPart and
// UploadPartCopy take no ACL header").
func (o *UploadPart) Execute(ctx context.Context, r *Request) error {
	if !o.CopySource {
		if err := checkDestPlacement(r, o.StorageClass); err != nil {
			return err
		}
	}
	enc, namesErr := encryptionOf(r, o.Encryption)
	if namesErr != nil {
		return namesErr
	}
	if err := enc.DefaultRefusal(); err != nil {
		return err
	}
	if o.Authorized != nil {
		if err := o.Authorized(ctx, o); err != nil {
			return err
		}
	}
	if maxPut := confSize(r, "rgw_max_put_size", defaultMaxPutSize); o.Size > int64(maxPut) { //nolint:gosec // verify_params compares in off_t
		return fmt.Errorf("%w: %d bytes over rgw_max_put_size %d", ErrEntityTooLarge, o.Size, maxPut)
	}
	if r.Object.Name == "" {
		return ErrInvalidArgument
	}
	if o.Size >= 0 && !r.Identity.System {
		if err := r.Env.Stats.CheckQuota(ctx, r.BucketRec, r.BucketRec.Info.Owner, o.Size, 1); err != nil {
			return err
		}
	}
	attrs := maps.Clone(o.Attrs)
	if attrs == nil {
		attrs = map[string][]byte{}
	}
	attrs[meta.AttrACL] = encodeAt(o.ACL, r.Env.Zone.Release())
	up := &Upload{ID: o.UploadID, Bucket: r.BucketRec, Key: r.Object, Attrs: attrs}
	var (
		res *PartResult
		err error
	)
	if o.CopySource {
		res, err = o.copyPart(ctx, r, up, enc)
	} else {
		res, err = o.putPart(ctx, r, up, enc)
	}
	if err != nil {
		return err
	}
	o.ETag, o.Mtime, o.Checksum = res.ETag, res.Mtime, res.Checksum
	return nil
}

// putPart is execute's write of a part from the request's body: an upload id
// holding a "." is NoSuchUpload; then the upload is read (readUpload) and a
// part of an encrypted one refused (refuseEncrypted), as RGWPutObj::execute
// reads get_info and then runs get_encrypt_filter
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4248-L4350 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4457-L4566 at v20.2.4);
// then the part's checksum request is read (ChecksumForPart), which a
// Tentacle radosgw's RGWPutObj_Cksum::Factory reads next
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4602-L4611 at v20.2.4),
// so an unknown upload is ErrNoSuchUpload before any checksum field is read;
// then the part is written under the request id with the head attrs up
// holds.
func (o *UploadPart) putPart(ctx context.Context, r *Request, up *Upload, enc Encryption) (*PartResult, error) {
	if err := aliasedUpload(o.UploadID); err != nil {
		return nil, err
	}
	upAttrs, uerr := readUpload(ctx, r, up)
	if uerr != nil {
		return nil, uerr
	}
	if err := o.refuseEncrypted(ctx, r, upAttrs); err != nil {
		return nil, err
	}
	if err := o.refuseNamedEncryption(r, enc); err != nil {
		return nil, err
	}
	ck, body, err := ChecksumForPart(ChecksumInput{Field: o.ChecksumField, Trailers: r.Trailers, Body: o.Body}, up.Checksum, r.Env.Zone.Release())
	if err != nil {
		return nil, err
	}
	return r.Env.Multipart.PutPart(ctx, up, o.PartNumber, body, PutParams{
		Attrs: up.Attrs, Size: o.Size, ContentMD5: o.ContentMD5, Tag: r.ID, Checksum: ck,
	})
}

// copyPart is execute's copy of a part from its source in its order: the
// upload's info, which get_info reads before anything of the source
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4244-L4260 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4453-L4469 at v20.2.4),
// a NoSuchUpload ahead of every source error, whose checksum type and flags
// up takes for MultipartStore.CopyPart to compute; the source's cloud tier
// and its existence
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4297-L4331 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4510-L4544 at v20.2.4);
// a part of an encrypted upload refused (refuseEncrypted), as
// get_encrypt_filter runs next
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4350 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4566 at v20.2.4);
// the source's crypt mode decided (refuseEncryptedSource), which radosgw's
// copy loop decrypts before it checks the range; then the range against the
// source's accounted size, and the copy of that range from the one state the
// request read.
//
// radosgw checks the cloud tier only for a copy without a range, and reads
// no x-amz-copy-source-if-* header for a part: only RGWCopyObj's get_params
// reads them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3511-L3514 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3791-L3794 at v20.2.4).
// rgw-go refuses a cloud-tiered source with a range too, and checks the
// conditions as CopyObject does, against the state the store copies, which
// reads that state's bytes or fails (docs/differences.md).
func (o *UploadPart) copyPart(ctx context.Context, r *Request, up *Upload, enc Encryption) (*PartResult, error) {
	conds, perr := parseReadConds(o.IfModifiedSince, o.IfUnmodifiedSince, o.IfMatch, o.IfNoneMatch)
	if perr != nil {
		return nil, perr
	}
	if err := aliasedUpload(o.UploadID); err != nil {
		return nil, err
	}
	upAttrs, uerr := readUpload(ctx, r, up)
	if uerr != nil {
		return nil, uerr
	}
	if err := o.checkCloudTier(r); err != nil {
		return nil, err
	}
	// An admin let through a refusal of a missing source reaches here.
	if !o.src.Exists {
		return nil, fmt.Errorf("%w: %s", ErrNoSuchKey, o.SrcKey.Name)
	}
	if err := o.refuseEncrypted(ctx, r, upAttrs); err != nil {
		return nil, err
	}
	if err := o.refuseEncryptedSource(ctx, r); err != nil {
		return nil, err
	}
	if err := o.refuseNamedEncryption(r, enc); err != nil {
		return nil, err
	}
	if err := conds.check(o.src); err != nil {
		return nil, err
	}
	rng, err := o.rangeFor(o.src)
	if err != nil {
		return nil, err
	}
	return r.Env.Multipart.CopyPart(ctx, up, o.PartNumber, o.src, rng)
}

// refuseEncrypted is get_encrypt_filter for a part
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2859-L2876 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2984-L3002 at v20.2.4),
// which runs rgw_s3_prepare_decrypt over upAttrs, the attrs of the upload's
// meta object, with the request's own SSE-C headers, a copy's too, and
// encrypts the part with the mode they store. rgw-go encrypts no part, so
// it refuses the part of an upload with a non-empty mode
// (storedCryptRefusal), which it would otherwise store in the clear under a
// completed head carrying the upload's crypt attrs: a key-server mode as
// radosgw without a key server refuses it, SSE-C with radosgw's refusal of
// the request's key or else NotImplemented, and a mode rgw-go does not know
// NotImplemented (docs/differences.md). An upload without a mode, or with an
// empty one, is nil.
func (o *UploadPart) refuseEncrypted(ctx context.Context, r *Request, upAttrs map[string][]byte) error {
	return storedCryptRefusal(ctx, r, upAttrs, sseCRequest{
		algorithm: o.SSECAlgorithm, key: o.SSECKey, keyMD5: o.SSECKeyMD5, secure: o.Secure,
	})
}

// refuseNamedEncryption is the refusal of the encryption the part's request
// names (Encryption.PartRefusal), an algorithm or a name sent with no value,
// made once refuseEncrypted and refuseEncryptedSource have passed, which they
// do for an upload and a source that store no crypt mode, and for an unranged
// copy of a zero-byte source of any mode, which decides nothing: an SSE-C
// upload, or a source, with such a header answers by rgw_s3_prepare_decrypt's
// own refusal of it, where radosgw takes an empty one for no algorithm, and
// any other mode by its own. It must follow them, as the answers they give
// are the ones radosgw gives and the part is refused either way.
func (o *UploadPart) refuseNamedEncryption(r *Request, enc Encryption) error {
	return enc.PartRefusal(r, func(*Request) bool { return o.Secure })
}

// refuseEncryptedSource is RGWPutObj::get_data's decryption of a copy's
// source
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4060-L4070 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4269-L4279 at v20.2.4):
// rgw_s3_prepare_decrypt over the source's attrs (storedCryptRefusal), with
// the copy-source SSE-C headers on Tentacle and the request's own on Squid
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2807-L2817 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2969-L2977 at v20.2.4).
// rgw-go decrypts no source, so a key-server mode answers as radosgw without
// a key server does, SSE-C and a mode rgw-go does not know answer
// NotImplemented, and only an empty mode copies. radosgw's copy loop never
// calls get_data for an unranged copy of an empty source, whose last byte
// is -1
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4332-L4336 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4386-L4389 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4544-L4548 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4618-L4621 at v20.2.4),
// so that copy checks nothing.
func (o *UploadPart) refuseEncryptedSource(ctx context.Context, r *Request) error {
	if o.Range == nil && copySourceSize(o.src) == 0 {
		return nil
	}
	req := sseCRequest{algorithm: o.SSECAlgorithm, key: o.SSECKey, keyMD5: o.SSECKeyMD5, secure: o.Secure}
	if r.Env.Zone.Release() >= denc.Tentacle {
		req.algorithm, req.key, req.keyMD5 = o.CopySourceSSECAlgorithm, o.CopySourceSSECKey, o.CopySourceSSECKeyMD5
	}
	return storedCryptRefusal(ctx, r, o.src.Attrs, req)
}

// checkCloudTier is execute's refusal of a source transitioned to a cloud
// tier: on Squid one whose manifest names cloud-s3, on Tentacle one whose
// manifest names either S3 tier type (is_tier_type_s3).
func (o *UploadPart) checkCloudTier(r *Request) error {
	m := o.src.Manifest
	if m == nil {
		return nil
	}
	if r.Env.Zone.Release() < denc.Tentacle {
		if m.TierType != meta.TierTypeCloudS3 {
			return nil
		}
	} else if !isS3Tier(m.TierType) {
		return nil
	}
	return ErrInvalidObjectState.WithMessage("This object was transitioned to cloud-s3")
}

// rangeFor is the part of src a copy reads. Without a range it is the whole
// of src's accounted size, its uncompressed length (lst = accounted_size - 1).
// With one, an empty source gives nothing: range_to_ofs skips its checks and
// the read ends at once. Otherwise a range must lie within the source: one
// starting at or past its end fails range_to_ofs with -ERANGE, and one
// ending past it fails the same way once the copy loop reaches the end and
// asks for the next piece
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4386-L4400 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4618-L4632 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_sal.cc#L429-L449 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_sal.cc#L426-L446 at v20.2.4),
// after the leading pieces were written, where rgw-go refuses before it
// copies.
func (o *UploadPart) rangeFor(src *ObjectState) (ByteRange, error) {
	size := copySourceSize(src)
	switch {
	case o.Range == nil:
		return ByteRange{Offset: 0, Length: size}, nil
	case size == 0:
		return ByteRange{}, nil
	case o.first >= size || o.last >= size:
		return ByteRange{}, fmt.Errorf("%w: bytes %d-%d of a %d-byte source", ErrInvalidRange, o.first, o.last, size)
	}
	return ByteRange{Offset: o.first, Length: o.last - o.first + 1}, nil
}

// copySourceSize is a copy source's accounted size, its uncompressed length.
func copySourceSize(src *ObjectState) uint64 {
	if src.Compression != nil {
		return src.Compression.OrigSize
	}
	return src.Size
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *UploadPart) Complete(context.Context, *Request) {}

// aliasedUpload is NoSuchUpload for an upload id holding a ".", and nil for
// any other. RGWMPObj::init names the meta object "<key>.<id>.meta" and the
// part prefix "<key>.<id>" without checking the id
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_tier_rados.h#L42-L55 at v19.2.6
// and v20.2.4), so key "a" with id "b.2~X" is key "a.b"'s upload "2~X",
// while the request is authorized as key "a" (docs/ceph-upstream-bugs.md,
// "radosgw lets an upload id address another key's multipart upload"). No
// gateway makes such an id: radosgw's is "2~" and 31 characters of
// gen_rand_alphanumeric's A-Za-z0-9-_
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3281-L3283 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4125-L4127 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/common/random_string.cc#L48),
// and rgw-go's the same. Each op answers it where a missing upload would be
// answered (docs/differences.md).
func aliasedUpload(id string) error {
	if !strings.Contains(id, ".") {
		return nil
	}
	return fmt.Errorf("%w: upload id %q holds a dot", ErrNoSuchUpload, id)
}
