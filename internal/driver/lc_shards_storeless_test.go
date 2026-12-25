package driver

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// The zone's lc pool in the lifecycle specs, the log pool's lc namespace as
// fix_zone_pool_dup names it.
const (
	lcSpecPool = "zone.rgw.log"
	lcSpecNS   = "lc"
)

var _ = Describe("the lifecycle index", func() {
	It("names the shards lc.0 to lc.<n-1>", storeless.Spec, func() {
		Expect(lcShardOID(0)).To(Equal("lc.0"))
		Expect(lcShardOID(31)).To(Equal("lc.31"))
		Expect(lcShardOID(7876)).To(Equal("lc.7876"))
	})

	It("is given one cookie per Store, 15 characters of gen_rand_alphanumeric's table, as RGWLC::initialize draws it", storeless.Spec, func() {
		a, b := newLCIndex(), newLCIndex()
		Expect(a.cookie).To(MatchRegexp(`^[A-Za-z0-9_-]{15}$`))
		Expect(b.cookie).To(MatchRegexp(`^[A-Za-z0-9_-]{15}$`))
		Expect(a.cookie).NotTo(Equal(b.cookie))
	})
})
