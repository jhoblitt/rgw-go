//go:build integration

package admin_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/admin"
	"github.com/jhoblitt/rgw-go/internal/frontend"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The frontend's own specs hold every way for a body to be malformed.
var _ = Describe("an admin metadata put whose chunked body is malformed", cephtest.CheckCluster, func() {
	DescribeTable("changes nothing", func(ctx SpecContext, end, code string) {
		fx := newSiteFixture(ctx, admin.Config{})
		srv, err := frontend.New(frontend.Spec{
			Endpoints: []string{"127.0.0.1:0"}, RequestTimeout: 10 * time.Second, MaxHeaderSize: frontend.DefaultMaxHeaderSize,
		}, fx.handler)
		Expect(err).NotTo(HaveOccurred())
		Expect(srv.Listen()).To(Succeed())
		serveCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		served := make(chan error, 1)
		go func() { served <- srv.Serve(serveCtx) }()
		DeferCleanup(func() {
			cancel()
			Eventually(served).WithTimeout(frontend.DrainTimeout).WithPolling(10 * time.Millisecond).Should(Receive(Not(HaveOccurred())))
		})
		before := body(fx.get("/admin/metadata/user?key=admin", "admin"))
		Expect(before).To(ContainSubstring(`"user_id":"admin"`))

		c, err := (&net.Dialer{}).DialContext(ctx, "tcp", srv.Addrs()[0].String())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		Expect(c.SetDeadline(time.Now().Add(20 * time.Second))).To(Succeed())
		_, err = io.WriteString(c, "PUT /admin/metadata/user?key=admin HTTP/1.1\r\nHost: s3\r\nX-Test-User: admin\r\n"+
			"Transfer-Encoding: chunked\r\n\r\n2\r\n{}\r\n"+end)
		Expect(err).NotTo(HaveOccurred())
		tcp, ok := c.(*net.TCPConn)
		Expect(ok).To(BeTrue())
		Expect(tcp.CloseWrite()).To(Succeed())
		res, err := http.ReadResponse(bufio.NewReader(c), nil)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(res.Body.Close)
		Expect(res).To(HaveHTTPStatus(http.StatusBadRequest))
		Expect(errCode(res)).To(Equal(code))
		Expect(body(fx.get("/admin/metadata/user?key=admin", "admin"))).To(Equal(before))
	},
		Entry("and is 400 InvalidArgument for a chunk size that is no number", "zz\r\n", "InvalidArgument"),
		Entry("and is 400 InvalidArgument for a trailer line without a colon", "0\r\nnocolon\r\n\r\n", "InvalidArgument"),
		Entry("and is 400 RequestTimeout when it is cut off inside its trailer", "0\r\nA: b\r\n", "RequestTimeout"),
	)
})
