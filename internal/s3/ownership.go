package s3

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// ownershipRoutes is the bucket ownership controls routes: v21.1.2's
// RGWGetBucketOwnershipControls_ObjStore_S3,
// RGWPutBucketOwnershipControls_ObjStore_S3 and
// RGWDeleteBucketOwnershipControls_ObjStore_S3, which neither floor has;
// rgw-go serves them on both releases (docs/differences.md,
// "ownershipControls requests are served as v21 serves them"). Each is
// authorized by its op alone.
func ownershipRoutes(*op.Env) []routeSet {
	return []routeSet{{scope: op.ScopeBucket, handlers: map[string]HandlerFunc{
		"get_bucket_ownership_controls":    getBucketOwnershipControls,
		"put_bucket_ownership_controls":    putBucketOwnershipControls,
		"delete_bucket_ownership_controls": deleteBucketOwnershipControls,
	}}}
}

// getBucketOwnershipControls is get_bucket_ownership_controls
// (RGWGetBucketOwnershipControls_ObjStore_S3::send_response,
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4590-L4607 at v21.1.2):
// the stored setting after the XML declaration, as application/xml. An error
// is its error document alone.
func getBucketOwnershipControls(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o := &op.GetBucketOwnershipControls{}
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	writeDocument(w, r, o.Ownership.MarshalS3XML())
	return nil
}

// putBucketOwnershipControls is put_bucket_ownership_controls: the op's
// Params is RGWPutBucketOwnershipControls_ObjStore_S3::get_params
// (readOwnershipControls), which execute calls once verify_permission has
// passed
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_op.cc#L10255-L10260 at v21.1.2);
// 200 with no body and no type, as send_response ends the header with neither
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4581-L4588 at v21.1.2).
func putBucketOwnershipControls(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o := &op.PutBucketOwnershipControls{Params: func(_ context.Context, o *op.PutBucketOwnershipControls) (err error) {
		o.Ownership, err = readOwnershipControls(r)
		return err
	}}
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	writeEmpty(w, r, http.StatusOK)
	return nil
}

// readOwnershipControls is
// RGWPutBucketOwnershipControls_ObjStore_S3::get_params
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4553-L4579 at v21.1.2):
// the body, read under rgw_max_put_param_size, through
// acl.ParseOwnershipXML. Its every refusal is MalformedXML with v21.1.2's
// message or none, a name it does not know included, which the
// x-amz-object-ownership header answers with InvalidArgument
// (ownershipHeader). The Ownership returned with an error is ObjectWriter.
func readOwnershipControls(r *op.Request) (acl.Ownership, error) {
	body, err := readParamBody(r, invalidRange)
	if err != nil {
		return acl.ObjectWriter, err
	}
	own, err := acl.ParseOwnershipXML(body)
	if err != nil {
		var msg string
		if pe, ok := errors.AsType[*acl.ParseError](err); ok {
			msg = pe.Message
		}
		return acl.ObjectWriter, fmt.Errorf("%w: %w", op.ErrMalformedXML.WithMessage(msg), err)
	}
	return own, nil
}

// deleteBucketOwnershipControls is delete_bucket_ownership_controls: 204 with
// no body and no type, for a bucket with a setting and one without alike
// (RGWDeleteBucketOwnershipControls_ObjStore_S3::send_response,
// https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L4609-L4618 at v21.1.2).
func deleteBucketOwnershipControls(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	if err := op.Run(ctx, &op.DeleteBucketOwnershipControls{}, r); err != nil {
		return err
	}
	writeEmpty(w, r, http.StatusNoContent)
	return nil
}

// ownershipHeader is the setting CreateBucket's x-amz-object-ownership names,
// nil for a request without the header, as v21.1.2's get_params reads it
// (https://github.com/ceph/ceph/blob/v21.1.2/src/rgw/rgw_rest_s3.cc#L2809-L2816 at v21.1.2).
// Any value but one of the three names as written, the empty one included, is
// InvalidArgument with v21.1.2's message.
func ownershipHeader(r *op.Request) (*acl.Ownership, error) {
	v, ok := op.HeaderValue(r.Header, "x-amz-object-ownership")
	if !ok {
		return nil, nil //nolint:nilnil // no header is no setting, which the op stores nothing for
	}
	own, err := acl.ParseOwnership(v)
	if err != nil {
		return nil, authz.ErrorFor(err)
	}
	return &own, nil
}
