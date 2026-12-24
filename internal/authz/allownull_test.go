//go:build integration

package authz_test

import (
	"crypto/md5"
	"encoding/hex"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Squid's radosgw holds a Null on an absent key whatever its value says
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L857-L859),
// so an Allow that asks for s3:x-amz-acl's presence would grant there the
// CreateMultipartUpload that names no ACL, the CopyObject that names none and
// every completion, none of whose checks holds the key.
var _ = Describe("a bucket policy whose only grant is an Allow under Null s3:x-amz-acl", cephtest.CheckCluster, func() {
	for _, rel := range []struct {
		name    string
		release denc.Release
	}{{"Squid", denc.Squid}, {"Tentacle", denc.Tentacle}} {
		DescribeTable("on "+rel.name, cephtest.On(rel.release),
			// want is the answer to a create, a copy and a completion that
			// name no ACL.
			func(ctx SpecContext, condition string, want int) {
				f := newSiteFixture(ctx, rel.release)
				h := writeHandler(f, func() *op.AuthResult { return &op.AuthResult{Identity: bob()} })
				allow := func(condition string) string {
					return doc(readPolbkt, `{"Effect": "Allow", "Principal": "*", "Action": "s3:PutObject", "Resource": "arn:aws:s3:::polbkt/*"`+condition+`}`)
				}
				f.setPolicy("polbkt", allow(""))
				rec := serveRec(ctx, h, http.MethodPost, "/polbkt/k?uploads", "")
				Expect(rec.Code).To(Equal(200), rec.Body.String())
				_, after, _ := strings.Cut(rec.Body.String(), "<UploadId>")
				id, _, _ := strings.Cut(after, "</UploadId>")
				Expect(serveRec(ctx, h, http.MethodPut, "/polbkt/k?partNumber=1&uploadId="+id, "x").Code).To(Equal(200))
				etag := md5.Sum([]byte("x"))

				f.setPolicy("polbkt", allow(`, "Condition": `+condition))
				Expect(serveRec(ctx, h, http.MethodPost, "/polbkt/j?uploads", "").Code).To(Equal(want), "CreateMultipartUpload")
				Expect(serveRec(ctx, h, http.MethodPut, "/polbkt/c", "", "Content-Length", "0", "X-Amz-Copy-Source", "/polbkt/o").Code).
					To(Equal(want), "CopyObject")
				Expect(serveRec(ctx, h, http.MethodPost, "/polbkt/k?uploadId="+id, "<CompleteMultipartUpload><Part><PartNumber>1</PartNumber><ETag>"+
					hex.EncodeToString(etag[:])+"</ETag></Part></CompleteMultipartUpload>").Code).To(Equal(want), "CompleteMultipartUpload")
			},
			Entry("asking for its presence grants no write that lacks it", `{"Null": {"s3:x-amz-acl": "false"}}`, 403),
			Entry("asking for its presence beside an IfExists condition grants none either",
				`{"Null": {"s3:x-amz-acl": "false"}, "StringEqualsIfExists": {"s3:x-amz-acl": "bucket-owner-full-control"}}`, 403),
			Entry("asking for its absence grants the writes that lack it", `{"Null": {"s3:x-amz-acl": "true"}}`, 200),
		)
	}
})
