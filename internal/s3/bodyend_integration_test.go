//go:build integration

package s3_test

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The frontend's own specs hold every way for a body to end. These have the
// S3 handler read it, a PutObject's as a stream and a PutBucketPolicy's whole,
// and the request behind it would remove an object.
var _ = Describe("a DELETE behind a chunked body that does not end with an empty trailer section", cephtest.CheckCluster, func() {
	const policy = `{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"arn:aws:s3:::plain/*"}]}`
	var (
		w     *ownWorld
		addr  string
		ended chan struct{}
	)
	BeforeEach(func(ctx SpecContext) {
		w = newOwnWorld(ctx)
		// A request in net/http's buffer would be served behind the end the
		// client sees, so the specs wait for net/http to be done with their one
		// connection.
		var once sync.Once
		done, s3Handler := make(chan struct{}), w.h(w.alice, nil, nil)
		ended = done
		srv, err := frontend.New(frontend.Spec{
			Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: 30 * time.Second, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}, http.HandlerFunc(func(rw http.ResponseWriter, r *http.Request) {
			once.Do(func() {
				server, ok := r.Context().Value(http.ServerContextKey).(*http.Server)
				if !ok {
					return // and the spec waits in vain
				}
				hook := server.ConnState
				server.ConnState = func(c net.Conn, state http.ConnState) {
					hook(c, state)
					if state == http.StateClosed {
						close(done)
					}
				}
			})
			s3Handler.ServeHTTP(rw, r)
		}))
		Expect(err).NotTo(HaveOccurred())
		Expect(srv.Listen()).To(Succeed())
		serveCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		served := make(chan error, 1)
		go func() { served <- srv.Serve(serveCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(served).WithTimeout(frontend.DrainTimeout).WithPolling(10 * time.Millisecond).Should(Receive(Not(HaveOccurred())))
		})
		addr = srv.Addrs()[0].String()
		Expect(w.do(w.alice, http.MethodPut, "/plain/kept", "kept")).To(Equal(ownOK))
	})

	for _, target := range []struct{ name, path, body string }{
		{"PutObject", "/plain/new", "seen"},
		{"PutBucketPolicy", "/plain?policy", policy},
	} {
		// ask sends a PUT of target's body with this end and a request behind
		// it, and returns the connection, its
		// reader and the first answer.
		ask := func(ctx context.Context, end, behind string) (net.Conn, *bufio.Reader, *http.Response) {
			GinkgoHelper()
			c, err := (&net.Dialer{}).DialContext(ctx, "tcp", addr)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(func() { _ = c.Close() }) //nolint:errcheck // a spec may have closed it
			Expect(c.SetDeadline(time.Now().Add(20 * time.Second))).To(Succeed())
			_, err = fmt.Fprintf(c, "PUT %s HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: chunked\r\n\r\n%x\r\n%s\r\n%s%s",
				target.path, len(target.body), target.body, end, behind)
			Expect(err).NotTo(HaveOccurred())
			r := bufio.NewReader(c)
			res, err := http.ReadResponse(r, nil)
			Expect(err).NotTo(HaveOccurred())
			_, err = io.Copy(io.Discard, res.Body)
			Expect(err).NotTo(HaveOccurred())
			return c, r, res
		}
		const hidden = "DELETE /plain/kept HTTP/1.1\r\nHost: s3\r\n"

		DescribeTable("removes nothing behind a "+target.name,
			func(ctx SpecContext, end, behind string, taken bool) {
				c, r, res := ask(ctx, end, behind)
				if taken {
					Expect(res.StatusCode).To(BeNumerically("<", 300))
				} else {
					Expect(res.StatusCode).To(BeNumerically(">=", 400))
				}
				Expect(res.Close).To(BeTrue())
				n, err := r.Read(make([]byte, 1))
				Expect(n).To(BeZero(), "the request behind was answered")
				Expect(errors.Is(err, io.EOF) || errors.Is(err, syscall.ECONNRESET)).To(BeTrue(), "%v", err)
				Expect(c.Close()).To(Succeed())
				Eventually(ended).WithTimeout(20 * time.Second).WithPolling(10 * time.Millisecond).Should(BeClosed())
				Expect(w.send(w.alice, http.MethodGet, "/plain/kept", "")).To(HaveHTTPBody("kept"))
			},
			Entry("whose trailer line has no colon", "0\r\nnocolon\r\n", hidden+"\r\n", false),
			Entry("whose trailer section is too long and is the DELETE", "0\r\n", hidden+"X: "+strings.Repeat("x", 5000)+"\r\n\r\n", false),
			Entry("whose trailer section is a bare LF", "0\r\n\n", hidden+"\r\n", true),
			Entry("whose trailer name holds a space", "0\r\nA B: c\r\n\r\n", hidden+"\r\n", true),
			Entry("with a valid trailer", "0\r\nA: b\r\n\r\n", hidden+"\r\n", true),
		)

		It("is served behind a "+target.name+" whose trailer section is empty", func(ctx SpecContext) {
			_, r, res := ask(ctx, "0\r\n\r\n", hidden+"\r\n")
			Expect(res.StatusCode).To(BeNumerically("<", 300))
			res, err := http.ReadResponse(r, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(res).To(HaveHTTPStatus(http.StatusNoContent))
			Expect(w.send(w.alice, http.MethodGet, "/plain/kept", "")).To(HaveHTTPStatus(http.StatusNotFound))
		})
	}
})
