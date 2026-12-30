package op

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"maps"
	"math"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/postpolicy"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// The form fields a POST object reads by a prefix of their name, and the one
// it stores under its own name beside x-amz-meta-*, in the lower case
// postpolicy.Env yields names in.
const (
	formMetaPrefix    = "x-amz-meta-"
	formLockPrefix    = "x-amz-object-lock-"
	formRedirectField = "x-amz-website-redirect-location"
)

// formSigV4Algorithm is the x-amz-algorithm that selects Signature Version 4
// for a form, compared exactly
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3126-L3132 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3262-L3268 at v20.2.4).
const formSigV4Algorithm = "AWS4-HMAC-SHA256"

// PostForm is the form of a POST object as the protocol layer reads it from
// the request's body.
type PostForm struct {
	// Fields yields each field before the file once: a name in the spelling
	// the form first gives it, and the value it last gives it, as sent.
	Fields iter.Seq2[string, string]
	// Filename is the file part's filename parameter, "" without one.
	Filename string
	// File is the file's data, up to io.EOF at its part's end.
	File io.Reader
	// Drain reads the parts after the file, once File has ended.
	Drain func() error
	// Judged, unless it is nil, is told once the op is done with the fields and
	// the file's name, before it reads the file, about how many bytes of them
	// it keeps until the file is stored.
	Judged func(kept int)
}

// PostObject is RGWPostObj for S3, an HTML form's upload
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4592-L4796 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4885-L5139 at v20.2.4).
// The form names the object, holds the credentials and the policy they sign,
// and sets what headers set of a PutObject. Every field is read from the one
// postpolicy.Env that the policy is checked against, by its rule for names,
// so that no value is written that the policy did not judge.
type PostObject struct {
	// Form reads the form up to its file.
	Form func(ctx context.Context) (*PostForm, error)
	// Authenticate verifies the form's credentials and gives the request
	// their identity and route.
	Authenticate func(ctx context.Context, c BrowserUploadCredentials) error
	// AskedEncryption is what the request's headers and query string ask of
	// the write by their encryption names: asked for EncryptionDefaults to
	// judge, sent the settings the write takes. The form's fields are added to
	// both.
	AskedEncryption func(r *Request) (asked, sent map[string]string)
	// Secure is rgw_transport_is_secure, for Encryption.Refusal.
	Secure func(*Request) bool

	ETag  string
	Mtime time.Time
	// VersionID is the id of the version written (ResponseVersionID), "" for
	// none.
	VersionID string
	// Checksum is the checksum the store computed, nil for none.
	Checksum *cksum.Cksum

	form       *PostForm
	fields     postpolicy.Env
	encryption Encryption
	// attrs are the content type, the metadata and the redirect, each
	// NUL-terminated.
	attrs map[string][]byte
	// tags is the tagging field's set, nil without the field.
	tags *tags.Set
	// acl is set by Execute, once the requester is authorized.
	acl acl.Policy
	// minLen and maxLen are the policy's bounds on the file's length, compared
	// signed, as radosgw's off_t fields are.
	minLen, maxLen int64
}

var _ Op = (*PostObject)(nil)

// Name is RGWPostObj::name.
func (o *PostObject) Name() string { return "post_obj" }

// Action is the action RGWPostObj::verify_permission authorizes.
func (o *PostObject) Action() policy.Action { return policy.S3PutObject }

// OpMask is RGW_OP_TYPE_WRITE.
func (o *PostObject) OpMask() uint32 { return OpTypeWrite }

// Field is part_str
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L1372-L1385 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1372-L1385 at v20.2.4):
// the form's value of name, whatever the case of either, without the white
// space around it, and whether the form has the field. The key the object is
// stored under, which the policy was checked with, is r.Object.Name after
// Init: a redirect or a Location takes it from there, since Field would trim
// white space that the file's name put at its ends. Once Execute stores the
// file, Field has formResponseFields alone.
func (o *PostObject) Field(name string) (string, bool) {
	v, ok := o.fields.Get(name)
	return strings.Trim(v, cSpace), ok
}

// Init loads the bucket, a missing one NoSuchBucket, then reads the form
// (ReadForm).
func (o *PostObject) Init(ctx context.Context, r *Request) error {
	if err := loadBucket(ctx, r); err != nil {
		return err
	}
	return o.ReadForm(ctx, r)
}

// ReadForm is RGWPostObj_ObjStore_S3::get_params, then
// RGWPostObj_ObjStore::verify_params, for the loaded r.BucketRec, in their
// order
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2914-L3254 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.cc#L1413-L1429 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3040-L3390 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1413-L1429 at v20.2.4):
// the encryption the form asks for, the key, the attributes, the credentials
// and their policy, the tags and the request's length. Every refusal here is
// one that the request alone decides. Those that need what the bucket holds,
// which radosgw makes among these, wait for the requester to be authorized
// (judgeStored).
func (o *PostObject) ReadForm(ctx context.Context, r *Request) error {
	form, err := o.Form(ctx)
	if err != nil {
		return err
	}
	o.form, o.maxLen = form, math.MaxInt64
	for name, value := range form.Fields {
		o.fields.Add(name, value)
	}
	if err := o.readEncryption(r); err != nil {
		return err
	}
	o.fields.Add("bucket", r.BucketRec.Info.Bucket.Name)
	if err := o.nameObject(r); err != nil {
		return err
	}
	if err := o.readAttrs(); err != nil {
		return err
	}
	if err := o.authenticate(ctx, r); err != nil {
		return err
	}
	if err := o.refuseLock(); err != nil {
		return err
	}
	if err := o.readTags(); err != nil {
		return err
	}
	canned, _ := o.Field("acl")
	class, _ := o.Field("x-amz-storage-class")
	r.PostForm = &PostFormConditions{CannedACL: canned, StorageClass: class, Tags: o.tags}
	return verifyPostLength(r)
}

// readEncryption takes the encryption the form's fields name, and beside them
// the request's headers, which init_meta_info files in the same map, and
// refuses what the names alone show. radosgw finds only a field whose name is
// in lower case, and stores in the clear what another asked for
// (docs/ceph-upstream-bugs.md, "radosgw stores a POST object in the clear when
// its form names the encryption in upper or mixed case"). A field's value
// counts before a header's, but one with no value hides no header's
// (docs/differences.md, "A POST object's encryption fields are read in any
// case").
func (o *PostObject) readEncryption(r *Request) error {
	asked, sent := o.AskedEncryption(r)
	asked, sent = maps.Clone(asked), maps.Clone(sent)
	for name := range o.fields.All() {
		if strings.HasPrefix(name, EncryptionName) {
			value, _ := o.Field(name)
			asked, sent = overlay(asked, name, value), overlay(sent, name, value)
		}
	}
	e, err := EncryptionDefaults(r, asked)
	if err != nil {
		return err
	}
	o.encryption, r.CryptAttrs = e, e.CryptAttrs(sent)
	return e.RequestRefusal()
}

// overlay sets name in m, which may be nil, unless value is empty and m holds
// one that is not.
func overlay(m map[string]string, name, value string) map[string]string {
	if value == "" && m[name] != "" {
		return m
	}
	if m == nil {
		m = map[string]string{}
	}
	m[name] = value
	return m
}

// nameObject makes the form's key the request's object, its first
// ${filename} replaced by the file's name (rebuild_key,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2889-L2902 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3015-L3028 at v20.2.4),
// and gives the policy that name to judge, as Amazon S3 does: "All variables
// within the form are expanded before the policy is validated"
// (https://github.com/awsdocs/amazon-s3-developer-guide/blob/e5e6bbd2771d39e8ce3736849548a94b98d5094b/doc_source/HTTPPOSTForms.md?plain=1#L135).
// The key is held to the rules of one in a URL, which radosgw does not hold it
// to (docs/differences.md, "A POST object's key is held to the rules of a key
// in a URL").
func (o *PostObject) nameObject(r *Request) error {
	name, ok := o.Field("key")
	if !ok {
		return ErrInvalidArgument.WithMessage("Key not specified")
	}
	name = strings.Replace(name, "${filename}", o.form.Filename, 1)
	if name == "" {
		return ErrInvalidArgument.WithMessage("Empty object name")
	}
	if err := RefuseNUL("the form's key", name); err != nil {
		return err
	}
	if !ValidObjectName(name) {
		return ErrInvalidObjectName
	}
	o.fields.Add("key", name)
	r.Object = meta.ObjKey{Name: name}
	return nil
}

// readAttrs makes the attributes of the form's Content-Type, whose trimmed
// value the policy judges, of its x-amz-meta-* fields and of its
// x-amz-website-redirect-location, each named in lower case, as Amazon S3
// stores it and rgw-go's PutObject does. radosgw keeps the form's spelling,
// under which nothing reads the attribute back. Each value becomes a header of
// a response, so one that no header can hold is refused (docs/differences.md,
// "A POST object's fields are stored as PutObject stores its headers").
func (o *PostObject) readAttrs() error {
	o.attrs = map[string][]byte{}
	set := func(attr, value string) error {
		if strings.ContainsFunc(value, isHeaderControl) {
			return ErrInvalidArgument.WithMessage("A form field stored as a header holds a control character")
		}
		o.attrs[attr] = append([]byte(value), 0)
		return nil
	}
	if v, _ := o.Field("Content-Type"); v != "" {
		o.fields.Add("Content-Type", v)
		if err := set(meta.AttrContentType, v); err != nil {
			return err
		}
	}
	for name, value := range o.fields.All() {
		if strings.HasPrefix(name, formMetaPrefix) && name != formMetaPrefix || name == formRedirectField {
			if err := set(meta.AttrPrefix+name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// isHeaderControl reports whether c is a control character that no header's
// value holds: all but the tab.
func isHeaderControl(c rune) bool { return c < ' ' && c != '\t' || c == 0x7f }

// authenticate is get_policy for a form with a policy field: its credentials
// become the request's identity, and every field is checked against the policy
// they sign. A form without the field leaves the request's identity as it is,
// the anonymous user's for a request that carries no other credentials.
//
// The identity must be one the form's route gave, and a suspended user is
// refused, as every other route refuses one: radosgw's handler makes that
// check before the op reads the form, of the anonymous user
// (docs/ceph-upstream-bugs.md, "radosgw lets a suspended user upload through a
// browser form").
func (o *PostObject) authenticate(ctx context.Context, r *Request) error {
	signed, ok := o.fields.Get("policy")
	if !ok {
		return nil
	}
	creds, err := o.credentials(signed)
	if err != nil {
		return err
	}
	if err := o.Authenticate(ctx, creds); err != nil {
		return err
	}
	if err := RefuseUnverified(r.Identity, o.Name()); err != nil {
		return err
	}
	if r.AuthRoute != RouteBrowserUpload || r.Identity.Anonymous {
		return fmt.Errorf("%w: a form's credentials that gave no identity", ErrAccessDenied)
	}
	if u := r.Identity.User; u != nil && u.Suspended != 0 {
		return ErrUserSuspended
	}
	return o.checkPolicy(r, signed, creds.Algorithm == formSigV4Algorithm)
}

// credentials are the form's, for a policy field that holds signed
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3120-L3185 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3256-L3321 at v20.2.4).
func (o *PostObject) credentials(signed string) (BrowserUploadCredentials, error) {
	c := BrowserUploadCredentials{Policy: signed}
	c.Algorithm, _ = o.Field("x-amz-algorithm")
	type field struct {
		name, missing string
		to            *string
	}
	need := []field{
		{"AWSAccessKeyId", "Missing aws2 access key", &c.AccessKey},
		{"signature", "Missing aws2 signature", &c.Signature},
	}
	if c.Algorithm == formSigV4Algorithm {
		need = []field{
			{"x-amz-credential", "Missing aws4 credential", &c.Credential},
			{"x-amz-signature", "Missing aws4 signature", &c.Signature},
			{"x-amz-date", "Missing aws4 date", &c.Date},
		}
	}
	for _, f := range need {
		v, ok := o.Field(f.name)
		if !ok {
			return BrowserUploadCredentials{}, ErrInvalidArgument.WithMessage(f.missing)
		}
		*f.to = v
	}
	token, ok := o.Field("x-amz-security-token")
	if ok && token == "" {
		return BrowserUploadCredentials{}, ErrInvalidArgument.WithMessage("Invalid token")
	}
	c.SecurityToken = token
	return c, nil
}

// checkPolicy checks the form's fields against the policy that signed holds
// in base64, read as ceph_unarmor reads it, and takes its bounds on the
// file's length
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3196-L3237 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3332-L3373 at v20.2.4).
func (o *PostObject) checkPolicy(r *Request, signed string, sigV4 bool) error {
	doc, ok := policy.AsBinary(signed)
	if !ok {
		return ErrInvalidArgument.WithMessage("Could not decode policy")
	}
	p, err := postpolicy.Parse(doc)
	if err != nil {
		return postPolicyRefusal(err)
	}
	if sigV4 {
		o.fields.MarkChecked("x-amz-signature")
	} else {
		o.fields.MarkChecked("AWSAccessKeyId")
		o.fields.MarkChecked("signature")
	}
	o.fields.MarkChecked("policy")
	if err := p.Check(&o.fields, r.Env.Clock()); err != nil {
		return postPolicyRefusal(err)
	}
	if !p.Fixes("x-amz-date") {
		// The form's signature covers the policy, not the field: a policy that
		// admits other dates leaves the uploader to choose the signing time.
		r.SignedAt = nil
	}
	o.minLen, o.maxLen = p.MinLength, p.MaxLength
	return nil
}

// postPolicyRefusal is err, a refusal of postpolicy's, as the op answers it.
func postPolicyRefusal(err error) error {
	code := ErrInvalidArgument
	if errors.Is(err, postpolicy.ErrAccessDenied) {
		code = ErrAccessDenied
	}
	e, ok := errors.AsType[*postpolicy.Error](err)
	if !ok {
		return fmt.Errorf("%w: %w", code, err)
	}
	refusal := code.WithMessage(e.Message)
	if e.Detail != "" {
		return fmt.Errorf("%w: %s", refusal, e.Detail)
	}
	return refusal
}

// refuseLock refuses a form that sets an object lock, which radosgw drops
// without a word and stores the object unlocked (docs/differences.md, "A POST
// object that sets an object lock is refused").
func (o *PostObject) refuseLock() error {
	for name := range o.fields.All() {
		if v, _ := o.Field(name); v != "" && strings.HasPrefix(name, formLockPrefix) {
			return fmt.Errorf("%w: a form's object lock fields are not served", ErrNotImplemented)
		}
	}
	return nil
}

// readTags is get_tags
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3080-L3118 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3216-L3254 at v20.2.4):
// the tag set of the tagging field's document, which must hold no key twice
// (tags.Set.CheckUniqueKeys).
func (o *PostObject) readTags() error {
	doc, ok := o.Field("tagging")
	if !ok {
		return nil
	}
	set, err := tags.ParseXML([]byte(doc), tags.MaxObjectTags)
	if err == nil {
		err = set.CheckUniqueKeys()
	}
	switch {
	case errors.Is(err, tags.ErrMalformedXML):
		return fmt.Errorf("%w: %w", ErrInvalidArgument.WithMessage("Invalid Tagging XML"), err)
	case err != nil:
		return fmt.Errorf("%w: %w", ErrInvalidTag, err)
	}
	o.tags = &set
	return nil
}

// verifyPostLength is RGWPostObj_ObjStore::verify_params: a request that
// declares no length is refused, and one that declares more than
// rgw_max_put_size, of which the file is a part, is. RGWPostObj calls it from
// init_processing, so it is answered before the requester is authorized, where
// PutObject's is after
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4576-L4590 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4869-L4883 at v20.2.4).
func verifyPostLength(r *Request) error {
	if r.ContentLength < 0 {
		return ErrMissingContentLength
	}
	if maxPut := confSize(r, "rgw_max_put_size", defaultMaxPutSize); r.ContentLength > int64(maxPut) { //nolint:gosec // verify_params compares in off_t
		return fmt.Errorf("%w: %d bytes over rgw_max_put_size %d", ErrEntityTooLarge, r.ContentLength, maxPut)
	}
	return nil
}

// VerifyPermission is RGWPostObj::verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4592-L4605 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4885-L4898 at v20.2.4),
// s3:PutObject on the form's key, then the permissions that the ACL and the
// tags the form sets need (verifyACLAndTags), which radosgw does not check.
func (o *PostObject) VerifyPermission(ctx context.Context, r *Request) error {
	if err := VerifyBucketPermission(ctx, r, policy.S3PutObject, acl.PermFor(policy.S3PutObject)); err != nil {
		return err
	}
	return verifyACLAndTags(ctx, r, namesCannedACL(r.PostForm.CannedACL), o.tags != nil, acl.PermNone)
}

// judgeStored makes, in radosgw's order, the refusals of get_params that need
// what the bucket holds, so that a refused requester learns nothing of it
// (docs/differences.md, "PutObject and CopyObject authorize a request before
// they read what the store holds for it"): of the bucket's default encryption
// (Encryption.DefaultRefusal), of a storage class its placement lacks, and of
// an ACL its ownership setting or its block of public ACLs does not take. It
// sets the object's ACL.
func (o *PostObject) judgeStored(ctx context.Context, r *Request) error {
	if err := o.encryption.DefaultRefusal(); err != nil {
		return err
	}
	if err := checkDestPlacement(r, r.PostForm.StorageClass); err != nil {
		if r.PostForm.StorageClass != "" {
			return fmt.Errorf("%w: %w", ErrInvalidArgument.WithMessage("The storage class you specified is not valid"), err)
		}
		return err
	}
	return o.chooseACL(ctx, r)
}

// chooseACL is create_canned_acl of the form's acl field, "" for none, under
// the bucket's ownership setting (acl.CannedFor), with the message
// get_policy gives any refusal of it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3242-L3251 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3378-L3387 at v20.2.4).
// It refuses a public one under the bucket's block of public ACLs, which
// radosgw stores (docs/differences.md, "A block of public ACLs refuses a public
// ACL on PutObject, CopyObject and CreateMultipartUpload").
func (o *PostObject) chooseACL(ctx context.Context, r *Request) error {
	bucketACL, err := BucketACLFor(ctx, r.BucketRec)
	if err != nil {
		return err
	}
	writer := r.Identity.ACLOwner()
	p, err := acl.CannedFor(writer, bucketACL.Owner, acl.OwnershipOf(r.BucketRec.Attrs), r.PostForm.CannedACL)
	if err != nil {
		code := ErrInvalidArgument
		if errors.Is(err, acl.ErrNotSupported) {
			code = ErrACLsNotSupported
		}
		return fmt.Errorf("%w: %w", code.WithMessage("Bad canned ACLs"), err)
	}
	p = p.ForOwnWrite(writer)
	if blockPublicACLs(r.BucketRec) && p.IsPublic() {
		return fmt.Errorf("%w: a public acl under a block of public acls", ErrAccessDenied)
	}
	o.acl = p
	return nil
}

// Execute is judgeStored, then RGWPostObj::execute for one file
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4612-L4796 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4905-L5139 at v20.2.4):
// the quota for the request's whole length, the request's Content-MD5, which
// is the file's, the refusal of a write that is to be encrypted
// (Encryption.Refusal), the form's checksum (checksumField), and the write of
// the file, at VersionForWrite's instance. The store checks the quota again for
// the file's own length, and the file is held to the policy's bounds as it is
// read (postFile), so that one they refuse is not stored. The tag set is
// stored whenever the form has a tagging field, one of no tags included.
//
// A system user's request is held to no quota here, as radosgw holds it to
// none, but the store's own check has no such exemption until plan task WP-58,
// so one into a bucket whose quota is full is still refused.
func (o *PostObject) Execute(ctx context.Context, r *Request) error {
	if err := o.judgeStored(ctx, r); err != nil {
		return err
	}
	if !r.Identity.System {
		if err := r.Env.Stats.CheckQuota(ctx, r.BucketRec, r.BucketRec.Info.Owner, r.ContentLength, 1); err != nil {
			return err
		}
	}
	sum, err := ContentMD5(r)
	if err != nil {
		return err
	}
	if refusal := o.encryption.Refusal(r, o.Secure); refusal != nil {
		return refusal
	}
	release := r.Env.Zone.Release()
	ck, body, err := ChecksumForPut(ChecksumInput{Field: o.checksumField(r), Body: o.file()}, release)
	if err != nil {
		return err
	}
	attrs := maps.Clone(o.attrs)
	attrs[meta.AttrACL] = encodeAt(o.acl, release)
	if o.tags != nil {
		attrs[tags.Attr] = encodeAt(*o.tags, release)
	}
	o.dropFields(r, attrs, ck)
	key := writeKey(r)
	res, err := r.Env.Objects.PutObject(ctx, r.BucketRec, key, body, PutParams{
		Attrs: attrs, Size: -1, MaxSize: r.ContentLength, StorageClass: r.PostForm.StorageClass, Tag: r.ID, ContentMD5: sum, Checksum: ck,
		Overwrite: overwriteCheck(r),
	})
	if err != nil {
		return err
	}
	o.ETag, o.Mtime, o.Checksum = res.ETag, res.Mtime, res.Checksum
	o.VersionID = ResponseVersionID(r.BucketRec, key.Instance)
	return nil
}

// formResponseFields are the fields the response is made of, which Field still
// gives once Execute has begun to store the file.
var formResponseFields = []string{"success_action_redirect", "success_action_status"}

// dropFields lets go of the form's fields and its file's name, all judged by
// now, but for formResponseFields and what the write keeps, attrs and the
// value ck compares, and says how much that is: the file is stored at the
// client's pace, and each of them can hold as much as the form reader takes.
// What was cut from a field is copied, since a short string keeps the whole
// field it was cut from. The rest of what is kept is short by now: the key, a
// canned ACL's name, a storage class that the zone has and at most ten tags.
func (o *PostObject) dropFields(r *Request, attrs map[string][]byte, ck *ChecksumRequest) {
	var kept postpolicy.Env
	for _, name := range formResponseFields {
		if v, ok := o.Field(name); ok {
			kept.Add(name, strings.Clone(v))
		}
	}
	size := 0
	for _, value := range kept.All() {
		size += len(value)
	}
	for name, value := range attrs {
		size += attrCost + len(name) + len(value)
	}
	if ck != nil && ck.Expected != nil {
		value, _ := ck.Expected()
		size += len(value)
	}
	o.fields, o.form.Fields, o.form.Filename = kept, nil, ""
	o.encryption, r.CryptAttrs = Encryption{}, nil
	r.Object.Name = strings.Clone(r.Object.Name)
	r.PostForm.CannedACL = strings.Clone(r.PostForm.CannedACL)
	r.PostForm.StorageClass = strings.Clone(r.PostForm.StorageClass)
	if o.form.Judged != nil {
		o.form.Judged(size)
	}
}

// attrCost is what an attribute holds beside its bytes: its place in a map
// that may be half empty, and the rounding of its two allocations.
const attrCost = 128

// checksumField is the lookup of a checksum field: the form's, and otherwise
// the request's header, since get_params copies the form's over the headers in
// the environment radosgw reads both from
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3105-L3115 at v20.2.4).
// A form signs for neither (postpolicy.Policy.Check), and either only holds
// the file to a value or stores its checksum. The write keeps the value, which
// is copied for the reason dropFields gives.
func (o *PostObject) checksumField(r *Request) func(name string) (string, bool) {
	return func(name string) (string, bool) {
		if v, ok := o.Field(name); ok {
			return strings.Clone(v), true
		}
		return HeaderValue(r.Header, name)
	}
}

// file is the form's file, held to the policy's bounds.
func (o *PostObject) file() io.Reader {
	return &postFile{form: o.form, minLen: o.minLen, maxLen: o.maxLen}
}

// postFile reads a form's file as RGWPostObj::execute reads it: each read
// that gives data is held to maxLen, so that no more than one read past it is
// taken in, and the end of the file, once the parts after it are read
// (PostForm.Drain), to minLen. An empty file is held to no maximum, a negative
// one included.
type postFile struct {
	form           *PostForm
	minLen, maxLen int64
	n              int64
	// end is the error that ended the file, io.EOF for a file that is whole.
	end error
}

func (f *postFile) Read(p []byte) (int, error) {
	if f.end != nil {
		return 0, f.end
	}
	n, err := f.form.File.Read(p)
	f.n += int64(n)
	switch {
	case n > 0 && f.n > f.maxLen:
		err = fmt.Errorf("%w: a file over the policy's %d bytes", ErrEntityTooLarge, f.maxLen)
	case errors.Is(err, io.EOF):
		err = f.whole()
	}
	f.end = err
	return n, err
}

// whole is io.EOF for a file that ended, or why it is not to be stored.
func (f *postFile) whole() error {
	if err := f.form.Drain(); err != nil {
		return err
	}
	if f.n < f.minLen {
		return fmt.Errorf("%w: a file of %d bytes, under the policy's %d", ErrEntityTooSmall, f.n, f.minLen)
	}
	return io.EOF
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *PostObject) Complete(context.Context, *Request) {}
