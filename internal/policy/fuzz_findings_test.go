package policy_test

import (
	"fmt"
	"os"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/policy"
)

// pendingFinding skips the spec that reproduces the fuzz finding id until its
// fix lands. The suite fails a pending spec, so the reproduction is skipped
// instead: RGW_GO_FUZZ_FINDINGS=1 runs it, and the fix removes the call.
func pendingFinding(id string) {
	GinkgoHelper()
	if os.Getenv("RGW_GO_FUZZ_FINDINGS") == "" {
		Skip("fuzz finding " + id + " is not fixed; RGW_GO_FUZZ_FINDINGS=1 runs its reproduction")
	}
}

// statementOf is a policy of one Deny statement naming the principals and
// the resources given, each a list of JSON strings.
func statementOf(principals, resources string) string {
	return `{"Statement":[{"Effect":"Deny","Principal":{"AWS":[` + principals + `]},"Action":"s3:GetObject","Resource":[` + resources + `]}]}`
}

// quotedList is n JSON strings, each written by item, separated by commas.
func quotedList(n int, item func(i int) string) string {
	var b strings.Builder
	for i := range n {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(`"` + item(i) + `"`)
	}
	return b.String()
}

// parseTime is the least of three times Parse takes to read doc, which must
// parse.
func parseTime(doc string) time.Duration {
	GinkgoHelper()
	tenant := "t"
	least := time.Duration(-1)
	for range 3 {
		start := time.Now()
		_, err := policy.Parse(doc, policy.ParseOptions{Tenant: &tenant, Release: denc.Tentacle})
		took := time.Since(start)
		Expect(err).NotTo(HaveOccurred())
		if least < 0 || took < least {
			least = took
		}
	}
	return least
}

var _ = Describe("fuzz finding xml-policy F2: Parse's cost in a statement's principals and resources", func() {
	// addPrincipal and addResource (internal/policy/parse.go:547-571) compare
	// each entry with every entry the statement already holds, so a
	// statement of n distinct entries costs n*n/2 comparisons: measured, a
	// policy of 130,000 account principals in 1,040,111 bytes, under
	// rgw_max_put_param_size, parses in two minutes, and one of 43,333
	// resources in seven seconds. A stored bucket policy is parsed for every
	// request it authorizes (internal/op/policystatus.go:90-101). radosgw
	// holds both in a boost::container::flat_set
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.h#L536-L547,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.h#L589-L600),
	// whose emplace finds an entry's place by binary search
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L734,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L746).
	DescribeTable("reads four times the entries in well under sixteen times the time",
		func(n int, doc func(n int) string) {
			pendingFinding("xml-policy F2")
			small, large := parseTime(doc(n)), parseTime(doc(4*n))
			Expect(large).To(BeNumerically("<", 8*small),
				"%d entries parse in %v and %d in %v, %.1f times as long", n, small, 4*n, large, float64(large)/float64(small))
		},
		Entry("account principals", 2000, func(n int) string {
			return statementOf(quotedList(n, func(i int) string { return fmt.Sprintf("%05x", i) }), `"arn:aws:s3:::b"`)
		}),
		Entry("resources", 2000, func(n int) string {
			return statementOf(`"*"`, quotedList(n, func(i int) string { return fmt.Sprintf("arn:aws:s3:::%05x", i) }))
		}),
	)
})
