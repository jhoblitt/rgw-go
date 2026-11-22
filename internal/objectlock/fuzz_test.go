package objectlock_test

import (
	"errors"
	"reflect"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
)

// maxFuzzBody is the longest body the target feeds.
const maxFuzzBody = 64 << 10

// maxDetail is the longest a refusal's detail may be: radosgw's wording for
// the field, or 128 bytes of the reader's.
const maxDetail = 256

// FuzzParse reads one arbitrary body as each of the three object-lock
// documents. Each refusal must be an *Error of ErrMalformedXML with a short
// detail and no message. A configuration read must be enabled, its rule
// holding a mode radosgw knows and one of Days and Years, and when
// RetentionPeriodValid passes it, as the op requires before it stores one,
// it must be the configuration its own MarshalConfiguration parses back to.
// A retention read must hold a known mode and a date real_time holds, a
// legal hold ON or OFF, and each must be what its own Marshal parses back
// to.
func FuzzParse(f *testing.F) {
	for _, body := range []string{
		"",
		config(enabled),
		`<ObjectLockConfiguration>` + enabled + `</ObjectLockConfiguration>`,
		rule(`<Mode>GOVERNANCE</Mode><Days>30</Days>`),
		rule(`<Mode>COMPLIANCE</Mode><Years>7</Years>`),
		rule(`<Mode>GOVERNANCE</Mode><Days>0</Days>`),
		rule(`<Mode>GOVERNANCE</Mode><Days>-3</Days>`),
		rule(`<Mode>GOVERNANCE</Mode><Days> +2147483647 </Days>`),
		rule(`<Mode>GOVERNANCE</Mode><Days>2147483648</Days>`),
		rule(`<Mode>GOVERNANCE</Mode><Days>1</Days><Years>1</Years>`),
		rule(`<Mode>GOVERNANCE</Mode>`),
		rule(`<Mode>governance</Mode><Days>1</Days>`),
		rule(`<Days>1</Days>`),
		rule(`<Mode>GOVERNANCE</Mode><Days>1d</Days>`),
		rule(`<Mode>GOVERNANCE</Mode><Days></Days>`),
		config(`<ObjectLockEnabled>Disabled</ObjectLockEnabled>`),
		config(enabled + `<Rule/>`),
		config(``),
		retention(`<Mode>GOVERNANCE</Mode><RetainUntilDate>2030-01-01T00:00:00Z</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode><RetainUntilDate>2030-01-01T12:34:56.123456789Z</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode><RetainUntilDate>2030-01-01</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode><RetainUntilDate>2030</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode><RetainUntilDate>2030-13-45T25:61:61Z trailing</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode><RetainUntilDate>2600-01-01T00:00:00Z</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode><RetainUntilDate>1969-12-31T23:59:59Z</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode><RetainUntilDate>2554-07-21T23:34:33.709551615Z</RetainUntilDate>`),
		retention(`<Mode>COMPLIANCE</Mode>`),
		retention(`<Mode>NONE</Mode><RetainUntilDate>2030-01-01T00:00:00Z</RetainUntilDate>`),
		legalHold(`<Status>ON</Status>`),
		legalHold(`<Status>OFF</Status>`),
		legalHold(`<Status>on</Status>`),
		legalHold(``),
		`<LegalHold><Status>ON</Status>`,
	} {
		f.Add([]byte(body))
	}
	f.Fuzz(func(t *testing.T, body []byte) {
		if len(body) > maxFuzzBody {
			return
		}
		l, err := objectlock.ParseConfiguration(body)
		switch {
		case err != nil:
			refused(t, body, err, reflect.DeepEqual(l, meta.ObjectLock{}))
		case !l.Enabled:
			t.Fatalf("%q: a configuration that is not enabled", body)
		case l.Rule != nil:
			r := l.Rule.DefaultRetention
			if (r.Mode != "GOVERNANCE" && r.Mode != "COMPLIANCE") || (r.Days != 0 && r.Years != 0) {
				t.Fatalf("%q: the rule %+v", body, r)
			}
			if !objectlock.RetentionPeriodValid(r) {
				break
			}
			fallthrough
		default:
			dumped := objectlock.MarshalConfiguration(l)
			back, backErr := objectlock.ParseConfiguration(dumped)
			if backErr != nil || !reflect.DeepEqual(back, l) {
				t.Fatalf("%q: stored as %+v, its dump %q parses as %+v, %v", body, l, dumped, back, backErr)
			}
		}

		ret, err := objectlock.ParseRetention(body)
		switch {
		case err != nil:
			refused(t, body, err, ret == meta.ObjectRetention{})
		case ret.Mode != "GOVERNANCE" && ret.Mode != "COMPLIANCE",
			ret.RetainUntil.Before(time.Unix(0, 0)), ret.RetainUntil.After(meta.MaxRealTime), ret.RetainUntil.Location() != time.UTC:
			t.Fatalf("%q: the retention %+v", body, ret)
		default:
			dumped := objectlock.MarshalRetention(ret)
			back, backErr := objectlock.ParseRetention(dumped)
			if backErr != nil || back.Mode != ret.Mode || !back.RetainUntil.Equal(ret.RetainUntil) {
				t.Fatalf("%q: stored as %+v, its dump %q parses as %+v, %v", body, ret, dumped, back, backErr)
			}
		}

		hold, err := objectlock.ParseLegalHold(body)
		switch {
		case err != nil:
			refused(t, body, err, hold == meta.ObjectLegalHold{})
		case hold.Status != "ON" && hold.Status != "OFF":
			t.Fatalf("%q: the legal hold %+v", body, hold)
		default:
			dumped := objectlock.MarshalLegalHold(hold)
			back, backErr := objectlock.ParseLegalHold(dumped)
			if backErr != nil || back != hold {
				t.Fatalf("%q: stored as %+v, its dump %q parses as %+v, %v", body, hold, dumped, back, backErr)
			}
		}
	})
}

// refused fails unless err is the package's refusal of a document: an *Error
// of ErrMalformedXML with no message for the client, a short detail, and the
// zero value beside it.
func refused(t *testing.T, body []byte, err error, zero bool) {
	t.Helper()
	e, ok := errors.AsType[*objectlock.Error](err)
	if !ok || !errors.Is(e.Err, objectlock.ErrMalformedXML) || e.Message != "" || e.Detail == "" || len(e.Detail) > maxDetail || !zero {
		t.Fatalf("%q: %v", body, err)
	}
}
