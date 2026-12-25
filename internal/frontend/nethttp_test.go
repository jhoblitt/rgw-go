package frontend_test

import (
	"bufio"
	"bytes"
	"io"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// net/http answers or takes these itself, and radosgw answers each otherwise:
// docs/differences.md, "Header limit and malformed requests". A Go release that
// changes one of them fails here.
var _ = Describe("a request net/http judges before any handler", func() {
	DescribeTable("is answered by net/http, which ends its connection",
		func(ctx SpecContext, wire string, status int) {
			var h served
			c := connect(ctx, false, &h, nil)
			send(c, wire+behind)
			var raw bytes.Buffer
			r := bufio.NewReader(io.TeeReader(c, &raw))
			res := readResponse(r)
			Expect(res).To(HaveHTTPStatus(status))
			Expect(res).To(HaveHTTPHeaderWithValue("Content-Type", "text/plain; charset=utf-8"))
			// ReadResponse takes the header out, and calls an answer without a
			// length closing too.
			Expect(raw.String()).To(ContainSubstring("\r\nConnection: close\r\n"))
			_, err := io.Copy(io.Discard, res.Body)
			Expect(err).NotTo(HaveOccurred())
			expectClosed(c, r)
			Expect(h.list()).To(BeEmpty())
		},
		Entry("HTTP/0.9", "GET /o HTTP/0.9\r\nHost: s3\r\n\r\n", http.StatusHTTPVersionNotSupported),
		Entry("HTTP/2.0", "GET /o HTTP/2.0\r\nHost: s3\r\n\r\n", http.StatusHTTPVersionNotSupported),
		Entry("HTTP/3.0", "GET /o HTTP/3.0\r\nHost: s3\r\n\r\n", http.StatusHTTPVersionNotSupported),
		Entry("chunked twice, in two fields", codedPut("chunked", "chunked"), http.StatusNotImplemented),
		Entry("gzip, then chunked, in two fields", codedPut("gzip", "chunked"), http.StatusNotImplemented),
		Entry("gzip, chunked", codedPut("gzip, chunked"), http.StatusNotImplemented),
		Entry("chunked, gzip", codedPut("chunked, gzip"), http.StatusNotImplemented),
		Entry("gzip", codedPut("gzip"), http.StatusNotImplemented),
		Entry("identity", codedPut("identity"), http.StatusNotImplemented),
		Entry("a Transfer-Encoding with no value", codedPut(""), http.StatusNotImplemented),
	)

	DescribeTable("reaches the handler, and keeps its connection",
		func(ctx SpecContext, wire, path string) {
			var h served
			c := connect(ctx, false, &h, nil)
			send(c, wire+behind)
			r := bufio.NewReader(c)
			for range 2 {
				res := readResponse(r)
				Expect(res).To(HaveHTTPStatus(http.StatusOK))
				_, err := io.Copy(io.Discard, res.Body)
				Expect(err).NotTo(HaveOccurred())
			}
			Expect(h.list()).To(Equal([]string{path, "/behind"}))
		},
		Entry("HTTP/1.2", "GET /o HTTP/1.2\r\nHost: s3\r\n\r\n", "/o"),
		Entry("HTTP/1.9", "GET /o HTTP/1.9\r\nHost: s3\r\n\r\n", "/o"),
		Entry("the first line of an HTTP/2 preface", "PRI * HTTP/2.0\r\nHost: s3\r\n\r\n", "*"),
		Entry("every line ended by a bare LF", "GET /o HTTP/1.1\nHost: s3\n\n", "/o"),
		Entry("the request line alone ended so", "GET /o HTTP/1.1\nHost: s3\r\n\r\n", "/o"),
		Entry("a header line alone ended so", "GET /o HTTP/1.1\r\nHost: s3\nX-A: b\r\n\r\n", "/o"),
		Entry("the blank line alone ended so", "GET /o HTTP/1.1\r\nHost: s3\r\n\n", "/o"),
	)

	It("is HTTP/1 when it is an HTTP/2 client's preface, whose frames nothing reads", func(ctx SpecContext) {
		var h served
		c := connect(ctx, false, &h, nil)
		send(c, "PRI * HTTP/2.0\r\n\r\nSM\r\n\r\n\x00\x00\x00\x04\x00\x00\x00\x00\x00")
		r := bufio.NewReader(c)
		res := readResponse(r)
		Expect(res).To(HaveHTTPStatus(http.StatusOK))
		Expect(res).To(HaveField("Proto", "HTTP/1.1"))
		Expect(h.list()).To(Equal([]string{"*"}))
	})
})

// codedPut is a PUT of a chunked body with a Transfer-Encoding field of each
// value.
func codedPut(values ...string) string {
	return "PUT /o HTTP/1.1\r\nHost: s3\r\nTransfer-Encoding: " + strings.Join(values, "\r\nTransfer-Encoding: ") + "\r\n\r\n" + chunkedBody
}
