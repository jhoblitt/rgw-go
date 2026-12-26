package s3

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

var _ = Describe("parseCreateBucketConfiguration", func() {
	const config = "<CreateBucketConfiguration>"
	parse := func(rel denc.Release, body string) (string, *op.RequestedIndex, error) {
		return parseCreateBucketConfiguration(&op.Request{Env: &op.Env{Zone: fuzzZone{release: rel}}}, []byte(body))
	}
	both := func() []denc.Release { return []denc.Release{denc.Squid, denc.Tentacle} }

	DescribeTable("reads the LocationConstraint, which may be absent, on both releases",
		func(body, want string) {
			for _, rel := range both() {
				lc, index, err := parse(rel, body)
				Expect(err).NotTo(HaveOccurred(), rel.String())
				Expect(lc).To(Equal(want), rel.String())
				Expect(index).To(BeNil(), rel.String())
			}
		},
		Entry("absent", config+"</CreateBucketConfiguration>", ""),
		Entry("absent, the root closed at once", `<CreateBucketConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/"/>`, ""),
		Entry("absent beside an element of AWS's", config+"<Location><Name>use1-az4</Name></Location></CreateBucketConfiguration>", ""),
		Entry("empty", config+"<LocationConstraint/></CreateBucketConfiguration>", ""),
		Entry("given", config+"<LocationConstraint>west</LocationConstraint></CreateBucketConfiguration>", "west"),
	)
	DescribeTable("refuses another document on both releases",
		func(body, message string) {
			for _, rel := range both() {
				_, _, err := parse(rel, body)
				Expect(err).To(MatchError(op.ErrInvalidArgument), rel.String())
				Expect(op.AsError(err).Message).To(Equal(message), rel.String())
			}
		},
		Entry("of another root", "<Other><LocationConstraint>west</LocationConstraint></Other>", "Missing required element CreateBucketConfiguration"),
		Entry("that holds the configuration in another", "<Other>"+config+"</CreateBucketConfiguration></Other>", "Missing required element CreateBucketConfiguration"),
		Entry("that does not parse", config, ""),
	)
	DescribeTable("reads a BucketIndex on Tentacle alone, as radosgw does",
		func(inner string, want op.RequestedIndex) {
			body := config + "<BucketIndex>" + inner + "</BucketIndex></CreateBucketConfiguration>"
			_, index, err := parse(denc.Tentacle, body)
			Expect(err).NotTo(HaveOccurred())
			Expect(index).To(HaveValue(Equal(want)))
			_, index, err = parse(denc.Squid, body)
			Expect(err).NotTo(HaveOccurred())
			Expect(index).To(BeNil())
		},
		Entry("a normal index", "<Type>Normal</Type>", op.RequestedIndex{Type: meta.IndexNormal}),
		Entry("a normal index of 7 shards", "<Type>normal</Type><NumShards>7</NumShards>", op.RequestedIndex{Type: meta.IndexNormal, Shards: 7}),
		Entry("an indexless one", "<Type>INDEXLESS</Type>", op.RequestedIndex{Type: meta.IndexIndexless}),
	)
})
