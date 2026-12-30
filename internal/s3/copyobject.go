package s3

import (
	"context"
	"log/slog"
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

// copyObject is copy_obj (RGWCopyObj_ObjStore_S3, get_params
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3478-L3551,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3758-L3831;
// send_partial_response and send_response
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L3566-L3603,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3846-L3886).
// The source is x-amz-copy-source as parse_copy_location and postauth_init
// read it; the four x-amz-copy-source-if-* conditions are their headers'
// last values, nil when absent; the part of get_params that reads the
// request alone runs through copyObjectParams once the destination bucket is
// loaded, and the checks of stored state through copyObjectChecks once the
// destination and the source allow the request, so that a refused requester
// learns nothing the store holds (docs/differences.md).
//
// The success is framed as radosgw frames it, with the two version headers
// radosgw does not send (setVersionHeaders) and x-amz-expiration, which it
// does not send either (setStoredExpiration): send_partial_response(0)
// sends the common headers and application/xml without a length, so that
// net/http frames the body chunked, then the XML declaration and the
// CopyObjectResult open tag, flushed; send_response then sends LastModified,
// the ETag in the quotes dump_format adds, escaped, and the close tag,
// flushed. LastModified is rgw_to_iso8601's milliseconds on Squid and whole
// seconds on Tentacle (dump_time_exact_seconds,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3879). A
// local copy sends no Progress element: only fetch_remote_obj reports
// progress
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4726-L4736 at v19.2.6).
func (wr *objectWrites) copyObject(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	v, _ := op.HeaderValue(r.Header, "X-Amz-Copy-Source")
	tenant, bucket, key, ok := parseCopySource(v, r.Identity.Tenant)
	if !ok {
		return op.ErrInvalidArgument
	}
	o := &op.CopyObject{
		SrcTenant: tenant, SrcBucket: bucket, SrcKey: key,
		StorageClass:      header(r, "X-Amz-Storage-Class"),
		IfMatch:           headerPtr(r, "X-Amz-Copy-Source-If-Match"),
		IfNoneMatch:       headerPtr(r, "X-Amz-Copy-Source-If-None-Match"),
		IfModifiedSince:   headerPtr(r, "X-Amz-Copy-Source-If-Modified-Since"),
		IfUnmodifiedSince: headerPtr(r, "X-Amz-Copy-Source-If-Unmodified-Since"),
		DestIfMatch:       headerPtr(r, "If-Match"),
		DestIfNoneMatch:   headerPtr(r, "If-None-Match"),
		Secure:            secure,
	}
	o.Params = func(_ context.Context, o *op.CopyObject) error { return wr.copyObjectParams(r, o) }
	o.Authorized = func(ctx context.Context, o *op.CopyObject) error { return copyObjectChecks(ctx, r, o) }
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	mtime := o.Mtime
	if r.Env.Zone.Release() >= denc.Tentacle {
		mtime = mtime.Truncate(time.Second)
	}
	setVersionHeaders(w.Header(), o.VersionID, o.SrcVersionID)
	setStoredExpiration(w.Header(), r, o.Tags, o.Mtime, o.OrigSize)
	cx, err := startChunkedXML(w, r)
	if err == nil {
		cx.add(xmlHeader + `<CopyObjectResult xmlns="` + xmlnsS3 + `">`)
		err = cx.flush()
	}
	if err == nil {
		cx.add("<LastModified>" + xmltext.Escape(ISO8601(mtime)) + "</LastModified>")
		if o.ETag != "" {
			cx.add("<ETag>" + xmltext.Escape(`"`+o.ETag+`"`) + "</ETag>")
		}
		cx.add("</CopyObjectResult>")
		err = cx.flush()
	}
	if err != nil {
		slog.DebugContext(ctx, "copy result not delivered", slog.Any("error", err))
	}
	return nil
}

// copyObjectParams is the part of get_params that reads the request alone,
// in its order, then init_common's attrs, which radosgw builds after
// authorizing (docs/differences.md): the object-lock headers' retention and
// legal hold (objectLockHeaders, with the messages a copy sets), which r.Lock
// gives the policies' object-lock keys before the op authorizes;
// x-amz-metadata-directive, COPY or REPLACE in any case and anything else
// InvalidArgument, "Unknown metadata directive."; x-amz-tagging-directive,
// which radosgw does not read, as op.CopyTaggingDirective reads it, anything
// but COPY and REPLACE InvalidArgument, "Unknown tagging directive.", and
// under REPLACE the tag set of x-amz-tagging, one replaceTags refuses
// refused InvalidArgument; the storage-class check of a copy onto itself that
// does not replace the metadata (need_to_check_storage_class), which
// replacing the tags alone does not pass, as on radosgw; the encryption the
// request asks for (copyEncryption); and the attrs, the headers' alone
// (requestAttrs), with the retention's and the legal hold's
// (requestLock.addAttrs), which the copy keeps under COPY and REPLACE alike
// in place of its source's.
func (wr *objectWrites) copyObjectParams(r *op.Request, o *op.CopyObject) error {
	lock, lerr := objectLockHeaders(r, true)
	if lerr != nil {
		return lerr
	}
	r.Lock = lock.conditions()
	if d, ok := op.HeaderValue(r.Header, "X-Amz-Metadata-Directive"); ok {
		switch d = rgwtext.CString(d); {
		case strings.EqualFold(d, "COPY"):
		case strings.EqualFold(d, "REPLACE"):
			o.Replace = true
		default:
			return op.ErrInvalidArgument.WithMessage("Unknown metadata directive.")
		}
	}
	replace, valid := op.CopyTaggingDirective(r.Header)
	if !valid {
		return op.ErrInvalidArgument.WithMessage("Unknown tagging directive.")
	}
	if replace {
		set, err := replaceTags(r)
		if err != nil {
			return err
		}
		o.ReplaceTags, o.TagSet = true, set
	}
	o.CheckStorageClass = r.Tenant == o.SrcTenant && r.Bucket == o.SrcBucket && r.Object.Name == o.SrcKey.Name &&
		o.SrcKey.Instance == "" && !o.Replace
	asked, err := copyEncryption(r)
	if err != nil {
		return err
	}
	o.AskedEncryption = asked
	attrs, err := requestAttrs(r, wr.generic, false)
	if err != nil {
		return err
	}
	lock.addAttrs(attrs)
	o.Attrs = attrs
	return nil
}

// copyEncryption is what a CopyObject's names ask for, from its headers and,
// where it asks, its query (askedEncryption), nil when only the bucket's
// default can: a copy ignores a bucket key, a context or an unknown name
// without an algorithm, as v20.2.4's does, which runs no
// get_encryption_defaults and prepares the copy's encryption from the
// algorithm (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5728-L5892 at v20.2.4).
// A KMS key id with a value and no algorithm goes to the op, which refuses it
// once the requester is authorized, where radosgw's copy ignores it too
// (docs/differences.md). r.CryptAttrs stays nil: the policies read what the
// copy's headers ask for, and nothing of the bucket's default.
//
// It refuses what the request alone shows: an SSE-C name, whatever stands
// beside it, or a value of a copy source's key (op.CustomerKeyRefusal); an
// empty algorithm; and a KMS key id header sent empty without one.
func copyEncryption(r *op.Request) (map[string]string, error) {
	asked, sent := askedEncryption(r, false)
	if _, err := op.CustomerKeyRefusal(asked); err != nil {
		return nil, err
	}
	if algorithm, named := asked[sseName]; named {
		if algorithm == "" {
			return nil, op.ErrInvalidArgument.WithMessage(op.EncryptionAlgorithmMessage)
		}
		return asked, nil
	}
	keyID, named := asked[sseKMSKeyIDName]
	if !named {
		return nil, nil //nolint:nilnil // no name asks, and no error
	}
	if _, inHeader := sent[sseKMSKeyIDName]; inHeader && keyID == "" {
		return nil, op.ErrInvalidArgument.WithMessage(op.EncryptionKeyIDMessage)
	}
	return asked, nil
}

// replaceTags is the tag set of the x-amz-tagging header of a copy that
// replaces its source's tags, nil when the header is absent. It refuses,
// InvalidArgument as PutObject refuses it (requestTags), a header that does
// not parse as a tag set, whose tags would reach neither the copy's checks nor
// what it stores, or that names a key twice, and one formatXattr would
// rewrite, which radosgw's copy stores as text that the tag set's decode does
// not read (docs/ceph-upstream-bugs.md, "radosgw's CopyObject stores an
// x-amz-tagging header it does not validate"). radosgw parses no tag header
// for a copy: its get_params reads none
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3508-L3581 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3758-L3831 at v20.2.4),
// and init_common stores it as sent, once authorized
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5526 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6089 at v20.2.4).
// The copy's s3:PutObject and s3:PutObjectTagging checks take the request's
// tag keys from the header through the same parse, and a header this refuses
// is InvalidArgument before the copy is authorized, so the tags they judge
// are the set the copy stores (docs/differences.md).
func replaceTags(r *op.Request) (*tags.Set, error) {
	v, ok := op.HeaderValue(r.Header, "X-Amz-Tagging")
	if !ok {
		return nil, nil
	}
	set, err := requestTags(v)
	if err != nil || formatXattr(v) != v {
		return nil, op.ErrInvalidArgument
	}
	return &set, nil
}

// copyObjectChecks is, once the destination and the source allow the
// request, the refusal of a retention or a legal hold on a bucket without
// object lock (objectLock), which radosgw's copy does not make, then
// init_dest_policy's ACL
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5492 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6058 at v20.2.4),
// create_s3_policy's for the requester, whose grantees are looked up.
func copyObjectChecks(ctx context.Context, r *op.Request, o *op.CopyObject) error {
	if err := objectLock(r); err != nil {
		return err
	}
	p, err := newObjectACL(ctx, r)
	if err != nil {
		return err
	}
	o.ACL = p
	return nil
}

// parseCopySource is RGWCopyObj::parse_copy_location
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L5329-L5374 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5895-L5940 at v20.2.4)
// and postauth_init's rgw_parse_url_bucket of its bucket
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L4985-L4994,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5545-L5554;
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_bucket.cc#L112-L132 at v19.2.6):
// "[/]bucket/key" up to the first "?", url-decoded, the bucket "tenant:name"
// split at its first colon or in defaultTenant, and versionId from what
// follows the "?" as RGWHTTPArgs reads it. It is false for an empty value,
// one with no "/" or no key, and a bucket with nothing after its colon.
func parseCopySource(v, defaultTenant string) (tenant, bucket string, key meta.ObjKey, ok bool) {
	name, params, _ := strings.Cut(v, "?")
	if name == "" {
		return "", "", meta.ObjKey{}, false
	}
	b, k, found := strings.Cut(rgwtext.URLDecode(strings.TrimPrefix(name, "/"), false), "/")
	if !found || k == "" {
		return "", "", meta.ObjKey{}, false
	}
	key = meta.ObjKey{Name: k}
	if params != "" {
		key.Instance = parseArgs(params).Get("versionId")
	}
	tenant, bucket = defaultTenant, b
	if t, name, found := strings.Cut(b, ":"); found {
		if name == "" {
			return "", "", meta.ObjKey{}, false
		}
		tenant, bucket = t, name
	}
	return tenant, bucket, key, true
}
