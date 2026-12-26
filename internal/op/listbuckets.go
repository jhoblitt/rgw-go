package op

import (
	"context"
	"math"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// DefaultListBucketsChunk is rgw_list_buckets_max_chunk's default
// (https://github.com/ceph/ceph/blob/v19.2.6/src/common/options/rgw.yaml.in#L1939-L1948 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/rgw.yaml.in#L2039-L2048 at v20.2.4).
const DefaultListBucketsChunk = 1000

// ListBucketsChunk is the page size an rgw_list_buckets_max_chunk of v asks
// for. radosgw converts a negative chunk to a huge unsigned count, which
// lists everything, as the default chunk does page by page; a chunk past
// what an int holds on every build lists everything too.
func ListBucketsChunk(v int64) int {
	if v >= 0 && v <= math.MaxInt32 {
		return int(v)
	}
	return DefaultListBucketsChunk
}

// ListBuckets is RGWListBuckets: the service-scope GET and HEAD. Execute
// hands the owner's buckets to Page one listing page at a time, as
// RGWListBuckets::execute hands each page to send_response_data
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L2511-L2607 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L2743-L2839 at v20.2.4).
type ListBuckets struct {
	// Marker is where the listing starts; Limit caps it, -1 for no limit.
	// radosgw's S3 get_params sets only limit = -1 and no marker
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.h#L133-L136 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.h#L134-L137 at v20.2.4).
	Marker string
	Limit  int

	// Begin is send_response_begin: called once, when the first page has
	// been read or at once when nothing is listed, before any Page. An error
	// Execute returns before Begin is the request's error.
	Begin func() error
	// Page is send_response_data: called with each page, in name order.
	Page func([]meta.BucketEnt) error
}

var _ Op = (*ListBuckets)(nil)

// Name is RGWListBuckets::name().
func (*ListBuckets) Name() string { return "list_buckets" }

// Action is the action RGWListBuckets::verify_permission evaluates.
func (*ListBuckets) Action() policy.Action { return policy.S3ListAllMyBuckets }

// OpMask is RGWListBuckets::op_mask().
func (*ListBuckets) OpMask() uint32 { return OpTypeRead }

// Init loads nothing: the listing names no bucket.
func (*ListBuckets) Init(context.Context, *Request) error { return nil }

// VerifyPermission is RGWListBuckets::verify_permission: s3:ListAllMyBuckets
// against the identity's own policies. An anonymous identity passes, as it
// has no user ACL to deny it (verify_user_permission_no_policy).
func (o *ListBuckets) VerifyPermission(ctx context.Context, r *Request) error {
	return VerifyUserPermission(ctx, r, o.Action())
}

// Execute pages the owner's buckets rgw_list_buckets_max_chunk at a time
// until Limit is reached or the listing ends, calling Begin once the first
// page is read and Page with every page. A zero Limit and an anonymous
// identity list nothing, and the scope guard still begins the response. A
// chunk of 0 reads one page that lists nothing and has no more, as radosgw
// loops only while the page leaves a marker to continue from.
func (o *ListBuckets) Execute(ctx context.Context, r *Request) error {
	if o.Limit == 0 || r.Identity.Anonymous {
		return o.Begin()
	}
	chunk := DefaultListBucketsChunk
	if r.Env.Conf != nil {
		if v, err := r.Env.Conf.Int64("rgw_list_buckets_max_chunk"); err == nil {
			chunk = ListBucketsChunk(v)
		}
	}
	marker, total, begun := o.Marker, 0, false
	for {
		want := chunk
		if o.Limit > 0 {
			want = min(chunk, o.Limit-total)
		}
		ents, next, more, err := r.Env.Users.ListUserBuckets(ctx, r.Identity.Owner, marker, want)
		if err != nil {
			// After Begin the listing is under way: the handler closes the
			// document, as the scope guard's send_response_end does.
			return FromRADOS(err, ScopeService)
		}
		total += len(ents)
		if !begun {
			if err := o.Begin(); err != nil {
				return err
			}
			begun = true
		}
		if err := o.Page(ents); err != nil {
			return err
		}
		if !more || (o.Limit > 0 && total >= o.Limit) {
			return nil
		}
		marker = next
	}
}

// Complete does nothing: the protocol handler logs the request's usage once
// its response is written.
func (*ListBuckets) Complete(context.Context, *Request) {}
