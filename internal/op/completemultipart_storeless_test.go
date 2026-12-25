package op_test

import (
	"bytes"
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// uploadPart stores body as part n of key's upload id and returns its ETag.
func (f *writeFixture) uploadPart(ctx context.Context, key, id string, n int, body []byte) string {
	GinkgoHelper()
	o := f.partOf(id, n, "")
	o.Body, o.Size = bytes.NewReader(body), int64(len(body))
	Expect(op.Run(ctx, o, f.req(http.MethodPut, "plain", key))).To(Succeed())
	return o.ETag
}

var _ = Describe("CompleteMultipart", func() {
	It("is radosgw's complete_multipart, a write of s3:PutObject", func() {
		o := &op.CompleteMultipart{}
		Expect(o.Name()).To(Equal("complete_multipart"))
		Expect(o.Action()).To(Equal(policy.S3PutObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
	})
})
