//go:build integration

package op_test

import (
	"net/http"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("ListMultipartUploads", cephtest.CheckCluster, func() {
	var f *writeFixture
	BeforeEach(func(ctx SpecContext) { f = newMPSite(ctx) })

	It("lists the bucket's uploads", func(ctx SpecContext) {
		a, b := f.initUpload(ctx, "a"), f.initUpload(ctx, "b")
		o := &op.ListMultipartUploads{MaxUploads: 1}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", ""))).To(Succeed())
		Expect(o.Result.Uploads).To(HaveLen(1))
		Expect(o.Result.Truncated).To(BeTrue())
		o = &op.ListMultipartUploads{MaxUploads: 10, KeyMarker: o.Result.NextKeyMarker, UploadIDMarker: o.Result.NextUploadIDMarker}
		Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", ""))).To(Succeed())
		Expect(o.Result.Uploads).To(HaveLen(1))
		Expect([]string{a, b}).To(ContainElement(o.Result.Uploads[0].ID))
		Expect(f.store.Usage()).To(BeEmpty(), "the handler logs usage, not the op")
	})
	It("hands the store the request's parameters", func(ctx SpecContext) {
		for _, key := range []string{"pa", "pb", "pd/x", "pd/y", "pe", "q"} {
			f.initUpload(ctx, key)
		}
		ids := []string{f.initUpload(ctx, "pa"), f.initUpload(ctx, "pa")}
		slices.Sort(ids)
		// matter expects the op's listing to be the store's by p, and not the
		// store's by p with any of the changes.
		type page struct {
			ids, prefixes  []string
			nextKey, nextU string
			truncated      bool
		}
		pageOf := func(r op.ListUploadsResult) page {
			p := page{prefixes: r.CommonPrefixes, nextKey: r.NextKeyMarker, nextU: r.NextUploadIDMarker, truncated: r.Truncated}
			for _, up := range r.Uploads {
				p.ids = append(p.ids, up.ID)
			}
			return p
		}
		listed := func(p op.ListUploadsParams) page {
			GinkgoHelper()
			res, err := f.store.ListUploads(ctx, f.rec, p)
			Expect(err).NotTo(HaveOccurred())
			return pageOf(res)
		}
		matter := func(p op.ListUploadsParams, changes ...func(p *op.ListUploadsParams)) {
			GinkgoHelper()
			o := &op.ListMultipartUploads{
				Prefix: p.Prefix, Delimiter: p.Delimiter, KeyMarker: p.KeyMarker, UploadIDMarker: p.UploadIDMarker, MaxUploads: p.MaxUploads, EncodingURL: true,
			}
			Expect(op.Run(ctx, o, f.req(http.MethodGet, "plain", ""))).To(Succeed())
			Expect(pageOf(o.Result)).To(Equal(listed(p)))
			for i, change := range changes {
				q := p
				change(&q)
				Expect(pageOf(o.Result)).NotTo(Equal(listed(q)), "change %d of the parameters", i)
			}
		}
		matter(op.ListUploadsParams{Prefix: "p", Delimiter: "/", KeyMarker: "pa", UploadIDMarker: ids[0], MaxUploads: 100},
			func(p *op.ListUploadsParams) { p.Prefix = "" },
			func(p *op.ListUploadsParams) { p.Delimiter = "" },
			func(p *op.ListUploadsParams) { p.KeyMarker = "" },
			func(p *op.ListUploadsParams) { p.UploadIDMarker = "" })
		matter(op.ListUploadsParams{MaxUploads: 2}, func(p *op.ListUploadsParams) { p.MaxUploads = 100 })
	})
	It("authorizes s3:ListBucketMultipartUploads on the bucket with its ACL permission", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		Expect(op.Run(ctx, &op.ListMultipartUploads{MaxUploads: 10}, f.req(http.MethodGet, "plain", ""))).To(Succeed())
		_, _, a, perm := authz.VerifyBucketArgsForCall(0)
		Expect([]any{a, perm}).To(Equal([]any{policy.S3ListBucketMultipartUploads, acl.PermFor(policy.S3ListBucketMultipartUploads)}))
	})
	It("lists nothing for a requester refused permission", func(ctx SpecContext) {
		f.initUpload(ctx, "k")
		r := f.req(http.MethodGet, "plain", "")
		r.Identity = f.bob
		o := &op.ListMultipartUploads{MaxUploads: 10}
		Expect(op.Run(ctx, o, r)).To(MatchError(op.ErrAccessDenied))
		Expect(o.Result).To(BeZero())
	})
	It("refuses a bucket that does not exist before checking permissions", func(ctx SpecContext) {
		authz := &opfakes.FakeAuthorizer{}
		f.env.Authz = authz
		Expect(op.Run(ctx, &op.ListMultipartUploads{}, f.req(http.MethodGet, "nope", ""))).To(MatchError(op.ErrNoSuchBucket))
		Expect(authz.Invocations()).To(BeEmpty())
	})
})
