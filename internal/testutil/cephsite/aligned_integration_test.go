//go:build integration

package cephsite_test

import (
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var _ = Describe("a site with a data pool that has an alignment", cephtest.CheckCluster, func() {
	const mib = 1 << 20
	params := func(data string) meta.ZoneParams {
		return meta.ZoneParams{PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": {
			IndexPool: meta.Pool{Name: "index"}, DataExtraPool: meta.Pool{Name: "extra"}, InlineData: true,
			StorageClasses: meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: &meta.Pool{Name: data}}},
		}}}
	}

	It("has the pool's alignment cut an object, whose data goes with the spec", func(ctx SpecContext) {
		var life []func()
		s := cephsite.New(ctx, cephsite.Config{
			Params: params("data"), Alignments: map[string]uint64{"data": 3 * mib}, Cleanup: func(fn func()) { life = append(life, fn) },
		})
		rec, k := s.AddBucket("b", meta.UserOwner(meta.UserID{ID: "alice"}), nil), meta.ObjKey{Name: "k"}
		at := s.Site.Place("data", "")
		Expect(at.Name).To(Equal(checkrun.AlignedPool(3 * mib)))
		Expect(at.NS).To(HavePrefix(cephtest.Run() + "."))

		body := strings.Repeat("0123456789abcdef", 7*mib/16)
		st := s.AddObject(rec, k, body, op.PutParams{})
		Expect(s.Site.Object(s.Head(rec, k)).Data).To(HaveLen(3*mib), "4 MiB, rounded down to the alignment")
		var b strings.Builder
		Expect(s.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &b)).To(Succeed())
		Expect(b.String()).To(Equal(body))

		pool, err := cephlink.Cluster().Pool(ctx, at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		stored := func() (n int) {
			GinkgoHelper()
			Expect(pool.ListObjects(ctx, func(string, string) error { n++; return nil })).To(Succeed())
			return n
		}
		Expect(stored()).To(BeNumerically(">", 1))
		for _, end := range slices.Backward(life) {
			end()
		}
		Expect(stored()).To(BeZero())
	})

	It("keeps it when the zone is edited", func(ctx SpecContext) {
		s := cephsite.New(ctx, cephsite.Config{Params: params("data"), Alignments: map[string]uint64{"data": 8 * mib}})
		at := s.Site.Place("data", "")
		s.Site.EditZone("", func(p *meta.ZoneParams) {
			Expect(p.PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard].DataPool).To(HaveValue(Equal(meta.Pool{Name: "data"})))
			p.SystemKey = meta.AccessKey{ID: "SYSTEM", Secret: "secret"}
		})
		again, err := s.Site.Open(ctx, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		Expect(again.ZoneParams().PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard].DataPool).To(HaveValue(Equal(at)))
	})

	It("fails the spec for an alignment no pool has, and for a pool the site does not have", func(ctx SpecContext) {
		Expect(InterceptGomegaFailure(func() {
			cephsite.New(ctx, cephsite.Config{Alignments: map[string]uint64{"data": 5 * mib}})
		})).To(MatchError(ContainSubstring("no pool has the alignment the Config's Alignments give data")))
		Expect(InterceptGomegaFailure(func() {
			cephsite.New(ctx, cephsite.Config{Params: params("data"), Alignments: map[string]uint64{"date": 3 * mib}})
		})).To(MatchError(ContainSubstring("a pool the site does not have")))
	})
})
