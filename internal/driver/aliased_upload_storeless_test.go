package driver_test

import (
	"bytes"
	"context"
	"maps"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// writableInstance stands for aliasedKey's instance while a spec writes the
// version, since the driver writes none at the aliased one.
const writableInstance = "xzy"

// plainKey names aliasedKey's key and no version of it.
var plainKey = meta.ObjKey{Name: aliasedKey.Name}

// aliasVersions turns every version of c at writableInstance into one at
// aliasedKey's instance, of the same length, in each object's name, data,
// xattrs and omap: what a radosgw's write naming that versionId leaves on a
// bucket whose versioning is not enabled
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498 at v20.2.4),
// its version marker, list entry, instance entry, OLH entry and OLH head
// included.
func aliasVersions(c cluster) {
	GinkgoHelper()
	from, to := writableInstance, aliasedKey.Instance
	alias := func(b []byte) []byte { return bytes.ReplaceAll(b, []byte(from), []byte(to)) }
	aliasMap := func(m map[string][]byte) map[string][]byte {
		out := make(map[string][]byte, len(m))
		for k, v := range m {
			out[strings.ReplaceAll(k, from, to)] = alias(v)
		}
		return out
	}
	m, ok := inMemory(c)
	if !ok {
		aliasObjects(realOne(c), func(name string) string { return strings.ReplaceAll(name, from, to) }, func(o *stored) {
			o.Data, o.Xattrs, o.Omap = alias(o.Data), aliasMap(o.Xattrs), aliasMap(o.Omap)
		})
		return
	}
	for _, pool := range []string{rookIndexPool, testDataPool, extraPoolName} {
		for oid, o := range m.Objects(pool, "") {
			renamed := strings.ReplaceAll(oid, from, to)
			c.Put(pool, "", renamed, alias(o.Data))
			n := m.Object(pool, "", renamed)
			n.Xattrs, n.Omap, n.OmapHdr, n.Version, n.Mtime = aliasMap(o.Xattrs), aliasMap(o.Omap), alias(o.OmapHdr), o.Version, o.Mtime
			if renamed != oid {
				c.Remove(pool, "", oid)
			}
		}
	}
}

// aliasObjects is aliasVersions on a real cluster, where a renamed object has
// a version of its own, and a shard, whose name says no instance, keeps its
// header.
func aliasObjects(c realCluster, rename func(string) string, alias func(o *stored)) {
	GinkgoHelper()
	for _, pool := range []string{rookIndexPool, testDataPool, extraPoolName} {
		for oid, o := range c.storedAll(pool, "") {
			renamed, moved := rename(oid), *o
			alias(&moved)
			if renamed == oid {
				if !bytes.Equal(moved.Data, o.Data) || !maps.EqualFunc(moved.Xattrs, o.Xattrs, bytes.Equal) || !maps.EqualFunc(moved.Omap, o.Omap, bytes.Equal) {
					c.edit(pool, "", oid, alias)
				}
				continue
			}
			c.store(pool, "", renamed, &moved)
			c.Remove(pool, "", oid)
		}
	}
}

// keptVersion is what a spec holds of a version to check later that no
// operation took any of it: its data pool objects and its key's shard.
type keptVersion struct {
	oids     []string
	written  []string // oids as they were written, at writableInstance
	shard    string
	instance string
}

// ordinary is v as it is without aliasVersions, at writableInstance.
func (v keptVersion) ordinary() keptVersion {
	v.oids, v.instance = v.written, writableInstance
	return v
}

// keep reads the version at writableInstance of key k in rec, before
// aliasVersions.
func keep(ctx context.Context, s *driver.Store, rec *op.BucketRecord) keptVersion {
	GinkgoHelper()
	st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k", Instance: writableInstance})
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Exists).To(BeTrue(), "the version is written")
	Expect(st.Manifest).NotTo(BeNil())
	stripes, err := st.Manifest.Stripes()
	Expect(err).NotTo(HaveOccurred())
	written := []string{rec.Info.Bucket.Marker + "_" + meta.ObjKey{Name: "k", Instance: writableInstance}.OID()}
	for i := range stripes {
		written = append(written, stripes[i].OID())
	}
	slices.Sort(written)
	written = slices.Compact(written)
	oids := make([]string, len(written))
	for i, oid := range written {
		oids[i] = strings.ReplaceAll(oid, writableInstance, aliasedKey.Instance)
	}
	return keptVersion{oids: oids, written: written, shard: indexShardOID(rec, "k"), instance: aliasedKey.Instance}
}

// expectWhole checks that v is stored and indexed, and that no GC entry names
// an object of it.
func (v keptVersion) expectWhole(c cluster) {
	GinkgoHelper()
	for _, oid := range v.oids {
		Expect(storedOn(c, testDataPool, "", oid)).NotTo(BeNil(), "the version keeps %s", oid)
	}
	Expect(chainOIDs(allGCEntries(c))).NotTo(ContainElement(BeElementOf(v.oids)), "no GC entry names its data")
	en, ok := c.InstanceEntry(rookIndexPool, "", v.shard, rgwcls.ObjKey{Name: "k", Instance: v.instance})
	Expect(ok).To(BeTrue(), "its instance entry stays")
	Expect(en.Exists).To(BeTrue())
}
