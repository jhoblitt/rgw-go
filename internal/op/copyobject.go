package op

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// copyOntoItselfMsg is the message check_storage_class sets
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3557-L3559 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3837-L3839 at v20.2.4).
const copyOntoItselfMsg = "This copy request is illegal because it is trying to copy an object to itself without " +
	"changing the object's metadata, storage class, website redirect location or encryption attributes."

// CopyObject is RGWCopyObj
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5376-L5693 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5942-L6273 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3478-L3603 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3758-L3886 at v20.2.4).
// The handler fills the inputs; ObjectStore.CopyObject copies, and the op
// authorizes and checks.
type CopyObject struct {
	SrcTenant, SrcBucket string
	SrcKey               meta.ObjKey
	// Attrs are the handler's request attrs, which replace the source's under
	// REPLACE (set_copy_attrs).
	Attrs map[string][]byte
	// ACL is init_dest_policy's.
	ACL acl.Policy
	// Replace is x-amz-metadata-directive: REPLACE.
	Replace bool
	// ReplaceTags is x-amz-tagging-directive: REPLACE (CopyTaggingDirective),
	// and TagSet the tag set its x-amz-tagging header sets, nil when the
	// header is absent.
	ReplaceTags bool
	TagSet      *tags.Set
	// StorageClass is x-amz-storage-class, "" when absent.
	StorageClass string
	// CheckStorageClass is need_to_check_storage_class: the source is the
	// destination, named without a version, and the metadata is not
	// replaced.
	CheckStorageClass bool
	// IfMatch, IfNoneMatch, IfModifiedSince and IfUnmodifiedSince are the
	// x-amz-copy-source-if-* headers' values, nil when absent: a header
	// present with an empty value is a condition, as radosgw takes it.
	IfMatch, IfNoneMatch *string
	IfModifiedSince      *string
	IfUnmodifiedSince    *string
	// DestIfMatch and DestIfNoneMatch are the If-Match and If-None-Match
	// headers' values, conditions on the destination (DestConditions), nil
	// when absent.
	DestIfMatch, DestIfNoneMatch *string
	// AskedEncryption is each encryption name the copy takes from its request
	// with its value, which Execute gives EncryptionDefaults, nil for a copy
	// that the bucket's default alone decides. Params fills it.
	AskedEncryption map[string]string
	// Secure is rgw_transport_is_secure, for Encryption.Refusal.
	Secure func(*Request) bool
	// Params, when set, is the part of the protocol's get_params that reads
	// the request alone: Init calls it once the destination bucket is loaded,
	// as RGWCopyObj::init_processing calls get_params before it loads the
	// source bucket
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5383-L5400 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5949-L5966 at v20.2.4).
	// It fills the inputs it reads.
	Params func(ctx context.Context, o *CopyObject) error
	// Authorized, when set, is the rest of get_params and init_dest_policy,
	// the checks that read stored state, the destination ACL's grantees among
	// them: Execute calls it once the destination and the source allow the
	// request and the placement is checked, in each of its rounds. It fills the inputs it reads, the
	// destination ACL among them.
	Authorized func(ctx context.Context, o *CopyObject) error

	ETag  string
	Mtime time.Time
	// VersionID is the id of the version written and SrcVersionID that of
	// the version copied, as its bucket names it (ResponseVersionID), each ""
	// for none.
	VersionID, SrcVersionID string
	// Tags and OrigSize are the destination's tags attr and its size before
	// compression, as the store reports them (PutResult).
	Tags     []byte
	OrigSize uint64

	srcRec *BucketRecord
	src    *ObjectState
	// dest is the destination's current version, read only for a copy with a
	// condition on it, and destHeld what those held on in the first round.
	dest     *ObjectState
	destHeld string
}

var _ Op = (*CopyObject)(nil)

// Name is RGWCopyObj::name.
func (o *CopyObject) Name() string { return "copy_obj" }

// Action is the destination's action; VerifyPermission also authorizes the
// source's read.
func (o *CopyObject) Action() policy.Action { return policy.S3PutObject }

// OpMask is RGW_OP_TYPE_WRITE.
func (o *CopyObject) OpMask() uint32 { return OpTypeWrite }

// Init is init_permissions' load of the destination bucket, a missing one
// NoSuchBucket, then Params. The checks of what the buckets hold that radosgw
// makes there and in init_processing wait for the requester to be
// authorized, so that a refused requester learns nothing of the destination
// or the source: VerifyPermission checks the storage class and reads the
// source once the destination and the op mask allow the request, and
// Execute checks the rest (docs/differences.md).
func (o *CopyObject) Init(ctx context.Context, r *Request) error {
	if err := loadBucket(ctx, r); err != nil {
		return err
	}
	if o.Params != nil {
		return o.Params(ctx, o)
	}
	return nil
}

// VerifyPermission is RGWCopyObj::verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5407-L5498 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5973-L6064 at v20.2.4)
// in its order: read_obj_policy's rule for a missing source and its decode
// of the source's ACL, check_storage_class for a copy onto itself, the
// source's read, then s3:PutObject on the destination. The destination is
// checked first all the same, and a refusal there that Run would not let an
// admin through is answered before the source is touched. Then come the op
// mask, which radosgw checks before verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_process.cc#L208 at v19.2.6
// and v20.2.4), and the request's storage class on the destination's
// placement, which init_permissions checks first
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L576-L583 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L606-L613 at v20.2.4).
// Only then are the source's bucket, NoSuchBucket when missing, and its head
// read, the head with its first chunk, as read_obj_policy reads it with
// prefetch_data set
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5413-L5422 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5979-L5988 at v20.2.4),
// where radosgw loads the source bucket in init_processing
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5392-L5400,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5958-L5966),
// before the op mask, and reads the source before the destination's check.
//
// radosgw authorizes the source's read against its bucket's ACL alone and
// reads the object's ACL without using it (docs/ceph-upstream-bugs.md,
// "radosgw checks a CopyObject source against its bucket's ACL, not the
// object's"). rgw-go needs READ on both: the bucket check, then the object
// check, each with the source bucket's policy and the identity's, which
// decide before either ACL (docs/differences.md). A source naming a delete
// marker's version is refused ahead of the missing source's rule
// (copySourceMarker). Last come the permissions the request's object-lock,
// ACL and tag headers need on the destination (verifyWriteHeaders), which
// radosgw does not check.
//
// The destination is judged with the tags the copy stores, as radosgw's later
// releases judge it
// (https://github.com/ceph/ceph/blob/e82ccd0873677ffd0cac1d081ecdea512dbc05bd/src/rgw/rgw_op.cc#L6327-L6371;
// docs/differences.md, "A copy is judged with the tags it stores"): the request's
// under ReplaceTags, and otherwise the source's, which are known only once the
// source is read. So the destination's first check is without them, and
// s3:PutObject is checked again with them where the source has any. A refusal
// that some set of tags would lift waits for the source, and is then the answer
// to whatever refuses the source too, so that a requester the destination does
// not let write learns nothing of it. s3:PutObjectTagging is needed under
// ReplaceTags, whose copy sets its destination's tags with a tag header and
// clears them without one, and for a source that has a tag set.
//
// Where a policy reads the source and the request names no version of it, the
// destination is checked again once the version read is known
// (CopySource.JudgeAgain).
func (o *CopyObject) VerifyPermission(ctx context.Context, r *Request) error {
	return o.authorize(ctx, r, false)
}

// authorize is VerifyPermission, and with again set the decision a later round of
// the copy makes on a source it has read (beginAgain), when what the request asks
// for whatever its source is has been checked. Each round judges the source's tags
// and version anew.
func (o *CopyObject) authorize(ctx context.Context, r *Request, again bool) error {
	var waits bool
	r.CopySource = &CopySource{Tenant: o.SrcTenant, Bucket: o.SrcBucket, Key: o.SrcKey}
	r.Tags = &TagConditions{Set: o.TagSet}
	if !o.ReplaceTags {
		r.Tags = &TagConditions{Read: func() (*tags.Set, bool) { waits = true; return nil, true }}
	}
	verifyDest := func() error {
		return VerifyBucketPermission(ctx, r, policy.S3PutObject, acl.PermFor(policy.S3PutObject))
	}
	destErr := verifyDest()
	denied := destErr != nil && !IsBeforeVerify(destErr) && isAccessDenial(destErr)
	waits = waits && denied && !r.Identity.Admin
	if !o.ReplaceTags {
		// The tags are no key of the source's check, which must not ask for them.
		r.Tags = &TagConditions{}
	}
	if destErr != nil && !waits && !adminPasses(r, destErr) {
		return destErr
	}
	var requestErr error
	if !again {
		if requestErr = verifyOpMask(o, r); requestErr == nil {
			requestErr = checkDestPlacement(r, o.StorageClass)
		}
	}
	if requestErr != nil && !waits {
		return requestErr
	}
	keepsTags, err := o.verifyCopy(ctx, r, again)
	if err != nil {
		if waits {
			return destErr
		}
		return err
	}
	if r.CopySource.found(o.src) || keepsTags && r.Tags.Set.Len() > 0 {
		destErr = verifyDest()
	}
	if destErr != nil {
		return destErr
	}
	if requestErr != nil {
		return requestErr
	}
	if err := o.verifyDestRead(ctx, r); err != nil {
		return err
	}
	return verifyWriteHeaders(ctx, r, o.ReplaceTags || keepsTags, acl.PermFor(policy.S3PutObjectTagging))
}

// verifyCopy reads the source, unless again is set, and authorizes its read.
// Under a directive that keeps the source's tags it then gives r the ones the
// copy will store, and reports whether the source has a tag set, an empty one
// included.
func (o *CopyObject) verifyCopy(ctx context.Context, r *Request, again bool) (bool, error) {
	if !again {
		var err error
		if o.srcRec, err = r.Env.Buckets.GetBucket(ctx, o.SrcTenant, o.SrcBucket); err != nil {
			return false, err
		}
		if err := o.readSource(ctx, r); err != nil {
			return false, err
		}
	}
	if err := o.judgeSource(ctx, r); err != nil {
		return false, err
	}
	if o.CheckStorageClass && !again {
		if err := o.checkStorageClass(r); err != nil {
			return false, err
		}
	}
	if err := o.verifySource(ctx, r); err != nil {
		return false, err
	}
	if o.ReplaceTags {
		return false, nil
	}
	set, has, err := storedTags(o.src)
	if err != nil {
		return false, err
	}
	r.Tags = &TagConditions{Set: &set}
	return has, nil
}

// storedTags is the tag set st's attrs hold and whether they hold one, an
// empty one included (tags.DecodeAttr). One that does not decode is ErrUnknown,
// radosgw's -EIO, since a check cannot judge tags that cannot be read.
func storedTags(st *ObjectState) (set tags.Set, has bool, err error) {
	b, has := st.Attrs[tags.Attr]
	if set, err = tags.DecodeAttr(b); err != nil {
		return tags.Set{}, true, fmt.Errorf("%w: decoding the tags of %.256s: %w", ErrUnknown, st.Key.Name, err)
	}
	return set, has, nil
}

// verifyDestRead authorizes an If-Match on the destination, whose answer tells
// of the ETag there, as a read of it: Amazon S3 asks for s3:GetObject there
// (https://docs.aws.amazon.com/AmazonS3/latest/userguide/conditional-writes.html).
// If-None-Match: * asks for none.
func (o *CopyObject) verifyDestRead(ctx context.Context, r *Request) error {
	if o.DestIfMatch == nil {
		return nil
	}
	if err := o.readDest(ctx, r); err != nil {
		return err
	}
	return VerifyObjectPermissionIn(ctx, r, policy.S3GetObject, acl.PermFor(policy.S3GetObject), r.BucketRec, o.dest)
}

// readDest reads the destination's current version, once a round.
func (o *CopyObject) readDest(ctx context.Context, r *Request) error {
	if o.dest != nil {
		return nil
	}
	key := r.Object
	key.Instance = ""
	st, err := r.Env.Objects.StatObject(ctx, r.BucketRec, key)
	if err != nil {
		return err
	}
	o.dest = st
	return nil
}

// destConditions are the copy's conditions on its destination, checked in
// its round try. A round after the first copies what another request put there
// since the conditions held.
func (o *CopyObject) destConditions(ctx context.Context, r *Request, try int) (DestConditions, error) {
	c := DestConditions{IfMatch: storeCondition(o.DestIfMatch), IfNoneMatch: storeCondition(o.DestIfNoneMatch)}
	if !c.Set() {
		return c, nil
	}
	if err := o.readDest(ctx, r); err != nil {
		return c, err
	}
	if try > 0 {
		c.Held = o.destHeld
		return c, c.Recheck(o.dest)
	}
	c = c.Holding(o.dest)
	o.destHeld = c.Held
	return c, c.Check(o.dest)
}

// adminPasses reports whether err is a refusal that Run lets r's admin
// through.
func adminPasses(r *Request, err error) bool {
	return !IsBeforeVerify(err) && r.Identity.Admin && isAccessDenial(err)
}

// sourceAction is the action the source's read needs.
func (o *CopyObject) sourceAction() policy.Action {
	if o.SrcKey.Instance != "" {
		return policy.S3GetObjectVersion
	}
	return policy.S3GetObject
}

// readSource reads the source's head, a state that does not exist for none.
func (o *CopyObject) readSource(ctx context.Context, r *Request) error {
	var err error
	if o.src, err = prefetchObject(ctx, r, o.srcRec, o.SrcKey); err != nil {
		return err
	}
	if o.src == nil {
		o.src = &ObjectState{Bucket: o.srcRec, Key: o.SrcKey}
	}
	return nil
}

// judgeSource answers for a source that is missing, and decodes the ACL of one
// that is not.
func (o *CopyObject) judgeSource(ctx context.Context, r *Request) error {
	if !o.src.Exists {
		a := o.sourceAction()
		if err := copySourceMarker(ctx, r, a, o.srcRec, o.src, o.SrcKey); err != nil {
			return err
		}
		if err := VerifyObjectPermissionIn(ctx, r, a, acl.PermFor(a), o.srcRec, o.src); err != nil {
			return err
		}
		return fmt.Errorf("%w: %s", ErrNoSuchKey, o.SrcKey.Name)
	}
	_, err := ObjectACLFor(ctx, o.src, o.srcRec)
	return err
}

// verifySource authorizes the read of the source, against its bucket and
// against the object read.
func (o *CopyObject) verifySource(ctx context.Context, r *Request) error {
	a := o.sourceAction()
	perm := acl.PermFor(a)
	if err := VerifyBucketPermissionIn(ctx, r, a, perm, o.srcRec, o.SrcKey); err != nil {
		return err
	}
	return VerifyObjectPermissionIn(ctx, r, a, perm, o.srcRec, o.src)
}

// beginAgain readies a later round of a copy onto itself whose source changed
// since it was read. The round is a new decision on a new state, since what is
// there now may be another client's object: it is made as a request sent now
// would be, the source and the destination, which are one bucket, both judged
// on its stored record. That record becomes the request's, and Execute makes
// its own checks on it again. It is read after the head, so that whatever
// forbade the copy when the head came to be as it is refuses it.
//
// Not everything can be decided anew. The copy writes over the null version
// because of the bucket's versioning when the request came, so a record whose
// versioning or object lock is another, or that is another bucket's under the
// name, is ErrConcurrentModification, as the changed head alone would be. A
// requester whose own record changed is SlowDown (sameRequester). A retention
// or a legal hold on the version the copy writes over, which the refused write
// did not find there, is AccessDenied, as to a delete.
//
// The request's storage class is not checked again: that the source has it by
// now makes the copy no less legal.
func (o *CopyObject) beginAgain(ctx context.Context, r *Request) error {
	o.src.ReleaseHead()
	o.dest = nil
	if err := o.readSource(ctx, r); err != nil {
		return err
	}
	if err := sameRequester(ctx, r); err != nil {
		return err
	}
	rec, err := r.Env.Buckets.GetBucketUncached(ctx, o.SrcTenant, o.SrcBucket)
	switch {
	case err != nil:
		return err
	case rec.Info.Bucket.ID != r.BucketRec.Info.Bucket.ID:
		return fmt.Errorf("%w: bucket %s was re-created as instance %s during the copy", ErrConcurrentModification, o.SrcBucket, rec.Info.Bucket.ID)
	case !SameDeleteRules(rec, r.BucketRec):
		return fmt.Errorf("%w: the versioning or object lock of bucket %s was set during the copy", ErrConcurrentModification, o.SrcBucket)
	}
	o.srcRec, r.BucketRec = rec, rec
	if err = o.authorize(ctx, r, true); err != nil && !adminPasses(r, err) {
		return err
	}
	if i := o.src.Key.Instance; i != "" && i != meta.NullInstance {
		return nil // a version that the null version's removal left current
	}
	return verifyDeleteLock(ctx, r, o.src.Key, o.src, false)
}

// checkStorageClass is RGWCopyObj_ObjStore_S3::check_storage_class
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3553-L3564 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3833-L3844 at v20.2.4): a
// copy onto itself must change the storage class. The source's is its storage class attr on
// its bucket's placement, as read_obj_policy reads it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L314-L322 and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5428-L5435 at v19.2.6),
// compared with s->dest_placement as rgw_placement_rule's == does, an empty class being
// STANDARD.
func (o *CopyObject) checkStorageClass(r *Request) error {
	srcRule := meta.PlacementRule{StorageClass: o.src.StorageClass}.InheritFrom(o.srcRec.Info.PlacementRule)
	dstRule := meta.PlacementRule{StorageClass: o.StorageClass}.InheritFrom(r.BucketRec.Info.PlacementRule)
	if srcRule.Equal(dstRule) {
		return ErrInvalidRequest.WithMessage(copyOntoItselfMsg)
	}
	return nil
}

// Execute is RGWCopyObj::execute
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5558-L5693 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6124-L6273 at v20.2.4)
// in its order: init_common's parse of the two dates, the source's cloud
// tier, its accounted size against rgw_max_put_size and the destination's
// quota unless the request is a system request, then copy_obj, whose read of
// the source applies the conditions (Read::prepare,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4742-L4754 at v19.2.6)
// before it copies under the request id as its tag, to VersionForWrite's
// instance. First Authorized runs, and a public destination policy under the
// destination's block of public ACLs is refused, as PutObject refuses one,
// where radosgw makes no such check for a copy (docs/differences.md).
//
// A copy that is to be encrypted, by its own names or the destination's
// default, is refused as a PutObject is, where radosgw's reads no default and
// Squid's no name either, and the copy is stored in the clear
// (docs/differences.md, "A CopyObject that names an encryption is refused as a
// PutObject is" and "A CopyObject into a bucket with a default encryption is
// refused as a PutObject is"). What get_encryption_defaults refuses comes
// before the source is judged, in its own order: the requester is authorized by
// now, so a default that does not decode goes ahead of the names. The algorithm
// is refused just before the copy, where v20.2.4 prepares a copy's encryption
// as it opens the destination, and after an encrypted source, which v19.2.7
// refuses whatever the copy names
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L4787-L4795 at v19.2.7)
// and v20.2.4 opens the decryption of first
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5792-L5816 at v20.2.4).
//
// A copy onto itself whose source changed while it ran (ErrCopySourceChanged)
// begins again from the source as it is by then, up to copyRetries times, and
// then is InternalError, as on Ceph main
// (https://github.com/ceph/ceph/blob/77766ca18e761406f0bf9996231e148a877ce522/src/rgw/driver/rados/rgw_rados.cc#L5616-L5636).
// Each round makes every check of the request again (beginAgain, copyOnce), where
// Ceph's checks the source's conditions alone. With a condition on the
// destination the last is ConditionalRequestConflict.
func (o *CopyObject) Execute(ctx context.Context, r *Request) error {
	if err := checkDestIfNoneMatch(o.DestIfNoneMatch); err != nil {
		return err
	}
	for try := 0; ; try++ {
		err := o.copyOnce(ctx, r, try)
		switch {
		case !errors.Is(err, ErrCopySourceChanged):
			return err
		case try == copyRetries && (o.DestIfMatch != nil || o.DestIfNoneMatch != nil):
			return fmt.Errorf("%w: copying %s onto itself: %v", ErrConditionalRequestConflict, o.SrcKey.Name, err) //nolint:errorlint // the cause must not answer for the copy
		case try == copyRetries:
			return fmt.Errorf("%w: copying %s onto itself: %v", ErrInternalError, o.SrcKey.Name, err) //nolint:errorlint // the cause must not answer for the copy
		}
		if err := o.beginAgain(ctx, r); err != nil {
			return err
		}
	}
}

// copyRetries is how many times a copy onto itself begins again.
const copyRetries = 2

// copyOnce is the round try of Execute. The request's id is the tag of the
// first round's write alone, and each later round has one of its own: its index
// op would otherwise be taken for the op of the round before, whose cancel may
// still be on its way.
func (o *CopyObject) copyOnce(ctx context.Context, r *Request, try int) error {
	if o.Authorized != nil {
		if err := o.Authorized(ctx, o); err != nil {
			return err
		}
	}
	if blockPublicACLs(r.BucketRec) && o.ACL.IsPublic() {
		return fmt.Errorf("%w: a public acl under a block of public acls", ErrAccessDenied)
	}
	enc, namesErr := EncryptionDefaults(r, o.AskedEncryption)
	if err := enc.DefaultRefusal(); err != nil {
		return err
	}
	if namesErr != nil {
		return namesErr
	}
	// An admin let through a refusal of a missing source reaches here.
	if !o.src.Exists {
		return fmt.Errorf("%w: %s", ErrNoSuchKey, o.SrcKey.Name)
	}
	conds, perr := parseReadConds(o.IfModifiedSince, o.IfUnmodifiedSince, o.IfMatch, o.IfNoneMatch)
	if perr != nil {
		return perr
	}
	if err := cloudRefusal(o.src); err != nil {
		return err
	}
	if !r.Identity.System {
		accounted := o.src.Size
		if o.src.Compression != nil {
			accounted = o.src.Compression.OrigSize
		}
		if maxPut := confSize(r, "rgw_max_put_size", defaultMaxPutSize); accounted > maxPut {
			return fmt.Errorf("%w: a source of %d bytes over rgw_max_put_size %d", ErrEntityTooLarge, accounted, maxPut)
		}
		if err := r.Env.Stats.CheckQuota(ctx, r.BucketRec, r.BucketRec.Info.Owner, int64(accounted), 1); err != nil { //nolint:gosec // within rgw_max_put_size
			return err
		}
	}
	if err := conds.check(o.src); err != nil {
		return err
	}
	if err := RefuseEncryptedSource(o.src); err != nil {
		return err
	}
	if err := enc.Refusal(r, o.Secure); err != nil {
		return err
	}
	dest, err := o.destConditions(ctx, r, try)
	if err != nil {
		return err
	}
	release := r.Env.Zone.Release()
	attrs := maps.Clone(o.Attrs)
	if attrs == nil {
		attrs = map[string][]byte{}
	}
	attrs[meta.AttrACL] = encodeAt(o.ACL, release)
	// The request's attrs hold x-amz-tagging as sent. Under ReplaceTags the
	// copy stores the tag set it parses, in RGWObjTags' encoding as PutObject
	// stores one, and no tags for an empty set; otherwise the store keeps
	// the source's.
	delete(attrs, tags.Attr)
	if o.ReplaceTags && o.TagSet != nil && o.TagSet.Len() > 0 {
		attrs[tags.Attr] = encodeAt(*o.TagSet, release)
	}
	key := writeKey(r)
	tag := r.ID
	if try > 0 {
		tag = ""
	}
	res, err := r.Env.Objects.CopyObject(ctx, o.src, r.BucketRec, key, CopyParams{
		Attrs: attrs, ReplaceAttrs: o.Replace, ReplaceTags: o.ReplaceTags, StorageClass: o.StorageClass,
		IfMatch: storeCondition(o.IfMatch), IfNoneMatch: storeCondition(o.IfNoneMatch), Dest: dest, Tag: tag,
		Overwrite: overwriteCheck(r),
	})
	if err != nil {
		return err
	}
	o.ETag, o.Mtime, o.Tags, o.OrigSize = res.ETag, res.Mtime, res.Tags, res.OrigSize
	o.VersionID = ResponseVersionID(r.BucketRec, key.Instance)
	o.SrcVersionID = ResponseVersionID(o.srcRec, o.src.Key.Instance)
	return nil
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *CopyObject) Complete(context.Context, *Request) {}
