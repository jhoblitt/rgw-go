package s3

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/authz"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

// bucketHandlers is the bucket-scope routes; each entry binds to bucket scope.
func bucketHandlers() map[string]HandlerFunc {
	return map[string]HandlerFunc{
		"list_bucket":          listObjects,
		"list_bucket_v2":       listObjectsV2,
		"create_bucket":        createBucket,
		"delete_bucket":        deleteBucket,
		"stat_bucket":          statBucket,
		"get_bucket_location":  getBucketLocation,
		"get_acls":             getBucketACL,
		"put_acls":             putBucketACL,
		"get_bucket_policy":    getBucketPolicy,
		"put_bucket_policy":    putBucketPolicy,
		"delete_bucket_policy": deleteBucketPolicy,
		"get_bucket_tags":      getBucketTags,
		"put_bucket_tags":      putBucketTags,
		"delete_bucket_tags":   deleteBucketTags,
		"multi_object_delete":  deleteObjects,
	}
}

// The bucket routes are rgw_rest_s3.cc's RGWCreateBucket_ObjStore_S3,
// RGWDeleteBucket_ObjStore_S3, RGWStatBucket_ObjStore_S3 and
// RGWGetBucketLocation_ObjStore_S3.

// defaultMaxPutParamSize is rgw_max_put_param_size's default, 1 MiB
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/options/rgw.yaml.in#L138-L145 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L144-L151 at v20.2.4).
const defaultMaxPutParamSize = 1 << 20

// defaultMaxDynamicShards is rgw_max_dynamic_shards' default
// (https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L3470-L3483 at v20.2.4).
const defaultMaxDynamicShards = 1999

// createBucket is RGWCreateBucket_ObjStore_S3: get_params runs inside the
// op's Execute, and a success, a bucket that existed for its owner too, is
// 200 with no body (send_response,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2544-L2555;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2705-L2716).
func createBucket(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	doc := sync.OnceValue(func() createBucketDocument { return readCreateBucketDocument(r) })
	r.ReadCreate = func() *op.CreateConditions { return doc().conditions() }
	o := &op.CreateBucket{
		Params: func(ctx context.Context, o *op.CreateBucket) error { return createBucketParams(ctx, r, doc, o) },
	}
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	writeEmpty(w, r, http.StatusOK)
	return nil
}

// writeEmpty answers status with no body and the Content-Length: 0 radosgw's
// frontend completes such a response with, without Accept-Ranges and without
// a type (end_header,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L611-L619 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L616-L624 at v20.2.4).
// net/http sends no length with a 204.
func writeEmpty(w http.ResponseWriter, r *op.Request, status int) {
	SetCommonHeaders(w, r)
	w.Header().Set("Content-Length", "0")
	w.WriteHeader(status)
}

// createBucketParams is RGWCreateBucket_ObjStore_S3::get_params
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2473-L2542;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2593-L2703):
// the name checked unless the request is a system user's, the ACL built from
// the headers and whether they name one other than private, the document doc
// reads taken or its error answered, x-amz-storage-class taken as the
// placement's class, the object-lock header carried for the op to check, and
// x-amz-object-ownership, which v21.1.2 alone reads, parsed (ownershipHeader).
// Each header is read by its last value, as RGWEnv::set keeps the last of a
// repeated header
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_env.cc#L22-L25 at both tags).
func createBucketParams(ctx context.Context, r *op.Request, doc func() createBucketDocument, o *op.CreateBucket) error {
	if !r.Identity.System {
		if err := ValidBucketName(r.Bucket, confBool(r, "rgw_relaxed_s3_bucket_names")); err != nil {
			return err
		}
	}
	policy, err := createS3Policy(ctx, r)
	if err != nil {
		return err
	}
	o.ACL = policy
	canned, _ := op.HeaderValue(r.Header, "X-Amz-Acl")
	o.CannedACL = canned
	o.NonPrivateACL = op.NamesNonPrivateACL(r.Header)
	d := doc()
	if d.err != nil {
		return d.err
	}
	class, _ := op.HeaderValue(r.Header, "x-amz-storage-class")
	o.LocationConstraint, o.BucketIndex = d.zonegroup, d.index
	o.Placement = meta.PlacementRule{Name: d.placement, StorageClass: class}
	o.ObjectLock, o.HasObjectLock = op.HeaderValue(r.Header, "x-amz-bucket-object-lock-enabled")
	o.ObjectOwnership, err = ownershipHeader(r)
	return err
}

// createBucketDocument is a CreateBucket's CreateBucketConfiguration, the zero
// value for a request without one: the two halves of a "zonegroup:placement"
// constraint and the index it asks for, or the error of one that does not read
// or parse.
type createBucketDocument struct {
	zonegroup, placement string
	index                *op.RequestedIndex
	err                  error
}

// conditions is what the document gives the s3:CreateBucket check, nil when it
// cannot be told.
func (d createBucketDocument) conditions() *op.CreateConditions {
	if d.err != nil {
		return nil
	}
	return &op.CreateConditions{LocationConstraint: d.zonegroup}
}

// readCreateBucketDocument reads r's body, to its end, and parses it.
func readCreateBucketDocument(r *op.Request) createBucketDocument {
	body, err := readParamBody(r, invalidRange)
	if errors.Is(err, op.ErrMissingContentLength) {
		err = op.CheckContentMD5(r, nil)
	}
	if err != nil || len(body) == 0 {
		return createBucketDocument{err: err}
	}
	lc, index, err := parseCreateBucketConfiguration(r, body)
	if err != nil {
		return createBucketDocument{err: err}
	}
	zonegroup, placement, _ := strings.Cut(lc, ":")
	return createBucketDocument{zonegroup: zonegroup, placement: placement, index: index}
}

// readParamBody is RGWOp::read_all_input
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.h#L215-L227 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L229-L241 at v20.2.4),
// which calls rgw_rest_read_all_input with chunked input allowed whatever
// its caller asks
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1537-L1578 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1542-L1583 at v20.2.4):
//   - a Content-Length over rgw_max_put_param_size is tooLarge of that limit,
//     unread, and any other is read to its length;
//   - a chunked body, which has none, is read whole, and is tooLarge once it
//     outgrows chunkedReadLimit;
//   - a request with neither is MissingContentLength, -ERR_LENGTH_REQUIRED,
//     which CreateBucket's get_params passes over.
//
// The body is read through what authentication left in r.Body to its final
// Read, past its length, so that a payload whose check fails at its end fails
// the request with that check's error before the body is used; a body that
// ends short of its length is RequestTimeout. The body read is then held to
// the request's Content-MD5 (op.CheckContentMD5), which radosgw does not read
// here.
func readParamBody(r *op.Request, tooLarge func(limit uint64) error) ([]byte, error) {
	limit := maxPutParamSize(r)
	n := r.ContentLength
	switch {
	case n < 0:
		most := chunkedReadLimit(limit)
		body, err := readBodyUpTo(r, most+1)
		if err != nil {
			return nil, err
		}
		if int64(len(body)) > most {
			return nil, tooLarge(limit)
		}
		return holdToContentMD5(r, body)
	case n == 0 && r.Header.Get("Content-Length") == "":
		return nil, op.ErrMissingContentLength
	case uint64(n) > limit:
		return nil, tooLarge(limit)
	}
	body, err := readBodyUpTo(r, n+1)
	if err != nil {
		return nil, err
	}
	// recv_body reads the length and no more.
	return holdToContentMD5(r, body[:min(int64(len(body)), n)])
}

// holdToContentMD5 is body, or nil and op.CheckContentMD5's refusal of it.
func holdToContentMD5(r *op.Request, body []byte) ([]byte, error) {
	if err := op.CheckContentMD5(r, body); err != nil {
		return nil, err
	}
	return body, nil
}

// readBodyUpTo reads r.Body until it ends or n bytes are read.
func readBodyUpTo(r *op.Request, n int64) ([]byte, error) {
	src := r.Body
	if src == nil {
		src = http.NoBody
	}
	body, err := io.ReadAll(io.LimitReader(src, n))
	if errors.Is(err, io.ErrUnexpectedEOF) {
		return nil, op.ErrRequestTimeout
	}
	return body, err
}

// The buffers read_all_chunked_input reads a chunked body into
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1501-L1535 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L1506-L1540 at v20.2.4).
const (
	chunkedFirstRead = 4096
	chunkedMaxRead   = 128 << 10
)

// chunkedReadLimit is the most read_all_chunked_input takes under limit. It
// reads into a buffer of 4096 bytes, doubling each following buffer up to
// 128 KiB, and answers -ERANGE when a buffer fills while the buffers before
// it and it together exceed limit, so a body one byte short of the first
// such sum is read whole.
func chunkedReadLimit(limit uint64) int64 {
	need, total := uint64(chunkedFirstRead), uint64(chunkedFirstRead)
	for total <= limit && need < chunkedMaxRead {
		need *= 2
		total += need
	}
	if total <= limit {
		steps := (limit-total)/need + 1
		if steps > (math.MaxInt64-total)/need {
			return math.MaxInt64 - 1
		}
		total += steps * need
	}
	return int64(total - 1) //nolint:gosec // total is below math.MaxInt64
}

// maxPutParamSize is rgw_max_put_param_size, its default when it cannot be
// read.
func maxPutParamSize(r *op.Request) uint64 {
	if r.Env.Conf != nil {
		if v, err := r.Env.Conf.Size("rgw_max_put_param_size"); err == nil {
			return v
		}
	}
	return defaultMaxPutParamSize
}

// parseCreateBucketConfiguration reads body as Tentacle's
// RGWCreateBucketParser does, returning the LocationConstraint's text, "" when
// it is absent, and the index a valid BucketIndex asks for, nil for none. A
// body radosgw's XML parser refuses, and one whose root is not
// CreateBucketConfiguration, is InvalidArgument
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2629-L2649 at v20.2.4).
// Squid's radosgw refuses a document without a LocationConstraint
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L2525-L2528 at v19.2.7;
// docs/differences.md, "A CreateBucketConfiguration needs no LocationConstraint
// on Squid"). It reads no BucketIndex, and so rgw-go reads none there.
func parseCreateBucketConfiguration(r *op.Request, body []byte) (lc string, index *op.RequestedIndex, err error) {
	root, err := xmltext.Parse(body)
	if err != nil {
		return "", nil, op.ErrInvalidArgument
	}
	if root.Name != "CreateBucketConfiguration" {
		return "", nil, op.ErrInvalidArgument.WithMessage("Missing required element CreateBucketConfiguration")
	}
	if bi := root.FindFirst("BucketIndex"); bi != nil && r.Env.Zone.Release() >= denc.Tentacle {
		if index, err = parseBucketIndex(r, bi); err != nil {
			return "", nil, err
		}
	}
	if constraint := root.FindFirst("LocationConstraint"); constraint != nil {
		lc = constraint.Text
	}
	return lc, index, nil
}

// parseBucketIndex is the index a BucketIndex asks for, under Tentacle's checks
// (v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2651-L2684),
// each refusal InvalidArgument with radosgw's message: a Type, Normal or
// Indexless in any case; a NumShards only for a Normal index, an unsigned
// 32-bit number from 1 to rgw_max_dynamic_shards.
func parseBucketIndex(r *op.Request, index *xmltext.Element) (*op.RequestedIndex, error) {
	typ := index.FindFirst("Type")
	if typ == nil {
		return nil, op.ErrInvalidArgument.WithMessage("Missing required element Type in BucketIndex")
	}
	normal := rgwtext.EqualFold(typ.Text, "Normal")
	if !normal && !rgwtext.EqualFold(typ.Text, "Indexless") {
		return nil, op.ErrInvalidArgument.WithMessage("Unknown Type in BucketIndex")
	}
	want := &op.RequestedIndex{Type: meta.IndexNormal}
	if !normal {
		want.Type = meta.IndexIndexless
	}
	shards := index.FindFirst("NumShards")
	if shards == nil {
		return want, nil
	}
	if !normal {
		return nil, op.ErrInvalidArgument.WithMessage("NumShards requires Type to be Normal")
	}
	n, err := strconv.ParseUint(shards.Text, 10, 32)
	if err != nil {
		return nil, op.ErrInvalidArgument.WithMessage("Failed to parse integer NumShards in BucketIndex")
	}
	if n == 0 {
		return nil, op.ErrInvalidArgument.WithMessage("NumShards must be greater than 0")
	}
	limit := uint64(defaultMaxDynamicShards)
	if r.Env.Conf != nil {
		if v, err := r.Env.Conf.Uint64("rgw_max_dynamic_shards"); err == nil {
			limit = v
		}
	}
	if n > limit {
		return nil, op.ErrInvalidArgument.WithMessage(fmt.Sprintf("NumShards cannot exceed %d", limit))
	}
	want.Shards = uint32(n)
	return want, nil
}

// confBool is a boolean option, false when it cannot be read.
func confBool(r *op.Request, name string) bool {
	if r.Env.Conf == nil {
		return false
	}
	v, err := r.Env.Conf.Bool(name)
	return err == nil && v
}

// createS3Policy is create_s3_policy for the requester's ACL owner
// (authz.DefaultACL), whose bucket-owner grants name s->bucket_owner, which
// a create has not set yet. The bucket is its creator's under every
// Ownership, and the op holds the ACL to the one the request names
// (enforcedOver). An unknown canned ACL or a grant radosgw cannot
// parse is InvalidArgument, and a grantee that does not exist is radosgw's
// -ENOENT, NoSuchKey.
func createS3Policy(ctx context.Context, r *op.Request) (acl.Policy, error) {
	res := authz.UserResolver{Users: r.Env.Users, Accounts: r.Env.Accounts}
	p, err := authz.DefaultACL(ctx, r, res, r.Identity.ACLOwner(), acl.Owner{}, acl.ObjectWriter)
	if err != nil {
		return acl.Policy{}, authz.ErrorFor(err)
	}
	return p, nil
}

// deleteBucket is RGWDeleteBucket_ObjStore_S3: 204 with no body
// (send_response,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2547-L2556 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2731-L2740 at v20.2.4).
func deleteBucket(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	if err := op.Run(ctx, &op.DeleteBucket{}, r); err != nil {
		return err
	}
	writeEmpty(w, r, http.StatusNoContent)
	return nil
}

// statBucket is RGWStatBucket_ObjStore_S3, the bucket HEAD: 200 with the
// bucket's counts and, for its owner, the quotas, as headers. Squid always
// reads and sends the counts, and sends the requesting user's quota and
// bucket limit and the bucket's quota to the owner
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2377-L2406).
// Tentacle reads and sends the counts only with read-stats, and sends the
// owner the bucket limit, the user quota only when it is enabled and the
// bucket quota only when it is (v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2480-L2522).
func statBucket(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	tentacle := r.Env.Zone.Release() >= denc.Tentacle
	o := &op.StatBucket{ReadStats: !tentacle || r.Query.Has("read-stats")}
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	h := w.Header()
	if o.ReadStats {
		SetHeader(h, "X-RGW-Object-Count", strconv.FormatUint(o.Stats.NumObjects, 10))
		SetHeader(h, "X-RGW-Bytes-Used", strconv.FormatUint(o.Stats.Size, 10))
	}
	if u := r.Identity.User; u != nil && isOwnerOf(r.Identity, r.BucketRec.Info.Owner) {
		bq := r.BucketRec.Info.Quota
		SetHeader(h, "X-RGW-Quota-Max-Buckets", strconv.FormatInt(int64(u.MaxBuckets), 10))
		if !tentacle || u.UserQuota.Enabled {
			SetHeader(h, "X-RGW-Quota-User-Size", strconv.FormatInt(u.UserQuota.MaxSize, 10))
			SetHeader(h, "X-RGW-Quota-User-Objects", strconv.FormatInt(u.UserQuota.MaxObjects, 10))
		}
		if !tentacle || bq.Enabled {
			SetHeader(h, "X-RGW-Quota-Bucket-Size", strconv.FormatInt(bq.MaxSize, 10))
			SetHeader(h, "X-RGW-Quota-Bucket-Objects", strconv.FormatInt(bq.MaxObjects, 10))
		}
	}
	writeEmpty(w, r, http.StatusOK)
	return nil
}

// getBucketLocation is RGWGetBucketLocation_ObjStore_S3::send_response
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L2129-L2150;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2230-L2253):
// the XML declaration and a LocationConstraint in the S3 namespace holding
// the api name, escaped as XMLFormatter escapes it. Its length is the one
// the frontend adds, without Accept-Ranges. Squid sends no Content-Type,
// its end_header running before the formatter holds anything; Tentacle
// sends application/xml and the bucket's placement name in
// x-rgw-bucket-placement-target.
func getBucketLocation(ctx context.Context, w http.ResponseWriter, r *op.Request) error {
	o := &op.GetBucketLocation{}
	if err := op.Run(ctx, o, r); err != nil {
		return err
	}
	body := xmlHeader + `<LocationConstraint xmlns="` + xmlnsS3 + `">` + xmltext.Escape(o.APIName) + `</LocationConstraint>`
	SetCommonHeaders(w, r)
	h := w.Header()
	if r.Env.Zone.Release() >= denc.Tentacle {
		SetHeader(h, "x-rgw-bucket-placement-target", r.BucketRec.Info.PlacementRule.Name)
		h.Set("Content-Type", "application/xml")
	} else {
		h["Content-Type"] = nil
	}
	h.Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(http.StatusOK)
	// A failed write means the client is gone, with no one left to tell.
	_, _ = io.WriteString(w, body) //nolint:errcheck // see above
	return nil
}
