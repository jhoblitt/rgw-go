package frontend_test

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"net/textproto"
	"testing"

	"github.com/jhoblitt/rgw-go/internal/frontend"
)

// scanSplit feeds p to f in reads of the lengths splits names in turn, the
// whole of the rest once they run out.
func scanSplit(f *frontend.Framing, p, splits []byte) {
	for _, n := range splits {
		k := min(int(n), len(p))
		f.Scan(p[:k])
		p = p[k:]
	}
	f.Scan(p)
}

// linesNaming counts the lines of stream that begin with prefix in any case.
func linesNaming(stream []byte, prefix string) uint64 {
	var n uint64
	for line := range bytes.SplitSeq(stream, []byte("\n")) {
		if len(line) >= len(prefix) && bytes.EqualFold(line[:len(prefix)], []byte(prefix)) {
			n++
		}
	}
	return n
}

// framingSeeds are the streams both targets start from: every request the
// specs send, and the near misses of the two names.
func framingSeeds(f *testing.F) {
	f.Helper()
	add := func(s string) {
		f.Add([]byte(s), []byte(nil))
		f.Add([]byte(s), bytes.Repeat([]byte{1}, len(s)))
		f.Add([]byte(s), bytes.Repeat([]byte{7, 0, 18}, 16))
	}
	for _, req := range twoFramings {
		s := bytes.Replace([]byte(req.wire), []byte("%s"), []byte("/o"), 1)
		add(string(s) + behind)
		add(ordinaryPut("/a") + chunkedPut("/b") + string(s))
	}
	add("cContent-Length:\nContent-Length\n:\ncontent-length:\ntTransfer-Encoding:\nTRANSFER-ENCODING:")
	add("cxContent-Length:\ntxTransfer-Encoding:\nconTransfer-Encoding:\ntranContent-Length:")
	add("Content\rLength:\nContent-Length :\n\n\nContent-Length:Content-Length:\ncontent-\ncontent-length:")
}

// FuzzFramingLines counts an arbitrary stream split anywhere, which must find
// the lines the whole stream holds.
func FuzzFramingLines(f *testing.F) {
	framingSeeds(f)
	f.Fuzz(func(t *testing.T, stream, splits []byte) {
		var got frontend.Framing
		scanSplit(&got, stream, splits)
		cl, te := got.Lines()
		wantCL, wantTE := linesNaming(stream, "content-length:"), linesNaming(stream, "transfer-encoding:")
		if cl != wantCL || te != wantTE {
			t.Fatalf("%d and %d lines counted of %d and %d in %q", cl, te, wantCL, wantTE, stream)
		}
	})
}

// FuzzFramingRequests reads an arbitrary stream as net/http does, one request
// after another, and checks each against the fields its header held, read by
// the header reader net/http itself uses. At the request that lost a framing
// field the count, given no byte past that request's header, must end the
// connection.
func FuzzFramingRequests(f *testing.F) {
	framingSeeds(f)
	f.Fuzz(func(t *testing.T, stream, splits []byte) {
		var count frontend.Framing
		for rest := stream; len(rest) > 0; {
			src := bytes.NewReader(rest)
			br := bufio.NewReader(src)
			tp := textproto.NewReader(br)
			if _, err := tp.ReadLine(); err != nil {
				return
			}
			fields, err := tp.ReadMIMEHeader()
			if err != nil {
				return
			}
			header := len(rest) - src.Len() - br.Buffered()

			src.Reset(rest)
			br.Reset(src)
			req, err := http.ReadRequest(br)
			if err != nil {
				return
			}
			_, sentCL := fields["Content-Length"]
			_, sentTE := fields["Transfer-Encoding"]
			_, keptCL := req.Header["Content-Length"]
			deleted := sentCL && !keptCL || sentTE && len(req.TransferEncoding) == 0

			scanSplit(&count, rest[:header], splits)
			ends := count.Serve(req)
			if deleted && !ends {
				t.Fatalf("the connection is kept after a request that lost a framing field: %q", rest[:header])
			}
			if ends {
				return
			}
			if _, err := io.Copy(io.Discard, req.Body); err != nil {
				return
			}
			next := len(rest) - src.Len() - br.Buffered()
			scanSplit(&count, rest[header:next], splits)
			rest = rest[next:]
		}
	})
}
