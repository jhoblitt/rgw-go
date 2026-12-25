package frontend_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/frontend"
)

// served records the path of each request a handler ran for.
type served struct {
	mu    sync.Mutex
	paths []string
}

// ServeHTTP echoes the body.
func (s *served) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.add(r.URL.Path)
	body, err := io.ReadAll(r.Body)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	_, _ = w.Write(body) //nolint:errcheck // a spec that expects the response reads it
}

func (s *served) add(path string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.paths = append(s.paths, path)
}

func (s *served) list() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.paths...)
}

// framingTimeout is long enough that no spec below takes a connection its
// timeout ended for one the frontend closed.
const framingTimeout = 8 * time.Second

// connect serves h on a plain or a TLS loopback listener and returns a raw
// connection to it. A non-nil wrap goes around each connection the server
// accepts on a plain listener.
func connect(ctx context.Context, secure bool, h http.Handler, wrap func(net.Conn) net.Conn) net.Conn {
	GinkgoHelper()
	s, open := framingServer(secure, framingTimeout, h)
	if wrap != nil && !secure {
		frontend.WrapAccepted(s, 0, wrap)
	}
	serve(ctx, s)
	return open(ctx)
}

// framingServer listens for h on a plain or a TLS loopback port, and returns
// what connects to it once it is served.
func framingServer(secure bool, timeout time.Duration, h http.Handler) (*frontend.Server, func(context.Context) net.Conn) {
	GinkgoHelper()
	spec := frontend.Spec{RequestTimeout: timeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize}
	if !secure {
		spec.Endpoints = []string{"127.0.0.1:0"}
		s := start(spec, h)
		return s, func(ctx context.Context) net.Conn { return dial(ctx, s.Addrs()[0].String()) }
	}
	cert, _, roots := writeCertificate(GinkgoT().TempDir(), true)
	spec.SSLEndpoints, spec.SSLCertificate = []string{"127.0.0.1:0"}, cert
	s := start(spec, h)
	return s, func(ctx context.Context) net.Conn {
		c := tls.Client(dial(ctx, s.Addrs()[0].String()),
			&tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12})
		Expect(c.HandshakeContext(ctx)).To(Succeed())
		return c
	}
}

// isClosed reports whether err is what a client reads from a connection the
// server closed: a reset when it closed with bytes it had not read.
func isClosed(err error) bool {
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
}

// saysClose reports whether res carried Connection: close, which
// http.ReadResponse takes out of an HTTP/1.1 response's header and leaves in
// an HTTP/1.0 one's, whose Close is set without it too.
func saysClose(res *http.Response) bool {
	if !res.ProtoAtLeast(1, 1) {
		return res.Header.Get("Connection") == "close"
	}
	return res.Close
}

// expectClosed expects the server to have closed c, sending nothing more.
func expectClosed(c net.Conn, r *bufio.Reader) {
	GinkgoHelper()
	Expect(c.SetReadDeadline(time.Now().Add(framingTimeout / 2))).To(Succeed())
	n, err := r.Read(make([]byte, 1))
	Expect(n).To(BeZero(), "the server answered a request it must not read")
	Expect(isClosed(err)).To(BeTrue(), "the connection was kept: %v", err)
}

const (
	chunkedBody = "3\r\nabc\r\n0\r\n\r\n"
	// behind is a request written behind another in one write.
	behind = "GET /behind HTTP/1.1\r\nHost: s3\r\n\r\n"
)

func ordinaryPut(path string) string {
	return "PUT " + path + " HTTP/1.1\r\nHost: s3\r\nContent-Length: 3\r\n\r\nabc"
}

func chunkedPut(path string) string {
	return "PUT " + path + " HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n" + chunkedBody
}

// twoFramings are requests whose header holds a framing field net/http
// deletes, in the spellings it accepts, each with the request line's path left
// to fill in.
var twoFramings = []struct{ name, wire string }{
	{
		"a Content-Length, then a Transfer-Encoding",
		"PUT %s HTTP/1.1\r\nHost: s3\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n" + chunkedBody,
	},
	{
		"a Transfer-Encoding, then a Content-Length",
		"PUT %s HTTP/1.1\r\nTransfer-Encoding: chunked\r\nContent-Length: 3\r\nHost: s3\r\n\r\n" + chunkedBody,
	},
	{
		"mixed case",
		"PUT %s HTTP/1.1\r\nHost: s3\r\ncOnTeNt-lEnGtH: 3\r\ntRANSFER-eNCODING: ChUnKeD\r\n\r\n" + chunkedBody,
	},
	{
		"no white space, and much of it",
		"PUT %s HTTP/1.1\r\nHost: s3\r\nContent-Length:3\r\nTransfer-Encoding: \t chunked \t \r\n\r\n" + chunkedBody,
	},
	{
		"values folded onto the next line",
		"PUT %s HTTP/1.1\r\nHost: s3\r\nContent-Length:\r\n 3\r\nTransfer-Encoding:\r\n\tchunked\r\n\r\n" + chunkedBody,
	},
	{
		"behind a folded field and with bare line feeds",
		"PUT %s HTTP/1.1\nHost: s3\nX-Folded: a\n b\nContent-Length: 3\nTransfer-Encoding: chunked\n\n" + chunkedBody,
	},
	{
		"the Content-Length sent twice",
		"PUT %s HTTP/1.1\r\nHost: s3\r\nContent-Length: 3\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n" + chunkedBody,
	},
	{
		"the fields more than a read of net/http's apart",
		"PUT %s HTTP/1.1\r\nHost: s3\r\nContent-Length: 3\r\nX-Fill: " + strings.Repeat("x", 5000) +
			"\r\nTransfer-Encoding: chunked\r\n\r\n" + chunkedBody,
	},
	{
		"an Expect: 100-continue",
		"PUT %s HTTP/1.1\r\nHost: s3\r\nExpect: 100-continue\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\n" + chunkedBody,
	},
	{
		"a method that has no body",
		"GET %s HTTP/1.1\r\nHost: s3\r\nContent-Length: 0\r\nTransfer-Encoding: chunked\r\n\r\n0\r\n\r\n",
	},
	{
		"HTTP/1.0, both fields",
		"PUT %s HTTP/1.0\r\nConnection: keep-alive\r\nContent-Length: 3\r\nTransfer-Encoding: chunked\r\n\r\nabc",
	},
	{
		"HTTP/1.0, a Transfer-Encoding alone",
		"PUT %s HTTP/1.0\r\nConnection: keep-alive\r\nTransfer-Encoding: chunked\r\n\r\n",
	},
	{
		"HTTP/1.0, a Transfer-Encoding net/http refuses over HTTP/1.1",
		"PUT %s HTTP/1.0\r\nConnection: keep-alive\r\nTransfer-Encoding: gzip\r\nTransfer-Encoding: chunked\r\n\r\n",
	},
}

// splitConn hands over its reads a few bytes at a time.
type splitConn struct {
	net.Conn
	size func() int
}

func (c splitConn) CloseWrite() error { return closeWrite(c.Conn) }

func (c splitConn) Read(p []byte) (int, error) { return c.Conn.Read(p[:min(len(p), c.size())]) }

// closeWrite closes c's write side alone, as a *net.TCPConn does.
func closeWrite(c net.Conn) error {
	cw, ok := c.(interface{ CloseWrite() error })
	if !ok {
		return errors.ErrUnsupported
	}
	return cw.CloseWrite()
}

var _ = Describe("a request whose header held a framing field net/http deleted", func() {
	// final reads the response to such a request, a 100 Continue aside, and
	// expects it to be the connection's last.
	final := func(c net.Conn, r *bufio.Reader) {
		GinkgoHelper()
		res := readResponse(r)
		if res.StatusCode == http.StatusContinue {
			res = readResponse(r)
		}
		Expect(res).To(HaveHTTPStatus(http.StatusOK))
		Expect(saysClose(res)).To(BeTrue(), "the response lacks Connection: close")
		_, err := io.Copy(io.Discard, res.Body)
		Expect(err).NotTo(HaveOccurred())
		expectClosed(c, r)
	}

	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]
		for _, req := range twoFramings {
			for _, nth := range []int{1, 2, 10} {
				It(fmt.Sprintf("is served and ends its %s connection, as request %d of it: %s", on, nth, req.name), func(ctx SpecContext) {
					var h served
					c := connect(ctx, secure, &h, nil)
					r := bufio.NewReader(c)
					var want []string
					for i := range nth - 1 {
						path := fmt.Sprintf("/%d", i)
						send(c, []string{ordinaryPut(path), chunkedPut(path)}[i%2])
						res := readResponse(r)
						Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("abc")))
						Expect(res.Close).To(BeFalse())
						want = append(want, path)
					}
					send(c, fmt.Sprintf(req.wire, "/two")+behind)
					final(c, r)
					Expect(h.list()).To(Equal(append(want, "/two")))
				})
			}
		}

		DescribeTable("ends its "+on+" connection when it is pipelined behind another in one write",
			func(ctx SpecContext, first string) {
				var h served
				c := connect(ctx, secure, &h, nil)
				send(c, first+fmt.Sprintf(twoFramings[0].wire, "/two")+behind)
				// The second request's fields were read ahead of its turn, so
				// the first is already the last.
				final(c, bufio.NewReader(c))
				Expect(h.list()).To(Equal([]string{"/first"}))
			},
			Entry("one without a body", "GET /first HTTP/1.1\r\nHost: s3\r\n\r\n"),
			Entry("one with a Content-Length", ordinaryPut("/first")),
			Entry("a chunked one", chunkedPut("/first")),
		)
	}

	for _, size := range []int{1, 2, 3, 7, 17} {
		It(fmt.Sprintf("ends its connection when net/http reads it %d bytes at a time", size), func(ctx SpecContext) {
			for _, req := range twoFramings {
				var h served
				c := connect(ctx, false, &h, func(c net.Conn) net.Conn { return splitConn{c, func() int { return size }} })
				send(c, fmt.Sprintf(req.wire, "/two")+behind)
				By(req.name)
				final(c, bufio.NewReader(c))
				Expect(h.list()).To(Equal([]string{"/two"}))
			}
		})
	}

	It("has nothing served behind it when its handler takes Connection: close back", func(ctx SpecContext) {
		var h served
		c := connect(ctx, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Del("Connection")
			h.ServeHTTP(w, r)
		}), nil)
		r := bufio.NewReader(c)
		send(c, fmt.Sprintf(twoFramings[0].wire, "/two")+behind)
		Expect(readResponse(r)).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("abc")))
		expectClosed(c, r)
		Expect(h.list()).To(Equal([]string{"/two"}))
	})

	It("ends its connection on a server without a request timeout", func(ctx SpecContext) {
		var h served
		s, open := framingServer(false, 0, &h)
		serve(ctx, s)
		c := open(ctx)
		send(c, fmt.Sprintf(twoFramings[0].wire, "/two")+behind)
		final(c, bufio.NewReader(c))
		Expect(h.list()).To(Equal([]string{"/two"}))
	})

	It("ends its connection on every endpoint of the server", func(ctx SpecContext) {
		var h served
		s := start(frontend.Spec{
			Endpoints:      []string{"127.0.0.1:0", "127.0.0.1:0", "127.0.0.1:0"},
			RequestTimeout: framingTimeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}, &h)
		serve(ctx, s)
		Expect(s.Addrs()).To(HaveLen(3))
		for _, addr := range s.Addrs() {
			c := dial(ctx, addr.String())
			send(c, fmt.Sprintf(twoFramings[0].wire, "/two")+behind)
			final(c, bufio.NewReader(c))
		}
		Expect(h.list()).To(Equal([]string{"/two", "/two", "/two"}))
	})

	// No request that names a framing field in a way the count does not see
	// is served: net/http refuses each and ends the connection.
	DescribeTable("is refused by net/http, with its connection, in a spelling the count does not see or net/http cannot read",
		func(ctx SpecContext, fields string, status int) {
			var h served
			c := connect(ctx, false, &h, nil)
			send(c, "PUT /two HTTP/1.1\r\nHost: s3\r\n"+fields+"\r\n\r\n"+chunkedBody+behind)
			r := bufio.NewReader(c)
			res := readResponse(r)
			Expect(res).To(HaveHTTPStatus(status))
			Expect(res.Close).To(BeTrue())
			_, err := io.Copy(io.Discard, res.Body)
			Expect(err).NotTo(HaveOccurred())
			expectClosed(c, r)
			Expect(h.list()).To(BeEmpty())
		},
		Entry("a space before the colon of Content-Length", "Content-Length : 3\r\nTransfer-Encoding: chunked", http.StatusBadRequest),
		Entry("a space before the colon of Transfer-Encoding", "Content-Length: 3\r\nTransfer-Encoding : chunked", http.StatusBadRequest),
		Entry("a tab before the colon", "Content-Length\t: 3\r\nTransfer-Encoding: chunked", http.StatusBadRequest),
		Entry("a name folded before its colon", "Transfer-Encoding: chunked\r\nContent-Length\r\n : 3", http.StatusBadRequest),
		Entry("a carriage return before the name", "Transfer-Encoding: chunked\r\n\rContent-Length: 3", http.StatusBadRequest),
		Entry("a bare carriage return for a line's end", "Transfer-Encoding: chunked\rContent-Length: 3", http.StatusBadRequest),
		Entry("a list of lengths", "Content-Length: 3, 3\r\nTransfer-Encoding: chunked", http.StatusBadRequest),
		Entry("two lengths", "Content-Length: 3\r\nContent-Length: 4\r\nTransfer-Encoding: chunked", http.StatusBadRequest),
		Entry("a list of codings", "Content-Length: 3\r\nTransfer-Encoding: gzip, chunked", http.StatusNotImplemented),
		Entry("two codings", "Transfer-Encoding: chunked\r\nTransfer-Encoding: chunked", http.StatusNotImplemented),
	)
})

var _ = Describe("a connection whose requests name one framing each", func() {
	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]
		It("is kept on a "+on+" listener over fifty requests, chunked and with a Content-Length in turn", func(ctx SpecContext) {
			var h served
			c := connect(ctx, secure, &h, nil)
			r := bufio.NewReader(c)
			for i := range 50 {
				send(c, []string{ordinaryPut("/o"), chunkedPut("/o")}[i%2])
				res := readResponse(r)
				Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("abc")))
				Expect(res.Close).To(BeFalse(), "request %d", i)
			}
			Expect(h.list()).To(HaveLen(50))
		})
	}

	DescribeTable("is kept, and serves the request behind it",
		func(ctx SpecContext, request string) {
			var h served
			c := connect(ctx, false, &h, nil)
			r := bufio.NewReader(c)
			for range 2 {
				send(c, request)
				res := readResponse(r)
				if res.StatusCode == http.StatusContinue {
					res = readResponse(r)
				}
				Expect(res).To(HaveHTTPStatus(http.StatusOK))
				Expect(res.Close).To(BeFalse())
				_, err := io.Copy(io.Discard, res.Body)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(h.list()).To(Equal([]string{"/o", "/o"}))
		},
		Entry("a chunked PUT", chunkedPut("/o")),
		Entry("a PUT with a Content-Length", ordinaryPut("/o")),
		Entry("a Content-Length of 0", "PUT /o HTTP/1.1\r\nHost: s3\r\nContent-Length: 0\r\n\r\n"),
		Entry("a Content-Length folded from its value", "PUT /o HTTP/1.1\r\nHost: s3\r\nContent-Length:\r\n 3\r\n\r\nabc"),
		Entry("an Expect: 100-continue",
			"PUT /o HTTP/1.1\r\nHost: s3\r\nExpect: 100-continue\r\nContent-Length: 3\r\n\r\nabc"),
		Entry("an HTTP/1.0 keep-alive PUT",
			"PUT /o HTTP/1.0\r\nConnection: keep-alive\r\nContent-Length: 3\r\n\r\nabc"),
		Entry("a body that names the fields, though not at the start of a line with the colon behind",
			"PUT /o HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n"+
				"66\r\nx Content-Length: 3\n Transfer-Encoding: chunked\nContent-Length 3\nTransfer-Encodings:\ntxContent-Length:\r\n0\r\n\r\n"),
	)

	It("is kept when requests without a body are pipelined on it", func(ctx SpecContext) {
		var h served
		c := connect(ctx, false, &h, nil)
		r := bufio.NewReader(c)
		send(c, strings.Repeat(behind, 3))
		for range 3 {
			res := readResponse(r)
			Expect(res).To(HaveHTTPStatus(http.StatusOK))
			Expect(res.Close).To(BeFalse())
		}
	})
})

// The count closes some connections it could have kept, and refuses nothing on
// them.
var _ = Describe("a line the count takes for a framing field", func() {
	It("ends the connection with the request whose body, read with its header, holds it", func(ctx SpecContext) {
		var h served
		c := connect(ctx, false, &h, nil)
		const body = "log:\nContent-Length: 3\n"
		send(c, fmt.Sprintf("PUT /o HTTP/1.1\r\nHost: s3\r\nContent-Length: %d\r\n\r\n%s", len(body), body))
		r := bufio.NewReader(c)
		res := readResponse(r)
		Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody(body)))
		Expect(res.Close).To(BeTrue())
		expectClosed(c, r)
	})

	It("ends the connection with the next request when the body follows its header", func(ctx SpecContext) {
		var h served
		reading := make(chan struct{}, 2)
		c := connect(ctx, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reading <- struct{}{}
			h.ServeHTTP(w, r)
		}), nil)
		const body = "log:\ntransfer-encoding: chunked\n"
		send(c, fmt.Sprintf("PUT /o HTTP/1.1\r\nHost: s3\r\nContent-Length: %d\r\n\r\n", len(body)))
		Eventually(reading).WithContext(ctx).Should(Receive())
		send(c, body)
		r := bufio.NewReader(c)
		res := readResponse(r)
		Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody(body)))
		Expect(res.Close).To(BeFalse())
		send(c, ordinaryPut("/next"))
		res = readResponse(r)
		Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("abc")))
		Expect(res.Close).To(BeTrue())
		expectClosed(c, r)
	})

	DescribeTable("ends the connection with a request net/http serves",
		func(ctx SpecContext, request string) {
			var h served
			c := connect(ctx, false, &h, nil)
			send(c, request)
			r := bufio.NewReader(c)
			res := readResponse(r)
			Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody("abc")))
			Expect(res.Close).To(BeTrue())
			expectClosed(c, r)
			Expect(h.list()).To(HaveLen(1))
		},
		Entry("that sent its Content-Length twice",
			"PUT /o HTTP/1.1\r\nHost: s3\r\nContent-Length: 3\r\nContent-Length: 3\r\n\r\nabc"),
		Entry("whose trailer holds one",
			"PUT /o HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n0\r\nContent-Length: 3\r\n\r\n"),
		Entry("behind which another with a Content-Length was read ahead", ordinaryPut("/o")+ordinaryPut("/behind")),
	)

	It("keeps the connection when it stands in a body net/http reads past its header buffer", func(ctx SpecContext) {
		reading := make(chan struct{}, 2)
		c := connect(ctx, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			reading <- struct{}{}
			n, err := io.CopyBuffer(struct{ io.Writer }{io.Discard}, struct{ io.Reader }{r.Body}, make([]byte, 64<<10))
			fmt.Fprint(w, n, err)
		}), nil)
		r := bufio.NewReader(c)
		// The last bytes, which fit the header buffer, are read through it.
		body := strings.Repeat("Content-Length: 3\n", 8<<10) + strings.Repeat("x", frontend.HeaderBuffer)
		for range 2 {
			send(c, fmt.Sprintf("PUT /o HTTP/1.1\r\nHost: s3\r\nContent-Length: %d\r\n\r\n", len(body)))
			Eventually(reading).WithContext(ctx).Should(Receive())
			send(c, body)
			res := readResponse(r)
			Expect(res).To(And(HaveHTTPStatus(http.StatusOK), HaveHTTPBody(fmt.Sprint(len(body), nil))))
			Expect(res.Close).To(BeFalse())
		}
	})
})

// recordConn records what the server reads into a slice longer than
// net/http's header buffer, and how much into any other.
type recordConn struct {
	net.Conn
	mu       *sync.Mutex
	long     *[]byte
	buffered *int
}

func (c recordConn) CloseWrite() error { return closeWrite(c.Conn) }

func (c recordConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(p) > frontend.HeaderBuffer {
		*c.long = append(*c.long, p[:n]...)
	} else {
		*c.buffered += n
	}
	return n, err
}

// longBodySize is short enough that net/http discards what a handler leaves of
// such a body, and keeps the connection.
const longBodySize = 300 << 10

var (
	longBody = strings.Repeat("#", longBodySize) // which nothing but a body holds
	// longHeader fills net/http's header buffer three times over.
	longHeader = "PUT /o HTTP/1.1\r\nHost: s3\r\nX-Fill: " + strings.Repeat("f", 3*frontend.HeaderBuffer) + "\r\n"
	longLength = fmt.Sprintf("Content-Length: %d\r\n", longBodySize)
)

const longChunked = "Transfer-Encoding: chunked\r\nTrailer: X-T\r\n"

// longChunks is longBody in chunks of n bytes, each with an extension, and a
// trailer behind them, which ends the connection.
func longChunks(n int) string {
	var b strings.Builder
	for left := longBodySize; left > 0; left -= min(left, n) {
		fmt.Fprintf(&b, "%x;ext=%s\r\n%s\r\n", min(left, n), strings.Repeat("e", 100), longBody[:min(left, n)])
	}
	return b.String() + "0\r\nX-T: " + strings.Repeat("t", 3000) + "\r\n\r\n"
}

// bodyReaders are handlers by how they read a body.
var bodyReaders = map[string]http.HandlerFunc{
	readWhole: func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.CopyBuffer(struct{ io.Writer }{io.Discard}, struct{ io.Reader }{r.Body}, make([]byte, 1<<20)) //nolint:errcheck // the response is read
	},
	"read in part, the rest left to net/http": func(_ http.ResponseWriter, r *http.Request) {
		_, _ = io.ReadFull(r.Body, make([]byte, 100<<10)) //nolint:errcheck // as above
	},
}

const readWhole = "read whole"

// The scan leaves out reads into a slice longer than net/http's header buffer,
// which the source of net/http says are of a body alone (headerBuffer). Were a
// Go release to read anything else so, a deleted field could pass unseen:
// raise or drop headerBuffer to suit it.
var _ = Describe("a read into a slice longer than net/http's header buffer", func() {
	for how, h := range bodyReaders {
		entries := []any{
			Entry("with a Content-Length", longHeader+longLength+"\r\n"+longBody, true),
			Entry("in one chunk", longHeader+longChunked+"\r\n"+longChunks(longBodySize), false),
			Entry("in chunks of 64 KiB", longHeader+longChunked+"\r\n"+longChunks(64<<10), false),
			Entry("in chunks a few times as long as the buffer", longHeader+longChunked+"\r\n"+longChunks(3*frontend.HeaderBuffer+1), false),
		}
		if how == readWhole {
			// net/http ends the connection of one it has not read whole.
			entries = append(entries,
				Entry("with a Content-Length, behind an Expect: 100-continue", longHeader+"Expect: 100-continue\r\n"+longLength+"\r\n"+longBody, true),
				Entry("in chunks, behind an Expect: 100-continue", longHeader+"Expect: 100-continue\r\n"+longChunked+"\r\n"+longChunks(64<<10), false))
		}
		DescribeTable("holds bytes of a body and nothing else, the body "+how, append([]any{
			func(ctx SpecContext, request string, kept bool) {
				var (
					mu       sync.Mutex
					long     []byte
					buffered int
				)
				open := func() net.Conn {
					return connect(ctx, false, h, func(c net.Conn) net.Conn { return recordConn{c, &mu, &long, &buffered} })
				}
				c, answers := open(), 4
				r := bufio.NewReader(c)
				if !kept {
					answers = 1
				}
				for i := range 3 {
					if i > 0 && !kept {
						c = open()
						r = bufio.NewReader(c)
					}
					// Requests behind it are there to be read too far.
					send(c, request+strings.Repeat(behind, 3))
					for range answers {
						res := readResponse(r)
						if res.StatusCode == http.StatusContinue {
							res = readResponse(r)
						}
						Expect(res).To(HaveHTTPStatus(http.StatusOK))
						if kept {
							Expect(res.Close).To(BeFalse())
						}
					}
					if !kept {
						expectClosed(c, r)
					}
				}
				mu.Lock()
				defer mu.Unlock()
				Expect(len(long)).To(BeNumerically(">", longBodySize), "the reads this is about did not happen")
				Expect(buffered).To(BeNumerically(">", 3*len(longHeader)))
				Expect(strings.Trim(string(long), "#")).To(BeEmpty())
			},
		}, entries...)...)
	}

	It("is not scanned, and one as long as the buffer is", func() {
		line := "Content-Length: 3\n"
		for _, n := range []int{1 << 9, frontend.HeaderBuffer, frontend.HeaderBuffer + 1, 1 << 20} {
			var f frontend.Framing
			p := make([]byte, n)
			f.ScanRead(p, copy(p, line))
			Expect(f.Serve(&http.Request{})).To(Equal(n <= frontend.HeaderBuffer), "a slice of %d", n)
		}
	})
})

// ending is a request that ends its connection, a PUT read ahead behind it.
var ending = "GET /first HTTP/1.1\r\nHost: s3\r\n\r\n" +
	fmt.Sprintf("PUT /second HTTP/1.1\r\nHost: s3\r\nContent-Length: %d\r\n\r\n", 64<<10) + strings.Repeat("x", 64<<10)

// A connection that ends with a request behind its last one unread must not be
// reset before the client has the response.
var _ = Describe("a connection the frontend ends", func() {
	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]

		DescribeTable("delivers its last response whole on a "+on+" listener, a PUT pipelined behind it",
			func(ctx SpecContext, size int) {
				body := make([]byte, size)
				_, _ = rand.NewChaCha8([32]byte{31}).Read(body) //nolint:errcheck // it never fails
				c := connect(ctx, secure, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.Header().Set("Content-Length", strconv.Itoa(size))
					_, _ = w.Write(body) //nolint:errcheck // the client reads it
				}), nil)
				raw := c
				if tc, ok := c.(*tls.Conn); ok {
					raw = tc.NetConn()
				}
				tcp, ok := raw.(*net.TCPConn)
				Expect(ok).To(BeTrue())
				Expect(tcp.SetReadBuffer(64 << 10)).To(Succeed())
				send(c, ending)
				res, err := http.ReadResponse(bufio.NewReader(c), nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Close).To(BeTrue())
				got := make([]byte, size)
				// The client is slow to take the last MiB, which the server has
				// written by then and closed behind. A reset loses what the
				// server's socket still holds of it, which is most, the client's
				// being small.
				tail := size - 1<<20
				_, err = io.ReadFull(res.Body, got[:tail])
				Expect(err).NotTo(HaveOccurred())
				<-time.After(200 * time.Millisecond)
				_, err = io.ReadFull(res.Body, got[tail:])
				Expect(err).NotTo(HaveOccurred())
				Expect(bytes.Equal(got, body)).To(BeTrue())
				Expect(res.Body.Close()).To(Succeed())
				_, err = c.Read(make([]byte, 1))
				Expect(err).To(MatchError(io.EOF))
			},
			Entry("1 MiB", 1<<20),
			Entry("8 MiB", 8<<20),
		)

		It("does not hold the handler whose response times out on its "+on+" connection", func(ctx SpecContext) {
			const timeout = time.Second
			type result struct {
				took time.Duration
				err  error
			}
			wrote := make(chan result, 1)
			s, open := framingServer(secure, timeout, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				begin := time.Now()
				_, err := w.Write(make([]byte, 64<<20))
				wrote <- result{time.Since(begin), err}
			}))
			frontend.SetLinger(s, time.Hour)
			serve(ctx, s)
			send(open(ctx), ending)
			var got result
			Eventually(wrote).WithTimeout(10 * timeout).WithPolling(poll).Should(Receive(&got))
			Expect(got.err).To(MatchError(os.ErrDeadlineExceeded))
			Expect(got.took).To(BeNumerically("<", 3*timeout))
		})

		// ended serves a Server whose connections linger for d, and returns it
		// with a connection to it that has ended and stays open here.
		ended := func(ctx SpecContext, timeout, d time.Duration) (*frontend.Server, net.Conn) {
			GinkgoHelper()
			s, open := framingServer(secure, timeout, &served{})
			frontend.SetLinger(s, d)
			serve(ctx, s)
			c := open(ctx)
			send(c, ending)
			r := bufio.NewReader(c)
			Expect(readResponse(r)).To(HaveHTTPStatus(http.StatusOK))
			expectClosed(c, r)
			return s, c
		}

		for _, timeout := range []time.Duration{0, framingTimeout} {
			It(fmt.Sprintf("waits so long and no longer for a client that never closes its %s connection, with a request timeout of %s", on, timeout),
				func(ctx SpecContext) {
					const lingers = 500 * time.Millisecond
					begin := time.Now()
					_, c := ended(ctx, timeout, lingers)
					Eventually(func() error {
						_, err := c.Write([]byte("x"))
						return err
					}).WithTimeout(5 * time.Second).WithPolling(poll).ShouldNot(Succeed())
					Expect(time.Since(begin)).To(BeNumerically(">=", lingers))
				})
		}

		It("takes so much and no more from a client that sends for ever on its "+on+" connection", func(ctx SpecContext) {
			_, c := ended(ctx, framingTimeout, time.Hour)
			Expect(c.SetWriteDeadline(time.Now().Add(20 * time.Second))).To(Succeed())
			sent, err := io.Copy(struct{ io.Writer }{c}, endless{})
			Expect(isClosed(err) || errors.Is(err, syscall.EPIPE)).To(BeTrue(), "after %d bytes: %v", sent, err)
			// What the sockets buffer comes on top.
			Expect(sent).To(And(BeNumerically(">=", frontend.LingerBytes/2), BeNumerically("<", 4*frontend.LingerBytes)))
		})

		It("holds up a shutdown of its "+on+" listener for no longer than the drain", func(ctx SpecContext) {
			s, open := framingServer(secure, framingTimeout, &served{})
			frontend.SetLinger(s, time.Hour)
			frontend.SetDrainTimeout(s, 200*time.Millisecond)
			serveCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			done := make(chan error, 1)
			go func() { done <- s.Serve(serveCtx) }()
			for range 3 {
				c := open(ctx)
				send(c, ending)
				r := bufio.NewReader(c)
				Expect(readResponse(r)).To(HaveHTTPStatus(http.StatusOK))
				expectClosed(c, r)
			}
			cancel()
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(poll).Should(Receive(MatchError(context.DeadlineExceeded)))
		})

		It("does not linger once an expired drain closes its "+on+" connection under a request", func(ctx SpecContext) {
			entered := make(chan struct{}, 3)
			s, open := framingServer(secure, framingTimeout, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				entered <- struct{}{}
				<-r.Context().Done()
			}))
			frontend.SetLinger(s, time.Hour)
			frontend.SetDrainTimeout(s, 200*time.Millisecond)
			serveCtx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			done := make(chan error, 1)
			go func() { done <- s.Serve(serveCtx) }()
			for range 3 {
				send(open(ctx), ending)
				Eventually(entered).WithTimeout(time.Second).WithPolling(poll).Should(Receive())
			}
			cancel()
			Eventually(done).WithTimeout(5 * time.Second).WithPolling(poll).Should(Receive(MatchError(context.DeadlineExceeded)))
		})
	}
})

var _ = Describe("a TLS connection the frontend ends", func() {
	// crypto/tls reports a stream cut between two records as io.EOF, so this
	// looks at the records. TLS 1.3 would hide an alert's type.
	It("says so with an alert, its last record, before it ends the stream", func(ctx SpecContext) {
		cert, _, roots := writeCertificate(GinkgoT().TempDir(), true)
		s := start(frontend.Spec{
			SSLEndpoints: []string{"127.0.0.1:0"}, SSLCertificate: cert,
			RequestTimeout: framingTimeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}, &served{})
		serve(ctx, s)
		var stream bytes.Buffer
		c := tls.Client(teeConn{dial(ctx, s.Addrs()[0].String()), &stream},
			&tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12})
		Expect(c.HandshakeContext(ctx)).To(Succeed())
		send(c, ending)
		r := bufio.NewReader(c)
		Expect(readResponse(r)).To(HaveHTTPStatus(http.StatusOK))
		expectClosed(c, r)
		var last byte
		for b := stream.Bytes(); len(b) > 0; {
			Expect(len(b)).To(BeNumerically(">", 5))
			last = b[0]
			b = b[5+int(binary.BigEndian.Uint16(b[3:5])):]
		}
		const alert = 21
		Expect(last).To(BeEquivalentTo(alert))
	})
})

// stuckConn is a server's TCP connection below TLS, to a client that reads
// nothing, whose socket is full by the time the server sends an alert.
type stuckConn struct {
	*net.TCPConn
	alerted, closed chan time.Time
}

// stuckClose is such a connection as its client has it, and when the server
// closed it.
type stuckClose struct {
	client net.Conn
	closed chan time.Time
}

func (c stuckConn) Write(p []byte) (int, error) {
	const alert = 21
	if p[0] == alert {
		c.alerted <- time.Now()
		if n, err := c.TCPConn.Write(make([]byte, 64<<20)); err != nil {
			return min(n, len(p)), err
		}
	}
	return c.TCPConn.Write(p)
}

func (c stuckConn) Close() error {
	err := c.TCPConn.Close()
	select {
	case c.closed <- time.Now():
	default:
	}
	return err
}

var _ = Describe("a TLS connection the frontend ends, whose client takes no close_notify", func() {
	// stuck serves a request that ends its connection, and returns once the
	// server is about to send close_notify.
	stuck := func(ctx SpecContext, request string, configure func(*frontend.Server)) (c stuckClose, began time.Time, cancel func(), done chan error) {
		GinkgoHelper()
		cert, _, roots := writeCertificate(GinkgoT().TempDir(), true)
		spec := frontend.Spec{
			SSLEndpoints: []string{"127.0.0.1:0"}, SSLCertificate: cert,
			RequestTimeout: framingTimeout, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}
		cfg, err := frontend.TLSConfig(spec)
		Expect(err).NotTo(HaveOccurred())
		s := start(spec, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
		configure(s)
		alerted, closed := make(chan time.Time, 1), make(chan time.Time, 1)
		frontend.WrapAccepted(s, 0, func(c net.Conn) net.Conn {
			// The one the listener made has not begun its handshake.
			tc, _ := c.(*tls.Conn)                //nolint:errcheck // the next line fails for another
			tcp, _ := tc.NetConn().(*net.TCPConn) //nolint:errcheck // as above
			return tls.Server(stuckConn{tcp, alerted, closed}, cfg)
		})
		serveCtx, stop := context.WithCancel(ctx)
		DeferCleanup(stop)
		done = make(chan error, 1)
		go func() { done <- s.Serve(serveCtx) }()
		// TLS 1.3 would hide an alert's type.
		raw := dial(ctx, s.Addrs()[0].String())
		client := tls.Client(raw,
			&tls.Config{RootCAs: roots, ServerName: "127.0.0.1", MinVersion: tls.VersionTLS12, MaxVersion: tls.VersionTLS12})
		Expect(client.HandshakeContext(ctx)).To(Succeed())
		send(client, request)
		Eventually(alerted).WithTimeout(5 * time.Second).WithPolling(poll).Should(Receive(&began))
		return stuckClose{raw, closed}, began, stop, done
	}

	DescribeTable("is held for the linger's time in all, and then not reset if the client has sent all it will", func(ctx SpecContext, request string) {
		c, began, _, _ := stuck(ctx, request, func(*frontend.Server) {})
		var closed time.Time
		Eventually(c.closed).WithTimeout(4 * frontend.LingerTime).WithPolling(poll).Should(Receive(&closed))
		Expect(closed.Sub(began)).To(BeNumerically("<", frontend.LingerTime*3/2))
		// A reset would lose what the server's socket held at the close.
		Expect(c.client.SetReadDeadline(time.Now().Add(framingTimeout))).To(Succeed())
		_, err := io.Copy(io.Discard, c.client)
		Expect(err).NotTo(HaveOccurred())
	},
		Entry("after a request without a body", ending),
		// net/http sends the close_notify itself, and waits, before it closes.
		Entry("after a request whose body is left unread",
			"PUT /o HTTP/1.1\r\nHost: s3\r\nContent-Length: 1000000\r\nContent-Length: 1000000\r\n\r\n"+strings.Repeat("x", 64<<10)),
	)

	It("is closed at once by an expired drain", func(ctx SpecContext) {
		const drain = 200 * time.Millisecond
		_, _, cancel, done := stuck(ctx, ending, func(s *frontend.Server) { frontend.SetDrainTimeout(s, drain) })
		cancel()
		// Sooner than the close_notify gives up.
		Eventually(done).WithTimeout(drain + 2*time.Second).WithPolling(poll).Should(Receive(MatchError(context.DeadlineExceeded)))
	})
})

// teeConn copies what is read from it to w.
type teeConn struct {
	net.Conn
	w io.Writer
}

func (c teeConn) Read(p []byte) (int, error) { return io.TeeReader(c.Conn, c.w).Read(p) }

// endless is a body without an end.
type endless struct{}

func (endless) Read(p []byte) (int, error) { return len(p), nil }

var _ = Describe("the connection the frontend counts framing fields on", func() {
	It("closes its write side alone, as net/http asks of it before a client still sending is cut off", func(ctx SpecContext) {
		l := frontend.FramingListener(listen(ctx, "tcp", "127.0.0.1:0"))
		client := dial(ctx, l.Addr().String())
		c, err := l.Accept()
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		Expect(closeWrite(c)).To(Succeed())
		closedWithin(client, bufio.NewReader(client), time.Second)
		send(client, "still sending")
		got := make([]byte, len("still sending"))
		_, err = io.ReadFull(c, got)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("still sending"))
	})

	// No request can come to this: the count sees every line net/http files as
	// either field (FuzzFramingRequests). One it missed could stand in for a
	// deleted one, so it must not pass for a connection in order.
	It("ends when a request reports a field whose line was not counted", func() {
		var f frontend.Framing
		Expect(f.Serve(&http.Request{})).To(BeFalse())
		Expect(f.Serve(&http.Request{Header: http.Header{"Content-Length": {"3"}}})).To(BeTrue())
		var g frontend.Framing
		Expect(g.Serve(&http.Request{TransferEncoding: []string{"chunked"}})).To(BeTrue())
	})

	DescribeTable("tells net/http whether it is TLS",
		func(ctx SpecContext, secure bool) {
			isTLS := make(chan bool, 1)
			c := connect(ctx, secure, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				isTLS <- r.TLS != nil && r.TLS.HandshakeComplete
			}), nil)
			send(c, behind)
			Expect(readResponse(bufio.NewReader(c))).To(HaveHTTPStatus(http.StatusOK))
			Expect(isTLS).To(Receive(Equal(secure)))
		},
		Entry("a plain one", false),
		Entry("a TLS one", true),
	)
})

// The property the whole rule rests on: whatever came before it and however
// the bytes are split, nothing is served behind a request whose header held a
// field net/http deleted, and such a request's response says so.
var _ = Describe("generated sequences of requests on one connection", func() {
	type request struct {
		wire             string
		deleted, regular bool
	}
	generate := func(rng *rand.Rand, i int) request {
		path := fmt.Sprintf("/%d", i)
		switch rng.IntN(8) {
		case 0, 1:
			return request{wire: fmt.Sprintf(twoFramings[rng.IntN(len(twoFramings))].wire, path), deleted: true}
		case 2, 3:
			return request{wire: ordinaryPut(path), regular: true}
		case 4, 5:
			return request{wire: chunkedPut(path), regular: true}
		case 6:
			return request{wire: "GET " + path + " HTTP/1.1\r\nHost: s3\r\n\r\n", regular: true}
		default:
			body := "a\r\nContent-Length: 1\nTransfer-Encoding: chunked"
			return request{wire: fmt.Sprintf("PUT %s HTTP/1.1\r\nHost: s3\r\nContent-Length: %d\r\n\r\n%s", path, len(body), body)}
		}
	}

	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]
		for _, pipelined := range []bool{false, true} {
			how := map[bool]string{false: "one at a time", true: "pipelined"}[pipelined]
			It(fmt.Sprintf("serve nothing behind such a request, %s on a %s listener", how, on), func(ctx SpecContext) {
				rng := rand.New(rand.NewPCG(uint64(GinkgoRandomSeed()), 31)) //nolint:gosec // the suite's seed reproduces the sequences, and a seed is not negative
				for round := range 60 {
					requests := make([]request, 2+rng.IntN(8))
					firstDeleted := len(requests)
					for i := range requests {
						requests[i] = generate(rng, i)
						if requests[i].deleted {
							firstDeleted = min(firstDeleted, i)
						}
					}
					longest := []int{1, 9, 200}[rng.IntN(3)]
					// A TLS read ends with its record, so the client's writes
					// split those; the server splits the plain ones itself.
					readRNG := rand.New(rand.NewPCG(rng.Uint64(), rng.Uint64())) //nolint:gosec // as above
					var h served
					c := connect(ctx, secure, &h, func(c net.Conn) net.Conn {
						return splitConn{c, func() int { return 1 + readRNG.IntN(longest) }}
					})
					r := bufio.NewReader(c)
					write := func(s string) {
						for s != "" {
							n := len(s)
							if secure {
								n = min(n, 1+rng.IntN(longest))
							}
							if _, err := io.WriteString(c, s[:n]); err != nil {
								return // the server has closed the connection
							}
							s = s[n:]
						}
					}
					what := func() string { return fmt.Sprintf("round %d, reads of up to %d: %+v", round, longest, requests) }
					if pipelined {
						var all strings.Builder
						for _, req := range requests {
							all.WriteString(req.wire)
						}
						write(all.String())
					}
					regular, last := true, -1
					for i, req := range requests {
						if !pipelined {
							write(req.wire)
						}
						res, err := http.ReadResponse(r, nil)
						if err == nil && res.StatusCode == http.StatusContinue {
							res, err = http.ReadResponse(r, nil)
						}
						Expect(err).NotTo(HaveOccurred(), what())
						_, err = io.Copy(io.Discard, res.Body)
						Expect(err).NotTo(HaveOccurred(), what())
						Expect(res.Body.Close()).To(Succeed())
						regular = regular && req.regular
						if req.deleted {
							Expect(saysClose(res)).To(BeTrue(), what())
						}
						if regular && !pipelined {
							Expect(res.Close).To(BeFalse(), what())
						}
						if res.Close {
							last = i
							break
						}
					}
					if last >= 0 {
						expectClosed(c, r)
					}
					Expect(len(h.list())).To(BeNumerically("<=", firstDeleted+1), what())
					Expect(c.Close()).To(Or(Succeed(), MatchError(syscall.EPIPE), MatchError(syscall.ECONNRESET)))
				}
			})
		}
	}
})
