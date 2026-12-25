//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
)

// site is a site of the spec's own on a real cluster, as the driver's
// fixtures take one. Its own methods, cephstate.Cluster's, are what a spec
// uses; those below only put them in the types the fixtures share with the
// in-memory cluster.
type site struct{ *cephsite.Site }

var (
	_ cluster     = (*site)(nil)
	_ realCluster = (*site)(nil)
)

// newSite is a site with nothing stored, for a spec that stores the zone
// itself, as with seedRookZone.
func newSite(ctx context.Context) *site {
	GinkgoHelper()
	return &site{cephsite.Empty(ctx, cephsite.Config{})}
}

// newIndexSite is newIndexCluster on a real cluster: the zone seedRookZone
// stores.
func newIndexSite(ctx context.Context) *site {
	GinkgoHelper()
	c := newSite(ctx)
	seedRookZone(c, "ceph-objectstore", true)
	return c
}

// newPutSite is newPutCluster on a real cluster, but for the garbage
// collection shards, which the first store to open stores as radosgw does.
func newPutSite(ctx context.Context) *site {
	GinkgoHelper()
	return newPutSiteOf(ctx, cephsite.Config{})
}

// newPutSiteOf is newPutSite with what cfg sets, as the alignments of pools.
func newPutSiteOf(ctx context.Context, cfg cephsite.Config) *site {
	GinkgoHelper()
	c := &site{cephsite.Empty(ctx, cfg)}
	seedRookZone(c, "ceph-objectstore", true)
	stagePut(c)
	return c
}

// open opens a store with conf's options, but for the garbage collection
// shards and the control objects, which it writes one by one as it opens:
// the site has one of each unless kv names their number.
func (c *site) open(ctx context.Context, kv map[string]string, o driver.Options) (*driver.Store, error) {
	GinkgoHelper()
	if o.Release != nil {
		Expect(*o.Release).To(Equal(cephlink.Release()), "a gateway on a cluster of another release")
	}
	options := confValues(kv)
	for _, name := range []string{"rgw_gc_max_objs", "rgw_num_control_oids"} {
		if _, named := kv[name]; !named {
			delete(options, name)
		}
	}
	s, err := c.Open(ctx, options, o)
	if err != nil {
		return nil, err
	}
	return s.Store, nil
}

func toStored(o *cephstate.Object) *stored {
	if o == nil {
		return nil
	}
	return &stored{Data: o.Data, Xattrs: o.Xattrs, Omap: o.Omap, Version: o.Version, Mtime: o.Mtime, Locator: o.Locator}
}

func (s *stored) toObject(o *cephstate.Object) {
	o.Data, o.Xattrs, o.Omap, o.Mtime, o.Locator = s.Data, s.Xattrs, s.Omap, s.Mtime, s.Locator
}

func (c *site) stored(pool, ns, oid string) *stored {
	GinkgoHelper()
	return toStored(c.Object(pool, ns, oid))
}

func (c *site) storedAll(pool, ns string) map[string]*stored {
	GinkgoHelper()
	all := map[string]*stored{}
	for oid, o := range c.Objects(pool, ns) {
		all[oid] = toStored(o)
	}
	return all
}

func (c *site) store(pool, ns, oid string, o *stored) {
	GinkgoHelper()
	obj := &cephstate.Object{}
	o.toObject(obj)
	c.Store(pool, ns, oid, obj)
}

func (c *site) edit(pool, ns, oid string, fn func(o *stored)) {
	GinkgoHelper()
	c.Edit(pool, ns, oid, onStored(fn))
}

func (c *site) beforeWrite(pool, ns, oid string, fn func(o *stored)) {
	if fn == nil {
		c.BeforeWrite(pool, ns, oid, nil)
		return
	}
	c.BeforeWrite(pool, ns, oid, onStored(fn))
}

// onStored is fn on an object of the site's.
func onStored(fn func(o *stored)) func(o *cephstate.Object) {
	return func(o *cephstate.Object) {
		s := toStored(o)
		fn(s)
		if o != nil {
			s.toObject(o)
		}
	}
}

func (c *site) written(pool, ns, oid string) []written {
	var all []written
	for _, w := range c.WritesTo(pool, ns, oid) {
		all = append(all, w)
	}
	return all
}

func (c *site) putEntry(pool, ns, oid, key string, en encoder) {
	GinkgoHelper()
	c.PutEntry(pool, ns, oid, key, en)
}

func (c *site) editRoot(oid string, edit func(b []byte) []byte) {
	GinkgoHelper()
	id, isZone := strings.CutPrefix(oid, meta.ZoneInfoOID(""))
	if !isZone {
		c.Edit(meta.RootPool, "", oid, func(o *cephstate.Object) { o.Data = edit(o.Data) })
		return
	}
	c.EditZone(id, func(p *meta.ZoneParams) {
		d := denc.NewDecoder(edit(encode(*p)))
		*p = meta.DecodeZoneParams(d)
		Expect(d.Err()).NotTo(HaveOccurred())
	})
}

// share is one part of a sweep that takes too long for one spec on a real
// cluster: every of-th of its steps, from first on.
type share struct{ first, of int }

// shares are the n parts of a sweep.
func shares(n int) []share {
	all := make([]share, n)
	for i := range all {
		all[i] = share{first: i, of: n}
	}
	return all
}

func (s share) String() string { return fmt.Sprintf("part %d of %d", s.first+1, s.of) }

// cases reports of each case of a sweep, asked in order, whether it is in s.
func (s share) cases() func() bool {
	n := -1
	return func() bool {
		n++
		return n%s.of == s.first
	}
}
