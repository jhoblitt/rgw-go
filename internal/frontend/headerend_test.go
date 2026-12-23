package frontend_test

import (
	"bufio"
	"io"
	"net/http"
	"testing"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/frontend"
)

// seenRequest is what a handler was given of a request.
type seenRequest struct {
	header        http.Header
	host          string
	contentLength int64
	encodings     []string
	body          string
}

var _ = Describe("a header value as a handler has it", func() {
	for _, on := range []string{"plain", "TLS"} {
		for _, proto := range []string{"HTTP/1.1", "HTTP/1.0"} {
			// exchange sends one request with fields for its header, each
			// ended, and returns the answer's status and what the handler had,
			// nil if none ran.
			exchange := func(ctx SpecContext, fields, body string) (int, *seenRequest) {
				GinkgoHelper()
				got := make(chan *seenRequest, 1)
				c := connect(ctx, on == "TLS", http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
					b, err := io.ReadAll(r.Body)
					if err != nil {
						return
					}
					got <- &seenRequest{r.Header, r.Host, r.ContentLength, r.TransferEncoding, string(b)}
				}), nil)
				send(c, "PUT /b/k "+proto+"\r\n"+fields+"\r\n"+body)
				res, err := http.ReadResponse(bufio.NewReader(c), nil)
				Expect(err).NotTo(HaveOccurred())
				Expect(res.Body.Close()).To(Succeed())
				select {
				case seen := <-got:
					return res.StatusCode, seen
				default:
					return res.StatusCode, nil
				}
			}

			It("holds no space or tab at either end, however it was spelled, over "+proto+" on a "+on+" listener", func(ctx SpecContext) {
				for _, c := range []struct{ sent, want string }{
					{"*", "*"},
					{"*\r\n ", "*"},
					{"*\r\n\t", "*"},
					{"*\r\n \t \r\n\t\r\n  ", "*"},
					{" \t* \t\r\n \t", "*"},
					{"\r\n \r\n\t*\r\n ", "*"},
					{"\r\n *", "*"},
					{"*\n \n\t", "*"},
					{"", ""},
					{" \t", ""},
					{"\r\n \r\n\t", ""},
					// White space inside a value stays, and a line joins it
					// with one space.
					{"a  b\t c\r\n ", "a  b\t c"},
					{"a\r\n \t b\r\n ", "a b"},
					{"a\r\n \r\n b\r\n ", "a  b"},
					// A byte past ASCII is no white space: NEL, and UTF-8's
					// no-break space.
					{"\x85a\x85\r\n ", "\x85a\x85"},
					{"\u00a0a\u00a0\r\n ", "\u00a0a\u00a0"},
				} {
					code, seen := exchange(ctx, "Host: s3\r\nX-First:"+c.sent+"\r\nX-Twice:a"+c.sent+"\r\nX-Twice:"+c.sent+"\r\n", "")
					Expect(code).To(Equal(http.StatusOK), "%q", c.sent)
					Expect(seen.header).To(HaveKeyWithValue("X-First", []string{c.want}), "%q", c.sent)
					Expect(seen.header).To(HaveKeyWithValue("X-Twice", HaveLen(2)), "%q", c.sent)
					Expect(seen.header["X-Twice"][1]).To(Equal(c.want), "%q", c.sent)
				}
			})

			// radosgw's parser refuses them too.
			It("is refused with any other control character at its end, over "+proto+" on a "+on+" listener", func(ctx SpecContext) {
				for _, end := range []string{"\v", "\f", "\r", "\x00", "\x1f", "\x7f"} {
					for _, sent := range []string{"*" + end, end + "*", "*\r\n " + end} {
						code, seen := exchange(ctx, "Host: s3\r\nIf-None-Match: "+sent+"\r\n", "")
						Expect(code).To(Equal(http.StatusBadRequest), "%q", sent)
						Expect(seen).To(BeNil(), "%q", sent)
					}
				}
			})

			// net/http reads these itself before any handler runs.
			It("is net/http's own reading where a blank line follows a field net/http acts on, over "+proto+" on a "+on+" listener", func(ctx SpecContext) {
				for _, tail := range []string{"\r\n ", "\r\n\t\r\n "} {
					code, seen := exchange(ctx, "Host: s3\r\nContent-Length: 3"+tail+"\r\n", "abc")
					Expect(code).To(Equal(http.StatusOK), "a Content-Length, tail %q", tail)
					Expect(seen.contentLength).To(Equal(int64(3)))
					Expect(seen.header).To(HaveKeyWithValue("Content-Length", []string{"3"}))
					Expect(seen.body).To(Equal("abc"))

					code, seen = exchange(ctx, "Host: s3"+tail+"\r\n", "")
					Expect(code).To(Equal(http.StatusBadRequest), "a Host, tail %q", tail)
					Expect(seen).To(BeNil())

					code, _ = exchange(ctx, "Host: s3\r\nExpect: 100-continue"+tail+"\r\nContent-Length: 3\r\n", "abc")
					if proto == "HTTP/1.0" {
						Expect(code).To(Equal(http.StatusOK), "an Expect, tail %q", tail)
					} else {
						Expect(code).To(Equal(http.StatusContinue), "an Expect, tail %q", tail)
					}

					code, seen = exchange(ctx, "Host: s3\r\nTransfer-Encoding: chunked"+tail+"\r\n", chunkedBody)
					if proto == "HTTP/1.0" {
						Expect(code).To(Equal(http.StatusOK), "a Transfer-Encoding, tail %q", tail)
						Expect(seen.encodings).To(BeEmpty(), "net/http deletes it from an HTTP/1.0 request")
						Expect(seen.body).To(BeEmpty())
					} else {
						Expect(code).To(Equal(http.StatusNotImplemented), "a Transfer-Encoding, tail %q", tail)
						Expect(seen).To(BeNil())
					}
				}
			})
		}
	}

	It("is trimmed at its start too, and in place, allocating nothing", func() {
		h := http.Header{"X-A": {" \ta b\t ", "\t"}, "X-B": {"c", " c", "\tc", "c ", "c\t"}, "X-None": {}}
		values := h["X-A"]
		frontend.TrimHeader(h)
		Expect(h).To(Equal(http.Header{"X-A": {"a b", ""}, "X-B": {"c", "c", "c", "c", "c"}, "X-None": {}}))
		Expect(values).To(Equal([]string{"a b", ""}))
		Expect(testing.AllocsPerRun(100, func() {
			h["X-A"][0] = "a b "
			frontend.TrimHeader(h)
		})).To(BeZero())
	})
})

// BenchmarkTrimHeader is the trim of the header an AWS SDK sends with a PUT.
func BenchmarkTrimHeader(b *testing.B) {
	h := http.Header{}
	for _, name := range []string{
		"Accept-Encoding", "Amz-Sdk-Invocation-Id", "Amz-Sdk-Request", "Authorization", "Content-Length", "Content-Type", "Expect",
		"User-Agent", "X-Amz-Checksum-Crc32", "X-Amz-Content-Sha256", "X-Amz-Date", "X-Amz-Sdk-Checksum-Algorithm",
	} {
		h[name] = []string{"a value of some thirty-two bytes"}
	}
	b.ReportAllocs()
	for b.Loop() {
		frontend.TrimHeader(h)
	}
}
