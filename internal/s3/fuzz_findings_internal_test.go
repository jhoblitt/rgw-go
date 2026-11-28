package s3

import (
	"os"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// pendingFinding skips the spec that reproduces the fuzz finding id until its
// fix lands. The suite fails a pending spec, so the reproduction is skipped
// instead: RGW_GO_FUZZ_FINDINGS=1 runs it, and the fix removes the call and
// adds the spec's input to FuzzRequestBodies' seeds.
func pendingFinding(id string) {
	GinkgoHelper()
	if os.Getenv("RGW_GO_FUZZ_FINDINGS") == "" {
		Skip("fuzz finding " + id + " is not fixed; RGW_GO_FUZZ_FINDINGS=1 runs its reproduction")
	}
}

var _ = Describe("fuzz finding xml-policy F1: a BucketIndex Type folded past ASCII", func() {
	// radosgw reads the Type with boost::iequals, which folds ASCII letters
	// alone in the C locale it runs in
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_bucket_layout.cc#L31-L42,
	// called at
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_rest_s3.cc#L2656-L2660),
	// so a Type spelled with U+017F, LATIN SMALL LETTER LONG S, is unknown.
	// internal/s3/bucket.go:279-280 reads it with strings.EqualFold, whose
	// simple folding takes U+017F for s.
	DescribeTable("refuses, as an unknown Type, one that is Indexless only under Unicode's folding",
		func(typ string) {
			pendingFinding("xml-policy F1")
			r := &op.Request{Env: &op.Env{Zone: fuzzZone{release: denc.Tentacle}}}
			body := "<CreateBucketConfiguration><BucketIndex><Type>" + typ + "</Type></BucketIndex></CreateBucketConfiguration>"
			_, index, err := parseCreateBucketConfiguration(r, []byte(body))
			Expect(err).To(MatchError(op.ErrInvalidArgument), "Type %q", typ)
			Expect(op.AsError(err).Message).To(Equal("Unknown Type in BucketIndex"), "Type %q", typ)
			Expect(index).To(BeFalse(), "Type %q asks for no index", typ)
		},
		Entry("both letters as U+017F", "Indexleſſ"),
		Entry("one letter as U+017F, in upper case otherwise", "INDEXLESſ"),
	)
})
