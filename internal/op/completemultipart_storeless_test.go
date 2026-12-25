package op_test

import (
	"bytes"
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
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
	var (
		f  *writeFixture
		id string
	)
	BeforeEach(func() { f, id = newFakeFixture(), "2~upload" })

	It("is radosgw's complete_multipart, a write of s3:PutObject", func() {
		o := &op.CompleteMultipart{}
		Expect(o.Name()).To(Equal("complete_multipart"))
		Expect(o.Action()).To(Equal(policy.S3PutObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
	})
	It("hands the store the sorted parts with the request id and the conditions, and reports the object", func(ctx SpecContext) {
		stub := &opfakes.FakeMultipartStore{}
		stub.CompleteReturns(&op.PutResult{ETag: "e-2", Size: 7, Mtime: smallMtime()}, nil)
		f.env.Multipart = stub
		o := &op.CompleteMultipart{UploadID: id, IfMatch: new(""), IfNoneMatch: new("*")}
		Expect(op.Run(ctx, o, f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("2", "b"), xmlPart("1", "a"))))).To(Succeed())
		_, up, parts := stub.CompleteArgsForCall(0)
		Expect([]any{up.ID, up.Bucket.Info.Bucket.Name, up.Key, up.WriteTag}).To(Equal([]any{id, "plain", meta.ObjKey{Name: "k"}, writeReqID}))
		Expect([]string{up.IfMatch, up.IfNoneMatch}).To(Equal([]string{"\x00", "*"}), "an empty If-Match is a condition")
		Expect(parts).To(Equal([]op.CompletePart{{Number: 1, ETag: "a"}, {Number: 2, ETag: "b"}}))
		Expect([]any{o.ETag, o.Size, o.Mtime}).To(Equal([]any{"e-2", uint64(7), smallMtime()}))
	})
	It("passes no conditions when the headers are absent", func(ctx SpecContext) {
		stub := &opfakes.FakeMultipartStore{}
		stub.CompleteReturns(&op.PutResult{}, nil)
		f.env.Multipart = stub
		Expect(op.Run(ctx, &op.CompleteMultipart{UploadID: id}, f.bodyReq(http.MethodPost, "k", completeDoc(xmlPart("1", "a"))))).To(Succeed())
		_, up, _ := stub.CompleteArgsForCall(0)
		Expect([]string{up.IfMatch, up.IfNoneMatch}).To(Equal([]string{"", ""}))
	})
})
