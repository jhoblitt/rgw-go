// Package cephsite gives a spec of make check-cluster a radosgw site of its
// own: a driver.Store on the run's cluster, serving a zone whose every pool is
// a namespace that nothing else uses. It stands in for nothing. Whatever the
// store answers, Ceph answered it.
//
// New gives a store that is ready to use, with users, buckets, objects and
// uploads for the asking (Store.AddUser and the like). Stage gives a site
// before any store opens on it, for a spec that writes what the store is to
// find there. Either way the Site reads and writes what is stored, and lets a
// spec disturb what the gateway sends (cephstate, cephtap). Store.Head and the
// like say where the gateway keeps a thing:
//
//	head := s.Site.Object(s.Head(rec, key))
//	s.Site.On(cephtap.Writes, s.Site.At(s.Shard(rec, key.Name))).LoseReply()
//
// A site's zone is stored in Tentacle's form, on Squid as well, whose radosgw
// reads that form too. Squid's own does not name the restore, dedup and bucket
// logging pools, and a reader puts the first and the last in the Ceph pool of
// the log, where all the run's sites would share them. A spec about Squid's
// form stores a zone with Put.
//
// Nothing fails a spec for an option's bad value, for a BeforeWrite that changes nothing, for
// GCEntries of a shard the zone lacks, or for a zone that Edit, not EditZone, changes too late.
package cephsite

import (
	"cmp"
	"context"
	"errors"
	"maps"
	"path"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega" //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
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
	// Realm has an ID when it has anything, and Period an ID and a Realm.
	Realm  meta.Realm
	Period meta.Period
	// Options are Ceph options over the cluster's own, by name. The spec fails
	// for one that Ceph does not have.
	Options map[string]string
	// Alignments give pools of the site, by name, a write alignment, one of
	// checkrun.Alignments. Such a pool is for object data alone
	// (checkrun.AlignedPool), and the spec fails for one the site lacks when a
	// gateway opens.
	Alignments map[string]uint64
	// Cluster is the client the site's stores work through; nil is
	// cephlink.Cluster().
	Cluster radosclient.Cluster
	// Now is the stores' clock and NewTicker makes their tickers, as
	// driver.Options takes them; nil is the real clock and real tickers.
	Now       func() time.Time
	NewTicker func(time.Duration) driver.Ticker
	// Release is the one release a spec is for, which cephtest.On labels. The
	// spec fails on a cluster of another; nil is any.
	Release *denc.Release
	// Cleanup takes what the spec's end would run, for a site whose life is
	// shorter, to be run at the end of that life, the last taken first: it
	// closes the site's stores and empties the site. nil is DeferCleanup.
	Cleanup func(fn func())
}

// Site is a site stored on the run's cluster, with what the gateways on it
// store there and send, those with a connection of their own included. Its
// Cluster names a pool as the Config does: the root objects are in
// meta.RootPool, and a pool the Config leaves unnamed has only the name the
// store's ZoneParams give it. A name the site does not have fails the spec.
type Site struct {
	*cephstate.Cluster
	base    context.Context //nolint:containedctx // the spec's, so that a call that seeds a site takes none
	cfg     Config
	names   *namespaces
	options map[string]string
	unread  atomic.Pointer[types.CodeLocation] // where the zone last changed, until a gateway reads it
}

// NoPool is a pool the cluster does not have, for a zone that names one.
var NoPool = meta.Pool{Name: "rgw-go-check-no-pool"}

// Stage stores the site cfg describes, on which no store is open yet. The
// spec's end removes what is stored on it.
func Stage(ctx context.Context, cfg Config) *Site {
	GinkgoHelper()
	s := Empty(ctx, cfg)
	s.put(s.cfg.objects())
	return s
}

// Empty is Stage with nothing stored, for a spec that writes the root objects
// itself: the zone with PutZone, and the others where they are in
// meta.RootPool.
func Empty(ctx context.Context, cfg Config) *Site {
	GinkgoHelper()
	n := &namespaces{site: cephtest.Namespace(), meta: cephtest.RunPool(), data: cephtest.RunDataPool(), aligned: cfg.Alignments, placed: map[meta.Pool]meta.Pool{}}
	n.add(meta.ParsePool(meta.RootPool), n.meta)
	cfg.check()
	cfg = cfg.withDefaults()
	s := &Site{
		Cluster: cephstate.New(ctx, cephstate.Config{Client: cfg.Cluster, Place: n.at, Cleanup: cfg.Cleanup}),
		base:    context.WithoutCancel(ctx),
		cfg:     cfg,
		names:   n,
		options: map[string]string{
			// rgw-go finds them by their ids, radosgw by their names.
			"rgw_zone_id": cfg.Params.ID, "rgw_zonegroup_id": cfg.ZoneGroup.ID,
			"rgw_zone": cfg.Params.Name, "rgw_zonegroup": cfg.ZoneGroup.Name,
			// Each control object and garbage collection shard is a write the
			// store makes as it opens.
			"rgw_num_control_oids": "1", "rgw_gc_max_objs": "1",
		},
	}
	for _, name := range rootPools {
		s.options[name] = meta.RootPool
	}
	s.checkOptions(cfg.Options)
	lay(s.options, cfg.Options)
	s.place(&s.cfg.Params)
	return s
}

// lay lays options over all. A zone or zonegroup they name by its id alone has
// another name than the one all gives, so that goes.
func lay(all, options map[string]string) {
	for _, name := range []string{"rgw_zone", "rgw_zonegroup"} {
		if _, ok := options[name+"_id"]; ok {
			delete(all, name)
		}
	}
	maps.Copy(all, options)
}

// checkOptions fails the spec for an option Ceph does not have, which a
// gateway would never ask for.
func (s *Site) checkOptions(options map[string]string) {
	GinkgoHelper()
	for name := range options {
		_, err := s.Direct.ConfigGet(name)
		Expect(err).NotTo(HaveOccurred(), "the option %s", name)
	}
}

// AddPool gives the site a pool that no zone of its names, such as one of a
// bucket's own placement, and returns where it is. From then on the Site's
// methods know it by the name given. A namespace of the run's own pools stays
// where it is, and is the site's from then on.
func (s *Site) AddPool(name, ns string) meta.Pool {
	GinkgoHelper()
	s.names.add(meta.Pool{Name: name, NS: ns}, s.names.data)
	return s.Place(name, ns)
}

// place makes every pool of the zone a namespace of the site's, which goes
// with it.
func (s *Site) place(p *meta.ZoneParams) {
	s.names.place(p)
	eachPool(p, func(at meta.Pool, _ string, _ bool) meta.Pool {
		return s.Place(at.Name, at.NS)
	})
	// Any gateway writes there, one on a connection of its own too, whose
	// namespaces nothing notes (cephstate.Cluster.Own).
	s.Place(p.DomainRoot.Name, p.DomainRoot.NS+radosclient.ListChangeNSSuffix)
}

// PutZone stores the zone parameters p, whose pools become namespaces of the
// site's, in Tentacle's form (the package's text says why).
func (s *Site) PutZone(p meta.ZoneParams) {
	GinkgoHelper()
	s.place(&p)
	s.Put(meta.RootPool, "", meta.ZoneInfoOID(p.ID), encodeZone(p))
	s.changed()
}

// encodeZone encodes the zone in the form that the package's text says.
func encodeZone(p meta.ZoneParams) []byte { return encode(p, denc.Tentacle) }

// changed notes that no gateway has read the zone as it is now.
func (s *Site) changed() {
	GinkgoHelper()
	if s.unread.Swap(new(types.NewCodeLocation(0))) == nil {
		s.AtEnd(s.checkRead)
	}
}

// checkRead fails the spec that changed the zone for nobody: a store that is
// open read it as it opened.
func (s *Site) checkRead() {
	at := s.unread.Swap(nil)
	Expect(at).To(BeNil(), "the spec changed the zone at %s, and no gateway opened on the site after that", at)
}

// rootPools are the options that name the pools of a site's root objects.
var rootPools = []string{"rgw_realm_root_pool", "rgw_zonegroup_root_pool", "rgw_zone_root_pool", "rgw_period_root_pool"}

// optionsWith are the site's options with options over them, in the cluster's
// own names for the pools.
func (s *Site) optionsWith(options map[string]string) map[string]string {
	all := maps.Clone(s.options)
	lay(all, options)
	for _, name := range rootPools {
		all[name] = s.names.add(meta.ParsePool(all[name]), s.names.meta).String()
	}
	return all
}

// Open opens a store on the site, as a gateway with options over the site's
// own does. What o leaves out of the clock, the tickers and the release is the
// site's. The spec's end closes the store, which may be closed before.
func (s *Site) Open(ctx context.Context, options map[string]string, o driver.Options) (*Store, error) {
	GinkgoHelper()
	return s.open(ctx, s.Tap, options, o)
}

func (s *Site) open(ctx context.Context, t *cephtap.Tap, options map[string]string, o driver.Options) (*Store, error) {
	GinkgoHelper()
	s.checkOptions(options)
	s.names.checkAligned()
	s.unread.Store(nil)
	if o.Now == nil {
		o.Now = s.cfg.Now
	}
	if o.NewTicker == nil {
		o.NewTicker = s.cfg.NewTicker
	}
	if o.Release == nil {
		o.Release = new(s.Release())
	}
	store, err := driver.Open(ctx, t, cephconf.NewOptions(settings{s.optionsWith(options), t}), o)
	if err != nil {
		return nil, err
	}
	s.AtEnd(func() { Expect(store.Close()).To(Succeed()) })
	return &Store{Store: store, Site: s}, nil
}

// Gateway is a gateway with a connection of its own to Ceph, which can die
// while others on its site live on: Tap.Direct.Close is its death (cephtap).
// A put's last write follows its answer, so a spec that has a gateway die at
// each of its writes in turn settles the key before it asks whether it died:
//
//	g := s.Site.Gateway(ctx, nil, driver.Options{})
//	death := g.Tap.On(cephtap.Writes).Skip(n).MayTakeNone().
//		Before(func(context.Context, cephtap.Op) { Expect(g.Tap.Direct.Close()).To(Succeed()) }).Send()
//	_, err := g.PutObject(ctx, rec, key, body, params)
//	g.Settle(rec, key)
//	if death.Hits() == 0 { /* it lived: the sweep is over */ }
type Gateway struct {
	*Store
	// Tap is what this gateway alone sends through. The picks of the Site's
	// Tap do not take from it. The Site's counters, records and BeforeWrite
	// and the like do see what it sends.
	Tap *cephtap.Tap
}

// Gateway is Open on a connection of the store's own.
func (s *Site) Gateway(ctx context.Context, options map[string]string, o driver.Options) *Gateway {
	GinkgoHelper()
	c, err := goceph.Connect(ctx, cephlink.Config())
	Expect(err).NotTo(HaveOccurred(), "a connection of the gateway's own")
	s.AtEnd(func() { Expect(c.Close()).To(Succeed()) })
	t := cephtap.Until(s.Own(c), s.AtEnd)
	t.Join(s.Tap)
	store, err := s.open(ctx, t, options, o)
	Expect(err).NotTo(HaveOccurred(), "opening the site %s", s.names.site)
	// A death counts for its pick once the write it came at has failed.
	store.dead = func() bool {
		_, err := c.RequiredOSDRelease(s.base)
		return errors.Is(err, radosclient.ErrClosed) && t.Acting() == 0
	}
	return &Gateway{Store: store, Tap: t}
}

// EditZone changes the stored parameters of the zone id, "" for the Config's,
// in which edit sees and names the pools as the Config does. A pool it adds
// becomes a namespace of the site's too, unless it is NoPool. It stores them in
// the form PutZone does. A store that is open has read them already, so the
// spec fails when none opens after this.
func (s *Site) EditZone(id string, edit func(p *meta.ZoneParams)) {
	GinkgoHelper()
	s.Edit(meta.RootPool, "", meta.ZoneInfoOID(cmp.Or(id, s.cfg.Params.ID)), func(o *cephstate.Object) {
		GinkgoHelper()
		d := denc.NewDecoder(o.Data)
		p := meta.DecodeZoneParams(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		s.names.unplace(&p)
		edit(&p)
		s.place(&p)
		o.Data = encodeZone(p)
	})
	s.changed()
}

// Args are the site's options as a gateway's command line takes them, for a
// spec that has an rgw-go or a radosgw open the site on a connection of its
// own.
func (s *Site) Args() []string {
	GinkgoHelper()
	s.names.checkAligned()
	s.unread.Store(nil)
	var args []string
	options := s.optionsWith(nil)
	for _, name := range slices.Sorted(maps.Keys(options)) {
		args = append(args, "--"+strings.ReplaceAll(name, "_", "-")+"="+options[name])
	}
	return args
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

// check fails the spec whose Config names something the site would lack.
func (cfg Config) check() {
	GinkgoHelper()
	some := func(v any) bool { return !reflect.ValueOf(v).IsZero() }
	Expect(some(cfg.Realm) && cfg.Realm.ID == "").To(BeFalse(), "the Config's Realm has no ID")
	Expect(some(cfg.Period) && (cfg.Period.ID == "" || cfg.Realm.ID == "")).To(BeFalse(), "the Config's Period needs an ID and a Realm")
	for name, a := range cfg.Alignments {
		Expect(checkrun.Alignments).To(ContainElement(a), "no pool has the alignment the Config's Alignments give %s", name)
	}
	if cfg.Release != nil {
		Expect(cephlink.Release()).To(Equal(*cfg.Release), "a spec that one release can pass has the label cephtest.On gives it")
	}
}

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

// namespaces name a site's namespaces in the run's pools, and in those with an
// alignment.
type namespaces struct {
	site, meta, data string
	aligned          map[string]uint64 // the Config's Alignments

	mu sync.Mutex
	// placed says where each pool a zone of the site's named is.
	placed map[meta.Pool]meta.Pool
}

// in returns the site's namespace, in the run's pool given, for the pool p of
// a zone, or for role when p has no name. A pool with an alignment is in the
// cluster's pool for that.
func (n *namespaces) in(pool string, p meta.Pool, role string) meta.Pool {
	if a, ok := n.aligned[p.Name]; ok {
		pool = checkrun.AlignedPool(a)
	}
	return meta.Pool{Name: pool, NS: n.prefix(pool) + cmp.Or(path.Join(p.Name, p.NS), role)}
}

// prefix is what the site's namespaces in the pool begin with.
func (n *namespaces) prefix(pool string) string {
	if pool == n.meta || pool == n.data {
		return n.site + "."
	}
	return checkrun.Namespace(cephtest.Run(), n.site+".")
}

// checkAligned fails the spec that aligns a pool the site does not have.
func (n *namespaces) checkAligned() {
	GinkgoHelper()
	n.mu.Lock()
	defer n.mu.Unlock()
	for name := range n.aligned {
		Expect(maps.Keys(n.placed)).To(ContainElement(HaveField("Name", name)), "the Config's Alignments name a pool the site does not have")
	}
}

// at is where the pool p is: the site's place for a name it has, and p itself
// for one of its places. Any other fails the spec.
func (n *namespaces) at(p meta.Pool) meta.Pool {
	GinkgoHelper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if at, ok := n.placed[p]; ok {
		return at
	}
	if n.there(p) {
		return p
	}
	for _, suffix := range []string{radosclient.KeyHolderNSSuffix, radosclient.BucketClaimNSSuffix, radosclient.ListChangeNSSuffix} {
		ns, ok := strings.CutSuffix(p.NS, suffix)
		if at, known := n.placed[meta.Pool{Name: p.Name, NS: ns}]; ok && known {
			at.NS += suffix
			return at
		}
	}
	names := make([]string, 0, len(n.placed))
	for name := range n.placed {
		names = append(names, name.String())
	}
	slices.Sort(names)
	Expect(names).To(ContainElement(p.String()), "the site has no pool %s; AddPool gives it one that no zone names", p)
	return p
}

// there reports whether p is one of the site's places, or no pool.
func (n *namespaces) there(p meta.Pool) bool {
	return p.Name == NoPool.Name || n.shared(p) && strings.HasPrefix(p.NS, n.prefix(p.Name))
}

// shared reports whether p is in one of the run's pools, which every spec of
// the run shares, or in one of the cluster's with an alignment.
func (n *namespaces) shared(p meta.Pool) bool {
	return p.Name == n.meta || p.Name == n.data ||
		slices.ContainsFunc(checkrun.Alignments, func(a uint64) bool { return p.Name == checkrun.AlignedPool(a) })
}

// add makes p a pool of the site's, in the run's pool given, unless it is one.
func (n *namespaces) add(p meta.Pool, in string) meta.Pool {
	GinkgoHelper()
	n.mu.Lock()
	defer n.mu.Unlock()
	if at, ok := n.placed[p]; ok {
		return at
	}
	switch {
	case n.there(p):
		return p
	case n.shared(p):
		Expect(p.NS).NotTo(BeEmpty(), "every spec of the run shares %s, so a site has only namespaces in it", p)
		n.placed[p] = p
	default:
		n.placed[p] = n.in(in, p, "")
	}
	return n.placed[p]
}

// place moves every pool of the zone into the site's namespaces, but for
// NoPool and a pool that is there.
func (n *namespaces) place(p *meta.ZoneParams) {
	n.mu.Lock()
	defer n.mu.Unlock()
	eachPool(p, func(pool meta.Pool, role string, data bool) meta.Pool {
		if at, ok := n.placed[pool]; ok {
			return at
		}
		if n.there(pool) {
			return pool
		}
		in := n.meta
		if data {
			in = n.data
		}
		at := n.in(in, pool, role)
		if pool.Name != "" {
			n.placed[pool] = at
		}
		return at
	})
}

// unplace gives the zone's pools the names they had before place.
func (n *namespaces) unplace(p *meta.ZoneParams) {
	n.mu.Lock()
	defer n.mu.Unlock()
	names := map[meta.Pool]meta.Pool{}
	for name, at := range n.placed {
		names[at] = name
	}
	eachPool(p, func(at meta.Pool, _ string, _ bool) meta.Pool {
		if name, ok := names[at]; ok {
			return name
		}
		return at
	})
}

// eachPool gives every pool of the zone the name fn returns for it. The role
// is what the zone uses it for, and data is set for a pool of object data.
func eachPool(p *meta.ZoneParams, fn func(pool meta.Pool, role string, data bool) meta.Pool) {
	v := reflect.ValueOf(p).Elem()
	for f, field := range v.Fields() {
		if pool, ok := reflect.TypeAssert[meta.Pool](field); ok {
			field.Set(reflect.ValueOf(fn(pool, f.Name, false)))
		}
	}
	targets := map[string]meta.ZonePlacementInfo{}
	for name, t := range p.PlacementPools {
		t.IndexPool = fn(t.IndexPool, name+".index", false)
		t.DataExtraPool = fn(t.DataExtraPool, name+".non-ec", false)
		classes := meta.ZoneStorageClasses{}
		for class, c := range t.StorageClasses {
			if c.DataPool != nil {
				c.DataPool = new(fn(*c.DataPool, name+".data", true))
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
	value cephstate.Encoder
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
func (s *Site) put(objs []object) {
	GinkgoHelper()
	r := s.Release()
	var wg sync.WaitGroup
	for _, o := range objs {
		wg.Go(func() {
			defer GinkgoRecover()
			data := encode(o.value, r)
			if p, ok := o.value.(meta.ZoneParams); ok {
				data = encodeZone(p)
			}
			s.Put(meta.RootPool, "", o.oid, data)
		})
	}
	wg.Wait()
}

func encode(v cephstate.Encoder, r denc.Release) []byte {
	e := denc.NewEncoder()
	v.Encode(e, r)
	return e.Bytes()
}
