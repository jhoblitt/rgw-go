package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
)

// Every garbage collection shard is a write a store makes as it opens, so the
// cap is read without one.
var _ = Describe("the write options", func() {
	It("caps rgw_gc_max_objs at rgw_shards_max", func() {
		o, err := driver.ReadWriteOptionsForTest(conf(map[string]string{"rgw_gc_max_objs": "70000"}))
		Expect(err).NotTo(HaveOccurred())
		Expect(o.GCMaxObjs).To(BeEquivalentTo(65521), "rgw_gc.cc:35 min(rgw_gc_max_objs, rgw_shards_max())")
	})
})

var _ = Describe("randAlnum", func() {
	It("draws from gen_rand_alphanumeric's url-safe alphabet", func() {
		for range 64 {
			s := driver.RandAlnumForTest(31)
			Expect(s).To(HaveLen(31))
			Expect(s).To(MatchRegexp(`^[A-Za-z0-9_-]+$`))
		}
	})
})
