package frontend

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"strconv"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"
)

// DrainTimeout bounds Serve's graceful shutdown. Rook sets no termination
// grace period on a radosgw pod, so Kubernetes' default of 30 s applies, and
// the driver's workers stop only after the drain, the usage log's last
// flush taking up to 10 s more: the two together fit inside the grace. A
// metadata change that RADOS has not answered by the end of the drain is waited
// for no longer (driver.Store.EndWaits). Two waits can still outlast the grace,
// as in radosgw: a user's write, which no context ends, while RADOS does not
// answer it, and a notify while a gateway that watches does not. The kill then
// loses the last flush, and the notify of a write that landed unanswered: a
// gateway that has the record cached serves the old one until its entry expires.
const DrainTimeout = 20 * time.Second

// Server is every listener one beast spec asks for, serving one handler.
type Server struct {
	spec      Spec
	handler   http.Handler
	tlsConfig *tls.Config
	listeners []net.Listener
	drain     time.Duration
	linger    linger
}

// New builds the server for spec around h, which it wraps in spec's
// per-operation deadlines itself: those and the http.Server's read and write
// timeouts are the one request_timeout_ms applied to the operations a handler
// makes and to those net/http makes without one, so nothing may install one
// without the other. It loads the certificate when
// spec has TLS listeners and fails on an unusable one, as ssl_init does.
// Without a TLS listener the ssl_* keys do nothing, as they do in radosgw,
// which never refuses them there: rgw_frontend_defaults gives every beast
// entry a certificate
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_appmain.cc#L462-L465 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L470-L472 at v20.2.4).
// It logs once each key it does not apply.
func New(spec Spec, h http.Handler) (*Server, error) {
	s := &Server{
		spec: spec, handler: withDeadlines(withTrimmedHeader(h), spec.RequestTimeout), drain: DrainTimeout, linger: linger{time: lingerTime},
	}
	if hasTLSListener(spec) {
		cfg, err := TLSConfig(spec)
		if err != nil {
			return nil, err
		}
		s.tlsConfig = cfg
	}
	logIgnored(spec)
	return s, nil
}

func hasTLSListener(spec Spec) bool {
	return len(spec.SSLPorts) > 0 || len(spec.SSLEndpoints) > 0
}

// logIgnored logs each key of spec the frontend does not apply.
func logIgnored(spec Spec) {
	for _, key := range slices.Sorted(maps.Keys(spec.Unknown)) {
		if key == "ssl_ciphersuites" {
			continue
		}
		slog.Warn("ignoring unknown frontend key", slog.String("key", key), slog.Any("values", spec.Unknown[key]))
	}
	if v, ok := spec.Unknown["ssl_ciphersuites"]; ok {
		slog.Warn("ssl_ciphersuites is not configurable in Go, its TLS 1.3 cipher suites apply", slog.Any("values", v))
	}
	if spec.MaxConnectionBacklog != 0 {
		slog.Warn("max_connection_backlog is not configurable in Go, the kernel backlog applies",
			slog.Int("max_connection_backlog", spec.MaxConnectionBacklog))
	}
	if hasTLSListener(spec) {
		return
	}
	var unused []string
	for _, k := range []struct {
		key string
		set bool
	}{
		{"ssl_certificate", spec.SSLCertificate != ""},
		{"ssl_private_key", spec.SSLPrivateKey != ""},
		{"ssl_options", spec.SSLOptions != nil},
		{"ssl_ciphers", spec.SSLCiphers != nil},
	} {
		if k.set {
			unused = append(unused, k.key)
		}
	}
	if len(unused) > 0 {
		slog.Warn("ignoring ssl keys without a TLS listener", slog.Any("keys", unused))
	}
}

// listenAddr is one socket to bind: the spec key that asked for it, and its
// network and address for net.Listen.
type listenAddr struct {
	key, network, address string
	tls                   bool
}

// addrs lists the sockets spec asks for in the order AsioFrontend::init
// binds them, TLS first since ssl_init adds those listeners before the
// others
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L612-L642 at v20.2.4).
// A port gets one socket per address family and an endpoint one in its own;
// beast opens an IPv6 socket IPv6-only (v6_only,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L671-L678),
// where Go's "tcp" network listens on both families for any wildcard
// address, 0.0.0.0 included.
func (s *Server) addrs() []listenAddr {
	var addrs []listenAddr
	ports := func(key string, ports []int, secure bool) {
		for _, p := range ports {
			port := strconv.Itoa(p)
			addrs = append(addrs,
				listenAddr{key + "=" + port, "tcp4", net.JoinHostPort("0.0.0.0", port), secure},
				listenAddr{key + "=" + port, "tcp6", net.JoinHostPort("::", port), secure})
		}
	}
	endpoints := func(key string, endpoints []string, secure bool) {
		for _, ep := range endpoints {
			network := "tcp4"
			if ap, err := netip.ParseAddrPort(ep); err == nil && ap.Addr().Is6() {
				network = "tcp6"
			}
			addrs = append(addrs, listenAddr{key + "=" + ep, network, ep, secure})
		}
	}
	ports("ssl_port", s.spec.SSLPorts, true)
	endpoints("ssl_endpoint", s.spec.SSLEndpoints, true)
	ports("port", s.spec.Ports, false)
	endpoints("endpoint", s.spec.Endpoints, false)
	return addrs
}

// Listen binds every port and endpoint. It runs before privileges drop, as
// AsioFrontend::init binds and then drop_privileges runs. A port listens on
// both address families; a family the host lacks is skipped with a warning,
// and no listener at all is an error, as radosgw refuses to start
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L656-L729 at v20.2.4).
// A failed Listen closes what it bound.
func (s *Server) Listen() error {
	var listeners []net.Listener
	for _, a := range s.addrs() {
		l, err := net.Listen(a.network, a.address) //nolint:noctx // an IP literal needs no resolution for a context to cancel, and Listen takes none
		if errors.Is(err, syscall.EAFNOSUPPORT) {
			slog.Warn("cannot open socket for endpoint", slog.String("endpoint", a.address), slog.Any("error", err))
			continue
		}
		if err != nil {
			return errors.Join(fmt.Errorf("listening on %s: %w", a.key, err), closeAll(listeners))
		}
		if nd := s.spec.TCPNoDelay; nd != nil && !*nd {
			l = noDelayOff{l}
		}
		if a.tls {
			l = tls.NewListener(l, s.tlsConfig)
		}
		listeners = append(listeners, l)
	}
	if len(listeners) == 0 {
		return errors.New("unable to listen at any endpoints")
	}
	s.listeners = listeners
	return nil
}

func closeAll(listeners []net.Listener) error {
	var errs []error
	for _, l := range listeners {
		errs = append(errs, l.Close())
	}
	return errors.Join(errs...)
}

// noDelayOff turns TCP_NODELAY off on each connection it accepts, where Go
// turns it on; beast sets it from tcp_nodelay
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_asio_frontend.cc#L1165 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L1083 at v20.2.4).
type noDelayOff struct{ net.Listener }

func (l noDelayOff) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(false) //nolint:errcheck // it fails only on a dead socket, whose first read reports it, and Go's own accept ignores it too
	}
	return c, err
}

// Addrs returns the bound addresses, for tests and the startup log.
func (s *Server) Addrs() []net.Addr {
	addrs := make([]net.Addr, 0, len(s.listeners))
	for _, l := range s.listeners {
		addrs = append(addrs, l.Addr())
	}
	return addrs
}

// Serve accepts on every listener until ctx ends, then drains: Shutdown with
// DrainTimeout, then Close. It returns nil on a clean drain. Requests do not
// see ctx end, but a drain that expires closes their connections and ends
// their contexts, and Serve returns only once every handler has: radosgw
// joins every request before it closes its store
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_appmain.cc#L588-L604 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_appmain.cc#L624-L644 at v20.2.4).
func (s *Server) Serve(ctx context.Context) error {
	if len(s.listeners) == 0 {
		return errors.New("serving with no listener: Listen has not bound one")
	}
	base, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	// A connection's goroutine runs its handlers, so its end is theirs; a
	// hijacked connection's handler is the hijacker's to finish.
	var conns sync.WaitGroup
	srv := s.httpServer(base, &conns)
	g, gctx := errgroup.WithContext(ctx)
	for _, l := range s.listeners {
		g.Go(func() error {
			if err := srv.Serve(framingListener{l, &s.linger}); !errors.Is(err, http.ErrServerClosed) {
				return fmt.Errorf("serving on %s: %w", l.Addr(), err)
			}
			return nil
		})
	}
	g.Go(func() error {
		<-gctx.Done()
		drainCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), s.drain)
		defer cancel()
		var err error
		if shutdownErr := srv.Shutdown(drainCtx); shutdownErr != nil {
			err = fmt.Errorf("draining: %w", shutdownErr)
		}
		s.linger.stopped.Store(true)
		err = errors.Join(err, srv.Close())
		stop()
		return err
	})
	err := g.Wait()
	// Each connection was counted in an accept loop, and every accept loop
	// has returned.
	conns.Wait()
	return err
}

// httpServer is the net/http server Serve runs on every listener, counting
// each connection it accepts in conns and giving each request a context from
// base.
func (s *Server) httpServer(base context.Context, conns *sync.WaitGroup) *http.Server {
	// beast speaks HTTP/1.x alone. The driver also depends on it: it recycles
	// a buffer, a pooled read piece or a prefetched head, as soon as the
	// response's Write returns, which holds for HTTP/1.x, where Write has
	// copied or sent its bytes by then, and not for HTTP/2, whose handler
	// write can return before the frame that holds the slice is sent.
	var protocols http.Protocols
	protocols.SetHTTP1(true)
	return &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: s.spec.RequestTimeout,
		// ReadTimeout times the reads net/http makes of a request no handler
		// serves, the drain of a declared body it has answered 417 among
		// them (sendExpectationFailed through finishRequest and body.Close,
		// net/http/server.go:2280-2296 and :1737, net/http/transfer.go:1019-1039
		// at go1.27.3): one deadline for all of them, armed when the request's
		// header has been read (net/http/server.go:1037-1041 and :1103), where
		// beast times each read of its own. net/http has no hook around the
		// answers it makes itself, so nothing below can time those reads;
		// withDeadlines clears this deadline as the handler starts and times
		// each read the handler makes instead, since an upload or a download
		// may take many timeouts in all.
		ReadTimeout: s.spec.RequestTimeout,
		// WriteTimeout times the answers net/http writes with no handler to
		// write them: the 417 (:2134), and the 431, the 501 and the 400 for a
		// header it cannot read or a Host it refuses, each written straight to
		// the connection (:2087-2124). One deadline covers each, armed once
		// the request's header has been read or has failed to be
		// (readRequest's defer, :1042-1046), where beast arms its timer around
		// every async_write, the 400 after a failed header read included
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_frontend.cc#L133-L136
		// and
		// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_asio_frontend.cc#L280-L282 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L134-L137
		// and
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_asio_frontend.cc#L281-L283 at v20.2.4).
		// A request a handler serves is timed write by write by withDeadlines
		// instead, which arms a deadline of its own before each write, so a
		// download, or a response whose first byte waits on the cluster, is
		// not cut; it clears this whole-request deadline as the handler
		// starts, as it clears the read one, and arms its own around the
		// writes net/http makes from inside the handler, the 100 Continue
		// among them. Setting this leaves the TLS handshake's timeout where it was,
		// the minimum of the three positive ones (tlsHandshakeTimeout,
		// net/http/server.go:969-984).
		WriteTimeout: s.spec.RequestTimeout,
		IdleTimeout:  s.spec.RequestTimeout,
		// OPTIONS * goes to the handler, so it is routed, timed and answered
		// as any other request. net/http would answer it itself, 200 with no
		// request id, after reading up to 4 KiB of a declared body
		// (globalOptionsHandler, net/http/server.go:3432-3434 and :4187-4198),
		// where radosgw answers 405 MethodNotAllowed: a target with no leading
		// slash names no bucket
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest_s3.cc#L4938-L4939 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L5468-L5469 at v20.2.4),
		// the service handler has no OPTIONS op
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_rest.h#L549 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest.h#L561 at v20.2.4),
		// and an op that is null is refused
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_process.cc#L325-L329 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_process.cc#L327-L331 at v20.2.4).
		DisableGeneralOptionsHandler: true,
		MaxHeaderBytes:               s.spec.MaxHeaderSize,
		// beast bounds a request header by its size alone.
		MaxHeaderValueCount: math.MaxInt,
		Protocols:           &protocols,
		BaseContext:         func(net.Listener) context.Context { return base },
		ConnContext:         withFraming,
		ConnState: func(_ net.Conn, state http.ConnState) {
			switch state {
			case http.StateNew:
				conns.Add(1)
			case http.StateHijacked, http.StateClosed:
				conns.Done()
			}
		},
		ErrorLog: slog.NewLogLogger(serverErrors{}, slog.LevelWarn),
	}
}

// serverErrors files each line net/http logs, TLS handshake failures and
// recovered handler panics among them, under one static message.
type serverErrors struct{}

func (serverErrors) Enabled(context.Context, slog.Level) bool { return true }

func (serverErrors) Handle(ctx context.Context, r slog.Record) error {
	slog.WarnContext(ctx, "http server error", slog.String("error", r.Message))
	return nil
}

func (h serverErrors) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h serverErrors) WithGroup(string) slog.Handler { return h }
