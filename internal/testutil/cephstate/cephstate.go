// Package cephstate reads and writes what a spec's gateway keeps on the run's
// cluster, past the gateway, by the names the zone gives its pools. It keeps
// no state of its own: what it reads is on the cluster, and what it writes
// goes there before the call returns.
package cephstate

import (
	"context"
	"errors"
	"fmt"
	"path"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	"github.com/onsi/ginkgo/v2/types"
	. "github.com/onsi/gomega" //nolint:revive // Gomega's DSL is meant to be dot-imported
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

// callLimit is how long one call may take on a cluster that answers in
// milliseconds.
const callLimit = 30 * time.Second

// Config says what a Cluster works on.
type Config struct {
	// Client is the connection to the cluster; nil is cephlink.Cluster().
	Client radosclient.Cluster
	// Place returns where on the cluster the pool is that a spec names. nil
	// gives every name a namespace of its own in the run's pool, and fails the
	// spec for a namespace there that it has given to none.
	Place func(meta.Pool) meta.Pool
	// Cleanup takes what the spec's end would run, for a Cluster whose life is
	// shorter, to be run at the end of that life, the last taken first. nil is
	// DeferCleanup.
	Cleanup func(fn func())
}

// Cluster is the run's cluster as a spec sees it. Its methods name a pool and
// a namespace as the zone does, and Place says where that is. Those that
// cannot do their work fail the spec.
//
// A gateway works through Tap, so that a spec can disturb what it sends and
// count it. What a Cluster itself reads and writes does not pass the tap.
type Cluster struct {
	*cephtap.Tap

	// AtEnd is the Config's Cleanup, or DeferCleanup.
	AtEnd func(fn func())

	base   context.Context //nolint:containedctx // the spec's, so that a call reads as it does on a store in memory
	place  func(meta.Pool) meta.Pool
	client radosclient.Cluster // empties the namespaces once lease is over
	lease  *lease
	log    *cephtap.Log

	// places are the namespaces that go at the spec's end, as keys.
	places sync.Map
	// run are all the pools that the run's client may write: the run's own,
	// and the cluster's with an alignment.
	run []string

	mu    sync.Mutex
	pools map[meta.Pool]radosclient.Pool
	given []given
	hooks map[hookAt]*standing
	hung  []*standing
}

type hookAt struct {
	kind string
	pool meta.Pool
	oid  string
}

// shared is the connection that every spec of the process uses.
type shared struct{ radosclient.Cluster }

// Close closes nothing and says so.
func (shared) Close() error {
	return errors.New("this connection is every spec's of the process, so none closes it: a gateway that dies has one of its own (cephsite.Site.Gateway)")
}

// lease is a spec's use of a connection that outlives the spec. It ends as a
// gateway's own connection does when that closes: what is on its way lands,
// and what comes after is refused. A store's own Close does not do that, as
// the write that follows a put's answer opens its pool again.
type lease struct {
	radosclient.Cluster

	mu    sync.Mutex
	over  bool
	pools []radosclient.Pool
}

func (l *lease) Pool(ctx context.Context, name, ns string) (radosclient.Pool, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.over {
		return nil, fmt.Errorf("opening pool %s after the spec's end: %w", meta.Pool{Name: name, NS: ns}, radosclient.ErrClosed)
	}
	p, err := l.Cluster.Pool(ctx, name, ns)
	if err == nil {
		l.pools = append(l.pools, p)
	}
	return p, err
}

// end returns once nothing sent through the lease is on its way.
func (l *lease) end() error {
	l.mu.Lock()
	l.over = true
	pools := l.pools
	l.mu.Unlock()
	errs := make([]error, 0, len(pools))
	for _, p := range pools {
		errs = append(errs, p.Close())
	}
	return errors.Join(errs...)
}

// owned is a connection whose namespaces go at the spec's end.
type owned struct {
	radosclient.Cluster
	opened func(pool, ns string)
}

func (o owned) Pool(ctx context.Context, name, ns string) (radosclient.Pool, error) {
	o.opened(name, ns)
	return o.Cluster.Pool(ctx, name, ns)
}

// Own returns the connection client, for a gateway of the spec's: the spec's
// end empties what namespaces it opens in the run's pools. A store keeps
// objects in namespaces that no zone names (radosclient.KeyHolderNSSuffix),
// so what Place named is not all there is.
func (c *Cluster) Own(client radosclient.Cluster) radosclient.Cluster {
	return owned{Cluster: client, opened: func(pool, ns string) { c.own(meta.Pool{Name: pool, NS: ns}) }}
}

// own has the spec's end empty the namespace at, unless other runs or the
// cluster's own gateways may store there.
func (c *Cluster) own(at meta.Pool) {
	if at.NS != "" && slices.Contains(c.run, at.Name) {
		c.places.Store(at, nil)
	}
}

// New returns a Cluster that lasts to the spec's end. That waits for every
// operation on its way, those of a store the spec left open or closed
// included, and then empties the namespaces that Place named or a gateway
// opened.
func New(ctx context.Context, cfg Config) *Cluster {
	GinkgoHelper()
	c := &Cluster{
		AtEnd: cfg.Cleanup,
		base:  context.WithoutCancel(ctx), place: cfg.Place, client: cfg.Client,
		run:   []string{cephtest.RunPool(), cephtest.RunDataPool()},
		pools: map[meta.Pool]radosclient.Pool{}, hooks: map[hookAt]*standing{},
	}
	for _, a := range checkrun.Alignments {
		c.run = append(c.run, checkrun.AlignedPool(a))
	}
	if c.AtEnd == nil {
		c.AtEnd = func(fn func()) {
			GinkgoHelper()
			DeferCleanup(fn)
		}
	}
	if c.client == nil {
		c.client = shared{cephlink.Cluster()}
	}
	if c.place == nil {
		at := meta.Pool{Name: cephtest.RunPool(), NS: cephtest.Namespace()}
		c.place = func(p meta.Pool) meta.Pool {
			GinkgoHelper()
			if slices.Contains(c.run, p.Name) {
				Expect(p.NS).To(HavePrefix(at.NS+"."), "every spec of the run shares %s, and this spec has no such namespace in it", p.Name)
				return p
			}
			return meta.Pool{Name: at.Name, NS: at.NS + "." + path.Join(p.Name, p.NS)}
		}
	}
	c.lease = &lease{Cluster: c.Own(c.client)}
	c.Tap = cephtap.Until(c.lease, c.AtEnd)
	c.log = c.Record()
	c.AtEnd(c.finish)
	return c
}

func (c *Cluster) finish() {
	// The suite may hold the Cluster, in a variable of a container's, until the
	// process ends.
	defer c.log.Clear()
	defer c.empty()
	Expect(c.lease.end()).To(Succeed())
	c.mu.Lock()
	defer c.mu.Unlock()
	c.checkGiven()
	c.checkHung()
}

// removers is how many pools and shared pools' namespaces a spec's end empties
// at once.
const removers = 8

// empty removes what is stored in the spec's namespaces. The run's pools go
// with the run, but their room is needed before that.
func (c *Cluster) empty() {
	ctx, cancel := c.context()
	defer cancel()
	g, ctx := errgroup.WithContext(ctx)
	g.SetLimit(removers)
	own := map[string][]string{} // the namespaces in the run's own pools
	for at := range c.places.Range {
		at := at.(meta.Pool) //nolint:errcheck,forcetypeassert // own stores nothing else
		if at.Name == cephtest.RunPool() || at.Name == cephtest.RunDataPool() {
			own[at.Name] = append(own[at.Name], at.NS)
			continue
		}
		// The run's client may not list the whole of a pool it shares.
		g.Go(func() error { return cephlink.Empty(ctx, c.client, at.Name, at.NS) })
	}
	for pool, namespaces := range own {
		g.Go(func() error { return cephlink.EmptyEach(ctx, c.client, pool, namespaces) })
	}
	Expect(g.Wait()).To(Succeed(), "removing what the spec stored")
}

// Release is the cluster's, at which the Cluster encodes and decodes.
func (c *Cluster) Release() denc.Release {
	GinkgoHelper()
	return cephlink.Release()
}

// Place returns where on the cluster a pool is: a namespace that is the
// spec's own and goes with it, unless it has no name or is not in one of the
// run's pools.
func (c *Cluster) Place(pool, ns string) meta.Pool {
	at := c.place(meta.Pool{Name: pool, NS: ns})
	c.own(at)
	return at
}

// Pool opens a pool by the zone's name for it, as a gateway's handle on it:
// what the spec sends through it passes the tap. The spec's end closes it.
func (c *Cluster) Pool(ctx context.Context, pool, ns string) (radosclient.Pool, error) {
	at := c.Place(pool, ns)
	p, err := c.Tap.Pool(ctx, at.Name, at.NS)
	if err == nil {
		c.AtEnd(func() { Expect(p.Close()).To(Succeed()) })
	}
	return p, err
}

// PoolID is the id of the Ceph pool that holds the zone's pool, which a
// bucket index entry records.
func (c *Cluster) PoolID(pool string) int64 {
	GinkgoHelper()
	return c.direct(pool, "").ID()
}

// direct is a handle on the zone's pool that the tap does not see.
func (c *Cluster) direct(pool, ns string) radosclient.Pool {
	GinkgoHelper()
	at := c.Place(pool, ns)
	c.mu.Lock()
	defer c.mu.Unlock()
	if p, ok := c.pools[at]; ok {
		return p
	}
	p, err := c.lease.Pool(c.base, at.Name, at.NS)
	Expect(err).NotTo(HaveOccurred(), "opening %s, the zone's %s", at, meta.Pool{Name: pool, NS: ns})
	c.pools[at] = p
	return p
}

func (c *Cluster) context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(c.base, callLimit)
}

// At matches the operations on an object, for a pick of the tap.
func (c *Cluster) At(pool, ns, oid string) cephtap.Match {
	at := c.Place(pool, ns)
	return func(op cephtap.Op) bool { return op.Pool == at && op.OID == oid }
}

// standing is a function that BeforeWrite, AfterWrite or BeforeRead has hung on
// an object. The spec fails when it never ran, as what it was to stage never
// was.
type standing struct {
	hookAt
	at     types.CodeLocation
	stop   func()
	ran    atomic.Bool
	mayNot bool
}

// MayNotRun lets the spec pass though the function it hung last on the object
// never ran, as in a sweep over writes the gateway may not reach. The spec
// then asks for itself whether it did. A function hung before that one has to
// run still. The spec fails when none hangs there.
func (c *Cluster) MayNotRun(pool, ns, oid string) {
	GinkgoHelper()
	at := c.Place(pool, ns)
	c.mu.Lock()
	defer c.mu.Unlock()
	var last *standing
	for _, s := range c.hung {
		if s.pool == at && s.oid == oid {
			last = s
		}
	}
	Expect(last).NotTo(BeNil(), "no function hangs on %s", oid)
	last.mayNot = true
}

// BeforeWrite makes fn run before every later write to the object that a
// gateway sends, with the object as stored, nil when it does not exist, so
// that a spec can stage what the write meets: a racing writer's change, or
// the object gone. What fn leaves changed in the object is stored before the
// write goes. A nil fn ends it, as a second call replaces the first.
func (c *Cluster) BeforeWrite(pool, ns, oid string, fn func(o *Object)) {
	GinkgoHelper()
	at := hookAt{"before write", c.Place(pool, ns), oid}
	if fn == nil {
		c.hang(at, nil)
		return
	}
	c.hang(at, func(s *standing) func() {
		return c.Before(func(context.Context, cephtap.Op) {
			s.ran.Store(true)
			c.amend(pool, ns, oid, fn)
		}, cephtap.Writes, c.At(pool, ns, oid))
	})
}

// AfterWrite makes fn run after every later write to the object that a
// gateway sends and that succeeds, before the gateway hears of it, as if the
// object changed between the write and what the gateway does next. A nil fn
// ends it, as a second call replaces the first.
func (c *Cluster) AfterWrite(pool, ns, oid string, fn func()) {
	GinkgoHelper()
	at := hookAt{"after write", c.Place(pool, ns), oid}
	if fn == nil {
		c.hang(at, nil)
		return
	}
	c.hang(at, func(s *standing) func() {
		return c.After(func(_ context.Context, op cephtap.Op) {
			if op.Err == nil {
				s.ran.Store(true)
				fn()
			}
		}, cephtap.Writes, c.At(pool, ns, oid))
	})
}

// BeforeRead makes fn run before every later read of the object that a
// gateway sends. A nil fn ends it, as a second call replaces the first.
func (c *Cluster) BeforeRead(pool, ns, oid string, fn func()) {
	GinkgoHelper()
	at := hookAt{"before read", c.Place(pool, ns), oid}
	if fn == nil {
		c.hang(at, nil)
		return
	}
	c.hang(at, func(s *standing) func() {
		return c.Before(func(context.Context, cephtap.Op) {
			s.ran.Store(true)
			fn()
		}, cephtap.Reads, c.At(pool, ns, oid))
	})
}

// hang ends the function at at, and hangs another there unless hang is nil.
func (c *Cluster) hang(at hookAt, hang func(s *standing) (stop func())) {
	GinkgoHelper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if old := c.hooks[at]; old != nil {
		old.stop()
	}
	delete(c.hooks, at)
	if hang == nil {
		return
	}
	s := &standing{hookAt: at, at: types.NewCodeLocation(0)}
	s.stop = hang(s)
	c.hooks[at] = s
	c.hung = append(c.hung, s)
}

// checkHung fails the spec one of whose functions never ran.
func (c *Cluster) checkHung() {
	GinkgoHelper()
	var never []string
	for _, s := range c.hung {
		if !s.ran.Load() && !s.mayNot {
			never = append(never, fmt.Sprintf("the one %s of %s, hung at %s", s.kind, s.oid, s.at))
		}
	}
	Expect(never).To(BeEmpty(), "the spec's functions that never ran; MayNotRun is for one that may not")
}

// refusals are cephtap's, by error number.
var refusals = map[syscall.Errno]cephtap.Refusal{
	syscall.EIO: cephtap.EIO, syscall.ETIMEDOUT: cephtap.ETIMEDOUT, syscall.EPERM: cephtap.EPERM, syscall.ENOSPC: cephtap.ENOSPC,
}

// FailNextWrite refuses a gateway's next write to the object with errno: EIO,
// ETIMEDOUT, EPERM or, for a write that adds data, ENOSPC. Any other error
// number means something about the object, so have Ceph give it, from a state
// that earns it. The spec fails when no such write comes.
func (c *Cluster) FailNextWrite(pool, ns, oid string, errno syscall.Errno) {
	GinkgoHelper()
	why := refusal(errno)
	c.On(cephtap.Writes, c.At(pool, ns, oid)).Refuse(why)
}

// FailNextRead is FailNextWrite for a read.
func (c *Cluster) FailNextRead(pool, ns, oid string, errno syscall.Errno) {
	GinkgoHelper()
	why := refusal(errno)
	c.On(cephtap.Reads, c.At(pool, ns, oid)).Refuse(why)
}

func refusal(errno syscall.Errno) cephtap.Refusal {
	GinkgoHelper()
	why, ok := refusals[errno]
	Expect(ok).To(BeTrue(), "Ceph gives %v (%d) for what it finds, so stage that and let Ceph give it", errno, int(errno))
	return why
}
