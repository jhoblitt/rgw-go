package compression_test

import (
	"bytes"
	"errors"
	"io"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// codecs are the codecs a fuzz target's first argument picks from: append,
// never reorder, or the corpus under testdata/fuzz names other codecs.
var codecs = []string{compression.Zlib, compression.Snappy, compression.Zstd, compression.LZ4}

// maxDecoded is the most a fuzzed block may decode to. The decoders' own
// bound is the limit they are given, which a Stream takes from the block
// map, up to MaxBlockLen; the targets keep it small so that a run does not
// spend its time filling a gigabyte.
const maxDecoded = 1 << 20

// encoded is src as codec's encoder writes one block of it.
func encoded(f *testing.F, codec string, src []byte) ([]byte, *int32) {
	f.Helper()
	enc, err := compression.NewEncoder(codec, compression.EncoderOptions{ZlibLevel: 5, ZlibWinsize: -15, ZstdLevel: 1})
	if err != nil {
		f.Fatal(err)
	}
	block, message, err := enc.Encode(nil, src)
	if err != nil {
		f.Fatal(err)
	}
	return block, message
}

// FuzzDecode decodes arbitrary bytes as one stored block of each codec, under
// a limit and a compressor message. The stored bytes of a compressed object
// are read from RADOS like its attrs, so a block is hostile too. A decode
// must not panic. One that fails must fail with ErrCorrupt, and where it is
// a DecodeError with the -1 or -2 radosgw's decompress returns. One that
// succeeds must have decoded no more than the limit into a buffer no larger
// than it, and whatever it decoded, the codec's encoder must write a block
// that decodes to the same bytes. A decode allocates within fuzztest's bound
// for its input, and the limit besides. go test runs the seeds; go test
// -fuzz=FuzzDecode explores from them.
func FuzzDecode(f *testing.F) {
	for i, codec := range codecs {
		for _, src := range [][]byte{nil, []byte("a"), bytes.Repeat([]byte("alpha beta gamma delta "), 64)} {
			block, message := encoded(f, codec, src)
			var m int32
			if message != nil {
				m = *message
			}
			f.Add(uint8(i), block, uint32(len(src)), message != nil, m)                //nolint:gosec // four codecs, and a short plaintext
			f.Add(uint8(i), block, uint32(max(len(src)-1, 0)), message != nil, m)      //nolint:gosec // four codecs, and a short plaintext
			f.Add(uint8(i), block[:len(block)/2], uint32(len(src)), message != nil, m) //nolint:gosec // four codecs, and a short plaintext
		}
		f.Add(uint8(i), []byte(nil), uint32(0), false, int32(0)) //nolint:gosec // four codecs
	}
	// A zlib block of two raw deflate members, a gzip member, and a zlib
	// header that asks for a preset dictionary.
	f.Add(uint8(0), []byte{0, 0x03, 0x00, 0x03, 0x00}, uint32(16), false, int32(0))
	f.Add(uint8(0), []byte{0, 0x1f, 0x8b, 8, 0, 0, 0, 0, 0, 0, 0xff, 0x03, 0, 0, 0, 0, 0, 0, 0, 0, 0}, uint32(16), true, int32(47))
	f.Add(uint8(0), []byte{0, 0x78, 0xbb}, uint32(16), true, int32(15))
	// An lz4 block whose pair table claims more than it holds.
	f.Add(uint8(3), []byte{0xff, 0xff, 0xff, 0xff}, uint32(16), false, int32(0))
	f.Add(uint8(3), []byte{1, 0, 0, 0, 0xff, 0xff, 0xff, 0x7f, 1, 0, 0, 0, 0}, uint32(maxDecoded), false, int32(0))
	f.Fuzz(func(t *testing.T, which uint8, block []byte, limit uint32, hasMessage bool, message int32) {
		if len(block) > fuzztest.MaxInput {
			return
		}
		codec := codecs[int(which)%len(codecs)]
		dec, err := compression.NewDecoder(codec)
		if err != nil {
			t.Fatal(err)
		}
		lim := int(limit % (maxDecoded + 1))
		var msg *int32
		if hasMessage {
			msg = &message
		}
		before := fuzztest.Allocated()
		out, err := dec.Decode(nil, block, lim, msg)
		if grew, most := fuzztest.Allocated()-before, fuzztest.AllocLimit(len(block))+2*uint64(lim); grew > most { //nolint:gosec // lim is not negative
			t.Fatalf("%s: decoding %d bytes under a limit of %d allocated %d, more than %d", codec, len(block), lim, grew, most)
		}
		if err != nil {
			if !errors.Is(err, compression.ErrCorrupt) {
				t.Fatalf("%s: %x fails with %v, which is not ErrCorrupt", codec, block, err)
			}
			if de, ok := errors.AsType[*compression.DecodeError](err); ok && (de.Codec != codec || de.Ret != -1 && de.Ret != -2) {
				t.Fatalf("%s: %x fails as %s with radosgw's return %d", codec, block, de.Codec, de.Ret)
			}
			return
		}
		if len(out) > lim || cap(out) > lim {
			t.Fatalf("%s: %x decoded %d bytes into a buffer of %d under a limit of %d", codec, block, len(out), cap(out), lim)
		}
		enc, err := compression.NewEncoder(codec, compression.EncoderOptions{ZlibLevel: 5, ZlibWinsize: -15, ZstdLevel: 1})
		if err != nil {
			t.Fatal(err)
		}
		again, again2, err := enc.Encode(nil, out)
		if err != nil {
			t.Fatalf("%s: the %d bytes %x decoded to do not encode: %v", codec, len(out), block, err)
		}
		back, err := dec.Decode(nil, again, len(out), again2)
		if err != nil || !bytes.Equal(back, out) {
			t.Fatalf("%s: the %d bytes %x decoded to encode as %x, which decodes to %d bytes, %v", codec, len(out), block, again, len(back), err)
		}
	})
}

// streamed is what a Stream over a window delivered from stored fed in
// pieces of chunk bytes, and how it ended.
func streamed(dec compression.Decoder, ci meta.CompressionInfo, win compression.Window, stored []byte, chunk int) ([]byte, error) {
	var out bytes.Buffer
	s := compression.NewStream(dec, ci.Blocks, ci.OrigSize, win, ci.CompressorMessage, &out)
	for len(stored) > 0 {
		n := min(chunk, len(stored))
		wrote, err := s.Write(stored[:n])
		if err != nil {
			if _, again := s.Write(stored[:n]); !errors.Is(again, err) {
				return out.Bytes(), errors.Join(err, errors.New("a failed stream took more"))
			}
			if cerr := s.Close(); !errors.Is(cerr, err) {
				return out.Bytes(), errors.Join(err, errors.New("a failed stream closed otherwise"))
			}
			return out.Bytes(), err
		}
		if wrote != n {
			return out.Bytes(), errors.New("a write that did not fail took less than it was given")
		}
		stored = stored[n:]
	}
	return out.Bytes(), s.Close()
}

// FuzzStream reads a range of a compressed object whose block map, the
// decoded user.rgw.compression attr, and stored bytes are both arbitrary,
// as ReadObject reads it: Range picks the blocks, and a Stream decodes the
// stored bytes of that window. Neither may panic. A Stream fails only with
// ErrCorrupt or, at Close, a stream that ended early, and stays failed. It
// delivers no more than the range, the whole range when it succeeds, and the
// same bytes with the same outcome however the stored bytes are split. go
// test runs the seeds; go test -fuzz=FuzzStream explores from them.
func FuzzStream(f *testing.F) {
	src := bytes.Repeat([]byte("alpha beta gamma delta "), 256)
	for i, codec := range codecs {
		ci := meta.CompressionInfo{Type: codec, OrigSize: uint64(len(src))}
		var stored []byte
		for ofs := 0; ofs < len(src); ofs += len(src) / 2 {
			block, message := encoded(f, codec, src[ofs:min(ofs+len(src)/2, len(src))])
			ci.CompressorMessage = message
			ci.Blocks = append(ci.Blocks, meta.CompressionBlock{OldOfs: uint64(ofs), NewOfs: uint64(len(stored)), Len: uint64(len(block))}) //nolint:gosec // offsets into a short plaintext
			stored = append(stored, block...)
		}
		e := denc.NewEncoder()
		ci.Encode(e, denc.Squid)
		f.Add(uint8(i), e.Bytes(), stored, uint64(0), uint64(len(src)), uint16(0))                 //nolint:gosec // four codecs
		f.Add(uint8(i), e.Bytes(), stored, uint64(7), uint64(len(src)/2), uint16(13))              //nolint:gosec // four codecs
		f.Add(uint8(i), e.Bytes(), stored[:len(stored)-1], uint64(0), uint64(len(src)), uint16(1)) //nolint:gosec // four codecs
	}
	f.Add(uint8(1), []byte(nil), []byte(nil), uint64(0), uint64(1), uint16(1))
	f.Fuzz(func(t *testing.T, which uint8, info, stored []byte, ofs, length uint64, chunk uint16) {
		if len(info) > fuzztest.MaxInput || len(stored) > fuzztest.MaxInput {
			return
		}
		d := denc.NewDecoder(info)
		ci := meta.DecodeCompressionInfo(d)
		if d.Err() != nil || ci.OrigSize > maxDecoded {
			return
		}
		for _, b := range ci.Blocks {
			if b.OldOfs > maxDecoded {
				return
			}
		}
		ci.Type = codecs[int(which)%len(codecs)]
		dec, err := compression.NewDecoder(ci.Type)
		if err != nil {
			t.Fatal(err)
		}
		if length == 0 || ofs > ci.OrigSize || length > ci.OrigSize-ofs {
			return
		}
		end := ofs + length - 1
		win, err := compression.Range(ci.Blocks, ofs != 0 || end != ci.OrigSize-1, ofs, end)
		if err != nil {
			if !errors.Is(err, compression.ErrCorrupt) {
				t.Fatalf("Range fails with %v, which is not ErrCorrupt", err)
			}
			return
		}
		if win.First < 0 || win.First > win.Last || win.Last >= len(ci.Blocks) || win.QLen != length {
			t.Fatalf("the window of %d bytes at %d takes blocks %d-%d of %d for %d bytes", length, ofs, win.First, win.Last, len(ci.Blocks), win.QLen)
		}
		// ReadObject refuses a window that ends before it starts or past the
		// stored bytes.
		if win.CompEnd < win.CompOfs || win.CompEnd >= uint64(len(stored)) {
			return
		}
		data := stored[win.CompOfs : win.CompEnd+1]
		before := fuzztest.Allocated()
		whole, werr := streamed(dec, ci, win, data, len(data))
		// A Stream decodes the window a block at a time, so the bound is
		// fuzztest's for the stored bytes it reads, and the decoded bytes
		// besides: every block of the window decodes into the buffer and the
		// range is delivered out of it, both bounded by the object's own
		// OrigSize, which this target keeps under maxDecoded.
		if grew, most := fuzztest.Allocated()-before, fuzztest.AllocLimit(len(data))+2*maxDecoded; grew > most {
			t.Fatalf("a window of %d stored bytes delivering %d allocated %d, more than %d", len(data), length, grew, most)
		}
		pieces, perr := streamed(dec, ci, win, data, int(chunk)%257+1)
		for _, err := range []error{werr, perr} {
			if err != nil && !errors.Is(err, compression.ErrCorrupt) && !errors.Is(err, io.ErrUnexpectedEOF) {
				t.Fatalf("the stream fails with %v", err)
			}
		}
		if (werr == nil) != (perr == nil) || !bytes.Equal(whole, pieces) {
			t.Fatalf("in one piece the stream delivers %d bytes and ends with %v; in pieces of %d, %d bytes and %v",
				len(whole), werr, int(chunk)%257+1, len(pieces), perr)
		}
		if uint64(len(whole)) > length || werr == nil && uint64(len(whole)) != length {
			t.Fatalf("a range of %d bytes delivered %d and ended with %v", length, len(whole), werr)
		}
	})
}
