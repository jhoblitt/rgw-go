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
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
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

// errReader fails its first Read with err.
type errReader struct{ err error }

func (r errReader) Read([]byte) (int, error) { return 0, r.err }

// failingReader fails the spec when it is read.
type failingReader struct{}

func (failingReader) Read([]byte) (int, error) {
	Fail("the body was read")
	return 0, io.EOF
}

var _ = Describe("PutObject", func() {
	var f *writeFixture
	BeforeEach(func() { f = newFakeFixture() })

	It("is radosgw's put_obj, a write of s3:PutObject", storeless.Spec, func() {
		o := &op.PutObject{}
		Expect(o.Name()).To(Equal("put_obj"))
		Expect(o.Action()).To(Equal(policy.S3PutObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
	})
	Describe("the quota", func() {
		It("is checked against the announced size, one object, for the bucket's owner", func(ctx SpecContext) {
			stats, objects := &opfakes.FakeStatsStore{}, &opfakes.FakeObjectStore{}
			f.env.Stats, f.env.Objects = stats, objects
			stats.CheckQuotaReturns(op.ErrQuotaExceeded)
			Expect(op.Run(ctx, &op.PutObject{Body: failingReader{}, Size: 5}, f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrQuotaExceeded))
			Expect(stats.CheckQuotaCallCount()).To(Equal(1))
			_, rec, owner, bytes, objs := stats.CheckQuotaArgsForCall(0)
			Expect(rec.Info.Bucket.Name).To(Equal("plain"))
			Expect(owner).To(Equal(f.alice.Owner))
			Expect(bytes).To(Equal(int64(5)))
			Expect(objs).To(Equal(int64(1)))
			Expect(objects.PutObjectCallCount()).To(BeZero())
		})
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

// opCase builds a write op and its request.
type opCase func(f *writeFixture, instance string) (op.Op, *op.Request)

func versionedPutACL(f *writeFixture, instance string) (op.Op, *op.Request) {
	r := f.req(http.MethodPut, "plain", "small")
	r.Object.Instance = instance
	return &op.PutObjectACL{Build: func(p acl.Policy) (acl.Policy, error) { return p, nil }}, r
}

func versionedPutTags(f *writeFixture, instance string) (op.Op, *op.Request) {
	r := f.req(http.MethodPut, "plain", "small")
	r.Object.Instance = instance
	return &op.PutObjectTagging{}, r
}

func versionedDelTags(f *writeFixture, instance string) (op.Op, *op.Request) {
	r := f.req(http.MethodDelete, "plain", "small")
	r.Object.Instance = instance
	return &op.DeleteObjectTagging{}, r
}

// attrWriteOps are the object ACL and tagging writes, each building its
// request for key small in plain, naming instance when it is not empty.
var attrWriteOps = map[string]opCase{
	"PutObjectACL": versionedPutACL, "PutObjectTagging": versionedPutTags, "DeleteObjectTagging": versionedDelTags,
}
