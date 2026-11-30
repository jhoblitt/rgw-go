package cli_test

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"reflect"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/metrics"
)

const (
	// bounded is the one deadline a spec drives, short enough to wait out,
	// and generous is every other, which no spec waits for.
	bounded  = 300 * time.Millisecond
	generous = 10 * time.Second
	// margin is the grace a spec allows a wait past a timeout the code it
	// waits on holds itself to.
	margin = time.Second
	// byBounded is the longest a connection may live for its end to be
	// bounded's doing rather than one of the rest: midway between the two
	// deadlines it has to tell apart. A spec's measurement runs longer than
	// the deadline that fired and never shorter (endedBounded), so a
	// connection generous ended is never seen in under generous, and halving
	// the gap keeps that whole while still leaving a loaded runner seconds of
	// scheduling delay. The second this once allowed left far less than the
	// gap affords: two of these specs failed twice in three hours on pull
	// requests that touch nothing here, under -race on a shared runner.
	byBounded = bounded + (generous-bounded)/2
	// awaited is how long a spec waits for that end. It is past generous so
	// that a connection a later deadline ended is read and blamed on that
	// deadline, where a shorter wait would only report that nothing ended
	// the connection in time.
	awaited = generous + margin
	// watched is how long a spec asks a pprof endpoint to watch the
	// process, past both deadlines it runs under.
	watched = time.Second
	// metricsPoll is how often these specs poll.
	metricsPoll = 10 * time.Millisecond
)

// drainsWhenTheSpecEnds ends the listener g serves when the spec does, and
// expects its drain to finish.
func drainsWhenTheSpecEnds(cancel context.CancelFunc, g *errgroup.Group) {
	GinkgoHelper()
	DeferCleanup(func() {
		cancel()
		served := make(chan error, 1)
		go func() { served <- g.Wait() }()
		Eventually(served).WithTimeout(frontend.DrainTimeout + margin).WithPolling(metricsPoll).Should(Receive(BeNil()))
	})
}

// serveMetricsOn serves reg and net/http/pprof on ln under d until the spec
// ends.
func serveMetricsOn(ctx context.Context, ln net.Listener, d cli.MetricsDeadlines, reg *metrics.Registry) {
	GinkgoHelper()
	serveCtx, cancel := context.WithCancel(ctx)
	g, gctx := errgroup.WithContext(serveCtx)
	cli.ServeMetricsWithin(gctx, g, ln, reg, d)
	drainsWhenTheSpecEnds(cancel, g)
}

// metricsAddr serves a metrics listener on a loopback port under d until the
// spec ends, and returns its address.
func metricsAddr(ctx context.Context, d cli.MetricsDeadlines) string {
	GinkgoHelper()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	serveMetricsOn(ctx, ln, d, metrics.New())
	return ln.Addr().String()
}

// servedMetricsServer serves a metrics listener the way serve does, until
// the spec ends, and returns the server serve composed for it.
func servedMetricsServer(ctx context.Context) *http.Server {
	GinkgoHelper()
	ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
	Expect(err).NotTo(HaveOccurred())
	serveCtx, cancel := context.WithCancel(ctx)
	g, gctx := errgroup.WithContext(serveCtx)
	srv := cli.ServeMetrics(gctx, g, ln, metrics.New())
	drainsWhenTheSpecEnds(cancel, g)
	return srv
}

// symbolize posts counters to the symbol lookup on addr and returns the
// response and its body.
func symbolize(ctx context.Context, addr, counters string) (*http.Response, string) {
	GinkgoHelper()
	c := dialMetrics(ctx, addr)
	Expect(c.SetDeadline(time.Now().Add(generous))).To(Succeed())
	sendOn(c, "POST /debug/pprof/symbol HTTP/1.1\r\nHost: m\r\nContent-Length: "+strconv.Itoa(len(counters))+"\r\n\r\n")
	sendOn(c, counters)
	return answerTo(c)
}

// symbolizeQuery asks the symbol lookup on addr about counters the other way
// it takes them, in the query of a GET, and returns the response and its
// body.
func symbolizeQuery(ctx context.Context, addr, counters string) (*http.Response, string) {
	GinkgoHelper()
	c := dialMetrics(ctx, addr)
	Expect(c.SetDeadline(time.Now().Add(generous))).To(Succeed())
	sendOn(c, "GET /debug/pprof/symbol?"+counters+" HTTP/1.1\r\nHost: m\r\n\r\n")
	return answerTo(c)
}

// answerTo reads one response from c.
func answerTo(c *net.TCPConn) (*http.Response, string) {
	GinkgoHelper()
	res, err := http.ReadResponse(bufio.NewReader(c), nil)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(res.Body.Close)
	read, err := io.ReadAll(res.Body)
	Expect(err).NotTo(HaveOccurred())
	return res, string(read)
}

// dialMetrics dials addr, closing the connection when the spec ends.
func dialMetrics(ctx context.Context, addr string) *net.TCPConn {
	GinkgoHelper()
	var dialer net.Dialer
	c, err := dialer.DialContext(ctx, "tcp", addr)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(c.Close()).To(Or(Succeed(), MatchError(net.ErrClosed))) })
	tc, ok := c.(*net.TCPConn)
	Expect(ok).To(BeTrue(), "a loopback dial gives a TCP connection")
	return tc
}

// sendOn writes request to c, which holds no deadline of its own, so that a
// spec reads what the server did rather than a deadline of its own making.
func sendOn(c *net.TCPConn, request string) {
	GinkgoHelper()
	Expect(io.WriteString(c, request)).To(Equal(len(request)))
}

// endedAfter returns how long after began the server ended c, and whatever
// it sent before that; a connection still open after awaited fails the spec.
func endedAfter(c *net.TCPConn, began time.Time) (time.Duration, string) {
	GinkgoHelper()
	Expect(c.SetReadDeadline(time.Now().Add(awaited))).To(Succeed())
	sent, err := io.ReadAll(c)
	Expect(err).NotTo(HaveOccurred(), "the server did not end the connection within %s", awaited)
	return time.Since(began), string(sent)
}

// endedBounded expects the deadline the spec set to bounded to be what ended
// the connection: later than it and well before any other. A spec starts its
// clock before it dials, the one origin earlier than every point net/http
// arms a deadline from: accept, for the header deadline of a connection's
// first request (net/http/server.go:2058-2060 at go1.27.3) and for the read
// deadline, whose expiry is readRequest's t0 plus the timeout and not the
// moment the header lands (:1037-1040 and :1103); the end of the previous
// response, for the idle deadline (:2183-2187); and the return of
// readRequest, for the write deadline (:1042-1046). So took runs longer than
// the deadline that fired and never shorter, by the dial and whatever the
// spec sends before the wait. It ran shorter when a spec started its clock
// after the dial instead, by up to 190 us of the 300 ms it was testing, and
// the idle spec failed its lower bound 5 times in 40 on one P.
func endedBounded(took time.Duration) {
	GinkgoHelper()
	Expect(took).To(BeNumerically(">=", bounded), "the connection ended before the deadline it ran under")
	Expect(took).To(BeNumerically("<", byBounded), "another deadline, or none, ended the connection")
}

// stalling hands out connections whose send buffer is too small to take a
// response the client does not read, so the server's write blocks, and
// reports when the server closes one.
type stalling struct {
	net.Listener
	closed chan time.Time
}

func (l *stalling) Accept() (net.Conn, error) {
	c, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		// 36 KiB was in flight with both ends at this size.
		_ = tc.SetWriteBuffer(1024) //nolint:errcheck // a connection the kernel refuses the option on fails the spec by not blocking
	}
	return &closedConn{Conn: c, closed: l.closed}, nil
}

// closedConn reports when the server closed it.
type closedConn struct {
	net.Conn
	once   sync.Once
	closed chan time.Time
}

func (c *closedConn) Close() error {
	c.once.Do(func() { c.closed <- time.Now() })
	return c.Conn.Close()
}

// block holds a goroutine depth frames deep until done closes, so that the
// listener's own goroutine dump is far larger than any buffer the spec's
// connection holds.
func block(depth int, done <-chan struct{}) {
	if depth > 0 {
		block(depth-1, done)
		return
	}
	<-done
}

// The metrics listener takes connections from whoever can reach
// --metrics-addr and serves pprof, and none of its handlers reads a body as
// it works or streams a response of its own, so the http.Server's own
// deadlines bound every read and write it makes. These specs drive a
// connection to a real serveMetrics listener for each of them. They are not
// per release: the listener has no release branch, serving the same registry
// and the same pprof endpoints under either.
var _ = Describe("the metrics listener's deadlines", func() {
	Describe("the read timeout", func() {
		// Without it, net/http's own drain of the body the request promised
		// has no deadline at all, and the connection and its goroutine are
		// held for as long as the peer stays silent.
		It("ends a request whose declared body never arrives, holding the answer until it does", func(ctx SpecContext) {
			addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: generous, Read: bounded, Write: generous, Idle: generous})
			began := time.Now()
			c := dialMetrics(ctx, addr)
			sendOn(c, "POST /metrics HTTP/1.1\r\nHost: m\r\nContent-Length: 100\r\n\r\n")
			// With no handler asking for full duplex, net/http reads the
			// body it was promised before it sends the response the handler
			// has already written, so that read is the whole request's hold.
			Expect(c.SetReadDeadline(time.Now().Add(bounded / 2))).To(Succeed())
			Expect(c.Read(make([]byte, 1))).Error().To(MatchError(os.ErrDeadlineExceeded),
				"the answer was sent while the promised body was still outstanding")
			took, sent := endedAfter(c, began)
			Expect(sent).To(HavePrefix("HTTP/1.1 200 OK"), "the answer net/http held while it read")
			endedBounded(took)
		})

		It("ends the drain of a declared body net/http refused itself, no handler having run", func(ctx SpecContext) {
			addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: generous, Read: bounded, Write: generous, Idle: generous})
			began := time.Now()
			c := dialMetrics(ctx, addr)
			sendOn(c, "POST /metrics HTTP/1.1\r\nHost: m\r\nExpect: everything\r\nContent-Length: 100\r\n\r\n")
			took, sent := endedAfter(c, began)
			Expect(sent).To(HavePrefix("HTTP/1.1 417 Expectation Failed"),
				"net/http answers an Expect it does not know with no handler, then reads the body it was promised")
			endedBounded(took)
		})
	})

	Describe("the header timeout", func() {
		It("ends a request whose header never finishes, as it did before the other deadlines", func(ctx SpecContext) {
			addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: bounded, Read: generous, Write: generous, Idle: generous})
			began := time.Now()
			c := dialMetrics(ctx, addr)
			sendOn(c, "GET /metrics HTTP/1.1\r\nHost: m\r\n")
			took, sent := endedAfter(c, began)
			Expect(sent).To(BeEmpty())
			endedBounded(took)
		})
	})

	Describe("the idle timeout", func() {
		It("closes a kept-alive connection left idle after a request", func(ctx SpecContext) {
			addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: generous, Read: generous, Write: generous, Idle: bounded})
			began := time.Now()
			c := dialMetrics(ctx, addr)
			Expect(c.SetReadDeadline(time.Now().Add(generous))).To(Succeed())
			sendOn(c, "GET /metrics HTTP/1.1\r\nHost: m\r\n\r\n")
			res, err := http.ReadResponse(bufio.NewReader(c), nil)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(res.Body.Close)
			Expect(io.ReadAll(res.Body)).NotTo(BeEmpty())
			Expect(res).To(HaveHTTPStatus(http.StatusOK))

			took, sent := endedAfter(c, began)
			Expect(sent).To(BeEmpty())
			endedBounded(took)
		})
	})

	Describe("the write timeout", func() {
		// net/http arms it when the request's header has been read, so it
		// covers the time a response takes to be produced as well as sent;
		// net/http/pprof pushes it out by the time an endpoint spends
		// watching the process, which is why it can be set at all.
		DescribeTable("does not cut an endpoint that watches the process for longer than it, or than the read timeout",
			func(ctx SpecContext, target string, body types.GomegaMatcher) {
				addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: generous, Read: bounded, Write: bounded, Idle: generous})
				c := dialMetrics(ctx, addr)
				Expect(c.SetReadDeadline(time.Now().Add(generous))).To(Succeed())
				began := time.Now()
				sendOn(c, "GET "+target+" HTTP/1.1\r\nHost: m\r\n\r\n")
				res, err := http.ReadResponse(bufio.NewReader(c), nil)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(res.Body.Close)
				read, err := io.ReadAll(res.Body)
				Expect(err).NotTo(HaveOccurred(), "the response was cut short")
				Expect(res).To(HaveHTTPStatus(http.StatusOK))
				Expect(string(read)).To(body)
				Expect(time.Since(began)).To(BeNumerically(">=", watched),
					"the endpoint answered before it had watched for its whole second")
			},
			// A CPU profile and a delta profile come back gzipped; a trace
			// comes back in the runtime's own format.
			Entry("a CPU profile", "/debug/pprof/profile?seconds=1", HavePrefix("\x1f\x8b")),
			Entry("a delta heap profile", "/debug/pprof/heap?seconds=1", HavePrefix("\x1f\x8b")),
			Entry("a trace", "/debug/pprof/trace?seconds=1", Not(BeEmpty())),
		)

		It("ends a peer that asks for a response and never reads it", func(ctx SpecContext) {
			done := make(chan struct{})
			DeferCleanup(func() { close(done) })
			for range 300 {
				go block(20, done)
			}
			ln, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
			Expect(err).NotTo(HaveOccurred())
			closed := make(chan time.Time, 1)
			serveMetricsOn(ctx, &stalling{Listener: ln, closed: closed},
				cli.MetricsDeadlines{Header: generous, Read: generous, Write: bounded, Idle: generous}, metrics.New())
			began := time.Now()
			c := dialMetrics(ctx, ln.Addr().String())
			Expect(c.SetReadBuffer(1024)).To(Succeed())
			sendOn(c, "GET /debug/pprof/goroutine?debug=2 HTTP/1.1\r\nHost: m\r\n\r\n")

			var at time.Time
			Eventually(closed).WithTimeout(awaited).WithPolling(metricsPoll).Should(Receive(&at),
				"the server held the connection, and the goroutine writing to it, past its write timeout")
			endedBounded(at.Sub(began))
		})
	})

	// The deadlines bound a symbol lookup in time; its size is bounded by
	// maxMetricsBody, since pprof.Symbol buffers a line naming the symbol for
	// every program counter it is given, in whichever of the two forms.
	Describe("the size a symbol lookup answers for", func() {
		It("refuses a body over the cap, having buffered no line for the counters in it", func(ctx SpecContext) {
			Expect(cli.MaxMetricsBody).To(BeNumerically("<=", 256<<10), "the spec sends the cap and a little more")
			addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: generous, Read: generous, Write: generous, Idle: generous})
			// A counter of zero names no symbol, so a line for each would
			// be the handler's doing and not this body's size.
			res, read := symbolize(ctx, addr, strings.Repeat("0+", (cli.MaxMetricsBody+(1<<10))/2))
			Expect(res).To(HaveHTTPStatus(http.StatusOK))
			Expect(read).To(ContainSubstring("reading request: http: request body too large"))
			Expect(read).To(HaveLen(len("num_symbols: 1\nreading request: http: request body too large\n")))
		})

		It("refuses a query over the cap, which no body cap would bound", func(ctx SpecContext) {
			addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: generous, Read: generous, Write: generous, Idle: generous})
			// net/http reads 4 KiB past the header allowance before it
			// refuses, so the query clears that too.
			res, _ := symbolizeQuery(ctx, addr, strings.Repeat("0+", (cli.MaxMetricsBody+(8<<10))/2))
			Expect(res).To(HaveHTTPStatus(http.StatusRequestHeaderFieldsTooLarge),
				"the counters ride in the query of a GET, where only the header allowance bounds them")
		})

		It("answers a lookup under the cap with the symbol for the counter it names", func(ctx SpecContext) {
			addr := metricsAddr(ctx, cli.MetricsDeadlines{Header: generous, Read: generous, Write: generous, Idle: generous})
			pc := reflect.ValueOf(block).Pointer()
			res, read := symbolize(ctx, addr, fmt.Sprintf("%#x+", pc))
			Expect(res).To(HaveHTTPStatus(http.StatusOK))
			Expect(read).To(HavePrefix("num_symbols: 1\n"))
			Expect(read).To(ContainSubstring(runtime.FuncForPC(pc).Name()), "the cap leaves a lookup of a few counters alone")
		})
	})

	// Every spec above serves under bounds of its own, so none of them
	// touches what serve composes. With serve's four deadlines at zero the
	// whole package still passed, and that is not even the behavior this
	// listener had before them: net/http reads a zero header timeout as the
	// read timeout, which would then be zero too. The specs above are the
	// wire-level proof that net/http honors each field; this one is the
	// proof that the listener serve runs carries them.
	Describe("the bounds serve composes for the listener", func() {
		It("holds it to every one of net/http's four deadlines and to the body cap in both forms", func(ctx SpecContext) {
			srv := servedMetricsServer(ctx)
			Expect(srv.ReadHeaderTimeout).To(Equal(10*time.Second), "the header read's own budget")
			Expect(srv.ReadTimeout).To(Equal(10*time.Second), "every read a request makes, the one this task closed")
			Expect(srv.WriteTimeout).To(Equal(2*time.Minute), "producing and sending a response")
			Expect(srv.IdleTimeout).To(Equal(10*time.Second), "the wait between requests on a kept-alive connection")
			Expect(srv.MaxHeaderBytes).To(Equal(cli.MaxMetricsBody),
				"a symbol lookup answers for the same size whichever form it takes, the query's bound being this")
		})
	})
})
