package iso8601_test

import (
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/iso8601"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/strptime"
)

// fromISO8601 is the grammar ceph::from_iso_8601 reads, written apart from
// the reader: a four-digit year, then each next field only after the one
// before it, a time always ending in Z.
var fromISO8601 = regexp.MustCompile(`^(\d{4})(?:-(\d{2})(?:-(\d{2})(?:T(\d{2})(?::(\d{2})(?::(\d{2})(?:\.(\d{1,9}))?)?)?Z)?)?)?`)

// calendar is what from_iso_8601 makes of s when what follows its date or
// time is the end of s or, with wsTerminates, C white space: the seconds
// since the epoch, as Go's calendar carries the fields, and the fraction's
// nanoseconds. ok is false for any other text and for a year before 1970.
func calendar(s string, wsTerminates bool) (sec int64, nsec int, ok bool) {
	m := fromISO8601.FindStringSubmatch(s)
	if m == nil {
		return 0, 0, false
	}
	if rest := s[len(m[0]):]; rest != "" && (!wsTerminates || !strings.ContainsRune(" \t\n\v\f\r", rune(rest[0]))) {
		return 0, 0, false
	}
	field := func(i, missing int) int {
		if m[i] == "" {
			return missing
		}
		n, err := strconv.Atoi(m[i])
		if err != nil {
			panic(err)
		}
		return n
	}
	year := field(1, 0)
	if year < 1970 {
		return 0, 0, false
	}
	if m[7] != "" {
		nsec = field(7, 0)
		for range 9 - len(m[7]) {
			nsec *= 10
		}
	}
	return time.Date(year, time.Month(field(2, 1)), field(3, 1), field(4, 0), field(5, 0), field(6, 0), 0, time.UTC).Unix(), nsec, true
}

// FuzzParse reads arbitrary text as from_iso_8601 does, in both its modes.
// Parse and ParseWrapped must not panic and must take exactly the text the
// grammar gives (calendar), to the instant Go's calendar makes of its
// fields: Parse refusing what real_time's u64 nanoseconds cannot hold, and
// ParseWrapped wrapping it and refusing the second before the epoch. Any
// instant real_time holds must format to thirty bytes that both read back
// to it, and a time in that form must format to itself. go test runs the
// seeds; go test -fuzz=FuzzParse explores from them.
func FuzzParse(f *testing.F) {
	for _, seed := range []string{
		"2030", "2030-06", "2030-06-15", "2030-06-15 trailing text", "2030\vx", "2030-06-15T12Z", "2030-06-15T12:30Z",
		"2030-06-15T12:30:45Z", "2030-06-15T12:30:45Z\tx", "2030-06-15T12:30:45.123456789Z", "2030-06-15T12:30:45.5Z x",
		"2030-13-01", "2030-02-31", "2030-06-15T24Z", "2030-06-15T12:30:60Z", "1970", "1970-01-01T00:00:00.000000001Z",
		"2554-07-21T23:34:33.709551615Z", "2554-07-21T23:34:33.709551616Z", "", "203", "20301", "2030-", "2030-6", " 2030-06-15",
		"2030-06-15T", "2030-06-15T12", "2030-06-15T12:30:45", "2030-06-15t12:30:45Z", "2030-06-15T12:30:45+01:00",
		"2030-06-15T12:30:45.Z", "2030-06-15T12:30:45.1234567890Z", "2030-06-15Z", "1969-12-31T23:59:59Z", "1969-13", "0000",
		"1970-01-00", "1970-00", "1970-01-00T23:59:59Z", "3000", "9999-12-31T23:59:59.999999999Z", "2030-06-15T12:30:45Z\x00",
		"2600-01-01", "2030-01-01T25:61:61Z", "2030 ", "2030-06\n",
	} {
		f.Add(seed, uint64(0))
	}
	f.Add("", uint64(1<<64-1))
	f.Add("", uint64(1893456000123456789))
	canonical := regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{9}Z$`)
	f.Fuzz(func(t *testing.T, s string, nanos uint64) {
		if len(s) > 256 {
			return
		}
		got, ok := iso8601.Parse(s)
		sec, nsec, valid := calendar(s, true)
		want := time.Unix(sec, int64(nsec)).UTC()
		inRange := valid && !want.Before(time.Unix(0, 0)) && !want.After(meta.MaxRealTime)
		if ok != inRange || ok && (!got.Equal(want) || got.Location() != time.UTC) || !ok && !got.IsZero() {
			t.Fatalf("Parse(%q) is %s, %t, where the grammar gives %s, %t, in range %t", s, got, ok, want, valid, inRange)
		}
		wrapped, ok := iso8601.ParseWrapped(s)
		sec, nsec, valid = calendar(s, false)
		wantWrapped := uint64(sec)*uint64(time.Second) + uint64(nsec) //nolint:gosec // real_time wraps a time it cannot hold
		if valid = valid && sec != -1; ok != valid || ok && wrapped != wantWrapped || !ok && wrapped != 0 {
			t.Fatalf("ParseWrapped(%q) is %d, %t, where the grammar gives %d, %t", s, wrapped, ok, wantWrapped, valid)
		}
		if canonical.MatchString(s) {
			if _, err := time.Parse("2006-01-02T15:04:05.000000000Z", s); err == nil && inRange && iso8601.Format(got) != s {
				t.Fatalf("%q reads as %s, which formats as %q", s, got, iso8601.Format(got))
			}
		}

		at := time.Unix(int64(nanos/1e9), int64(nanos%1e9)).UTC() //nolint:gosec // a u64 of nanoseconds is under 2^35 seconds
		text := iso8601.Format(at)
		back, ok := iso8601.Parse(text)
		rewrapped, wok := iso8601.ParseWrapped(text)
		if !canonical.MatchString(text) || !ok || !back.Equal(at) || !wok || rewrapped != nanos {
			t.Fatalf("%d nanoseconds, %s, format as %q, which reads back as %s, %t and %d, %t", nanos, at, text, back, ok, rewrapped, wok)
		}
	})
}

var (
	// basicForm is a date in parse_iso8601's basic format with every field
	// at its full width, and whatever follows the seconds.
	basicForm = regexp.MustCompile(`(?s)^(\d{4})(\d{2})(\d{2})T(\d{2})(\d{2})(\d{2})(.*)$`)
	// rfc3339UTC is an RFC 3339 date-time in UTC whose fraction, if any, is
	// nanoseconds or coarser. Go's parser takes more: a longer fraction,
	// which it cuts, and a comma before one.
	rfc3339UTC = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d{1,9})?Z$`)
)

// FuzzParseISO8601 reads arbitrary text as radosgw's parse_iso8601 does in
// its two formats. Neither may panic, a refusal returns zero fields, a
// reading keeps every field in strptime's range, and both read text as a C
// string, so nothing after a NUL counts. A date with every field at its
// full width must read alike in the basic format and, with its separators
// added, in the extended one. A date-time Go's time package reads as
// RFC 3339 in UTC, from year 1, must read in the extended format to the
// same instant and fraction. go test runs the seeds; go test
// -fuzz=FuzzParseISO8601 explores from them.
func FuzzParseISO8601(f *testing.F) {
	for _, seed := range []string{
		"2026-09-28T01:02:03Z", "2026-09-28T01:02:03", "2026-09-28 01:02:03", "2026-09-2801:02:03", " 2026-09-28T01:02:03 Z ",
		"2026-9-8T1:2:3", "2026-09-28T 1: 2: 3Z", "2026-09-28T01:02:03.25Z", "2026-09-28T01:02:03.123456789Z",
		"2026-09-28T01:02:03.Z", "2026-09-28T01:02:03.1234567891Z", "2026-09-28T01:02:03.999999999999Z", "2026-09-28T01:02:03.-5Z",
		"2026-09-28T01:02:03. +5Z", "2026-04-31T00:00:00Z", "0000-01-01T00:00:00Z", "2026-09-28T01:02:03Z\x00x", "",
		"2026-09-28T01:02:03+01:00", "2026-09-28T01:02:03.250", "2026-09-28t01:02:03", "2026-13-01T00:00:00Z", "2026-01-01T00:00",
		"2026-01-01", "2026-09-28T01:02:03.1aZ", "2026-09-28T01:02:03.-1Z", "2026-09-28T01:02:03z", "2026-09-28T01:02:03.ZZ",
		"20150830T123600Z", "20150830T123600", "20150830T123600.123Z", "20150830T123600Z ", "20150830T123600.Z",
		"20150830T123600.-2Z", " 20150830T123600Z", "2015830T123600Z", "20150830T123660Z", "20150830T123600Z\x00junk",
		"Sun, 30 Aug 2015 12:36:00 GMT", "20150830T123600.18446744073709551615Z", "20151330T123600Z", "20150830T301259Z",
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if len(s) > 256 {
			return
		}
		ext, extNS, extOK := iso8601.ParseExtended(s)
		basic, basicNS, basicOK := iso8601.ParseBasic(s)
		for _, r := range []struct {
			name string
			tm   strptime.Tm
			ns   uint32
			ok   bool
		}{{"ParseExtended", ext, extNS, extOK}, {"ParseBasic", basic, basicNS, basicOK}} {
			switch tm := r.tm; {
			case !r.ok && (tm != (strptime.Tm{}) || r.ns != 0):
				t.Fatalf("%s(%q) refuses with %+v and %d", r.name, s, tm, r.ns)
			case tm.Year < 0 || tm.Year > 9999 || tm.Mon < 0 || tm.Mon > 11 || tm.Mday < 0 || tm.Mday > 31 ||
				tm.Hour < 0 || tm.Hour > 23 || tm.Min < 0 || tm.Min > 59 || tm.Sec < 0 || tm.Sec > 61 || tm.Gmtoff != 0:
				t.Fatalf("%s(%q) reads as %+v", r.name, s, tm)
			}
		}
		if cut, _, found := strings.Cut(s, "\x00"); found {
			cutExt, cutExtNS, cutExtOK := iso8601.ParseExtended(cut)
			cutBasic, cutBasicNS, cutBasicOK := iso8601.ParseBasic(cut)
			if cutExt != ext || cutExtNS != extNS || cutExtOK != extOK || cutBasic != basic || cutBasicNS != basicNS || cutBasicOK != basicOK {
				t.Fatalf("%q reads past its NUL: %+v, %t and %+v, %t, where %q reads as %+v, %t and %+v, %t",
					s, ext, extOK, basic, basicOK, cut, cutExt, cutExtOK, cutBasic, cutBasicOK)
			}
		}
		if m := basicForm.FindStringSubmatch(s); m != nil {
			spelt := m[1] + "-" + m[2] + "-" + m[3] + "T" + m[4] + ":" + m[5] + ":" + m[6] + m[7]
			if got, ns, ok := iso8601.ParseExtended(spelt); got != basic || ns != basicNS || ok != basicOK {
				t.Fatalf("%q reads as %+v, %d, %t in the basic format, and %q as %+v, %d, %t in the extended one", s, basic, basicNS, basicOK, spelt, got, ns, ok)
			}
		}
		if want, err := time.Parse(time.RFC3339Nano, s); err == nil && want.Year() >= 1 && rfc3339UTC.MatchString(s) {
			if !extOK || !ext.Timegm().Equal(want.Truncate(time.Second)) || int(extNS) != want.Nanosecond() {
				t.Fatalf("ParseExtended(%q) is %+v, %d, %t, where RFC 3339 reads %s", s, ext, extNS, extOK, want)
			}
		}
	})
}
