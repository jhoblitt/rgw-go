//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"syscall"
	"time"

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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// countingCluster is the run's cluster for a store a spec opens itself, whose
// required-release reads and pool handles it counts.
type countingCluster struct {
	radosclient.Cluster
	releaseReads int
	opened       []*countingPool
}

func (c *countingCluster) RequiredOSDRelease(ctx context.Context) (string, error) {
	c.releaseReads++
	return c.Cluster.RequiredOSDRelease(ctx)
}

func (c *countingCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	cp := &countingPool{Pool: p}
	c.opened = append(c.opened, cp)
	return cp, nil
}

// countingPool counts Close calls on a pool handle.
type countingPool struct {
	radosclient.Pool
	closes int
}

func (p *countingPool) Close() error {
	p.closes++
	return p.Pool.Close()
}

var _ = Describe("the driver", cephtest.CheckCluster, func() {
	// control is the control pool seedRookZone's zone names.
	const control = "ceph-objectstore.rgw.control"
	var (
		c       *site
		ids     rookZone
		cluster *countingCluster
		opts    *cephconf.Options
	)

	// open is driver.Open on cluster, which the site's own Open would not take.
	// The spec's end closes the store.
	open := func(ctx context.Context, opts *cephconf.Options, o driver.Options) (*driver.Store, error) {
		s, err := driver.Open(ctx, cluster, opts, o)
		if err == nil {
			DeferCleanup(s.Close)
		}
		return s, err
	}
	BeforeEach(func(ctx SpecContext) {
		c = newSite(ctx)
		ids = seedRookZone(c, "ceph-objectstore", true)
		cluster = &countingCluster{Cluster: c.Tap}
		opts = c.options(map[string]string{"rgw_num_control_oids": "8"})
	})

	Describe("Open", func() {
		It("detects the release from the cluster's required OSD release", func(ctx SpecContext) {
			s, err := open(ctx, opts, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Release()).To(Equal(cephlink.Release()))
			Expect(cluster.releaseReads).To(Equal(1))
		})

		It("honors a release override without reading the cluster's", func(ctx SpecContext) {
			s, err := open(ctx, opts, driver.Options{Release: new(cephlink.Release())})
			Expect(err).NotTo(HaveOccurred())
			Expect(s.Release()).To(Equal(cephlink.Release()))
			Expect(cluster.releaseReads).To(BeZero())
		})

		It("fails when the required release cannot be read", func(ctx SpecContext) {
			gone, err := goceph.Connect(ctx, cephlink.Config())
			Expect(err).NotTo(HaveOccurred())
			Expect(gone.Close()).To(Succeed())
			cluster = &countingCluster{Cluster: gone}
			_, err = open(ctx, opts, driver.Options{})
			Expect(err).To(MatchError(radosclient.ErrClosed))
			Expect(err).To(MatchError(ContainSubstring("reading the required osd release")))
			Expect(cluster.releaseReads).To(Equal(1))
		})

		DescribeTable("fails when an option naming the zone or its root pools cannot be read",
			func(ctx SpecContext, option string) {
				root := c.Place(meta.RootPool, "").String()
				m := cephconf.MapGetter{
					"rgw_realm": "", "rgw_realm_id": "", "rgw_zonegroup": "", "rgw_zonegroup_id": "",
					"rgw_zone": "ceph-objectstore", "rgw_zone_id": "", "rgw_region": "", "rgw_region_root_pool": root,
					"rgw_realm_root_pool": root, "rgw_zonegroup_root_pool": root, "rgw_zone_root_pool": root, "rgw_period_root_pool": root,
				}
				delete(m, option)
				_, err := open(ctx, cephconf.NewOptions(m), driver.Options{})
				Expect(err).To(MatchError(cephconf.ErrUnknownOption))
				Expect(err).To(MatchError(ContainSubstring(option)))
			},
			Entry("rgw_realm", "rgw_realm"),
			Entry("rgw_realm_id", "rgw_realm_id"),
			Entry("rgw_zonegroup", "rgw_zonegroup"),
			Entry("rgw_zonegroup_id", "rgw_zonegroup_id"),
			Entry("rgw_zone", "rgw_zone"),
			Entry("rgw_zone_id", "rgw_zone_id"),
			Entry("rgw_region", "rgw_region"),
			Entry("rgw_region_root_pool", "rgw_region_root_pool"),
			Entry("rgw_realm_root_pool", "rgw_realm_root_pool"),
			Entry("rgw_zonegroup_root_pool", "rgw_zonegroup_root_pool"),
			Entry("rgw_zone_root_pool", "rgw_zone_root_pool"),
			Entry("rgw_period_root_pool", "rgw_period_root_pool"),
		)

		It("opens the root pool once for its four options, the control pool and the gc pool, and closes them with Close", func(ctx SpecContext) {
			s, err := open(ctx, opts, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			Expect(cluster.opened).To(HaveLen(3))
			Expect(poolOf(cluster.opened[0])).To(Equal(c.Place(meta.RootPool, "")))
			Expect(poolOf(cluster.opened[1])).To(Equal(c.Place(control, "")))
			Expect(poolOf(cluster.opened[2])).To(Equal(c.Place("ceph-objectstore.rgw.log", "gc")))
			Expect(s.Close()).To(Succeed())
			for _, p := range cluster.opened {
				Expect(p.closes).To(Equal(1), p.Name())
			}
		})

		It("refuses to start on a gc pool it cannot open, closing what it opened", func(ctx SpecContext) {
			editRoot(c, meta.ZoneInfoOID(ids.zoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) { z.GCPool = meta.Pool{Name: cephsite.NoPool.Name, NS: "gc"} })
			_, err := open(ctx, c.options(nil), driver.Options{})
			Expect(err).To(MatchError(radosclient.ErrNotFound))
			Expect(err).To(MatchError(ContainSubstring(cephsite.NoPool.Name + ":gc")))
			for _, p := range cluster.opened {
				Expect(p.closes).To(Equal(1), p.Name())
			}
		})

		It("creates the control objects in the zone's control pool", func(ctx SpecContext) {
			_, err := open(ctx, opts, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			for i := range 8 {
				Expect(c.Object(control, "", fmt.Sprintf("notify.%d", i))).NotTo(BeNil(), "notify.%d", i)
			}
		})

		It("creates as many control objects as rgw_num_control_oids names", func(ctx SpecContext) {
			_, err := open(ctx, c.options(map[string]string{"rgw_num_control_oids": "0"}), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			Expect(c.Object(control, "", "notify")).NotTo(BeNil(), "0 is the single legacy object")
			Expect(c.Object(control, "", "notify.0")).To(BeNil())
		})

		It("fails naming the control pool it cannot open, and closes the pools it opened", func(ctx SpecContext) {
			editRoot(c, meta.ZoneInfoOID(ids.zoneID), meta.DecodeZoneParams, func(z *meta.ZoneParams) { z.ControlPool = cephsite.NoPool })
			_, err := open(ctx, c.options(nil), driver.Options{})
			Expect(err).To(MatchError(radosclient.ErrNotFound))
			Expect(err).To(MatchError(ContainSubstring(cephsite.NoPool.Name)))
			Expect(cluster.opened).To(HaveLen(1))
			Expect(cluster.opened[0].closes).To(Equal(1))
		})

		It("fails naming a control object it cannot create, and closes the pools it opened", func(ctx SpecContext) {
			c.On(cephtap.Writes, c.At(control, "", "notify.5")).Refuse(cephtap.ENOSPC)
			_, err := open(ctx, opts, driver.Options{})
			Expect(err).To(MatchError(ContainSubstring(syscall.ENOSPC.Error())))
			Expect(err).To(MatchError(ContainSubstring("notify.5")))
			Expect(cluster.opened).To(HaveLen(2))
			Expect(cluster.opened[0].closes).To(Equal(1))
			Expect(cluster.opened[1].closes).To(Equal(1))
		})

		It("closes the pools it opened when the zone does not resolve", func(ctx SpecContext) {
			_, err := open(ctx, c.options(map[string]string{"rgw_realm": "", "rgw_zonegroup": "", "rgw_zone": "missing"}), driver.Options{})
			Expect(err).To(MatchError(driver.ErrNoZone))
			Expect(cluster.opened).To(HaveLen(1))
			Expect(cluster.opened[0].closes).To(Equal(1))
		})

		It("fails naming a driver option it cannot read, and closes the pools it opened", func(ctx SpecContext) {
			_, err := open(ctx, c.options(map[string]string{"rgw_bucket_quota_ttl": "lots"}), driver.Options{})
			Expect(err).To(MatchError(ContainSubstring("rgw_bucket_quota_ttl")))
			Expect(cluster.opened).To(HaveLen(1))
			Expect(cluster.opened[0].closes).To(Equal(1))
		})

		It("fails on an rgw_lifecycle_work_time that does not scan, naming it, and closes the pools it opened", func(ctx SpecContext) {
			_, err := open(ctx, c.options(map[string]string{"rgw_lifecycle_work_time": "01:00 - 06:00"}), driver.Options{})
			Expect(err).To(MatchError(ContainSubstring(`rgw_lifecycle_work_time: "01:00 - 06:00"`)))
			Expect(cluster.opened).To(HaveLen(1))
			Expect(cluster.opened[0].closes).To(Equal(1))
		})

		It("opens on an rgw_lifecycle_work_time that does not scan when the lifecycle threads are off, as radosgw never reads it then", func(ctx SpecContext) {
			_, err := open(ctx, c.options(map[string]string{"rgw_enable_lc_threads": "false", "rgw_lifecycle_work_time": "01:00 - 06:00"}), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
		})
	})

	Context("once open", func() {
		var s *driver.Store
		BeforeEach(func(ctx SpecContext) {
			var err error
			s, err = open(ctx, opts, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
		})

		It("gives an Env whose every store is itself and whose options are Open's", func() {
			env := s.Env()
			Expect([]any{
				env.Zone, env.Users, env.Accounts, env.UsageReader, env.BucketAdmin, env.Realms,
				env.Buckets, env.Objects, env.Multipart, env.Stats, env.Usage, env.Metadata, env.MFA, env.Lifecycle, env.Layout,
			}).To(HaveEach(BeIdenticalTo(s)))
			Expect(env.Conf).To(BeIdenticalTo(opts))
			Expect(env.Authz).To(BeNil(), "authz is the caller's")
			Expect(env.Metrics).To(BeNil(), "metrics are the caller's")
			Expect(env.HostID).To(BeEmpty(), "the host id is the caller's")
		})

		It("files a bucket's lifecycle entry on its shard in the zone's lc pool, locked under a cookie of its own", func(ctx SpecContext) {
			const lcPool, lcNS, shard = "ceph-objectstore.rgw.log", "lc", "lc.17"
			rec := &op.BucketRecord{Info: meta.BucketInfo{Bucket: meta.BucketID{Name: "b", Marker: "m"}}}
			var cookies []string
			c.BeforeWrite(lcPool, lcNS, shard, func(*cephstate.Object) {
				for _, l := range c.Locks(lcPool, lcNS, shard, "lc_process") {
					cookies = append(cookies, l.Cookie)
				}
			})
			Expect(s.SetEntry(ctx, rec)).To(Succeed())
			Expect(c.Object(lcPool, lcNS, shard).Omap).To(HaveKey(":b:m"))
			Expect(s.RemoveEntry(ctx, rec)).To(Succeed())
			Expect(c.Object(lcPool, lcNS, shard).Omap).NotTo(HaveKey(":b:m"))
			other, err := open(ctx, opts, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			Expect(other.SetEntry(ctx, rec)).To(Succeed())
			Expect(cookies).To(HaveLen(3))
			Expect(cookies[0]).To(MatchRegexp(`^[A-Za-z0-9_-]{15}$`), "RGWLC's 15 characters of gen_rand_alphanumeric")
			Expect(cookies[1]).To(Equal(cookies[0]), "one cookie for the life of the Store")
			Expect(cookies[2]).NotTo(Equal(cookies[0]), "another Store draws its own, as another gateway process does")
		})

		Describe("Run", func() {
			// run starts s.Run on a context the spec cancels, and returns that
			// cancel and the channel Run's result arrives on.
			run := func(ctx context.Context) (context.CancelFunc, <-chan error) {
				runCtx, cancel := context.WithCancel(ctx)
				DeferCleanup(cancel)
				done := make(chan error, 1)
				go func() { done <- s.Run(runCtx) }()
				return cancel, done
			}

			It("runs workers until the context ends and stops them together", func(ctx SpecContext) {
				var logs bytes.Buffer
				DeferCleanup(driver.CaptureLog(&logs))
				started := make(chan struct{}, 2)
				stopped := make(chan string, 2)
				for _, name := range []string{"a", "b"} {
					s.AddWorker(name, func(ctx context.Context) error {
						started <- struct{}{}
						<-ctx.Done()
						stopped <- name
						return ctx.Err()
					})
				}
				cancel, done := run(ctx)
				Eventually(started).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(HaveLen(2))
				Consistently(done).WithTimeout(50 * time.Millisecond).WithPolling(5 * time.Millisecond).ShouldNot(Receive())
				cancel()
				Eventually(done).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(Receive(Succeed()))
				Expect([]string{<-stopped, <-stopped}).To(ConsistOf("a", "b"), "every worker saw its context end")
				Expect(logs.String()).To(And(
					ContainSubstring(`"msg":"worker started","worker":"a"`),
					ContainSubstring(`"msg":"worker started","worker":"b"`),
				))
			})

			It("panics on a worker added once Run has started, naming the worker", func(ctx SpecContext) {
				started := make(chan struct{})
				s.AddWorker("a", func(ctx context.Context) error {
					close(started)
					<-ctx.Done()
					return ctx.Err()
				})
				cancel, done := run(ctx)
				Eventually(started).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(BeClosed())
				Expect(func() { s.AddWorker("late", func(context.Context) error { return nil }) }).
					To(PanicWith(ContainSubstring(`"late"`)))
				cancel()
				Eventually(done).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(Receive(Succeed()))
			})

			It("propagates a worker failure and cancels the others", func(ctx SpecContext) {
				boom := errors.New("boom")
				canceled := make(chan error, 1)
				s.AddWorker("a", func(context.Context) error { return boom })
				s.AddWorker("b", func(ctx context.Context) error {
					<-ctx.Done()
					canceled <- ctx.Err()
					return ctx.Err()
				})
				_, done := run(ctx)
				var err error
				Eventually(done).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(Receive(&err))
				Expect(err).To(MatchError(boom))
				Expect(err).To(MatchError(ContainSubstring("worker a")), "the error names the worker")
				Expect(canceled).To(Receive(MatchError(context.Canceled)), "worker b's context")
			})

			It("reports a worker's own timeout rather than taking it for its context ending", func(ctx SpecContext) {
				s.AddWorker("a", func(context.Context) error { return fmt.Errorf("flush: %w", context.DeadlineExceeded) })
				_, done := run(ctx)
				Eventually(done).WithTimeout(soon).WithPolling(5 * time.Millisecond).
					Should(Receive(MatchError(context.DeadlineExceeded)))
			})

			It("keeps a watch on every control object until its context ends", func(ctx SpecContext) {
				watchers := driver.Watchers(ctx, c.Cluster, control)
				cancel, done := run(ctx)
				for i := range 8 {
					oid := fmt.Sprintf("notify.%d", i)
					Eventually(func() int { return watchers(oid) }).
						WithTimeout(soon).WithPolling(time.Millisecond).Should(Equal(1), oid)
				}
				cancel()
				Eventually(done).WithTimeout(soon).WithPolling(5 * time.Millisecond).Should(Receive(Succeed()))
				for i := range 8 {
					Expect(watchers(fmt.Sprintf("notify.%d", i))).To(BeZero(), "notify.%d", i)
				}
			})
		})
	})
})
