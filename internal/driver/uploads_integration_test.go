//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"
	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// alignedSite is newPutSite with data pools that have a write alignment.
func alignedSite(ctx context.Context, alignments map[string]uint64) *site {
	GinkgoHelper()
	c := &site{cephsite.Empty(ctx, cephsite.Config{Alignments: alignments})}
	seedRookZone(c, "ceph-objectstore", true)
	stagePut(c)
	return c
}

// editStoredPlacement changes the zone's default placement as it is stored,
// its pools under the names the cluster has for them. editRoot gives a pool
// without a name a namespace; this one leaves it without. A store that is open
// has read the zone already.
func editStoredPlacement(c *site, edit func(pi *meta.ZonePlacementInfo)) {
	GinkgoHelper()
	c.Edit(meta.RootPool, "", meta.ZoneInfoOID(putZoneID), func(o *cephstate.Object) {
		GinkgoHelper()
		d := denc.NewDecoder(o.Data)
		z := meta.DecodeZoneParams(d)
		Expect(d.Err()).NotTo(HaveOccurred())
		pi := z.PlacementPools["default-placement"]
		edit(&pi)
		z.PlacementPools["default-placement"] = pi
		o.Data = encodeAt(z, c.Release())
	})
}

// siteConf is what openOn has a store on c read its options kv from, for a
// spec that has driver.Open read others than a site can give it.
func siteConf(c *site, kv map[string]string) *cephconf.Options {
	m := confValues(kv)
	for _, arg := range c.Args() {
		name, value, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if name = strings.ReplaceAll(name, "-", "_"); strings.HasSuffix(name, "_root_pool") {
			m[name] = value
		}
	}
	return cephconf.NewOptions(m)
}

// fallDue makes what a garbage collection shard's queue holds due, in the
// order it was queued, as the passing of its wait does: the class compares its
// times with the OSD's clock, which no spec can move.
func fallDue(c *site, shard string) {
	GinkgoHelper()
	entries := c.GCEntries(gcPoolName, gcNS, shard)
	Expect(entries).NotTo(BeEmpty(), "nothing is queued on %s", shard)
	c.Apply(gcPoolName, gcNS, shard, func(w *radosclient.WriteOp, r denc.Release) {
		gc.QueueRemoveEntries(w, uint32(len(entries)), r) //nolint:gosec // a spec queues few
	})
	for _, e := range entries {
		c.Apply(gcPoolName, gcNS, shard, func(w *radosclient.WriteOp, r denc.Release) { gc.QueueEnqueue(w, 0, e, r) })
	}
}

// heldBy matches the holder of a lock that is the shared client, whose
// requests the site's stores and the spec send, under cookie.
func heldBy(c *site, cookie string) types.GomegaMatcher {
	return And(HaveField("Client", fmt.Sprintf("client.%d", c.InstanceID())), HaveField("Cookie", cookie))
}

// manifestWrite matches a head write (writesManifest).
func manifestWrite(o cephtap.Op) bool { return o.Kind == cephtap.KindWrite && writesManifest(o.Write) }

// sideBySide runs f for each i below n, 32 at a time, and returns once every
// one has.
func sideBySide(n int, f func(i int)) {
	GinkgoHelper()
	var g errgroup.Group
	g.SetLimit(32)
	for i := range n {
		g.Go(func() error {
			defer GinkgoRecover()
			f(i)
			return nil
		})
	}
	Expect(g.Wait()).To(Succeed())
}
