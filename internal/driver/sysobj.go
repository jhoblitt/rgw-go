package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// sysObj names a metadata object.
type sysObj struct {
	pool meta.Pool
	oid  string
}

// sysobjReadSize is the buffer a metadata read starts with. radosgw reads a
// system object whole into a bufferlist; the seam reads into a buffer sized
// up front (docs/cgo-limitations.md, "A read needs its buffer sized up
// front"), and librados charges the objecter's byte budget the length asked
// for, so a read starts small and reads an object its stat shows larger
// again at that size.
const sysobjReadSize = 4 << 10

// sysobjReadTries bounds the reads of an object that keeps growing past the
// size the last read's stat reported.
const sysobjReadTries = 4

// sysobjs is RGWSI_SysObj_Cache over RGWSI_SysObj_Core
// (services/svc_sys_obj_cache.cc and svc_sys_obj_core.cc at v19.2.6 and
// v20.2.4): metadata objects read through the cache and written with a
// cache notify to every gateway.
type sysobjs struct {
	pools   *poolCache
	cache   *objectCache
	notify  *notifier
	hidden  hiddenPools
	release denc.Release
	now     func() time.Time

	lateWait time.Duration // lateChange, but in specs
	stopping chan struct{} // closed by endWaits
	stopOnce sync.Once
}

// openSysObj builds the metadata cache and the notifier on the zone's
// control pool and creates the control objects, as radosgw's notify service
// does at start (init_watch,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_notify.cc#L199-L264 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_notify.cc#L162-L224 at v20.2.4),
// whose failure fails radosgw's start. The cache stays disabled until every
// control watch is registered, and for good when rgw_cache_enabled is
// false, while the notifier still watches and sends (docs/differences.md).
func openSysObj(ctx context.Context, pools *poolCache, params meta.ZoneParams, o options, r denc.Release) (*sysobjs, error) {
	hidden := newHiddenPools(params)
	cache := newObjectCache(o.cacheLRUSize, o.cacheExpiry, params.DomainRoot, time.Now)
	cache.hidden = hidden
	control, err := pools.get(ctx, params.ControlPool)
	if err != nil {
		return nil, err
	}
	onEnabled := cache.setEnabled
	if !o.cacheEnabled {
		onEnabled = func(bool) {}
	}
	n := newNotifier(control, controlOIDs(o.numControlOIDs), r, o.maxNotifyRetries, cache.onNotify, onEnabled)
	n.hidden = hidden
	if err := n.createControlObjects(ctx); err != nil {
		return nil, err
	}
	return &sysobjs{pools: pools, cache: cache, notify: n, hidden: hidden, release: r, now: time.Now, lateWait: lateChange, stopping: make(chan struct{})}, nil
}

// readParams says what a read returns. attrs are the user.rgw. xattrs
// unless rawAttrs asks for every one, as radosgw's raw_attrs does. With objv
// the read checks the version objv read before, when it reads RADOS, and
// leaves objv holding the version read. past reads RADOS past the cache.
type readParams struct {
	data, attrs, meta bool
	rawAttrs          bool
	objv              *objv
	past              bool
}

// readResult is what a read returns: each part only when readParams asked
// for it, the size and mtime with meta and the version with objv. rados is
// the version RADOS keeps for the object, 0 for a read the cache served.
type readResult struct {
	data    []byte
	attrs   map[string][]byte
	size    uint64
	mtime   time.Time
	version meta.ObjVersion
	rados   uint64
}

// read is RGWSI_SysObj_Cache::read over RGWSI_SysObj_Core::read
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L113-L240,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_core.cc#L129-L203):
// a hit serves the entry, a cached negative is ENOENT, and a miss reads
// RADOS and caches what it read, ENOENT as a negative entry. A miss asks
// RADOS for the stat and every xattr whatever p asks for, so the entry
// serves a later read of them too. With past the read takes nothing from the
// cache and leaves it as it is, so it neither trusts an entry a missed
// notify left stale nor replaces one a later write put.
func (s *sysobjs) read(ctx context.Context, o sysObj, p readParams) (readResult, error) {
	name := normalName(o.pool, o.oid)
	var mask uint32
	if p.data {
		mask |= meta.CacheFlagData
	}
	if p.attrs {
		mask |= meta.CacheFlagXattrs
	}
	if p.meta {
		mask |= meta.CacheFlagMeta
	}
	if p.objv != nil {
		mask |= meta.CacheFlagObjVersion
	}
	info, ver, err := cacheInfo{}, uint64(0), errCacheMiss
	if !p.past {
		info, err = s.cache.get(name, mask)
	}
	switch {
	case errors.Is(err, errNegativeEntry):
		return readResult{}, fmt.Errorf("reading %s: %w", s.hidden.name(o.pool, o.oid), err)
	case err != nil:
		if info, ver, err = s.readMiss(ctx, o, name, p); err != nil {
			return readResult{}, err
		}
	}
	res := readResult{rados: ver}
	if p.data {
		res.data = info.data
	}
	switch {
	case p.attrs && p.rawAttrs:
		res.attrs = info.xattrs
	case p.attrs:
		res.attrs = filterRGWAttrs(info.xattrs)
	}
	if p.meta {
		res.size, res.mtime = info.size, info.mtime
	}
	if p.objv != nil {
		res.version = info.version
		p.objv.read = info.version
	}
	return res, nil
}

// readMiss reads o from RADOS and, but for a read past the cache, caches what
// it read, a missing object as a negative entry; it returns the version RADOS
// keeps for the object too. radosgw caches no other failure
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L200-L205).
// What it read stays out of the cache when the record was invalidated since the
// read was sent (objectCache.keep).
func (s *sysobjs) readMiss(ctx context.Context, o sysObj, name string, p readParams) (cacheInfo, uint64, error) {
	keep := func(cacheInfo) {}
	if !p.past {
		reading := s.cache.begin(name)
		defer s.cache.end(reading)
		keep = func(info cacheInfo) { s.cache.keep(reading, info) }
	}
	pool, err := s.pools.get(ctx, o.pool)
	if err != nil {
		return cacheInfo{}, 0, err
	}
	info, ver, err := s.readRADOS(ctx, pool, o.oid, p)
	if err != nil {
		if errors.Is(err, radosclient.ErrNotFound) {
			keep(cacheInfo{status: -int32(syscall.ENOENT)})
		}
		return cacheInfo{}, 0, fmt.Errorf("reading %s: %w", s.hidden.name(o.pool, o.oid), s.hidden.hide(o.pool, err))
	}
	keep(info)
	return info, ver, nil
}

// readRADOS reads oid in one op: the tracker's check and read, the data
// when p asks for it, the stat and every xattr. An object larger than the
// read's buffer is read again whole at the size the stat reported. It returns
// the version RADOS keeps for the object too, which every write moves on.
func (s *sysobjs) readRADOS(ctx context.Context, pool radosclient.Pool, oid string, p readParams) (cacheInfo, uint64, error) {
	size := uint64(sysobjReadSize)
	for range sysobjReadTries {
		rop := radosclient.NewReadOp()
		var objv *version.ReadResult
		if p.objv != nil {
			objv = p.objv.prepareRead(rop, s.release)
		}
		var data *radosclient.ReadResult
		if p.data {
			data = rop.Read(0, size)
		}
		stat := rop.Stat()
		xattrs := rop.GetXattrs()
		ver, err := pool.Read(ctx, oid, rop, radosclient.OpFlagNone)
		if err != nil {
			return cacheInfo{}, 0, err
		}
		if err := errors.Join(stat.Err, xattrs.Err); err != nil {
			return cacheInfo{}, 0, err
		}
		info := cacheInfo{
			flags:  meta.CacheFlagXattrs | meta.CacheFlagMeta,
			xattrs: xattrs.Xattrs, size: stat.Size, mtime: stat.ModTime,
		}
		if data != nil {
			if data.Err != nil {
				return cacheInfo{}, 0, data.Err
			}
			d := data.Data[:data.N]
			if stat.Size > uint64(len(d)) {
				size = stat.Size
				continue
			}
			info.flags |= meta.CacheFlagData
			info.data = d
		}
		if objv != nil {
			v, err := objv.Version()
			if err != nil {
				return cacheInfo{}, 0, err
			}
			info.flags |= meta.CacheFlagObjVersion
			info.version = fromCls(v)
		}
		return info, ver, nil
	}
	return cacheInfo{}, 0, fmt.Errorf("object grew past each of %d reads", sysobjReadTries)
}

// filterRGWAttrs is rgw_filter_attrset with RGW_ATTR_PREFIX
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_tools.cc#L285-L296 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_tools.cc#L301-L312 at v20.2.4):
// the user.rgw. xattrs alone.
func filterRGWAttrs(attrs map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(attrs))
	for k, v := range attrs {
		if strings.HasPrefix(k, meta.AttrPrefix) {
			out[k] = v
		}
	}
	return out
}

// write is RGWSI_SysObj_Cache::write over RGWSI_SysObj_Core::write
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L312-L354,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_core.cc#L477-L542):
// an exclusive create, or a remove that may fail and a create, then v's
// version steps, the mtime, the data and each attr with a value, in one op.
// It returns the mtime stored, which is now when mtime is zero. A failed
// write invalidates the entry here, as radosgw's does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L349-L351),
// and one that may have landed everywhere (run); a written one is cached and
// distributed.
func (s *sysobjs) write(ctx context.Context, o sysObj, data []byte, attrs map[string][]byte, exclusive bool, mtime time.Time, v *objv) (time.Time, error) {
	name := normalName(o.pool, o.oid)
	if mtime.IsZero() {
		mtime = s.now()
	}
	wop := radosclient.NewWriteOp()
	if v != nil {
		for _, k := range slices.Sorted(maps.Keys(v.holds)) {
			wop.CmpXattr(k, radosclient.CmpEQ, v.holds[k])
		}
	}
	if exclusive {
		wop.Create(true)
	} else {
		wop.Remove()
		wop.SetStepFlags(radosclient.StepFlagFailOK)
		wop.Create(false)
	}
	if v != nil {
		v.prepareWrite(wop, s.release)
	}
	wop.SetMtime(mtime)
	wop.WriteFull(data)
	setXattrs(wop, attrs)
	writing := s.cache.begin(name)
	defer s.cache.end(writing)
	if err := s.run(ctx, o, name, wop); err != nil {
		s.cache.invalidateRemove(name)
		return time.Time{}, fmt.Errorf("writing %s: %w", s.hidden.name(o.pool, o.oid), s.hidden.hide(o.pool, err))
	}
	if v != nil {
		v.applyWrite()
	}
	info := cacheInfo{
		flags: meta.CacheFlagXattrs | meta.CacheFlagData | meta.CacheFlagMeta,
		data:  data, xattrs: attrs, size: uint64(len(data)), mtime: mtime,
	}
	if v != nil && v.read.Ver != 0 {
		info.flags |= meta.CacheFlagObjVersion
		info.version = v.read
	}
	s.update(ctx, o, writing, info)
	return mtime, nil
}

// setAttrs is RGWSI_SysObj_Cache::set_attrs over RGWSI_SysObj_Core::set_attrs
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L277-L310,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_core.cc#L237-L291):
// an exclusive create when asked, v's version steps, the removals, then
// each attr with a value, in one op that is not sent when it holds no step.
// A failed change invalidates the entry as a failed write does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L305-L307);
// an applied one is merged into it and distributed.
func (s *sysobjs) setAttrs(ctx context.Context, o sysObj, set map[string][]byte, rm []string, exclusive bool, v *objv) error {
	name := normalName(o.pool, o.oid)
	wop := radosclient.NewWriteOp()
	if exclusive {
		wop.Create(true)
	}
	if v != nil {
		v.prepareWrite(wop, s.release)
	}
	rmattrs := make(map[string][]byte, len(rm))
	for _, k := range rm {
		rmattrs[k] = nil
	}
	for _, k := range slices.Sorted(maps.Keys(rmattrs)) {
		wop.RmXattr(k)
	}
	setXattrs(wop, set)
	writing := s.cache.begin(name)
	defer s.cache.end(writing)
	if len(wop.Steps()) > 0 {
		if err := s.run(ctx, o, name, wop); err != nil {
			s.cache.invalidateRemove(name)
			return fmt.Errorf("setting attrs of %s: %w", s.hidden.name(o.pool, o.oid), s.hidden.hide(o.pool, err))
		}
		if v != nil {
			v.applyWrite()
		}
	}
	info := cacheInfo{flags: meta.CacheFlagModifyXattrs, xattrs: set, rmxattrs: rmattrs}
	if v != nil && v.read.Ver != 0 {
		info.flags |= meta.CacheFlagObjVersion
		info.version = v.read
	}
	s.update(ctx, o, writing, info)
	return nil
}

// remove is RGWSI_SysObj_Cache::remove over RGWSI_SysObj_Core::remove
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L86-L111,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_core.cc#L451-L475):
// v's version steps and the removal in one op; once it succeeds the entry
// is invalidated here and on every gateway. radosgw leaves the entry
// alone when the removal fails, and so does remove, unless the removal
// may have landed (run).
func (s *sysobjs) remove(ctx context.Context, o sysObj, v *objv) error {
	wop := radosclient.NewWriteOp()
	if v != nil {
		v.prepareWrite(wop, s.release)
	}
	wop.Remove()
	name := normalName(o.pool, o.oid)
	if err := s.run(ctx, o, name, wop); err != nil {
		return fmt.Errorf("removing %s: %w", s.hidden.name(o.pool, o.oid), s.hidden.hide(o.pool, err))
	}
	s.invalidate(ctx, o, name)
	return nil
}

// removeAt removes o, which a read found at version ver, in one op that
// asserts it. That is the version RADOS keeps, which holds for an object that
// carries no cls version too. One written or gone since fails with an error
// radosclient.ReplyVersion takes. A failure drops the local entry.
func (s *sysobjs) removeAt(ctx context.Context, o sysObj, ver uint64) error {
	wop := radosclient.NewWriteOp()
	wop.AssertVersion(ver)
	wop.Remove()
	name := normalName(o.pool, o.oid)
	if err := s.run(ctx, o, name, wop); err != nil {
		s.cache.invalidateRemove(name)
		return fmt.Errorf("removing %s: %w", s.hidden.name(o.pool, o.oid), s.hidden.hide(o.pool, err))
	}
	s.invalidate(ctx, o, name)
	return nil
}

// rewriteAt writes data, which o holds at the RADOS version ver, over itself, so
// that a removal which read o before fails its check.
func (s *sysobjs) rewriteAt(ctx context.Context, o sysObj, data []byte, ver uint64) error {
	wop := radosclient.NewWriteOp()
	wop.AssertVersion(ver)
	wop.WriteFull(data)
	if err := s.run(ctx, o, normalName(o.pool, o.oid), wop); err != nil {
		return fmt.Errorf("rewriting %s: %w", s.hidden.name(o.pool, o.oid), s.hidden.hide(o.pool, err))
	}
	return nil
}

// removeIf removes o, read past the cache, while mine, given its data, says
// so. It is no failure when o is missing, not mine, or written since the read,
// which lost reports.
// The local entry is dropped first, so a stale one does not outlive what the
// read found.
func (s *sysobjs) removeIf(ctx context.Context, o sysObj, mine func(data []byte) (bool, error)) (lost bool, err error) {
	s.cache.invalidateRemove(normalName(o.pool, o.oid))
	res, err := s.read(ctx, o, readParams{data: true, past: true})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, nil
	case err != nil:
		return false, err
	}
	ok, err := mine(res.data)
	if err != nil || !ok {
		return false, err
	}
	err = s.removeAt(ctx, o, res.rados)
	if radosclient.ReplyVersion(err) {
		return true, nil
	}
	return false, err
}

// lateChange bounds the wait for the answer to a change whose request has
// ended.
const lateChange = 30 * time.Second

// run runs wop, a change of the object o whose entry is name's, and returns
// once it is answered. A change that fails and may have landed all the same
// invalidates the record on every gateway, since each may hold it as it was.
//
// A change is not cut off with ctx, as ending the client's wait for one does
// not stop it (docs/cgo-limitations.md, "Cancellation stops only the client"),
// and an invalidation sent while it is on its way can come before it: a
// gateway that reads the record in between keeps the old one, with no further
// notify to drop it. So the request that ctx ends stays for the answer, as
// radosgw's does whatever becomes of the client, but for lateChange at most, or
// until endWaits. It keeps its place under rgw_max_concurrent_requests
// meanwhile, for its notify too, which bounds what the requests of clients that
// left hold. radosgw sends nothing for a change answered with a timeout.
func (s *sysobjs) run(ctx context.Context, o sysObj, name string, wop *radosclient.WriteOp) error {
	pool, err := s.pools.get(ctx, o.pool)
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err() // nothing is sent
	}
	sent, stop := context.WithCancel(context.WithoutCancel(ctx))
	defer stop()
	defer context.AfterFunc(ctx, func() {
		defer stop()
		late := time.NewTimer(s.lateWait)
		defer late.Stop()
		select {
		case <-sent.Done(): // answered
		case <-late.C:
		case <-s.stopping:
		}
	})()
	_, err = pool.Write(sent, o.oid, wop, radosclient.OpFlagNone)
	if outcomeUnknown(err) {
		s.invalidate(ctx, o, name)
	}
	return err
}

// endWaits ends the waits of run for the changes whose request has ended, and
// leaves later ones none.
func (s *sysobjs) endWaits() { s.stopOnce.Do(func() { close(s.stopping) }) }

// setXattrs adds a SetXattr for each attr with a value, in name order as
// radosgw's map holds them; radosgw skips an empty one
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_core.cc#L518-L526,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_core.cc#L268-L276).
func setXattrs(wop *radosclient.WriteOp, attrs map[string][]byte) {
	for _, k := range slices.Sorted(maps.Keys(attrs)) {
		if len(attrs[k]) > 0 {
			wop.SetXattr(k, attrs[k])
		}
	}
}

// update merges info, which writing left in RADOS, into the local entry unless
// the record was invalidated meanwhile, then distributes it as an
// UPDATE_OBJ record, in radosgw's order
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L301-L302,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L345-L346),
// so a newer record announced meanwhile invalidates this one rather than
// being overwritten by it. This gateway's own watch receives
// the record too and, since a notify of either op invalidates here, drops
// the entry; the next lookup reads RADOS.
func (s *sysobjs) update(ctx context.Context, o sysObj, writing *cacheOp, info cacheInfo) {
	s.cache.wrote(writing, info)
	s.distribute(ctx, o, writing.name, meta.CacheNotifyInfo{
		Op: meta.CacheUpdateObj, Obj: meta.RawObj{Pool: o.pool, OID: o.oid}, ObjInfo: info.wire(),
	})
}

// invalidate drops name's entry here and, with an INVALIDATE_OBJ record, on
// every gateway.
func (s *sysobjs) invalidate(ctx context.Context, o sysObj, name string) {
	s.cache.invalidateRemove(name)
	s.distribute(ctx, o, name, meta.CacheNotifyInfo{Op: meta.CacheInvalidateObj, Obj: meta.RawObj{Pool: o.pool, OID: o.oid}})
}

// contextEnded reports whether err is a context's cancellation or deadline.
func contextEnded(err error) bool {
	return errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)
}

// distribute sends info to every gateway. A failure is logged and does not
// fail the change, as radosgw's is not
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L105-L108,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L302-L304,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/services/svc_sys_obj_cache.cc#L346-L348).
// The notify follows a change that has applied, or may have, so it does
// not end with the caller's context, which ends when a client disconnects;
// radosgw never cancels it. It is bounded by librados's notify timeout and
// rgw_max_notify_retries.
func (s *sysobjs) distribute(ctx context.Context, o sysObj, name string, info meta.CacheNotifyInfo) {
	if err := s.notify.distribute(context.WithoutCancel(ctx), name, info); err != nil {
		slog.ErrorContext(ctx, "distributing a cache notify",
			slog.String("pool", o.pool.String()), s.hidden.attr(o.pool, o.oid), slog.Any("error", err))
	}
}

// wire is the record a cache notify carries for i.
func (i cacheInfo) wire() meta.ObjectCacheInfo {
	return meta.ObjectCacheInfo{
		Status: i.status, Flags: i.flags, Data: i.data, Xattrs: i.xattrs, RMXattrs: i.rmxattrs,
		Meta: meta.ObjectMetaInfo{Size: i.size, Mtime: meta.Time{Time: i.mtime}}, Version: i.version,
	}
}
