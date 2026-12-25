package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/op"
)

var _ = Describe("ListObjects with versions", func() {
	Describe("over a run of delete markers and noncurrent versions", func() {
		// The class answers so once it has read an entry past the start key,
		// which the marker then names, so no cluster gives either marker
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L591 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L641 at v20.2.4).
		// The listing returns retryAfter's error as it is.
		DescribeTable("fails a listing whose shard answers advance-and-retry with no marker past its start",
			func(start, marker string) {
				_, err := driver.RetryAfterForTest(".dir.shard", rgwcls.ObjKey{Name: start}, rgwcls.ObjKey{Name: marker})
				Expect(err).To(MatchError(op.ErrUnknown))
				Expect(err).To(MatchError(ContainSubstring("index shard .dir.shard answered advance-and-retry with no marker past %q", start)))
			},
			Entry("an empty marker", "", ""),
			// ListReader lists such a shard again from its start key without
			// end
			// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L954-L956 at v20.2.4).
			Entry("the start key again", "d05", "d05"),
		)

		DescribeTable("lists a shard that answers advance-and-retry again past the marker of its reply",
			func(marker, next rgwcls.ObjKey) {
				got, err := driver.RetryAfterForTest(".dir.shard", rgwcls.ObjKey{Name: "d05"}, marker)
				Expect(err).NotTo(HaveOccurred())
				Expect(got).To(Equal(next))
			},
			Entry("one that names an entry", rgwcls.ObjKey{Name: "d06", Instance: "v1"}, rgwcls.ObjKey{Name: "d06", Instance: "v1"}),
			Entry("one past a name's versions", rgwcls.ObjKey{Name: "d06\x01"}, rgwcls.ObjKey{Name: "d06\x00w"}),
		)
	})
})
