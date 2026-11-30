package frontend_test

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/frontend"
)

// timed serves h on a plain loopback listener under request_timeout_ms
// timeout and returns its address.
func timed(ctx SpecContext, timeout time.Duration, h http.Handler) string {
	GinkgoHelper()
	s := start(frontend.Spec{
		Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: timeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
	}, h)
	serve(ctx, s)
	return s.Addrs()[0].String()
}

// timedClient serves h under request_timeout_ms timeout on a plain or a TLS
// loopback listener, and returns its base URL and a client for it.
func timedClient(ctx SpecContext, secure bool, timeout time.Duration, h http.Handler) (string, *http.Client) {
	GinkgoHelper()
	spec := frontend.Spec{RequestTimeout: timeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize}
	scheme := "http://"
	var tlsConfig *tls.Config
	if secure {
		cert, _, roots := writeCertificate(GinkgoT().TempDir(), true)
		spec.SSLEndpoints, spec.SSLCertificate = []string{"127.0.0.1:0"}, cert
		scheme, tlsConfig = "https://", &tls.Config{RootCAs: roots, MinVersion: tls.VersionTLS12}
	} else {
		spec.Endpoints = []string{"127.0.0.1:0"}
	}
	s := start(spec, h)
	serve(ctx, s)
	return scheme + s.Addrs()[0].String(), newClient(tlsConfig)
}

// refuseRequest answers 405 without reading the request body, as the S3
// handler answers a method no op serves, and reports each request it saw.
func refuseRequest(seen chan<- string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		select {
		case seen <- r.Method + " " + r.RequestURI:
		default:
		}
		http.Error(w, "MethodNotAllowed", http.StatusMethodNotAllowed)
	}
}

// trickle is a request body of pieces bytes, "0" onwards, one every every.
type trickle struct {
	pieces, sent int
	every        time.Duration
}

func (t *trickle) Read(p []byte) (int, error) {
	if t.sent >= t.pieces {
		return 0, io.EOF
	}
	time.Sleep(t.every)
	p[0] = byte('0' + t.sent)
	t.sent++
	return 1, nil
}

// readSlowly reads r a byte at a time, waiting every between reads.
func readSlowly(r io.Reader, every time.Duration) string {
	GinkgoHelper()
	var got []byte
	buf := make([]byte, 1)
	for {
		n, err := r.Read(buf)
		got = append(got, buf[:n]...)
		if err != nil {
			Expect(err).To(MatchError(io.EOF))
			return string(got)
		}
		time.Sleep(every)
	}
}

var _ = Describe("a request target of *", func() {
	DescribeTable("hands a request whose target is * to its handler, where net/http would answer an OPTIONS itself",
		func(ctx SpecContext, method string) {
			seen := make(chan string, 1)
			c := dial(ctx, timed(ctx, opTimeout, refuseRequest(seen)))
			send(c, method+" * HTTP/1.1\r\nHost: s3\r\n\r\n")
			Expect(readResponse(bufio.NewReader(c))).To(And(
				HaveHTTPStatus(http.StatusMethodNotAllowed), HaveHTTPBody("MethodNotAllowed\n")))
			Expect(seen).To(Receive(Equal(method + " *")))
		},
		Entry("OPTIONS, which net/http answers 200 with its own handler", http.MethodOptions),
		Entry("GET, which it hands over as before", http.MethodGet),
	)

	// Behind the handler the read of a body the handler leaves unread is
	// timed, where net/http's own OPTIONS handler reads up to 4 KiB of it
	// under no deadline at all.
	DescribeTable("ends the connection of an OPTIONS * whose declared body never arrives",
		func(ctx SpecContext, request string) {
			c := dial(ctx, timed(ctx, opTimeout, refuseRequest(nil)))
			send(c, request)
			r := bufio.NewReader(c)
			Expect(readResponse(r)).To(And(
				HaveHTTPStatus(http.StatusMethodNotAllowed), HaveHTTPBody("MethodNotAllowed\n")))
			closedWithin(c, r, time.Second)
		},
		Entry("by a Content-Length", "OPTIONS * HTTP/1.1\r\nHost: s3\r\nContent-Length: 5\r\n\r\n"),
		Entry("by a chunk that never finishes", "OPTIONS * HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n5\r\nab"),
		Entry("as HTTP/1.0", "OPTIONS * HTTP/1.0\r\nContent-Length: 5\r\n\r\n"),
	)
})

var _ = Describe("the server's request timeout", func() {
	// A request whose Expect is not 100-continue is answered by net/http
	// itself, which then reads what a declared body still owes with no
	// handler to time that read: the http.Server's read timeout bounds it.
	It("ends the connection of a request it answers 417 whose declared body never arrives", func(ctx SpecContext) {
		seen := make(chan string, 1)
		c := dial(ctx, timed(ctx, opTimeout, refuseRequest(seen)))
		send(c, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nExpect: 200\r\nContent-Length: 5\r\n\r\n")
		r := bufio.NewReader(c)
		Expect(readResponse(r)).To(And(HaveHTTPStatus(http.StatusExpectationFailed), HaveHTTPBody(BeEmpty())))
		closedWithin(c, r, time.Second)
		Expect(seen).NotTo(Receive(), "no handler ran")
	})

	It("ends the connection of a request it answers 417 whose body arrives, as it did before", func(ctx SpecContext) {
		c := dial(ctx, timed(ctx, opTimeout, refuseRequest(nil)))
		send(c, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nExpect: 200\r\nContent-Length: 5\r\n\r\nhello")
		r := bufio.NewReader(c)
		Expect(readResponse(r)).To(And(HaveHTTPStatus(http.StatusExpectationFailed), HaveHTTPBody(BeEmpty())))
		closedWithin(c, r, time.Second)
	})

	// The read timeout is armed per request, when the request's header has
	// been read, so a connection serves on.
	It("serves a second request on a kept connection and bounds its reads from its own start", func(ctx SpecContext) {
		c := dial(ctx, timed(ctx, opTimeout, refuseRequest(nil)))
		r := bufio.NewReader(c)
		send(c, "GET /b/o HTTP/1.1\r\nHost: s3\r\n\r\n")
		Expect(readResponse(r)).To(And(
			HaveHTTPStatus(http.StatusMethodNotAllowed), HaveHTTPBody("MethodNotAllowed\n")))
		send(c, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nExpect: 200\r\nContent-Length: 5\r\n\r\n")
		Expect(readResponse(r)).To(And(HaveHTTPStatus(http.StatusExpectationFailed), HaveHTTPBody(BeEmpty())))
		closedWithin(c, r, time.Second)
	})

	// A request a handler serves is timed read by read and write by write,
	// with no bound on the request as a whole, as beast's timer is.
	DescribeTable("serves a body that arrives in pieces, each inside the timeout and more than one timeout in all",
		func(ctx SpecContext, secure bool) {
			const pieces = 5
			base, client := timedClient(ctx, secure, opTimeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer GinkgoRecover()
				body, err := io.ReadAll(r.Body)
				Expect(err).NotTo(HaveOccurred())
				_, err = w.Write(body)
				Expect(err).NotTo(HaveOccurred())
			}))
			req, err := http.NewRequestWithContext(ctx, http.MethodPut, base+"/b/o", &trickle{pieces: pieces, every: opTimeout / 2})
			Expect(err).NotTo(HaveOccurred())
			req.ContentLength = pieces
			began := time.Now()
			res, err := client.Do(req)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(res.Body.Close)
			Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("01234")))
			Expect(time.Since(began)).To(BeNumerically(">", 2*opTimeout))
		},
		Entry("on a plain listener", false),
		Entry("on a TLS listener", true),
	)

	DescribeTable("delivers a response whose pieces each beat the timeout, read as slowly",
		func(ctx SpecContext, secure bool) {
			const pieces = 5
			base, client := timedClient(ctx, secure, opTimeout, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				defer GinkgoRecover()
				rc := http.NewResponseController(w)
				for i := range pieces {
					fmt.Fprintf(w, "%d", i)
					Expect(rc.Flush()).To(Succeed())
					time.Sleep(opTimeout / 2)
				}
			}))
			began := time.Now()
			res, err := get(ctx, client, base+"/b/o")
			Expect(err).NotTo(HaveOccurred())
			Expect(readSlowly(res.Body, opTimeout/2)).To(Equal("01234"))
			Expect(time.Since(began)).To(BeNumerically(">", 2*opTimeout))
		},
		Entry("on a plain listener", false),
		Entry("on a TLS listener", true),
	)

	DescribeTable("answers a request with no body whose handler outlasts the timeout",
		func(ctx SpecContext, secure bool) {
			base, client := timedClient(ctx, secure, opTimeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				defer GinkgoRecover()
				select {
				case <-time.After(3 * opTimeout):
					fmt.Fprint(w, "live")
				case <-r.Context().Done():
					http.Error(w, "the request ended while its handler ran", http.StatusInternalServerError)
				}
			}))
			Expect(get(ctx, client, base+"/b/o")).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("live")))
		},
		Entry("on a plain listener", false),
		Entry("on a TLS listener", true),
	)

	// A handler that panics unwinds through the wrapper, and net/http reads the
	// body it left unread in its connection loop's defer before it closes the
	// connection.
	It("ends the connection of a request whose handler panicked with its body unread", func(ctx SpecContext) {
		c := dial(ctx, timed(ctx, opTimeout, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
			panic(http.ErrAbortHandler)
		})))
		send(c, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nContent-Length: 5\r\n\r\n")
		closedWithin(c, bufio.NewReader(c), time.Second)
	})

	// The answers net/http writes with no handler to write them — the 417,
	// the 400, the 431, the 501 — are each under 200 bytes and carry
	// Connection: close, so no client has been made to stall one and no spec
	// can; what bounds them is the http.Server's write timeout, where beast
	// arms a timer around every write of its own.
	DescribeTable("bounds every operation net/http makes without a handler by request_timeout_ms",
		func(timeout time.Duration) {
			s, err := frontend.New(frontend.Spec{Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: timeout}, refuseRequest(nil))
			Expect(err).NotTo(HaveOccurred())
			Expect(frontend.HTTPServerOf(s)).To(And(
				HaveField("ReadHeaderTimeout", timeout),
				HaveField("ReadTimeout", timeout),
				HaveField("WriteTimeout", timeout),
				HaveField("IdleTimeout", timeout),
			))
		},
		Entry("a positive request_timeout_ms", opTimeout),
		Entry("request_timeout_ms=0, which arms nothing anywhere", time.Duration(0)),
	)

	// net/http writes the 100 Continue inside the handler's first read of the
	// body, and that read's own arm bounds it, one timeout from the read
	// rather than from the header: this handler reads three timeouts late, so
	// a deadline armed when the header was read would have been two timeouts
	// past, where beast times its own interim write from that write's start.
	It("sends the 100 Continue of a handler that reads the body more than one timeout after the header", func(ctx SpecContext) {
		addr := timed(ctx, opTimeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			select {
			case <-time.After(3 * opTimeout):
			case <-r.Context().Done():
				http.Error(w, "the request ended while its handler waited", http.StatusInternalServerError)
				return
			}
			body, err := io.ReadAll(r.Body)
			Expect(err).NotTo(HaveOccurred())
			_, err = w.Write(body)
			Expect(err).NotTo(HaveOccurred())
		}))
		c := dial(ctx, addr)
		send(c, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nExpect: 100-continue\r\nContent-Length: 5\r\n\r\n")
		r := bufio.NewReader(c)
		Expect(readResponse(r)).To(HaveHTTPStatus(http.StatusContinue))
		send(c, "hello")
		Expect(readResponse(r)).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("hello")))
	})

	// A handler that hijacks takes the connection over with the deadlines
	// net/http cleared for it, since the wrapper's arming after the handler
	// would otherwise leave it one timeout to live. The hijacker answers five
	// timeouts after the handler returned, so such a deadline would have been
	// four timeouts past when it wrote.
	It("leaves a connection its handler hijacked to the hijacker, deadlines and all", func(ctx SpecContext) {
		answer := make(chan struct{})
		wrote, read := make(chan error, 1), make(chan string, 1)
		addr := timed(ctx, opTimeout, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			defer GinkgoRecover()
			conn, buf, err := http.NewResponseController(w).Hijack()
			Expect(err).NotTo(HaveOccurred())
			go func() {
				defer GinkgoRecover()
				<-answer
				_, err := conn.Write([]byte("HTTP/1.1 200 OK\r\nContent-Length: 2\r\n\r\nhi"))
				wrote <- err
				body := make([]byte, 5)
				_, readErr := io.ReadFull(buf, body)
				// Every assertion of this goroutine's runs before the send
				// the spec's last Eventually waits on.
				Expect(conn.Close()).To(Succeed())
				if readErr != nil {
					read <- readErr.Error()
					return
				}
				read <- string(body)
			}()
		}))
		c := dial(ctx, addr)
		// The declared body never arrives, so the arming after the handler
		// would arm the read deadline as well as the write one.
		send(c, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nContent-Length: 5\r\n\r\n")
		quietFor(c, 5*opTimeout)
		close(answer)
		Eventually(wrote).WithTimeout(time.Second).WithPolling(poll).Should(Receive(BeNil()))
		Expect(readResponse(bufio.NewReader(c))).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("hi")))
		send(c, "hello")
		Eventually(read).WithTimeout(time.Second).WithPolling(poll).Should(Receive(Equal("hello")))
	})

	It("arms no deadline for request_timeout_ms=0, the read of a body it answered 417 included", func(ctx SpecContext) {
		c := dial(ctx, timed(ctx, 0, refuseRequest(nil)))
		send(c, "PUT /b/o HTTP/1.1\r\nHost: s3\r\nExpect: 200\r\nContent-Length: 5\r\n\r\n")
		r := bufio.NewReader(c)
		Expect(readResponse(r)).To(And(HaveHTTPStatus(http.StatusExpectationFailed), HaveHTTPBody(BeEmpty())))
		Expect(c.SetReadDeadline(time.Now().Add(5 * opTimeout))).To(Succeed())
		n, err := r.Read(make([]byte, 1))
		Expect(n).To(BeZero())
		Expect(err).To(MatchError(os.ErrDeadlineExceeded), "the connection was ended without a timeout")
	})
})
