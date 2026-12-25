package op_test

import (
	"context"
	"maps"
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

// copyMsg is check_storage_class's message for a copy onto itself.
const copyMsg = "This copy request is illegal because it is trying to copy an object to itself without " +
	"changing the object's metadata, storage class, website redirect location or encryption attributes."

// putAttrs stores key in plain with data and attrs beside alice's ACL.
func (f *writeFixture) putAttrs(ctx context.Context, key, data string, attrs map[string][]byte) {
	GinkgoHelper()
	all := map[string][]byte{meta.AttrACL: f.aliceACL}
	maps.Copy(all, attrs)
	_, err := f.store.PutObject(ctx, f.rec, meta.ObjKey{Name: key}, strings.NewReader(data),
		op.PutParams{Size: int64(len(data)), Attrs: all})
	Expect(err).NotTo(HaveOccurred())
}

// copyOf is a copy of plain's key under alice's default ACL.
func (f *writeFixture) copyOf(key string) *op.CopyObject {
	return &op.CopyObject{SrcBucket: "plain", SrcKey: meta.ObjKey{Name: key}, ACL: acl.DefaultPolicy(f.alice.Owner, "Alice")}
}

var _ = Describe("CopyObject", func() {
	It("is radosgw's copy_obj, a write of s3:PutObject", func() {
		o := &op.CopyObject{}
		Expect(o.Name()).To(Equal("copy_obj"))
		Expect(o.Action()).To(Equal(policy.S3PutObject))
		Expect(o.OpMask()).To(Equal(op.OpTypeWrite))
	})
	Describe("paths that must not write", func() {
		It("refuses a store that reports no source state rather than failing open", func(ctx SpecContext) {
			f, stub := newFakeFixture(), &opfakes.FakeObjectStore{}
			f.env.Objects = stub
			Expect(op.Run(ctx, f.copyOf("src"), f.req(http.MethodPut, "plain", "dst"))).To(MatchError(op.ErrNoSuchKey))
			Expect(stub.CopyObjectCallCount()).To(BeZero())
		})
	})
})
