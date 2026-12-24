// Package cephsite gives a spec of make check-cluster a radosgw site of its
// own: a driver.Store on the run's cluster, serving a zone whose every pool is
// a namespace that nothing else uses. It stands in for nothing. Whatever the
// store answers, Ceph answered it.
package cephsite

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// Config describes a site. The zero Config is a zone named "default" in a
// master zonegroup named "default" whose one placement target is
// "default-placement". New fills in what a Config that sets part of that
// leaves out: an ID is its name, and the zone parameters name the zone.
type Config struct {
	Zone      meta.Zone
	ZoneGroup meta.ZoneGroup
	// Params are the zone's parameters. Each pool they name, and each they
	// leave out, becomes a namespace of the site's: two names stay two
	// namespaces, and the store's ZoneParams say which.
	Params meta.ZoneParams
	Realm  meta.Realm
	Period meta.Period
	// Options are Ceph options over the cluster's own, by name.
	Options map[string]string
}

// Store is a site's store.
type Store struct {
	*driver.Store
	options map[string]string
}

// New stores the site cfg describes and opens a store on it, which the spec's
// end closes. The run's end removes the site, with the pools it is in.
func New(ctx context.Context, cfg Config) *Store {
	GinkgoHelper()
	cluster, release := cephlink.Cluster(), cephlink.Release()
	n := namespaces{site: cephtest.Namespace(), meta: cephtest.RunPool(), data: cephtest.RunDataPool()}
	cfg = cfg.withDefaults()
	n.place(&cfg.Params)

	root := meta.Pool{Name: n.meta, NS: n.site + ".root"}
	s := &Store{options: map[string]string{
		"rgw_realm_root_pool": root.String(), "rgw_zonegroup_root_pool": root.String(),
		"rgw_zone_root_pool": root.String(), "rgw_period_root_pool": root.String(),
		// rgw-go finds them by their ids, radosgw by their names.
		"rgw_zone_id": cfg.Params.ID, "rgw_zonegroup_id": cfg.ZoneGroup.ID,
		"rgw_zone": cfg.Params.Name, "rgw_zonegroup": cfg.ZoneGroup.Name,
		// Each control object and garbage collection shard is a write the
		// store makes as it opens.
		"rgw_num_control_oids": "1", "rgw_gc_max_objs": "1",
	}}
	maps.Copy(s.options, cfg.Options)

	pool, err := cluster.Pool(ctx, root.Name, root.NS)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(pool.Close)
	put(ctx, pool, release, cfg.objects())

	s.Store, err = driver.Open(ctx, cluster, cephconf.NewOptions(settings{s.options, cluster}), driver.Options{Release: &release})
	Expect(err).NotTo(HaveOccurred(), "opening the site %s", n.site)
	DeferCleanup(s.Close)
	return s
}

// Args are the site's options as a gateway's command line takes them, for a
// spec that has an rgw-go or a radosgw open the site on a connection of its
// own.
func (s *Store) Args() []string {
	var args []string
	for _, name := range slices.Sorted(maps.Keys(s.options)) {
		args = append(args, "--"+strings.ReplaceAll(name, "_", "-")+"="+s.options[name])
	}
	return args
}

// AddUser stores a user, whose access keys may leave out the id they are
// stored under, and returns it as the store reads it back.
func (s *Store) AddUser(ctx context.Context, info meta.UserInfo) *op.UserRecord {
	GinkgoHelper()
	info.AccessKeys = maps.Clone(info.AccessKeys)
	for id, k := range info.AccessKeys {
		k.ID = cmp.Or(k.ID, id)
		info.AccessKeys[id] = k
	}
	Expect(s.PutUser(ctx, &op.UserRecord{Info: info}, op.PutUserOptions{})).To(Succeed())
	rec, err := s.GetUser(ctx, info.UserID)
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// AddAccount stores an account and returns it as the store reads it back.
func (s *Store) AddAccount(ctx context.Context, info meta.AccountInfo) *op.AccountRecord {
	GinkgoHelper()
	Expect(s.PutAccount(ctx, &op.AccountRecord{Info: info}, nil, op.PutAccountOptions{})).To(Succeed())
	rec, err := s.GetAccount(ctx, info.ID)
	Expect(err).NotTo(HaveOccurred())
	return rec
}

// settings are a site's options over the cluster's, as command-line options
// are over its configuration.
type settings struct {
	site    map[string]string
	cluster cephconf.Getter
}

func (s settings) ConfigGet(name string) (string, error) {
	if v, ok := s.site[name]; ok {
		return v, nil
	}
	return s.cluster.ConfigGet(name)
}

const (
	defaultName      = "default"
	defaultPlacement = "default-placement"
)

func (cfg Config) withDefaults() Config {
	if cfg.Zone.ID == "" && cfg.Zone.Name == "" {
		cfg.Zone = meta.NewZone()
	}
	name := cmp.Or(cfg.Zone.Name, cfg.Params.Name, defaultName)
	id := cmp.Or(cfg.Zone.ID, cfg.Params.ID, name)
	cfg.Zone.Name, cfg.Zone.ID = name, id
	cfg.Params.Name, cfg.Params.ID = cmp.Or(cfg.Params.Name, name), cmp.Or(cfg.Params.ID, id)

	zg := &cfg.ZoneGroup
	if zg.ID == "" && zg.Name == "" {
		zg.IsMaster = true
	}
	zg.Name = cmp.Or(zg.Name, defaultName)
	zg.ID = cmp.Or(zg.ID, zg.Name)
	zg.APIName = cmp.Or(zg.APIName, zg.Name)
	zg.MasterZone = cmp.Or(zg.MasterZone, cfg.Zone.ID)
	if zg.Zones == nil {
		zg.Zones = map[string]meta.Zone{cfg.Zone.ID: cfg.Zone}
	}
	zg.DefaultPlacement.Name = cmp.Or(zg.DefaultPlacement.Name, defaultPlacement)
	target := zg.DefaultPlacement.Name
	if zg.PlacementTargets == nil {
		zg.PlacementTargets = map[string]meta.ZoneGroupPlacementTarget{
			target: {Name: target, StorageClasses: []string{meta.StorageClassStandard}},
		}
	}
	if cfg.Params.PlacementPools == nil {
		pools := meta.NewZonePlacementInfo()
		pools.StorageClasses = meta.ZoneStorageClasses{meta.StorageClassStandard: {DataPool: &meta.Pool{}}}
		cfg.Params.PlacementPools = map[string]meta.ZonePlacementInfo{target: pools}
	}

	if cfg.Realm.ID == "" {
		return cfg
	}
	zg.RealmID = cmp.Or(zg.RealmID, cfg.Realm.ID)
	cfg.Params.RealmID = cmp.Or(cfg.Params.RealmID, cfg.Realm.ID)
	if p := &cfg.Period; p.ID != "" {
		cfg.Realm.CurrentPeriod = cmp.Or(cfg.Realm.CurrentPeriod, p.ID)
		p.RealmID = cmp.Or(p.RealmID, cfg.Realm.ID)
		p.MasterZone, p.MasterZoneGroup = cmp.Or(p.MasterZone, cfg.Zone.ID), cmp.Or(p.MasterZoneGroup, zg.ID)
		if len(p.PeriodMap.ZoneGroups) == 0 {
			p.PeriodMap = meta.PeriodMap{ID: p.ID, ZoneGroups: map[string]meta.ZoneGroup{zg.ID: *zg}, MasterZoneGroup: zg.ID}
		}
	}
	return cfg
}

// namespaces name a site's namespaces in the run's pools.
type namespaces struct{ site, meta, data string }

// in returns the site's namespace, in the run's pool given, for the pool p of
// a zone, or for role when p has no name.
func (n namespaces) in(pool string, p meta.Pool, role string) meta.Pool {
	return meta.Pool{Name: pool, NS: n.site + "." + cmp.Or(path.Join(p.Name, p.NS), role)}
}

// place moves every pool of the zone into the site's namespaces.
func (n namespaces) place(p *meta.ZoneParams) {
	v := reflect.ValueOf(p).Elem()
	for f, field := range v.Fields() {
		if pool, ok := reflect.TypeAssert[meta.Pool](field); ok {
			field.Set(reflect.ValueOf(n.in(n.meta, pool, f.Name)))
		}
	}
	targets := map[string]meta.ZonePlacementInfo{}
	for name, t := range p.PlacementPools {
		t.IndexPool = n.in(n.meta, t.IndexPool, name+".index")
		t.DataExtraPool = n.in(n.meta, t.DataExtraPool, name+".non-ec")
		classes := meta.ZoneStorageClasses{}
		for class, c := range t.StorageClasses {
			if c.DataPool != nil {
				c.DataPool = new(n.in(n.data, *c.DataPool, name+".data"))
			}
			classes[class] = c
		}
		t.StorageClasses = classes
		targets[name] = t
	}
	p.PlacementPools = targets
}

// object is one object of the root pool.
type object struct {
	oid   string
	value interface {
		Encode(e *denc.Encoder, r denc.Release)
	}
}

// objects are the root objects the store reads the site from.
func (cfg Config) objects() []object {
	objs := []object{
		{meta.ZoneInfoOID(cfg.Params.ID), cfg.Params},
		{meta.ZoneGroupInfoOID(cfg.ZoneGroup.ID), cfg.ZoneGroup},
		{meta.ZoneNameOID(cfg.Params.Name), meta.NameToID{ObjID: cfg.Params.ID}},
		{meta.ZoneGroupNameOID(cfg.ZoneGroup.Name), meta.NameToID{ObjID: cfg.ZoneGroup.ID}},
	}
	if cfg.Realm.ID == "" {
		return objs
	}
	objs = append(objs,
		object{meta.RealmOID(cfg.Realm.ID), cfg.Realm},
		object{meta.RealmNameOID(cfg.Realm.Name), meta.NameToID{ObjID: cfg.Realm.ID}},
		object{meta.DefaultRealmOID(), meta.DefaultSystemMetaObjInfo{DefaultID: cfg.Realm.ID}},
	)
	if p := cfg.Period; p.ID != "" {
		objs = append(objs,
			object{meta.PeriodLatestEpochOID(p.ID), meta.PeriodLatestEpochInfo{Epoch: p.Epoch}},
			object{meta.PeriodOID(p.ID, p.Epoch), p},
		)
	}
	return objs
}

// put stores the objects, all at once.
func put(ctx context.Context, pool radosclient.Pool, r denc.Release, objs []object) {
	GinkgoHelper()
	errs := make([]error, len(objs))
	var wg sync.WaitGroup
	for i, o := range objs {
		wg.Go(func() {
			e := denc.NewEncoder()
			o.value.Encode(e, r)
			w := radosclient.NewWriteOp()
			w.WriteFull(e.Bytes())
			if _, err := pool.Write(ctx, o.oid, w, radosclient.OpFlagNone); err != nil {
				errs[i] = fmt.Errorf("storing %s: %w", o.oid, err)
			}
		})
	}
	wg.Wait()
	for _, err := range errs {
		Expect(err).NotTo(HaveOccurred())
	}
}
