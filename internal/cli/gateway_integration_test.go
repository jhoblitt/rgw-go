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
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("NewGateway", cephtest.CheckCluster, func() {
	// A typed operator over a tag key a stored set repeats reads the value added
	// last on Squid
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_iam_policy.cc#L880)
	// and the first on Tentacle
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_iam_policy.cc#L900).
	It("judges a request by the policy rules of the cluster's release", func(ctx SpecContext) {
		store := cephsite.New(ctx, cephsite.Config{})
		alice := meta.UserOwner(meta.UserID{ID: "alice"})
		private, err := acl.Canned(acl.Owner{ID: meta.ParseOwner("alice")}, acl.Owner{ID: meta.ParseOwner("alice")}, "")
		Expect(err).NotTo(HaveOccurred())
		e := denc.NewEncoder()
		private.Encode(e, denc.Squid)
		rec := store.AddBucket("b", alice, func(rec *op.BucketRecord) {
			rec.Attrs[meta.AttrACL] = e.Bytes()
			rec.Attrs["user.rgw.iam-policy"] = []byte(`{"Version": "2012-10-17", "Statement": [{"Effect": "Allow", "Principal": "*",` +
				` "Action": "s3:GetObject", "Resource": "arn:aws:s3:::b/*",` +
				` "Condition": {"NumericEquals": {"s3:ExistingObjectTag/level": "2"}}}]}`)
		})
		for name, levels := range map[string][]string{"both": {"1", "2"}, "two": {"2"}} {
			var set tags.Set
			for _, level := range levels {
				Expect(set.Add("level", level, tags.MaxObjectTags)).To(Succeed())
			}
			tagged := denc.NewEncoder()
			set.Encode(tagged, denc.Squid)
			store.AddObject(rec, meta.ObjKey{Name: name}, "x", op.PutParams{Attrs: map[string][]byte{meta.AttrACL: e.Bytes(), tags.Attr: tagged.Bytes()}})
		}

		gw, err := cli.NewGateway(cephconf.NewOptions(cephlink.Cluster()), store.Store, 4107, op.NopMetrics{})
		Expect(err).NotTo(HaveOccurred())
		get := func(name string) int {
			res := httptest.NewRecorder()
			gw.S3Handler().ServeHTTP(res, httptest.NewRequestWithContext(ctx, http.MethodGet, "/b/"+name, nil))
			return res.Code
		}
		want := map[denc.Release]int{denc.Squid: http.StatusOK, denc.Tentacle: http.StatusForbidden}
		Expect(get("two")).To(Equal(http.StatusOK), "the one value")
		Expect(get("both")).To(Equal(want[cephlink.Release()]), "the value added last")
	})
})
