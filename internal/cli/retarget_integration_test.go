//go:build integration

package cli_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a signed request moved into an absolute-form target", cephtest.CheckCluster, func() {
	var r *retargetRouter

	BeforeEach(func(ctx SpecContext) {
		env := &op.Env{Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}}
		info := meta.NewUserInfo()
		info.UserID = meta.UserID{ID: "alice"}
		info.AccessKeys = map[string]meta.AccessKey{retargetKey: {ID: retargetKey, Secret: retargetSecret, Active: true}}
		addSite(ctx, env, info)
		r = newRetargetRouter(env)
	})

	// Each target is a format string for the signed query. Every form is
	// sent before the comparison, so a failure shows what served each.
	DescribeTable("is served as the GetObject it was signed for",
		func(ctx SpecContext, host, path, target string) {
			got, want := map[string]served{}, map[string]served{}
			for _, form := range retargetForms {
				query, hdr := signRetargeted(ctx, form, host, path)
				got[form] = r.send(fmt.Sprintf(target, query), host, hdr)
				want[form] = served{"get_obj", "bucket", "key"}
			}
			Expect(got).To(Equal(want))
		},
		Entry("as it was signed", retargetDNSName, "/bucket/key", "/bucket/key?%s"),
		Entry("its path in the query, which net/http reads as no path", retargetDNSName, "/bucket/key", "http://s3.example.com?/bucket/key?%s"),
		Entry("its path in the query after an unsigned usage argument", retargetDNSName, "/bucket/key", "http://s3.example.com?usage&x/bucket/key?%s"),
		Entry("virtual-hosted, its path in the query", "bucket.s3.example.com", "/key", "http://bucket.s3.example.com?x/key?%s"),
		Entry("virtual-hosted, its path in the query after an unsigned policy argument", "bucket.s3.example.com", "/key",
			"http://bucket.s3.example.com?policy&x/key?%s"),
		// An object's sub-resource ahead of the path selects an object op if
		// the arguments are read from anything but the query auth signs.
		Entry("its path in the query after an unsigned acl argument", retargetDNSName, "/bucket/key", "http://s3.example.com?acl&x/bucket/key?%s"),
		Entry("virtual-hosted, its path in the query after an unsigned tagging argument", "bucket.s3.example.com", "/key",
			"http://bucket.s3.example.com?tagging&x/key?%s"),
	)
})
