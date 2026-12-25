package op_test

import (
	"context"
	"net/http"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// initUpload starts alice's upload of key in plain and returns its id.
func (f *writeFixture) initUpload(ctx context.Context, key string) string {
	GinkgoHelper()
	o := &op.InitMultipart{ACL: acl.DefaultPolicy(f.alice.Owner, "Alice")}
	Expect(op.Run(ctx, o, f.req(http.MethodPost, "plain", key))).To(Succeed())
	return o.UploadID
}

// upload is the store's view of key's upload id in plain.
func (f *writeFixture) upload(ctx context.Context, key, id string) (*op.Upload, error) {
	return f.store.GetUpload(ctx, f.rec, meta.ObjKey{Name: key}, id)
}

// bodyReq is alice's request for key in plain carrying body with its
// Content-Length.
func (f *writeFixture) bodyReq(method, key, body string) *op.Request {
	r := f.req(method, "plain", key)
	r.Body = strings.NewReader(body)
	r.ContentLength = int64(len(body))
	r.Header.Set("Content-Length", strconv.Itoa(len(body)))
	return r
}

var _ = Describe("InitMultipart", func() {
	It("is radosgw's init_multipart, a write of s3:PutObject", storeless.Spec, func() {
		o := &op.InitMultipart{}
		Expect(o.Name()).To(Equal("init_multipart"))
		Expect(o.Action()).To(Equal(policy.S3PutObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
	})
})
