package op_test

import (
	"bytes"
	"crypto/md5" //nolint:gosec // a Content-MD5 is an MD5
	"net/http"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// payload is n bytes that differ from offset to offset.
func payload(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// captureSink records what GetObject hands its sink.
type captureSink struct {
	status  int
	headers int
	body    bytes.Buffer
	flushed bool
}

func (s *captureSink) WriteHeader(status int, _ http.Header) {
	s.status = status
	s.headers++
}

func (s *captureSink) Write(p []byte) (int, error) { return s.body.Write(p) }

func (s *captureSink) Flush() error {
	s.flushed = true
	return nil
}

// smallMtime is when the specs' objects are written.
func smallMtime() time.Time { return time.Date(2026, 9, 27, 1, 2, 3, 456_000_000, time.UTC) }

// sseCKey is the customer key the SSE specs use: 32 bytes of 1.
func sseCKey() []byte { return bytes.Repeat([]byte{1}, 32) }

// sseCKeyMD5 is sseCKey's MD5.
func sseCKeyMD5() []byte {
	sum := md5.Sum(sseCKey()) //nolint:gosec // SSE-C sends the MD5 of its key
	return sum[:]
}

var _ = Describe("GetObject", func() {
	It("is radosgw's get_obj for GET and HEAD, a read", storeless.Spec, func() {
		for _, getData := range []bool{true, false} {
			o := &op.GetObject{GetData: getData}
			Expect(o.Name()).To(Equal("get_obj"))
			Expect(o.OpMask()).To(Equal(op.OpTypeRead))
		}
	})
	DescribeTable("authorizes the action RGWGetObj::verify_permission picks", storeless.Spec,
		func(torrent, versioned bool, want policy.Action) {
			o := &op.GetObject{Torrent: torrent, Versioned: versioned}
			Expect(o.Action()).To(Equal(want))
		},
		Entry("a GET", false, false, policy.S3GetObject),
		Entry("a GET of a version", false, true, policy.S3GetObjectVersion),
		Entry("?torrent", true, false, policy.S3GetObjectTorrent),
		Entry("?torrent of a version", true, true, policy.S3GetObjectVersionTorrent),
	)
})
