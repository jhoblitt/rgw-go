package frontend

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"sync/atomic"
	"time"

	"github.com/jhoblitt/rgw-go/internal/op"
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
	// readFailed is why a read of the connection failed, for the request being
	// served.
	readFailed atomic.Pointer[error]
	// done is a request with a chunked body from its handler's return until
	// the end of that body is judged.
	done atomic.Pointer[http.Request]
	// unread is set when that handler returned before the end of the body.
	// Only the connection's goroutine uses it.
	unread bool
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

// read notes a read of the connection into p, and returns the error net/http
// is to have of it. One that came with bytes is left out, which the next read
// returns again: so a failure is noted only once net/http lacks bytes, and is
// why it could not read on.
func (f *framing) read(p []byte, n int, err error) error {
	f.scan(p, n)
	if err == nil || n > 0 {
		return nil
	}
	f.readFailed.Store(&err)
	return err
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
//     too, and none that ended is idle and open: one whose response says
//     Connection: close never becomes idle, as no handler takes that back, and
//     any other is closed before it does (finished).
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
	return n, c.f.read(p, n, err)
}

// CloseWrite is what net/http sends its FIN with, before it waits for a client
// still sending to read the response (conn.closeWriteAndWait).
func (c *framingConn) CloseWrite() error {
	c.f.closing()
	return closeWrite(c.Conn)
}

func (c *framingConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.f.wrote(err)
	return n, err
}

func (c *framingConn) SetWriteDeadline(t time.Time) error {
	err := c.Conn.SetWriteDeadline(t)
	c.f.finished(c, t)
	return err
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
	return n, c.f.read(p, n, err)
}

func (c *framingTLSConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p)
	c.f.wrote(err)
	return n, err
}

func (c *framingTLSConn) CloseWrite() error {
	c.f.closing()
	return c.Conn.CloseWrite()
}

func (c *framingTLSConn) SetWriteDeadline(t time.Time) error {
	err := c.Conn.SetWriteDeadline(t)
	c.f.finished(c, t)
	return err
}

func (c *framingTLSConn) Close() error { return c.f.close(c.Conn, c.NetConn()) }

func (c *framingTLSConn) framing() *framing { return &c.f }

// The end of a chunked body.
//
// Two readers of the same bytes may also place the end of a chunked body
// differently when anything but the CRLF of an empty trailer section follows
// its last chunk. net/http takes a trailer line that ends in a bare LF, or
// whose name holds a space, for a valid one. A trailer it refuses ends the
// connection of a plain server, but not of one whose handlers run in full
// duplex, as withDeadlines has them
// (https://github.com/golang/go/issues/81143, in go1.27.5). So a request
// whose chunked body ended in an error, or with a trailer section of any kind,
// is its connection's last.
//
// The error shows where the handler reads the body (deadlineBody.Read). A
// trailer shows in the Trailer of net/http's own request, which is nil after
// an empty section and nothing else: a bare LF alone leaves an empty map. It
// is set by the read that ends the body, which is net/http's own, in
// finishRequest, when the handler left some of the body unread.

// bodyErr is the error a handler has of a read of its request's chunked body
// that net/http answered with err: err itself, or 400 InvalidArgument for a
// body whose framing net/http refused. net/http has no type for these, so an
// error is one when it is none of net/http's others and the connection did not
// fail. No error of a store comes through here.
//
// net/http hands on the failure of a connection, but for one inside the
// trailer, which reads as a trailer it refuses
// (https://github.com/golang/go/blob/go1.27.5/src/net/http/transfer.go#L930-L961).
// The connection's own failure is the error then.
func (f *framing) bodyErr(err error) error {
	if err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, http.ErrBodyReadAfterClose) {
		return err
	}
	if failed := f.readFailed.Load(); failed != nil {
		if errors.Is(*failed, io.EOF) {
			return io.ErrUnexpectedEOF
		}
		return *failed
	}
	return fmt.Errorf("%w: the chunked body: %w", op.ErrInvalidArgument, err)
}

// bodyEnded notes a read of r's chunked body that net/http answered with err.
// It must not have bodyErr's error: behind a trailer that timed out net/http
// takes the body for closed and would go on to what it holds of the trailer.
func (f *framing) bodyEnded(r *http.Request, err error) {
	switch {
	case errors.Is(err, io.EOF):
		if r.Trailer == nil {
			return
		}
	case errors.Is(err, http.ErrBodyReadAfterClose), errors.Is(err, os.ErrDeadlineExceeded):
		// The handler closed the body itself, whose end is judged after it
		// returns, or the connection's deadlines have expired for good, and no
		// response is left to deliver (connDeadlines.disarm).
		return
	}
	f.ended.Store(true)
}

// handled notes that the handler of r, whose body is chunked, has returned.
func (f *framing) handled(r *http.Request, unread bool) {
	f.unread = unread
	f.done.Store(r)
}

// judge sets ended when the body of the request last handled ended with a
// trailer. It must run in the connection's goroutine, once net/http has read
// that body to its end.
func (f *framing) judge() {
	if r := f.done.Swap(nil); r != nil && r.Trailer != nil {
		f.ended.Store(true)
	}
}

// finished closes c when the request net/http is done with was to be its
// last. It is called where net/http clears the write deadline, t being zero:
// behind finishRequest, which has sent the response and read what the handler
// left of the body, and before the connection becomes idle
// (https://github.com/golang/go/blob/go1.27.5/src/net/http/server.go#L2168-L2176).
// Shutdown closes the connections that are idle, under the server's lock, and
// would cut this close short or wait in it; one that is active it waits for.
//
// net/http then goes on with the closed connection. It may hold the next
// request in its buffer, which endUnsafeReuse stops, and an answer of its own
// fails to be written.
func (f *framing) finished(c net.Conn, t time.Time) {
	if f.done.Load() == nil || !t.IsZero() {
		return
	}
	f.judge()
	if f.ended.Load() {
		_ = c.Close() //nolint:errcheck // net/http ignores the error of its own Close too
	}
}

// closing starts the time the connection's close may take, when net/http sends
// its FIN. It does so for a request whose body it could not read to its end,
// which makes a chunked one the connection's last, whose response is delivered
// as any such.
func (f *framing) closing() {
	if f.unread {
		f.ended.Store(true)
	}
	f.beginClose()
}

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
// held a framing field net/http deleted, and serves no request behind one that
// was the last. It returns the framing of r's connection, nil without one.
func endUnsafeReuse(w http.ResponseWriter, r *http.Request) *framing {
	f, ok := r.Context().Value(framingKey{}).(*framing)
	if !ok {
		return nil
	}
	// finished has judged the request before, or a net/http that no longer
	// clears the write deadline behind each would have it judged here.
	f.judge()
	if f.ended.Load() {
		// net/http had this request in its buffer when the connection was
		// closed behind the last one, or a handler took Connection: close out
		// of the response it was put in.
		panic(http.ErrAbortHandler)
	}
	f.unread = false
	f.readFailed.Store(nil)
	if f.serve(r) {
		f.ended.Store(true)
		w.Header().Set("Connection", "close")
	}
	return f
}
