package denc_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// The operations a script byte names, in FuzzScript's order: append, never
// reorder, or the corpus under testdata/fuzz names other operations.
const (
	opU8 = iota
	opU16
	opU32
	opU64
	opI32
	opI64
	opBool
	opString
	opBytes32
	opRaw
	opTime
	opBeginStruct
	opBeginStructLegacy
	opEndStruct
	opRestOfStruct
	opSlice
	opMap
	opMapLast
	opStringMap
	opOptional
	opFail
	opCount
)

// ref reads Ceph's wire encoding straight from the bytes, sharing no code
// with denc.Decoder, so that FuzzScript holds the Decoder to a second reading
// of the format. err is the denc error a read fails with.
type ref struct {
	b   []byte
	off int
	err error
}

func (r *ref) fail(err error) {
	if r.err == nil {
		r.err = err
	}
}

func (r *ref) take(n int) []byte {
	if r.err != nil {
		return nil
	}
	if n > len(r.b)-r.off {
		r.err = denc.ErrShortBuffer
		return nil
	}
	s := r.b[r.off : r.off+n]
	r.off += n
	return s
}

func (r *ref) uint(size int) uint64 {
	s := r.take(size)
	if s == nil {
		return 0
	}
	var v uint64
	for i := size - 1; i >= 0; i-- {
		v = v<<8 | uint64(s[i])
	}
	return v
}

func (r *ref) u8() uint8   { return uint8(r.uint(1)) }  //nolint:gosec // one byte was read
func (r *ref) u32() uint32 { return uint32(r.uint(4)) } //nolint:gosec // four bytes were read

// prefixed reads a u32 length and that many bytes.
func (r *ref) prefixed() []byte {
	n := r.u32()
	if r.err != nil {
		return nil
	}
	return r.take(int(n))
}

// structEnd reads struct_len and returns where the struct ends.
func (r *ref) structEnd() int {
	n := int(r.u32())
	if r.err != nil {
		return 0
	}
	if n > len(r.b)-r.off {
		r.err = denc.ErrShortBuffer
		return 0
	}
	return r.off + n
}

// frame is one open struct: the Decoder's header for it, the Encoder's frame
// for its re-encoding, where ref has it end (-1 when it carried no length),
// and where the canonical bytes hold its length.
type frame struct {
	h       denc.Header
	ef      denc.Frame
	end     int
	wantLen int
}

// script runs a script's operations against a Decoder and ref at once, and
// re-encodes what the Decoder read.
type script struct {
	t    *testing.T
	ops  []byte
	data []byte
	d    *denc.Decoder
	r    *ref
	e    *denc.Encoder
	// want is the canonical encoding of what ref read: the bytes themselves,
	// but a bool as 0 or 1, a time's nanoseconds carried into its seconds, a
	// struct under the standard header with the length of what was read of
	// it, a map's keys once each and in order.
	want   []byte
	frames []frame
	// copies are the byte slices the Decoder returned.
	copies [][]byte
}

// param is the next script byte, 0 when the script has ended.
func (s *script) param() int {
	if len(s.ops) == 0 {
		return 0
	}
	p := s.ops[0]
	s.ops = s.ops[1:]
	return int(p)
}

func le32(n int) []byte {
	return binary.LittleEndian.AppendUint32(nil, uint32(n)) //nolint:gosec // a count of bytes that were read
}

func (s *script) fixed(size int, read func(*denc.Decoder) uint64, write func(*denc.Encoder, uint64)) {
	got := read(s.d)
	at := s.r.off
	want := s.r.uint(size)
	if s.r.err != nil {
		return
	}
	if got != want {
		s.t.Fatalf("a %d-byte integer at %d read as %#x, the bytes say %#x", size, at, got, want)
	}
	write(s.e, got)
	s.want = append(s.want, s.data[at:at+size]...)
}

func (s *script) begin(h denc.Header, version, compat uint8, end int) {
	if s.r.err != nil {
		return
	}
	if h.Version != version || h.Compat != compat {
		s.t.Fatalf("a header read as version %d compat %d, the bytes say %d and %d", h.Version, h.Compat, version, compat)
	}
	s.want = append(s.want, version, compat, 0, 0, 0, 0)
	s.frames = append(s.frames, frame{h: h, ef: s.e.BeginStruct(h.Version, h.Compat), end: end, wantLen: len(s.want) - 4})
}

func (s *script) endStruct() {
	f := s.frames[len(s.frames)-1]
	s.frames = s.frames[:len(s.frames)-1]
	s.d.EndStruct(f.h)
	if f.end >= 0 && s.r.err == nil {
		if s.r.off > f.end {
			s.r.fail(denc.ErrOverread)
		} else {
			s.r.off = f.end
		}
	}
	if s.r.err != nil {
		return
	}
	s.e.EndStruct(f.ef)
	binary.LittleEndian.PutUint32(s.want[f.wantLen:], uint32(len(s.want)-f.wantLen-4)) //nolint:gosec // a count of bytes that were read
}

// entries reads a count and that many string keys with u32 or bufferlist
// values as ref reads them, in the order sent.
func (s *script) entries(bufferlist bool) (keys []string, vals [][]byte) {
	n := s.r.u32()
	for i := uint32(0); i < n && s.r.err == nil; i++ {
		k := s.r.prefixed()
		var v []byte
		if bufferlist {
			v = s.r.prefixed()
		} else {
			v = s.r.take(4)
		}
		keys, vals = append(keys, string(k)), append(vals, v)
	}
	return keys, vals
}

// mapOf is the map a decode keeps of keys and vals: the first value of a
// repeated key, or with last the last.
func mapOf(keys []string, vals [][]byte, last bool) map[string][]byte {
	m := map[string][]byte{}
	for i, k := range keys {
		if _, dup := m[k]; !dup || last {
			m[k] = vals[i]
		}
	}
	return m
}

// wantMap appends the canonical encoding of m, whose values are written as
// they are, or under a length with bufferlist.
func (s *script) wantMap(m map[string][]byte, bufferlist bool) {
	s.want = append(s.want, le32(len(m))...)
	for _, k := range slices.Sorted(maps.Keys(m)) {
		s.want = append(append(s.want, le32(len(k))...), k...)
		if bufferlist {
			s.want = append(s.want, le32(len(m[k]))...)
		}
		s.want = append(s.want, m[k]...)
	}
}

func (s *script) u32Map(last bool) {
	before := fuzztest.Allocated()
	var got map[string]uint32
	if last {
		got = denc.DecodeMapLast(s.d, (*denc.Decoder).String, (*denc.Decoder).U32)
	} else {
		got = denc.DecodeMap(s.d, (*denc.Decoder).String, (*denc.Decoder).U32)
	}
	s.bounded(before)
	keys, vals := s.entries(false)
	if s.r.err != nil {
		return
	}
	want := mapOf(keys, vals, last)
	if len(got) != len(want) {
		s.t.Fatalf("a map read with %d keys, the bytes hold %d", len(got), len(want))
	}
	for k, v := range want {
		if g, ok := got[k]; !ok || g != binary.LittleEndian.Uint32(v) {
			s.t.Fatalf("a map's key %q read as %d (%v), the bytes say %d", k, g, ok, binary.LittleEndian.Uint32(v))
		}
	}
	denc.EncodeMap(s.e, got, (*denc.Encoder).String, (*denc.Encoder).U32)
	s.wantMap(want, false)
}

// bounded fails when the process has allocated more since before than a
// decode of the whole input may.
func (s *script) bounded(before uint64) {
	if grew, limit := fuzztest.Allocated()-before, fuzztest.AllocLimit(len(s.data)); grew > limit {
		s.t.Fatalf("a container read from %d bytes allocated %d, more than %d", len(s.data), grew, limit)
	}
}

// step runs one operation. It reports false once the script has ended.
func (s *script) step() bool {
	if len(s.ops) == 0 {
		return false
	}
	op := s.param() % opCount
	switch op {
	case opU8:
		s.fixed(1, func(d *denc.Decoder) uint64 { return uint64(d.U8()) }, func(e *denc.Encoder, v uint64) { e.U8(uint8(v)) }) //nolint:gosec // read as one byte
	case opU16:
		s.fixed(2, func(d *denc.Decoder) uint64 { return uint64(d.U16()) }, func(e *denc.Encoder, v uint64) { e.U16(uint16(v)) }) //nolint:gosec // read as two bytes
	case opU32:
		s.fixed(4, func(d *denc.Decoder) uint64 { return uint64(d.U32()) }, func(e *denc.Encoder, v uint64) { e.U32(uint32(v)) }) //nolint:gosec // read as four bytes
	case opU64:
		s.fixed(8, (*denc.Decoder).U64, (*denc.Encoder).U64)
	case opI32:
		s.fixed(4, func(d *denc.Decoder) uint64 { return uint64(uint32(d.I32())) }, func(e *denc.Encoder, v uint64) { e.I32(int32(uint32(v))) }) //nolint:gosec // two's complement, as the wire has it
	case opI64:
		s.fixed(8, func(d *denc.Decoder) uint64 { return uint64(d.I64()) }, func(e *denc.Encoder, v uint64) { e.I64(int64(v)) }) //nolint:gosec // two's complement, as the wire has it
	case opBool:
		got := s.d.Bool()
		if want := s.r.u8(); s.r.err == nil {
			if got != (want != 0) {
				s.t.Fatalf("the byte %#x read as %v", want, got)
			}
			s.e.Bool(got)
			s.want = append(s.want, map[bool]byte{false: 0, true: 1}[got])
		}
	case opString:
		got := s.d.String()
		if want := s.r.prefixed(); s.r.err == nil {
			if got != string(want) {
				s.t.Fatalf("a string read as %q, the bytes say %q", got, want)
			}
			s.e.String(got)
			s.want = append(append(s.want, le32(len(want))...), want...)
		}
	case opBytes32:
		got := s.d.Bytes32()
		if want := s.r.prefixed(); s.r.err == nil {
			if !bytes.Equal(got, want) || len(want) == 0 && got != nil {
				s.t.Fatalf("a bufferlist read as %x (nil %v), the bytes say %x", got, got == nil, want)
			}
			s.copies = append(s.copies, got)
			s.e.Bytes32(got)
			s.want = append(append(s.want, le32(len(want))...), want...)
		}
	case opRaw:
		n := s.param()
		got := s.d.Raw(n)
		if want := s.r.take(n); s.r.err == nil {
			if !bytes.Equal(got, want) || n == 0 && got != nil {
				s.t.Fatalf("%d raw bytes read as %x (nil %v), the bytes say %x", n, got, got == nil, want)
			}
			s.copies = append(s.copies, got)
			s.e.Raw(got)
			s.want = append(s.want, want...)
		}
	case opTime:
		got := s.d.Time()
		sec, nsec := s.r.u32(), s.r.u32()
		if s.r.err != nil {
			break
		}
		unset := sec == 0 && nsec == 0
		if got.IsZero() != unset || !unset && !got.Equal(time.Unix(int64(sec), int64(nsec))) {
			s.t.Fatalf("%d s %d ns read as %v", sec, nsec, got)
		}
		s.e.Time(got)
		// Seconds are the low 32 bits after the nanoseconds' carry.
		s.want = append(s.want, le32(int(sec+nsec/1e9))...)
		s.want = append(s.want, le32(int(nsec%1e9))...)
	case opBeginStruct:
		maxVersion := uint8(s.param()) //nolint:gosec // one script byte
		h := s.d.BeginStruct(maxVersion)
		version, compat := s.r.u8(), s.r.u8()
		if s.r.err == nil && compat > maxVersion {
			s.r.fail(denc.ErrIncompatible)
		}
		s.begin(h, version, compat, s.r.structEnd())
	case opBeginStructLegacy:
		maxVersion, compatVersion, lenVersion := uint8(s.param()), uint8(s.param()), uint8(s.param()) //nolint:gosec // one script byte each
		skip := s.param() % 8
		h := s.d.BeginStructLegacy(maxVersion, compatVersion, lenVersion, skip)
		version, compat, end := s.r.u8(), uint8(0), -1
		if compatVersion <= version {
			if compat = s.r.u8(); s.r.err == nil && compat > maxVersion {
				s.r.fail(denc.ErrIncompatible)
			}
		} else {
			s.r.take(skip)
		}
		if lenVersion <= version {
			end = s.r.structEnd()
		}
		s.begin(h, version, compat, end)
	case opEndStruct:
		if len(s.frames) > 0 {
			s.endStruct()
		}
	case opRestOfStruct:
		if len(s.frames) == 0 {
			break
		}
		f := s.frames[len(s.frames)-1]
		got := s.d.RestOfStruct(f.h)
		var want []byte
		switch {
		case f.end < 0:
		case s.r.off > f.end:
			s.r.fail(denc.ErrOverread)
		default:
			want = s.r.take(f.end - s.r.off)
		}
		if s.r.err == nil {
			if !bytes.Equal(got, want) || len(want) == 0 && got != nil {
				s.t.Fatalf("the rest of a struct read as %x (nil %v), the bytes say %x", got, got == nil, want)
			}
			s.copies = append(s.copies, got)
			s.e.Raw(got)
			s.want = append(s.want, want...)
		}
	case opSlice:
		before := fuzztest.Allocated()
		got := denc.DecodeSlice(s.d, (*denc.Decoder).String)
		s.bounded(before)
		n := s.r.u32()
		var want []string
		for i := uint32(0); i < n && s.r.err == nil; i++ {
			want = append(want, string(s.r.prefixed()))
		}
		if s.r.err == nil {
			if !slices.Equal(got, want) {
				s.t.Fatalf("a slice read as %q, the bytes say %q", got, want)
			}
			denc.EncodeSlice(s.e, got, (*denc.Encoder).String)
			s.want = append(s.want, le32(len(want))...)
			for _, w := range want {
				s.want = append(append(s.want, le32(len(w))...), w...)
			}
		}
	case opMap:
		s.u32Map(false)
	case opMapLast:
		s.u32Map(true)
	case opStringMap:
		before := fuzztest.Allocated()
		got := denc.DecodeStringMap(s.d)
		s.bounded(before)
		keys, vals := s.entries(true)
		if s.r.err != nil {
			break
		}
		want := mapOf(keys, vals, false)
		if len(got) != len(want) {
			s.t.Fatalf("an attr map read with %d keys, the bytes hold %d", len(got), len(want))
		}
		for k, v := range want {
			if g, ok := got[k]; !ok || !bytes.Equal(g, v) {
				s.t.Fatalf("an attr map's key %q read as %x (%v), the bytes say %x", k, g, ok, v)
			}
			s.copies = append(s.copies, got[k])
		}
		denc.EncodeStringMap(s.e, got)
		s.wantMap(want, true)
	case opOptional:
		got := denc.DecodeOptional(s.d, (*denc.Decoder).U32)
		present := s.r.u8() != 0
		var want uint32
		if present {
			want = s.r.u32()
		}
		if s.r.err != nil {
			break
		}
		if (got != nil) != present || present && *got != want {
			s.t.Fatalf("an optional read as %v, the bytes say present %v, %d", got, present, want)
		}
		denc.EncodeOptional(s.e, got, (*denc.Encoder).U32)
		if s.want = append(s.want, map[bool]byte{false: 0, true: 1}[present]); present {
			s.want = append(s.want, le32(int(want))...)
		}
	case opFail:
		s.d.Fail(denc.ErrMalformed)
		s.r.fail(denc.ErrMalformed)
	}
	return true
}

// agree fails when the Decoder and ref disagree on whether the reads so far
// failed, or on the error.
func (s *script) agree() {
	switch err := s.d.Err(); {
	case err == nil && s.r.err != nil:
		s.t.Fatalf("the Decoder read on at %d where the bytes give %v", s.d.Offset(), s.r.err)
	case err != nil && !errors.Is(err, s.r.err):
		s.t.Fatalf("the Decoder failed with %v where the bytes give %v", err, s.r.err)
	case s.d.Offset() > len(s.data):
		s.t.Fatalf("the Decoder is at %d of %d bytes", s.d.Offset(), len(s.data))
	case err == nil && s.d.Offset() != s.r.off:
		s.t.Fatalf("the Decoder is at %d, the bytes read end at %d", s.d.Offset(), s.r.off)
	}
}

// sticky checks that a failed Decoder stays where it failed: every later
// read returns its zero value, reads nothing and keeps the first error.
func (s *script) sticky() {
	d, first, at := s.d, s.d.Err(), s.d.Offset()
	zero := d.U8() == 0 && d.U16() == 0 && d.U32() == 0 && d.U64() == 0 && d.I32() == 0 && d.I64() == 0 &&
		!d.Bool() && d.String() == "" && d.Bytes32() == nil && d.Raw(1) == nil && d.Time().IsZero() &&
		d.BeginStruct(255) == denc.Header{} && d.BeginStructLegacy(255, 0, 0, 1) == denc.Header{} &&
		d.RestOfStruct(denc.Header{}) == nil && denc.DecodeSlice(d, (*denc.Decoder).String) == nil &&
		denc.DecodeMap(d, (*denc.Decoder).String, (*denc.Decoder).U32) == nil &&
		denc.DecodeMapLast(d, (*denc.Decoder).String, (*denc.Decoder).U32) == nil &&
		denc.DecodeStringMap(d) == nil && denc.DecodeOptional(d, (*denc.Decoder).U32) == nil
	d.EndStruct(denc.Header{})
	d.Fail(denc.ErrIncompatible)
	if !zero || d.Offset() != at || d.Err() != first { //nolint:errorlint // the first error itself must stay, not one like it
		s.t.Fatalf("after failing with %v at %d, a read returned a value, moved to %d or left %v", first, at, d.Offset(), d.Err())
	}
}

// FuzzScript reads arbitrary bytes with a Decoder under a script of
// operations, one script byte each and a few more for an operation's
// arguments, and holds every read to ref's reading of the same bytes: the
// same value, the same offset, and a failure exactly where the bytes are
// short, a compat is newer than the decoder, a struct is read past its end
// or the script fails it. A Decoder that failed stays failed. A container
// allocates within fuzztest's bound whatever count it is sent. The slices
// returned are copies. What was read is written back with an Encoder, and
// the bytes must be the canonical form of the bytes read: the byte
// round-trip, exact for an input already in that form. go test runs the
// seeds; go test -fuzz=FuzzScript explores from them.
func FuzzScript(f *testing.F) {
	for _, seed := range []struct{ ops, data []byte }{
		{[]byte{opU8}, []byte{0xAB}},
		{[]byte{opU16}, []byte{0x34, 0x12}},
		{[]byte{opU32}, []byte{4, 3, 2, 1}},
		{[]byte{opU64}, []byte{8, 7, 6, 5, 4, 3, 2, 1}},
		{[]byte{opI32}, []byte{0xFE, 0xFF, 0xFF, 0xFF}},
		{[]byte{opI64}, []byte{0xFE, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF, 0xFF}},
		{[]byte{opBool, opBool, opBool}, []byte{1, 0, 7}},
		{[]byte{opString, opString}, []byte{2, 0, 0, 0, 'a', 'b', 0, 0, 0, 0}},
		{[]byte{opString}, []byte{5, 0, 0, 0, 'a'}},
		{[]byte{opBytes32, opRaw, 1}, []byte{1, 0, 0, 0, 9, 8}},
		{[]byte{opTime, opTime}, []byte{4, 3, 2, 1, 8, 7, 6, 5, 0, 0, 0, 0, 0, 0, 0, 0}},
		{[]byte{opTime}, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0, 0xCA, 0x9A, 0x3B}},
		{[]byte{opU32}, []byte{1, 0}},
		{[]byte{opBeginStruct, 3, opU32, opEndStruct}, []byte{3, 1, 4, 0, 0, 0, 0xDD, 0xCC, 0xBB, 0xAA}},
		{[]byte{opBeginStruct, 2, opBeginStruct, 1, opU8, opEndStruct, opU8, opEndStruct}, []byte{2, 1, 8, 0, 0, 0, 1, 1, 1, 0, 0, 0, 0x42, 0x43}},
		{[]byte{opBeginStructLegacy, 4, 2, 2, 3, opString, opEndStruct, opU8}, []byte{4, 2, 5, 0, 0, 0, 1, 0, 0, 0, 'x', 0x99}},
		{[]byte{opBeginStructLegacy, 4, 2, 2, 3, opU8}, []byte{1, 0xA, 0xB, 0xC, 0x99}},
		{[]byte{opBeginStructLegacy, 4, 2, 3, 0, opU8, opEndStruct}, []byte{2, 1, 0x99}},
		{[]byte{opBeginStruct, 3, opU32, opEndStruct}, []byte{5, 1, 8, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}},
		{[]byte{opBeginStruct, 3, opU32, opRestOfStruct, opEndStruct}, []byte{5, 1, 8, 0, 0, 0, 1, 0, 0, 0, 2, 0, 0, 0}},
		{[]byte{opBeginStruct, 3}, []byte{9, 7, 0, 0, 0, 0}},
		{[]byte{opBeginStruct, 1}, []byte{1, 1, 5, 0, 0, 0, 0xFF}},
		{[]byte{opBeginStruct, 1, opU16, opEndStruct}, []byte{1, 1, 1, 0, 0, 0, 0xFF, 0xEE}},
		{[]byte{opBeginStruct, 1, opU8, opFail, opEndStruct}, []byte{1, 1, 4, 0, 0, 0, 0xFF, 0xEE, 0xDD, 0xCC}},
		{[]byte{opSlice}, []byte{2, 0, 0, 0, 1, 0, 0, 0, 'a', 0, 0, 0, 0}},
		{[]byte{opSlice}, []byte{0xFF, 0xFF, 0xFF, 0xFF, 0, 0, 0, 0}},
		{[]byte{opMap}, []byte{2, 0, 0, 0, 1, 0, 0, 0, 'b', 1, 0, 0, 0, 1, 0, 0, 0, 'a', 2, 0, 0, 0}},
		{[]byte{opMap}, []byte{2, 0, 0, 0, 1, 0, 0, 0, 'a', 1, 0, 0, 0, 1, 0, 0, 0, 'a', 2, 0, 0, 0}},
		{[]byte{opMapLast}, []byte{2, 0, 0, 0, 1, 0, 0, 0, 'a', 1, 0, 0, 0, 1, 0, 0, 0, 'a', 2, 0, 0, 0}},
		{[]byte{opStringMap}, []byte{1, 0, 0, 0, 1, 0, 0, 0, 'k', 2, 0, 0, 0, 'v', 'w'}},
		{[]byte{opOptional, opOptional}, []byte{0, 5, 7, 0, 0, 0}},
	} {
		f.Add(seed.ops, seed.data)
	}
	f.Fuzz(func(t *testing.T, ops, data []byte) {
		if len(ops) > 256 || len(data) > fuzztest.MaxInput {
			return
		}
		given := bytes.Clone(data)
		s := &script{t: t, ops: ops, data: data, d: denc.NewDecoder(data), r: &ref{b: data}, e: denc.NewEncoder()}
		for s.r.err == nil && s.step() {
			s.agree()
		}
		for s.r.err == nil && len(s.frames) > 0 {
			s.endStruct()
			s.agree()
		}
		for _, c := range s.copies {
			for i := range c {
				c[i] ^= 0xFF
			}
		}
		if !bytes.Equal(data, given) {
			t.Fatalf("a slice the Decoder returned aliases its input")
		}
		if s.r.err != nil {
			s.sticky()
			return
		}
		if !bytes.Equal(s.e.Bytes(), s.want) {
			t.Fatalf("%x read under %x encodes as %x, not its canonical %x", data[:s.r.off], ops, s.e.Bytes(), s.want)
		}
	})
}
