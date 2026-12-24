//go:build integration

package cli_test

import (
	"net/http"
	"net/http/httptest"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cli"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("NewGateway", cephtest.CheckCluster, func() {
	// A StringNotEquals of two values holds on Squid when one of them differs
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L890-L892 at v19.2.7),
	// and on Tentacle when both do
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L910-L912 at v20.2.4).
	It("judges a request by the policy rules of the cluster's release", func(ctx SpecContext) {
		store := cephsite.New(ctx, cephsite.Config{})
		alice := meta.UserOwner(meta.UserID{ID: "alice"})
		private, err := acl.Canned(acl.Owner{ID: "alice"}, acl.Owner{ID: "alice"}, "")
		Expect(err).NotTo(HaveOccurred())
		e := denc.NewEncoder()
		private.Encode(e, denc.Squid)
		rec := store.AddBucket("b", alice, func(rec *op.BucketRecord) {
			rec.Attrs[meta.AttrACL] = e.Bytes()
			rec.Attrs["user.rgw.iam-policy"] = []byte(`{"Version": "2012-10-17", "Statement": [{"Effect": "Allow", "Principal": "*",` +
				` "Action": "s3:GetObject", "Resource": "arn:aws:s3:::b/*",` +
				` "Condition": {"StringNotEquals": {"aws:UserAgent": ["one", "two"]}}}]}`)
		})
		store.AddObject(rec, meta.ObjKey{Name: "k"}, "x", op.PutParams{Attrs: map[string][]byte{meta.AttrACL: e.Bytes()}})

		gw, err := cli.NewGateway(cephconf.NewOptions(cephlink.Cluster()), store.Store, 4107, op.NopMetrics{})
		Expect(err).NotTo(HaveOccurred())
		get := func(agent string) int {
			req := httptest.NewRequestWithContext(ctx, http.MethodGet, "/b/k", nil)
			req.Header.Set("User-Agent", agent)
			res := httptest.NewRecorder()
			gw.S3Handler().ServeHTTP(res, req)
			return res.Code
		}
		ofOne := map[denc.Release]int{denc.Squid: http.StatusOK, denc.Tentacle: http.StatusForbidden}
		Expect(get("three")).To(Equal(http.StatusOK), "neither value")
		Expect(get("one")).To(Equal(ofOne[cephlink.Release()]), "one of the values")
	})
})
