//go:build integration

package driver_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// withoutOption reads the options through Options as librados would know
// them, but one, which it does not know.
type withoutOption struct {
	opts    *cephconf.Options
	missing string
}

func (w withoutOption) ConfigGet(name string) (string, error) {
	if name == w.missing {
		return cephconf.MapGetter{}.ConfigGet(name)
	}
	return w.opts.String(name)
}

var _ = Describe("multipart options", cephtest.CheckCluster, func() {
	It("reads the completion lock's duration and the minimum part size at Open", func(ctx SpecContext) {
		s, err := openOn(ctx, newPutSite(ctx), map[string]string{"rgw_mp_lock_max_time": "120", "rgw_multipart_min_part_size": "1048576"}, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		lockTime, minPart := s.MPOptionsForTest()
		Expect(lockTime).To(Equal(2 * time.Minute))
		Expect(minPart).To(BeEquivalentTo(1 << 20))
	})
	It("narrows the lock duration to utime_t's 32-bit seconds, as radosgw does", func(ctx SpecContext) {
		s, err := openOn(ctx, newPutSite(ctx), map[string]string{"rgw_mp_lock_max_time": "4294967897"}, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		lockTime, _ := s.MPOptionsForTest()
		Expect(lockTime).To(Equal(601*time.Second), "2^32 + 601 keeps its low 32 bits")
	})
	DescribeTable("refuses to open without an option it reads",
		func(ctx SpecContext, option string) {
			c := newPutSite(ctx)
			_, err := driver.Open(ctx, c, cephconf.NewOptions(withoutOption{siteConf(c, nil), option}), driver.Options{})
			Expect(err).To(MatchError(cephconf.ErrUnknownOption))
			Expect(err).To(MatchError(ContainSubstring(option)))
		},
		Entry("rgw_mp_lock_max_time", "rgw_mp_lock_max_time"),
		Entry("rgw_multipart_min_part_size", "rgw_multipart_min_part_size"),
	)
})
