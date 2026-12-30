package s3

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// The multipart routes are rgw_rest_s3.cc's RGWInitMultipart_ObjStore_S3,
// RGWCompleteMultipart_ObjStore_S3, RGWAbortMultipart_ObjStore_S3,
// RGWListMultipart_ObjStore_S3 and RGWListBucketMultiparts_ObjStore_S3, and
// RGWPutObj_ObjStore_S3 for a PUT naming an upload.

// multipartHandlers is the multipart upload routes over env's options; each
// entry binds to the one scope Dispatch routes its name in. UploadPart and
// UploadPartCopy ride put_obj, which putObject hands to uploadPart.
func multipartHandlers(env *op.Env) map[string]HandlerFunc {
	writes := newObjectWrites(env)
	return map[string]HandlerFunc{
		"init_multipart":         writes.initMultipart,
		"complete_multipart":     completeMultipart,
		"abort_multipart":        abortMultipart,
		"list_multipart":         listParts,
		"list_bucket_multiparts": listMultipartUploads,
	}
}

// initiateMultipartUploadResult is RGWInitMultipart_ObjStore_S3's document
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4045-L4052,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4546-L4553).
type initiateMultipartUploadResult struct {
	XMLName  xml.Name     `xml:"InitiateMultipartUploadResult"`
	Xmlns    string       `xml:"xmlns,attr"`
	Tenant   xmltext.Text `xml:"Tenant,omitempty"`
	Bucket   xmltext.Text `xml:"Bucket"`
	Key      xmltext.Text `xml:"Key"`
	UploadID xmltext.Text `xml:"UploadId"`
}

// initMultipart is init_multipart, CreateMultipartUpload. The storage class
// is x-amz-storage-class, which the op checks against the zone once the
// requester is authorized; the rest of get_params runs through
// initMultipartParams then too, as RGWInitMultipart::execute calls it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6299 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6968 at v20.2.4),
// but for the object-lock headers, which are read first for the policies'
// object-lock keys (r.Lock), their refusal kept for initMultipartParams, and
// a tag header naming a key twice, refused before the requester is authorized
// (repeatedTagKey). The encryption the request asks for, which the op refuses,
// is read first too (askedEncryption): r.CryptAttrs holds what the headers
// name for the policies' encryption keys, and never the bucket's default,
// which get_params fills in only after verify_permission.
// The success is send_response's
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4029-L4055,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4526-L4556):
// 200, the upload's checksum algorithm and type (setUploadChecksum), the
// lifecycle abort headers (setAbortHeaders) and the document, whose length
// radosgw's frontend adds. The checksum fields are the headers'
// (checksumField).
func (wr *objectWrites) initMultipart(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o := &op.InitMultipart{StorageClass: header(r, "X-Amz-Storage-Class"), Secure: secure, ChecksumField: checksumField(r)}
	o.AskedEncryption, r.CryptAttrs = askedEncryption(r, false)
	lock, lerr := objectLockHeaders(r, false)
	if lerr == nil {
		r.Lock = lock.conditions()
	}
	o.Precheck = func(context.Context, *op.InitMultipart) error { return repeatedTagKey(r) }
	o.Params = func(ctx context.Context, o *op.InitMultipart) error {
		return initMultipartParams(ctx, r, o, lock, lerr)
	}
	o.Metadata = func(_ context.Context, o *op.InitMultipart) error {
		attrs, err := requestAttrs(r, wr.generic, false)
		o.Attrs = attrs
		return err
	}
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	setUploadChecksum(w.Header(), o.Upload.Checksum)
	setAbortHeaders(w.Header(), r, o.Upload.Initiated)
	WriteXML(w, r, http.StatusOK, initiateMultipartUploadResult{
		Xmlns: xmlnsS3, Tenant: xmltext.Text(r.Tenant), Bucket: xmltext.Text(r.Bucket),
		Key: xmltext.Text(r.Object.Name), UploadID: xmltext.Text(o.UploadID),
	})
	return nil
}

// initMultipartParams is RGWInitMultipart_ObjStore_S3::get_params
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3969-L4027,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4450-L4524)
// and the reads RGWInitMultipart::execute makes after it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6293-L6343 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6963-L7019 at v20.2.4),
// in their order, once the op has made get_encryption_defaults' refusals
// (op.EncryptionDefaults): the ACL, create_s3_policy's for the requester, its
// bucket-owner grants naming the bucket's ACL owner;
// x-amz-tagging, refused as requestTags refuses it; the object-lock headers'
// retention and legal hold, lock or the refusal lerr, as objectLockHeaders
// read them before the op ran, so that r.Lock gave the policies' object-lock
// keys to its check, refused on a bucket without object lock (objectLock) and
// otherwise the upload's, which its completion writes as the object's. The
// attrs are the op's Metadata, the headers' alone, as no map_qs_metadata runs.
func initMultipartParams(ctx context.Context, r *op.Request, o *op.InitMultipart, lock requestLock, lerr error) error {
	p, aclErr := newObjectACL(ctx, r)
	if aclErr != nil {
		return aclErr
	}
	o.ACL = p
	if v, ok := op.HeaderValue(r.Header, "X-Amz-Tagging"); ok {
		set, terr := requestTags(v)
		if terr != nil {
			return terr
		}
		o.Tags = &set
	}
	if lerr != nil {
		return lerr
	}
	if err := objectLock(r); err != nil {
		return err
	}
	o.Retention, o.LegalHold = lock.retention, lock.legalHold
	return nil
}

// repeatedTagKey refuses, InvalidArgument as requestTags refuses it, an
// x-amz-tagging header that parses as a tag set naming a key twice, so that no
// check of the request reads one value of the key's s3:RequestObjectTag key.
// One that does not parse adds no tag key, and initMultipartParams refuses it
// once the requester is authorized, as radosgw does.
func repeatedTagKey(r *op.Request) error {
	v, ok := op.HeaderValue(r.Header, "X-Amz-Tagging")
	if !ok {
		return nil
	}
	if set, err := tags.ParseHeader(v, tags.MaxObjectTags); err == nil && set.CheckUniqueKeys() != nil {
		return op.ErrInvalidArgument
	}
	return nil
}

// copyPartResult is send_response's document for a part copied from a
// source
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2761-L2770,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2931-L2940).
type copyPartResult struct {
	XMLName      xml.Name     `xml:"CopyPartResult"`
	Xmlns        string       `xml:"xmlns,attr"`
	LastModified xmltext.Text `xml:"LastModified"`
	ETag         xmltext.Text `xml:"ETag"`
	// Checksum is written as its Checksum<ALG> element (copyPartChecksum).
	Checksum *checksumElement `xml:"Checksum"`
}

// uploadPart serves put_obj requests carrying uploadId: UploadPart and
// UploadPartCopy. putObject calls it before anything else. The storage class
// is its header's; the copy source is x-amz-copy-source as
// RGWPutObj::init_processing reads it (partCopySource), and the header makes the
// part a copy whatever its value, so that one sent empty is refused, as Ceph's
// main refuses it
// (https://github.com/ceph/ceph/blob/ae5b0216e4d5bb62b87b2e76333f75fe9ec8774d/src/rgw/rgw_op.cc#L4531-L4543),
// where v19.2.7 and v20.2.4 store the request's body (docs/differences.md);
// x-amz-copy-source-range is as sent; the four x-amz-copy-source-if-*
// conditions are their headers' last values, nil when absent. The part of
// get_params that reads the request alone runs through uploadPartParams
// before the permission check, as init_processing calls get_params; the
// rest, and the checks radosgw makes in execute, run through
// uploadPartChecks once the requester is authorized, so that a refused
// requester learns nothing the store holds (docs/differences.md). The SSE-C
// headers and the transport are what rgw_s3_prepare_decrypt reads of a part
// of an encrypted upload and, with the copy-source SSE-C headers, of an
// encrypted copy source, the algorithms as sent (headerPtr), as beast files
// a header sent with no value as present; the op refuses both, and a request
// carrying a value in any SSE-C header does not reach that check, as
// uploadPartParams refuses it first, where one sent empty does, and is
// refused after it for an upload without a crypt mode.
//
// The success is send_response's
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2730-L2782,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2891-L2952),
// whose status rgw_s3_success_create_obj_status names for both forms: for a
// part with a body the ETag, the Content-Length of 0 with Accept-Ranges that
// dump_content_length sends, the part's checksum (setChecksumHeaders) and
// Rgwx-Mtime for a system request; for a copied part CopyPartResult, its
// LastModified the mtime's whole seconds with a literal .000Z, as strftime's
// "%Y-%m-%dT%T.000Z" writes it, the part's checksum after its ETag
// (copyPartChecksum), and its length the frontend's. A part with a body
// reads its checksum request from the headers (checksumField).
func (wr *objectWrites) uploadPart(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o := &op.UploadPart{
		UploadID: r.Query.Get("uploadId"), Body: r.Body, Size: r.ContentLength,
		StorageClass: header(r, "X-Amz-Storage-Class"), ChecksumField: checksumField(r),
		SSECAlgorithm: headerPtr(r, "x-amz-server-side-encryption-customer-algorithm"),
		SSECKey:       header(r, "x-amz-server-side-encryption-customer-key"),
		SSECKeyMD5:    header(r, "x-amz-server-side-encryption-customer-key-MD5"),
		Secure:        secure(r),
	}
	if v, sent := op.HeaderValue(r.Header, "X-Amz-Copy-Source"); sent {
		tenant, bucket, key, ok := partCopySource(v, r.Identity.Tenant)
		if ok {
			o.CopySource, o.SrcTenant, o.SrcBucket, o.SrcKey, o.Body = true, tenant, bucket, key, nil
			o.Range = headerPtr(r, "X-Amz-Copy-Source-Range")
			o.IfMatch = headerPtr(r, "X-Amz-Copy-Source-If-Match")
			o.IfNoneMatch = headerPtr(r, "X-Amz-Copy-Source-If-None-Match")
			o.IfModifiedSince = headerPtr(r, "X-Amz-Copy-Source-If-Modified-Since")
			o.IfUnmodifiedSince = headerPtr(r, "X-Amz-Copy-Source-If-Unmodified-Since")
			o.CopySourceSSECAlgorithm = headerPtr(r, "x-amz-copy-source-server-side-encryption-customer-algorithm")
			o.CopySourceSSECKey = header(r, "x-amz-copy-source-server-side-encryption-customer-key")
			o.CopySourceSSECKeyMD5 = header(r, "x-amz-copy-source-server-side-encryption-customer-key-MD5")
		} else {
			o.SourceErr = op.ErrInvalidArgument
		}
	}
	var (
		set  *tags.Set
		lock requestLock
	)
	o.Params = func(_ context.Context, o *op.UploadPart) error {
		var err error
		set, lock, err = uploadPartParams(r, o)
		return err
	}
	o.Authorized = func(ctx context.Context, o *op.UploadPart) error { return wr.uploadPartChecks(ctx, r, o, set, lock) }
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	status := successStatus(r)
	if o.CopySource {
		WriteXML(w, r, status, copyPartResult{
			Xmlns: xmlnsS3, LastModified: xmltext.Text(o.Mtime.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05") + ".000Z"),
			ETag: quotedETag(o.ETag), Checksum: copyPartChecksum(o.Checksum),
		})
		return nil
	}
	SetCommonHeaders(w, r)
	h := w.Header()
	SetHeader(h, "ETag", `"`+o.ETag+`"`)
	SetContentLength(h, 0)
	setChecksumHeaders(h, o.Checksum)
	setSystemMtime(h, r, o.Mtime)
	w.WriteHeader(status)
	return nil
}

// partEncryption reads the encryption the request names into o, and refuses
// names that do not go together and a customer's key. The rest of what they ask
// for is the op's to refuse, as only a part of an upload without a crypt mode
// is refused for it.
//
// r.CryptAttrs, which the policies' encryption keys come from, holds what the
// request sends and not what the bucket's default fills, where radosgw's
// get_params fills it for a part too
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2620,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2773). A
// part takes nothing from the default (op.Encryption.PartRefusal), so with the
// default's algorithm in the keys a policy that denies a write without one
// would let a part through to be stored in the clear (docs/differences.md, "A
// part's encryption condition keys leave out the bucket's default encryption").
func partEncryption(r *op.Request, o *op.UploadPart) error {
	asked, sent := askedEncryption(r, true)
	r.CryptAttrs = sent
	if len(asked) == 0 {
		return nil
	}
	enc, err := op.EncryptionDefaults(r, asked)
	if err != nil {
		return err
	}
	if refusal := enc.RequestRefusal(); errors.Is(refusal, op.ErrNotImplemented) {
		return refusal
	}
	o.Encryption = &enc
	return nil
}

// uploadPartParams is the part of RGWPutObj_ObjStore_S3::get_params for a
// part
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2597-L2704,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2758-L2865)
// that reads the request alone, in its order, with the refusal
// putObjectParams makes beside it: a body without a Content-Length that is
// not chunked is MissingContentLength; encryption names that do not go
// together are refused, and so is a customer's key (partEncryption); an ACL
// header is refused, whatever its value (refuseACLHeaders); x-amz-tagging,
// refused as requestTags refuses it, whose tags it returns; the object-lock
// headers' retention and legal hold (objectLockHeaders), which it returns; and
// partNumber (partNumberArg), which refuses an empty or absent one beside an
// upload id, and is InvalidArgument below 1 or above
// rgw_multipart_part_upload_limit, whose default is Amazon S3's 10,000.
// radosgw stores any int through v19.2.7 and v20.2.4, and no completion or
// abort of its retires what it stored below 1 (docs/differences.md, "A part is
// numbered from 1 to rgw_multipart_part_upload_limit").
func uploadPartParams(r *op.Request, o *op.UploadPart) (*tags.Set, requestLock, error) {
	if r.ContentLength == 0 && r.Header.Get("Content-Length") == "" {
		return nil, requestLock{}, op.ErrMissingContentLength
	}
	if err := partEncryption(r, o); err != nil {
		return nil, requestLock{}, err
	}
	if err := refuseACLHeaders(r.Header); err != nil {
		return nil, requestLock{}, err
	}
	var set *tags.Set
	if v, ok := op.HeaderValue(r.Header, "X-Amz-Tagging"); ok {
		s, err := requestTags(v)
		if err != nil {
			return nil, requestLock{}, err
		}
		set = &s
	}
	lock, err := objectLockHeaders(r, false)
	if err != nil {
		return nil, requestLock{}, err
	}
	n, err := partNumberArg(r)
	if err != nil {
		return nil, requestLock{}, err
	}
	if limit := op.PartUploadLimit(r); n < 1 || int64(n) > limit {
		return nil, requestLock{}, fmt.Errorf("%w: part number %d is not from 1 to %d", op.ErrInvalidArgument, n, limit)
	}
	o.PartNumber = n
	return set, lock, nil
}

// errHeaderNotValidHere is Amazon S3's answer to a header an operation does
// not take, as it answered an UploadPart that sent x-amz-acl
// (https://github.com/aws/aws-cli/issues/1674#issuecomment-163717329).
var errHeaderNotValidHere = op.ErrInvalidArgument.WithMessage("The specified header is not valid in this context")

// refuseACLHeaders refuses a part that sends x-amz-acl or a header whose name
// starts with x-amz-grant, whatever its value, an empty one included. Amazon
// S3's UploadPart and UploadPartCopy take neither, where radosgw stores the
// ACL they name on the part's head and judges the part's s3:PutObject check
// by them (docs/differences.md, "UploadPart and UploadPartCopy take no ACL
// header").
func refuseACLHeaders(h http.Header) error {
	if _, sent := op.HeaderValue(h, "X-Amz-Acl"); sent || op.HasGrantHeader(h) {
		return errHeaderNotValidHere
	}
	return nil
}

// uploadPartChecks is the rest of get_params and what RGWPutObj::execute
// makes of a part's request
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4142-L4531 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4351-L4799 at v20.2.4),
// once the requester is authorized: the ACL, the one create_s3_policy builds
// for a request without an ACL header, which uploadPartParams has refused; a
// retention or a legal hold on a bucket without
// object lock, refused (objectLock); a Content-MD5 that ceph_unarmor does
// not decode to 16 bytes, InvalidDigest
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4184-L4198,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4393-L4407);
// then the attrs, requestAttrs' with the query's x-amz-meta-* included
// where the route reads them (op.AuthRoute.ReadsQueryMeta), as
// map_qs_metadata adds them for put_obj on every route, the tag set, as
// encode_obj_tags_attr stores it on the part's head
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L4531,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4799), and
// lock's retention and legal hold, which RGWPutObj::execute stores there too
// (requestLock.addAttrs).
// radosgw builds the ACL and checks the object lock in get_params, before
// verify_permission, and the attrs once the part is stored
// (docs/differences.md).
func (wr *objectWrites) uploadPartChecks(ctx context.Context, r *op.Request, o *op.UploadPart, set *tags.Set, lock requestLock) error {
	p, aclErr := newObjectACL(ctx, r)
	if aclErr != nil {
		return aclErr
	}
	o.ACL = p
	if err := objectLock(r); err != nil {
		return err
	}
	sum, err := op.ContentMD5(r)
	if err != nil {
		return err
	}
	o.ContentMD5 = sum
	attrs, err := requestAttrs(r, wr.generic, true)
	if err != nil {
		return err
	}
	if set != nil && set.Len() > 0 {
		e := denc.NewEncoder()
		set.Encode(e, r.Env.Zone.Release())
		attrs[tags.Attr] = e.Bytes()
	}
	lock.addAttrs(attrs)
	o.Attrs = attrs
	return nil
}

// partCopySource is RGWPutObj::init_processing's read of x-amz-copy-source
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L3807-L3851 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4016-L4060 at v20.2.4),
// which differs from parse_copy_location's: the whole value is url-decoded
// first, less one leading "/", then split at its first "/", and the key is
// cut at its first "?versionId=", whatever follows being the version; a "?"
// that starts nothing else stays in the key. The bucket is "tenant:name"
// split at its first colon, or in defaultTenant. It is false for a value
// with no "/", an empty one and one with a malformed escape, which decodes to
// nothing, among them; for a key that is empty; and for a tenant with no
// bucket after it.
func partCopySource(v, defaultTenant string) (tenant, bucket string, key meta.ObjKey, ok bool) {
	src := strings.TrimPrefix(rgwtext.URLDecode(v, false), "/")
	bucket, name, found := strings.Cut(src, "/")
	if !found {
		return "", "", meta.ObjKey{}, false
	}
	name, instance, _ := strings.Cut(name, "?versionId=")
	if name == "" {
		return "", "", meta.ObjKey{}, false
	}
	tenant = defaultTenant
	if t, b, found := strings.Cut(bucket, ":"); found {
		if b == "" {
			return "", "", meta.ObjKey{}, false
		}
		tenant, bucket = t, b
	}
	return tenant, bucket, meta.ObjKey{Name: name, Instance: instance}, true
}

// completeMultipartUploadResult is RGWCompleteMultipart_ObjStore_S3's
// document
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4084-L4106,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4614-L4642):
// Location first, as dump_format writes it, then the tenant of a
// tenanted bucket, and after the ETag the checksum completeChecksum gives.
type completeMultipartUploadResult struct {
	XMLName  xml.Name     `xml:"CompleteMultipartUploadResult"`
	Xmlns    string       `xml:"xmlns,attr"`
	Location xmltext.Text `xml:"Location"`
	Tenant   xmltext.Text `xml:"Tenant,omitempty"`
	Bucket   xmltext.Text `xml:"Bucket"`
	Key      xmltext.Text `xml:"Key"`
	ETag     xmltext.Text `xml:"ETag"`
	// Checksum is written as its Checksum<ALG> element.
	Checksum     *checksumElement `xml:"Checksum"`
	ChecksumType xmltext.Text     `xml:"ChecksumType,omitempty"`
}

// completeMultipart is complete_multipart, CompleteMultipartUpload. The op
// reads uploadId and, once the requester is authorized, the body; If-Match
// and If-None-Match are their headers' last values, nil when absent, which
// v20.2.4 reads
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4572-L4573)
// and rgw-go applies on both releases (docs/differences.md). The success is
// send_response's
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4076-L4108,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4604-L4644):
// 200, x-amz-version-id (setVersionHeaders), x-amz-expiration, which radosgw
// does not send (setStoredExpiration), the encryption headers the
// op's decision gathered (setCryptEcho), which an error after the decision
// carries too, and the document, whose length radosgw's frontend adds, the
// ETag in the quotes dump_format adds and the checksum after it
// (completeChecksum). The value a completion supplies is read from the
// headers (checksumField); the SSE-C headers, the algorithm's nil when it
// is not sent, whether any header of their prefix is sent (sendsSSEC), and
// the transport are what the op's decision reads. A request that asks for
// encryption, by a header or by the query, which radosgw's get_params files
// beside the headers
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4101 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4575 at v20.2.4),
// is refused once the requester is authorized and before the op reads the
// body or the upload (op.CompleteMultipart.AskedEncryption): radosgw's
// environment for the policy holds a header's key, so a value passes a Null
// condition, and rgw-go encrypts nothing. A header sent empty
// that emptyMessage covers is refused once the decision has passed, for the
// same key (op.CompleteMultipart.EmptyEncryption); the query's empty
// parameters are not, as that environment is built before get_params files
// them (docs/differences.md).
func completeMultipart(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o := &op.CompleteMultipart{
		UploadID: r.Query.Get("uploadId"), IfMatch: headerPtr(r, "If-Match"), IfNoneMatch: headerPtr(r, "If-None-Match"),
		ChecksumField:   checksumField(r),
		SSECAlgorithm:   headerPtr(r, "x-amz-server-side-encryption-customer-algorithm"),
		SSECKey:         header(r, "x-amz-server-side-encryption-customer-key"),
		SSECKeyMD5:      header(r, "x-amz-server-side-encryption-customer-key-MD5"),
		SSECSent:        sendsSSEC(r),
		Secure:          secure(r),
		AskedEncryption: cryptRequestOf(r, true).askedRefusal(),
		EmptyEncryption: cryptRequestOf(r, false).emptyRefusal(),
	}
	err := op.Run(ctx, o, r)
	setCryptEcho(w.Header(), o.Echo)
	if err != nil {
		return err
	}
	setVersionHeaders(w.Header(), o.VersionID, "")
	setStoredExpiration(w.Header(), r, o.Tags, o.Mtime, o.OrigSize)
	doc := completeMultipartUploadResult{
		Xmlns: xmlnsS3, Location: xmltext.Text(completeLocation(r)), Tenant: xmltext.Text(r.Tenant),
		Bucket: xmltext.Text(r.Bucket), Key: xmltext.Text(r.Object.Name), ETag: quotedETag(o.ETag),
	}
	doc.Checksum, doc.ChecksumType = completeChecksum(r, o.Checksum, len(o.Parts))
	WriteXML(w, r, http.StatusOK, doc)
	return nil
}

// sseCEnvPrefix is the environment name prefix v20.2.5's verify_encryption
// asks exists_prefix for
// (https://github.com/ceph/ceph/blob/v20.2.5/src/rgw/rgw_rest_s3.cc#L4627-L4629 at v20.2.5).
const sseCEnvPrefix = "HTTP_X_AMZ_SERVER_SIDE_ENCRYPTION_CUSTOMER_"

// sendsSSEC reports whether the request sends a header beast files under a
// name starting sseCEnvPrefix (envName), whatever its value, as
// RGWEnv::exists_prefix tests the names it holds
// (https://github.com/ceph/ceph/blob/v20.2.5/src/rgw/rgw_env.cc#L128-L138 at v20.2.5).
func sendsSSEC(r *op.Request) bool {
	for name := range r.Header {
		if strings.HasPrefix(envName(name), sseCEnvPrefix) {
			return true
		}
	}
	return false
}

// setCryptEcho is the crypt_http_responses send_response echoes
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4610-L4611 at v20.2.4),
// under radosgw's names:
//   - for an SSE-C key the op checked, the algorithm, AES256, and the key
//     MD5 as the request sent it. It passed fromBase64, which takes only
//     base64 bytes and white space, and net/http refuses a request header
//     holding a control byte other than a tab, so it cannot split the
//     response;
//   - x-amz-server-side-encryption, and an SSE-KMS upload's key id as
//     stored, its control bytes as spaces as SetHeader writes every stored
//     value, where radosgw sends it as it is (docs/differences.md).
func setCryptEcho(h http.Header, e op.CryptEcho) {
	if e.SSECKeyMD5 != "" {
		SetHeader(h, "x-amz-server-side-encryption-customer-algorithm", "AES256")
		SetHeader(h, "x-amz-server-side-encryption-customer-key-MD5", e.SSECKeyMD5)
	}
	if e.SSE != "" {
		SetHeader(h, "x-amz-server-side-encryption", e.SSE)
	}
	if e.KMSKeyID != "" {
		SetHeader(h, "x-amz-server-side-encryption-aws-kms-key-id", e.KMSKeyID)
	}
}

// domainURI is compute_domain_uri
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.h#L805-L818 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.h#L817-L830 at v20.2.4),
// what a Location in a document starts with: s->info.domain when that is not
// empty, with no scheme:
// RGWREST::preprocess sets it to the configured name the Host matched, as
// cut from the Host, and otherwise to rgw_dns_name as configured, a list of
// names included
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L2163-L2165
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L2178-L2180 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2180-L2182
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L2200-L2202 at v20.2.4).
// Otherwise it is the scheme rgw_transport_is_secure names and HTTP_HOST,
// beast setting no SERVER_NAME, or "<HTTP_HOST>" for a request that sent no
// Host (docs/ceph-upstream-bugs.md, "radosgw's CompleteMultipartUpload
// Location has no scheme under a configured domain").
func domainURI(r *op.Request) string {
	base := r.Domain
	if base == "" && r.Env.Conf != nil {
		base, _ = r.Env.Conf.String("rgw_dns_name") //nolint:errcheck // an option that cannot be read is radosgw's empty default
	}
	if base != "" {
		return base
	}
	host := "<HTTP_HOST>"
	if r.HTTPHost != nil {
		host = *r.HTTPHost
	}
	if secure(r) {
		return "https://" + host
	}
	return "http://" + host
}

// completeLocation is RGWCompleteMultipart_ObjStore_S3::send_response's
// Location
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4086-L4101,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4616-L4631):
// domainURI, then "/<bucket>/<key>", or "/<tenant>:<bucket>/<key>" for a
// tenanted bucket, each name up to its first NUL as "%s" reads it and the key
// not url-encoded.
func completeLocation(r *op.Request) string {
	base := domainURI(r)
	bucket, key := rgwtext.CString(r.Bucket), rgwtext.CString(r.Object.Name)
	if r.Tenant != "" {
		return base + "/" + rgwtext.CString(r.Tenant) + ":" + bucket + "/" + key
	}
	return base + "/" + bucket + "/" + key
}

// abortMultipart is abort_multipart, AbortMultipartUpload: 204 with no body
// (RGWAbortMultipart_ObjStore_S3::send_response,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4110-L4119,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4646-L4655).
func abortMultipart(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	if err := op.Run(ctx, &op.AbortMultipart{UploadID: r.Query.Get("uploadId")}, r); err != nil {
		return err
	}
	writeEmpty(w, r, http.StatusNoContent)
	return nil
}

// multipartOwner is dump_owner's section
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L506-L517 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L511-L522 at v20.2.4):
// the ID, and the display name when it is not empty.
type multipartOwner struct {
	ID          xmltext.Text `xml:"ID"`
	DisplayName xmltext.Text `xml:"DisplayName,omitempty"`
}

// listPartsPart is one Part section of ListPartsResult.
type listPartsPart struct {
	LastModified xmltext.Text `xml:"LastModified"`
	PartNumber   int          `xml:"PartNumber"`
	ETag         xmltext.Text `xml:"ETag"`
	Size         uint64       `xml:"Size"`
	// Checksum is written as its Checksum<ALG> element (partChecksum).
	Checksum *checksumElement `xml:"Checksum"`
}

// listPartsResult is RGWListMultipart_ObjStore_S3's document
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4130-L4168,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4666-L4716),
// without the Initiator radosgw never writes. ChecksumType follows
// ChecksumAlgorithm, after the Owner, where Tentacle's radosgw writes
// ChecksumAlgorithm alone (listPartsChecksum).
type listPartsResult struct {
	XMLName              xml.Name        `xml:"ListPartsResult"`
	Xmlns                string          `xml:"xmlns,attr"`
	Tenant               xmltext.Text    `xml:"Tenant,omitempty"`
	Bucket               xmltext.Text    `xml:"Bucket"`
	Key                  xmltext.Text    `xml:"Key"`
	UploadID             xmltext.Text    `xml:"UploadId"`
	StorageClass         xmltext.Text    `xml:"StorageClass"`
	PartNumberMarker     int             `xml:"PartNumberMarker"`
	NextPartNumberMarker int             `xml:"NextPartNumberMarker"`
	MaxParts             int             `xml:"MaxParts"`
	IsTruncated          bool            `xml:"IsTruncated"`
	Owner                multipartOwner  `xml:"Owner"`
	ChecksumAlgorithm    xmltext.Text    `xml:"ChecksumAlgorithm,omitempty"`
	ChecksumType         xmltext.Text    `xml:"ChecksumType,omitempty"`
	Parts                []listPartsPart `xml:"Part"`
}

// listParts is list_multipart, ListParts, GET and HEAD alike. Its parameters
// are RGWListMultipart_ObjStore::get_params'
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1597-L1622 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1602-L1627 at v20.2.4),
// which RGWListMultipart::execute reads once the requester is authorized:
// part-number-marker through strict_strtol, a refusal InvalidArgument and a
// negative number taken; max-parts through parse_value_and_bound under
// rgw_max_listing_results, 1000 when empty. It also hands the op the SSE-C
// headers and whether the transport is secure, which radosgw's ListParts
// does not read, and which decide whether an SSE-C upload's checksums are
// shown (op.ListParts). The document is framed as
// send_response frames it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4121-L4171,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4657-L4719),
// chunked after end_header with the whole document in its one closing flush.
// It adds x-amz-abort-date and x-amz-abort-rule-id, which radosgw sends only
// on CreateMultipartUpload (setAbortHeaders), for the upload's initiation,
// which the op reads for a bucket whose lifecycle aborts uploads of the key
// (op.ListParts). NextPartNumberMarker is the highest part number listed, 0
// when none is; LastModified is rgw_to_iso8601's milliseconds on Squid and
// whole seconds on Tentacle (dump_time_exact_seconds,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4704).
func listParts(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o := &op.ListParts{
		UploadID:      r.Query.Get("uploadId"),
		SSECAlgorithm: header(r, "x-amz-server-side-encryption-customer-algorithm"),
		SSECKey:       header(r, "x-amz-server-side-encryption-customer-key"),
		SSECKeyMD5:    header(r, "x-amz-server-side-encryption-customer-key-MD5"),
		Secure:        secure(r),
	}
	var perr error
	if v := r.Query.Get("part-number-marker"); v != "" {
		var err error
		if o.Marker, err = parseInt(rgwtext.CString(v)); err != nil {
			perr = fmt.Errorf("%w: part-number-marker %q: %w", op.ErrInvalidArgument, v, err)
		}
	}
	if perr == nil {
		o.MaxParts, perr = op.ParseValueAndBound(r.Query.Get("max-parts"), 0, op.MaxListingResults(r), defaultMaxParts)
	}
	if err := op.Run(ctx, deferredParams{Op: o, err: perr}, r); err != nil {
		return err
	}
	tentacle := r.Env.Zone.Release() >= denc.Tentacle
	doc := listPartsResult{
		Xmlns: xmlnsS3, Tenant: xmltext.Text(r.Tenant), Bucket: xmltext.Text(r.Bucket), Key: xmltext.Text(r.Object.Name),
		UploadID: xmltext.Text(o.UploadID), StorageClass: xmltext.Text(o.StorageClass),
		PartNumberMarker: o.Marker, MaxParts: o.MaxParts, IsTruncated: o.Result.Truncated,
		Owner: multipartOwner{ID: xmltext.Text(o.Owner.ID.String()), DisplayName: xmltext.Text(o.Owner.DisplayName)},
	}
	doc.ChecksumAlgorithm, doc.ChecksumType = listPartsChecksum(o)
	for _, p := range o.Result.Parts {
		mtime := p.Mtime
		if tentacle {
			mtime = mtime.Truncate(time.Second)
		}
		doc.NextPartNumberMarker = max(doc.NextPartNumberMarker, p.Number)
		doc.Parts = append(doc.Parts, listPartsPart{
			LastModified: xmltext.Text(ISO8601(mtime)), PartNumber: p.Number, ETag: quotedETag(p.ETag), Size: p.Size,
			Checksum: partChecksum(p.Checksum),
		})
	}
	if !o.Initiated.IsZero() {
		setAbortHeaders(w.Header(), r, o.Initiated)
	}
	writeChunkedXML(ctx, w, r, doc)
	return nil
}

// defaultMaxParts is RGWListMultipart's max_parts before get_params reads
// max-parts
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.h#L1924 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2103 at v20.2.4),
// and defaultMaxUploads RGWListBucketMultiparts_ObjStore_S3's default_max
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.h#L505 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.h#L529 at v20.2.4).
const (
	defaultMaxParts   = 1000
	defaultMaxUploads = 1000
)

// multipartUpload is one Upload section of ListMultipartUploadsResult
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4209-L4217,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4757-L4765):
// the initiator twice, as Initiator and as Owner, and STANDARD whatever
// the upload's class.
type multipartUpload struct {
	Key          xmltext.Text   `xml:"Key"`
	UploadID     xmltext.Text   `xml:"UploadId"`
	Initiator    multipartOwner `xml:"Initiator"`
	Owner        multipartOwner `xml:"Owner"`
	StorageClass xmltext.Text   `xml:"StorageClass"`
	Initiated    xmltext.Text   `xml:"Initiated"`
}

// multipartPrefixes is the one CommonPrefixes section that holds every
// prefix
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4219-L4225,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4767-L4773).
type multipartPrefixes struct {
	Prefix []xmltext.Text `xml:"Prefix"`
}

// listMultipartUploadsResult is RGWListBucketMultiparts_ObjStore_S3's
// document
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4186-L4227,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4734-L4775):
// the markers, Prefix and Delimiter only when not empty. EncodingType, which
// radosgw never writes, comes first, where its other listings put it.
type listMultipartUploadsResult struct {
	XMLName            xml.Name           `xml:"ListMultipartUploadsResult"`
	Xmlns              string             `xml:"xmlns,attr"`
	EncodingType       xmltext.Text       `xml:"EncodingType,omitempty"`
	Tenant             xmltext.Text       `xml:"Tenant,omitempty"`
	Bucket             xmltext.Text       `xml:"Bucket"`
	Prefix             xmltext.Text       `xml:"Prefix,omitempty"`
	KeyMarker          xmltext.Text       `xml:"KeyMarker,omitempty"`
	UploadIDMarker     xmltext.Text       `xml:"UploadIdMarker,omitempty"`
	NextKeyMarker      xmltext.Text       `xml:"NextKeyMarker,omitempty"`
	NextUploadIDMarker xmltext.Text       `xml:"NextUploadIdMarker,omitempty"`
	MaxUploads         int                `xml:"MaxUploads"`
	Delimiter          xmltext.Text       `xml:"Delimiter,omitempty"`
	IsTruncated        bool               `xml:"IsTruncated"`
	Uploads            []multipartUpload  `xml:"Upload"`
	CommonPrefixes     *multipartPrefixes `xml:"CommonPrefixes"`
}

// listMultipartUploads is list_bucket_multiparts, ListMultipartUploads, GET
// and HEAD alike. Its parameters are RGWListBucketMultiparts_ObjStore::get_params'
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1624-L1660 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1629-L1665 at v20.2.4),
// which RGWListBucketMultiparts::execute reads once the requester is authorized:
// delimiter and prefix; max-uploads through parse_value_and_bound under
// rgw_max_listing_results, 1000 when empty; encoding-type, present and not "url"
// in any case InvalidArgument with radosgw's message; and the markers, the upload
// id marker kept only beside a key marker, as RGWMPObj takes the two. The document
// is framed as send_response frames it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4173-L4229,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4721-L4777);
// under encoding-type=url each upload's key and each common prefix is url_encode'd
// keeping the slash. Prefix, KeyMarker, NextKeyMarker and Delimiter are too, as
// S3 encodes them where radosgw writes them as sent, and EncodingType is written
// (docs/differences.md, "ListObjects, ListObjectsV2 and ListMultipartUploads
// URL-encode the elements S3 encodes"); the upload id markers never are.
// Initiated is rgw_to_iso8601's milliseconds on both releases.
func listMultipartUploads(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	q := r.Query
	o := &op.ListMultipartUploads{Prefix: q.Get("prefix"), Delimiter: q.Get("delimiter")}
	var perr error
	o.MaxUploads, perr = op.ParseValueAndBound(q.Get("max-uploads"), 0, op.MaxListingResults(r), defaultMaxUploads)
	if v, ok := arg(q, "encoding-type"); perr == nil && ok {
		if strings.EqualFold(rgwtext.CString(v), "url") {
			o.EncodingURL = true
		} else {
			perr = op.ErrInvalidArgument.WithMessage("Invalid Encoding Method specified in Request")
		}
	}
	if o.KeyMarker = q.Get("key-marker"); o.KeyMarker != "" {
		o.UploadIDMarker = q.Get("upload-id-marker")
	}
	if err := op.Run(ctx, deferredParams{Op: o, err: perr}, r); err != nil {
		return err
	}
	res := o.Result
	urlsafe := func(s string) xmltext.Text {
		if o.EncodingURL {
			return xmltext.Text(urlEncodeKey(s))
		}
		return xmltext.Text(s)
	}
	doc := listMultipartUploadsResult{
		Xmlns: xmlnsS3, Tenant: xmltext.Text(r.Tenant), Bucket: xmltext.Text(r.Bucket), Prefix: urlsafe(o.Prefix),
		KeyMarker: urlsafe(o.KeyMarker), UploadIDMarker: xmltext.Text(o.UploadIDMarker),
		NextKeyMarker: urlsafe(res.NextKeyMarker), NextUploadIDMarker: xmltext.Text(res.NextUploadIDMarker),
		MaxUploads: o.MaxUploads, Delimiter: urlsafe(o.Delimiter), IsTruncated: res.Truncated,
	}
	if o.EncodingURL {
		doc.EncodingType = "url"
	}
	for i := range res.Uploads {
		up := &res.Uploads[i]
		owner := multipartOwner{ID: xmltext.Text(up.Owner.String()), DisplayName: xmltext.Text(up.OwnerName)}
		doc.Uploads = append(doc.Uploads, multipartUpload{
			Key: urlsafe(up.Key.Name), UploadID: xmltext.Text(up.ID), Initiator: owner, Owner: owner,
			StorageClass: meta.StorageClassStandard, Initiated: xmltext.Text(ISO8601(up.Initiated)),
		})
	}
	if len(res.CommonPrefixes) > 0 {
		doc.CommonPrefixes = &multipartPrefixes{}
		for _, p := range res.CommonPrefixes {
			doc.CommonPrefixes.Prefix = append(doc.CommonPrefixes.Prefix, urlsafe(p))
		}
	}
	writeChunkedXML(ctx, w, r, doc)
	return nil
}

// urlEncodeKey is op.URLEncode(s, false): url_encode(val, encode_slash=false),
// dump_urlsafe's form for ListMultipartUploads' Key and its common prefixes
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4210 and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4222,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4758 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L4770, pass
// encode_slash=false).
func urlEncodeKey(s string) string { return op.URLEncode(s, false) }
