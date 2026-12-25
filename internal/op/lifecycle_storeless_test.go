package op_test

import (
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("bucket lifecycle ops", func() {
	DescribeTable("is radosgw's op, authorized as its action under its op mask", storeless.Spec,
		func(o op.Op, name string, a policy.Action, mask uint32) {
			Expect(o.Name()).To(Equal(name))
			Expect(o.Action()).To(Equal(a))
			Expect(o.OpMask()).To(Equal(mask))
		},
		Entry("GetBucketLifecycle, rgw_op.h:1635-1650 at v19.2.7", &op.GetBucketLifecycle{}, "get_lifecycle",
			policy.S3GetLifecycleConfiguration, op.OpTypeRead),
		Entry("PutBucketLifecycle, rgw_op.h:1652-1682 at v19.2.7", &op.PutBucketLifecycle{}, "put_lifecycle",
			policy.S3PutLifecycleConfiguration, op.OpTypeWrite),
		Entry("DeleteBucketLifecycle, a write authorized as s3:PutLifecycleConfiguration, rgw_op.h:1684-1695 and rgw_op.cc:5790-5802 at v19.2.7",
			&op.DeleteBucketLifecycle{}, "delete_lifecycle", policy.S3PutLifecycleConfiguration, op.OpTypeWrite),
	)
})

// lcExpireDoc is the body boto3 writes for the first rule of s3-tests'
// test_lifecycle_set alone.
var lcExpireDoc = lcBody(lcExpireRule("rule1", "test1/", 1))

// lcExpireConfig is lcExpireDoc's configuration.
func lcExpireConfig() lifecycle.Configuration {
	return lifecycle.Configuration{Rules: []lifecycle.Rule{{
		ID: "rule1", Prefix: "test1/", Status: "Enabled", Expiration: lifecycle.Expiration{Days: "1"},
	}}}
}

// lcAttr is c as radosgw stores it under user.rgw.lc.
func lcAttr(c lifecycle.Configuration) []byte {
	e := denc.NewEncoder()
	c.Encode(e, denc.Squid)
	return e.Bytes()
}

// lcBody is a PutBucketLifecycleConfiguration body holding rules.
func lcBody(rules ...string) string {
	return `<LifecycleConfiguration xmlns="http://s3.amazonaws.com/doc/2006-03-01/">` + strings.Join(rules, "") + `</LifecycleConfiguration>`
}

// lcExpireRule is a rule ID that expires objects under prefix after days,
// its members in the order botocore 1.43.90 writes them.
func lcExpireRule(id, prefix string, days int) string {
	return `<Rule><Expiration><Days>` + strconv.Itoa(days) + `</Days></Expiration><ID>` + id + `</ID><Prefix>` + prefix +
		`</Prefix><Status>Enabled</Status></Rule>`
}
