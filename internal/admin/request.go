package admin

import (
	"fmt"
	"math/bits"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/strptime"
)

// Args are the query arguments as RGWHTTPArgs holds them, with RESTArgs'
// readers
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L854-L1032 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L859-L1037 at v20.2.4).
// A repeated key keeps its last value: RGWHTTPArgs::append assigns
// val_map[name] = val
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L918-L924 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L931-L937 at v20.2.4),
// the rule auth's query parser follows too.
type Args struct {
	vals map[string]string
	// sys holds the names starting "rgwx-", which append keeps in
	// sys_val_map, where get and exists never look
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L918-L924 at v19.2.6,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L931-L937 at v20.2.4).
	sys map[string]string
	// subs is the set of adminSubResources the query holds, a bit per index
	// in that list. append records only the first in query order
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L962-L975 at v19.2.6),
	// so the op it chooses rests on an order no signature covers; rgw-go
	// keeps the set and chooses from that (docs/differences.md).
	subs uint
	// refusal is the first argument a reader refused, which runChecked
	// answers. The Args of one request share it, so a handler that drops what
	// a reader tells it is refused all the same.
	refusal *refusal
}

// refusal is why an argument is refused, nil when none is.
type refusal struct{ err *op.Error }

// refuse records msg as the refusal, unless one is recorded.
func (a Args) refuse(msg string) {
	if a.refusal.err == nil {
		a.refusal.err = op.ErrInvalidArgument.WithMessage(msg)
	}
}

// adminSubResources are the names RGWHTTPArgs::append takes as admin
// sub-resources. It is an array so that len is a constant and the guard
// below is the compiler's.
var adminSubResources = [...]string{"subuser", "key", "caps", "index", "policy", "quota", "list", "object", "sync"}

// Args.subs holds one bit per index in adminSubResources, so the list must
// fit in a uint. Go makes a shift at or past the operand's width 0, so a
// name past it would set no bit, SubResources would never report it, and
// the method's default op would run for a query naming it: create_user on a
// user PUT, remove_user on a user DELETE. This declaration's length is
// negative, and so will not compile, if the list ever outgrows uint.
var _ [bits.UintSize - len(adminSubResources)]struct{}

// ParseArgs is RGWHTTPArgs::parse
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L848-L898 at v19.2.6):
// each "&"-separated pair is url-decoded whole as a query, so '+' is a
// space and an escaped '=' separates, then split at its first '='; a name
// holding "X-Amz-" has every byte but its dashes lowercased. A pair that does
// not decode is refused: radosgw reads on without its name, or with its value
// cut short (docs/differences.md, "An admin argument that does not decode, or
// that names no one user or bucket, is refused").
func ParseArgs(rawQuery string) Args {
	a := Args{vals: map[string]string{}, sys: map[string]string{}, refusal: &refusal{}}
	if rawQuery == "" {
		return a
	}
	for pair := range strings.SplitSeq(strings.TrimPrefix(rawQuery, "?"), "&") {
		text, ok := rgwtext.URLDecodeOK(pair, true)
		if !ok {
			raw, _, _ := strings.Cut(pair, "=")
			a.refuse(undecodable(raw))
		}
		name, val, _ := strings.Cut(text, "=")
		if strings.Contains(name, "X-Amz-") {
			name = lowerASCII(name)
		}
		if strings.HasPrefix(name, "rgwx-") {
			a.sys[name] = val
		} else {
			a.vals[name] = val
		}
		if i := slices.Index(adminSubResources[:], name); i >= 0 {
			a.subs |= 1 << i
		}
	}
	return a
}

// undecodable is the message for the argument name, whose text is the client's
// and is quoted only when it can be one of an admin argument's names.
func undecodable(name string) string {
	other := func(r rune) bool {
		return (r < 'a' || r > 'z') && (r < 'A' || r > 'Z') && (r < '0' || r > '9') && r != '-' && r != '_'
	}
	if name == "" || len(name) > 64 || strings.ContainsFunc(name, other) {
		return "an argument's name does not decode"
	}
	return "the argument " + name + " does not decode"
}

// Has is RGWHTTPArgs::exists.
func (a Args) Has(name string) bool {
	_, ok := a.vals[name]
	return ok
}

// Get is RGWHTTPArgs::get: the value as the parse decoded it, once.
func (a Args) Get(name string) (string, bool) {
	v, ok := a.vals[name]
	return v, ok
}

// String is RESTArgs::get_string: def when absent, otherwise the value
// url-decoded a second time as a query, so a "+" the parse decoded from
// "%2B" becomes a space
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L854-L871 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L859-L876 at v20.2.4).
// A value the second decoding empties or cuts short is refused.
func (a Args) String(name, def string) (v string, present bool) {
	v, ok := a.vals[name]
	if !ok {
		return def, false
	}
	text, ok := rgwtext.URLDecodeOK(v, true)
	if !ok {
		a.refuse(undecodable(name))
	}
	return text, true
}

// Selector is String for an argument whose absence widens what the request
// acts on: every user, every bucket, no filter, no tenant, no check of the
// bucket's instance. One that is present and empty selects nothing and is
// refused, where radosgw reads it as absent.
func (a Args) Selector(name string) string {
	a.refuseEmpty(name)
	v, _ := a.String(name, "")
	return v
}

// UserSelector is Selector for an argument that names a user, which is empty
// when the user it parses to is: "$" and "$$" have no tenant, no namespace and
// no id, so their string form names every user as "" does.
func (a Args) UserSelector(name string) string {
	v, ok := a.String(name, "")
	if ok && meta.ParseUserID(v).String() == "" {
		a.refuse("the argument " + name + " names no user")
	}
	return v
}

// userOrBucket is the uid and the bucket of a request that acts on every user
// or bucket when it names neither. A uid with a tenant or a namespace and no
// id, "acme$", is no user, and is refused unless a bucket is named beside it.
func (a Args) userOrBucket() (uid, bucket string) {
	uid, bucket = a.UserSelector("uid"), a.Selector("bucket")
	if bucket == "" && a.Has("uid") && meta.ParseUserID(uid).ID == "" {
		a.refuse("the argument uid names no user")
	}
	return uid, bucket
}

// refuseEmpty refuses the argument when it is present and empty, "name" and
// "name=" alike, or is empty to the readers that stop at a NUL.
func (a Args) refuseEmpty(name string) {
	if v, ok := a.vals[name]; ok && rgwtext.CString(v) == "" {
		a.refuse("the argument " + name + " is empty")
	}
}

// Bool is RESTArgs::get_bool
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1002-L1032 at v19.2.6):
// absent is def; empty, "true" in any case and "1" are true; "false" in
// any case and "0" are false; anything else is def and ErrInvalidArgument.
func (a Args) Bool(name string, def bool) (v, present bool, err error) {
	s, ok := a.vals[name]
	if !ok {
		return def, false, nil
	}
	switch c := lowerASCII(rgwtext.CString(s)); {
	case s == "" || c == "true" || s == "1":
		return true, true, nil
	case c == "false" || s == "0":
		return false, true, nil
	}
	return def, true, op.ErrInvalidArgument
}

// Int64 is RESTArgs::get_int64 over stringtoll
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_string.h#L38-L52 at v19.2.6
// and v20.2.4): strtoll, refusing LLONG_MAX and trailing text.
func (a Args) Int64(name string, def int64) (v int64, present bool, err error) {
	return read(a, name, def, rgwtext.StringToLL)
}

// Int32 is RESTArgs::get_int32 over stringtol
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_string.h#L70-L84):
// strtol's 64-bit long, refusing LONG_MAX and trailing text, then
// truncated to 32 bits.
func (a Args) Int32(name string, def int32) (v int32, present bool, err error) {
	return read(a, name, def, rgwtext.StringToL)
}

// Uint64 is RESTArgs::get_uint64 over stringtoull
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_string.h#L54-L68):
// strtoull, which negates a negative value, refusing ULLONG_MAX and
// trailing text.
func (a Args) Uint64(name string, def uint64) (v uint64, present bool, err error) {
	return read(a, name, def, rgwtext.StringToULL)
}

// Uint32 is RESTArgs::get_uint32 over stringtoul
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_string.h#L86-L100):
// strtoul's 64-bit unsigned long, refusing ULONG_MAX and trailing text,
// then truncated to 32 bits.
func (a Args) Uint32(name string, def uint32) (v uint32, present bool, err error) {
	return read(a, name, def, rgwtext.StringToUL)
}

// Epoch is RESTArgs::get_epoch over utime_t::parse_date
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L982-L1000 at v19.2.6;
// https://github.com/ceph/ceph/blob/v19.2.6/src/include/utime.h#L397-L500 at v19.2.6
// and v20.2.4): a date, a date with a time, or "<sec>.<usec>"; anything else
// is ErrInvalidArgument.
func (a Args) Epoch(name string, def uint64) (v uint64, present bool, err error) {
	return read(a, name, def, parseDate)
}

// read is the shape the numeric RESTArgs readers share: def when the
// argument is absent, and def with ErrInvalidArgument when conv refuses it.
func read[T any](a Args, name string, def T, conv func(string) (T, bool)) (v T, present bool, err error) {
	s, ok := a.vals[name]
	if !ok {
		return def, false, nil
	}
	if v, ok = conv(s); !ok {
		return def, true, op.ErrInvalidArgument
	}
	return v, true, nil
}

// nameArgs are the arguments whose value becomes part of a RADOS object
// name: a user's id and tenant, an access key's, an email's and a subuser's
// index, an account's id and name, a bucket's entry point and instance, and
// an object's head, and a period's.
var nameArgs = []string{
	"uid", "tenant", "email", "access-key", "subuser", "account-id",
	"bucket", "bucket-id", "new-bucket-name", "object", "id", "name",
	"realm_id", "period_id",
}

// RefuseNUL is ErrInvalidArgument when an argument in nameArgs, decoded as
// String decodes it for the handlers, holds a NUL, where the C string
// go-ceph hands librados for the name would end. radosgw's
// RESTArgs::get_string keeps the NUL
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L854-L871 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.cc#L859-L876 at v20.2.4),
// and librados's C++ API takes the name whole (docs/differences.md).
func (a Args) RefuseNUL() error {
	for _, name := range nameArgs {
		if strings.IndexByte(rgwtext.URLDecode(a.vals[name], true), 0) >= 0 {
			return fmt.Errorf("%w: a NUL in %s", op.ErrInvalidArgument, name)
		}
	}
	return nil
}

// SubResources are the admin sub-resource names the query holds, in
// adminSubResources' order and never in the query's, nil when none.
func (a Args) SubResources() []string {
	var names []string
	for i, name := range adminSubResources {
		if a.subs&(1<<i) != 0 {
			names = append(names, name)
		}
	}
	return names
}

// lowerASCII is tolower over every byte in the C locale.
func lowerASCII(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + ('a' - 'A')
		}
	}
	return string(b)
}

// parseDate is utime_t::parse_date's epoch
// (https://github.com/ceph/ceph/blob/v19.2.6/src/include/utime.h#L397-L500 at v19.2.6
// and v20.2.4) over glibc's strptime. "%Y-%m-%d" is read first; past it a '
// ' or 'T' introduces the time, read into the same struct tm with a format
// built from the time's own text (timeFormat); anything else after the date
// is ignored. A text that is not a date is "<sec>.<usec>", read with
// sscanf's "%d.%d". The epoch is internal_timegm's less the %z offset.
func parseDate(s string) (uint64, bool) {
	s = rgwtext.CString(s)
	tm, rest, ok := strptime.Parse(strptime.Tm{}, s, "%Y-%m-%d")
	if !ok {
		return secUsec(s)
	}
	if rest != "" && (rest[0] == ' ' || rest[0] == 'T') {
		p := rest[1:]
		if tm, _, ok = strptime.Parse(tm, p, timeFormat(p)); !ok {
			return 0, false
		}
	}
	return uint64(tm.Timegm().Unix() - int64(tm.Gmtoff)), true //nolint:gosec // radosgw casts time_t to uint64_t
}

// timeFormat is the strptime format parse_date builds from the time text p
// in char fmt[32]
// (https://github.com/ceph/ceph/blob/v19.2.6/src/include/utime.h#L413-L437):
// the first 31 bytes of p, with "%H:%M" over bytes 0-4 and "%S" over 6-7,
// so p's sixth byte stays as a literal and every byte from the ninth on
// stays as format text, conversions included. When the ninth byte is '.',
// the digits after it stay literal and a sign where they end becomes "%z",
// which also ends the format. With the sign at byte 30, radosgw writes that
// terminator one byte past the array (docs/ceph-upstream-bugs.md); the
// format it reads is the same.
func timeFormat(p string) string {
	var f [32]byte
	copy(f[:31], p)
	copy(f[0:5], "%H:%M")
	copy(f[6:8], "%S")
	q := 8
	if f[q] == '.' {
		q = 9
		for f[q] != 0 && '0' <= f[q] && f[q] <= '9' {
			q++
		}
	}
	if f[q] == '-' || f[q] == '+' {
		f[q], f[q+1] = '%', 'z'
		if q+2 < len(f) {
			f[q+2] = 0
		}
	}
	return rgwtext.CString(string(f[:]))
}

// secUsec is sscanf(s, "%d.%d", &sec, &usec) == 2, then
// internal_timegm(gmtime_r(sec)), which is sec.
func secUsec(s string) (uint64, bool) {
	sec, rest, ok := rgwtext.ScanInt(s)
	if !ok {
		return 0, false
	}
	if rest, ok = strings.CutPrefix(rest, "."); !ok {
		return 0, false
	}
	if _, _, ok = rgwtext.ScanInt(rest); !ok {
		return 0, false
	}
	return uint64(sec), true //nolint:gosec // radosgw casts time_t to uint64_t
}

// Format is RGWFormat for the admin API.
type Format uint8

// The formats the admin handlers render.
const (
	FormatJSON Format = iota
	FormatXML
	FormatHTML
)

// SelectFormat is RGWHandler_REST::allocate_formatter with the admin
// handlers' default, JSON
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1732-L1764 at v19.2.6;
// RGWHandler_Auth_S3::init,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest_s3.cc#L5130-L5138):
// the format argument when it is exactly "xml", "json" or "html",
// otherwise the Accept header up to its first ';', compared exactly.
func SelectFormat(a Args, accept string) Format {
	switch v, _ := a.Get("format"); v {
	case "xml":
		return FormatXML
	case "json":
		return FormatJSON
	case "html":
		return FormatHTML
	}
	if i := strings.IndexByte(accept, ';'); i >= 0 {
		accept = accept[:i]
	}
	switch accept {
	case "text/xml", "application/xml":
		return FormatXML
	case "application/json":
		return FormatJSON
	case "text/html":
		return FormatHTML
	}
	return FormatJSON
}

// Request is one parsed admin request.
type Request struct {
	// Resource is the manager the path names under the entry: "user",
	// "bucket", "info", ...
	Resource string
	// Sub is the next segment, the metadata section or "period" under realm.
	Sub  string
	Args Args
	// Format is SelectFormat's answer; JSON until the handler selects it,
	// and for a request no handler takes.
	Format Format
}

// managers are the resources radosgw registers under rgw_admin_entry:
// info, usage and account in init_apis
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_appmain.cc#L354-L361 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L363-L370 at v20.2.4),
// and the RADOS driver's register_admin_apis
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L2025-L2036 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L2568-L2579 at v20.2.4).
var managers = []string{"info", "usage", "account", "user", "bucket", "metadata", "log", "config", "realm", "ratelimit"}

// ParseRequest parses path, the decoded URI radosgw picks the manager by,
// under the entry prefix, as RGWRESTMgr::get_resource_mgr walks it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_rest.cc#L1974-L1997 at v19.2.6):
// past the entry, a '/' and a registered resource's exact, case-sensitive
// name, then the end or a '/'. Anything else stays with RGWRESTMgr_Admin,
// which has no handler, and is ErrMethodNotAllowed with Format JSON. The
// segment after the resource is Sub; any further one is ignored, as
// init_from_header leaves it to the object name no admin op reads.
func ParseRequest(path, prefix, rawQuery string) (Request, error) {
	q := Request{Args: ParseArgs(rawQuery)}
	rest, ok := strings.CutPrefix(path, "/"+prefix)
	if !ok {
		return q, op.ErrMethodNotAllowed
	}
	rest, ok = strings.CutPrefix(rest, "/")
	if !ok {
		return q, op.ErrMethodNotAllowed
	}
	resource, rest, _ := strings.Cut(rest, "/")
	if !slices.Contains(managers, resource) {
		return q, op.ErrMethodNotAllowed
	}
	q.Resource = resource
	q.Sub, _, _ = strings.Cut(rest, "/")
	return q, nil
}
