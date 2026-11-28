// Package fuzztest holds the properties the fuzz targets of denc-encoded types
// share, so that every decoder of bytes read from RADOS is held to the same
// ones. Another gateway or a damaged object may have written those bytes, so
// a decoder takes them for hostile.
package fuzztest

import (
	"bytes"
	"errors"
	"fmt"
	"math"
	"os"
	"reflect"
	"runtime/metrics"
	"slices"
	"testing"
	"time"

	"github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/goldentest"
)

// MaxInput is the longest input Run hands a decoder. No decoder documents a
// limit of its own: each reads what its caller read from RADOS.
const MaxInput = 1 << 16

// A decode may allocate allocSlack bytes plus allocFactor for each byte of
// its input. The slack covers the runtime's own accounting, which counts a
// small allocation when its span is next refilled, so one decode's count
// carries a little of the decode before it. The factor covers a slice of
// structs whose elements each encode in a few bytes, and its growth. A count
// or length taken from the input without a bound passes both at once.
const (
	allocSlack  = 8 << 20
	allocFactor = 512
)

// AllocLimit is the most a decode of n bytes may allocate.
func AllocLimit(n int) uint64 {
	return uint64(allocSlack + allocFactor*n) //nolint:gosec // n is a length
}

// Allocated is the bytes the process has allocated so far, for a target
// that bounds a decode of its own.
func Allocated() uint64 {
	s := [1]metrics.Sample{{Name: "/gc/heap/allocs:bytes"}}
	metrics.Read(s[:])
	return s[0].Value.Uint64()
}

// Target is one decoder a fuzz target runs.
type Target interface {
	// Name is the type's name, ceph-dencoder's where the type has goldens.
	Name() string
	// Zero is the encodings of the type's zero value, to seed a target.
	Zero() [][]byte
	// Check decodes b and returns the first property the decode breaks,
	// allowing what rules names.
	Check(b []byte, rules *Rules) error
}

// Rules are what a package's types are known to lose between decoding a
// value and encoding it, so that Check tells a known loss from a new one.
// Each entry is a decision recorded beside the type it names.
type Rules struct {
	// Dropped returns, by struct type, the names of the fields of a decoded
	// value that its encoder does not write whole on a release. Check does
	// not compare them.
	Dropped map[reflect.Type]func(v any, r denc.Release) []string
	// Unstable reports, by type, a value whose encoding does not decode to
	// one that encodes the same, as Ceph's does not. Check stops at a
	// decoded value holding one anywhere an exported field reaches.
	Unstable map[reflect.Type]func(v any) bool
}

// Fields is a Dropped entry naming fields no targeted release encodes: those
// of a struct version only main writes, or what a decode records of the
// encoding it read.
func Fields(names ...string) func(any, denc.Release) []string {
	return func(any, denc.Release) []string { return names }
}

// SquidFields is a Dropped entry naming fields Tentacle encodes and Squid
// does not.
func SquidFields(names ...string) func(any, denc.Release) []string {
	return func(_ any, r denc.Release) []string {
		if r == denc.Squid {
			return names
		}
		return nil
	}
}

// dropped is the fields of v, a struct, not to compare on r.
func (rules *Rules) dropped(v reflect.Value, r denc.Release) []string {
	if rules == nil || !v.CanInterface() {
		return nil
	}
	if f := rules.Dropped[v.Type()]; f != nil {
		return f(v.Interface(), r)
	}
	return nil
}

var timeType = reflect.TypeFor[time.Time]()

// holdsUnstable reports whether v, or a value an exported field, element or
// pointer of it reaches, is one Unstable names, or a time whose seconds since
// the epoch do not fit the 32 bits Ceph encodes.
func (rules *Rules) holdsUnstable(v reflect.Value) bool {
	if !v.IsValid() {
		return false
	}
	if v.CanInterface() {
		if t, ok := reflect.TypeAssert[time.Time](v); ok {
			return !t.IsZero() && (t.Unix() < 0 || t.Unix() > math.MaxUint32)
		}
		if rules != nil {
			if f := rules.Unstable[v.Type()]; f != nil && f(v.Interface()) {
				return true
			}
		}
	}
	switch v.Kind() {
	case reflect.Pointer, reflect.Interface:
		return !v.IsNil() && rules.holdsUnstable(v.Elem())
	case reflect.Struct:
		for i := range v.NumField() {
			if v.Type().Field(i).IsExported() && rules.holdsUnstable(v.Field(i)) {
				return true
			}
		}
	case reflect.Slice, reflect.Array:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			return false
		}
		for i := range v.Len() {
			if rules.holdsUnstable(v.Index(i)) {
				return true
			}
		}
	case reflect.Map:
		for it := v.MapRange(); it.Next(); {
			if rules.holdsUnstable(it.Key()) || rules.holdsUnstable(it.Value()) {
				return true
			}
		}
	default:
	}
	return false
}

// Encodable is what every stored and request type implements.
type Encodable interface {
	Encode(e *denc.Encoder, r denc.Release)
}

// Codec is a type's decoder and, unless the type is only read, its encoder.
type Codec[T any] struct {
	name string
	dec  func(*denc.Decoder) T
	enc  func(*denc.Encoder, T, denc.Release)
}

// Reads returns the Codec of a type no targeted release encodes, which Check
// holds to the properties of a decode alone.
func Reads[T any](name string, dec func(*denc.Decoder) T) *Codec[T] {
	return &Codec[T]{name: name, dec: dec}
}

// Of returns the Codec of a type that encodes itself.
func Of[T Encodable](name string, dec func(*denc.Decoder) T) *Codec[T] {
	return OfFunc(name, dec, func(e *denc.Encoder, v T, r denc.Release) { v.Encode(e, r) })
}

// OfFunc returns the Codec of a type encoded by enc.
func OfFunc[T any](name string, dec func(*denc.Decoder) T, enc func(*denc.Encoder, T, denc.Release)) *Codec[T] {
	return &Codec[T]{name: name, dec: dec, enc: enc}
}

// Name is the name the Codec was made with.
func (c *Codec[T]) Name() string { return c.name }

// Zero is the zero value's encoding on each release, a seed that takes a
// decoder without goldens past its framing. It is nil for a type that is
// only read, and for one whose encoder cannot write its zero value.
func (c *Codec[T]) Zero() (seeds [][]byte) {
	if c.enc == nil {
		return nil
	}
	defer func() {
		if recover() != nil {
			seeds = nil
		}
	}()
	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		var zero T
		e := denc.NewEncoder()
		c.enc(e, zero, r)
		if len(seeds) == 0 || !bytes.Equal(seeds[0], e.Bytes()) {
			seeds = append(seeds, e.Bytes())
		}
	}
	return seeds
}

// Check decodes b. The decode must read no more than b, allocate within
// AllocLimit, and fail only with one of denc's errors. One that succeeds must
// read the same value from the bytes it consumed alone. Its value must then
// encode, on each release, to bytes that decode whole and encode to
// themselves: the byte round-trip, encode(decode(e)) == e, holds for every e
// the encoder writes. It cannot hold for every b a decoder accepts, since
// Ceph's decoders, and these, accept older struct versions, newer ones whose
// compat allows it, fields past the struct's known end, any non-zero byte for
// a bool and map entries in any order, all of which radosgw re-encodes in its
// current form as well. The value decoded back must be the one encoded,
// except in the fields rules names as dropped. A value rules names as
// unstable, or one holding a time outside the 32-bit seconds Ceph encodes, is
// held to the decode's properties alone.
func (c *Codec[T]) Check(b []byte, rules *Rules) error {
	before := Allocated()
	d := denc.NewDecoder(b)
	v := c.dec(d)
	if grew, limit := Allocated()-before, AllocLimit(len(b)); grew > limit {
		return fmt.Errorf("%s: decoding %d bytes allocated %d, more than %d: %x", c.name, len(b), grew, limit, clip(b))
	}
	if d.Offset() > len(b) {
		return fmt.Errorf("%s: read %d of %d bytes", c.name, d.Offset(), len(b))
	}
	if err := d.Err(); err != nil {
		if !isDencError(err) {
			return fmt.Errorf("%s: %x fails with %w, which is none of denc's errors", c.name, clip(b), err)
		}
		return nil
	}
	read := b[:d.Offset()]
	d0 := denc.NewDecoder(read)
	v0 := c.dec(d0)
	if err := d0.Err(); err != nil {
		return fmt.Errorf("%s: %x decodes, but not without the bytes after it: %w", c.name, clip(read), err)
	}
	if at := diff(reflect.ValueOf(v), reflect.ValueOf(v0), "", nil, denc.Squid); at != "" || d0.Remaining() != 0 {
		return fmt.Errorf("%s: %x decodes differently without the bytes after it: %d bytes left, differing at %q", c.name, clip(read), d0.Remaining(), at)
	}
	if c.enc == nil {
		return nil
	}
	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		if err := c.stable(v, r, rules); err != nil {
			if rules.holdsUnstable(reflect.ValueOf(v)) {
				return nil
			}
			return fmt.Errorf("%s on %s: %x %w", c.name, r, clip(read), err)
		}
	}
	return nil
}

// stable encodes v for r and checks that the bytes decode whole, to v, and
// encode to themselves.
func (c *Codec[T]) stable(v T, r denc.Release, rules *Rules) error {
	e1 := denc.NewEncoder()
	c.enc(e1, v, r)
	d2 := denc.NewDecoder(e1.Bytes())
	v2 := c.dec(d2)
	if err := d2.Err(); err != nil {
		return fmt.Errorf("encodes as %x, which does not decode: %w", clip(e1.Bytes()), err)
	}
	if d2.Remaining() != 0 {
		return fmt.Errorf("encodes as %x, which leaves %d bytes unread", clip(e1.Bytes()), d2.Remaining())
	}
	e2 := denc.NewEncoder()
	c.enc(e2, v2, r)
	if !bytes.Equal(e1.Bytes(), e2.Bytes()) {
		return fmt.Errorf("encodes as %x, which decodes and encodes as %x", clip(e1.Bytes()), clip(e2.Bytes()))
	}
	if at := diff(reflect.ValueOf(v), reflect.ValueOf(v2), "", rules, r); at != "" {
		return fmt.Errorf("encodes as %x, which decodes to another value, differing at %q", clip(e1.Bytes()), at)
	}
	return nil
}

// Seeds returns each target's seeds, keyed by its index: its zero value's
// encodings and its goldens under dir, a package's testdata, each golden as
// the corpus bytes and as ceph-dencoder's re-encoding of them.
func Seeds(dir string, targets []Target) (map[int][][]byte, error) {
	out := map[int][][]byte{}
	for i, tg := range targets {
		out[i] = tg.Zero()
		cs, err := goldentest.Load(dir, tg.Name())
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			out[i] = append(out[i], c.Bin)
			if !bytes.Equal(c.ReEnc, c.Bin) {
				out[i] = append(out[i], c.ReEnc)
			}
		}
	}
	return out, nil
}

// Run fuzzes targets, the first argument picking one and the second being its
// input. It seeds each with nothing and with Seeds. A target keeps its index,
// so the corpus under testdata/fuzz names it: append to targets, never
// reorder them.
func Run(f *testing.F, dir string, targets []Target, rules *Rules) {
	f.Helper()
	seeds, err := Seeds(dir, targets)
	if err != nil {
		f.Fatal(err)
	}
	for i := range targets {
		f.Add(uint16(i), []byte(nil)) //nolint:gosec // a package has a few hundred targets at most
		for _, s := range seeds[i] {
			f.Add(uint16(i), s) //nolint:gosec // a package has a few hundred targets at most
		}
	}
	f.Fuzz(func(t *testing.T, which uint16, b []byte) {
		if len(b) > MaxInput {
			return
		}
		if err := targets[int(which)%len(targets)].Check(b, rules); err != nil {
			t.Fatal(err)
		}
	})
}

// FindingsEnv is the environment variable that, when set, runs the specs of
// the fuzz findings no fix has landed for.
const FindingsEnv = "RGW_GO_FUZZ_FINDINGS"

// Unfixed marks the running spec as the reproduction of a fuzz finding no
// fix has landed for. Such a spec states what the fix must make true, so it
// fails until then, and the suites fail on a Pending spec: it is skipped
// instead, unless FindingsEnv is set. The fix removes the call.
func Unfixed(finding string) {
	ginkgo.GinkgoHelper()
	if os.Getenv(FindingsEnv) == "" {
		ginkgo.Skip("fuzz finding not yet fixed: " + finding + "; set " + FindingsEnv + "=1 to run it")
	}
}

// isDencError reports whether err wraps one of the errors denc documents a
// decode to fail with.
func isDencError(err error) bool {
	return errors.Is(err, denc.ErrShortBuffer) || errors.Is(err, denc.ErrIncompatible) ||
		errors.Is(err, denc.ErrOverread) || errors.Is(err, denc.ErrMalformed)
}

// clip is the head of b, short enough to print.
func clip(b []byte) []byte {
	return b[:min(len(b), 512)]
}

// diff walks a and b, two values of one type, and returns the path of the
// first place they differ, "" when they do not. An empty slice or map is the
// nil one, and a float is its bits. Two times are the same when they are the
// same instant. It skips the fields rules names as dropped on r.
func diff(a, b reflect.Value, path string, rules *Rules, r denc.Release) string {
	if a.IsValid() != b.IsValid() {
		return path
	}
	if !a.IsValid() {
		return ""
	}
	differs := func(ne bool) string {
		if ne {
			return path
		}
		return ""
	}
	if a.Type() == timeType && a.CanInterface() && b.CanInterface() {
		ta, oka := reflect.TypeAssert[time.Time](a)
		tb, okb := reflect.TypeAssert[time.Time](b)
		return differs(!oka || !okb || !ta.Equal(tb))
	}
	switch a.Kind() {
	case reflect.Pointer, reflect.Interface:
		if a.IsNil() || b.IsNil() {
			return differs(a.IsNil() != b.IsNil())
		}
		if a.Kind() == reflect.Interface && a.Elem().Type() != b.Elem().Type() {
			return path
		}
		return diff(a.Elem(), b.Elem(), path, rules, r)
	case reflect.Struct:
		dropped := rules.dropped(a, r)
		for i := range a.NumField() {
			name := a.Type().Field(i).Name
			if slices.Contains(dropped, name) {
				continue
			}
			if at := diff(a.Field(i), b.Field(i), path+"."+name, rules, r); at != "" {
				return at
			}
		}
		return ""
	case reflect.Slice, reflect.Array:
		if a.Len() != b.Len() {
			return path + ".len"
		}
		if a.Kind() == reflect.Slice && a.Type().Elem().Kind() == reflect.Uint8 {
			return differs(!bytes.Equal(a.Bytes(), b.Bytes()))
		}
		for i := range a.Len() {
			if at := diff(a.Index(i), b.Index(i), fmt.Sprintf("%s[%d]", path, i), rules, r); at != "" {
				return at
			}
		}
		return ""
	case reflect.Map:
		if a.Len() != b.Len() {
			return path + ".len"
		}
		for it := a.MapRange(); it.Next(); {
			entry := fmt.Sprintf("%s[%v]", path, it.Key())
			bv := b.MapIndex(it.Key())
			if !bv.IsValid() {
				return entry
			}
			if at := diff(it.Value(), bv, entry, rules, r); at != "" {
				return at
			}
		}
		return ""
	case reflect.Float32, reflect.Float64:
		return differs(math.Float64bits(a.Float()) != math.Float64bits(b.Float()))
	case reflect.Complex64, reflect.Complex128:
		return differs(a.Complex() != b.Complex())
	case reflect.Bool:
		return differs(a.Bool() != b.Bool())
	case reflect.Int, reflect.Int8, reflect.Int16, reflect.Int32, reflect.Int64:
		return differs(a.Int() != b.Int())
	case reflect.Uint, reflect.Uint8, reflect.Uint16, reflect.Uint32, reflect.Uint64, reflect.Uintptr:
		return differs(a.Uint() != b.Uint())
	case reflect.String:
		return differs(a.String() != b.String())
	default:
		// A func, chan or unsafe pointer: no stored type holds one.
		return path
	}
}
