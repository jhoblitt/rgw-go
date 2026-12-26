package driver_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// cluster is what the fixtures write to and read from: a *site, on a real
// cluster, or a *memory, which coverage_multipart_test.go alone still takes.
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

	// stored is the object, nil when there is none. It is for looking at:
	// edit changes one.
	stored(pool, ns, oid string) *stored
	// storedAll is every object of a namespace, by name.
	storedAll(pool, ns string) map[string]*stored
	// store stores o in place of any object there is.
	store(pool, ns, oid string, o *stored)
	// edit changes the stored object, which must exist, to what fn makes of it.
	edit(pool, ns, oid string, fn func(o *stored))
	// beforeWrite makes fn run before each later write to the object, with the
	// object as stored, nil for none, whose changes the write then meets. A nil
	// fn ends it.
	beforeWrite(pool, ns, oid string, fn func(o *stored))
	// written is every write sent to the object since the counters were reset.
	written(pool, ns, oid string) []written
	// open opens a Store with the options kv over conf's.
	open(ctx context.Context, kv map[string]string, o driver.Options) (*driver.Store, error)

	putEntry(pool, ns, oid, key string, en encoder)
	// editRoot changes a root object's bytes, in which a zone's pools have
	// the names the spec gave them.
	editRoot(oid string, edit func(b []byte) []byte)

	PutHeader(pool, ns, oid string, h rgwcls.DirHeader)
	PutShard(pool, ns, oid string, h rgwcls.DirHeader)
	PutZone(p meta.ZoneParams)
}

// stored is an object as the cluster has it.
type stored struct {
	Data         []byte
	Xattrs, Omap map[string][]byte
	Version      uint64
	Mtime        time.Time
	Locator      string
}

// written is a write a gateway sent.
type written interface {
	Steps() []radosclient.Step
	Mtime() (time.Time, bool)
	Flags() radosclient.OpFlags
}

// openOn opens a Store on c with the options kv over conf's. On a site o names
// the cluster's release or none, so a spec for one release alone carries that
// release's label.
func openOn(ctx context.Context, c cluster, kv map[string]string, o driver.Options) (*driver.Store, error) {
	GinkgoHelper()
	return c.open(ctx, kv, o)
}
