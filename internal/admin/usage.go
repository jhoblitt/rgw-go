package admin

import (
	"context"
	"fmt"
	"maps"
	"math"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/formatter"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// newUsageHandlers are RGWHandler_Usage's routes
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L123-L131 at v19.2.6
// and v20.2.4).
func newUsageHandlers() map[string]HandlerFunc {
	return map[string]HandlerFunc{
		"get_usage":  getUsage,
		"trim_usage": trimUsage,
	}
}

// usageArgs are the arguments both usage ops read with RESTArgs::get_string,
// refused as userOrBucket refuses them, and the tenant refused when it is empty
// or without the bucket it is the tenant of
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L38-L40
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L91-L93).
func usageArgs(a Args) (uid, bucket, tenant string) {
	uid, bucket = a.userOrBucket()
	tenant = a.Selector("tenant")
	if a.Has("tenant") && bucket == "" {
		a.refuse("the argument tenant is given without a bucket")
	}
	return uid, bucket, tenant
}

// getUsage is RGWOp_Usage_Get::execute's argument handling
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L28-L70),
// whose get_epoch and get_bool returns go unchecked: a boolean get_bool
// cannot parse is its default, and so, in rgw-go, is a date get_epoch
// cannot parse (docs/differences.md, "The admin usage routes give a date
// they cannot parse a value of their own"). The categories split on
// get_str_list's delimiters. The document is written page by page, as
// RGWUsage::show writes it, so a listing of the whole usage log holds one
// page at a time (docs/differences.md, "The usage listing is written as it
// is read, so a long one is framed chunked").
func getUsage(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := &op.ShowUsage{}
	o.UID, o.Bucket, o.Tenant = usageArgs(a)
	o.Start = epochArg(a, "start", 0)
	o.End = epochArg(a, "end", math.MaxUint64)
	o.ShowEntries = boolArg(a, "show-entries", true)
	o.ShowSummary = boolArg(a, "show-summary", true)
	if cats := a.Selector("categories"); cats != "" {
		o.Categories = map[string]bool{}
		for _, c := range strings.FieldsFunc(cats, func(r rune) bool { return strings.ContainsRune(";,= \t", r) }) {
			o.Categories[c] = true
		}
		if len(o.Categories) == 0 {
			a.refuse("the argument categories names no category")
		}
	}
	body := startBody(w, r, q)
	d := &usageDoc{f: body.f, o: o}
	d.open()
	o.Page = func(recs []op.UsageRecord) error {
		d.page(recs)
		return body.flush()
	}
	if err := runChecked(ctx, o, r, q.Args, nil); err != nil {
		return err
	}
	d.close()
	return body.flush()
}

// epochArg is RESTArgs::get_epoch as the usage show calls it, unchecked,
// with a date it cannot parse read as def.
func epochArg(a Args, name string, def uint64) uint64 {
	a.refuseEmpty(name)
	v, _, err := a.Epoch(name, def)
	if err != nil {
		return def
	}
	return v
}

// trimUsage is RGWOp_Usage_Delete::execute's argument handling
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_usage.cc#L85-L121)
// and its empty 200. A date get_epoch cannot parse and a remove-all other
// than true or false are InvalidArgument, after the cap check
// (docs/differences.md).
func trimUsage(ctx context.Context, w http.ResponseWriter, r *op.Request, q Request) error {
	a := q.Args
	o := &op.TrimUsage{}
	o.UID, o.Bucket, o.Tenant = usageArgs(a)
	var argErr error
	for _, d := range []struct {
		name string
		def  uint64
		v    *uint64
	}{{"start", 0, &o.Start}, {"end", math.MaxUint64, &o.End}} {
		a.refuseEmpty(d.name)
		var err error
		if *d.v, _, err = a.Epoch(d.name, d.def); err != nil && argErr == nil {
			argErr = fmt.Errorf("%w: %s is not a date", err, d.name)
		}
	}
	fl := &flags{a: a, err: argErr}
	o.RemoveAll = fl.destructive("remove-all")
	if err := runChecked(ctx, o, r, q.Args, fl.err); err != nil {
		return err
	}
	WriteEmpty(w, r, http.StatusOK)
	return nil
}

// usageDoc writes RGWUsage::show's document
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L50-L161 at v19.2.7
// and v20.2.4) as the pages arrive, after the flusher's start
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L48 at v19.2.7
// and v20.2.4): the entries when shown, the summary when shown. It carries
// show's own last_owner and userOpen across the pages, since a user's run
// can cross one.
type usageDoc struct {
	f formatter.Formatter
	o *op.ShowUsage
	// lastUser is last_owner, "" before the first record, so records filed
	// under no user at the listing's start go into entries bare
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L54-L55 at v19.2.7
	// and v20.2.4).
	lastUser string
	// userOpen is user_section_open: a "user" section and its "buckets"
	// array stand open.
	userOpen bool
}

// open writes the usage section and, with show-entries, the entries array.
func (d *usageDoc) open() {
	d.f.OpenObjectSection("usage")
	if d.o.ShowEntries {
		d.f.OpenArraySection("entries")
	}
}

// page writes one page's records, opening a user's section whenever the
// user differs from the last
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L85-L120 at v19.2.7
// and v20.2.4). A bucket's time is utime_t(epoch, 0)'s gmtime and its epoch
// dump_int's; its s3select counters follow the category filter.
func (d *usageDoc) page(recs []op.UsageRecord) {
	f := d.f
	for i := range recs {
		b := &recs[i]
		if b.User != d.lastUser {
			if d.userOpen {
				f.CloseSection()
				f.CloseSection()
			}
			f.OpenObjectSection("user")
			f.DumpString("user", b.User)
			f.OpenArraySection("buckets")
			d.userOpen = true
			d.lastUser = b.User
		}
		epoch := int64(b.Epoch) //nolint:gosec // dump_int writes the epoch signed (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_usage.cc#L101)
		f.OpenObjectSection("bucket")
		f.DumpString("bucket", b.Bucket)
		f.DumpStream("time", meta.Time{Time: time.Unix(epoch, 0)}.Gmtime())
		f.DumpInt("epoch", epoch)
		f.DumpString("owner", b.Owner)
		if b.Payer != "" && b.Payer != b.Owner {
			f.DumpString("payer", b.Payer)
		}
		dumpUsageCategories(f, b.Categories, d.o.Categories)
		f.OpenObjectSection("s3select")
		if _, ok := d.o.Categories["s3select"]; len(d.o.Categories) == 0 || ok {
			f.DumpUnsigned("bytes_processed", b.S3Select.BytesProcessed)
			f.DumpUnsigned("bytes_returned", b.S3Select.BytesReturned)
		}
		f.CloseSection()
		f.CloseSection()
	}
}

// close closes the last user's section and the entries array, then writes
// the summary, whose categories and total follow the category filter, and
// closes the usage section.
func (d *usageDoc) close() {
	f, o := d.f, d.o
	if o.ShowEntries {
		if d.userOpen {
			f.CloseSection()
			f.CloseSection()
		}
		f.CloseSection()
	}
	if o.ShowSummary {
		f.OpenArraySection("summary")
		for _, s := range o.Summary {
			f.OpenObjectSection("user")
			f.DumpString("user", s.User)
			dumpUsageCategories(f, s.Categories, o.Categories)
			f.OpenObjectSection("total")
			f.DumpUnsigned("bytes_sent", s.Total.BytesSent)
			f.DumpUnsigned("bytes_received", s.Total.BytesReceived)
			f.DumpUnsigned("ops", s.Total.Ops)
			f.DumpUnsigned("successful_ops", s.Total.SuccessfulOps)
			f.DumpUnsigned("bytes_processed", s.S3Select.BytesProcessed)
			f.DumpUnsigned("bytes_returned", s.S3Select.BytesReturned)
			f.CloseSection()
			f.CloseSection()
		}
		f.CloseSection()
	}
	f.CloseSection()
}

// dumpUsageCategories is dump_usage_categories_info
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_usage.cc#L14-L31):
// the categories in name order, leaving out those a non-empty filter does
// not name.
func dumpUsageCategories(f formatter.Formatter, usage map[string]op.UsageData, filter map[string]bool) {
	f.OpenArraySection("categories")
	for _, name := range slices.Sorted(maps.Keys(usage)) {
		if _, ok := filter[name]; len(filter) > 0 && !ok {
			continue
		}
		d := usage[name]
		f.OpenObjectSection("entry")
		f.DumpString("category", name)
		f.DumpUnsigned("bytes_sent", d.BytesSent)
		f.DumpUnsigned("bytes_received", d.BytesReceived)
		f.DumpUnsigned("ops", d.Ops)
		f.DumpUnsigned("successful_ops", d.SuccessfulOps)
		f.CloseSection()
	}
	f.CloseSection()
}
