package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// carolOwner is a third owner the bucket admin specs move buckets to.
var carolOwner = meta.UserOwner(meta.UserID{ID: "carol"})

var _ = Describe("BucketAdminStore", func() {
	Describe("IndexStats", func() {
		It("names the categories and renders the shard strings as radosgw does", func() {
			Expect(driver.CategoryName(rgwcls.CategoryNone)).To(Equal("rgw.none"))
			Expect(driver.CategoryName(rgwcls.CategoryMain)).To(Equal("rgw.main"))
			Expect(driver.CategoryName(rgwcls.CategoryShadow)).To(Equal("rgw.shadow"))
			Expect(driver.CategoryName(rgwcls.CategoryMultiMeta)).To(Equal("rgw.multimeta"))
			Expect(driver.CategoryName(rgwcls.CategoryCloudTiered)).To(Equal("rgw.cloudtiered"))
			Expect(driver.CategoryName(9)).To(Equal("unknown"))
			Expect(driver.ShardString([]string{"5", "", "7"})).To(Equal("0#5,1#,2#7"))
			Expect(driver.ShardString(nil)).To(Equal(""))
		})
	})
})
