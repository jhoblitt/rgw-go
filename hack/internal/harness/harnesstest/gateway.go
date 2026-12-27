package harnesstest

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"net/http/httptrace"
	"slices"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Site is where a gateway finds its zone: the options that name it, as a
// command line takes them. A cephsite.Store is one.
type Site interface{ Args() []string }

// RgwGo is a real rgw-go that a spec started.
type RgwGo struct {
	// URL is where it answers S3, and Metrics the address, host and port, of
	// its metrics and its profiles.
	URL, Metrics string
}

// StartRgwGo starts rgw-go serve on site, as the client of the make
// check-cluster run the spec is part of, and returns once it answers. The
// spec's end stops it.
func StartRgwGo(ctx context.Context, site Site) RgwGo {
	GinkgoHelper()
	addr, metrics := freeAddr(ctx), freeAddr(ctx)
	s := cephtest.StartRGWGo(cephtest.Serve, slices.Concat([]string{
		"--metrics-addr=" + metrics, "--", "--conf=" + cephtest.Conf(), "--name=" + cephtest.RunClient(),
		"--rgw-frontends=beast endpoint=" + addr,
		"--rgw-enable-gc-threads=false", "--rgw-enable-lc-threads=false",
	}, site.Args()))
	g := RgwGo{URL: "http://" + addr, Metrics: metrics}
	Eventually(func(ctx context.Context) error {
		if code := s.ExitCode(); code != -1 {
			return StopTrying(fmt.Sprintf("rgw-go exited %d", code))
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, g.URL+"/", http.NoBody)
		if err != nil {
			return err
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			return err
		}
		return resp.Body.Close()
	}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(20 * time.Millisecond).Should(Succeed())
	return g
}

// freeAddr is a loopback address whose port was free a moment ago.
func freeAddr(ctx context.Context) string {
	GinkgoHelper()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	Expect(ln.Close()).To(Succeed())
	return ln.Addr().String()
}

// Wire is what the requests of a context sent, as net/http tells of each while
// it sends it to the gateway.
type Wire struct {
	// Answering, when set, is called as the nth answer, from 1, begins to
	// arrive, before the request's caller has any of it.
	Answering func(n int)

	mu       sync.Mutex
	sending  http.Header
	requests []http.Header
	conns    int
	sent     int
	answers  int
}

// Trace is ctx for the requests that w hears.
func (w *Wire) Trace(ctx context.Context) context.Context {
	return httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{
		GotConn: func(c httptrace.GotConnInfo) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if !c.Reused {
				w.conns++
			}
		},
		WroteHeaderField: func(name string, values []string) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if w.sending == nil {
				w.sending = http.Header{}
			}
			w.sending[http.CanonicalHeaderKey(name)] = slices.Clone(values)
		},
		WroteHeaders: func() {
			w.mu.Lock()
			defer w.mu.Unlock()
			w.requests, w.sending = append(w.requests, w.sending), nil
		},
		WroteRequest: func(r httptrace.WroteRequestInfo) {
			w.mu.Lock()
			defer w.mu.Unlock()
			if r.Err == nil {
				w.sent++
			}
		},
		GotFirstResponseByte: func() {
			w.mu.Lock()
			w.answers++
			n := w.answers
			w.mu.Unlock()
			if w.Answering != nil {
				w.Answering(n)
			}
		},
	})
}

// Requests are the headers of the requests sent, in order. Of requests sent
// side by side only their number is right, since their headers mix.
func (w *Wire) Requests() []http.Header {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.requests)
}

// Conns is how many connections were made.
func (w *Wire) Conns() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.conns
}

// Sent is how many requests were sent whole, their bodies too.
func (w *Wire) Sent() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.sent
}

// Answers is how many answers began to arrive.
func (w *Wire) Answers() int {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.answers
}
