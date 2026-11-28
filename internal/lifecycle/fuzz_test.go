package lifecycle_test

import (
	"bytes"
	"errors"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// maxFuzzBody is the longest body the target feeds, a sixteenth of
// rgw_max_put_param_size.
const maxFuzzBody = 64 << 10

// maxRefusal is the longest text a refusal may have: three reasons, each
// quoting at most 512 bytes of the body, which strconv.Quote writes as at
// most four bytes each.
const maxRefusal = 8 << 10

// fuzzBodies are the documents the specs parse and refuse: a rule of each
// kind of action and filter, S3's integer forms, the Date forms
// from_iso_8601 reads and S3 refuses, and the documents xmltext refuses.
func fuzzBodies() [][]byte {
	const (
		and     = "<Filter><And><Prefix>p/</Prefix><Tag><Key>b</Key><Value>2</Value></Tag><Tag><Key>a</Key><Value>1</Value></Tag><ArchiveZone/></And></Filter>"
		sizes   = "<Filter><And><ObjectSizeGreaterThan> +0010 </ObjectSizeGreaterThan><ObjectSizeLessThan>9223372036854775807</ObjectSizeLessThan></And></Filter>"
		noncur  = "<NoncurrentVersionExpiration><NoncurrentDays>2147483647</NoncurrentDays><NewerNoncurrentVersions>+03</NewerNoncurrentVersions></NoncurrentVersionExpiration>"
		abort   = "<AbortIncompleteMultipartUpload><DaysAfterInitiation>01</DaysAfterInitiation></AbortIncompleteMultipartUpload>"
		toCold  = "<Transition><Days> 40</Days><StorageClass>GLACIER</StorageClass></Transition>"
		onDate  = "<Transition><Date>2026-01-01T00:00:00.000Z</Date><StorageClass>COLD</StorageClass></Transition>"
		oldCold = "<NoncurrentVersionTransition><NoncurrentDays>-0</NoncurrentDays><StorageClass>COLD</StorageClass></NoncurrentVersionTransition>"
	)
	date := func(d string) string { return "<Expiration><Date>" + d + "</Date></Expiration>" }
	bodies := [][]byte{
		nil,
		lcDoc(),
		lcDoc(lcRule(enabled, noPfx, days1)),
		lcDoc(lcRule("<ID>b</ID>", enabled, noPfx, days1), lcRule("<ID>a</ID>", "<Status>Disabled</Status>", tagged, days1)),
		lcDoc(lcRule("<ID>a</ID>", enabled, noPfx, days1), lcRule("<ID>a</ID>", enabled, noPfx, days1)),
		lcDoc(lcRule("<ID>r</ID>", enabled, and, days1, noncur, toCold, oldCold)),
		lcDoc(lcRule("<ID>r</ID>", enabled, sizes, days1, abort)),
		lcDoc(lcRule(enabled, noPfx, dm, abort)),
		lcDoc(lcRule(enabled, tagged, dm)),
		lcDoc(lcRule(enabled, noPfx, onDate, date("2026-01-01T00:00:00Z\n "))),
		lcDoc(lcRule(enabled, noPfx, toCold, date("2026-01-01T00:00:00Z"))),
		lcDoc(lcRule(enabled, noPfx, "<Expiration><ExpiredObjectDeleteMarker> 0 </ExpiredObjectDeleteMarker></Expiration>", noncur)),
		lcDoc(lcRule(enabled, "<Filter></Filter><Prefix>ignored</Prefix>", days1)),
		lcDoc(lcRule(enabled, "<Prefix>a&amp;b&#13;&lt;</Prefix>", days1)),
		lcDoc(lcRule("<ID>"+strings.Repeat("i", 256)+"</ID>", enabled, noPfx, days1)),
		lcDoc(lcRule(enabled, noPfx, "<Expiration><Days>0</Days></Expiration>")),
		lcDoc(lcRule(enabled, noPfx, "<Expiration><Days>2147483648</Days></Expiration>")),
		lcDoc(lcRule(enabled, noPfx, "<Transition><Days>-1</Days><StorageClass>COLD</StorageClass></Transition>")),
		lcDoc(lcRule(enabled, "<Filter><ObjectSizeGreaterThan>10</ObjectSizeGreaterThan><ObjectSizeLessThan>9</ObjectSizeLessThan></Filter>", days1)),
		lcDoc(lcRule(enabled, "<Filter><ObjectSizeLessThan>-1</ObjectSizeLessThan></Filter>", days1)),
		lcDoc(lcRule(enabled, noPfx, toCold, toCold)),
		[]byte(`<LifecycleConfiguration><Rule>`),
		[]byte(`<BucketLifecycleConfiguration><Rule><Status>Enabled</Status></Rule></BucketLifecycleConfiguration>`),
		[]byte(heavyRule(0, 3, 2)),
		heavyDoc(3, 10, 6),
	}
	for _, d := range []string{
		"2026/01/01", "2026-01-01T00:00:01Z", "2026-01-01T00:00:00.5Z", "2026-01-01T00:00:00", "2026-01-01", "2026",
		"2026-01-01T00Z", "1969-12-31T00:00:00Z", "2600-01-01T00:00:00Z", "2600-01-01T23:34:33.709551616Z",
		"2026-01-01T00:00:00Z later", "2026-13-01T00:00:00Z", "2026-04-31T00:00:00Z", "2027-02-29T00:00:00Z",
		"2026-01-01T24:00:00Z", "2026-01-01T00:00:00+00:00", "2554-07-21T00:00:00Z", "2554-07-22T00:00:00Z", "1970-01-01T00:00:00.000000000Z",
	} {
		bodies = append(bodies, lcDoc(lcRule(enabled, noPfx, date(d))))
	}
	return bodies
}

// s3DateForm is the Date a rule may store: a date, midnight with an optional
// fraction of zeros, Z, and XML whitespace after it alone.
var s3DateForm = regexp.MustCompile(`\A(\d{4}-\d{2}-\d{2})T00:00:00(\.0{1,9})?Z[ \t\r\n]*\z`)

// FuzzParse parses arbitrary bodies under a rule limit. A refusal must be one
// of Parse's three, short however long the body. A configuration Parse
// returns must be one radosgw's worker and S3's clients both read: within
// the limit, its rules in ID order under distinct IDs of at most 255 bytes,
// each with a status and an action, every number in decimal and in range,
// every Date a calendar day's midnight that real_time holds. It must be the
// configuration its own Marshal parses back to, and the one its Encode
// decodes to on both releases, whose bytes Encode writes again.
func FuzzParse(f *testing.F) {
	for _, b := range fuzzBodies() {
		f.Add(b, uint16(lifecycle.DefaultMaxRules))
		f.Add(b, uint16(1))
	}
	f.Fuzz(func(t *testing.T, body []byte, limit uint16) {
		if len(body) > maxFuzzBody {
			return
		}
		maxRules := int(limit)
		c, err := lifecycle.Parse(body, maxRules)
		if err != nil {
			if !errors.Is(err, lifecycle.ErrMalformedXML) && !errors.Is(err, lifecycle.ErrInvalidArgument) && !errors.Is(err, lifecycle.ErrInvalidRequest) {
				t.Fatalf("%q: %v is none of Parse's refusals", body, err)
			}
			if len(err.Error()) > maxRefusal {
				t.Fatalf("%q: a refusal of %d bytes", body, len(err.Error()))
			}
			if len(c.Rules) != 0 {
				t.Fatalf("%q: rules with the refusal %v", body, err)
			}
			return
		}
		if len(c.Rules) == 0 || len(c.Rules) > maxRules {
			t.Fatalf("%q: %d rules under a limit of %d", body, len(c.Rules), maxRules)
		}
		for i := range c.Rules {
			if i > 0 && c.Rules[i-1].ID >= c.Rules[i].ID {
				t.Fatalf("%q: rule %q before rule %q", body, c.Rules[i-1].ID, c.Rules[i].ID)
			}
			checkRule(t, body, &c.Rules[i])
		}

		dumped := lifecycle.Marshal(c)
		back, err := lifecycle.Parse(dumped, maxRules)
		if err != nil || !reflect.DeepEqual(normalize(back), normalize(c)) {
			t.Fatalf("%q: stored as %+v, its dump %q parses as %+v, %v", body, c, dumped, back, err)
		}
		for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
			e := denc.NewEncoder()
			c.Encode(e, rel)
			stored := bytes.Clone(e.Bytes())
			read, err := lifecycle.Decode(stored)
			if err != nil || !reflect.DeepEqual(normalize(read), normalize(c)) {
				t.Fatalf("%q on %s: stored as %+v, read back as %+v, %v", body, rel, c, read, err)
			}
			e = denc.NewEncoder()
			read.Encode(e, rel)
			if !bytes.Equal(e.Bytes(), stored) {
				t.Fatalf("%q on %s: the configuration read back encodes as other bytes", body, rel)
			}
			if got := lifecycle.Marshal(read); !bytes.Equal(got, dumped) {
				t.Fatalf("%q on %s: read back it dumps as %q, not %q", body, rel, got, dumped)
			}
		}
	})
}

// checkRule fails for a rule Parse must not store.
func checkRule(t *testing.T, body []byte, r *lifecycle.Rule) {
	t.Helper()
	bad := func(format string, args ...any) {
		t.Helper()
		t.Fatalf("%q: rule %q: "+format, append([]any{body, r.ID}, args...)...)
	}
	if r.ID == "" || len(r.ID) > 255 {
		bad("an ID of %d bytes", len(r.ID))
	}
	if r.Status != "Enabled" && r.Status != "Disabled" {
		bad("the status %q", r.Status)
	}
	actions := 0
	for _, x := range []struct {
		name string
		x    lifecycle.Expiration
	}{{"Expiration", r.Expiration}, {"NoncurrentVersionExpiration", r.NoncurExpiration}, {"AbortIncompleteMultipartUpload", r.MPExpiration}} {
		if x.x.Days == "" && x.x.Date == "" {
			if x.x.NewerNoncurrent != "" {
				bad("%s holds NewerNoncurrentVersions %q without days", x.name, x.x.NewerNoncurrent)
			}
			continue
		}
		actions++
		if x.x.Days != "" && x.x.Date != "" {
			bad("%s holds Days %q and Date %q", x.name, x.x.Days, x.x.Date)
		}
		if x.x.Days != "" && decimal(t, body, x.name+" Days", x.x.Days, 32) < 1 {
			bad("%s Days %q", x.name, x.x.Days)
		}
		if x.x.Date != "" && (x.name != "Expiration" || !s3Date(x.x.Date)) {
			bad("%s Date %q", x.name, x.x.Date)
		}
		if n := x.x.NewerNoncurrent; n != "" {
			if v := decimal(t, body, "NewerNoncurrentVersions", n, 32); x.name != "NoncurrentVersionExpiration" || v < 1 || v > 100 {
				bad("%s NewerNoncurrentVersions %q", x.name, n)
			}
		}
	}
	if r.DMExpiration {
		actions++
		if r.Expiration != (lifecycle.Expiration{}) {
			bad("a delete marker expiration beside %+v", r.Expiration)
		}
	}
	usesDays, usesDate := r.Expiration.Days != "", r.Expiration.Date != ""
	for class, tr := range r.Transitions {
		actions++
		if tr.StorageClass != class || (tr.Days == "") == (tr.Date == "") {
			bad("the transition %+v under %q", tr, class)
		}
		if tr.Days != "" && decimal(t, body, "Transition Days", tr.Days, 32) < 0 {
			bad("Transition Days %q", tr.Days)
		}
		if tr.Date != "" && !s3Date(tr.Date) {
			bad("Transition Date %q", tr.Date)
		}
		usesDays, usesDate = usesDays || tr.Days != "", usesDate || tr.Date != ""
	}
	if len(r.Transitions) > 0 && usesDays && usesDate {
		bad("days and dates among the expiration and the transitions")
	}
	for class, tr := range r.NoncurTransitions {
		actions++
		if tr.StorageClass != class || tr.Date != "" || tr.Days == "" || decimal(t, body, "NoncurrentDays", tr.Days, 32) < 0 {
			bad("the noncurrent transition %+v under %q", tr, class)
		}
	}
	if actions == 0 {
		bad("no action")
	}

	fl := r.Filter
	gt, lt := int64(-1), int64(-1)
	if fl.SizeGT != "" {
		gt = decimal(t, body, "ObjectSizeGreaterThan", fl.SizeGT, 64)
	}
	if fl.SizeLT != "" {
		lt = decimal(t, body, "ObjectSizeLessThan", fl.SizeLT, 64)
	}
	if (fl.SizeGT != "" && gt < 0) || (fl.SizeLT != "" && lt < 0) || (fl.SizeGT != "" && fl.SizeLT != "" && lt <= gt) {
		bad("the sizes %q and %q", fl.SizeGT, fl.SizeLT)
	}
	if fl.Flags&^lifecycle.FlagArchiveZone != 0 {
		bad("the flags %#x", fl.Flags)
	}
	if !slices.IsSortedFunc(fl.Tags.Tags, func(a, b tags.Tag) int { return strings.Compare(a.Key, b.Key) }) {
		bad("tags out of key order: %v", fl.Tags.Tags)
	}
	if fl.Tags.Len() > 0 && (r.DMExpiration || r.MPExpiration != (lifecycle.Expiration{})) {
		bad("a tag filter on a rule that expires delete markers or aborts uploads")
	}
	if r.Prefix != "" && !reflect.DeepEqual(normalizeFilter(fl), lifecycle.Filter{}) {
		bad("the prefix %q beside the filter %+v", r.Prefix, fl)
	}
}

// decimal is the number s spells, which must be in the decimal form
// strconv writes, within bits.
func decimal(t *testing.T, body []byte, what, s string, bits int) int64 {
	t.Helper()
	v, err := strconv.ParseInt(s, 10, bits)
	if err != nil || strconv.FormatInt(v, 10) != s {
		t.Fatalf("%q: %s stored as %q", body, what, s)
	}
	return v
}

// s3Date reports whether s is S3's Date as the package's doc states it,
// judged with the time package alone: a calendar day's midnight UTC from
// 1970 to real_time's last day, 2554-07-21.
func s3Date(s string) bool {
	m := s3DateForm.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	day, err := time.Parse(time.DateOnly, m[1])
	return err == nil && day.Year() >= 1970 && !day.After(time.Date(2554, 7, 21, 0, 0, 0, 0, time.UTC))
}

// normalize is c with every empty map and slice nil, as reflect.DeepEqual
// tells them apart and the decoders need not.
func normalize(c lifecycle.Configuration) lifecycle.Configuration {
	out := lifecycle.Configuration{Rules: make([]lifecycle.Rule, len(c.Rules))}
	for i, r := range c.Rules {
		r.Filter = normalizeFilter(r.Filter)
		if len(r.Transitions) == 0 {
			r.Transitions = nil
		}
		if len(r.NoncurTransitions) == 0 {
			r.NoncurTransitions = nil
		}
		out.Rules[i] = r
	}
	if len(out.Rules) == 0 {
		out.Rules = nil
	}
	return out
}

func normalizeFilter(f lifecycle.Filter) lifecycle.Filter {
	if len(f.Tags.Tags) == 0 {
		f.Tags.Tags = nil
	}
	return f
}
