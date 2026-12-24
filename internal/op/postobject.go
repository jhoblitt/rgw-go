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

	"github.com/jhoblitt/rgw-go/internal/acl"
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
	// minLen and maxLen are the policy's bounds on the file's length.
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
// white space that the file's name put at its ends.
func (o *PostObject) Field(name string) (string, bool) {
	v, ok := o.fields.Get(name)
	return strings.Trim(v, cSpace), ok
}

// Init loads the bucket, a missing one NoSuchBucket, then reads the form
// (readForm).
func (o *PostObject) Init(ctx context.Context, r *Request) error {
	if err := loadBucket(ctx, r); err != nil {
		return err
	}
	return o.readForm(ctx, r)
}

// readForm is RGWPostObj_ObjStore_S3::get_params, then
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
func (o *PostObject) readForm(ctx context.Context, r *Request) error {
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
	var date string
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
			{"x-amz-date", "Missing aws4 date", &date},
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
	return verifyACLAndTags(ctx, r, namesCannedACL(r.PostForm.CannedACL), o.tags != nil)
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

// Execute answers judgeStored's refusals. It stores nothing yet: a form none
// of them refuses is answered NotImplemented.
func (o *PostObject) Execute(ctx context.Context, r *Request) error {
	if err := o.judgeStored(ctx, r); err != nil {
		return err
	}
	return fmt.Errorf("%w: POST object", ErrNotImplemented)
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *PostObject) Complete(context.Context, *Request) {}
