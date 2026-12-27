//go:build integration

package driver

import (
	"context"
	"errors"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// cacheGateway is a gateway's metadata objects, with a tap of its own.
type cacheGateway struct {
	*sysobjs
	tap *cephtap.Tap
	// again lets the gateway register a lost control watch again.
	again chan struct{}
}

// openCacheGateway opens a gateway on c's site, its cache off until watch.
func openCacheGateway(ctx context.Context, c *cephstate.Cluster) *cacheGateway {
	GinkgoHelper()
	g := &cacheGateway{tap: cephtap.New(c.Direct), again: make(chan struct{})}
	g.tap.Join(c.Tap)
	pools := newPoolCache(g.tap)
	DeferCleanup(pools.closeAll)
	params := meta.ZoneParams{DomainRoot: c.Place("zone.rgw.meta", "root"), ControlPool: c.Place("zone.rgw.control", "")}
	var err error
	g.sysobjs, err = openSysObj(ctx, pools, params, options{cacheEnabled: true, cacheLRUSize: 100, numControlOIDs: 1, maxNotifyRetries: 2}, cephlink.Release())
	Expect(err).NotTo(HaveOccurred())
	g.notify.sleep = func(ctx context.Context, _ time.Duration) error {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-g.again:
			return nil
		}
	}
	return g
}

// watch registers the gateway's control watches, which puts its cache on, and
// keeps them to the spec's end.
func (g *cacheGateway) watch(ctx context.Context) {
	GinkgoHelper()
	runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	done := make(chan error, 1)
	go func() { done <- g.notify.run(runCtx) }()
	DeferCleanup(func() {
		cancel()
		Eventually(done).WithTimeout(soon).Should(Receive())
	})
	g.cacheIs(true)
}

func (g *cacheGateway) cacheIs(on bool) {
	GinkgoHelper()
	Eventually(func() bool { return cacheEnabled(g.cache) }).WithTimeout(soon).WithPolling(time.Millisecond).Should(Equal(on), "the cache is on")
}

// refuseNotifies has the gateway's notifies time out, retries included.
func (g *cacheGateway) refuseNotifies() {
	GinkgoHelper()
	g.tap.On(cephtap.Is(cephtap.KindNotify)).Every().Refuse(cephtap.ETIMEDOUT)
}

// A gateway may keep what a read returned only when nothing invalidated the
// record while the read was under way. Each spec holds the answer of a request
// of the first gateway's on its way back from RADOS, changes the record, and
// then lets the gateway have the answer.
var _ = Describe("a metadata record changed while a request for it is under way", cephtest.CheckCluster, func() {
	var (
		c             *cephstate.Cluster
		first, second *cacheGateway
		obj           sysObj
	)
	BeforeEach(func(ctx SpecContext) {
		c = cephstate.New(ctx, cephstate.Config{})
		first, second = openCacheGateway(ctx, c), openCacheGateway(ctx, c)
		obj = sysObj{pool: c.Place("zone.rgw.meta", "root"), oid: "plain"}
		second.watch(ctx)
	})
	write := func(ctx context.Context, g *cacheGateway, data string, v *objv) {
		GinkgoHelper()
		Expect(g.write(ctx, obj, []byte(data), nil, false, time.Time{}, v)).Error().NotTo(HaveOccurred())
	}
	remove := func(ctx context.Context, g *cacheGateway) {
		GinkgoHelper()
		Expect(g.remove(ctx, obj, nil)).To(Succeed())
	}
	const gone = "404"
	// read is what the gateway reads of the record, gone for none.
	read := func(ctx context.Context, g *cacheGateway) string {
		GinkgoHelper()
		res, err := g.read(ctx, obj, readParams{data: true, objv: &objv{}})
		if errors.Is(err, radosclient.ErrNotFound) {
			return gone
		}
		Expect(err).NotTo(HaveOccurred())
		return string(res.data)
	}
	// answered runs meanwhile once the first gateway's next request of the kind
	// has landed on the record, before the gateway has its answer.
	answered := func(kind cephtap.Match, meanwhile func(ctx context.Context)) {
		first.tap.On(kind, cephtap.Object(obj.oid)).After(func(ctx context.Context, _ cephtap.Op) { meanwhile(ctx) }).Send()
	}
	reads := func() int { return c.Reads("zone.rgw.meta", "root", obj.oid) }
	version := func() *objv { return &objv{write: newWriteVersion()} }

	It("answers the read and is not cached, when another gateway wrote it", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		answered(cephtap.Reads, func(ctx context.Context) { write(ctx, second, "new", version()) })
		Expect(read(ctx, first)).To(Equal("old"), "the answer of the request that sent the read")
		Expect(read(ctx, first)).To(Equal("new"))
	})

	It("answers the read and is not cached, when the cache comes on after another gateway's write", func(ctx SpecContext) {
		write(ctx, second, "old", version())
		answered(cephtap.Reads, func(ctx context.Context) {
			write(ctx, second, "new", version())
			first.watch(ctx)
		})
		Expect(read(ctx, first)).To(Equal("old"))
		Expect(read(ctx, first)).To(Equal("new"))
	})

	It("is not cached when another gateway removed it", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		answered(cephtap.Reads, func(ctx context.Context) { remove(ctx, second) })
		Expect(read(ctx, first)).To(Equal("old"))
		Expect(read(ctx, first)).To(Equal(gone))
	})

	It("is not cached as missing when another gateway made it", func(ctx SpecContext) {
		first.watch(ctx)
		answered(cephtap.Reads, func(ctx context.Context) { write(ctx, second, "new", version()) })
		Expect(read(ctx, first)).To(Equal(gone))
		Expect(read(ctx, first)).To(Equal("new"))
	})

	It("is not cached when the gateway lost a watch before the write and had it back after", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		answered(cephtap.Reads, func(ctx context.Context) {
			control := first.notify.pick(normalName(obj.pool, obj.oid))
			c.Remove("zone.rgw.control", "", control)
			first.cacheIs(false)
			write(ctx, second, "new", version())
			c.Put("zone.rgw.control", "", control, nil)
			first.again <- struct{}{}
			first.cacheIs(true)
		})
		Expect(read(ctx, first)).To(Equal("old"))
		Expect(read(ctx, first)).To(Equal("new"))
	})

	for what, own := range map[string]struct {
		change func(ctx context.Context)
		left   string
	}{
		"wrote":   {func(ctx context.Context) { write(ctx, first, "new", version()) }, "new"},
		"removed": {func(ctx context.Context) { remove(ctx, first) }, gone},
	} {
		It("is not cached when the gateway itself "+what+" it and no notify went out", func(ctx SpecContext) {
			first.watch(ctx)
			write(ctx, second, "old", version())
			first.refuseNotifies()
			answered(cephtap.Reads, own.change)
			Expect(read(ctx, first)).To(Equal("old"))
			Expect(read(ctx, first)).To(Equal(own.left))
		})
	}

	It("is not cached without an attr that the gateway itself set meanwhile, when no notify went out", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		first.refuseNotifies()
		answered(cephtap.Reads, func(ctx context.Context) {
			Expect(first.setAttrs(ctx, obj, map[string][]byte{"user.rgw.acl": {1}}, nil, false, nil)).To(Succeed())
		})
		attrs := func() map[string][]byte {
			res, err := first.read(ctx, obj, readParams{data: true, attrs: true})
			Expect(err).NotTo(HaveOccurred())
			return res.attrs
		}
		Expect(attrs()).To(BeEmpty())
		Expect(attrs()).To(HaveKey("user.rgw.acl"))
	})

	It("is cached as neither of two writes of the gateway's own left it when the first to land is put last", func(ctx SpecContext) {
		first.watch(ctx)
		first.refuseNotifies()
		answered(cephtap.Writes, func(ctx context.Context) { write(ctx, first, "later", version()) })
		write(ctx, first, "earlier", version())
		Expect(read(ctx, first)).To(Equal("later"))
	})

	It("is cached as neither of two writes of the gateway's own left it when the last to land is put last", func(ctx SpecContext) {
		first.watch(ctx)
		first.refuseNotifies()
		first.tap.On(cephtap.Writes, cephtap.Object(obj.oid)).
			Before(func(ctx context.Context, _ cephtap.Op) { write(ctx, first, "earlier", version()) }).Send()
		write(ctx, first, "later", version())
		Expect(read(ctx, first)).To(Equal("later"))
	})

	It("is not cached as the gateway wrote it when another gateway wrote it before the put", func(ctx SpecContext) {
		first.watch(ctx)
		first.refuseNotifies()
		answered(cephtap.Writes, func(ctx context.Context) { write(ctx, second, "theirs", version()) })
		write(ctx, first, "ours", version())
		Expect(read(ctx, first)).To(Equal("theirs"))
	})

	It("is not cached as a read found it before a write of the gateway's own landed, when another gateway's notify crossed the write", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		sent := first.tap.On(cephtap.Writes, cephtap.Object(obj.oid)).Hold()
		wrote := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(wrote)
			write(ctx, first, "ours", version())
		}()
		held := sent.Next(ctx)
		write(ctx, second, "theirs", version())
		first.refuseNotifies()
		answered(cephtap.Reads, func(ctx context.Context) {
			held.Send()
			Eventually(ctx, wrote).Should(BeClosed())
		})
		Expect(read(ctx, first)).To(Equal("theirs"))
		Expect(read(ctx, first)).To(Equal("ours"))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("is not cached with an attr that another write of the gateway's own has taken away since", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		first.refuseNotifies()
		answered(cephtap.Writes, func(ctx context.Context) { write(ctx, first, "later", version()) })
		Expect(first.setAttrs(ctx, obj, map[string][]byte{"user.rgw.acl": {1}}, nil, false, nil)).To(Succeed())
		res, err := first.read(ctx, obj, readParams{data: true, attrs: true})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(res.data)).To(Equal("later"))
		Expect(res.attrs).To(BeEmpty())
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	for what, own := range map[string]func(ctx context.Context, v *objv) error{
		"writes": func(ctx context.Context, v *objv) error {
			_, err := first.write(ctx, obj, []byte("new"), map[string][]byte{"user.rgw.acl": {1}}, false, time.Time{}, v)
			return err
		},
		"sets an attr of": func(ctx context.Context, v *objv) error {
			return first.setAttrs(ctx, obj, map[string][]byte{"user.rgw.acl": {1}}, nil, false, v)
		},
	} {
		for of, ver := range map[string]uint64{"an older version": 5, "the version it has": 9} {
			It("is served as the gateway left it when it "+what+" the record under "+of+" and no notify went out", func(ctx SpecContext) {
				first.watch(ctx)
				write(ctx, second, "old", &objv{write: meta.ObjVersion{Ver: 9, Tag: "t"}})
				Expect(read(ctx, first)).To(Equal("old"))
				first.refuseNotifies()
				Expect(own(ctx, &objv{read: meta.ObjVersion{Ver: 9, Tag: "t"}, write: meta.ObjVersion{Ver: ver, Tag: "t"}})).To(Succeed())
				n := reads()
				v := &objv{}
				res, err := first.read(ctx, obj, readParams{data: true, attrs: true, objv: v})
				Expect(err).NotTo(HaveOccurred())
				Expect(res.attrs).To(HaveKey("user.rgw.acl"))
				Expect(v.read).To(Equal(meta.ObjVersion{Ver: ver, Tag: "t"}))
				want := 0
				if ver < 9 {
					want = 1
				}
				Expect(reads()-n).To(Equal(want), "only a version that goes down costs a read")
			}, NodeTimeout(time.Minute), GracePeriod(time.Second))
		}
	}

	It("is served right again once a read past an entry of a higher version found it", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, first, "stale", &objv{write: meta.ObjVersion{Ver: 9, Tag: "t"}})
		Expect(read(ctx, first)).To(Equal("stale"))
		second.refuseNotifies()
		write(ctx, second, "restored", &objv{write: meta.ObjVersion{Ver: 5, Tag: "t"}})
		info, _, err := first.readMiss(ctx, obj, normalName(obj.pool, obj.oid), readParams{data: true, objv: &objv{}})
		Expect(err).NotTo(HaveOccurred())
		Expect(string(info.data)).To(Equal("restored"))
		Expect(read(ctx, first)).To(Equal("restored"))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("is served as the newer of two reads found it when the older read's answer comes last, before the notify", func(ctx SpecContext) {
		first.watch(ctx)
		v := version()
		write(ctx, second, "old", v)
		notify := second.tap.On(cephtap.Is(cephtap.KindNotify)).Hold()
		wrote := make(chan struct{})
		answered(cephtap.Reads, func(ctx context.Context) {
			go func() {
				defer GinkgoRecover()
				defer close(wrote)
				write(context.WithoutCancel(ctx), second, "new", v)
			}()
			held := notify.Next(ctx)
			DeferCleanup(func() {
				held.Send()
				Eventually(wrote).WithTimeout(soon).Should(BeClosed())
			})
			Expect(read(ctx, first)).To(Equal("new"))
		})
		Expect(read(ctx, first)).To(Equal("old"))
		Expect(read(ctx, first)).To(Equal("new"))
	})

	It("is cached when another record was invalidated meanwhile", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		answered(cephtap.Reads, func(ctx context.Context) {
			Expect(second.write(ctx, sysObj{pool: obj.pool, oid: "other"}, nil, nil, false, time.Time{}, nil)).Error().NotTo(HaveOccurred())
		})
		Expect(read(ctx, first)).To(Equal("old"))
		n := reads()
		Expect(read(ctx, first)).To(Equal("old"))
		Expect(reads()).To(Equal(n))
	})

	It("costs a hit nothing, a miss one read, and a write itself and its notify", func(ctx SpecContext) {
		first.watch(ctx)
		write(ctx, second, "old", version())
		sent := first.tap.Record()
		kinds := func() (all []cephtap.Kind) {
			for _, o := range sent.Ops() {
				all = append(all, o.Kind)
			}
			sent.Clear()
			return slices.Clip(all)
		}
		read(ctx, first)
		Expect(kinds()).To(Equal([]cephtap.Kind{cephtap.KindRead}))
		read(ctx, first)
		Expect(kinds()).To(BeEmpty())
		write(ctx, first, "new", version())
		Expect(kinds()).To(Equal([]cephtap.Kind{cephtap.KindWrite, cephtap.KindNotify}))
		Expect(first.cache.underWay).To(BeEmpty())
	})
})
