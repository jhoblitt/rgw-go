//go:build integration

package cephsite_test

import (
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// alice is a user with one key.
func alice() meta.UserInfo {
	info := meta.NewUserInfo()
	info.UserID, info.DisplayName = meta.UserID{ID: "alice"}, "Alice"
	info.AccessKeys = map[string]meta.AccessKey{"ALICE": {ID: "ALICE", Secret: "secret", Active: true}}
	return info
}

var _ = Describe("a site of a spec's own", cephtest.CheckCluster, func() {
	bucket := func(ctx SpecContext, s *cephsite.Store, name string) *op.BucketRecord {
		GinkgoHelper()
		zg := s.ZoneGroup()
		rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: meta.UserOwner(meta.UserID{ID: "alice"}), Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		return rec
	}

	It("serves a zone named default from the run's pools alone, each pool a namespace", func(ctx SpecContext) {
		s := cephsite.New(ctx, cephsite.Config{})
		p := s.ZoneParams()
		Expect(p.Name).To(Equal("default"))
		Expect(s.ZoneGroup().Name).To(Equal("default"))
		target := p.PlacementPools["default-placement"]
		data := target.StorageClasses[meta.StorageClassStandard].DataPool
		Expect(data).NotTo(BeNil())
		Expect(data.Name).To(Equal(cephtest.RunDataPool()))
		seen := map[string]bool{data.NS: true}
		for _, pool := range []meta.Pool{
			target.IndexPool, target.DataExtraPool, p.DomainRoot, p.ControlPool, p.GCPool, p.LCPool, p.LogPool,
			p.UserUIDPool, p.UserKeysPool, p.UserEmailPool, p.UsageLogPool, p.AccountPool, p.OTPPool,
		} {
			Expect(pool.Name).To(Equal(cephtest.RunPool()))
			Expect(seen).NotTo(HaveKey(pool.NS), "two pools of the zone in one namespace")
			seen[pool.NS] = true
		}
	})

	It("stores users, buckets and objects no other site sees", func(ctx SpecContext) {
		s, other := cephsite.New(ctx, cephsite.Config{}), cephsite.New(ctx, cephsite.Config{})
		s.AddUser(ctx, alice())
		Expect(s.GetUserByAccessKey(ctx, "ALICE")).To(HaveField("Info.DisplayName", "Alice"))
		Expect(other.GetUserByAccessKey(ctx, "ALICE")).Error().To(HaveOccurred())

		rec := bucket(ctx, s, "b")
		Expect(other.GetBucket(ctx, "", "b")).Error().To(HaveOccurred())
		body := strings.Repeat("x", 5<<20)
		Expect(s.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader(body), op.PutParams{Size: int64(len(body))})).
			Error().NotTo(HaveOccurred())
		st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k"})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Size).To(BeEquivalentTo(len(body)))
		Expect(objects(ctx, *s.ZoneParams().PlacementPools["default-placement"].StorageClasses[meta.StorageClassStandard].DataPool)).
			To(HaveLen(2), "a head and a tail, in the data pool")
	})

	It("keeps a config's names, and a pool a zone names apart from the rest", func(ctx SpecContext) {
		s := cephsite.New(ctx, cephsite.Config{
			ZoneGroup: meta.ZoneGroup{Name: "zg", APIName: "api"},
			Params:    meta.ZoneParams{Name: "z1", GCPool: meta.Pool{Name: "logs", NS: "gc"}, LCPool: meta.Pool{Name: "logs", NS: "lc"}},
			Realm:     meta.Realm{ID: "r1", Name: "realm"},
			Period:    meta.Period{ID: "p1", Epoch: 1},
			Options:   map[string]string{"rgw_max_listing_results": "7"},
		})
		p := s.ZoneParams()
		Expect(p.Name).To(Equal("z1"))
		Expect(s.ZoneGroup().APIName).To(Equal("api"))
		Expect(p.GCPool.NS).To(HaveSuffix(".logs/gc"))
		Expect(p.LCPool.NS).To(HaveSuffix(".logs/lc"))
		Expect(s.GetRealm(ctx, "r1", "")).To(HaveField("CurrentPeriod", "p1"))
	})

	It("opens again from its options on a connection of its own, as a gateway's command line gives them", func(ctx SpecContext) {
		s := cephsite.New(ctx, cephsite.Config{})
		s.AddUser(ctx, alice())
		cfg := cephlink.Config()
		cfg.Args = s.Args()
		c, err := goceph.Connect(ctx, cfg)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		again, err := driver.Open(ctx, c, cephconf.NewOptions(c), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(again.Close)
		Expect(again.GetUserByAccessKey(ctx, "ALICE")).To(HaveField("Info.UserID.ID", "alice"))
	})

	It("cannot write outside the run's pools", func(ctx SpecContext) {
		pool, err := cephlink.Cluster().Pool(ctx, cephtest.TestPool, cephtest.Namespace())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(pool.Close)
		w := radosclient.NewWriteOp()
		w.Create(false)
		Expect(pool.Write(ctx, "stray", w, radosclient.OpFlagNone)).Error().To(MatchError(radosclient.ErrPermission))
	})
})

// objects lists the objects of pool.
func objects(ctx SpecContext, pool meta.Pool) []string {
	GinkgoHelper()
	p, err := cephlink.Cluster().Pool(ctx, pool.Name, pool.NS)
	Expect(err).NotTo(HaveOccurred())
	defer func() { Expect(p.Close()).To(Succeed()) }()
	var oids []string
	Expect(p.ListObjects(ctx, func(oid, _ string) error {
		oids = append(oids, oid)
		return nil
	})).To(Succeed())
	return oids
}
