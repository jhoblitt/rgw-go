package op

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/strptime"
)

// DeleteObject is RGWDeleteObj
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5129-L5330 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5519-L5726 at v20.2.4;
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3435-L3500 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3685-L3750 at v20.2.4).
// The handler fills the headers' values, url-decoded where radosgw decodes
// them, and nil for a header that is absent. A header present with an
// empty value is a condition radosgw checks, and fails.
type DeleteObject struct {
	// Versioned is that the request names a version instance, which selects
	// the action. Init sets it from the request.
	Versioned bool
	// UnmodifiedSince is x-amz-delete-if-unmodified-since.
	UnmodifiedSince *string
	// IfMatch, IfMatchSize and IfMatchLastModified are If-Match,
	// x-amz-if-match-size and x-amz-if-match-last-modified-time, which
	// v20.2.4 reads and rgw-go reads on both releases.
	IfMatch             *string
	IfMatchSize         *string
	IfMatchLastModified *string
	// BypassHeader is x-amz-bypass-governance-retention as
	// BypassGovernanceHeader reads it, bypass_governance_mode.
	BypassHeader bool

	// VersionID and DeleteMarker are del_op->result, which execute keeps
	// only from a delete that succeeded: the version a versioned delete
	// removed or the delete marker it wrote, "null" for the null version, and
	// whether that version is a delete marker. Both stay unset for an
	// unversioned delete, a missing version and a lost race.
	VersionID    string
	DeleteMarker bool

	params DeleteParams
	// permitted is that the delete's permission passed, past which alone the
	// governance bypass is evaluated: a requester that permission refuses
	// and op.Run's admin override lets through gets none. radosgw's
	// bypass_perm starts true
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.h#L1482 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L1582 at v20.2.4)
	// and verify_permission returns before it assigns it, so the admin its
	// override lets through passes the bypass on the header alone; rgw-go is
	// stricter (docs/differences.md, "No ACL grant authorizes a delete's
	// governance bypass").
	permitted bool
	// check is the delete's permission check, which Execute makes again when
	// the version it removes has changed since.
	check deleteCheck
}

var _ Op = (*DeleteObject)(nil)

// Name is RGWDeleteObj::name.
func (o *DeleteObject) Name() string { return "delete_obj" }

// Action is the action RGWDeleteObj::verify_permission authorizes.
func (o *DeleteObject) Action() policy.Action {
	if o.Versioned {
		return policy.S3DeleteObjectVersion
	}
	return policy.S3DeleteObject
}

// OpMask is RGW_OP_TYPE_DELETE.
func (o *DeleteObject) OpMask() uint32 { return OpTypeDelete }

// Init loads the bucket, as init_permissions does, and then parses the
// conditions as RGWDeleteObj_ObjStore_S3::get_params does during
// init_processing, before verify_permission, the same at both releases
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3435-L3483 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3685-L3733 at v20.2.4):
// x-amz-delete-if-unmodified-since by utime_t::parse_date,
// x-amz-if-match-last-modified-time by parse_time and x-amz-if-match-size by
// strict_strtoll, each that does not parse, an empty one included,
// InvalidArgument. It ends as ceph main's get_params does since v21.0.0, with
// the check of the payload hash, the body being left unread
// (RefuseUnreadBody;
// https://github.com/ceph/ceph/blob/b9a03d195290763bf5754c15a7cfd2bf7cb52cdf/src/rgw/rgw_rest_s3.cc#L3744-L3746 at b9a03d19529).
func (o *DeleteObject) Init(ctx context.Context, r *Request) error {
	o.Versioned = r.Object.Instance != ""
	if err := loadBucket(ctx, r); err != nil {
		return err
	}
	o.params = DeleteParams{IfMatch: storeCondition(o.IfMatch)}
	if o.UnmodifiedSince != nil {
		t, ok := parseDate(*o.UnmodifiedSince)
		if !ok {
			return fmt.Errorf("%w: %q is not a date parse_date takes", ErrInvalidArgument, *o.UnmodifiedSince)
		}
		o.params.UnmodifiedSince = t
	}
	if o.IfMatchLastModified != nil {
		t, err := ParseHTTPTime(*o.IfMatchLastModified)
		if err != nil {
			return err
		}
		o.params.IfMatchLastModified = t
	}
	if o.IfMatchSize != nil {
		v, ok := rgwtext.StrictStrtoll(rgwtext.CString(*o.IfMatchSize))
		if !ok {
			return fmt.Errorf("%w: bad size %q", ErrInvalidArgument, *o.IfMatchSize)
		}
		o.params.IfMatchSize = new(uint64(v)) //nolint:gosec // size_match = uint64_t(size_tmp)
	}
	return RefuseUnreadBody(r)
}

// VerifyPermission is RGWDeleteObj::verify_permission
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5138-L5166 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5528-L5556 at v20.2.4):
// the bucket permission for the action the instance selects, with the tags of
// each version the delete takes away where a policy names one (deleteCheck),
// then, for a delete that names a version, "null" included, in a bucket with
// MFA delete, ERR_MFA_REQUIRED, 403 AccessDenied, unless the request's
// x-amz-mfa verified a device of the bucket's owner (OwnerMFAVerified), where
// radosgw takes any requester's verified code (docs/differences.md, "Only the
// bucket owner's x-amz-mfa satisfies MFA delete"). A refusal of the permission
// that op.Run never overrides goes before the MFA check, as radosgw's refusal
// does. One that op.Run's admin override passes still meets the check, so an
// admin needs the owner's code too, where radosgw returns that refusal before
// its check and its override then lets the delete through without one.
// ERR_MFA_REQUIRED is no access denial op.Run overrides. The governance
// bypass, bypass_perm, is Execute's, for a requester the permission passed.
func (o *DeleteObject) VerifyPermission(ctx context.Context, r *Request) error {
	a := o.Action()
	o.check = deleteCheck{key: r.Object, permit: func(ctx context.Context, r *Request) error {
		return VerifyBucketPermission(ctx, r, a, acl.PermFor(a))
	}}
	err := o.check.verify(ctx, r)
	if IsBeforeVerify(err) || err != nil && !isAccessDenial(err) {
		return err
	}
	o.permitted = err == nil
	if o.Versioned && r.BucketRec.Info.MFAEnabled() && !OwnerMFAVerified(r) {
		return fmt.Errorf("%w: deleting version %q of %s needs the bucket owner's verified x-amz-mfa", ErrMFARequired, r.Object.Instance, r.Object.Name)
	}
	return err
}

// Execute is RGWDeleteObj::execute
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5173-L5330 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5563-L5726 at v20.2.4):
// the delete, versioned on a bucket whose versioning was ever enabled, with
// the requester as a delete marker's owner, as del_op->params.obj_owner is
// s->owner, and the version and delete marker it reports. A missing key or
// version is the 204 RGWDeleteObj_ObjStore_S3::send_response turns -ENOENT
// into
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L3485-L3500 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L3735-L3750 at v20.2.4),
// and a race lost to another write of the object's data is success
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5305-L5307 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5701-L5703 at v20.2.4),
// each with neither header. radosgw's execute reads the object's state,
// following the OLH, ahead of the delete and ignores what the read answers
// unless it checks object lock; the store's delete reads what it needs
// itself, following the OLH where a delete marker's conditions need the
// version current, so the op reads the object only for that check and to hold
// the removal to the version whose tags its permission was checked on
// (deleteUnderLock), whose refusal is the delete's answer. An admin's delete is
// not so held: Run lets it through a policy's refusal, whatever the tags.
func (o *DeleteObject) Execute(ctx context.Context, r *Request) error {
	if r.Object.Name == "" {
		return ErrInvalidArgument
	}
	o.params.MarkerOwner, o.params.MarkerOwnerDisplayName = requesterOwner(r)
	var check *deleteCheck
	if o.permitted && !r.Identity.Admin {
		check = &o.check
	}
	res, err := deleteUnderLock(ctx, r, r.Object, o.params, o.BypassHeader && o.permitted, check, new(storedBucket))
	switch {
	case errors.Is(err, ErrNoSuchKey), errors.Is(err, ErrConcurrentModification):
		return nil
	case err != nil:
		return err
	case res != nil:
		o.VersionID, o.DeleteMarker = res.VersionID, res.DeleteMarker
	}
	return nil
}

// Complete does nothing: the handler logs usage once the response is written.
func (o *DeleteObject) Complete(context.Context, *Request) {}

// requesterOwner is s->owner, the owner the request acts as, which a delete
// marker it writes and an upload it begins name
// (LocalApplier::get_aclowner,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_auth.cc#L1019-L1030 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_auth.cc#L1039-L1050 at v20.2.4):
// the account and its name for an account's user, and otherwise the user
// and its display name.
func requesterOwner(r *Request) (owner meta.Owner, displayName string) {
	id := r.Identity
	switch {
	case id.Owner.User == nil && id.Account != nil:
		return id.Owner, id.Account.Name
	case id.User != nil:
		return id.Owner, id.User.DisplayName
	}
	return id.Owner, ""
}

// parseDate is utime_t::parse_date
// (https://github.com/ceph/ceph/blob/v19.2.6/src/include/utime.h#L397-L502 at v19.2.6
// and v20.2.4) turned into the utime_t its caller builds: a date strptime
// takes as "%Y-%m-%d", alone, with anything but a space or "T" after it
// ignored, or followed by a space or "T" and a time; otherwise "%d.%d",
// seconds and microseconds since the epoch, as sscanf reads them.
func parseDate(date string) (time.Time, bool) {
	date = rgwtext.CString(date)
	tm, rest, ok := strptime.Parse(strptime.Tm{}, date, "%Y-%m-%d")
	if !ok {
		sec, usec, scanned := scanSecUsec(date)
		if !scanned {
			return time.Time{}, false
		}
		// gmtime_r and internal_timegm give sec back, with no offset.
		return utimeTime(uint64(int64(sec)), uint64(int64(usec))*1000), true //nolint:gosec // the casts radosgw makes
	}
	var (
		gmtoff int64
		nsec   uint64
	)
	if rest != "" && (rest[0] == ' ' || rest[0] == 'T') {
		var clock strptime.Tm
		if clock, gmtoff, nsec, ok = parseDateClock(rest[1:]); !ok {
			return time.Time{}, false
		}
		tm.Hour, tm.Min, tm.Sec = clock.Hour, clock.Min, clock.Sec
	}
	return utimeTime(uint64(tm.Timegm().Unix())-uint64(gmtoff), nsec), true //nolint:gosec // epoch -= gmtoff in uint64_t
}

// parseDateClock is parse_date's time: it copies the first 31 bytes of p
// into a format, overwrites the format's first eight bytes with "%H:%M" and
// "%S" around p's sixth, so that the rest of p, after the seconds, must
// match itself literally; skips a "." and digits after the seconds, which it
// reads as up to nine digits of nanoseconds; and turns a sign that follows
// into "%z". A sign at the format's 31st byte makes radosgw write the
// terminating NUL one byte past the format's end
// (docs/ceph-upstream-bugs.md); the format here has room for it. rgw-go
// refuses a "%" of p's that reaches the format, which radosgw's strptime
// would take for a conversion (docs/differences.md).
func parseDateClock(p string) (clock strptime.Tm, gmtoff int64, nsec uint64, ok bool) {
	var f [33]byte
	copy(f[:31], p)
	copy(f[:5], "%H:%M")
	f[6], f[7] = '%', 'S'
	subsec, q := -1, 8
	if f[q] == '.' {
		subsec, q = 9, 9
		for f[q] != 0 && isCDigit(f[q]) {
			q++
		}
	}
	zone := f[q] == '-' || f[q] == '+'
	if zone {
		f[q], f[q+1], f[q+2] = '%', 'z', 0
	}
	format := string(f[:strings.IndexByte(string(f[:]), 0)])
	for i := range len(format) {
		if format[i] == '%' && i != 0 && i != 3 && i != 6 && (!zone || i != q) {
			return strptime.Tm{}, 0, 0, false
		}
	}
	if clock, _, ok = strptime.Parse(strptime.Tm{}, p, format); !ok {
		return strptime.Tm{}, 0, 0, false
	}
	gmtoff = int64(clock.Gmtoff)
	if subsec >= 0 {
		digits := []byte("000000000")
		for i := 0; i < 9 && subsec+i < len(p) && isCDigit(p[subsec+i]); i++ {
			digits[i] = p[subsec+i]
		}
		for _, d := range digits {
			nsec = nsec*10 + uint64(d-'0')
		}
	}
	return clock, gmtoff, nsec, true
}

// scanSecUsec is sscanf(date, "%d.%d", &sec, &usec) == 2.
func scanSecUsec(s string) (sec, usec int32, ok bool) {
	sec, rest, ok := rgwtext.ScanInt(s)
	if !ok {
		return 0, 0, false
	}
	if rest, ok = strings.CutPrefix(rest, "."); !ok {
		return 0, 0, false
	}
	if usec, _, ok = rgwtext.ScanInt(rest); !ok {
		return 0, 0, false
	}
	return sec, usec, true
}

// utimeTime is utime_t(epoch, nsec).to_real_time(): the epoch cut to 32-bit
// seconds and the nanoseconds to 32 bits, as utime_t(time_t, int) stores
// them, then normalized.
func utimeTime(epoch, nsec uint64) time.Time {
	sec, ns := utime(int64(epoch), uint32(nsec)) //nolint:gosec // utime_t keeps 32 bits of each
	return time.Unix(int64(sec), int64(ns)).UTC()
}
