package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

var _ = Describe("namesUploadObjects", func() {
	const upload = "k.2~upload"
	It("finds an upload prefix in a rule, the manifest's own or an override", func() {
		m := meta.NewManifest()
		m.Prefix = "k.RANDOM"
		m.Rules = map[uint64]meta.ManifestRule{0: {StartPartNum: 1}, 5 << 20: {StartPartNum: 2, OverridePrefix: upload}}
		Expect(driver.NamesUploadObjectsForTest(&m, upload)).To(BeTrue(), "an override")
		Expect(driver.NamesUploadObjectsForTest(&m, "k.RANDOM")).To(BeTrue(), "a rule without an override takes the manifest's")
		Expect(driver.NamesUploadObjectsForTest(&m, "k.2~other")).To(BeFalse())
	})
	It("finds an upload prefix in an explicit manifest's part and shadow names", func() {
		m := meta.NewManifest()
		m.ExplicitObjs = true
		m.Objs = map[uint64]meta.ManifestPart{
			0:       {Loc: meta.Obj{Key: meta.ObjKey{Name: upload + ".1", NS: meta.NSMultipart}}},
			4 << 20: {Loc: meta.Obj{Key: meta.ObjKey{Name: upload + ".1_1", NS: meta.NSShadow}}},
		}
		Expect(driver.NamesUploadObjectsForTest(&m, upload)).To(BeTrue())
		Expect(driver.NamesUploadObjectsForTest(&m, "k.2~other")).To(BeFalse())
	})
	It("finds nothing in a head without a manifest", func() {
		Expect(driver.NamesUploadObjectsForTest(nil, upload)).To(BeFalse())
	})
})
