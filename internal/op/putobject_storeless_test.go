package op_test

import (
	"errors"
	"io"
	"net/http"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// writeReqID is the transaction id of the write specs' requests.
const writeReqID = "tx00000000000000000001-0066f5a0c3-1234-default"

func publicAccessAttr(b acl.PublicAccessBlock) []byte {
	e := denc.NewEncoder()
	b.Encode(e, denc.Squid)
	return e.Bytes()
}

// failingReader fails the spec when it is read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	Fail("the body was read")
	return 0, io.EOF
}

var _ = Describe("PutObject", func() {
	It("is radosgw's put_obj, a write of s3:PutObject", storeless.Spec, func() {
		o := &op.PutObject{}
		Expect(o.Name()).To(Equal("put_obj"))
		Expect(o.Action()).To(Equal(policy.S3PutObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
	})
})

var _ = Describe("ErrMetadataNameTooLong", func() {
	It("renders as radosgw's S3 answer to ENAMETOOLONG, which only its Swift table names", func() {
		Expect(op.ErrMetadataNameTooLong.Code).To(Equal("UnknownError"))
		Expect(op.ErrMetadataNameTooLong.Status).To(Equal(http.StatusInternalServerError))
		Expect(op.ErrMetadataNameTooLong.Errno).To(Equal(int(syscall.ENAMETOOLONG)))
		Expect(errors.Is(op.ErrMetadataNameTooLong, op.ErrUnknown)).To(BeTrue())
		Expect(op.Errors()).NotTo(ContainElement(op.ErrMetadataNameTooLong), "it is no row of the S3 table")
	})
})
