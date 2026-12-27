//go:build integration

package harness_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
	"github.com/jhoblitt/rgw-go/hack/internal/harness/harnesstest"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("the hack commands' cluster", cephtest.CheckCluster, func() {
	var cl harness.Cluster

	BeforeEach(func() { cl = harnesstest.Cluster() })

	It("runs kubectl against the cluster its release and RGW_GO_CLUSTER name, and no other", func(ctx SpecContext) {
		Expect(cl.Kubectl(ctx, "-n", "rook-ceph", "get", "deploy", "rook-ceph-tools", "-o", "name")).
			To(BeEquivalentTo("deployment.apps/rook-ceph-tools\n"))
		GinkgoT().Setenv("RGW_GO_CLUSTER", "no-such-cluster")
		_, err := cl.Kubectl(ctx, "-n", "rook-ceph", "get", "deploy", "rook-ceph-tools", "-o", "name")
		Expect(err).To(MatchError(ContainSubstring("rgw-go-" + cl.Release + "-no-such-cluster")))
	})

	It("hands a toolbox command its stdin as it is, and none when there is none", func(ctx SpecContext) {
		in := []byte("one\n\x00\xfftwo $HOME 'three'\n")
		Expect(cl.ToolboxIn(ctx, in, "cat")).To(Equal(in))
		Expect(cl.Toolbox(ctx, "cat")).To(BeEmpty())
	})

	It("returns ceph's answer, and its error with the command line", func(ctx SpecContext) {
		Expect(cl.Ceph(ctx, "osd", "pool", "get", cephtest.RunPool(), "size")).To(BeEquivalentTo("size: 1\n"))
		_, err := cl.Ceph(ctx, "osd", "pool", "get", "rgw-go-check-no-pool", "size")
		Expect(err).To(MatchError(And(
			ContainSubstring("ceph --connect-timeout=20 --rados-mon-op-timeout=20 osd pool get rgw-go-check-no-pool size: exit status "),
			ContainSubstring("Error ENOENT: unrecognized pool 'rgw-go-check-no-pool'"))))
	})

	It("ends a toolbox call at its call timeout", func(ctx SpecContext) {
		cl.CallTimeout = 2 * time.Second
		start := time.Now()
		_, err := cl.Toolbox(ctx, "sleep", "30")
		Expect(err).To(MatchError(ContainSubstring("signal: killed")))
		Expect(time.Since(start)).To(BeNumerically("<", 15*time.Second))
	})

	It("reads what a pool can still take", func(ctx SpecContext) {
		Expect(cl.PoolAvail(ctx, cephtest.RunPool())).To(BeNumerically(">", 1<<20))
		_, err := cl.PoolAvail(ctx, "rgw-go-check-no-pool")
		Expect(err).To(MatchError("ceph df lists no pool rgw-go-check-no-pool"))
	})

	Describe("its radosgw", func() {
		var rgw harness.Radosgw

		BeforeEach(func(ctx SpecContext) {
			var err error
			rgw, err = cl.OneRadosgw(ctx, harness.Poll{
				Now: time.Now, Every: time.Second, Wait: time.Minute,
				Sleep: func(ctx context.Context, d time.Duration) error {
					select {
					case <-ctx.Done():
						return ctx.Err()
					case <-time.After(d):
						return nil
					}
				},
			})
			Expect(err).NotTo(HaveOccurred())
		})

		It("is the one Rook runs, whatever rgw-gos the service map lists beside it", func(ctx SpecContext) {
			Expect(cl.Kubectl(ctx, "-n", "rook-ceph", "get", "pods", "-l", "app=rook-ceph-rgw", "-o", "jsonpath={.items[*].metadata.name}")).
				To(BeEquivalentTo(rgw.Metadata["pod_name"]))
			realm, zonegroup, zone, err := rgw.Site()
			Expect(err).NotTo(HaveOccurred())
			Expect([]string{realm, zonegroup, zone}).To(HaveEach("ceph-objectstore"))
			Expect(rgw.GID).To(BeNumerically(">", 0))
			Expect(rgw.StartStamp).NotTo(BeEmpty())
		})

		It("reads the options of the entity it is named by", func(ctx SpecContext) {
			entity, err := cl.RadosgwEntity(ctx, rgw)
			Expect(err).NotTo(HaveOccurred())
			Expect(entity).To(Equal("client.rgw." + rgw.Metadata["id"]))
		})

		It("has no entity when no running daemon reads one, or the one that does has other frontends", func(ctx SpecContext) {
			_, err := cl.RadosgwEntity(ctx, harness.Radosgw{Metadata: map[string]string{"id": "rgw-go-check-none"}})
			Expect(err).To(MatchError(ContainSubstring("no running daemon reads the config section client.rgw.rgw-go-check-none")))
			served := rgw.Frontends()
			rgw.Metadata["frontend_config#0"] = "beast port=8080"
			_, err = cl.RadosgwEntity(ctx, rgw)
			Expect(err).To(MatchError("client.rgw." + rgw.Metadata["id"] + " reports the frontends '" + served + "', the radosgw 'beast port=8080'"))
		})
	})
})
