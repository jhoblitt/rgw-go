package driver

import (
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// normalName is RGWSI_SysObj_Cache's normal_name, "<pool>+<ns>+<oid>"
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L67-L72 at v19.2.6
// and v20.2.4). It keys the cache and picks the control object a notify
// goes to.
func normalName(p meta.Pool, oid string) string {
	return p.Name + "+" + p.NS + "+" + oid
}

// cacheInfo is ObjectCacheInfo without the wire form: flags names the parts
// that are set.
type cacheInfo struct {
	status   int32 // 0, or -ENOENT for a negative entry
	flags    uint32
	data     []byte
	xattrs   map[string][]byte
	rmxattrs map[string][]byte // the xattrs a modify-xattrs put removes
	size     uint64
	mtime    time.Time
	version  meta.ObjVersion
}

// clone returns a copy of i sharing nothing with it.
func (i cacheInfo) clone() cacheInfo {
	i.data = slices.Clone(i.data)
	i.xattrs = cloneAttrs(i.xattrs)
	i.rmxattrs = cloneAttrs(i.rmxattrs)
	return i
}

func cloneAttrs(m map[string][]byte) map[string][]byte {
	if m == nil {
		return nil
	}
	c := make(map[string][]byte, len(m))
	for k, v := range m {
		c[k] = slices.Clone(v)
	}
	return c
}

var (
	// errCacheMiss reports a lookup the cache cannot serve.
	errCacheMiss = errors.New("driver: metadata cache miss")
	// errNegativeEntry reports a lookup of an object the cache holds as
	// missing; get wraps it with radosclient.ErrNotFound.
	errNegativeEntry = errors.New("driver: cached negative entry")
)

// cacheEntry is ObjectCacheEntry: an entry, when it was put, and its place
// in the LRU.
type cacheEntry struct {
	name       string
	info       cacheInfo
	added      time.Time
	promoted   uint64 // lru_promotion_ts
	prev, next *cacheEntry
	listed     bool
}

// objectCache is ObjectCache (rgw_cache.cc at v19.2.6 and v20.2.4): an LRU
// that evicts once it holds more than rgw_cache_lru_size entries, expiring
// each rgw_cache_expiry_interval after it was put, with negative entries
// and per-flag partial hits, enabled only while every control watch is
// registered.
type objectCache struct {
	mu      sync.RWMutex
	enabled bool
	entries map[string]*cacheEntry
	lru     lru

	limit   uint64 // rgw_cache_lru_size as the unsigned radosgw compares it as
	window  uint64 // lru_window
	counter uint64 // lru_counter

	// starts counts the times the cache came on, and underWay holds the records
	// that reads and writes under way are of.
	starts   uint64
	underWay map[string]*recordOps

	expiry     time.Duration // 0 never expires
	domainRoot meta.Pool
	hidden     hiddenPools
	now        func() time.Time
}

// recordOps are the reads and writes of one record that are under way.
type recordOps struct {
	n     int    // how many
	drops uint64 // the invalidations of the record, and of its entry the erasures, since the first of them
}

// cacheOp is a read or a write of a record under way, which the cache knows of
// from before its first request is sent, so that it can tell whether the record
// was invalidated since. radosgw's knows of none, and stores what a read
// returns whatever happened meanwhile (docs/ceph-upstream-bugs.md, "radosgw
// caches a record that a read fetched before its invalidation").
type cacheOp struct {
	name   string
	ops    *recordOps
	drops  uint64 // ops's as it began
	starts uint64 // the cache's as it began
}

// newObjectCache returns a disabled cache of maxSize entries whose entries
// expire after expiry, 0 for never, and which normalizes a notify for an
// object without an oid onto domainRoot.
func newObjectCache(maxSize int, expiry time.Duration, domainRoot meta.Pool, now func() time.Time) *objectCache {
	// touch_lru compares the size with (size_t)rgw_cache_lru_size, and
	// set_ctx keeps half the option in the unsigned lru_window
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L246,
	// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.h#L209 at v19.2.6).
	// Go's conversions wrap a negative size as C++'s do: it never evicts,
	// and below -1 a hit never promotes.
	return &objectCache{
		entries: map[string]*cacheEntry{}, underWay: map[string]*recordOps{},
		limit:  uint64(maxSize),     //nolint:gosec // wraps as radosgw's size_t cast does
		window: uint64(maxSize / 2), //nolint:gosec // wraps as radosgw's unsigned lru_window does
		expiry: expiry, domainRoot: domainRoot, now: now,
	}
}

// lookup classifies name's entry with at least the read lock held.
func (c *objectCache) lookup(name string) (e *cacheEntry, expired, promote bool) {
	if !c.enabled {
		return nil, false, false
	}
	e = c.entries[name]
	switch {
	case e == nil:
		return nil, false, false
	case c.expiry > 0 && c.now().Sub(e.added) > c.expiry:
		return e, true, false
	}
	return e, false, c.counter-e.promoted > c.window
}

// get is ObjectCache::get
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L13-L96):
// it misses while disabled, on an absent or expired entry, which it erases,
// and on an entry lacking one of mask's flags, and it returns a negative
// entry as errNegativeEntry. It takes the write lock only to erase or to
// promote an entry the LRU has moved more than lru_window touches past: half
// the cache until the first flush, and 0 after it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L321-L328).
func (c *objectCache) get(name string, mask uint32) (cacheInfo, error) {
	c.mu.RLock()
	e, expired, promote := c.lookup(name)
	if e != nil && !expired && !promote {
		defer c.mu.RUnlock()
		return serve(e.info, mask)
	}
	c.mu.RUnlock()
	if e == nil {
		return cacheInfo{}, errCacheMiss
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	e, expired, promote = c.lookup(name)
	switch {
	case e == nil:
		return cacheInfo{}, errCacheMiss
	case expired:
		c.erase(name)
		return cacheInfo{}, errCacheMiss
	case promote:
		c.touch(e)
	}
	return serve(e.info, mask)
}

// serve answers a lookup from a live entry.
func serve(info cacheInfo, mask uint32) (cacheInfo, error) {
	if info.status == -int32(syscall.ENOENT) {
		return cacheInfo{}, fmt.Errorf("%w: %w", errNegativeEntry, radosclient.ErrNotFound)
	}
	if info.flags&mask != mask {
		return cacheInfo{}, errCacheMiss
	}
	return info.clone(), nil
}

// begin tells the cache of a read or a write of name's record, before its
// first request is sent. The caller ends it.
func (c *objectCache) begin(name string) *cacheOp {
	c.mu.Lock()
	defer c.mu.Unlock()
	ops := c.underWay[name]
	if ops == nil {
		ops = &recordOps{}
		c.underWay[name] = ops
	}
	ops.n++
	return &cacheOp{name: name, ops: ops, drops: ops.drops, starts: c.starts}
}

// end forgets o, and with the last one of a record under way what the cache
// remembers of the record's invalidations.
func (c *objectCache) end(o *cacheOp) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o.ops.n--
	if o.ops.n == 0 {
		delete(c.underWay, o.name)
	}
}

// current reports whether the record of o was not invalidated since o began,
// nor its entry erased, and the cache was on all the while: one that went off
// has come on since, or is off. c.mu is held.
func (c *objectCache) current(o *cacheOp) bool {
	return c.enabled && o.starts == c.starts && o.drops == o.ops.drops
}

// keep puts what the read o returned, while o is current.
func (c *objectCache) keep(o *cacheOp, info cacheInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.current(o) {
		c.put(o.name, info)
	}
}

// wrote puts what the write o left in RADOS, as keep does. The write
// invalidates the record for whatever else of it is under way. One that may
// not leave its record drops the entry, since of two writes that cross either
// may be the later one.
func (c *objectCache) wrote(o *cacheOp, info cacheInfo) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.current(o) {
		c.erase(o.name)
		return
	}
	c.invalidated(o.name)
	c.put(o.name, info)
}

// put is ObjectCache::put
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L142-L215):
// it restarts the entry's expiry and moves it to the LRU's back, then merges
// info into it by info.flags. An entry with a higher version of info's tag is
// erased instead. Either of the two may be the later: a read answered before
// another puts a version that is gone, and a radosgw's put of a metadata
// document takes the record's version down, which none of rgw-go's does
// (writeVersion). v20.2.5 keeps the entry
// (https://github.com/ceph/ceph/blob/v20.2.6/src/rgw/rgw_cache.cc#L153-L164),
// and so serves the record from before such a document
// (docs/ceph-upstream-bugs.md, "radosgw v20.2.5 and v20.2.6 serve the old
// record after a metadata put that lowers its version"). The cache is on and
// c.mu is held.
func (c *objectCache) put(name string, info cacheInfo) {
	e := c.entries[name]
	if e == nil {
		e = &cacheEntry{name: name}
		c.entries[name] = e
	}
	if e.info.flags&info.flags&meta.CacheFlagObjVersion != 0 && e.info.version.Tag == info.version.Tag && e.info.version.Ver > info.version.Ver {
		c.erase(name)
		return
	}
	e.added = c.now()
	c.touch(e)

	t := &e.info
	t.status = info.status
	if info.status < 0 {
		t.flags, t.xattrs, t.data = 0, nil, nil
		return
	}
	// A put must carry the version for the entry to keep one.
	t.flags &^= meta.CacheFlagObjVersion
	t.flags |= info.flags
	switch {
	case info.flags&meta.CacheFlagMeta != 0:
		t.size, t.mtime = info.size, info.mtime
	case info.flags&meta.CacheFlagModifyXattrs == 0:
		t.flags &^= meta.CacheFlagMeta
	}
	switch {
	case info.flags&meta.CacheFlagXattrs != 0:
		t.xattrs = cloneAttrs(info.xattrs)
	case info.flags&meta.CacheFlagModifyXattrs != 0:
		if t.xattrs == nil {
			t.xattrs = map[string][]byte{}
		}
		for k := range info.rmxattrs {
			delete(t.xattrs, k)
		}
		maps.Copy(t.xattrs, cloneAttrs(info.xattrs))
	}
	if info.flags&meta.CacheFlagData != 0 {
		t.data = slices.Clone(info.data)
	}
	if info.flags&meta.CacheFlagObjVersion != 0 {
		t.version = info.version
	}
}

// touch is touch_lru
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L243-L281):
// it evicts from the front while the cache holds more than its limit,
// stopping at e itself, then moves e to the back. Evicting before inserting
// leaves the cache one entry past its limit.
func (c *objectCache) touch(e *cacheEntry) {
	for c.lru.len > c.limit && c.lru.head != e {
		c.erase(c.lru.head.name)
	}
	c.lru.remove(e)
	c.lru.pushBack(e)
	c.counter++
	e.promoted = c.counter
}

// erase removes name's entry, if there is one, and keeps out what the reads
// and writes of the record that are under way hold: put tells an older record
// by the entry, so with the entry gone, whatever took it, one that was sent
// before the entry's own read would be stored and served after it. c.mu is
// held.
func (c *objectCache) erase(name string) {
	c.invalidated(name)
	if e := c.entries[name]; e != nil {
		c.lru.remove(e)
		delete(c.entries, name)
	}
}

// invalidateRemove is ObjectCache::invalidate_remove
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L217-L241):
// it removes name's entry and reports whether there was one, and never
// leaves a negative entry behind. Nor does a read of the record that is under
// way leave one, whether there was an entry or not.
func (c *objectCache) invalidateRemove(name string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	had := c.entries[name] != nil
	c.erase(name)
	return had
}

// invalidated notes an invalidation of name's record for the reads and writes
// of it that are under way. c.mu is held.
func (c *objectCache) invalidated(name string) {
	if ops := c.underWay[name]; ops != nil {
		ops.drops++
	}
}

// dropOther removes name's entry unless it is of version v, as read from RADOS:
// a notify that never came leaves such an entry. Taking an entry that a later
// write has put since that read costs a read, where putting what the read found
// in its place would undo it. Without an entry of v nothing says that a read
// under way holds v rather than what the missed notify was for, so none of
// them is put, whether or not there was an entry to remove.
func (c *objectCache) dropOther(name string, v meta.ObjVersion) {
	c.mu.Lock()
	defer c.mu.Unlock()
	e := c.entries[name]
	if e != nil && e.info.flags&meta.CacheFlagObjVersion != 0 && e.info.version == v {
		return
	}
	c.erase(name)
}

// setEnabled is ObjectCache::set_enabled
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L303-L312);
// disabling flushes every entry. The flush zeroes lru_window as
// do_invalidate_all does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_cache.cc#L321-L328),
// so from then on a hit promotes any entry touched since. Nothing under way
// at the time is put: while the cache is off no notify reaches it.
func (c *objectCache) setEnabled(on bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.enabled = on
	if on {
		c.starts++
	} else {
		clear(c.entries)
		c.lru = lru{}
		c.counter, c.window = 0, 0
	}
}

// onNotify handles a control notify by invalidating the object it names,
// whichever op it carries, and never stores its record: radosgw puts an
// UPDATE_OBJ record into its cache unchecked
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L489-L492 at v19.2.6
// and v20.2.4; docs/ceph-upstream-bugs.md, "radosgw caches any
// control-pool UPDATE_OBJ notify payload unchecked"). An object without
// an oid names the pool's entry in the domain root, as
// normalize_pool_and_obj does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L74-L83).
func (c *objectCache) onNotify(info meta.CacheNotifyInfo) {
	if info.Op != meta.CacheUpdateObj && info.Op != meta.CacheInvalidateObj {
		slog.Warn("invalidating for a control notify of an unknown op",
			slog.Uint64("op", uint64(info.Op)), slog.String("pool", info.Obj.Pool.String()), c.hidden.attr(info.Obj.Pool, info.Obj.OID))
	}
	pool, oid := info.Obj.Pool, info.Obj.OID
	if oid == "" {
		pool, oid = c.domainRoot, info.Obj.Pool.Name
	}
	c.invalidateRemove(normalName(pool, oid))
}

// lru orders the cache's entries from the next to be evicted, head, to the
// most recently touched, tail.
type lru struct {
	head, tail *cacheEntry
	len        uint64
}

func (l *lru) pushBack(e *cacheEntry) {
	e.prev, e.next, e.listed = l.tail, nil, true
	if l.tail == nil {
		l.head = e
	} else {
		l.tail.next = e
	}
	l.tail = e
	l.len++
}

// remove takes e out of the list; an entry not in it is left alone.
func (l *lru) remove(e *cacheEntry) {
	if !e.listed {
		return
	}
	if e.prev == nil {
		l.head = e.next
	} else {
		e.prev.next = e.next
	}
	if e.next == nil {
		l.tail = e.prev
	} else {
		e.next.prev = e.prev
	}
	e.prev, e.next, e.listed = nil, nil, false
	l.len--
}
