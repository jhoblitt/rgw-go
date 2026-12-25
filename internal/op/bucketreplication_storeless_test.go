package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/policy"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("GetBucketReplication", storeless.Spec, func() {
	It("is radosgw's op", func() {
		o := &op.GetBucketReplication{}
		Expect(o.Name()).To(Equal("get_bucket_replication"), "rgw_op.h:591 at v19.2.7")
		Expect(o.Action()).To(Equal(policy.S3GetReplicationConfiguration), "rgw_op.cc:1251 at v19.2.7")
		Expect(o.OpMask()).To(Equal(op.OpTypeRead), "rgw_op.h:592 at v19.2.7")
	})
	It("answers with an error that is no row of radosgw's table", func() {
		Expect(op.Errors()).NotTo(ContainElement(op.ErrNoSuchReplication))
	})
})
