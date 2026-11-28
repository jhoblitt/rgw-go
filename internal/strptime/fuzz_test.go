package strptime_test

import (
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/strptime"
)

// goForms are RFC 7231's three HTTP date forms: the layout Go's time package
// reads each with, the strptime format radosgw's parse_rfc2616 reads it
// with, and the form itself, every field at its full width. Of the dates of
// a form Go takes fewer than glibc does: a second stops at 59 and a day at
// its month's end. Go alone reads more than the form: a sign in a two-digit
// year, a one-digit hour, and a fraction after the seconds, all of which
// glibc refuses, so only a date of the form is compared.
var goForms = []struct {
	layout, format string
	form           *regexp.Regexp
}{
	{
		"Mon, 02 Jan 2006 15:04:05 GMT", "%a, %d %b %Y %H:%M:%S GMT",
		regexp.MustCompile(`^(?i:mon|tue|wed|thu|fri|sat|sun), \d{2} (?i:[a-z]{3}) \d{4} \d{2}:\d{2}:\d{2} GMT$`),
	},
	{
		"Monday, 02-Jan-06 15:04:05 GMT", "%A, %d-%b-%y %H:%M:%S GMT",
		regexp.MustCompile(`^(?i:mon|tues|wednes|thurs|fri|satur|sun)(?i:day), \d{2}-(?i:[a-z]{3})-\d{2} \d{2}:\d{2}:\d{2} GMT$`),
	},
	{
		"Mon Jan _2 15:04:05 2006", "%a %b %d %H:%M:%S %Y",
		regexp.MustCompile(`^(?i:mon|tue|wed|thu|fri|sat|sun) (?i:[a-z]{3}) [ \d]\d \d{2}:\d{2}:\d{2} \d{4}$`),
	},
}

// FuzzParse reads arbitrary text against arbitrary formats. Parse must not
// panic. A failure returns the zero Tm and no rest. A match leaves a suffix
// of the text, every field in the range its conversion gives it, and reads
// the text it consumed alone to the same fields. Fields the format does not
// name keep the values they started with, so a match from one starting Tm
// and a match from another differ only where both kept their own. A date Go's
// time package reads in an HTTP form reads to the same instant in that
// form's strptime format. go test runs the seeds; go test -fuzz=FuzzParse
// explores from them.
func FuzzParse(f *testing.F) {
	for _, seed := range [][2]string{
		{"2012-01-50", "%Y-%m-%d"},
		{"16:7550", "%H:%M5%S"},
		{" 7", "%e"},
		{"1 \t2", "%H%n%M%t"},
		{"%5", "%%%S"},
		{"march APR", "%B %h"},
		{"+02:30", "%z"},
		{"-05", "%z"},
		{"68", "%y"},
		{"24", "%H"},
		{"+023", "%z"},
		{"+0260", "%z"},
		{"1", "%q"},
		{"1", "%H%"},
		{"1", "%j"},
		{"1", "%-d"},
		{"05", "%2S"},
		{"1", "%Od"},
		{"Sun, 30 Aug 2015 12:36:00 GMT", "%a, %d %b %Y %H:%M:%S "},
		{"Sunday, 30-Aug-15 12:36:00 GMT", "%A, %d-%b-%y %H:%M:%S "},
		{"Sun Aug 30 12:36:00 2015", "%a %b %d %H:%M:%S %Y"},
		{"Sat, 29 Oct 2100 19:43:31 +01:30", "%a, %d %b %Y %H:%M:%S %z"},
		{"SunMon Oct 29 19:43:31 1994", "%a %b %d %H:%M:%S %Y"},
		{"MonSun, 27 Sep 2026 01:02:03 GMT", "%a, %d %b %Y %H:%M:%S "},
		{"20150830T123600Z", "%Y%m%dT%H%M%S"},
		{"2026-09-28T 1: 2: 3Z", "%Y-%m-%dT%H:%M:%S"},
		{"0000-1-1", "%Y-%m-%d"},
		{"Z", "%z"},
		{"+99", "%z"},
		{"december", "%b"},
		{"", ""},
		{"", "%n%t "},
	} {
		f.Add(seed[0], seed[1])
	}
	a := strptime.Tm{Year: 1, Mon: 2, Mday: 3, Hour: 4, Min: 5, Sec: 6, Gmtoff: 7}
	b := strptime.Tm{Year: 11, Mon: 10, Mday: 13, Hour: 14, Min: 15, Sec: 16, Gmtoff: 17}
	f.Fuzz(func(t *testing.T, s, format string) {
		if len(s) > 256 || len(format) > 64 {
			return
		}
		for _, form := range goForms {
			want, err := time.Parse(form.layout, s)
			if err != nil || want.Year() < 1 || !form.form.MatchString(s) {
				continue
			}
			if got, rest, ok := strptime.Parse(strptime.Tm{}, s, form.format); !ok || rest != "" || !got.Timegm().Equal(want) {
				t.Fatalf("%q against %q reads as %+v, %q, %t, where Go's %q reads %s", s, form.format, got, rest, ok, form.layout, want)
			}
		}

		tm, rest, ok := strptime.Parse(strptime.Tm{}, s, format)
		if !ok {
			if tm != (strptime.Tm{}) || rest != "" {
				t.Fatalf("%q against %q fails with %+v and %q", s, format, tm, rest)
			}
			return
		}
		switch {
		case !strings.HasSuffix(s, rest):
			t.Fatalf("%q against %q leaves %q", s, format, rest)
		case tm.Year < 0 || tm.Year > 9999 || tm.Mon < 0 || tm.Mon > 11 || tm.Mday < 0 || tm.Mday > 31 ||
			tm.Hour < 0 || tm.Hour > 23 || tm.Min < 0 || tm.Min > 59 || tm.Sec < 0 || tm.Sec > 61 ||
			tm.Gmtoff < -(99*3600+59*60) || tm.Gmtoff > 99*3600+59*60:
			t.Fatalf("%q against %q reads as %+v", s, format, tm)
		}
		consumed := s[:len(s)-len(rest)]
		if again, left, ok := strptime.Parse(strptime.Tm{}, consumed, format); !ok || left != "" || again != tm {
			t.Fatalf("%q against %q reads as %+v, and what it consumed, %q, as %+v, %q, %t", s, format, tm, consumed, again, left, ok)
		}
		fromA, restA, okA := strptime.Parse(a, s, format)
		fromB, restB, okB := strptime.Parse(b, s, format)
		if !okA || !okB || restA != rest || restB != rest {
			t.Fatalf("%q against %q matches from the zero Tm and reads as %q, %t and %q, %t from others", s, format, restA, okA, restB, okB)
		}
		for _, field := range []struct {
			name                   string
			gotA, gotB, wasA, wasB int
		}{
			{"Year", fromA.Year, fromB.Year, a.Year, b.Year},
			{"Mon", fromA.Mon, fromB.Mon, a.Mon, b.Mon},
			{"Mday", fromA.Mday, fromB.Mday, a.Mday, b.Mday},
			{"Hour", fromA.Hour, fromB.Hour, a.Hour, b.Hour},
			{"Min", fromA.Min, fromB.Min, a.Min, b.Min},
			{"Sec", fromA.Sec, fromB.Sec, a.Sec, b.Sec},
			{"Gmtoff", fromA.Gmtoff, fromB.Gmtoff, a.Gmtoff, b.Gmtoff},
		} {
			if field.gotA != field.gotB && (field.gotA != field.wasA || field.gotB != field.wasB) {
				t.Fatalf("%q against %q: %s is %d from %d and %d from %d", s, format, field.name, field.gotA, field.wasA, field.gotB, field.wasB)
			}
		}
	})
}

// FuzzTimegm turns arbitrary fields into an instant. For a date that lands
// in year 1 or later, internal_timegm's arithmetic is the proleptic
// Gregorian calendar's, so the instant is the one Go's time.Date gives the
// same fields, each out of range field carried alike, whatever the zone
// offset. go test runs the seeds; go test -fuzz=FuzzTimegm explores from
// them.
func FuzzTimegm(f *testing.F) {
	f.Add(int32(2015), int32(3), int32(31), int32(0), int32(0), int32(0), int32(0))
	f.Add(int32(2024), int32(13), int32(29), int32(0), int32(0), int32(0), int32(3600))
	f.Add(int32(2024), int32(-11), int32(29), int32(25), int32(61), int32(61), int32(0))
	f.Add(int32(1970), int32(0), int32(1), int32(0), int32(0), int32(0), int32(0))
	f.Add(int32(1), int32(0), int32(1), int32(0), int32(0), int32(-1), int32(0))
	f.Add(int32(9999), int32(11), int32(31), int32(23), int32(59), int32(60), int32(0))
	f.Add(int32(2100), int32(1), int32(29), int32(0), int32(0), int32(0), int32(0))
	f.Fuzz(func(t *testing.T, year, mon, mday, hour, minute, sec, gmtoff int32) {
		if year < -100000 || year > 100000 {
			return
		}
		want := time.Date(int(year), time.Month(int(mon)+1), int(mday), int(hour), int(minute), int(sec), 0, time.UTC)
		if time.Date(int(year), time.Month(int(mon)+1), 1, 0, 0, 0, 0, time.UTC).Year() < 1 {
			return
		}
		tm := strptime.Tm{Year: int(year), Mon: int(mon), Mday: int(mday), Hour: int(hour), Min: int(minute), Sec: int(sec), Gmtoff: int(gmtoff)}
		if got := tm.Timegm(); !got.Equal(want) || got.Location() != time.UTC {
			t.Fatalf("%+v is %s (%d), where the calendar gives %s (%d)", tm, got, got.Unix(), want, want.Unix())
		}
	})
}
