//go:build integration

package op_test

import (
	"maps"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the policies a run has parsed", cephtest.CheckCluster, func() {
	It("are none to an op that is executed outside Run, whose checks parse for themselves", func(ctx SpecContext) {
		f := newWriteSite(ctx)
		m := &multiDelete{}
		for _, refused := range []error{nil, op.ErrMalformedXML} {
			o, mr := m.op(entriesOf("a", "b"), refused), f.multiReq("x")
			Expect(o.Init(ctx, mr)).To(Succeed())
			err := o.Execute(ctx, mr)
			if refused != nil {
				Expect(err).To(MatchError(refused))
				continue
			}
			Expect(err).NotTo(HaveOccurred())
			Expect(m.results).To(HaveLen(2))
		}

		read := *f.rec
		read.Attrs = maps.Clone(f.rec.Attrs)
		read.Attrs[op.AttrIAMPolicy] = []byte(
			`{"Version":"2012-10-17","Statement":[{"Effect":"Allow","Principal":"*","Action":"s3:GetObject","Resource":"*"}]}`)
		editBucket(ctx, f.store, func(rec *op.BucketRecord) { rec.Info.Owner = f.bob.Owner })
		f.env.Authz = op.OwnerOnly{}
		r := f.req(http.MethodDelete, "plain", "")
		r.BucketRec = &read
		Expect((&op.DeleteBucket{}).Execute(ctx, r)).To(MatchError(op.ErrAccessDenied), "the bucket is no longer alice's")
		Expect(readPolicies(r)).To(Succeed())
		_, err := f.store.GetBucketUncached(ctx, "", "plain")
		Expect(err).NotTo(HaveOccurred(), "the bucket stays")
	})
})
