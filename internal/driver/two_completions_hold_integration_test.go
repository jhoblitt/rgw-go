//go:build integration

package driver_test

import (
	"context"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("a completion's hold of its upload", cephtest.CheckCluster, func() {
	var w *mixedSite
	BeforeEach(func(ctx SpecContext) { w = newMixedSite(ctx, types.BucketVersioningStatusEnabled) })

	It("frees no upload of a part that a radosgw is about to name, sent since it linked its version", func(ctx SpecContext) {
		g, tap := w.tapped(ctx)
		gw := rgwpause.Start(ctx, w)
		u := begin(ctx, w.rgwGo, "k", "", twoParts...)
		var second *upload
		var hold *rgwpause.Hold
		done := make(chan completed, 1)
		tap.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			w.lapse(ctx, u)
			second = w.resend(ctx, u, 2)
			hold = gw.Hold(rgwpause.At{Pool: w.ZoneParams().PlacementPools["default-placement"].IndexPool, Step: "exec rgw.bucket_prepare_op"})
			go func() { done <- completeAs(ctx, second, cephtest.S3Client(gw.URL, "ALICE", "secret")) }()
			Expect(hold.Reached(ctx)).Error().NotTo(HaveOccurred())
			w.resend(ctx, second, 2)
		}).Send()
		completeAs(ctx, u, g).refused("rgw-go")
		w.collect(ctx)
		Expect(hold.Release()).To(Succeed())
		radosgws := <-done
		Expect(radosgws.err).NotTo(HaveOccurred())
		w.collect(ctx)
		Expect(w.fault(ctx, second, radosgws.version)).To(BeEmpty())
	}, SpecTimeout(2*time.Minute))

	for _, status := range []types.BucketVersioningStatus{types.BucketVersioningStatusEnabled, types.BucketVersioningStatusSuspended} {
		It("leaves no write under way that refuses the key's next upload, once an abort ended its own, versioning "+string(status), func(ctx SpecContext) {
			g, tap := w.tapped(ctx)
			u, next := begin(ctx, w.rgwGo, "k", "", twoParts...), begin(ctx, w.rgwGo, "k", "", twoParts...)
			w.version(ctx, status)
			tap.On(cephtap.Writes, setsManifest).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				w.lapse(ctx, u)
				Expect(w.radosgw.AbortMultipartUpload(ctx, &awss3.AbortMultipartUploadInput{Bucket: aws.String("mixed"), Key: aws.String("k"), UploadId: aws.String(u.id)})).Error().NotTo(HaveOccurred())
			}).Send()
			completeAs(ctx, u, g).refused("rgw-go")
			w.version(ctx, types.BucketVersioningStatusEnabled)

			// Only a completion that is not the first asks for writes under way.
			wrong := *next
			wrong.parts = []types.CompletedPart{{PartNumber: aws.Int32(9), ETag: next.parts[0].ETag}}
			Expect(completeAs(ctx, &wrong, w.rgwGo).err).To(HaveOccurred())
			got := completeAs(ctx, next, w.rgwGo)
			Expect(got.err).NotTo(HaveOccurred())
			Expect(w.fault(ctx, next, got.version)).To(BeEmpty())
		})
	}
})
