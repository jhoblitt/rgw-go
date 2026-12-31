package driver

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"
	"golang.org/x/sync/singleflight"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Options tunes Open.
type Options struct {
	// Release overrides the encoding release detected from the cluster's
	// required OSD release; nil detects.
	Release *denc.Release
	// MaxConcurrentRequests is the cap on the requests the gateway admits at
	// once, rgw_max_concurrent_requests as the gateway reads it; 0 or less
	// is no cap.
	MaxConcurrentRequests int64
	// MemoryLimit is the Go memory limit the memory budget is sized from,
	// math.MaxInt64 when none is in force, which sizes it from physical
	// memory. 0 or less leaves the data path without a budget, for specs
	// only: serve takes a limit of 0 or less as none (cli.DriverOptions).
	MemoryLimit int64
	// MemoryBudgetRatio is the share of MemoryLimit the budget takes, in
	// (0, 1]; 0 is DefaultMemoryBudgetRatio.
	MemoryBudgetRatio float64
	// Now is the gateway's clock; nil means time.Now. Several goroutines call
	// it at once. The store stamps what it writes with it, and measures by it
	// the age of what is stored, of its cached stats and of the multipart
	// locks it holds, and how long a bucket's delete waits for its index.
	// The metadata cache's expiry, the lifecycle and GC workers and every
	// timer go by the host's clock whatever Now is, an op.Env by its own Now,
	// and an OSD by its host's.
	Now func() time.Time
	// NewTicker makes the tickers that the quota workers and the usage log's
	// flushes run on; nil means tickers of the host's clock.
	NewTicker func(time.Duration) Ticker
}

// Store is the RADOS driver: one type implementing every store interface in
// op over the seam.
type Store struct {
	cluster radosclient.Cluster
	conf    *cephconf.Options
	opts    options
	release denc.Release
	zone    *zoneConfig
	// names are the rgw_realm, rgw_zonegroup and rgw_zone options and their
	// ids, which the realm getters resolve an unnamed realm through, as
	// RGWSystemMetaObj::init does.
	names zoneNames
	// roots are the realm, zonegroup, zone and period root pools.
	roots   rootPools
	pools   *poolCache
	sysobj  *sysobjs
	readCfg readConfig
	w       *writer
	// mem is the memory budget every buffer of object data draws on.
	mem *memBudget
	mp  mpOptions
	lc  lcIndex
	// versions decodes the version replies of heads, meta objects and gc
	// shards.
	versions versionReplies
	// said is which notes of stopped changes the worker has logged (settleNote).
	said saidNotes
	// condSleep, when set, is how a conditional link (waitOLHPending) and a refused
	// index op (settle) wait out a backoff; sleepCtx when nil.
	condSleep func(ctx context.Context, d time.Duration) error
	// relistTimeout, when positive, caps a relist's retries in place of
	// relistCap, for specs (refusedRemoval).
	relistTimeout time.Duration
	// relistBackstopTimeout, when positive, bounds a relist up to its link
	// in place of relistBackstop, for specs (refusedRemoval).
	relistBackstopTimeout time.Duration
	// indexAwaitTimeout, when positive, bounds a bucket delete's wait for its
	// index completions in place of indexAwaitCap, for specs
	// (awaitIndexCompletions).
	indexAwaitTimeout time.Duration
	// settleTimeout, when positive, bounds what a change does past its
	// caller's end in place of settleBound, for specs (settleFor).
	settleTimeout time.Duration
	// bufs is the free list, capped at the memory budget's size, of the
	// buffers prefetches read the head into, those of
	// rgw_get_obj_max_req_size that data reads of more than half that go
	// into, and those of one chunk PUTs read their tail pieces and parts
	// their first stripes into. pooledReadBufs counts the read buffers handed
	// back to it.
	bufs           *bufLists
	pooledReadBufs atomic.Int64
	quota          statsCaches
	usage          usageLogger
	// newTicker makes the tickers the workers run on.
	newTicker func(time.Duration) Ticker
	// bgAIO bounds the index suggestions a listing sends in the background
	// at rgw_bucket_index_max_aio.
	bgAIO *semaphore.Weighted
	// sweepLimit bounds the stripes sweepParts walks; 0 is
	// meta.MaxWalkStripes.
	sweepLimit int
	// vouching has the completions sent again for one version wait for one another
	// (vouchOnce).
	vouching singleflight.Group
	// nextBucketID is next_bucket_id's counter, the last number a bucket id
	// was given.
	nextBucketID atomic.Uint64

	mu      sync.Mutex
	started bool // Run has taken the workers
	workers []worker
}

var (
	_ op.ZoneInfo         = (*Store)(nil)
	_ op.UserStore        = (*Store)(nil)
	_ op.AccountStore     = (*Store)(nil)
	_ op.BucketStore      = (*Store)(nil)
	_ op.ObjectStore      = (*Store)(nil)
	_ op.MultipartStore   = (*Store)(nil)
	_ op.StatsStore       = (*Store)(nil)
	_ op.UsageLogger      = (*Store)(nil)
	_ op.MetadataStore    = (*Store)(nil)
	_ op.UsageReader      = (*Store)(nil)
	_ op.BucketAdminStore = (*Store)(nil)
	_ op.RealmStore       = (*Store)(nil)
)

// Open connects the driver to cluster: it detects the release, resolves the
// zone the gateway serves from the root pools, then reads the options,
// creates the control objects in the zone's control pool, initializes the
// gc shards as RGWGC::initialize does, refusing a gc pool it cannot open,
// and logs the zone and the options that ask for a worker it does not run.
// The control watches, which keep the metadata cache coherent with every
// other gateway, run as Run's control-watch worker, the retries of bucket
// index completions a reshard refused as its index-completions worker, with
// rgw_enable_gc_threads the garbage collector as its gc worker, with
// rgw_enable_lc_threads and a positive rgw_lc_max_worker the lifecycle
// workers as its lifecycle worker, with rgw_enable_quota_threads the stats
// syncs as its quota workers, and with rgw_enable_usage_log the usage log's
// flushes as its usage-flush worker.
func Open(ctx context.Context, cluster radosclient.Cluster, conf *cephconf.Options, o Options) (*Store, error) {
	release, err := detectRelease(ctx, cluster, o.Release)
	if err != nil {
		return nil, err
	}
	names, err := readZoneNames(conf)
	if err != nil {
		return nil, err
	}
	pools := newPoolCache(cluster)
	zc, roots, err := openZone(ctx, conf, pools, names, release)
	if err != nil {
		return nil, errors.Join(err, pools.closeAll())
	}
	opts, err := readOptions(conf)
	if err != nil {
		return nil, errors.Join(err, pools.closeAll())
	}
	readCfg, err := loadReadConfig(conf)
	if err != nil {
		return nil, errors.Join(err, pools.closeAll())
	}
	wopts, err := readWriteOptions(conf)
	if err != nil {
		return nil, errors.Join(err, pools.closeAll())
	}
	wopts.maxRequests = o.MaxConcurrentRequests
	mp, err := readMPOptions(conf)
	if err != nil {
		return nil, errors.Join(err, pools.closeAll())
	}
	sys, err := openSysObj(ctx, pools, zc.Params, opts, release)
	if err != nil {
		return nil, errors.Join(err, pools.closeAll())
	}
	if o.Now != nil {
		sys.now = o.Now
	}
	zc.log(ctx)
	opts.logWorkersNotRun(ctx)
	mem := newMemBudget(memoryBudgetSize(ctx, o.MemoryLimit, o.MemoryBudgetRatio, memBudgetFloor(readCfg, wopts), physicalMemory), memStartWait)
	s := &Store{
		cluster: cluster, conf: conf, opts: opts, release: release, zone: zc, names: names, roots: roots, pools: pools, sysobj: sys, readCfg: readCfg,
		mp: mp, lc: newLCIndex(), newTicker: newTimeTicker, mem: mem, bufs: newBufLists(mem.size),
	}
	if o.NewTicker != nil {
		s.newTicker = o.NewTicker
	}
	s.bgAIO = semaphore.NewWeighted(int64(opts.bucketIndexMaxAIO))
	s.w = newWriter(ctx, s, wopts)
	if err := s.gcInitialize(ctx); err != nil {
		return nil, errors.Join(err, pools.closeAll())
	}
	s.AddWorker("control-watch", sys.notify.run)
	s.AddWorker("index-completions", s.w.completions.run)
	s.AddWorker("list-changes", s.runListChanges)
	if wopts.gcThreads {
		s.AddWorker("gc", newGCWorker(s).run)
	}
	if opts.lcThreads && opts.lcMaxWorker > 0 {
		s.AddWorker("lifecycle", newLCWorkers(s, newLCPass(s)).run)
	}
	s.openQuota(ctx)
	s.openUsageLog(ctx)
	return s, nil
}

// openZone opens the root pools and resolves the zone from them.
func openZone(ctx context.Context, conf *cephconf.Options, pools *poolCache, names zoneNames, rel denc.Release) (*zoneConfig, rootPools, error) {
	roots, err := openRootPools(ctx, conf, pools)
	if err != nil {
		return nil, rootPools{}, err
	}
	zc, err := resolveZone(ctx, roots, names, rel)
	return zc, roots, err
}

// MaxConcurrentRequests is the cap on the requests the gateway admits that
// Open was given.
func (s *Store) MaxConcurrentRequests() int64 { return s.w.opts.maxRequests }

// EndWaits has a metadata change whose request has ended wait for its answer no
// longer, now and from here on. Such a change may still land: its record is
// invalidated on every gateway at once, and one that reads the record before the
// change lands serves the old one until the entry expires. It is for a gateway
// whose time to stop is running out.
func (s *Store) EndWaits() { s.sysobj.endWaits() }

// Close cancels the stats caches' refreshes under way and waits for them,
// stops the free list's pending trim, logs the version replies still to be
// counted, then closes the pools the Store opened. The workers stop with
// Run's context, not here.
func (s *Store) Close() error {
	s.quota.close()
	s.bufs.close()
	s.versions.close()
	return s.pools.closeAll()
}

func detectRelease(ctx context.Context, cluster radosclient.Cluster, override *denc.Release) (denc.Release, error) {
	if override != nil {
		return *override, nil
	}
	name, err := cluster.RequiredOSDRelease(ctx)
	if err != nil {
		return 0, fmt.Errorf("reading the required osd release: %w", err)
	}
	return servedRelease(ctx, name)
}

// servedRelease is the release of a cluster that requires name of its OSDs, or
// [radosclient.ErrReleaseTooOld].
func servedRelease(ctx context.Context, name string) (denc.Release, error) {
	r, ok := denc.ClusterRelease(ctx, name)
	if !ok {
		return 0, fmt.Errorf("required osd release %q: %w", name, radosclient.ErrReleaseTooOld)
	}
	return r, nil
}

// Env returns an op.Env whose every store is s and whose options are the
// ones Open was given, with authz, metrics and the host id left for the
// caller.
func (s *Store) Env() *op.Env {
	return &op.Env{
		Zone:        s,
		Users:       s,
		Accounts:    s,
		UsageReader: s,
		BucketAdmin: s,
		Realms:      s,
		Buckets:     s,
		Objects:     s,
		Multipart:   s,
		Stats:       s,
		Usage:       s,
		Metadata:    s,
		MFA:         s,
		Lifecycle:   s,
		Layout:      s,
		FormShare:   s.FormShare,
		Conf:        s.conf,
	}
}

// Release implements op.ZoneInfo.
func (s *Store) Release() denc.Release { return s.release }

// Zone implements op.ZoneInfo.
func (s *Store) Zone() meta.Zone { return s.zone.Zone }

// ZoneGroup implements op.ZoneInfo.
func (s *Store) ZoneGroup() meta.ZoneGroup { return s.zone.ZoneGroup }

// ZoneParams implements op.ZoneInfo.
func (s *Store) ZoneParams() meta.ZoneParams { return s.zone.Params }

// Realm implements op.ZoneInfo; it is the zero Realm without one.
func (s *Store) Realm() meta.Realm { return s.zone.Realm }

// Period implements op.ZoneInfo; it is the zero Period without one.
func (s *Store) Period() meta.Period { return s.zone.Period }

// PeriodConfig returns the realm's default quotas and rate limits: the
// period's config, or the realm's period_config object when the zonegroup
// is not in the period.
func (s *Store) PeriodConfig() meta.PeriodConfig { return s.zone.PeriodConfig }
