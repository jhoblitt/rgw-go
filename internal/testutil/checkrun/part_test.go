package checkrun_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var _ = Describe("a part of the specs", func() {
	It("is read as it is written, and all of them is no part", func() {
		p, err := checkrun.ParsePart("2/3")
		Expect(err).NotTo(HaveOccurred())
		Expect(p).To(Equal(checkrun.Part{No: 2, Of: 3}))
		Expect(p.String()).To(Equal("2/3"))
		Expect(checkrun.ParsePart("")).To(Equal(checkrun.Part{}))
		Expect(checkrun.Part{}.String()).To(BeEmpty())
	})

	DescribeTable("is refused as", func(s string) {
		Expect(checkrun.ParsePart(s)).Error().To(MatchError(ContainSubstring("the second of three")))
	},
		Entry("none of them", "0/3"), Entry("one past the last", "4/3"), Entry("a number alone", "2"),
		Entry("no number", "a/3"), Entry("of none", "1/0"), Entry("with more behind it", "1/3/4"), Entry("a slash", "/"),
	)

	DescribeTable("holds each text in one of them, in shares within a tenth of even", func(of int) {
		const texts = 6000
		shares := make([]int, of)
		for i := range texts {
			holders := 0
			for no := range of {
				if (checkrun.Part{No: no + 1, Of: of}).Holds(fmt.Sprintf("PutObject answers case %d [check-cluster]", i)) {
					shares[no]++
					holders++
				}
			}
			Expect(holders).To(Equal(1))
		}
		for _, n := range shares {
			Expect(n).To(BeNumerically("~", texts/of, texts/of/10))
		}
	},
		Entry("of 1", 1), Entry("of 2", 2), Entry("of 3", 3), Entry("of 4", 4), Entry("of 6", 6),
	)

	It("holds every text when it is all of them", func() {
		Expect(checkrun.Part{}.Holds("x")).To(BeTrue())
	})

	DescribeTable("picks by label", func(p checkrun.Part, labels []string, want bool) {
		f, err := types.ParseLabelFilter(p.Filter("squid"))
		Expect(err).NotTo(HaveOccurred())
		Expect(f(labels)).To(Equal(want))
	},
		Entry("its own", checkrun.Part{No: 1, Of: 2}, []string{checkrun.Label, checkrun.PartLabel}, true),
		Entry("not the others'", checkrun.Part{No: 1, Of: 2}, []string{checkrun.Label}, false),
		Entry("not another release's", checkrun.Part{No: 1, Of: 2}, []string{checkrun.Label, checkrun.PartLabel, "tentacle"}, false),
		Entry("each when it is all of them", checkrun.Part{}, []string{checkrun.Label}, true),
	)
})
