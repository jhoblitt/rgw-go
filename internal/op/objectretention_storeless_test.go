package op_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// retentionBytes is the retention as RGWObjectRetention::encode writes it.
func retentionBytes(mode string, until time.Time) []byte {
	e := denc.NewEncoder()
	meta.ObjectRetention{Mode: mode, RetainUntil: until}.Encode(e, denc.Squid)
	return e.Bytes()
}

// legalHoldBytes is the legal hold as RGWObjectLegalHold::encode writes it.
func legalHoldBytes(status string) []byte {
	e := denc.NewEncoder()
	meta.ObjectLegalHold{Status: status}.Encode(e, denc.Squid)
	return e.Bytes()
}

// day is midnight UTC of the day in 2030, for retain-until dates.
func day(d int) time.Time { return time.Date(2030, 1, d, 0, 0, 0, 0, time.UTC) }

var _ = Describe("object retention and legal hold ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("PutObjectRetention, rgw_op.h:2465-2481 at v19.2.7", &op.PutObjectRetention{}, "put_obj_retention",
			policy.S3PutObjectRetention, op.OpTypeWrite),
		Entry("GetObjectRetention, rgw_op.h:2483-2494 at v19.2.7", &op.GetObjectRetention{}, "get_obj_retention",
			policy.S3GetObjectRetention, op.OpTypeRead),
		Entry("PutObjectLegalHold, rgw_op.h:2496-2509 at v19.2.7", &op.PutObjectLegalHold{}, "put_obj_legal_hold",
			policy.S3PutObjectLegalHold, op.OpTypeWrite),
		Entry("GetObjectLegalHold, rgw_op.h:2511-2522 at v19.2.7", &op.GetObjectLegalHold{}, "get_obj_legal_hold",
			policy.S3GetObjectLegalHold, op.OpTypeRead),
	)

	DescribeTable("BypassGovernanceHeader reads x-amz-bypass-governance-retention url-decoded and \"true\" in any case, rgw_rest_s3.cc:4523-4527 at v19.2.7", storeless.Spec,
		func(v string, want bool) { Expect(op.BypassGovernanceHeader(v)).To(Equal(want)) },
		Entry("true", "true", true),
		Entry("TRUE, iequals", "TRUE", true),
		Entry("%74rue, url_decode first", "%74rue", true),
		Entry("yes, which is not true", "yes", false),
		Entry("an absent header, read as empty", "", false),
		Entry("true with a space after it, which nothing trims", "true ", false),
		Entry("true with an encoded NUL after it, which iequals compares", "true%00", false),
		Entry("a bad escape, which url_decode empties", "%zztrue", false),
	)
})
