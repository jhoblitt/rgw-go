package op_test

import (
	"context"
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// verdictAfter delivers data whole, with no error, and fails the Read after
// it with err, as a single-chunk payload's verifier gives its verdict only
// once the body has ended.
type verdictAfter struct {
	data []byte
	err  error
}

func (v *verdictAfter) Read(p []byte) (int, error) {
	if len(v.data) == 0 {
		return 0, v.err
	}
	n := copy(p, v.data)
	v.data = v.data[n:]
	return n, nil
}

// partOf is alice's part n of upload id carrying body.
func (f *writeFixture) partOf(id string, n int, body string) *op.UploadPart {
	return &op.UploadPart{
		UploadID: id, PartNumber: n, Body: strings.NewReader(body), Size: int64(len(body)),
		ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"),
	}
}

// copyPartOf is alice's part n of upload id copied from plain's key.
func (f *writeFixture) copyPartOf(id string, n int, key, rng string) *op.UploadPart {
	o := &op.UploadPart{
		UploadID: id, PartNumber: n, CopySource: true, SrcBucket: "plain", SrcKey: meta.ObjKey{Name: key},
		ACL: acl.DefaultPolicy(f.alice.Owner, "Alice"),
	}
	if rng != "" {
		o.Range = new(rng)
	}
	return o
}

// parts are the parts the store holds for key's upload id in plain.
func (f *writeFixture) parts(ctx context.Context, key, id string) []op.Part {
	GinkgoHelper()
	up, err := f.upload(ctx, key, id)
	Expect(err).NotTo(HaveOccurred())
	res, err := f.store.ListParts(ctx, up, 0, 1000)
	Expect(err).NotTo(HaveOccurred())
	return res.Parts
}

var _ = Describe("UploadPart", func() {
	It("is radosgw's put_obj, a write of s3:PutObject, for both forms", func() {
		for _, o := range []*op.UploadPart{{}, {CopySource: true}} {
			Expect(o.Name()).To(Equal("put_obj"))
			Expect(o.Action()).To(Equal(policy.S3PutObject))
			Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
		}
	})

	Describe("the quota", func() {
		It("is checked for a copy against the request's own length, as radosgw's first check reads it", func(ctx SpecContext) {
			f, stats, parts := newFakeFixture(), &opfakes.FakeStatsStore{}, &opfakes.FakeMultipartStore{}
			objs := &opfakes.FakeObjectStore{}
			objs.PrefetchObjectReturns(&op.ObjectState{Exists: true, Size: 5, Attrs: map[string][]byte{meta.AttrACL: f.aliceACL}}, nil)
			f.env.Stats, f.env.Multipart, f.env.Objects = stats, parts, objs
			stats.CheckQuotaReturns(op.ErrQuotaExceeded)
			Expect(op.Run(ctx, f.copyPartOf("2~upload", 1, "src", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrQuotaExceeded))
			_, _, _, n, _ := stats.CheckQuotaArgsForCall(0)
			Expect(n).To(BeZero())
			Expect(parts.CopyPartCallCount()).To(BeZero())
		})
	})

	Describe("with a copy source", func() {
		It("refuses a store that reports no source state rather than failing open", func(ctx SpecContext) {
			f, objs := newFakeFixture(), &opfakes.FakeObjectStore{}
			objs.PrefetchObjectReturns(nil, nil)
			f.env.Objects = objs
			stub := &opfakes.FakeMultipartStore{}
			f.env.Multipart = stub
			Expect(op.Run(ctx, f.copyPartOf("2~upload", 1, "src", ""), f.req(http.MethodPut, "plain", "k"))).To(MatchError(op.ErrNoSuchKey))
			Expect(stub.CopyPartCallCount()).To(BeZero())
		})
	})
})
