//go:build integration

package checkcluster_test

import (
	"errors"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/checkcluster/internal/checkcluster"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/checkrun"
)

var _ = Describe("the sweep of dead runs", Label("integration"), func() {
	It("removes an old run's pools and client once nothing of the run lives", func(ctx SpecContext) {
		c, err := checkcluster.Connect(ctx, cephtest.Conf())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		// Runs may be on the cluster, whose leases the sweep has to see.
		l, err := c.Locks()
		Expect(err).NotTo(HaveOccurred())
		old, young := checkrun.NewRun(time.Now().Add(-4*time.Hour)), checkrun.NewRun(time.Now())
		// Those runs sweep too, and would take the old one's pools.
		end, err := l.Lease(old)
		Expect(err).NotTo(HaveOccurred())
		for _, run := range []string{old, young} {
			Expect(c.Open(ctx, run, GinkgoT().TempDir())).To(Succeed())
			DeferCleanup(c.Remove, run)
		}
		names := func(run string) []any {
			return []any{checkrun.MetaPool(run), checkrun.DataPool(run), checkrun.Client(run)}
		}

		Expect(c.Sweep(ctx, l)).NotTo(ContainElement(HavePrefix(old)), "the run lives")
		Expect(c.Names(ctx)).To(ContainElements(names(old)...))

		Expect(end()).To(Succeed())
		Eventually(ctx, func(g Gomega) {
			_, err := c.Sweep(ctx, l)
			g.Expect(err).NotTo(HaveOccurred())
			left, err := c.Names(ctx)
			g.Expect(err).NotTo(HaveOccurred())
			g.Expect(left).NotTo(ContainElement(ContainSubstring(old)), "another run may be at it")
			g.Expect(left).To(ContainElements(names(young)...))
		}).Should(Succeed())
	}, SpecTimeout(time.Minute))
})

var _ = Describe("the pools with an alignment", Label("integration"), func() {
	It("are made once, and hold what a run wrote in its own namespaces until its end", func(ctx SpecContext) {
		c, err := checkcluster.Connect(ctx, cephtest.Conf())
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(c.Close)
		l, release := checkcluster.NewLocks(GinkgoT().TempDir()), filepath.Base(filepath.Dir(cephtest.Conf()))
		root := cephtest.ModuleRelative(".")
		made := make(chan error)
		for range 2 {
			go func() { made <- c.Align(ctx, l, release, root) }()
		}
		for range 2 {
			Eventually(made).WithContext(ctx).Should(Receive(BeNil()))
		}

		// what each run's client stores, and where it may not
		at := func(run, name string) string { return checkrun.Namespace(run, name) }
		clients := map[string]radosclient.Cluster{}
		first, second := checkrun.NewRun(time.Now()), checkrun.NewRun(time.Now())
		for _, run := range []string{first, second} {
			dir := GinkgoT().TempDir()
			Expect(c.Open(ctx, run, dir)).To(Succeed())
			DeferCleanup(c.Remove, run)
			client, err := goceph.Connect(ctx, goceph.Config{ConfigFile: filepath.Join(dir, "ceph.conf"), Name: checkrun.Client(run)})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(client.Close)
			clients[run] = client
		}
		write := func(run string, alignment uint64, ns string) error {
			GinkgoHelper()
			p, err := clients[run].Pool(ctx, checkrun.AlignedPool(alignment), ns)
			Expect(err).NotTo(HaveOccurred())
			Expect(p.RequiredAlignment(ctx)).To(Equal(alignment))
			var errs []error
			for oid, locator := range map[string]string{"o": "", "m___k": "m__k"} { // the second as the head of the key _k has it
				var w radosclient.WriteOp
				w.WriteFull(make([]byte, alignment))
				_, err := p.WithLocator(locator).Write(ctx, oid, &w, 0)
				errs = append(errs, err)
			}
			return errors.Join(errs...)
		}
		for _, a := range checkrun.Alignments {
			for _, run := range []string{first, second} {
				Expect(write(run, a, at(run, "a"))).To(Succeed())
				Expect(write(run, a, at(run, "b.c"))).To(Succeed())
			}
			for _, ns := range []string{"", "a", at(second, "a")} {
				Expect(write(first, a, ns)).To(MatchError(radosclient.ErrPermission), "namespace %q", ns)
			}
		}

		stored := func(run string) (n int) {
			GinkgoHelper()
			for _, a := range checkrun.Alignments {
				for _, name := range []string{"a", "b.c"} {
					p, err := c.Pool(ctx, checkrun.AlignedPool(a), at(run, name))
					Expect(err).NotTo(HaveOccurred())
					Expect(p.ListObjects(ctx, func(string, string) error { n++; return nil })).To(Succeed())
				}
			}
			return n
		}
		Expect(stored(first)).To(Equal(12))
		left, lerr := checkcluster.Left(cephtest.Conf(), first)
		Expect(lerr).NotTo(HaveOccurred())
		Expect(left).To(HaveLen(12))
		Expect(c.Remove(ctx, first)).To(Succeed())
		Expect(stored(first)).To(BeZero())
		Expect(stored(second)).To(Equal(12), "another run's stays")
		Expect(checkcluster.RemoveAll(cephtest.Conf(), left)).To(Succeed(), "for a sweep that listed them before they went")
	}, SpecTimeout(3*time.Minute))
})
