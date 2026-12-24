package s3_test

import (
	"encoding/json"
	"os"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// testdata/sigv2-rows.json records, by release and by scope and method, which
// of the dispatch table's keys a SigV2 signature covers and which it leaves
// out (docs/differences.md, "A SigV2 signature leaves out most of the
// query"). This spec holds the record to the table, so that a row added to
// the table is recorded; internal/auth's sigv2rows_test.go holds its two
// lists to the verifier, which this package's specs cannot call without a
// store.
var _ = Describe("the record of what SigV2 signs of the dispatch table", func() {
	It("names the key of every row, once, at each release, and no other key", storeless.Spec, func() {
		b, err := os.ReadFile("testdata/sigv2-rows.json")
		Expect(err).NotTo(HaveOccurred())
		var recorded map[string]map[string]struct {
			Signed  []string `json:"signed"`
			LeftOut []string `json:"left_out"`
		}
		Expect(json.Unmarshal(b, &recorded)).To(Succeed())
		for _, rel := range both {
			got := map[string][]string{}
			for method, rows := range recorded[releaseName(rel)] {
				got[method] = slices.Sorted(slices.Values(slices.Concat(rows.Signed, rows.LeftOut)))
			}
			Expect(got).To(Equal(s3.DispatchKeysForTest(rel)),
				"%s: testdata/sigv2-rows.json must record the key of each row of the dispatch table as signed or left out", releaseName(rel))
		}
	})
})
