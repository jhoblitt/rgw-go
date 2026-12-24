//go:build integration

package checkcluster_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var _ = Describe("the sweep of dead runs", Label("integration"), func() {
	It("removes an old run's pools and client once nothing of the run lives", func(ctx SpecContext) {
		c, err := checkcluster.Connect(ctx, cephtest.Conf())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		// Runs may be on the cluster, whose leases the sweep has to see.
		l, err := c.Locks()
		Expect(err).NotTo(HaveOccurred())
		old, young := checkrun.NewRun(time.Now().Add(-4*time.Hour)), checkrun.NewRun(time.Now())
		// Those runs sweep too, and would take the old one's pools.
		end, err := l.Lease(old)
		Expect(err).NotTo(HaveOccurred())
		for _, run := range []string{old, young} {
			Expect(c.Open(ctx, run, GinkgoT().TempDir())).To(Succeed())
			DeferCleanup(c.Remove, run)
		}
		names := func(run string) []any {
			return []any{checkrun.MetaPool(run), checkrun.DataPool(run), checkrun.Client(run)}
		}

		Expect(c.Sweep(ctx, l)).NotTo(ContainElement(HavePrefix(old)), "the run lives")
		Expect(c.Names(ctx)).To(ContainElements(names(old)...))

		Expect(end()).To(Succeed())
		Eventually(ctx, func(g Gomega) {
			_, err := c.Sweep(ctx, l)
			g.Expect(err).NotTo(HaveOccurred())
			left, err := c.Names(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(left).NotTo(ContainElement(ContainSubstring(old)), "another run may be at it")
			g.Expect(left).To(ContainElements(names(young)...))
		}).Should(Succeed())
	}, SpecTimeout(time.Minute))
})
