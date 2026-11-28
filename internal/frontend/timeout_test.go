package frontend_test

import (
	"bufio"
	"net/http"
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
	}, frontend.Deadlines(h, timeout))
	serve(ctx, s)
	return s.Addrs()[0].String()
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
