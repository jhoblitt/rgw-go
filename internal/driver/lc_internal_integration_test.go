//go:build integration

package driver

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
)

// lcSoon bounds the wait for what the cluster does at once, on a busy host.
const lcSoon = 10 * time.Second

// lcOtherClient is c through a RADOS client of its own, as another gateway's
// worker has: cls_lock knows a holder by its client and its cookie.
func lcOtherClient(ctx context.Context, c *cephstate.Cluster) *cephstate.Cluster {
	GinkgoHelper()
	client, err := goceph.Connect(ctx, cephlink.Config())
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(func() { Expect(client.Close()).To(Succeed()) })
	return cephstate.New(ctx, cephstate.Config{Client: client, Place: func(p meta.Pool) meta.Pool { return c.Place(p.Name, p.NS) }})
}

// lcStoredEntry decodes the entry the shard stores under key.
func lcStoredEntry(c *cephstate.Cluster, oid, key string) rgwcls.LCEntry {
	GinkgoHelper()
	obj := c.Object(lcSpecPool, lcSpecNS, oid)
	Expect(obj).NotTo(BeNil(), oid)
	b, ok := obj.Omap[key]
	Expect(ok).To(BeTrue(), "%s holds no entry under %q", oid, key)
	d := denc.NewDecoder(b)
	e := rgwcls.DecodeLCEntry(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return e
}

// lcEncodable is a cls_rgw lc struct.
type lcEncodable interface {
	Encode(e *denc.Encoder, r denc.Release)
}

// encodeLC renders v as the class reads it.
func encodeLC(v lcEncodable) []byte {
	e := denc.NewEncoder()
	v.Encode(e, denc.Squid)
	return e.Bytes()
}
