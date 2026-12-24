//go:build integration

package s3_test

import (
	"net/http"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/xmltext"
)

var _ = Describe("PUT bucket against the bounds on a document's elements and depth", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		It("answers InvalidArgument on "+rel.String()+" for a CreateBucketConfiguration past the bound, as it does for one that does not parse", Label(rel.String()), func(ctx SpecContext) {
			w := newWriteWorld(ctx, rel)
			const head = "<CreateBucketConfiguration><LocationConstraint></LocationConstraint>"
			for _, body := range []string{
				head + strings.Repeat("<x/>", xmltext.MaxElements) + "</CreateBucketConfiguration>",
				head + strings.Repeat("<x>", xmltext.MaxDepth) + strings.Repeat("</x>", xmltext.MaxDepth) + "</CreateBucketConfiguration>",
				head,
			} {
				rec := w.send(w.alice, http.MethodPut, "/fresh", body)
				Expect(rec.Code).To(Equal(400))
				Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"))
			}
		})
	}
})

var _ = Describe("PUT bucket versioning against the bounds on a document's elements and depth", cephtest.CheckCluster, func() {
	// Its table reads any element it does not place as a field, so the scan
	// admits a flat run of them and the tree is the first to count.
	It("answers MalformedXML to a body past the bound, as it does to one that does not parse", func(ctx SpecContext) {
		w := newWriteWorld(ctx, cephlink.Release())
		for _, body := range []string{
			`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status>` +
				strings.Repeat("<x/>", xmltext.MaxElements) + `</VersioningConfiguration>`,
			`<VersioningConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"><Status>Enabled</Status>`,
		} {
			rec := w.send(w.alice, http.MethodPut, "/plain?versioning", body)
			Expect(rec.Code).To(Equal(400))
			Expect(rec.Body.String()).To(ContainSubstring("<Code>MalformedXML</Code>"))
		}
	})
})
