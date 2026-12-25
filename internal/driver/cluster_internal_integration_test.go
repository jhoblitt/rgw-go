//go:build integration

package driver

import (
	"context"
	"errors"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
)

// soon is how long a spec waits for what a gateway does on its own on a
// cluster that others use too.
const soon = 10 * time.Second

// noPool is cephsite.NoPool, a pool the cluster does not have: cephsite
// imports this package.
const noPool = "rgw-go-check-no-pool"

// Watchers returns a function that counts the watches on a control object of
// the zone's pool control. It asks the object's watchers, with a notify no
// gateway can decode, so each drops it. An object that is not there has none.
func Watchers(ctx context.Context, c *cephstate.Cluster, control string) func(oid string) int {
	GinkgoHelper()
	ctx = context.WithoutCancel(ctx)
	at := c.Place(control, "")
	p, err := c.Direct.Pool(ctx, at.Name, at.NS)
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(p.Close)
	return func(oid string) int {
		GinkgoHelper()
		acks, err := p.Notify(ctx, oid, nil, 0)
		if errors.Is(err, radosclient.ErrNotFound) {
			return 0
		}
		Expect(err).NotTo(HaveOccurred(), oid)
		return len(acks)
	}
}
