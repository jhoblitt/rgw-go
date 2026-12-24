package s3_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/s3"
)

// The specs of this file need no store, unlike the rest of their subjects',
// which need a cluster's.

var _ = Describe("bucket versioning routes", func() {
	It("binds both routes in every handler", func() {
		h := newHandler(nil, s3.AnonymousOnly{}, s3.Config{})
		Expect(s3.BoundRoutesForTest(h)).To(ContainElements("bucket/get_bucket_versioning", "bucket/set_bucket_versioning"))
	})
})
