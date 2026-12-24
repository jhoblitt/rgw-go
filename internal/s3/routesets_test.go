//go:build integration

package s3_test

import (
	"context"
	"net/http"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("route sets", cephtest.CheckCluster, func() {
	var (
		store *cephsite.Store
		calls []string
	)
	BeforeEach(func(ctx SpecContext) {
		store, calls = newStore(ctx, storeConfig{Release: cephlink.Release()}), nil
	})
	route := func(name string) s3.HandlerFunc {
		return func(_ context.Context, w http.ResponseWriter, _ *op.Request) error {
			calls = append(calls, name)
			w.WriteHeader(http.StatusOK)
			return nil
		}
	}
	build := func(u s3.UnitHandlersForTest) *s3.Handler {
		return s3.NewHandlerWithForTest(testEnv(store), s3.AnonymousOnly{}, testConfig(s3.Config{}), u)
	}
	get := func(h *s3.Handler, target string) int {
		return serveReq(h, http.MethodGet, target, nil).Code
	}

	It("binds each set's entries to that set's scope, so bucket and object get_acls reach different handlers", func() {
		h := build(s3.UnitHandlersForTest{Sets: []s3.RouteSetForTest{
			{Scope: op.ScopeBucket, Handlers: map[string]s3.HandlerFunc{
				"get_bucket_versioning": route("versioning"),
				"get_acls":              route("bucket acl"),
			}},
			{Scope: op.ScopeObject, Handlers: map[string]s3.HandlerFunc{"get_acls": route("object acl")}},
		}})
		Expect(get(h, "/plain?versioning")).To(Equal(http.StatusOK))
		Expect(get(h, "/plain?acl")).To(Equal(http.StatusOK))
		Expect(get(h, "/plain/k?acl")).To(Equal(http.StatusOK))
		Expect(calls).To(Equal([]string{"versioning", "bucket acl", "object acl"}))
		Expect(s3.BoundRoutesForTest(h)).To(Equal([]string{"bucket/get_acls", "bucket/get_bucket_versioning", "object/get_acls"}))
	})
	It("binds a set beside the units' maps, each route reaching its own handler", func() {
		h := build(s3.UnitHandlersForTest{
			Bucket: map[string]s3.HandlerFunc{"get_bucket_tags": route("unit")},
			Sets: []s3.RouteSetForTest{
				{Scope: op.ScopeBucket, Handlers: map[string]s3.HandlerFunc{"get_cors": route("set")}},
			},
		})
		Expect(get(h, "/plain?tagging")).To(Equal(http.StatusOK))
		Expect(get(h, "/plain?cors")).To(Equal(http.StatusOK))
		Expect(calls).To(Equal([]string{"unit", "set"}))
	})
})
