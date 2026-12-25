package frontend_test

import (
	"bufio"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
)

// malformed are chunked bodies whose framing net/http refuses.
var malformed = []struct{ name, body string }{
	{"a bare LF behind a chunk's size", "4\nseen\r\n0\r\n\r\n"},
	{"a bare LF behind the last chunk's size", "4\r\nseen\r\n0\n\r\n"},
	{"a size that is no number", "zz\r\nseen\r\n0\r\n\r\n"},
	{"a size of 0x4", "0x4\r\nseen\r\n0\r\n\r\n"},
	{"a size of -1", "-1\r\nseen\r\n0\r\n\r\n"},
	{"no size", "\r\nseen\r\n0\r\n\r\n"},
	{"a size over 64 bits", "10000000000000004\r\nseen\r\n0\r\n\r\n"},
	{"17 digits with leading zeros", "00000000000000004\r\nseen\r\n0\r\n\r\n"},
	{"no CRLF behind a chunk", "4\r\nseenXX0\r\n\r\n"},
	{"a CR inside a chunk's line", "4;a=\rb\r\nseen\r\n0\r\n\r\n"},
	{"an extension of 5000 bytes", "4;a=" + strings.Repeat("b", 5000) + "\r\nseen\r\n0\r\n\r\n"},
	{"20 extensions of 1000 bytes", strings.Repeat("1;a="+strings.Repeat("b", 1000)+"\r\nx\r\n", 20) + "0\r\n\r\n"},
	{"a trailer line without a colon", "4\r\nseen\r\n0\r\nnocolon\r\n\r\n"},
	{"a trailer section over 4 KiB", "4\r\nseen\r\n0\r\nA: " + strings.Repeat("a", 5000) + "\r\n\r\n"},
}

// cutShort are chunked bodies that end too soon. Inside the trailer net/http
// answers each as it answers a malformed one.
var cutShort = []struct{ name, body string }{
	{"inside a chunk", "8\r\nseen"},
	{"behind a chunk", "4\r\nseen\r\n"},
	{"inside a chunk's line", "4;a"},
	{"in front of the trailer section", "4\r\nseen\r\n0\r\n"},
	{"inside the CRLF of an empty trailer section", "4\r\nseen\r\n0\r\n\r"},
	{"inside a trailer line", "4\r\nseen\r\n0\r\nA: b"},
	{"behind a trailer line", "4\r\nseen\r\n0\r\nA: b\r\n"},
	{"behind a trailer line that has no colon", "4\r\nseen\r\n0\r\nnocolon\r\n"},
}

// endingConn ends its stream in the read that returns the last of its left
// bytes, as a tls.Conn does when the close_notify comes with them.
type endingConn struct {
	net.Conn
	left int
}

func (c *endingConn) Read(p []byte) (int, error) {
	if c.left == 0 {
		return 0, io.EOF
	}
	n, err := c.Conn.Read(p)
	c.left -= n
	if err == nil && c.left == 0 {
		err = io.EOF
	}
	return n, err
}

// putOf is a PUT of body, which is chunked.
func putOf(path, body string) string {
	return "PUT " + path + " HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n" + body
}

var _ = Describe("the error a handler has of a chunked body", func() {
	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]

		// readErr serves one request, and returns the client's connection and
		// what a read of the request's body ends in.
		readErr := func(ctx context.Context, timeout time.Duration, wire string) (net.Conn, <-chan error) {
			GinkgoHelper()
			got := make(chan error, 2)
			s, open := framingServer(secure, timeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, err := io.Copy(io.Discard, r.Body)
				got <- err
				if err != nil {
					w.WriteHeader(op.AsError(err).Status)
				}
			}))
			serve(ctx, s)
			c := open(ctx)
			send(c, wire)
			return c, got
		}
		receive := func(got <-chan error) error {
			GinkgoHelper()
			var err error
			Eventually(got).WithTimeout(framingTimeout).WithPolling(poll).Should(Receive(&err))
			return err
		}

		malformedEntries := []any{func(ctx SpecContext, body string) {
			for _, timeout := range []time.Duration{0, framingTimeout} {
				// The end of the stream may come with the last bytes, and is not
				// why the body was refused.
				for _, ends := range []bool{false, true} {
					c, got := readErr(ctx, timeout, putOf("/o", body))
					if ends {
						Expect(closeWrite(c)).To(Succeed())
					}
					err := receive(got)
					Expect(err).To(MatchError(op.ErrInvalidArgument), "%s, ends %t", timeout, ends)
					Expect(op.AsError(err).Status).To(Equal(http.StatusBadRequest))
					Expect(readResponse(bufio.NewReader(c))).To(HaveHTTPStatus(http.StatusBadRequest))
				}
			}
		}}
		for _, m := range malformed {
			malformedEntries = append(malformedEntries, Entry(m.name, m.body))
		}
		DescribeTable("is InvalidArgument when net/http refuses its framing, on a "+on+" listener", malformedEntries...)

		for _, cut := range cutShort {
			It(fmt.Sprintf("is ErrUnexpectedEOF for one cut off %s on a %s listener", cut.name, on), func(ctx SpecContext) {
				c, got := readErr(ctx, framingTimeout, putOf("/o", cut.body))
				Expect(closeWrite(c)).To(Succeed())
				Expect(receive(got)).To(MatchError(io.ErrUnexpectedEOF))
			})

			It(fmt.Sprintf("is the timeout for one that stalls %s on a %s listener, and nobody is answered", cut.name, on), func(ctx SpecContext) {
				c, got := readErr(ctx, 300*time.Millisecond, putOf("/o", cut.body))
				err := receive(got)
				Expect(err).To(MatchError(os.ErrDeadlineExceeded))
				Expect(op.AsError(err)).To(Equal(op.ErrInternalError), "a client's error")
				// How a TLS client sees the end behind the answer that could not
				// be written varies: crypto/tls numbered that record as sent.
				Expect(c.SetReadDeadline(time.Now().Add(framingTimeout / 2))).To(Succeed())
				n, err := c.Read(make([]byte, 1))
				Expect(n).To(BeZero())
				Expect(err).To(And(HaveOccurred(), Not(MatchError(os.ErrDeadlineExceeded))))
			})

			It(fmt.Sprintf("is the connection's for one reset %s on a %s listener", cut.name, on), func(ctx SpecContext) {
				c, got := readErr(ctx, framingTimeout, putOf("/o", cut.body))
				Consistently(got).WithTimeout(100 * time.Millisecond).WithPolling(poll).ShouldNot(Receive())
				raw := c
				if tc, ok := c.(*tls.Conn); ok {
					raw = tc.NetConn()
				}
				tcp, ok := raw.(*net.TCPConn)
				Expect(ok).To(BeTrue())
				Expect(tcp.SetLinger(0)).To(Succeed())
				Expect(tcp.Close()).To(Succeed())
				Expect(receive(got)).To(MatchError(syscall.ECONNRESET))
			})
		}

		// net/http ends its background read of the connection with a timeout
		// behind each request.
		It("is InvalidArgument on a "+on+" listener for a request behind another", func(ctx SpecContext) {
			got := make(chan error, 2)
			c := connect(ctx, secure, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, err := io.Copy(io.Discard, r.Body)
				got <- err
			}), nil)
			r := bufio.NewReader(c)
			send(c, ordinaryPut("/first"))
			Expect(receive(got)).To(Succeed())
			Expect(readResponse(r)).To(HaveHTTPStatus(http.StatusOK))
			send(c, putOf("/second", "zz\r\n"))
			Expect(receive(got)).To(MatchError(op.ErrInvalidArgument))
		})

		// net/http takes the body for closed there, sets the connection a new
		// deadline once it is idle, and holds the trailer's bytes as the
		// beginning of the next request.
		It("has nothing served of a trailer that stalled on a "+on+" listener and is a request", func(ctx SpecContext) {
			var h served
			handler, ended := untilEnd(func(w http.ResponseWriter, r *http.Request) {
				h.add(r.URL.Path)
				_, err := io.Copy(io.Discard, r.Body)
				if err != nil {
					w.WriteHeader(op.AsError(err).Status)
				}
			})
			s, open := framingServer(secure, 300*time.Millisecond, handler)
			serve(ctx, s)
			c := open(ctx)
			send(c, putOf("/first", "4\r\nseen\r\n0\r\n"+strings.TrimSuffix(hiddenDelete, "\r\n")))
			<-time.After(400 * time.Millisecond)
			_, _ = io.WriteString(c, "\r\n") //nolint:errcheck // the server may have closed by now
			expectClosed(c, bufio.NewReader(c))
			_ = c.Close() //nolint:errcheck // a TLS one has a close_notify to send, and nobody to take it
			Eventually(ended).WithTimeout(framingTimeout).WithPolling(poll).Should(BeClosed())
			Expect(h.list()).To(Equal([]string{"/first"}))
		})
	}

	It("is the same when the end of the stream comes in the read of the last bytes", func(ctx SpecContext) {
		ends := func(name, body string, want error) {
			wire := putOf("/o", body)
			got := make(chan error, 1)
			c := connect(ctx, false, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				_, err := io.Copy(io.Discard, r.Body)
				got <- err
			}), func(c net.Conn) net.Conn { return &endingConn{Conn: c, left: len(wire)} })
			send(c, wire)
			var err error
			Eventually(got).WithTimeout(framingTimeout).WithPolling(poll).Should(Receive(&err))
			Expect(err).To(MatchError(want), name)
		}
		for _, m := range malformed {
			ends(m.name, m.body, op.ErrInvalidArgument)
		}
		for _, cut := range cutShort {
			ends("cut off "+cut.name, cut.body, io.ErrUnexpectedEOF)
		}
	})

	It("is net/http's for a read behind the one that found the trailer malformed", func(ctx SpecContext) {
		got := make(chan error, 2)
		c := connect(ctx, false, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			for range 2 {
				_, err := io.Copy(io.Discard, r.Body)
				got <- err
			}
		}), nil)
		send(c, putOf("/o", "4\r\nseen\r\n0\r\nnocolon\r\n\r\n"))
		var first, second error
		Eventually(got).WithTimeout(framingTimeout).WithPolling(poll).Should(Receive(&first))
		Eventually(got).WithTimeout(framingTimeout).WithPolling(poll).Should(Receive(&second))
		Expect(first).To(MatchError(op.ErrInvalidArgument))
		Expect(second).To(And(MatchError(http.ErrBodyReadAfterClose), Not(MatchError(op.ErrInvalidArgument))))
	})

	It("is the server's own for a read of a closed body, and of one whose handler has returned", func(ctx SpecContext) {
		got := make(chan error, 2)
		c := connect(ctx, false, http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			go func() {
				<-time.After(100 * time.Millisecond)
				_, err := r.Body.Read(make([]byte, 1))
				got <- err
			}()
			if r.URL.Path == "/closed" {
				_ = r.Body.Close() //nolint:errcheck // the body is malformed
				_, err := r.Body.Read(make([]byte, 1))
				got <- err
			}
		}), nil)
		send(c, putOf("/closed", "zz\r\n"))
		for range 2 {
			var err error
			Eventually(got).WithTimeout(framingTimeout).WithPolling(poll).Should(Receive(&err))
			Expect(err).To(HaveOccurred())
			Expect(op.AsError(err)).To(Equal(op.ErrInternalError))
		}
	})
})
