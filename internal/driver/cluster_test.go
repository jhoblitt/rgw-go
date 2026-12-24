package driver_test

import (
	"context"
	"maps"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// cluster is what the fixtures several spec files share write to and read
// from: a *site, on a real cluster, or a *fakerados.Cluster, until T-12 has
// moved the last spec off that. A fixture that needs more than these methods
// goes through storedOn, editOn, beforeWriteOn, writesOn or openOn, which know
// the two apart.
type cluster interface {
	Pool(ctx context.Context, pool, ns string) (radosclient.Pool, error)
	PoolID(pool string) int64
	Put(pool, ns, oid string, data []byte)
	Remove(pool, ns, oid string)

	Header(pool, ns, oid string) rgwcls.DirHeader
	Entry(pool, ns, oid, key string) (rgwcls.DirEntry, bool)
	InstanceEntry(pool, ns, oid string, key rgwcls.ObjKey) (rgwcls.DirEntry, bool)
	ListEntries(pool, ns, oid, name string) []rgwcls.DirEntry
	OLHEntry(pool, ns, oid, name string) (rgwcls.OLHEntry, bool)
	GCEntries(pool, ns, oid string) []rgwcls.GCObjInfo
	Locks(pool, ns, oid, name string) []radosclient.Locker

	Reads(pool, ns, oid string) int
	Writes(pool, ns, oid string) int
	WriteOrder(pool, ns string) []string
	ResetCounters()
	AfterWrite(pool, ns, oid string, fn func())
	BeforeRead(pool, ns, oid string, fn func())
}

// stored is an object as either kind of cluster has it.
type stored struct {
	Data         []byte
	Xattrs, Omap map[string][]byte
	Version      uint64
	Mtime        time.Time
	Locator      string // on a real cluster
}

// written is a write a gateway sent.
type written interface {
	Steps() []radosclient.Step
	Mtime() (time.Time, bool)
	Flags() radosclient.OpFlags
}

// realCluster is what *site has that a *fakerados.Cluster has not, or has with
// types of its own.
type realCluster interface {
	stored(pool, ns, oid string) *stored
	storedAll(pool, ns string) map[string]*stored
	edit(pool, ns, oid string, fn func(o *stored))
	beforeWrite(pool, ns, oid string, fn func(o *stored))
	written(pool, ns, oid string) []written
	open(ctx context.Context, kv map[string]string, o driver.Options) (*driver.Store, error)

	store(pool, ns, oid string, o *stored)
	putEntry(pool, ns, oid, key string, en encoder)
	// editRoot changes a root object's bytes, in which a zone's pools have
	// the names the spec gave them.
	editRoot(oid string, edit func(b []byte) []byte)

	Remove(pool, ns, oid string)
	PutHeader(pool, ns, oid string, h rgwcls.DirHeader)
	PutShard(pool, ns, oid string, h rgwcls.DirHeader)
	PutZone(p meta.ZoneParams)
}

// inMemory is c as the in-memory cluster and true, or false for a site.
func inMemory(c cluster) (*fakerados.Cluster, bool) {
	m, ok := c.(*fakerados.Cluster)
	return m, ok
}

func realOne(c cluster) realCluster {
	GinkgoHelper()
	r, ok := c.(realCluster)
	Expect(ok).To(BeTrue(), "a cluster of type %T", c)
	return r
}

func fromMemory(o *fakerados.Object) *stored {
	if o == nil {
		return nil
	}
	return &stored{Data: o.Data, Xattrs: o.Xattrs, Omap: o.Omap, Version: o.Version, Mtime: o.Mtime}
}

func (s *stored) toMemory(o *fakerados.Object) {
	o.Data, o.Xattrs, o.Omap, o.Mtime = s.Data, s.Xattrs, s.Omap, s.Mtime
}

// storedOn is the object, nil when there is none. It is for looking at:
// editOn changes one.
func storedOn(c cluster, pool, ns, oid string) *stored {
	GinkgoHelper()
	if m, ok := inMemory(c); ok {
		return fromMemory(m.Object(pool, ns, oid))
	}
	return realOne(c).stored(pool, ns, oid)
}

// allStoredOn is every object of a namespace, by name.
func allStoredOn(c cluster, pool, ns string) map[string]*stored {
	GinkgoHelper()
	m, ok := inMemory(c)
	if !ok {
		return realOne(c).storedAll(pool, ns)
	}
	all := map[string]*stored{}
	for oid, o := range m.Objects(pool, ns) {
		all[oid] = fromMemory(o)
	}
	return all
}

// storeOn stores an object of data and xattrs in place of any there is.
func storeOn(c cluster, pool, ns, oid string, data []byte, xattrs map[string][]byte) {
	GinkgoHelper()
	m, ok := inMemory(c)
	if !ok {
		realOne(c).store(pool, ns, oid, &stored{Data: data, Xattrs: xattrs})
		return
	}
	m.Put(pool, ns, oid, data)
	maps.Copy(m.Object(pool, ns, oid).Xattrs, xattrs)
}

// editOn changes the stored object, which must exist, to what fn makes of it.
func editOn(c cluster, pool, ns, oid string, fn func(o *stored)) {
	GinkgoHelper()
	m, ok := inMemory(c)
	if !ok {
		realOne(c).edit(pool, ns, oid, fn)
		return
	}
	o := m.Object(pool, ns, oid)
	Expect(o).NotTo(BeNil(), "there is no object %s to edit", oid)
	s := fromMemory(o)
	fn(s)
	s.toMemory(o)
}

// beforeWriteOn makes fn run before each later write to the object, with the
// object as stored, nil for none, whose changes the write then meets. A nil fn
// ends it.
func beforeWriteOn(c cluster, pool, ns, oid string, fn func(o *stored)) {
	GinkgoHelper()
	m, ok := inMemory(c)
	switch {
	case !ok:
		realOne(c).beforeWrite(pool, ns, oid, fn)
	case fn == nil:
		m.BeforeWrite(pool, ns, oid, nil)
	default:
		m.BeforeWrite(pool, ns, oid, func(o *fakerados.Object) {
			s := fromMemory(o)
			fn(s)
			if o != nil {
				s.toMemory(o)
			}
		})
	}
}

// writesOn is every write sent to the object since the counters were reset.
func writesOn(c cluster, pool, ns, oid string) []written {
	GinkgoHelper()
	m, ok := inMemory(c)
	if !ok {
		return realOne(c).written(pool, ns, oid)
	}
	var all []written
	for _, w := range m.WritesTo(pool, ns, oid) {
		all = append(all, w)
	}
	return all
}

// openOn opens a Store on c with the options kv over conf's. On a site o names
// the cluster's release or none, so a spec for one release alone carries that
// release's label.
func openOn(ctx context.Context, c cluster, kv map[string]string, o driver.Options) (*driver.Store, error) {
	GinkgoHelper()
	if m, ok := inMemory(c); ok {
		return driver.Open(ctx, m, conf(kv), o)
	}
	return realOne(c).open(ctx, kv, o)
}
