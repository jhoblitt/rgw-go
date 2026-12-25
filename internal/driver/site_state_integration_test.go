//go:build integration

package driver_test

import (
	"context"
	"maps"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// soon is how long a spec waits for what a gateway does on its own on a
// cluster that others use too.
const soon = 10 * time.Second

// putOwnerHeader gives the object of an owner's buckets the header h, and
// keeps its entries. It stores the object when there is none. librados writes
// no omap header, so the class makes it: from an entry that holds h's stats,
// which goes once they are in the header.
func putOwnerHeader(c *site, pool, ns, oid string, h user.Header) {
	GinkgoHelper()
	const scratch = "the header's"
	was := c.Object(pool, ns, oid)
	if was != nil {
		c.Remove(pool, ns, oid)
	}
	c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
		var from []user.BucketEntry
		if h.Stats != (user.Stats{}) {
			from = []user.BucketEntry{{
				Bucket: user.Bucket{Name: scratch}, Count: h.Stats.TotalEntries,
				Size: h.Stats.TotalBytes, SizeRounded: h.Stats.TotalBytesRounded,
			}}
		}
		user.SetBucketsInfo(w, from, true, h.LastStatsUpdate, r)
	})
	c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) { user.CompleteStatsSync(w, h.LastStatsSync, r) })
	c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, _ denc.Release) {
		w.OmapRmKeys([]string{scratch})
		if was != nil && len(was.Omap) > 0 {
			w.OmapSet(was.Omap)
		}
	})
}

// refuseNotifies answers every notify the site's gateways send in the control
// pool with why.
func refuseNotifies(c *site, control string, why cephtap.Refusal) *cephtap.Arm {
	GinkgoHelper()
	return c.On(cephtap.Is(cephtap.KindNotify), cephtap.In(c.Place(control, ""))).Every().Refuse(why)
}

// options are those of a gateway on the site, with kv on top, for a spec that
// calls driver.Open itself.
func (c *site) options(kv map[string]string) *cephconf.Options {
	all := map[string]string{"rgw_realm": "ceph-objectstore", "rgw_zonegroup": "ceph-objectstore", "rgw_zone": "ceph-objectstore"}
	for _, arg := range c.Args() {
		name, value, _ := strings.Cut(strings.TrimPrefix(arg, "--"), "=")
		if name = strings.ReplaceAll(name, "-", "_"); !strings.HasSuffix(name, "_id") {
			all[name] = value
		}
	}
	maps.Copy(all, kv)
	return conf(all)
}

// poolOf names a store's pool as cephsite's functions take one.
func poolOf(p radosclient.Pool) meta.Pool { return meta.Pool{Name: p.Name(), NS: p.Namespace()} }

// garbage is what every garbage collection shard of the site has queued.
func garbage(c *site) []rgwcls.GCObjInfo {
	GinkgoHelper()
	var all []rgwcls.GCObjInfo
	for oid := range c.Objects(gcPoolName, gcNS) {
		all = append(all, c.GCEntries(gcPoolName, gcNS, oid)...)
	}
	return all
}

// gateway opens a store on a connection of its own, which a spec may close,
// with the options open gives one.
func (c *site) gateway(ctx context.Context, kv map[string]string) *cephsite.Gateway {
	GinkgoHelper()
	options := confValues(kv)
	for _, name := range []string{"rgw_gc_max_objs", "rgw_num_control_oids"} {
		if _, named := kv[name]; !named {
			delete(options, name)
		}
	}
	return c.Gateway(ctx, options, driver.Options{})
}

// reshardPolls returns a function that counts the get_bucket_resharding reads
// the site's gateways send from now on, the polls of a wait for a reshard.
func reshardPolls(c *site) func() int64 {
	polls := c.Record(cephtap.Reads, cephtap.Calls("get_bucket_resharding"))
	return func() int64 { return int64(len(polls.Ops())) }
}

// refuseGuardOnce has the shard oid refuse the next write to it, a guarded one,
// for a reshard whose status is then read as status.
func refuseGuardOnce(c *site, oid string, status uint8) {
	GinkgoHelper()
	c.On(cephtap.Writes, c.At(rookIndexPool, "", oid)).
		Before(func(ctx context.Context, _ cephtap.Op) { setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress) }).
		After(func(ctx context.Context, _ cephtap.Op) { setReshardStatus(ctx, c, oid, status) }).
		Send()
}
