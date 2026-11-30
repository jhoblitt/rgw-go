package frontend

import (
	"context"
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
