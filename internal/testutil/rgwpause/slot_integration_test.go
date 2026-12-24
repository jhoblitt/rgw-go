//go:build integration

package rgwpause_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

var _ = Describe("the radosgw of a spec process", cephtest.CheckCluster, func() {
	It("have each a slot of the host and its address until they are gone, and the third does not start", func(ctx SpecContext) {
		site := cephsite.New(ctx, cephsite.Config{})
		one, other := rgwpause.Start(ctx, site), rgwpause.Start(ctx, site)
		Expect(one.URL).NotTo(Equal(other.URL))
		for _, gw := range []*rgwpause.Gateway{one, other} {
			Expect(rgwpause.HasSlot(gw.URL)).To(BeTrue())
		}
		Expect(InterceptGomegaFailure(func() { rgwpause.Start(ctx, site) })).To(MatchError(ContainSubstring(rgwpause.ErrTooMany.Error())))

		one.Kill()
		other.Kill()
		for _, gw := range []*rgwpause.Gateway{one, other} {
			Eventually(rgwpause.HasSlot).WithArguments(gw.URL).WithContext(ctx).WithTimeout(time.Minute).WithPolling(10 * time.Millisecond).Should(BeFalse())
		}
		rgwpause.Start(ctx, site)
	})

	It("have no slot whose last radosgw still answers", func(ctx SpecContext) {
		site := cephsite.New(ctx, cephsite.Config{})
		one := rgwpause.Start(ctx, site)
		Expect(one.KillKeeper()).To(Succeed())
		Eventually(rgwpause.HasSlot).WithArguments(one.URL).WithContext(ctx).WithTimeout(time.Minute).WithPolling(10 * time.Millisecond).Should(BeFalse())

		Expect(rgwpause.Start(ctx, site).URL).NotTo(Equal(one.URL))
		one.Kill() // which it was up for
	})
})
