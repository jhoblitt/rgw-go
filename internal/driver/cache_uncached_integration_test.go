//go:build integration

package driver_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The read past the cache is the one a delete decides object lock on.
var _ = Describe("a bucket's record read while another gateway changes it and the notify is lost", cephtest.CheckCluster, func() {
	It("is not cached once a read past the cache has found the change", func(ctx SpecContext) {
		f := newRemovalSite(ctx)
		id := f.create(ctx, 0).Info.Bucket
		old := f.record(ctx, f.other)
		Expect(f.other.PutBucketInfo(ctx, old)).To(Succeed(), "its notify leaves the first gateway no entry")
		old = f.record(ctx, f.other)

		var changed meta.ObjVersion
		f.c.On(cephtap.Reads, cephtap.Object(".bucket.meta.b:"+id.ID)).After(func(ctx context.Context, _ cephtap.Op) {
			f.loseNotifies()
			rec := f.record(ctx, f.other)
			rec.Info.Flags |= meta.BucketVersioned
			Expect(f.other.PutBucketInfo(ctx, rec)).To(Succeed())
			found, err := f.s.GetBucketInstanceUncached(ctx, id)
			Expect(err).NotTo(HaveOccurred())
			Expect(found.Info.VersioningEnabled()).To(BeTrue(), "what the read past the cache found")
			changed = found.Version
		}).Send()
		held, err := f.s.GetBucketInstance(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(held.Version).To(Equal(old.Version), "the read under way has the record from before the change")

		next, err := f.s.GetBucketInstance(ctx, id)
		Expect(err).NotTo(HaveOccurred())
		Expect(next.Version).To(Equal(changed))
		Expect(next.Info.VersioningEnabled()).To(BeTrue())
	})
})
