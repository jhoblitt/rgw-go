package cephstate

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"hash/maphash"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Object is an object as the cluster had it when it was read. Its omap header
// is not here, since librados's C interface cannot read one: Header reads an
// index shard's.
type Object struct {
	Data    []byte
	Xattrs  map[string][]byte
	Omap    map[string][]byte
	Version uint64
	Mtime   time.Time
	// Locator is the name the object is placed by, "" for its own. radosgw
	// gives one to the head of a key that starts with an underscore
	// (meta.ObjKey.Locator).
	Locator string
}

// Clone returns a copy of o that shares nothing with it, nil for nil.
func (o *Object) Clone() *Object {
	if o == nil {
		return nil
	}
	c := *o
	c.Data = bytes.Clone(o.Data)
	c.Xattrs, c.Omap = cloneMap(o.Xattrs), cloneMap(o.Omap)
	return &c
}

func cloneMap(m map[string][]byte) map[string][]byte {
	c := make(map[string][]byte, len(m))
	for k, v := range m {
		c[k] = bytes.Clone(v)
	}
	return c
}

// given is an object a spec was handed, and a sum of what it held.
type given struct {
	o    *Object
	name string
	sum  uint64
}

var seed = maphash.MakeSeed()

func sum(o *Object) uint64 {
	var h maphash.Hash
	h.SetSeed(seed)
	put := func(b []byte) {
		maphash.WriteComparable(&h, len(b))
		h.Write(b)
	}
	put(o.Data)
	for _, m := range []map[string][]byte{o.Xattrs, o.Omap} {
		maphash.WriteComparable(&h, len(m))
		for _, k := range slices.Sorted(maps.Keys(m)) {
			put([]byte(k))
			put(m[k])
		}
	}
	maphash.WriteComparable(&h, o.Mtime.UnixNano())
	return h.Sum64()
}

// checkGiven fails the spec that changed an object it was given.
func (c *Cluster) checkGiven() {
	GinkgoHelper()
	for _, g := range c.given {
		Expect(sum(g.o)).To(Equal(g.sum), "the spec changed the object it was given for %s, which changes nothing on the cluster: use Edit, or change a Clone", g.name)
	}
}

// Object reads the object, nil when it does not exist. It is a copy, for
// looking at: a spec that changes it fails, as the cluster would not have the
// change. Edit changes the object.
func (c *Cluster) Object(pool, ns, oid string) *Object {
	GinkgoHelper()
	o := c.load(pool, ns, oid)
	c.give(pool, ns, oid, o)
	return o
}

func (c *Cluster) give(pool, ns, oid string, o *Object) {
	if o == nil {
		return
	}
	g := given{o, pool + ":" + ns + "/" + oid, sum(o)}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.given = append(c.given, g)
}

// loaders is how many of a listing's objects Objects reads at once.
const loaders = 16

// Objects reads every object of a pool's namespace, by name.
func (c *Cluster) Objects(pool, ns string) map[string]*Object {
	GinkgoHelper()
	p := c.direct(pool, ns)
	located := c.list(p)
	objs := make(map[string]*Object, len(located))
	errs := map[string]error{}
	var (
		mu    sync.Mutex
		wg    sync.WaitGroup
		slots = make(chan struct{}, loaders)
	)
	for oid, locator := range located {
		slots <- struct{}{}
		wg.Go(func() {
			defer func() { <-slots }()
			o, err := c.loadAt(p, oid, locator)
			mu.Lock()
			defer mu.Unlock()
			if errors.Is(err, radosclient.ErrNotFound) {
				return
			}
			objs[oid], errs[oid] = o, err
		})
	}
	wg.Wait()
	for oid, err := range errs {
		Expect(err).NotTo(HaveOccurred(), "reading %s", oid)
		c.give(pool, ns, oid, objs[oid])
	}
	return objs
}

// list returns the namespace's objects with their locators.
func (c *Cluster) list(p radosclient.Pool) map[string]string {
	GinkgoHelper()
	ctx, cancel := c.context()
	defer cancel()
	located := map[string]string{}
	Expect(p.ListObjects(ctx, func(oid, locator string) error {
		located[oid] = locator
		return nil
	})).To(Succeed())
	return located
}

func (c *Cluster) load(pool, ns, oid string) *Object {
	GinkgoHelper()
	p := c.direct(pool, ns)
	o, err := c.loadAt(p, oid, "")
	if errors.Is(err, radosclient.ErrNotFound) {
		locator := c.locator(p, oid)
		if locator == "" {
			return nil
		}
		if o, err = c.loadAt(p, oid, locator); errors.Is(err, radosclient.ErrNotFound) {
			return nil
		}
	}
	Expect(err).NotTo(HaveOccurred(), "reading %s", oid)
	return o
}

// locator returns the locator an object that is not where its name places it
// is stored under, "" when there is none. The head of a key that starts with
// an underscore holds two in a row, the bucket marker's and the key's, and
// no other name radosgw gives an object with a locator lacks them.
func (c *Cluster) locator(p radosclient.Pool, oid string) string {
	GinkgoHelper()
	if !strings.Contains(oid, "__") {
		return ""
	}
	return c.list(p)[oid]
}

// first is how much of an object's data and how many of its omap entries the
// first read of it asks for. The OSD gives at most
// osd_max_omap_entries_per_request entries at once, 1024 by default.
const (
	firstData   = 64 << 10
	omapPerRead = 1000
)

// maxTries bounds how often a call starts over because the object changed
// under it.
const maxTries = 100

// loadAt reads the object, as one version of it.
func (c *Cluster) loadAt(p radosclient.Pool, oid, locator string) (*Object, error) {
	ctx, cancel := c.context()
	defer cancel()
	if locator != "" {
		p = p.WithLocator(locator)
	}
	for range maxTries {
		o, err := loadOnce(ctx, p, oid)
		if errors.Is(err, errMoved) {
			continue
		}
		if err != nil {
			return nil, err
		}
		o.Locator = locator
		return o, nil
	}
	return nil, fmt.Errorf("%s changed under each of %d reads", oid, maxTries)
}

// errMoved is a read's that met another version than the read before it.
var errMoved = errors.New("the object changed between two reads")

func loadOnce(ctx context.Context, p radosclient.Pool, oid string) (*Object, error) {
	op := radosclient.NewReadOp()
	st, data, xattrs, omap := op.Stat(), op.Read(0, firstData), op.GetXattrs(), op.OmapGetVals("", "", omapPerRead)
	ver, err := p.Read(ctx, oid, op, radosclient.OpFlagNone)
	if err != nil {
		return nil, err
	}
	o := &Object{Data: data.Data, Xattrs: xattrs.Xattrs, Omap: map[string][]byte{}, Version: ver, Mtime: st.ModTime}
	if o.Xattrs == nil {
		o.Xattrs = map[string][]byte{}
	}
	maps.Copy(o.Omap, omap.Values)
	more := omap.More
	for more || uint64(len(o.Data)) < st.Size {
		op := radosclient.NewReadOp()
		op.AssertVersion(ver)
		var rest *radosclient.ReadResult
		if at := uint64(len(o.Data)); at < st.Size {
			rest = op.Read(at, st.Size-at)
		}
		var page *radosclient.OmapResult
		if more {
			page = op.OmapGetVals(slices.Max(slices.Collect(maps.Keys(o.Omap))), "", omapPerRead)
		}
		if _, err := p.Read(ctx, oid, op, radosclient.OpFlagNone); err != nil {
			if changed(err) {
				return nil, errMoved
			}
			return nil, err
		}
		if rest != nil {
			if len(rest.Data) == 0 {
				return nil, fmt.Errorf("%d bytes of an object of %d, and no more", len(o.Data), st.Size)
			}
			o.Data = append(o.Data, rest.Data...)
		}
		if page != nil {
			maps.Copy(o.Omap, page.Values)
			more = page.More
		}
	}
	return o, nil
}

// changed reports whether err refuses an operation because the object is no
// longer the version it asserted: an older one than the object's is ERANGE, a
// newer one EOVERFLOW, which only a new object under the name gives.
func changed(err error) bool {
	e, ok := errors.AsType[*radosclient.Error](err)
	return errors.Is(err, radosclient.ErrRange) || errors.Is(err, radosclient.ErrNotFound) || ok && e.Errno == int32(syscall.EOVERFLOW)
}

// Apply runs one write on the object, past the tap, and fails the spec if
// Ceph refuses it.
func (c *Cluster) Apply(pool, ns, oid string, build func(w *radosclient.WriteOp, r denc.Release)) {
	GinkgoHelper()
	w := radosclient.NewWriteOp()
	build(w, c.Release())
	p := c.direct(pool, ns)
	err := c.write(p, oid, c.locator(p, oid), w)
	Expect(err).NotTo(HaveOccurred(), "writing %s", oid)
}

func (c *Cluster) write(p radosclient.Pool, oid, locator string, w *radosclient.WriteOp) error {
	ctx, cancel := c.context()
	defer cancel()
	if locator != "" {
		p = p.WithLocator(locator)
	}
	_, err := p.Write(ctx, oid, w, radosclient.OpFlagNone)
	return err
}

// Put stores an object that holds data and nothing else, in place of any
// there is.
func (c *Cluster) Put(pool, ns, oid string, data []byte) {
	GinkgoHelper()
	c.Store(pool, ns, oid, &Object{Data: data, Locator: c.locator(c.direct(pool, ns), oid)})
}

// Store stores a copy of o in place of any object there is, with its mtime
// when it has one. Its version is the cluster's to give.
func (c *Cluster) Store(pool, ns, oid string, o *Object) {
	GinkgoHelper()
	w := radosclient.NewWriteOp()
	w.Remove()
	w.SetStepFlags(radosclient.StepFlagFailOK)
	w.Create(false)
	if len(o.Data) > 0 {
		w.WriteFull(o.Data)
	}
	for k, v := range o.Xattrs {
		w.SetXattr(k, v)
	}
	if len(o.Omap) > 0 {
		w.OmapSet(o.Omap)
	}
	if !o.Mtime.IsZero() {
		w.SetMtime(o.Mtime)
	}
	Expect(c.write(c.direct(pool, ns), oid, o.Locator, w)).To(Succeed(), "storing %s", oid)
}

// Remove removes the object, which must exist: a spec that removes nothing has
// the name wrong, and stages nothing.
func (c *Cluster) Remove(pool, ns, oid string) {
	GinkgoHelper()
	Expect(c.remove(pool, ns, oid)).To(BeTrue(), "there is no object %s to remove", oid)
}

// remove reports whether there was an object to remove.
func (c *Cluster) remove(pool, ns, oid string) bool {
	GinkgoHelper()
	w := radosclient.NewWriteOp()
	w.Remove()
	p := c.direct(pool, ns)
	err := c.write(p, oid, c.locator(p, oid), w)
	if errors.Is(err, radosclient.ErrNotFound) {
		return false
	}
	Expect(err).NotTo(HaveOccurred(), "removing %s", oid)
	return true
}

// Edit changes the stored object, which must exist, to what fn makes of it, in
// one write that keeps its mtime unless fn sets another. An fn that changes
// nothing fails the spec, as what it was to stage is not there. When another
// writer changes the object meanwhile, fn runs again, on what that one stored.
// An index entry written this way is a damaged index; PutEntry writes one as
// radosgw's own calls do.
func (c *Cluster) Edit(pool, ns, oid string, fn func(o *Object)) {
	GinkgoHelper()
	p := c.direct(pool, ns)
	for try := range maxTries {
		was := c.load(pool, ns, oid)
		Expect(was).NotTo(BeNil(), "there is no object %s to edit", oid)
		o := was.Clone()
		fn(o)
		w := radosclient.NewWriteOp()
		w.AssertVersion(was.Version)
		if !difference(w, was, o) {
			Expect(try).NotTo(BeZero(), "the edit of %s changes nothing", oid)
			return // another writer made the change
		}
		err := c.write(p, oid, was.Locator, w)
		if changed(err) {
			continue
		}
		Expect(err).NotTo(HaveOccurred(), "editing %s", oid)
		return
	}
	Fail(fmt.Sprintf("%s changed under each of %d edits", oid, maxTries))
}

// amend runs fn once on the stored object, nil when there is none, and stores
// what fn changed in it over whatever is there by then.
func (c *Cluster) amend(pool, ns, oid string, fn func(o *Object)) {
	GinkgoHelper()
	was := c.load(pool, ns, oid)
	o := was.Clone()
	fn(o)
	if o == nil {
		return
	}
	w := radosclient.NewWriteOp()
	w.AssertExists()
	if difference(w, was, o) {
		Expect(c.write(c.direct(pool, ns), oid, was.Locator, w)).To(Succeed(), "storing what the spec changed in %s", oid)
	}
}

// difference adds to w what makes the object was into o, and reports whether
// that is anything.
func difference(w *radosclient.WriteOp, was, o *Object) bool {
	guards := len(w.Steps())
	if !bytes.Equal(was.Data, o.Data) {
		w.WriteFull(o.Data)
	}
	for k := range was.Xattrs {
		if _, ok := o.Xattrs[k]; !ok {
			w.RmXattr(k)
		}
	}
	for k, v := range o.Xattrs {
		if old, ok := was.Xattrs[k]; !ok || !bytes.Equal(old, v) {
			w.SetXattr(k, v)
		}
	}
	var gone []string
	for k := range was.Omap {
		if _, ok := o.Omap[k]; !ok {
			gone = append(gone, k)
		}
	}
	if len(gone) > 0 {
		w.OmapRmKeys(gone)
	}
	set := map[string][]byte{}
	for k, v := range o.Omap {
		if old, ok := was.Omap[k]; !ok || !bytes.Equal(old, v) {
			set[k] = v
		}
	}
	if len(set) > 0 {
		w.OmapSet(set)
	}
	if len(w.Steps()) == guards {
		if o.Mtime.Equal(was.Mtime) {
			return false
		}
		// The OSD keeps the mtime of an operation that writes nothing.
		w.Create(false)
	}
	w.SetMtime(o.Mtime)
	return true
}
