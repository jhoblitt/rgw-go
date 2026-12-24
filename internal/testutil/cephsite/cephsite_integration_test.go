//go:build integration

package cephsite_test

import (
	"context"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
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
	bucket := func(s *cephsite.Store, name string) *op.BucketRecord {
		GinkgoHelper()
		return s.AddBucket(name, meta.UserOwner(meta.UserID{ID: "alice"}), nil)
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
		s.AddUser(alice())
		Expect(s.GetUserByAccessKey(ctx, "ALICE")).To(HaveField("Info.DisplayName", "Alice"))
		Expect(other.GetUserByAccessKey(ctx, "ALICE")).Error().To(HaveOccurred())

		rec := bucket(s, "b")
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
		s.AddUser(alice())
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

	Describe("that a spec stages before a store opens on it", func() {
		const index, data, cold = "s.rgw.buckets.index", "s.rgw.buckets.data", "s.rgw.cold"
		named := func() cephsite.Config {
			target := meta.NewZonePlacementInfo()
			target.IndexPool = meta.ParsePool(index)
			target.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: new(meta.ParsePool(data))}}
			return cephsite.Config{Params: meta.ZoneParams{
				DomainRoot: meta.ParsePool("s.rgw.meta:root"), GCPool: meta.ParsePool("s.rgw.log:gc"),
				PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": target},
			}}
		}

		It("reads and writes what a gateway stores, by the names the zone gives its pools", func(ctx SpecContext) {
			site := cephsite.Stage(ctx, named())
			Expect(site.Object(meta.RootPool, "", meta.ZoneInfoOID("default"))).NotTo(BeNil())
			s, err := site.Open(ctx, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			rec := bucket(s, "b")
			Expect(site.Object("s.rgw.meta", "root", "b")).NotTo(BeNil(), "the entry point")
			Expect(site.Objects(index, "")).To(HaveLen(int(rec.Info.Layout.Current.Layout.Normal.NumShards)))
			site.ResetCounters()
			Expect(s.PutObject(ctx, rec, meta.ObjKey{Name: "k"}, strings.NewReader("body"), op.PutParams{Size: 4})).Error().NotTo(HaveOccurred())
			head := rec.Info.Bucket.Marker + "_k"
			Expect(string(site.Object(data, "", head).Data)).To(Equal("body"))
			Expect(site.Writes(data, "", head)).To(Equal(1))
			Expect(site.PoolID(data)).NotTo(Equal(site.PoolID(index)))
			site.Edit(data, "", head, func(o *cephstate.Object) { o.Xattrs[meta.AttrETag] = []byte("edited") })
			Expect(s.StatObject(ctx, rec, meta.ObjKey{Name: "k"})).To(HaveField("Attrs", HaveKeyWithValue(meta.AttrETag, []byte("edited"))))
		})

		It("opens more than one gateway, each with options and a clock of its own", func(ctx SpecContext) {
			at := time.Date(2026, 12, 23, 1, 2, 3, 0, time.UTC)
			cfg := named()
			cfg.Now = func() time.Time { return at }
			cfg.Options = map[string]string{"rgw_zone_id": "none"}
			site := cephsite.Stage(ctx, cfg)
			Expect(site.Open(ctx, nil, driver.Options{})).Error().To(HaveOccurred(), "the site's own option names no zone")
			options := map[string]string{"rgw_zone_id": "default"}
			s, err := site.Open(ctx, options, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			later, err := site.Open(ctx, options, driver.Options{Now: func() time.Time { return at.Add(time.Hour) }})
			Expect(err).NotTo(HaveOccurred())
			rec := bucket(s, "b")
			Expect(rec.Info.CreationTime.Time).To(BeTemporally("==", at))
			seen, err := later.GetBucket(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
			Expect(later.PutObject(ctx, seen, meta.ObjKey{Name: "k"}, strings.NewReader("body"), op.PutParams{Size: 4})).Error().NotTo(HaveOccurred())
			Expect(s.StatObject(ctx, rec, meta.ObjKey{Name: "k"})).To(HaveField("Mtime", BeTemporally("==", at.Add(time.Hour))))
		})

		It("shows the zone's own names to a spec that edits it, and gives a pool it adds a namespace", func(ctx SpecContext) {
			site := cephsite.Stage(ctx, named())
			site.EditZone("", func(p *meta.ZoneParams) {
				Expect(p.GCPool).To(Equal(meta.ParsePool("s.rgw.log:gc")))
				target := p.PlacementPools["default-placement"]
				Expect(target.IndexPool).To(Equal(meta.ParsePool(index)))
				Expect(*target.StorageClasses[meta.StorageClassStandard].DataPool).To(Equal(meta.ParsePool(data)))
				target.StorageClasses["COLD"] = meta.ZoneStorageClass{DataPool: new(meta.ParsePool(cold))}
			})
			s, err := site.Open(ctx, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			at := *s.ZoneParams().PlacementPools["default-placement"].StorageClasses["COLD"].DataPool
			Expect(at).To(Equal(site.Place(cold, "")))
			Expect(at.Name).To(Equal(cephtest.RunDataPool()))
		})

		DescribeTable("starts empty for a spec that writes the root objects itself, under ids of its own", func(ctx SpecContext, ofSite, ofStore map[string]string) {
			site := cephsite.Empty(ctx, cephsite.Config{Options: ofSite})
			Expect(site.Objects(meta.RootPool, "")).To(BeEmpty())
			p := named().Params
			p.ID, p.Name = "z", "z"
			site.PutZone(p)
			zone := meta.NewZone()
			zone.ID, zone.Name = "z", "z"
			site.Apply(meta.RootPool, "", meta.ZoneGroupInfoOID("zg"), func(w *radosclient.WriteOp, r denc.Release) {
				e := denc.NewEncoder()
				meta.ZoneGroup{
					ID: "zg", Name: "zg", IsMaster: true, MasterZone: "z", Zones: map[string]meta.Zone{"z": zone},
					DefaultPlacement: meta.PlacementRule{Name: "default-placement"},
				}.Encode(e, r)
				w.WriteFull(e.Bytes())
			})
			s, err := site.Open(ctx, ofStore, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			Expect(s.ZoneParams().DomainRoot).To(Equal(site.Place("s.rgw.meta", "root")))
			Expect(s.ZoneGroup().ID).To(Equal("zg"))
		},
			Entry("the site's options name", map[string]string{"rgw_zone_id": "z", "rgw_zonegroup_id": "zg"}, nil),
			Entry("the store's options name", nil, map[string]string{"rgw_zone_id": "z", "rgw_zonegroup_id": "zg"}),
		)

		It("fails a spec that changes the zone when no gateway opens after that", func(ctx SpecContext) {
			site := cephsite.Stage(ctx, named())
			Expect(site.Open(ctx, nil, driver.Options{})).Error().NotTo(HaveOccurred())
			site.CheckRead()
			site.EditZone("", func(p *meta.ZoneParams) { p.GCPool = meta.ParsePool(cold) })
			Expect(InterceptGomegaFailure(site.CheckRead)).To(MatchError(ContainSubstring("no gateway opened on the site after that")))
			Expect(site.Args()).NotTo(BeEmpty(), "what a gateway of another process opens it with")
			site.CheckRead()
			p := named().Params
			p.ID, p.Name = "z", "z"
			site.PutZone(p)
			Expect(InterceptGomegaFailure(site.CheckRead)).To(HaveOccurred())
			Expect(site.Open(ctx, nil, driver.Options{})).Error().NotTo(HaveOccurred())
			site.CheckRead()
		})

		It("knows the pools it has, those a store keeps beside them and those a spec adds, and no other", func(ctx SpecContext) {
			site := cephsite.Stage(ctx, named())
			s, err := site.Open(ctx, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			s.AddUser(alice())
			for what, use := range map[string]func(){
				"a reader":    func() { site.Objects("s.rgw.bucket.index", "") },
				"a namespace": func() { site.Objects("s.rgw.meta", "roots") },
				"a counter":   func() { site.Writes("s.rgw.bucket.index", "", "o") },
				"a function":  func() { site.BeforeWrite("s.rgw.bucket.index", "", "o", func(*cephstate.Object) {}) },
				"a pick":      func() { site.At("s.rgw.bucket.index", "", "o") },
			} {
				Expect(InterceptGomegaFailure(use)).To(MatchError(And(ContainSubstring("the site has no pool s.rgw."), ContainSubstring("s.rgw.buckets.index"))), what)
			}
			keys := s.ZoneParams().UserKeysPool
			holders := site.Place(keys.Name, keys.NS+radosclient.KeyHolderNSSuffix)
			Expect(objects(ctx, holders)).To(ConsistOf("ALICE"), "by where the pool is")
			Expect(site.Place("s.rgw.meta", "root"+radosclient.BucketClaimNSSuffix)).
				To(Equal(meta.Pool{Name: s.ZoneParams().DomainRoot.Name, NS: s.ZoneParams().DomainRoot.NS + radosclient.BucketClaimNSSuffix}), "by the zone's name")

			at := site.AddPool("explicit", "")
			Expect(at.Name).To(Equal(cephtest.RunDataPool()))
			site.Put("explicit", "", "o", []byte("a"))
			Expect(objects(ctx, at)).To(ConsistOf("o"))
		})

		It("has in the run's own pools its own namespaces, and those it is given by name", func(ctx SpecContext) {
			site, other := cephsite.Stage(ctx, named()), cephsite.Stage(ctx, named())
			theirs := other.Place("s.rgw.meta", "root")
			for _, at := range []meta.Pool{{Name: cephtest.RunPool()}, {Name: cephtest.RunPool(), NS: "root"}, {Name: cephtest.RunDataPool(), NS: "root"}, theirs} {
				for what, use := range map[string]func(){
					"a reader":  func() { site.Object(at.Name, at.NS, "o") },
					"a writer":  func() { site.Put(at.Name, at.NS, "o", nil) },
					"a counter": func() { site.Writes(at.Name, at.NS, "o") },
					"a pick":    func() { site.At(at.Name, at.NS, "o") },
				} {
					Expect(InterceptGomegaFailure(use)).To(MatchError(ContainSubstring("the site has no pool "+at.String())), what)
				}
			}
			Expect(InterceptGomegaFailure(func() { site.AddPool(cephtest.RunPool(), "") })).To(MatchError(ContainSubstring("every spec of the run shares")))
			Expect(site.AddPool(theirs.Name, theirs.NS)).To(Equal(theirs))
			other.Put(theirs.Name, theirs.NS, "o", []byte("a"))
			Expect(site.Object(theirs.Name, theirs.NS, "o")).NotTo(BeNil())
		})

		It("shares no pool of its zone's with another site, whichever release stored the zone", func(ctx SpecContext) {
			pools := func() (all []meta.Pool) {
				s, err := cephsite.Stage(ctx, cephsite.Config{}).Open(ctx, nil, driver.Options{})
				Expect(err).NotTo(HaveOccurred())
				p := s.ZoneParams()
				for _, v := range reflect.ValueOf(p).Fields() {
					if pool, ok := reflect.TypeAssert[meta.Pool](v); ok && pool.Name == cephtest.RunPool() {
						all = append(all, pool)
					}
				}
				Expect(all).To(ContainElements(p.RestorePool, p.DedupPool, p.BucketLoggingPool))
				return all
			}
			one := pools()
			for _, at := range pools() {
				Expect(one).NotTo(ContainElement(at))
			}
		})

		It("leaves a zone the pool that the cluster lacks, which its gateway then does not find", func(ctx SpecContext) {
			site := cephsite.Stage(ctx, named())
			site.EditZone("", func(p *meta.ZoneParams) { p.GCPool = cephsite.NoPool })
			Expect(site.Open(ctx, nil, driver.Options{})).Error().To(MatchError(radosclient.ErrNotFound))
		})
	})

	It("fails a spec whose config it cannot follow", func(ctx SpecContext) {
		for want, cfg := range map[string]cephsite.Config{
			"the option rgw_max_listing_result": {Options: map[string]string{"rgw_max_listing_result": "1"}},
			"Realm has no ID":                   {Realm: meta.Realm{Name: "realm"}},
			"Period needs an ID and a Realm":    {Period: meta.Period{ID: "p1"}},
		} {
			Expect(InterceptGomegaFailure(func() { cephsite.Empty(ctx, cfg) })).To(MatchError(ContainSubstring(want)))
		}
		Expect(InterceptGomegaFailure(func() {
			cephsite.Empty(ctx, cephsite.Config{Realm: meta.Realm{ID: "r"}, Period: meta.Period{Epoch: 1}})
		})).To(MatchError(ContainSubstring("Period needs an ID")))
		for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
			err := InterceptGomegaFailure(func() { cephsite.Empty(ctx, cephsite.Config{Release: &r}) })
			if r == cephlink.Release() {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(ContainSubstring("the label cephtest.On gives it")))
			}
		}
		site := cephsite.Stage(ctx, cephsite.Config{})
		Expect(InterceptGomegaFailure(func() {
			_, _ = site.Open(ctx, map[string]string{"rgw_max_listing_result": "1"}, driver.Options{}) //nolint:errcheck // it does not come to that
		})).To(MatchError(ContainSubstring("the option rgw_max_listing_result")))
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

// A put's last write follows its answer, and opens its pool again when the
// store was closed meanwhile.
var _ = Describe("the end of a spec", cephtest.CheckCluster, func() {
	It("leaves nothing on the cluster and refuses what a store or a gateway sends after it", func(ctx SpecContext) {
		var (
			s     *cephsite.Store
			g     *cephsite.Gateway
			rec   *op.BucketRecord
			owner meta.Owner
			at    []meta.Pool
		)
		put := func(ctx context.Context, to *cephsite.Store) error {
			_, err := to.PutObject(ctx, rec, meta.ObjKey{Name: "late"}, strings.NewReader("late"), op.PutParams{Size: 4})
			return err
		}
		// A cleanup runs after those of all that came after it.
		DeferCleanup(func(ctx SpecContext) {
			for _, store := range []*cephsite.Store{s, g.Store} {
				Expect(put(ctx, store)).To(MatchError(radosclient.ErrClosed))
			}
			for _, pool := range at {
				Expect(objects(ctx, pool)).To(BeEmpty(), pool.String())
			}
		})
		owner = meta.UserOwner(meta.UserID{ID: "alice"})
		s = cephsite.New(ctx, cephsite.Config{})
		g = s.Site.Gateway(ctx, nil, driver.Options{})
		rec = s.AddBucket("b", owner, nil)
		s.AddObject(rec, meta.ObjKey{Name: "k"}, "data", op.PutParams{})
		Expect(s.Close()).To(Succeed())
		Expect(put(ctx, s)).To(Succeed(), "a closed store opens its pools again")

		place := func(pool, ns, _ string) meta.Pool { return s.Site.Place(pool, ns) }
		at = []meta.Pool{
			place(s.User(*owner.User)), place(s.EntryPoint(rec.Info.Bucket)),
			place(s.Shard(rec, "k")), place(s.Head(rec, meta.ObjKey{Name: "k"})),
		}
		for _, pool := range at {
			Expect(objects(ctx, pool)).NotTo(BeEmpty(), pool.String())
		}
	})

	It("empties a namespace that no zone names and a gateway alone opened", func(ctx SpecContext) {
		var holders meta.Pool
		DeferCleanup(func(ctx SpecContext) { Expect(objects(ctx, holders)).To(BeEmpty()) })
		g := cephsite.Stage(ctx, cephsite.Config{}).Gateway(ctx, nil, driver.Options{})
		g.AddUser(alice())
		keys := g.ZoneParams().UserKeysPool
		holders = meta.Pool{Name: keys.Name, NS: keys.NS + radosclient.KeyHolderNSSuffix}
		Expect(objects(ctx, holders)).To(ConsistOf("ALICE"))
	})

	It("comes sooner for a site whose life is not the spec's, though many live at once", func(ctx SpecContext) {
		var wg sync.WaitGroup
		for i := range 4 {
			wg.Go(func() {
				defer GinkgoRecover()
				for range 2 {
					var ends []func()
					s := cephsite.New(ctx, cephsite.Config{Cleanup: func(fn func()) { ends = append(ends, fn) }})
					g := s.Site.Gateway(ctx, nil, driver.Options{})
					g.Tap.On().Before(func(context.Context, cephtap.Op) {}).Send()
					g.AddUser(alice())
					at := s.Site.Place(meta.RootPool, "")
					Expect(objects(ctx, at)).NotTo(BeEmpty())
					for _, end := range slices.Backward(ends) {
						end()
					}
					Expect(objects(ctx, at)).To(BeEmpty(), "site %d", i)
					Expect(g.GetUser(ctx, meta.UserID{ID: "alice"})).Error().To(HaveOccurred(), "its connection is closed")
				}
			})
		}
		wg.Wait()
	})
})

// objects lists the objects of pool.
func objects(ctx context.Context, pool meta.Pool) []string {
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
