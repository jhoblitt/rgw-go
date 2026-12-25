package driver_test

import (
	"context"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/radosclientfakes"
)

// testDataPool is the STANDARD data pool of testZone's default-placement,
// and of seedRookZone's for the store "ceph-objectstore".
const testDataPool = "ceph-objectstore.rgw.buckets.data"

// testZone is a zone whose zonegroup's default placement, default-placement,
// keeps its STANDARD data in testDataPool.
func testZone() driver.ZoneForTest {
	return driver.ZoneForTest{
		Params: meta.ZoneParams{PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": {
			StorageClasses: meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: new(meta.ParsePool(testDataPool))}},
		}}},
		ZoneGroup: meta.ZoneGroup{DefaultPlacement: meta.PlacementRule{Name: "default-placement"}},
	}
}

// testReadConfig is the read options at rgw.yaml.in's defaults.
func testReadConfig() driver.ReadConfigForTest {
	return driver.ReadConfigForTest{Chunk: 4 << 20, MaxReq: 4 << 20, Window: 16 << 20}
}

// fakeClusterWith is a counterfeiter cluster that opens every pool as pool.
func fakeClusterWith(pool radosclient.Pool) *radosclientfakes.FakeCluster {
	c := &radosclientfakes.FakeCluster{}
	c.PoolReturns(pool, nil)
	return c
}

// This spec stands on a generated pool, which answers the op as no cluster
// would.
var _ = Describe("StatObject and PrefetchObject", func() {
	const marker = "m1"
	var plain *op.BucketRecord
	BeforeEach(func() {
		plain = &op.BucketRecord{Info: meta.BucketInfo{
			Bucket:        meta.BucketID{Name: "plain", Marker: marker, ID: marker},
			PlacementRule: meta.ParsePlacementRule("default-placement"),
		}}
	})

	It("keeps version zero when the version reply does not decode, as cls_version_read's completion does", func(ctx SpecContext) {
		pool := &radosclientfakes.FakePool{}
		pool.ReadStub = func(_ context.Context, _ string, rop *radosclient.ReadOp, _ radosclient.OpFlags) (uint64, error) {
			for _, step := range rop.Steps() {
				if st, ok := step.(*radosclient.ExecStep); ok {
					st.Result.Set([]byte{0xff}, 0)
				}
			}
			return 7, nil
		}
		s2 := driver.NewStoreForTest(fakeClusterWith(pool), testZone(), testReadConfig())
		st, err := s2.StatObject(ctx, plain, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect([]any{st.Exists, st.Epoch, st.Version}).To(Equal([]any{true, uint64(7), meta.ObjVersion{}}))
	})
})
