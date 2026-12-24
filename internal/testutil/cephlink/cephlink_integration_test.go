//go:build integration

package cephlink_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a spec's namespace", cephtest.CheckCluster, Ordered, func() {
	var ns string
	// in is the namespace in one of the run's pools.
	in := func(ctx SpecContext, pool string) radosclient.Pool {
		GinkgoHelper()
		p, err := cephlink.Cluster().Pool(ctx, pool, ns)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(p.Close)
		return p
	}

	It("is the spec's in each of the run's pools", func(ctx SpecContext) {
		ns = cephlink.Namespace()
		for _, pool := range []string{cephtest.RunPool(), cephtest.RunDataPool()} {
			var w radosclient.WriteOp
			w.WriteFull([]byte("x"))
			_, err := in(ctx, pool).Write(ctx, "o", &w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("is empty in each once that spec is over", func(ctx SpecContext) {
		for _, pool := range []string{cephtest.RunPool(), cephtest.RunDataPool()} {
			Expect(in(ctx, pool).ListObjects(ctx, func(oid, _ string) error {
				Fail(pool + " still has " + oid)
				return nil
			})).To(Succeed())
		}
	})
})
