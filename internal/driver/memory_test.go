package driver_test

import (
	"context"
	"maps"

	. "github.com/onsi/ginkgo/v2"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// memory is an in-memory cluster as the fixtures take one. It has what
// coverage_multipart_test.go needs of it and goes with that file: a call to any
// other method of cluster's panics.
type memory struct {
	*fakerados.Cluster
	unneeded
}

type unneeded struct{ cluster }

// newMemory is a cluster in memory with the PUT fixture and the classes an
// upload calls.
func newMemory() memory {
	c := memory{Cluster: fakerados.New()}
	DeferCleanup(c.Discard)
	c.RegisterClass("version", fakerados.VersionClass(), fakerados.VersionWriteMethods...)
	c.RegisterClass("user", fakerados.UserClass(), fakerados.UserWriteMethods...)
	c.RegisterClassMethods("rgw", fakerados.RGWClass(), fakerados.RGWMethods, fakerados.RGWWriteMethods)
	c.RegisterClass("rgw_gc", fakerados.GCQueueClass(), fakerados.GCQueueWriteMethods...)
	c.RegisterClass("lock", fakerados.LockClass(), fakerados.LockWriteMethods...)
	c.RegisterClass("refcount", fakerados.RefcountClass(), fakerados.RefcountWriteMethods...)
	seedRookZone(c, "ceph-objectstore", true)
	stagePut(c)
	return c
}

func (c memory) open(ctx context.Context, kv map[string]string, o driver.Options) (*driver.Store, error) {
	return driver.Open(ctx, c.Cluster, conf(kv), o)
}

func (c memory) stored(pool, ns, oid string) *stored {
	o := c.Object(pool, ns, oid)
	if o == nil {
		return nil
	}
	return &stored{Data: o.Data, Xattrs: o.Xattrs, Omap: o.Omap, Version: o.Version, Mtime: o.Mtime}
}

func (c memory) store(pool, ns, oid string, o *stored) {
	c.Put(pool, ns, oid, o.Data)
	maps.Copy(c.Object(pool, ns, oid).Xattrs, o.Xattrs)
}

func (c memory) editRoot(oid string, edit func(b []byte) []byte) {
	c.Put(meta.RootPool, "", oid, edit(c.Object(meta.RootPool, "", oid).Data))
}

func (c memory) PutZone(p meta.ZoneParams) {
	c.Put(meta.RootPool, "", meta.ZoneInfoOID(p.ID), encode(p))
}

func (c memory) PutShard(pool, ns, oid string, h rgwcls.DirHeader) {
	c.Put(pool, ns, oid, nil)
	c.Object(pool, ns, oid).OmapHdr = encode(h)
}
