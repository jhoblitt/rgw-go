package frontend

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"io"
	"net"
	"net/http"
	"sync/atomic"
	"time"
)

// framing finds, on one connection, the requests whose header held a framing
// field net/http deleted before any handler could see it: a Content-Length
// beside a chunked Transfer-Encoding
// (https://github.com/golang/go/blob/go1.27.3/src/net/http/transfer.go#L713-L729),
// or an HTTP/1.0 request's Transfer-Encoding
// (https://github.com/golang/go/blob/go1.27.3/src/net/http/transfer.go#L644-L649).
// Another reader of the same bytes may place the end of such a request
// elsewhere, so the connection must not carry a next one.
//
// It reads no framing of its own, which could disagree with net/http's. For
// each of the two fields it compares the lines that begin with the field's
// name in what it hands net/http, but for reads that can hold no header
// (headerBuffer), with the requests served that still report the field.
// net/http files a field only from a line that begins with its name, in any
// case and with the colon right behind it: a name with white space before the
// colon, or folded, is a 400. It has also read the whole of a request's header
// before it serves the request. So the lines are never behind the requests
// that report them, and a deleted field leaves them ahead from the moment its
// request is served.
//
// A line that is no field of a served request leaves them ahead too, and
// costs a connection that could have been kept: such a line in a body or a
// trailer, a Content-Length sent twice, and the header of a pipelined request
// that net/http read ahead of its turn.
type framing struct {
	contentLength, transferEncoding fieldCount
	lines                           lineMatcher
	// ended is set once a request is to be the connection's last. The server
	// may close the connection from another goroutine than serves it.
	ended atomic.Bool
	// closed is set by the first Close of a connection that ended.
	closed atomic.Bool
	// writeFailed is set once a write has failed, which loses the response.
	writeFailed atomic.Bool
	// closeBy is when the connection's close, once begun, must be over.
	closeBy atomic.Pointer[time.Time]
	// linger is the listener's, and nil for a framing without a connection.
	linger *linger
}

// fieldCount is one field's two counts. The connection's goroutine alone
// serves requests, but net/http's background read may add a line meanwhile
// (connReader.backgroundRead).
type fieldCount struct {
	lines  atomic.Uint64
	served uint64
}

// serve counts r, which is about to be served, and reports whether its
// connection must end with it. Lines behind the requests would be a field the
// matcher missed, which could hide a deleted one, so they end it too.
func (f *framing) serve(r *http.Request) bool {
	// The map and not r.ContentLength, which is 0 for a request that sent none.
	if _, ok := r.Header["Content-Length"]; ok {
		f.contentLength.served++
	}
	if len(r.TransferEncoding) > 0 {
		f.transferEncoding.served++
	}
	return f.contentLength.lines.Load() != f.contentLength.served ||
		f.transferEncoding.lines.Load() != f.transferEncoding.served
}

// headerBuffer is the size of the buffer net/http reads every header through:
// newBufioReader's bufio.NewReader
// (https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L901-L910),
// whose default size this is
// (https://github.com/golang/go/blob/go1.27.3/src/bufio/bufio.go#L19).
//
// A read into a longer slice holds bytes of a body and nothing else. bufio
// reads into a slice of its caller's, past its own buffer, only in Read, with
// the buffer empty and the slice at least as long
// (https://github.com/golang/go/blob/go1.27.3/src/bufio/bufio.go#L216-L262).
// The request line, the header, a trailer and a chunk's size line are taken
// out of the buffer (Peek, ReadSlice, ReadLine), the end of a chunk with a
// Read of two bytes, and the background read is of one byte. That leaves the
// two Reads of a body, for a handler, for net/http's discard of what the
// handler left, and behind an Expect: 100-continue alike, and both cut the
// slice to what is left of the body first: io.LimitReader's for a
// Content-Length
// (https://github.com/golang/go/blob/go1.27.3/src/net/http/transfer.go#L581),
// and the chunked reader's to its chunk
// (https://github.com/golang/go/blob/go1.27.3/src/net/http/internal/chunked.go#L133-L138).
// So a line that such a read leaves out names no field, and the line of a
// header behind it is still seen whole: the request line before it comes
// through the buffer too. A Go release that read a header into a longer slice
// would hide it here, which framing_test.go checks for.
const headerBuffer = 4096

// scan counts the lines of the next n bytes handed to net/http, read into p.
func (f *framing) scan(p []byte, n int) {
	if len(p) > headerBuffer {
		return
	}
	f.lines.scan(p[:n], &f.contentLength.lines, &f.transferEncoding.lines)
}

// lineMatcher counts the lines of a stream that begin with a framing field's
// name and its colon, in any case, wherever the stream is split. Its zero
// value is at the start of a line. net/http makes one read of a connection at
// a time, so it needs no lock.
type lineMatcher struct {
	// skip is set when the rest of the current line cannot matter.
	skip bool
	// rest is what the line must still hold to be field's, in lower case, and
	// empty at the start of a line.
	rest  string
	field *atomic.Uint64
}

func (m *lineMatcher) scan(p []byte, contentLength, transferEncoding *atomic.Uint64) {
	for len(p) > 0 {
		if m.skip {
			i := bytes.IndexByte(p, '\n')
			if i < 0 {
				return
			}
			p = p[i+1:]
			// Most lines are ruled out by their first byte, without a write to m.
			if len(p) > 0 && p[0]|0x20 != 'c' && p[0]|0x20 != 't' {
				continue
			}
			m.skip, m.rest = false, ""
			continue
		}
		c := p[0]
		p = p[1:]
		if 'A' <= c && c <= 'Z' {
			c += 'a' - 'A'
		}
		switch {
		case c == '\n':
			m.rest = ""
		case m.rest == "" && c == 'c':
			m.rest, m.field = "ontent-length:", contentLength
		case m.rest == "" && c == 't':
			m.rest, m.field = "ransfer-encoding:", transferEncoding
		case m.rest == "" || m.rest[0] != c:
			m.skip = true
		default:
			m.rest = m.rest[1:]
			if m.rest == "" {
				m.field.Add(1)
				m.skip = true
			}
		}
	}
}

// What a connection that ended may still take of the server before it closes.
// The bytes hold the parts of 8 MiB that S3 clients upload and their headers,
// and the time a client that reads its response at 1 MiB/s and the few MiB a
// socket buffers. A client that keeps the connection open for the whole of
// both holds it for less than an idle one may by default
// (DefaultRequestTimeout).
//
// The time runs from the start of the close, which for a body left unread is
// net/http's CloseWrite before its Close (conn.closeWriteAndWait). Under TLS
// it is no shorter than the 5 s crypto/tls gives the close_notify of a client
// that does not read
// (https://github.com/golang/go/blob/go1.27.3/src/crypto/tls/conn.go#L1470-L1483),
// so that is within it. One that takes it all leaves none to discard in what a
// client that has long finished sending sent, whose response the close would
// then reset. So the discarding has lingerLeast whatever is left, once: the
// 500 ms net/http itself waits for such a client (rstAvoidanceDelay).
const (
	lingerTime  = 5 * time.Second
	lingerLeast = 500 * time.Millisecond
	lingerBytes = 16 << 20
)

// linger bounds how a server's connections that ended close.
type linger struct {
	time time.Duration
	// stopped is set when the server is about to close every connection.
	stopped atomic.Bool
}

// close closes c, whose TCP connection is raw and which is raw itself without
// TLS. When a request ended c, it delivers the response first. What another
// request behind that one has sent may be unread, and closing a socket with
// bytes unread resets it, which drops what the client has not yet received of
// the response. So it ends the server's half alone, takes and discards what
// the client still sends, and closes when the client has, or at the bounds.
//
// It must not wait in a Close that is not the connection's own goroutine's,
// with the response written:
//   - net/http closes the connection inside a handler's Write or Flush, when
//     the write of the response fails
//     (https://github.com/golang/go/blob/go1.27.3/src/net/http/server.go#L384-L399).
//     Nothing is left to deliver, so none lingers after a failed write.
//   - The server closes every connection, under its lock, when a drain expires
//     (http.Server.Close). That Close cuts short one that lingers, and the
//     close_notify sent here if that waits for the client, and none lingers
//     after it. One net/http itself is sending, in a CloseWrite, it waits for,
//     as it does on a connection that did not end.
//   - The Close of an idle connection (http.Server.Shutdown) holds the lock
//     too, and none that ended is idle, as no handler takes Connection: close
//     back.
//
// A handler that hijacked a connection would wait in its own Close, and
// rgw-go has none.
func (f *framing) close(c, raw net.Conn) error {
	if !f.ended.Load() {
		return c.Close()
	}
	if f.closed.Swap(true) || f.writeFailed.Load() {
		return raw.Close()
	}
	if !f.linger.stopped.Load() {
		f.beginClose()
		if tc, ok := c.(*tls.Conn); ok {
			_ = tc.CloseWrite() //nolint:errcheck // TLS's close_notify; without it the client still gets the end of the TCP stream
		}
		by := *f.closeBy.Load()
		if least := time.Now().Add(lingerLeast); by.Before(least) {
			by = least
		}
		if closeWrite(raw) == nil && raw.SetReadDeadline(by) == nil {
			_, _ = io.Copy(io.Discard, io.LimitReader(raw, lingerBytes)) //nolint:errcheck // however it ends, the connection closes
		}
	}
	return c.Close()
}

// beginClose starts the time a connection's close may take, once.
func (f *framing) beginClose() {
	by := time.Now().Add(f.linger.time)
	f.closeBy.CompareAndSwap(nil, &by)
}

// wrote notes the error of a write to the connection.
func (f *framing) wrote(err error) {
	if err != nil {
		f.writeFailed.Store(true)
	}
}

func closeWrite(c net.Conn) error {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return errors.ErrUnsupported
}

// framingListener counts the framing fields of each connection it accepts. It
// goes above TLS, where the bytes are those net/http reads.
type framingListener struct {
	net.Listener
	linger *linger
}

func (l framingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	// net/http makes a handshake on a connection that has a ConnectionState,
	// so only a TLS one may.
	if tc, ok := c.(*tls.Conn); ok {
		return &framingTLSConn{Conn: tc, f: framing{linger: l.linger}}, nil
	}
	return &framingConn{Conn: c, f: framing{linger: l.linger}}, nil
}

// framingConn is a plain connection whose reads are counted. It hides the
// TCP connection's ReadFrom, which net/http would use to send a file's bytes
// with sendfile; no response of rgw-go's is a file.
type framingConn struct {
	net.Conn
	f framing
}

func (c *framingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.f.scan(p, n)
	return n, err
}

// CloseWrite is what net/http sends its FIN with, before it waits for a client
// still sending to read the response (conn.closeWriteAndWait).
func (c *framingConn) CloseWrite() error {
	c.f.beginClose()
	return closeWrite(c.Conn)
}

func (c *framingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.f.wrote(err)
	return n, err
}

func (c *framingConn) Close() error { return c.f.close(c.Conn, c.Conn) }

func (c *framingConn) framing() *framing { return &c.f }

// framingTLSConn is a TLS connection whose reads are counted once decrypted.
type framingTLSConn struct {
	*tls.Conn
	f framing
}

func (c *framingTLSConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.f.scan(p, n)
	return n, err
}

func (c *framingTLSConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.f.wrote(err)
	return n, err
}

func (c *framingTLSConn) CloseWrite() error {
	c.f.beginClose()
	return c.Conn.CloseWrite()
}

func (c *framingTLSConn) Close() error { return c.f.close(c.Conn, c.NetConn()) }

func (c *framingTLSConn) framing() *framing { return &c.f }

type framingKey struct{}

// withFraming is the http.Server's ConnContext: it hands each request's
// handler the counts of the connection it came on.
func withFraming(ctx context.Context, c net.Conn) context.Context {
	if fc, ok := c.(interface{ framing() *framing }); ok {
		return context.WithValue(ctx, framingKey{}, fc.framing())
	}
	return ctx
}

// endUnsafeReuse answers r as its connection's last request when its header
// held a framing field net/http deleted, and serves no request behind one so
// answered.
func endUnsafeReuse(w http.ResponseWriter, r *http.Request) {
	f, ok := r.Context().Value(framingKey{}).(*framing)
	if !ok {
		return
	}
	if f.ended.Load() {
		// The handler took Connection: close out of the response it was put
		// in, so net/http read on.
		panic(http.ErrAbortHandler)
	}
	if f.serve(r) {
		f.ended.Store(true)
		w.Header().Set("Connection", "close")
	}
}
