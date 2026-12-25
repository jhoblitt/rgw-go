package frontend_test

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"fmt"
	"io"
	"math/rand/v2"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/frontend"
)

// bodyEnds are the ends of a chunked body behind its last chunk, or in place
// of it, which is not the CRLF of an empty trailer section.
var bodyEnds = []struct{ name, end string }{
	{"a trailer line without a colon", "0\r\nnocolon\r\n"},
	{"a trailer line without a colon and the end of the section", "0\r\nnocolon\r\n\r\n"},
	{"a trailer line that net/http finds too long", "0\r\nA: " + strings.Repeat("a", 5000) + "\r\n"},
	{"a bare LF for the whole section", "0\r\n\n"},
	{"a trailer line ended by a bare LF", "0\r\nA: b\n\r\n"},
	{"a trailer name with a space", "0\r\nA B: c\r\n\r\n"},
	{"a folded trailer line", "0\r\nA: b\r\n c\r\n\r\n"},
	{"a valid trailer", "0\r\nA: b\r\n\r\n"},
	{"a chunk size that is no number", "zz\r\n"},
	{"a chunk size ended by a bare LF", "0\n\r\n"},
	{"no last chunk but a CRLF", "\r\n"},
}

// putEnding is a PUT of a chunked body with this end, and behind it hidden,
// in one write.
func putEnding(end, hidden string) string {
	return "PUT /first HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n3\r\nabc\r\n" + end + hidden
}

// oversized is a request long enough to be a trailer section net/http refuses.
var oversized = "DELETE /hidden HTTP/1.1\r\nHost: s3\r\nX: " + strings.Repeat("x", 5000) + "\r\n\r\n"

const hiddenDelete = "DELETE /hidden HTTP/1.1\r\nHost: s3\r\n\r\n"

// answerers are what a handler does with its request's body, each told how
// to answer.
var answerers = []struct {
	name string
	// knows is set for one that has met the end of the body when it answers.
	knows bool
	run   func(r *http.Request, answer func())
}{
	{"reads the body and answers", true, func(r *http.Request, answer func()) {
		_, _ = io.Copy(io.Discard, r.Body) //nolint:errcheck // the specs end the body in an error
		answer()
	}},
	{"answers and reads the body", false, func(r *http.Request, answer func()) {
		answer()
		_, _ = io.Copy(io.Discard, r.Body) //nolint:errcheck // as above
	}},
	{"reads some of the body and answers", false, func(r *http.Request, answer func()) {
		_, _ = io.ReadFull(r.Body, make([]byte, 1)) //nolint:errcheck // as above
		answer()
	}},
	{"answers alone", false, func(_ *http.Request, answer func()) { answer() }},
	{"closes the body and answers", true, func(r *http.Request, answer func()) {
		_ = r.Body.Close() //nolint:errcheck // as above
		answer()
	}},
	{"reads the body in another goroutine as it answers", false, func(r *http.Request, answer func()) {
		read := make(chan struct{})
		go func() {
			defer close(read)
			_, _ = io.Copy(io.Discard, r.Body) //nolint:errcheck // as above
		}()
		answer()
		<-read
	}},
}

// untilEnd returns a handler that runs h, and a channel that closes when
// net/http is done with the server's one connection. The client sees the
// connection end before that, and a request in net/http's buffer would be
// served behind it.
func untilEnd(h http.HandlerFunc) (http.Handler, <-chan struct{}) {
	var once sync.Once
	ended := make(chan struct{})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		once.Do(func() {
			// Only the connection's goroutine, which this is, uses the hook now.
			srv, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
			if !ok {
				return // and the spec waits in vain
			}
			hook := srv.ConnState
			srv.ConnState = func(c net.Conn, state http.ConnState) {
				hook(c, state)
				if state == http.StateClosed {
					close(ended)
				}
			}
		})
		h(w, r)
	}), ended
}

// A request whose chunked body does not end with an empty trailer section is
// its connection's last: another reader of the same bytes may place its end
// elsewhere, and net/http, whose handlers run in full duplex here, serves what
// stands behind a trailer that it refused.
var _ = Describe("a chunked body that does not end with an empty trailer section", func() {
	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]
		for _, timeout := range []time.Duration{framingTimeout, 0} {
			for _, reader := range answerers {
				entries := []any{func(ctx SpecContext, wire string) {
					var h served
					handler, ended := untilEnd(func(w http.ResponseWriter, r *http.Request) {
						h.add(r.URL.Path)
						reader.run(r, func() {
							w.Header().Set("Content-Length", "2")
							_, _ = io.WriteString(w, "ok")            //nolint:errcheck // the client reads it
							_ = http.NewResponseController(w).Flush() //nolint:errcheck // as above
						})
					})
					s, open := framingServer(secure, timeout, handler)
					serve(ctx, s)
					c := open(ctx)
					send(c, wire)
					r := bufio.NewReader(c)
					res := readResponse(r)
					Expect(res).To(HaveHTTPStatus(http.StatusOK))
					Expect(res).To(HaveHTTPBody("ok"))
					if reader.knows {
						Expect(saysClose(res)).To(BeTrue(), "the answer does not say that the connection ends")
					}
					expectClosed(c, r)
					Expect(c.Close()).To(Succeed())
					Eventually(ended).WithTimeout(framingTimeout).WithPolling(poll).Should(BeClosed())
					Expect(h.list()).To(Equal([]string{"/first"}))
				}}
				for _, e := range bodyEnds {
					entries = append(entries, Entry(e.name, putEnding(e.end, hiddenDelete)))
				}
				entries = append(entries, Entry("a trailer section that is too long and is the next request", putEnding("0\r\n", oversized)))
				// net/http answers this one itself, with 400.
				entries = append(entries, Entry("a valid trailer, and behind it no request at all", putEnding("0\r\nA: b\r\n\r\n", "nonsense\r\n\r\n")))
				DescribeTable(fmt.Sprintf("has nothing behind it served or answered on a %s listener with a timeout of %s, when the handler %s", on, timeout, reader.name),
					entries...)

				It(fmt.Sprintf("costs no other its connection on a %s listener with a timeout of %s, when the handler %s", on, timeout, reader.name), func(ctx SpecContext) {
					var h served
					s, open := framingServer(secure, timeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						h.add(r.URL.Path)
						reader.run(r, func() { w.WriteHeader(http.StatusNoContent) })
					}))
					serve(ctx, s)
					c := open(ctx)
					r := bufio.NewReader(c)
					const inner = "3\r\nabc\r\n0\r\nx-amz-checksum-crc32:NSRBwg==\r\n\r\n"
					awsChunked := fmt.Sprintf("PUT /aws-chunked HTTP/1.1\r\nHost: s3\r\nContent-Encoding: aws-chunked\r\nX-Amz-Trailer: x-amz-checksum-crc32\r\n"+
						"Transfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n0\r\n\r\n", len(inner), inner)
					want := []string{}
					for range 2 {
						// A pipelined request that names a framing would end the
						// connection by the count of its fields.
						for path, wire := range map[string]string{"/a": chunkedPut("/a"), "/aws-chunked": awsChunked, "/c": ordinaryPut("/c")} {
							want = append(want, path, "/behind")
							send(c, wire+behind)
							for range 2 {
								res := readResponse(r)
								Expect(res).To(HaveHTTPStatus(http.StatusNoContent))
								Expect(saysClose(res)).To(BeFalse())
							}
						}
					}
					Expect(h.list()).To(Equal(want))
				})
			}
		}

		It("has nothing behind it served on a "+on+" listener when the handler panics", func(ctx SpecContext) {
			for _, read := range []bool{false, true} {
				var h served
				handler, ended := untilEnd(func(_ http.ResponseWriter, r *http.Request) {
					h.add(r.URL.Path)
					if read {
						_, _ = io.Copy(io.Discard, r.Body) //nolint:errcheck // the body ends in an error
					}
					panic(http.ErrAbortHandler)
				})
				c := connect(ctx, secure, handler, nil)
				send(c, putEnding("0\r\nnocolon\r\n", hiddenDelete))
				expectClosed(c, bufio.NewReader(c))
				Expect(c.Close()).To(Succeed())
				Eventually(ended).WithTimeout(framingTimeout).WithPolling(poll).Should(BeClosed())
				Expect(h.list()).To(Equal([]string{"/first"}))
			}
		})

		for _, reader := range answerers {
			It(fmt.Sprintf("has its answer delivered whole on a %s listener whose drain begins before the client has read it, when the handler %s", on, reader.name), func(ctx SpecContext) {
				const size = 8 << 20
				body := make([]byte, size)
				_, _ = rand.NewChaCha8([32]byte{81}).Read(body) //nolint:errcheck // it never fails
				for _, end := range []string{"0\r\nA: b\r\n\r\n", "0\r\nnocolon\r\n"} {
					handled := make(chan struct{})
					s, open := framingServer(secure, framingTimeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						defer close(handled)
						reader.run(r, func() {
							w.Header().Set("Content-Length", strconv.Itoa(size))
							_, _ = w.Write(body) //nolint:errcheck // the client reads it
						})
					}))
					serveCtx, cancel := context.WithCancel(ctx)
					DeferCleanup(cancel)
					done := make(chan error, 1)
					go func() { done <- s.Serve(serveCtx) }()
					c := open(ctx)
					raw := c
					if tc, ok := c.(*tls.Conn); ok {
						raw = tc.NetConn()
					}
					tcp, ok := raw.(*net.TCPConn)
					Expect(ok).To(BeTrue())
					Expect(tcp.SetReadBuffer(64 << 10)).To(Succeed())
					// With no framing field in what is behind, whose count would
					// end the connection first.
					send(c, putEnding(end, hiddenDelete))
					res, err := http.ReadResponse(bufio.NewReader(c), nil)
					Expect(err).NotTo(HaveOccurred())
					got := make([]byte, size)
					// The server has written the last MiB when the drain
					// begins, and a socket reset or cut loses most of it.
					tail := size - 1<<20
					_, err = io.ReadFull(res.Body, got[:tail])
					Expect(err).NotTo(HaveOccurred())
					Eventually(handled).WithTimeout(framingTimeout).WithPolling(poll).Should(BeClosed())
					cancel()
					<-time.After(200 * time.Millisecond)
					// A connection closed by now answers these with a reset.
					_, _ = io.WriteString(c, "more") //nolint:errcheck // the read below shows it
					<-time.After(200 * time.Millisecond)
					_, err = io.ReadFull(res.Body, got[tail:])
					Expect(err).NotTo(HaveOccurred(), end)
					Expect(bytes.Equal(got, body)).To(BeTrue())
					Expect(c.Close()).To(Succeed())
					Eventually(done).WithTimeout(framingTimeout).WithPolling(poll).Should(Receive(Not(HaveOccurred())))
				}
			})
		}
	}

	// Shutdown forgets a connection that it has closed, and Close then cannot
	// reach it, so one that waits for its client must never be Shutdown's.
	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]
		for _, reader := range answerers {
			It(fmt.Sprintf("does not hold the server past its drain on a %s listener for a client that never reads its answer, when the handler %s", on, reader.name), func(ctx SpecContext) {
				const drain = 800 * time.Millisecond
				for _, end := range []string{"0\r\nA: b\r\n\r\n", "0\r\nnocolon\r\n"} {
					handled := make(chan struct{})
					s, open := framingServer(secure, framingTimeout, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						defer close(handled)
						reader.run(r, func() {
							_, _ = w.Write(make([]byte, 1<<20)) //nolint:errcheck // the sockets hold it, and nobody reads it
						})
					}))
					frontend.SetLinger(s, time.Hour)
					frontend.SetDrainTimeout(s, drain)
					serveCtx, cancel := context.WithCancel(ctx)
					DeferCleanup(cancel)
					done := make(chan error, 1)
					go func() { done <- s.Serve(serveCtx) }()
					c := open(ctx)
					send(c, putEnding(end, hiddenDelete))
					Eventually(handled).WithTimeout(framingTimeout).WithPolling(poll).Should(BeClosed())
					// The connection is closing by now, or net/http's half second
					// before it does is running.
					<-time.After(100 * time.Millisecond)
					cancel()
					Consistently(done).WithTimeout(drain/2).WithPolling(poll).ShouldNot(Receive(), "the wait was cut before the drain expired")
					Eventually(done).WithTimeout(2*drain).WithPolling(poll).Should(Receive(MatchError(context.DeadlineExceeded)), end)
					Expect(c.Close()).To(Succeed())
				}
			})
		}
	}

	DescribeTable("has its answer say that the connection ends, whose header is sent", func(ctx SpecContext, answer func(http.ResponseWriter)) {
		c := connect(ctx, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			_, _ = io.Copy(io.Discard, r.Body) //nolint:errcheck // the body ends with a trailer
			answer(w)
		}), nil)
		send(c, putEnding("0\r\nA: b\r\n\r\n", hiddenDelete))
		r := bufio.NewReader(c)
		res := readResponse(r)
		Expect(res).To(HaveHTTPStatus(http.StatusOK))
		_, err := io.Copy(io.Discard, res.Body)
		Expect(err).NotTo(HaveOccurred())
		Expect(saysClose(res)).To(BeTrue())
		expectClosed(c, r)
	},
		Entry("by net/http, behind the handler", func(http.ResponseWriter) {}),
		Entry("by a WriteHeader, as the S3 handler sends its", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "2")
			w.WriteHeader(http.StatusOK)
			_, _ = io.WriteString(w, "ok") //nolint:errcheck // the client reads it
		}),
		Entry("by a Flush", func(w http.ResponseWriter) {
			w.Header().Set("Content-Length", "2")
			_ = http.NewResponseController(w).Flush() //nolint:errcheck // as above
			_, _ = io.WriteString(w, "ok")            //nolint:errcheck // as above
		}),
	)

	// The connection is judged where its write deadline is cleared, which only
	// net/http may do once the handler has returned.
	for _, secure := range []bool{false, true} {
		on := map[bool]string{false: "plain", true: "TLS"}[secure]

		DescribeTable("has nothing behind it served on a "+on+" listener when a goroutine its handler left behind",
			func(ctx SpecContext, late func(http.ResponseWriter, *http.Request) error) {
				var h served
				got := make(chan error, 1)
				handler, ended := untilEnd(func(w http.ResponseWriter, r *http.Request) {
					h.add(r.URL.Path)
					if r.URL.Path != "/first" {
						return
					}
					go func() {
						defer GinkgoRecover()
						// The handler has long returned by then, and net/http waits
						// for the end of the body.
						<-time.After(200 * time.Millisecond)
						got <- late(w, r)
					}()
				})
				c := connect(ctx, secure, handler, nil)
				send(c, putEnding("", ""))
				r := bufio.NewReader(c)
				Expect(readResponse(r)).To(HaveHTTPStatus(http.StatusOK))
				var err error
				Eventually(got).WithTimeout(framingTimeout).WithPolling(poll).Should(Receive(&err))
				send(c, "0\r\nA: b\r\n\r\n"+hiddenDelete)
				expectClosed(c, r)
				Expect(c.Close()).To(Succeed())
				Eventually(ended).WithTimeout(framingTimeout).WithPolling(poll).Should(BeClosed())
				Expect(h.list()).To(Equal([]string{"/first"}))
				Expect(err).To(HaveOccurred())
			},
			Entry("writes", func(w http.ResponseWriter, _ *http.Request) error {
				_, err := io.WriteString(w, "late")
				return err
			}),
			Entry("writes a header, and then writes", func(w http.ResponseWriter, _ *http.Request) error {
				w.WriteHeader(http.StatusOK)
				_, err := io.WriteString(w, "late")
				return err
			}),
			Entry("flushes", func(w http.ResponseWriter, _ *http.Request) error {
				return http.NewResponseController(w).Flush()
			}),
			Entry("clears the write deadline", func(w http.ResponseWriter, _ *http.Request) error {
				return http.NewResponseController(w).SetWriteDeadline(time.Time{})
			}),
			Entry("clears the read deadline", func(w http.ResponseWriter, _ *http.Request) error {
				return http.NewResponseController(w).SetReadDeadline(time.Time{})
			}),
			Entry("takes the connection over", func(w http.ResponseWriter, _ *http.Request) error {
				_, _, err := http.NewResponseController(w).Hijack()
				return err
			}),
			Entry("reads the body", func(_ http.ResponseWriter, r *http.Request) error {
				_, err := io.ReadAll(r.Body)
				return err
			}),
			Entry("closes the body", func(_ http.ResponseWriter, r *http.Request) error { return r.Body.Close() }),
		)

		It("has nothing behind it served on a "+on+" listener when its handler returns during a write, which is waited for", func(ctx SpecContext) {
			const size = 8 << 20
			var h served
			handler, ended := untilEnd(func(w http.ResponseWriter, r *http.Request) {
				h.add(r.URL.Path)
				w.Header().Set("Content-Length", strconv.Itoa(size))
				w.WriteHeader(http.StatusOK)
				go func() {
					_, _ = w.Write(make([]byte, size)) //nolint:errcheck // the client reads it
				}()
				<-time.After(200 * time.Millisecond)
			})
			c := connect(ctx, secure, handler, nil)
			send(c, putEnding("0\r\nA: b\r\n\r\n", hiddenDelete))
			<-time.After(500 * time.Millisecond)
			r := bufio.NewReader(c)
			n, err := io.Copy(io.Discard, readResponse(r).Body)
			Expect(err).NotTo(HaveOccurred())
			Expect(n).To(BeEquivalentTo(size))
			expectClosed(c, r)
			Expect(c.Close()).To(Succeed())
			Eventually(ended).WithTimeout(framingTimeout).WithPolling(poll).Should(BeClosed())
			Expect(h.list()).To(Equal([]string{"/first"}))
		})
	}

	// net/http clears the write deadline behind every request, which is where
	// the connection is judged. One that no longer did would reach this.
	It("is judged at the next request when it was not before", func(ctx SpecContext) {
		for _, trailer := range []http.Header{nil, {}, {"A": {"b"}}} {
			var (
				h served
				f frontend.Framing
			)
			f.Handled(&http.Request{Trailer: trailer})
			next := httptest.NewRequestWithContext(ctx, http.MethodDelete, "/hidden", http.NoBody)
			serve := func() {
				frontend.Deadlines(&h, framingTimeout).ServeHTTP(httptest.NewRecorder(), frontend.OnFraming(next, &f))
			}
			if trailer == nil {
				serve()
				Expect(h.list()).To(Equal([]string{"/hidden"}))
				continue
			}
			Expect(serve).To(PanicWith(http.ErrAbortHandler))
			Expect(h.list()).To(BeEmpty())
		}
	})

	It("leaves its connection to a handler that took it over", func(ctx SpecContext) {
		c := connect(ctx, false, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			defer GinkgoRecover()
			_, _ = io.Copy(io.Discard, r.Body) //nolint:errcheck // the body ends with a trailer
			conn, _, err := http.NewResponseController(w).Hijack()
			Expect(err).NotTo(HaveOccurred())
			go func() {
				defer GinkgoRecover()
				<-r.Context().Done()
				Expect(conn.SetWriteDeadline(time.Time{})).To(Succeed())
				_, err := io.WriteString(conn, "mine")
				Expect(err).NotTo(HaveOccurred())
				Expect(frontend.AcceptedConn(conn).Close()).To(Succeed())
			}()
		}), nil)
		send(c, putEnding("0\r\nA: b\r\n\r\n", ""))
		Expect(c.SetReadDeadline(time.Now().Add(framingTimeout))).To(Succeed())
		got := make([]byte, 4)
		_, err := io.ReadFull(c, got)
		Expect(err).NotTo(HaveOccurred())
		Expect(string(got)).To(Equal("mine"))
	})
})
