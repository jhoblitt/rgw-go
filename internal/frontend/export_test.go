package frontend

import (
	"context"
	"net"
	"net/http"
	"sync"
	"time"
)

// Deadlines is the per-operation deadlines New wraps its handler in, for the
// specs that drive them without a server. No other caller may install them:
// the server's read timeout is the same request_timeout_ms and the two are
// set together (New).
func Deadlines(h http.Handler, timeout time.Duration) http.Handler { return withDeadlines(h, timeout) }

// HTTPServerOf is the net/http server Serve runs, for the specs that pin the
// timeouts it bounds an answer of net/http's own with, which no handler runs
// to be timed by the wrapper and no client can be made to stall.
func HTTPServerOf(s *Server) *http.Server {
	return s.httpServer(context.Background(), new(sync.WaitGroup))
}

// SetDrainTimeout shortens s's drain for the specs that let a drain expire.
func SetDrainTimeout(s *Server, d time.Duration) { s.drain = d }

// DrainOf is how long s drains for.
func DrainOf(s *Server) time.Duration { return s.drain }

// CloseListener closes s's i-th bound listener, so the spec's Serve fails on it.
func CloseListener(s *Server, i int) error { return s.listeners[i].Close() }

// Framing is one connection's count of the framing fields, for the fuzz
// targets that feed it bytes and requests without a connection.
type Framing = framing

// Scan counts p, the next bytes of the connection.
func (f *framing) Scan(p []byte) {
	for len(p) > headerBuffer {
		f.scan(p[:headerBuffer:headerBuffer], headerBuffer)
		p = p[headerBuffer:]
	}
	f.scan(p, len(p))
}

// ScanRead counts the n bytes read into p.
func (f *framing) ScanRead(p []byte, n int) { f.scan(p, n) }

// HeaderBuffer is the longest slice whose read is scanned.
const HeaderBuffer = headerBuffer

// LingerTime is how long a connection that ended waits before it closes.
const LingerTime = lingerTime

// LingerBytes is how much a connection that ended takes before it closes.
const LingerBytes = lingerBytes

// Serve counts r as served and reports whether its connection must end.
func (f *framing) Serve(r *http.Request) bool { return f.serve(r) }

// Lines are the Content-Length and the Transfer-Encoding lines counted.
func (f *framing) Lines() (contentLength, transferEncoding uint64) {
	return f.contentLength.lines.Load(), f.transferEncoding.lines.Load()
}

// Handled notes that the handler of r, whose body is chunked, has returned.
func (f *framing) Handled(r *http.Request) { f.handled(r, false) }

// OnFraming is r on the connection f is of.
func OnFraming(r *http.Request, f *Framing) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), framingKey{}, f))
}

// FramingListener is l as Serve listens on it.
func FramingListener(l net.Listener) net.Listener {
	return framingListener{l, &linger{time: lingerTime}}
}

// SetLinger sets how long a connection of s's that ended waits for its client.
func SetLinger(s *Server, d time.Duration) { s.linger.time = d }

// AcceptedConn is the connection a plain listener accepted for c, which a
// handler hijacked.
func AcceptedConn(c net.Conn) net.Conn {
	if fc, ok := c.(*framingConn); ok {
		return fc.Conn
	}
	return c
}

// WrapAccepted passes each connection s's i-th bound listener accepts through
// wrap, below the count of its framing fields.
func WrapAccepted(s *Server, i int, wrap func(net.Conn) net.Conn) {
	s.listeners[i] = wrappingListener{s.listeners[i], wrap}
}

type wrappingListener struct {
	net.Listener
	wrap func(net.Conn) net.Conn
}

func (l wrappingListener) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return l.wrap(c), nil
}

// TrimHeader is what every request's header goes through before a handler
// has it.
func TrimHeader(h http.Header) { trimHeader(h) }
