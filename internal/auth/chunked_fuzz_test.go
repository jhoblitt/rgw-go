package auth

import (
	"bytes"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"testing"
	"testing/iotest"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// fuzzChecksum is the trailer the chunked targets list in x-amz-trailer.
const fuzzChecksum = "x-amz-checksum-crc32"

// chunkedClasses are the classes classifyPayload gives the three aws-chunked
// forms, and a signed form that names a trailer without being one of them.
var chunkedClasses = [...]payloadClass{
	{kind: payloadChunked},
	{kind: payloadChunked, unsignedPayload: true, trailingChecksum: true, unsignedChunked: true},
	{kind: payloadChunked, trailingChecksum: true, trailerSignature: true},
	{kind: payloadChunked, trailingChecksum: true},
}

// chunkedRead is what a chunkedReader over a stream delivers, read size
// bytes at a time to its end, and how it ended, nil for io.EOF.
type chunkedRead struct {
	data     []byte
	err      error
	trailer  string
	hasTrail bool
}

// readChunked reads src to its end as class and checks what any stream may
// deliver: no more than the decoded length, exactly that at io.EOF, an end
// that every later Read repeats, and a refusal that is io.ErrUnexpectedEOF or
// an *op.Error of status 400, 403 or 409. A nil decoded is a payload of
// unknown length, which the first two do not bind.
func readChunked(t *testing.T, src io.Reader, class payloadClass, decoded *uint64, trailer string, size int) chunkedRead {
	t.Helper()
	r := unsizedFor(src, class, trailer)
	if decoded != nil {
		r = chunkedFor(src, class, *decoded, trailer)
	}
	var out chunkedRead
	buf := make([]byte, size)
	for {
		n, err := r.Read(buf)
		out.data = append(out.data, buf[:n]...)
		if decoded != nil && uint64(len(out.data)) > *decoded {
			t.Fatalf("%d bytes delivered of a decoded length of %d", len(out.data), *decoded)
		}
		if err == nil {
			continue
		}
		if !errors.Is(err, io.EOF) {
			out.err = err
		}
		break
	}
	opErr, isOp := errors.AsType[*op.Error](out.err)
	switch {
	case out.err == nil && decoded != nil && uint64(len(out.data)) != *decoded:
		t.Fatalf("io.EOF after %d bytes of a decoded length of %d", len(out.data), *decoded)
	case out.err != nil && !errors.Is(out.err, io.ErrUnexpectedEOF) && !isOp:
		t.Fatalf("the stream ends with %T %v", out.err, out.err)
	case isOp && opErr.Status != 400 && opErr.Status != 403 && opErr.Status != 409:
		t.Fatalf("the stream ends with status %d: %v", opErr.Status, out.err)
	}
	for range 2 {
		n, err := r.Read(buf)
		if n != 0 || out.err == nil && !errors.Is(err, io.EOF) || out.err != nil && fmt.Sprint(err) != fmt.Sprint(out.err) {
			t.Fatalf("a Read after the end %v answers %d, %v", out.err, n, err)
		}
	}
	out.trailer, out.hasTrail = r.Trailer(fuzzChecksum)
	if out.hasTrail && (out.err != nil || !class.trailingChecksum) {
		t.Fatalf("a trailer %q from a stream that ended with %v as %+v", out.trailer, out.err, class)
	}
	return out
}

// framedData is the data of every chunk of stream, read as leniently as any
// aws-chunked reader may: each chunk a hex size, anything after a ';', CRLF,
// the data and CRLF, up to the final chunk or the first line that is none.
// A stricter reader delivers a prefix of it.
func framedData(stream []byte) []byte {
	var out []byte
	rest := stream
	for first := true; ; first = false {
		if !first {
			var ok bool
			if rest, ok = bytes.CutPrefix(rest, []byte("\r\n")); !ok {
				return out
			}
		}
		line, after, ok := bytes.Cut(rest, []byte("\r\n"))
		if !ok {
			return out
		}
		size, _, _ := bytes.Cut(line, []byte(";"))
		n, err := strconv.ParseUint(string(size), 16, 64)
		if err != nil || n == 0 {
			return out
		}
		if n > uint64(len(after)) {
			return append(out, after...)
		}
		out = append(out, after[:n]...)
		rest = after[n:]
	}
}

// FuzzChunkedReader decodes arbitrary bytes as an aws-chunked payload of
// each form. The reader must not panic, must deliver no more than the
// decoded length and exactly that at io.EOF, and must end in io.EOF,
// io.ErrUnexpectedEOF or a 400, 403 or 409 *op.Error that every later Read
// repeats (readChunked). What it delivers must be a prefix of the chunks'
// data (framedData), and both that and its end must be the same however the
// body is read: in reads of the fuzzed size, a byte at a time, and from a
// body that ends as net/http's does, its last bytes together with io.EOF. A
// trailer it keeps must be a line of the stream, one LF before its CRLF or
// none. The same holds of the stream read as a payload of unknown length,
// which must deliver every byte of the chunks at io.EOF, as a decoded length
// of that many bytes does. go test runs the seeds; go
// test -fuzz=FuzzChunkedReader explores from them.
func FuzzChunkedReader(f *testing.F) {
	const sig = ";chunk-signature=0000000000000000000000000000000000000000000000000000000000000000"
	for mode := range uint8(len(chunkedClasses)) {
		f.Add([]byte("b\r\nhello world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\r\n\r\n"), uint64(11), mode, uint16(4))
		f.Add([]byte("b\r\nhello world\r\n0\r\nx-amz-checksum-crc32:DUoRhQ==\n\r\n\r\n"), uint64(11), mode, uint16(4))
		f.Add([]byte("5"+sig+"\r\nhello\r\n0"+sig+"\r\n\r\n"), uint64(5), mode, uint16(64))
		f.Add([]byte("5\r\nhello\r\n6;x=y\r\n world\r\n0\r\n\r\n"), uint64(11), mode, uint16(1))
		f.Add([]byte("0\r\n\r\n"), uint64(0), mode, uint16(1))
		f.Add([]byte(nil), uint64(0), mode, uint16(1))
		f.Add([]byte("5\r\nhello\r\n0\r\n\r\n"), uint64(3), mode, uint16(2))
		f.Add([]byte("ffffffffffffffff\r\nhello"), uint64(1<<63), mode, uint16(8))
		f.Add([]byte("-1\r\nhello\r\n0\r\n\r\n"), uint64(5), mode, uint16(8))
		f.Add([]byte("5\r\nhello\r\n0\r\n"+strings.Repeat("x-amz-checksum-crc32:a\r\n", 60)), uint64(5), mode, uint16(8))
	}
	f.Fuzz(func(t *testing.T, stream []byte, decoded uint64, mode uint8, size uint16) {
		if len(stream) > 16<<10 {
			return
		}
		class := chunkedClasses[int(mode)%len(chunkedClasses)]
		readEachWay(t, stream, class, &decoded, int(size)%8192+1)
		whole := readEachWay(t, stream, class, nil, int(size)%8192+1)
		if whole.err != nil {
			return
		}
		if !bytes.Equal(whole.data, framedData(stream)) {
			t.Fatalf("%q as %+v of unknown length reads to io.EOF as %q, where its chunks hold more", stream, class, whole.data)
		}
		if sized := readEachWay(t, stream, class, new(uint64(len(whole.data))), 4096); !bytes.Equal(sized.data, whole.data) || sized.err != nil {
			t.Fatalf("%q as %+v reads as %q of unknown length and as %q, %v of its own", stream, class, whole.data, sized.data, sized.err)
		}
	})
}

// readEachWay is stream as class read in reads of size bytes, checked as
// FuzzChunkedReader says: against its chunks, and against the other ways a
// body arrives.
func readEachWay(t *testing.T, stream []byte, class payloadClass, decoded *uint64, size int) chunkedRead {
	t.Helper()
	length := "unknown"
	if decoded != nil {
		length = strconv.FormatUint(*decoded, 10)
	}
	bulk := readChunked(t, bytes.NewReader(stream), class, decoded, fuzzChecksum, size)
	if !bytes.HasPrefix(framedData(stream), bulk.data) {
		t.Fatalf("%q as %+v delivers %q, which its chunks do not hold", stream, class, bulk.data)
	}
	line := []byte(fuzzChecksum + ":" + bulk.trailer)
	if bulk.hasTrail && !bytes.Contains(stream, append(line, "\r\n"...)) && !bytes.Contains(stream, append(line, "\n\r\n"...)) {
		t.Fatalf("%q as %+v keeps the trailer %q, which it does not hold", stream, class, bulk.trailer)
	}
	for name, other := range map[string]chunkedRead{
		"a byte at a time":             readChunked(t, iotest.OneByteReader(bytes.NewReader(stream)), class, decoded, fuzzChecksum, 1),
		"with io.EOF on its last read": readChunked(t, &lastWithEOF{rest: stream}, class, decoded, fuzzChecksum, 64<<10),
	} {
		if !bytes.Equal(other.data, bulk.data) || fmt.Sprint(other.err) != fmt.Sprint(bulk.err) || other.trailer != bulk.trailer || other.hasTrail != bulk.hasTrail {
			t.Fatalf("%q as %+v, decoded length %s, reads as %q, %v, trailer %q in reads of %d and as %q, %v, trailer %q %s",
				stream, class, length, bulk.data, bulk.err, bulk.trailer, size, other.data, other.err, other.trailer, name)
		}
	}
	return bulk
}

// FuzzChunkedSigned frames fuzzed data as an aws-chunked payload of each
// form the gateway takes, in chunks of the fuzzed sizes, signed by
// aws-sdk-go-v2's stream signer and, for the trailer, as AWS documents it
// (trailerSig). The reader must deliver the data whole, end in io.EOF and
// keep the checksum trailer the stream carries, also with an LF put before the
// CRLF of the trailer's line, which its signature does not cover twice. It then replaces up to three
// bytes of the stream with up to 48 others: a signed payload the reader
// still reads to io.EOF must deliver the signed data, and one that signs its
// trailer must keep the signed trailer, since nothing else is what the key's
// holder sent. go test runs the seeds; go test -fuzz=FuzzChunkedSigned
// explores from them.
func FuzzChunkedSigned(f *testing.F) {
	for mode := range uint8(3) {
		f.Add([]byte("hello world"), []byte{4, 0}, mode, "DUoRhQ==", uint16(0), uint8(0), []byte(nil))
		f.Add([]byte(nil), []byte(nil), mode, "", uint16(3), uint8(1), []byte("1"))
		f.Add(bytes.Repeat([]byte("abcdefgh"), 512), []byte{255, 255, 0}, mode, "AAAAAA==", uint16(70), uint8(2), []byte("zz"))
		f.Add([]byte("hello"), []byte{9}, mode, "a:b", uint16(1000), uint8(0), []byte("\r\nx-amz-checksum-crc32:x\r\n"))
	}
	seed, err := hex.DecodeString(streamSeed)
	if err != nil {
		f.Fatal(err)
	}
	f.Fuzz(func(t *testing.T, data, sizes []byte, mode uint8, checksum string, pos uint16, del uint8, ins []byte) {
		if len(data) > 8<<10 || len(sizes) > 64 || len(checksum) > 64 || len(ins) > 48 {
			return
		}
		class := chunkedClasses[int(mode)%3]
		signer := v4.NewStreamSigner(testCredentials(), "s3", "us-east-1", seed)
		var stream bytes.Buffer
		last := ""
		frame := func(chunk []byte) {
			sig, err := signer.GetSignature(t.Context(), nil, chunk, streamTime)
			if err != nil {
				t.Fatalf("the reference signer refuses a chunk: %v", err)
			}
			last = hex.EncodeToString(sig)
			ext := chunkSigPrefix + last
			if class.unsignedChunked {
				ext = ""
			}
			fmt.Fprintf(&stream, "%x%s\r\n", len(chunk), ext)
			if len(chunk) > 0 {
				stream.Write(chunk)
				stream.WriteString("\r\n")
			}
		}
		rest := data
		for _, s := range sizes {
			if len(rest) == 0 {
				break
			}
			n := min(int(s)+1, len(rest))
			frame(rest[:n])
			rest = rest[n:]
		}
		if len(rest) > 0 {
			frame(rest)
		}
		frame(nil)
		sent := class.trailingChecksum && printable(checksum)
		canonical, lineEnd := "", 0
		if sent {
			canonical = fuzzChecksum + ":" + checksum + "\n"
			stream.WriteString(fuzzChecksum + ":" + checksum)
			lineEnd = stream.Len()
			stream.WriteString("\r\n")
		}
		if class.trailerSignature {
			stream.WriteString(trailerSignatureHeader + ":" + trailerSig(last, canonical) + "\r\n")
		}
		stream.WriteString("\r\n")

		decoded := uint64(len(data))
		got := readChunked(t, bytes.NewReader(stream.Bytes()), class, &decoded, fuzzChecksum, 4096)
		if got.err != nil || !bytes.Equal(got.data, data) || got.hasTrail != sent || got.trailer != canonicalValue(sent, checksum) {
			t.Fatalf("%q as %+v reads as %q, %v, trailer %q, where %q was framed with the trailer %q", stream.Bytes(), class, got.data, got.err, got.trailer, data, checksum)
		}
		if sent {
			withLF := splice(stream.Bytes(), uint16(lineEnd), 0, []byte("\n")) //nolint:gosec // under 16 KiB
			if lf := readChunked(t, bytes.NewReader(withLF), class, &decoded, fuzzChecksum, 4096); lf.err != nil || !bytes.Equal(lf.data, data) || lf.trailer != checksum || !lf.hasTrail {
				t.Fatalf("%q as %+v reads as %q, %v, trailer %q, where the trailer %q was framed", withLF, class, lf.data, lf.err, lf.trailer, checksum)
			}
		}
		changed := splice(stream.Bytes(), pos, del, ins)
		if class.unsignedChunked || bytes.Equal(changed, stream.Bytes()) {
			return
		}
		for _, length := range []*uint64{&decoded, nil} {
			tampered := readChunked(t, bytes.NewReader(changed), class, length, fuzzChecksum, 4096)
			if tampered.err != nil {
				continue
			}
			if !bytes.Equal(tampered.data, data) || class.trailerSignature && (tampered.hasTrail != sent || tampered.trailer != got.trailer) {
				t.Fatalf("%q, signed as %+v, is changed to %q, which reads to io.EOF as %q with the trailer %q, %t", stream.Bytes(), class, changed, tampered.data, tampered.trailer, tampered.hasTrail)
			}
		}
	})
}

// canonicalValue is the trailer value a stream that sent checksum keeps.
func canonicalValue(sent bool, checksum string) string {
	if !sent {
		return ""
	}
	return checksum
}
