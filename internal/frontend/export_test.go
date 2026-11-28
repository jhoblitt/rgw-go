package frontend

import (
	"net/http"
	"time"
)

// Deadlines is the per-operation deadlines New wraps its handler in, for the
// specs that drive them without a server. No other caller may install them:
// the server's read timeout is the same request_timeout_ms and the two are
// set together (New).
func Deadlines(h http.Handler, timeout time.Duration) http.Handler { return withDeadlines(h, timeout) }

// SetDrainTimeout shortens s's drain for the specs that let a drain expire.
func SetDrainTimeout(s *Server, d time.Duration) { s.drain = d }

// DrainOf is how long s drains for.
func DrainOf(s *Server) time.Duration { return s.drain }

// CloseListener closes s's i-th bound listener, so the spec's Serve fails on it.
func CloseListener(s *Server, i int) error { return s.listeners[i].Close() }
