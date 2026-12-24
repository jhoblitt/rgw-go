package checkrun_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var _ = Describe("Filter", func() {
	DescribeTable("picks a release's specs by label",
		func(release string, labels []string, want bool) {
			f, err := types.ParseLabelFilter(checkrun.Filter(release))
			Expect(err).NotTo(HaveOccurred())
			Expect(f(labels)).To(Equal(want))
		},
		Entry("one for both", "squid", []string{"check-cluster"}, true),
		Entry("the release's own", "tentacle", []string{"check-cluster", "tentacle"}, true),
		Entry("the other release's", "squid", []string{"check-cluster", "tentacle"}, false),
		Entry("make integration's", "squid", []string{"integration"}, false),
		Entry("none", "squid", nil, false),
	)
})

var at = time.Unix(1766500000, 0)

var _ = Describe("a run's names", func() {
	It("lead back to the run and its start", func() {
		run := checkrun.NewRun(at)
		for _, name := range append(checkrun.Pools(run), checkrun.Client(run), run, checkrun.Namespace(run, "a.b")) {
			got, started, ok := checkrun.RunOf(name)
			Expect(ok).To(BeTrue(), name)
			Expect(got).To(Equal(run), name)
			Expect(started).To(BeTemporally("==", at), name)
		}
		Expect(checkrun.NewRun(at)).NotTo(Equal(run), "two runs that start in one second")
	})

	DescribeTable("are told from any other name", func(name string) {
		_, _, ok := checkrun.RunOf(name)
		Expect(ok).To(BeFalse())
	},
		Entry("the scratch pool", "rgw-go-test"),
		Entry("a pool with an alignment", checkrun.AlignedPool(3<<20)),
		Entry("a radosgw's pool", "default.rgw.buckets.data"),
		Entry("the admin", "client.admin"),
		Entry("a run without a start", "rgw-go-check-x-abcdef.meta"),
		Entry("a run without an id", "rgw-go-check-1766500000"),
	)
})
