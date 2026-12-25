package frontend

import (
	"bufio"
	"errors"
	"io"
	"net"
	"net/http"
	"os"
	"sync"
	"sync/atomic"
	"time"
)

// withDeadlines wraps h so each read of the request body and each write or
// flush of the response must finish within timeout, beast's per-operation
// request_timeout_ms. Only New installs it, since the http.Server's read and
// write timeouts, which bound the reads and writes net/http makes without a
// handler, are the same timeout and would otherwise cut a request a handler
// serves. As with beast's timer
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_frontend_timer.h#L45-L56 at v19.2.6
// and v20.2.4), a deadline is armed when an operation starts and cleared when
// it returns, a timeout of zero arms nothing, and an operation that times out
// ends the connection, which timeout_handler shuts down
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_frontend_timer.h#L20-L26).
//
// Whatever the timeout, the response goes out before net/http reads what h
// left of the body, as beast answers before it discards the rest
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_frontend.cc#L362-L389 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L372-L399 at v20.2.4).
// The deadlines bound that read and net/http's final flush too.
func withDeadlines(h http.Handler, timeout time.Duration) http.Handler {
	return deadlines{h: h, timeout: timeout}
}

type deadlines struct {
	h       http.Handler
	timeout time.Duration
}

func (d deadlines) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f := endUnsafeReuse(w, r)
	rc := http.NewResponseController(w)
	// Without full duplex net/http reads the rest of the body before it sends
	// the response header (chunkWriter.writeHeader); with it, finishRequest
	// reads it after the response.
	_ = rc.EnableFullDuplex() //nolint:errcheck // only a writer without full duplex refuses it, and HTTP/1 net/http has it
	// Without a timeout the wrappers time nothing, and still see how the body
	// ends.
	c := &connDeadlines{rc: rc, timeout: d.timeout}
	if len(r.TransferEncoding) > 0 {
		c.framing = f
	}
	// New gives the http.Server this same timeout as its read and its write
	// timeout, each armed for the whole request once its header has been read,
	// which bounds the reads and the writes net/http makes with no handler to
	// run them. Inside the handler each operation is timed below, one at a
	// time, so both whole-request deadlines are cleared here: no operation of
	// a request a handler serves is bounded from the header rather than from
	// its own start, as beast bounds none. Every operation below arms its own
	// instead, the writes net/http makes from inside the handler included — of
	// those the one that matters is the 100 Continue it sends inside the
	// handler's first read of the body — so this clear is the contract those
	// arms keep and not the bound itself. net/http clears the read one as
	// well when it starts the background read that waits for the client to go
	// away (connReader.startBackgroundRead, net/http/server.go:731-743 at
	// go1.27.3), which it does not start while a body is unread.
	c.disarm(true, true, nil)
	served := r
	if r.Body != nil && r.Body != http.NoBody {
		c.unread.Store(true)
		r2 := new(http.Request)
		*r2 = *r
		r2.Body = &deadlineBody{ReadCloser: r.Body, c: c, req: r}
		served = r2
	}
	// After h returns net/http flushes what h left buffered, then reads up to
	// 256 KiB of the body h left unread (response.finishRequest), operations
	// beast times too. It clears the write deadline once the response is out
	// and sets the read deadline for the idle wait (conn.serve). A panic
	// unwinds past h, and net/http then makes that read of an unread body in
	// its connection loop's deferred function instead, before it closes the
	// connection (conn.serve's defer, net/http/server.go:1955-1974 and :1969
	// at go1.27.3): the arming is deferred so it covers that read too. A
	// connection h hijacked is left alone, since deadlineWriter.Hijack has
	// latched its deadlines off: net/http tests for the hijack only after h
	// has returned (:2160-2163), so this arming is what a hijacker would
	// otherwise inherit.
	//
	// finish is behind the last of h's writes and lets no other of this
	// request's operations reach the connection, which is net/http's again: a
	// goroutine h left behind would otherwise clear the write deadline while
	// net/http reads the body, and have the connection judged by a body not
	// yet at its end (framing.finished).
	defer c.finish(w, r)
	d.h.ServeHTTP(&deadlineWriter{ResponseWriter: w, c: c}, served)
}

// connDeadlines is one request's hold on its connection's two deadlines. The
// handler may read in one goroutine while it writes in another; net/http
// serializes concurrent reads of the body under the body's lock
// (transfer.go:844-845 at go1.27.1) and leaves the response's writes to the
// handler to serialize.
type connDeadlines struct {
	rc      *http.ResponseController
	timeout time.Duration
	// unread is the handler's view of the body: set until a read of it
	// returns EOF or the handler closes it. Past that point a read is
	// answered from net/http's state, not from the connection.
	unread atomic.Bool
	// framing is the connection's when the request's body is chunked, and nil
	// for any other.
	framing *framing

	// writing is held by each operation on the response, so that finish waits
	// for one in flight. It is taken before mu.
	writing sync.Mutex
	// returned is set, holding writing and mu, once the handler has returned.
	returned atomic.Bool

	mu      sync.Mutex
	expired bool
	// hijacked is set once a handler has taken the connection over, which
	// makes it the hijacker's to time.
	hijacked bool
}

// aLongTimeAgo is a deadline already passed, which fails every read and
// write at once.
var aLongTimeAgo = time.Unix(1, 0)

// errReturned is what an operation of a handler's gets once that handler has
// returned.
var errReturned = errors.New("the request's handler has returned")

// finish ends the handler's hold on its connection, once it has returned: it
// arms the deadlines net/http's own work on the request r needs, and no
// operation sets or clears one afterwards.
func (c *connDeadlines) finish(w http.ResponseWriter, r *http.Request) {
	c.writing.Lock()
	defer c.writing.Unlock()
	unread := c.unread.Load()
	c.arm(unread, true)
	c.mu.Lock()
	c.returned.Store(true)
	hijacked := c.hijacked
	c.mu.Unlock()
	if c.framing != nil && !hijacked {
		c.closeSaid(w)
		c.framing.handled(r, unread)
	}
}

// closeSaid puts Connection: close in the response's header, for a request
// whose body has been seen to end so that it is its connection's last. Only
// the goroutine that writes the response may call it. A header already written
// stays as it is.
func (c *connDeadlines) closeSaid(w http.ResponseWriter) {
	if c.framing != nil && c.framing.ended.Load() {
		w.Header().Set("Connection", "close")
	}
}

// arm starts the deadlines an operation needs.
func (c *connDeadlines) arm(read, write bool) {
	if c.timeout <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	t := time.Now().Add(c.timeout)
	if read {
		c.set(c.rc.SetReadDeadline, t)
	}
	if write {
		c.set(c.rc.SetWriteDeadline, t)
	}
}

// disarm clears the deadlines an operation that returned err needed, or,
// when it timed out, expires both so the connection ends without another
// read or write, as beast's shut-down socket does.
func (c *connDeadlines) disarm(read, write bool, err error) {
	if c.timeout <= 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if errors.Is(err, os.ErrDeadlineExceeded) {
		c.set(c.rc.SetReadDeadline, aLongTimeAgo)
		c.set(c.rc.SetWriteDeadline, aLongTimeAgo)
		c.expired = true
		return
	}
	if read {
		c.set(c.rc.SetReadDeadline, time.Time{})
	}
	if write {
		c.set(c.rc.SetWriteDeadline, time.Time{})
	}
}

// setHijacked leaves the connection's deadlines to a handler taking it over,
// or takes them back when its hijack failed, and reports what it replaced.
func (c *connDeadlines) setHijacked(hijacked bool) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	was := c.hijacked
	c.hijacked = hijacked
	return was
}

// set applies a deadline unless the connection has expired, a handler has
// hijacked it or the request's handler has returned. net/http fails it only for a closed connection, which ends the
// request as a timeout does, and a writer without a connection answers
// http.ErrNotSupported and has no deadline to set.
func (c *connDeadlines) set(apply func(time.Time) error, t time.Time) {
	if c.expired || c.hijacked || c.returned.Load() {
		return
	}
	if err := apply(t); err != nil && !errors.Is(err, http.ErrNotSupported) {
		c.expired = true
	}
}

// deadlineBody times each read of the request body, has the connection of a
// chunked one told how it ends, and tells a malformed one apart (bodyErr). It
// is the first to read the body from net/http.
type deadlineBody struct {
	io.ReadCloser
	c *connDeadlines
	// req is net/http's own request, whose Trailer the read that ends the body
	// sets; the handler's is a copy.
	req *http.Request
}

// Read times the read, and the write net/http makes inside it: the first read
// of a body the client asked to send sends the 100 Continue, straight to the
// connection and holding writeContinueMu while it does
// (expectContinueReader.Read, net/http/server.go:995-1007 at go1.27.3). That
// write is the one the wrapper does not make itself, and with no deadline on
// the socket a peer that stops reading holds the handler, its goroutine and
// its in-flight slot in it for as long as it likes; beast bounds its own
// interim response, through write_data's timer
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_client.cc#L120-L128 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_client.cc#L120-L128 at v20.2.4).
// The write deadline is armed for it and not cleared when the read returns:
// clearing it is what would leave that write unbounded, and arming only ever
// moves a deadline later, so no write of the handler's is cut short by it and
// every write of the handler's arms its own anyway. Nor can a write of the
// handler's clear it while that interim write is in flight: (*response).write
// waits on the writeContinueMu the interim write holds, through
// disableWriteContinue, before it reaches a clear of this wrapper's
// (net/http/server.go:1688-1691 over :582-598). A Flush after an explicit
// WriteHeader(101) is the one shape that could, since 101 leaves the header
// written with the interim path still live, and no rgw-go handler writes a
// 1xx.
func (b *deadlineBody) Read(p []byte) (int, error) {
	if b.c.returned.Load() {
		return 0, errReturned
	}
	if !b.c.unread.Load() {
		// net/http's background read, which starts at EOF, must not inherit
		// a deadline.
		return b.ReadCloser.Read(p)
	}
	b.c.arm(true, true)
	n, err := b.ReadCloser.Read(p)
	if err != nil {
		if errors.Is(err, io.EOF) {
			b.c.unread.Store(false)
		}
		if f := b.c.framing; f != nil {
			f.bodyEnded(b.req, err)
			err = f.bodyErr(err)
		}
	}
	b.c.disarm(true, false, err)
	return n, err
}

// Close times the read net/http makes of an unread body, up to 256 KiB, to
// reuse the connection (body.Close).
func (b *deadlineBody) Close() error {
	if b.c.returned.Load() {
		return errReturned // net/http closes the body itself
	}
	if !b.c.unread.Swap(false) {
		return b.ReadCloser.Close()
	}
	b.c.arm(true, false)
	err := b.ReadCloser.Close()
	if f := b.c.framing; f != nil {
		if err != nil {
			f.bodyEnded(b.req, err)
		} else {
			f.bodyEnded(b.req, io.EOF)
		}
	}
	b.c.disarm(true, false, err)
	return err
}

// deadlineWriter times each write and flush of the response. It has no
// ReadFrom, which would make a whole copy one operation. Each fails once the
// handler has returned.
type deadlineWriter struct {
	http.ResponseWriter
	c *connDeadlines
}

func (w *deadlineWriter) Write(p []byte) (int, error) {
	w.c.writing.Lock()
	defer w.c.writing.Unlock()
	if w.c.returned.Load() {
		return 0, errReturned
	}
	w.c.closeSaid(w.ResponseWriter)
	w.c.arm(false, true)
	n, err := w.ResponseWriter.Write(p)
	w.c.disarm(false, true, err)
	return n, err
}

// WriteHeader times the interim response net/http writes for a 1xx status
// other than 101, which goes straight to the connection and is flushed there
// (net/http/server.go:1225-1235 at go1.27.3); for any other status the header
// is buffered and the write or flush that sends it arms its own deadline. As
// in deadlineBody.Read, the deadline is not cleared afterwards.
func (w *deadlineWriter) WriteHeader(status int) {
	w.c.writing.Lock()
	defer w.c.writing.Unlock()
	if w.c.returned.Load() {
		return
	}
	w.c.closeSaid(w.ResponseWriter)
	w.c.arm(false, true)
	w.ResponseWriter.WriteHeader(status)
}

// FlushError flushes the response; http.ResponseController.Flush calls it.
func (w *deadlineWriter) FlushError() error {
	w.c.writing.Lock()
	defer w.c.writing.Unlock()
	if w.c.returned.Load() {
		return errReturned
	}
	w.c.closeSaid(w.ResponseWriter)
	w.c.arm(false, true)
	err := w.c.rc.Flush()
	w.c.disarm(false, true, err)
	return err
}

// Flush is FlushError for a caller holding an http.Flusher.
func (w *deadlineWriter) Flush() {
	_ = w.FlushError() //nolint:errcheck // http.Flusher has no error to return, and the next write fails the same way
}

// Hijack latches this request's deadlines off and hands the connection over,
// as conn.hijackLocked clears them for the hijacker to own
// (net/http/server.go:318-338 at go1.27.3). net/http tests for the hijack
// only after the handler has returned (:2160-2163), so the arming after the
// handler is what a hijacker would otherwise inherit, a read and a write
// deadline one timeout out.
//
// The latch goes on before the hand-over, since hijackLocked clears the
// deadlines and marks the connection hijacked before this call returns: an
// operation of the handler's still in flight would otherwise set a deadline
// on a connection that is already the hijacker's, and a body read the hijack
// aborts fails with os.ErrDeadlineExceeded, whose disarm expires both
// deadlines for good. A hijack that fails takes the latch back, so that
// handler's request is still timed, unless the latch was already on: a
// connection whose second hijack is refused is hijacked all the same. The arm
// before it bounds the one write (*response).Hijack makes, the flush of a
// header the handler had already written (:2305-2307), which hijackLocked
// then clears along with every other deadline.
//
// http.ResponseController.Hijack reaches this method over the Unwrap chain,
// and a writer with no connection to hand over, as a recorder has none, gets
// the error that controller would have answered.
func (w *deadlineWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	h, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, http.ErrNotSupported
	}
	w.c.writing.Lock()
	defer w.c.writing.Unlock()
	if w.c.returned.Load() {
		return nil, nil, errReturned
	}
	w.c.arm(false, true)
	was := w.c.setHijacked(true)
	conn, buf, err := h.Hijack()
	if err != nil && !was {
		w.c.setHijacked(false)
	}
	return conn, buf, err
}

// SetReadDeadline and SetWriteDeadline are the ResponseController's, which
// would otherwise go past this writer to the connection.
func (w *deadlineWriter) SetReadDeadline(t time.Time) error {
	return w.setDeadline(w.c.rc.SetReadDeadline, t)
}

// SetWriteDeadline is described at SetReadDeadline.
func (w *deadlineWriter) SetWriteDeadline(t time.Time) error {
	return w.setDeadline(w.c.rc.SetWriteDeadline, t)
}

func (w *deadlineWriter) setDeadline(apply func(time.Time) error, t time.Time) error {
	w.c.mu.Lock()
	defer w.c.mu.Unlock()
	if w.c.returned.Load() {
		return errReturned
	}
	return apply(t)
}

// Unwrap lets http.ResponseController reach the connection's other controls.
func (w *deadlineWriter) Unwrap() http.ResponseWriter { return w.ResponseWriter }
