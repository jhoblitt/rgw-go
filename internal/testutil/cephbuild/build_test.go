package cephbuild_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/testutil/cephbuild"
)

var _ = Describe("the librados a spec may register in the service map", func() {
	const squid = "ceph version 19.2.7 (9ec952b9f9668e9fa97e29a4c2b51e951674df2a) squid (stable)"

	It("is the cluster's", func() {
		Expect(cephbuild.SameBuild("19.2.7", squid)).To(Succeed())
	})

	DescribeTable("is no other",
		func(linked, answer string) {
			Expect(cephbuild.SameBuild(linked, answer)).To(MatchError(cephbuild.ErrOtherBuild))
		},
		Entry("another release's", "20.2.4", squid),
		Entry("a version that the cluster's starts with", "19.2", squid),
		Entry("a version that starts with the cluster's", "19.2.70", squid),
		Entry("one of no known version", "", squid),
		Entry("any, when the monitor names no version", "19.2.7", ""),
		Entry("one of no known version, when the monitor names none", "", "ceph version "),
	)
})
