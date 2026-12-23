package storeless_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("Current", func() {
	// seen is what a fixture reads.
	var seen bool
	BeforeEach(func() { seen = storeless.Current() })

	It("is true in the fixture of a marked spec", storeless.Spec, func() { Expect(seen).To(BeTrue()) })
	It("is false for a spec beside it", func() { Expect(seen).To(BeFalse()) })

	Describe("under a marked container", storeless.Spec, func() {
		It("is true", func() { Expect(seen).To(BeTrue()) })
	})

	DescribeTable("reads the mark of an entry",
		func(want bool) { Expect(seen).To(Equal(want)) },
		Entry("marked", storeless.Spec, true),
		Entry("unmarked", false),
	)
})
