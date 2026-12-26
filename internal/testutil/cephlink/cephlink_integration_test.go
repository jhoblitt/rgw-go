//go:build integration

package cephlink_test

import (
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("a spec's namespace", cephtest.CheckCluster, Ordered, func() {
	var ns string
	// in is the namespace in one of the run's pools.
	in := func(ctx SpecContext, pool string) radosclient.Pool {
		GinkgoHelper()
		p, err := cephlink.Cluster().Pool(ctx, pool, ns)
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(p.Close)
		return p
	}

	It("is the spec's in each of the run's pools", func(ctx SpecContext) {
		ns = cephlink.Namespace()
		for _, pool := range []string{cephtest.RunPool(), cephtest.RunDataPool()} {
			var w radosclient.WriteOp
			w.WriteFull([]byte("x"))
			_, err := in(ctx, pool).Write(ctx, "o", &w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
		}
	})

	It("is empty in each once that spec is over", func(ctx SpecContext) {
		for _, pool := range []string{cephtest.RunPool(), cephtest.RunDataPool()} {
			Expect(in(ctx, pool).ListObjects(ctx, func(oid, _ string) error {
				Fail(pool + " still has " + oid)
				return nil
			})).To(Succeed())
		}
	})
})

var _ = Describe("EmptyOf", cephtest.CheckCluster, func() {
	It("empties a namespace and those of its site, and no other", func(ctx SpecContext) {
		c, mine, other := cephlink.Cluster(), cephlink.Namespace(), cephlink.Namespace()
		stored := func() (left []string) {
			GinkgoHelper()
			for _, ns := range []string{mine, mine + ".log", other, other + "." + mine} {
				p, err := c.Pool(ctx, cephtest.RunPool(), ns)
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(p.Close)
				Expect(p.ListObjects(ctx, func(string, string) error { left = append(left, ns); return nil })).To(Succeed())
			}
			return left
		}
		for _, ns := range []string{mine, mine + ".log", other, other + "." + mine} {
			p, err := c.Pool(ctx, cephtest.RunPool(), ns)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(p.Close)
			w := radosclient.NewWriteOp()
			w.WriteFull([]byte("x"))
			_, err = p.Write(ctx, "o", w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
		}
		Expect(stored()).To(HaveLen(4))
		Expect(cephlink.EmptyOf(ctx, c, cephtest.RunPool(), []string{mine})).To(Succeed())
		Expect(stored()).To(ConsistOf(other, other+"."+mine))
		Expect(cephlink.EmptyOf(ctx, c, cephtest.RunPool(), []string{other})).To(Succeed())
		Expect(stored()).To(BeEmpty())
	})
})

var _ = Describe("EmptyEach", cephtest.CheckCluster, func() {
	It("empties the namespaces given and no other, of objects under a locator too", func(ctx SpecContext) {
		c, pool := cephlink.Cluster(), cephtest.RunDataPool()
		mine, other, empty := cephlink.Namespace(), cephlink.Namespace(), cephlink.Namespace()
		in := func(ns string) radosclient.Pool {
			GinkgoHelper()
			p, err := c.Pool(ctx, pool, ns)
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup(p.Close)
			return p
		}
		store := func(p radosclient.Pool, oid string) {
			GinkgoHelper()
			w := radosclient.NewWriteOp()
			w.WriteFull([]byte("x"))
			_, err := p.Write(ctx, oid, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
		}
		names := func(ns string) (oids []string) {
			GinkgoHelper()
			Expect(in(ns).ListObjects(ctx, func(oid, _ string) error {
				oids = append(oids, oid)
				return nil
			})).To(Succeed())
			return oids
		}
		for i := range 20 {
			store(in(mine), "o"+strconv.Itoa(i))
		}
		store(in(mine).WithLocator("elsewhere"), "located")
		store(in(other), "stays")
		Expect(names(mine)).To(HaveLen(21))

		Expect(cephlink.EmptyEach(ctx, c, pool, []string{empty, mine})).To(Succeed())
		Expect(names(mine)).To(BeEmpty())
		Expect(names(other)).To(ConsistOf("stays"))
	})
})
