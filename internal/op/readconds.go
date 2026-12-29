package op

import (
	"errors"
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/iso8601"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/rgwtext"
	"github.com/jhoblitt/rgw-go/internal/strptime"
)

// ParseRange is RGWGetObj::parse_range
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L160-L224 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L203-L267 at v20.2.4)
// on a Range header value. It returns ofs and end as radosgw holds them: end
// is -1 for an open range, and ofs is negative for a suffix range. partial
// reports that a range was found, which radosgw answers with 206. A value
// whose unit is not bytes is no range, the whole object with partial false;
// one radosgw refuses is ErrInvalidRange. Like radosgw it takes "bytes="
// anywhere in the value, reads each bound with atoll, so a second range is
// dropped and a non-number reads as 0, and compares the unit from the value's
// first byte however much whitespace precedes the unit
// (docs/ceph-upstream-bugs.md).
func ParseRange(value string) (ofs, end int64, partial bool, err error) {
	rs := rgwtext.CString(value)
	end = -1
	if i := strings.Index(rs, "bytes="); i >= 0 {
		rs = rs[i+len("bytes="):]
	} else {
		pos := 0
		for isCSpace(byteAt(rs, pos)) {
			pos++
		}
		e := pos
		for isCAlpha(byteAt(rs, e)) {
			e++
		}
		if !strncaseEqual(rs, "bytes", e-pos) {
			return 0, -1, false, nil
		}
		for isCSpace(byteAt(rs, e)) {
			e++
		}
		if byteAt(rs, e) != '=' {
			return 0, -1, false, nil
		}
		rs = rs[e+1:]
	}
	ofsStr, endStr, found := strings.Cut(rs, "-")
	if !found {
		return 0, -1, false, ErrInvalidRange
	}
	if endStr != "" {
		end = rgwtext.Atoll(endStr)
		if end < 0 {
			return 0, -1, false, ErrInvalidRange
		}
	}
	if ofsStr != "" {
		ofs = rgwtext.Atoll(ofsStr)
	} else {
		// RFC 2616's suffix-byte-range-spec. radosgw negates whatever end
		// holds, so "bytes=-" takes its initial -1 and starts at byte 1.
		ofs, end = -end, -1
	}
	if end >= 0 && end < ofs {
		return 0, -1, false, ErrInvalidRange
	}
	return ofs, end, true, nil
}

// RangeToOfs is RGWRados::Object::Read::range_to_ofs
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L7002-L7022 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7851-L7871 at v20.2.4):
// it resolves a parsed range against an object of size bytes to its first and
// last byte, and refuses with ErrInvalidRange a range that starts at or past
// the end of a non-empty object. An empty object has no last byte, where
// radosgw leaves end at -1 and sends nothing; RangeToOfs returns its offset
// for both, and the caller takes the length as 0.
func RangeToOfs(size uint64, ofs, end int64) (first, last uint64, err error) {
	n := int64(size) //nolint:gosec // radosgw converts the size to off_t as well
	if ofs < 0 {
		ofs = max(ofs+n, 0)
		end = n - 1
	} else if end < 0 {
		end = n - 1
	}
	if size > 0 {
		if ofs >= n {
			return 0, 0, ErrInvalidRange
		}
		end = min(end, n-1)
	}
	if end < ofs {
		return uint64(ofs), uint64(ofs), nil //nolint:gosec // ofs is not negative here
	}
	return uint64(ofs), uint64(end), nil //nolint:gosec // 0 <= ofs <= end here
}

// ParseHTTPTime is parse_time
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L702-L715 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L715-L728 at v20.2.4),
// which reads If-Modified-Since and If-Unmodified-Since: glibc strptime with
// RFC 850's, asctime's and RFC 1123's formats, the last with a GMT or UTC
// zone or a numeric offset, then ISO 8601 as parse_iso8601 takes it.
// Anything else is ErrInvalidArgument. It keeps radosgw's arithmetic: a
// numeric offset is parsed but not applied, as internal_timegm ignores it,
// and the seconds pass through utime_t's 32 bits, so a date before 1970 or
// after 2106-02-07T06:28:15Z wraps (docs/ceph-upstream-bugs.md).
func ParseHTTPTime(s string) (time.Time, error) {
	s = rgwtext.CString(s)
	tm, ok := parseRFC2616(s)
	var ns uint32
	if !ok {
		tm, ns, ok = iso8601.ParseExtended(s)
	}
	if !ok {
		return time.Time{}, fmt.Errorf("%w: %q is not a date radosgw parses", ErrInvalidArgument, s)
	}
	sec, nsec := utime(tm.Timegm().Unix(), ns)
	return time.Unix(int64(sec), int64(nsec)).UTC(), nil
}

// CheckReadConditions is RGWRados::Object::Read::prepare's conditional block
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6945-L6990 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7793-L7839 at v20.2.4)
// as a copy applies it to its source state st, with the dates as
// RGWCopyObj::init_common parses them through parse_time, ErrInvalidArgument
// when one does not parse. Each condition is nil when its header is absent;
// one present with an empty value is a condition, an empty date failing to
// parse and an empty If-Match matching no ETag, as in radosgw.
func CheckReadConditions(st *ObjectState, ifModifiedSince, ifUnmodifiedSince, ifMatch, ifNoneMatch *string) error {
	c, err := parseReadConds(ifModifiedSince, ifUnmodifiedSince, ifMatch, ifNoneMatch)
	if err != nil {
		return err
	}
	return c.check(st)
}

// readConds are a copy's source conditions once init_common has parsed the
// dates; nil fields are absent headers.
type readConds struct {
	since, unmodSince    *time.Time
	ifMatch, ifNoneMatch *string
}

// parseReadConds is init_common's parse of the two dates.
func parseReadConds(ifModifiedSince, ifUnmodifiedSince, ifMatch, ifNoneMatch *string) (readConds, error) {
	c := readConds{ifMatch: ifMatch, ifNoneMatch: ifNoneMatch}
	for _, d := range []struct {
		in  *string
		out **time.Time
	}{{ifModifiedSince, &c.since}, {ifUnmodifiedSince, &c.unmodSince}} {
		if d.in == nil {
			continue
		}
		t, err := ParseHTTPTime(*d.in)
		if err != nil {
			return readConds{}, err
		}
		*d.out = &t
	}
	return c, nil
}

// check is Read::prepare's comparisons on st: the dates against its mtime in
// whole seconds, If-None-Match turning If-Modified-Since off and If-Match
// turning If-Unmodified-Since off; then the ETag (checkETags). A failed "*" in
// If-None-Match is S3's 412 and not main's 304, which every other failure of
// If-None-Match and If-Modified-Since still is (docs/differences.md, "A copy
// whose If-None-Match is a failed `*` answers 412").
func (c readConds) check(st *ObjectState) error {
	mtime := st.Mtime.Unix()
	if c.since != nil && c.ifNoneMatch == nil && c.since.Unix() >= mtime {
		return ErrNotModified
	}
	if c.unmodSince != nil && c.ifMatch == nil && c.unmodSince.Unix() < mtime {
		return ErrPreconditionFailed
	}
	err := checkETags(st, c.ifMatch, c.ifNoneMatch)
	if errors.Is(err, ErrNotModified) && Unquote(*c.ifNoneMatch) == "*" {
		return ErrPreconditionFailed
	}
	return err
}

// checkETags is Read::prepare's comparisons of If-Match and then
// If-None-Match, nil where absent, with st, an object that exists, as main
// makes them
// (https://github.com/ceph/ceph/blob/beba28f2f4da12bd572325d80469709037009d98/src/rgw/driver/rados/rgw_rados.cc#L7737-L7770).
// Without its quotes, "*" matches st whatever its ETag; any other value matches
// when it starts with the ETag. An object without the attr matches "*" too,
// where main's get_attr fails first, and fails any other value as there, with
// -ENODATA, which the S3 error table lacks.
func checkETags(st *ObjectState, ifMatch, ifNoneMatch *string) error {
	matches := func(cond string) (bool, error) {
		cond = Unquote(cond)
		if cond == "*" {
			return true, nil
		}
		etag, ok := st.Attrs[meta.AttrETag]
		if !ok {
			return false, fmt.Errorf("%w: %s has no etag to compare", ErrUnknown, st.Key.Name)
		}
		return strings.HasPrefix(cond, string(etag)), nil
	}
	if ifMatch != nil {
		if ok, err := matches(*ifMatch); err != nil {
			return err
		} else if !ok {
			return ErrPreconditionFailed
		}
	}
	if ifNoneMatch != nil {
		if ok, err := matches(*ifNoneMatch); err != nil {
			return err
		} else if ok {
			return ErrNotModified
		}
	}
	return nil
}

// CheckIfMatch judges the If-Match of a write, as storeCondition gives it, on
// st, as check_preconditions does
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6673-L6693 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7287-L7307 at v20.2.4):
// unquoted with rgw_string_unquote, it matches when it begins with the stored
// ETag, compared over the ETag's length, so of a list the first ETag alone
// counts. On a missing object it is NoSuchKey.
func CheckIfMatch(ifMatch string, st *ObjectState) error {
	etag, hasETag := st.Attrs[meta.AttrETag]
	switch {
	case ifMatch == "":
		return nil
	case !st.Exists && (ifMatch == "*" || !hasETag):
		return ErrNoSuchKey
	case ifMatch == "*":
		return nil
	case !hasETag || !strings.HasPrefix(Unquote(ifMatch), string(etag)):
		return ErrPreconditionFailed
	}
	return nil
}

// Unquote is rgw_string_unquote
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L518-L533 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L531-L546 at v20.2.4):
// a value that opens with a double quote and, past any trailing spaces,
// closes with one loses both quotes and those spaces.
func Unquote(s string) string {
	if len(s) < 2 || s[0] != '"' {
		return s
	}
	n := len(s)
	for n > 2 && s[n-1] == ' ' {
		n--
	}
	if s[n-1] != '"' {
		return s
	}
	return s[1 : n-1]
}

// fromBase64 is rgw::from_base64
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_b64.h#L61-L80 at v19.2.6
// and v20.2.4), which decodes the SSE-C key headers: the trailing '=' are
// dropped, and boost's decoder skips whitespace, reads any other '=' as a
// zero and drops the bits that do not fill a byte. ok is false where boost
// throws: on a byte outside the alphabet, and on input that ends in
// whitespace or one character into a group of four.
func fromBase64(s string) (out []byte, ok bool) {
	s = strings.TrimRight(s, "=")
	if s == "" {
		return nil, true
	}
	if isCSpace(s[len(s)-1]) {
		return nil, false
	}
	var acc uint32
	bits, n := 0, 0
	out = make([]byte, 0, len(s)*3/4)
	for i := range len(s) {
		c := s[i]
		if isCSpace(c) {
			continue
		}
		v, valid := base64Value(c)
		if !valid {
			return nil, false
		}
		n++
		acc = acc<<6 | uint32(v)
		bits += 6
		if bits >= 8 {
			bits -= 8
			out = append(out, byte(acc>>bits)) //nolint:gosec // the 8 bits above the leftover ones
			acc &= 1<<bits - 1
		}
	}
	if n%4 == 1 {
		return nil, false
	}
	return out, true
}

// base64Value is boost's binary_from_base64 table: the standard alphabet,
// and '=' as 0.
func base64Value(c byte) (byte, bool) {
	switch {
	case c >= 'A' && c <= 'Z':
		return c - 'A', true
	case c >= 'a' && c <= 'z':
		return c - 'a' + 26, true
	case isCDigit(c):
		return c - '0' + 52, true
	case c == '+':
		return 62, true
	case c == '/':
		return 63, true
	case c == '=':
		return 0, true
	default:
		return 0, false
	}
}

// parseRFC2616 is parse_rfc2616
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.cc#L566-L597 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.cc#L579-L610 at v20.2.4):
// RFC 850, asctime, RFC 1123 with a GMT or UTC zone, then RFC 1123 with a
// numeric offset, each from a zeroed struct tm.
func parseRFC2616(s string) (strptime.Tm, bool) {
	if tm, rest, ok := strptime.Parse(strptime.Tm{}, s, "%A, %d-%b-%y %H:%M:%S "); ok && checkGMTEnd(rest) {
		return tm, true
	}
	if tm, rest, ok := strptime.Parse(strptime.Tm{}, s, "%a %b %d %H:%M:%S %Y"); ok && checkStrEnd(rest) {
		return tm, true
	}
	if tm, rest, ok := strptime.Parse(strptime.Tm{}, s, "%a, %d %b %Y %H:%M:%S "); ok && checkGMTEnd(rest) {
		return tm, true
	}
	if tm, rest, ok := strptime.Parse(strptime.Tm{}, s, "%a, %d %b %Y %H:%M:%S %z"); ok && checkStrEnd(rest) {
		return tm, true
	}
	return strptime.Tm{}, false
}

// checkGMTEnd is check_gmt_end: something follows, and past any whitespace
// it starts with GMT or UTC, whatever comes after.
func checkGMTEnd(rest string) bool {
	if rest == "" {
		return false
	}
	rest = strings.TrimLeft(rest, cSpaces)
	return strings.HasPrefix(rest, "GMT") || strings.HasPrefix(rest, "UTC")
}

// checkStrEnd is check_str_end: nothing but whitespace follows.
func checkStrEnd(rest string) bool { return strings.TrimLeft(rest, cSpaces) == "" }

// utime is utime_t(sec, ns) (include/utime.h at v19.2.6 and v20.2.4): the
// seconds cut to 32 bits, and nanoseconds past a second, but not exactly one,
// carried into them up to the 32-bit maximum.
func utime(sec int64, ns uint32) (sec32, nsec uint32) {
	sec32, nsec = uint32(sec), ns //nolint:gosec // utime_t keeps 32 bits of seconds
	if nsec > 1e9 {
		sec32 = uint32(min(uint64(sec32)+uint64(nsec/1e9), math.MaxUint32))
		nsec %= 1e9
	}
	return sec32, nsec
}

// cSpaces is what C's isspace takes in the C locale.
const cSpaces = " \t\n\v\f\r"

func isCSpace(c byte) bool { return strings.IndexByte(cSpaces, c) >= 0 }

func isCAlpha(c byte) bool { return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' }

func isCDigit(c byte) bool { return c >= '0' && c <= '9' }

// byteAt is s[i] as a C string reads it: NUL at and past the end.
func byteAt(s string, i int) byte {
	if i < len(s) {
		return s[i]
	}
	return 0
}

// strncaseEqual is strncasecmp(a, b, n) == 0 over C strings.
func strncaseEqual(a, b string, n int) bool {
	for i := range n {
		ca, cb := byteAt(a, i), byteAt(b, i)
		if lowerASCII(ca) != lowerASCII(cb) {
			return false
		}
		if ca == 0 {
			return true
		}
	}
	return true
}

func lowerASCII(c byte) byte {
	if c >= 'A' && c <= 'Z' {
		return c + 'a' - 'A'
	}
	return c
}
