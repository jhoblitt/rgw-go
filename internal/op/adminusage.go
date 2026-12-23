package op

import (
	"context"
	"errors"
	"maps"
	"slices"
	"syscall"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

// The usage API is RGWHandler_Usage's ops (rgw_rest_usage.cc, the same at
// v19.2.6 and v20.2.4) over RGWUsage (rgw_usage.cc, the same at both) and
// the RADOS driver's read_usage and trim_usage, which Env.UsageReader is.

// usageShowPage is the page RGWUsage::show asks read_usage for
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_usage.cc#L39).
const usageShowPage = 1000

// errAccountUsage is RadosBucket::read_usage's and trim_usage's -ENOTSUP
// for a bucket an account owns
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L785-L806 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L803-L824 at v20.2.4),
// which set_req_state_err finds no row for and answers UnknownError
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L346-L353 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L359-L366 at v20.2.4).
var errAccountUsage = &Error{Code: "UnknownError", Status: 500, Errno: int(syscall.ENOTSUP)}

// UsagePage renders one page of the usage listing's records, in page order.
// RGWUsage::show writes a record as it reads it and flushes its formatter
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L97-L119 at v19.2.7
// and v20.2.4), so the op holds no record of its own and a listing of the
// whole usage log holds one page at a time. An error ends the listing.
type UsagePage func(recs []UsageRecord) error

// UsageSummary is one user's summary_map entry, rgw_usage_log_entry
// aggregated under the category filter: only the categories it names, all
// when it names none, and s3select only when it names none or names
// s3select. Total is the sum of Categories.
type UsageSummary struct {
	User       string
	Categories map[string]UsageData
	Total      UsageData
	S3Select   S3SelectUsage
}

// usageScope is what RGWOp_Usage_Get and RGWOp_Usage_Delete hand RGWUsage:
// with a bucket, the bucket loaded by tenant and name, whose usage is its
// owner's under its name, load_bucket's ENOENT being NoSuchKey; else the
// user the uid parses to, which is every user when its string is empty. A uid
// beside a bucket, which RGWUsage drops, must be the bucket's owner's
// (docs/differences.md, "An admin argument that does not decode, or that names
// no one user or bucket, is refused"). load is the bucket's load: a trim's goes
// past the store's cache, as what a trim of a former owner's usage deletes is not
// to be had back.
func usageScope(ctx context.Context, load func(ctx context.Context, tenant, name string) (*BucketRecord, error), uid, tenant, bucket string) (user, name string, err error) {
	if bucket == "" {
		return meta.ParseUserID(uid).String(), "", nil
	}
	rec, err := load(ctx, tenant, bucket)
	if errors.Is(err, ErrNoSuchBucket) {
		return "", "", ErrNoSuchKey
	}
	if err != nil {
		return "", "", err
	}
	owner := rec.Info.Owner.User
	if uid != "" && (owner == nil || *owner != meta.ParseUserID(uid)) {
		return "", "", ErrInvalidArgument.WithMessage("the user uid names does not own the bucket")
	}
	if owner == nil {
		return "", "", errAccountUsage
	}
	return rec.Info.Owner.User.String(), rec.Info.Bucket.Name, nil
}

// ShowUsage is RGWOp_Usage_Get with RGWUsage::show
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L15-L70,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_usage.cc#L33-L164).
// Cap usage=read
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L20-L22).
type ShowUsage struct {
	AdminOp
	// UID is the uid argument, in rgw_user's string form.
	UID    string
	Bucket string
	Tenant string
	// Start and End bound the epochs read, [Start, End); radosgw's
	// defaults are 0 and 2^64-1.
	Start, End  uint64
	ShowEntries bool
	ShowSummary bool
	// Categories filters the categories shown, all when it is empty.
	Categories map[string]bool
	// Page renders each page of records as it is read, when ShowEntries is
	// set; a nil Page renders none. It is the route's, which holds the
	// formatter.
	Page UsagePage
	// Summary is each user's, in user order.
	Summary []UsageSummary
}

// Name is get_usage.
func (o *ShowUsage) Name() string { return "get_usage" }

// VerifyPermission is RGWOp_Usage_Get::check_caps.
func (o *ShowUsage) VerifyPermission(_ context.Context, r *Request) error {
	return CheckCaps(r, "usage", meta.CapRead)
}

// Execute pages the usage until a page is not truncated, rendering each page
// through Page as it is read and summing each user's summary, as
// RGWUsage::show does. Only the summary outlives a page.
func (o *ShowUsage) Execute(ctx context.Context, r *Request) error {
	user, bucket, err := usageScope(ctx, r.Env.Buckets.GetBucket, o.UID, o.Tenant, o.Bucket)
	if err != nil {
		return err
	}
	o.Summary = nil
	summary := map[string]*UsageSummary{}
	var it UsageIter
	for {
		// A listing of every user pages the whole usage log, which a client
		// that went away should not keep running.
		if err := ctx.Err(); err != nil {
			return err
		}
		recs, truncated, err := r.Env.UsageReader.ReadUsage(ctx, user, bucket, o.Start, o.End, usageShowPage, &it)
		if err != nil {
			return err
		}
		if o.ShowEntries && o.Page != nil {
			if err := o.Page(recs); err != nil {
				return err
			}
		}
		for i := range recs {
			rec := &recs[i]
			s := summary[rec.User]
			if s == nil {
				s = &UsageSummary{User: rec.User}
				summary[rec.User] = s
			}
			s.aggregate(rec, o.Categories)
		}
		if !truncated {
			break
		}
	}
	for _, u := range slices.Sorted(maps.Keys(summary)) {
		o.Summary = append(o.Summary, *summary[u])
	}
	return nil
}

// aggregate is rgw_usage_log_entry::aggregate with a category filter
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.h#L1005-L1023 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L1044-L1062 at v20.2.4),
// with sum's total over the categories it kept
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.h#L1025-L1033,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L1064-L1072).
func (s *UsageSummary) aggregate(rec *UsageRecord, filter map[string]bool) {
	for cat, d := range rec.Categories {
		if _, ok := filter[cat]; len(filter) > 0 && !ok {
			continue
		}
		if s.Categories == nil {
			s.Categories = map[string]UsageData{}
		}
		s.Categories[cat] = addUsageData(s.Categories[cat], d)
		s.Total = addUsageData(s.Total, d)
	}
	if _, ok := filter["s3select"]; len(filter) == 0 || ok {
		s.S3Select.BytesProcessed += rec.S3Select.BytesProcessed
		s.S3Select.BytesReturned += rec.S3Select.BytesReturned
	}
}

// addUsageData is rgw_usage_data::aggregate.
func addUsageData(a, b UsageData) UsageData {
	return UsageData{
		BytesSent:     a.BytesSent + b.BytesSent,
		BytesReceived: a.BytesReceived + b.BytesReceived,
		Ops:           a.Ops + b.Ops,
		SuccessfulOps: a.SuccessfulOps + b.SuccessfulOps,
	}
}

// TrimUsage is RGWOp_Usage_Delete with RGWUsage::trim
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L72-L121,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_usage.cc#L166-L177).
// Cap usage=write
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L77-L79).
type TrimUsage struct {
	AdminOp
	UID, Bucket, Tenant string
	Start, End          uint64
	// RemoveAll is remove-all, which a trim that names neither a user nor a
	// bucket needs.
	RemoveAll bool
}

// Name is trim_usage.
func (o *TrimUsage) Name() string { return "trim_usage" }

// VerifyPermission is RGWOp_Usage_Delete::check_caps.
func (o *TrimUsage) VerifyPermission(_ context.Context, r *Request) error {
	return CheckCaps(r, "usage", meta.CapWrite)
}

// Execute loads the bucket when one is named, refuses a trim of every user
// without RemoveAll with InvalidArgument, a uid without an id naming no user,
// then trims. radosgw asks for remove-all only when the trim gives no range
// either
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_usage.cc#L108-L120 at v19.2.7
// and v20.2.4).
func (o *TrimUsage) Execute(ctx context.Context, r *Request) error {
	user, bucket, err := usageScope(ctx, r.Env.Buckets.GetBucketUncached, o.UID, o.Tenant, o.Bucket)
	if err != nil {
		return err
	}
	if meta.ParseUserID(o.UID).ID == "" && o.Bucket == "" && !o.RemoveAll {
		return ErrInvalidArgument.WithMessage("the trim names neither a user nor a bucket: to trim every user's usage, add remove-all=true")
	}
	return r.Env.UsageReader.TrimUsage(ctx, user, bucket, o.Start, o.End)
}
