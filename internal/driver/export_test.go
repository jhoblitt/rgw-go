package driver

import (
	"context"
	"errors"
	"hash"
	"io"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// CaptureLog is captureLog for the external specs.
var CaptureLog = captureLog

// CaptureDebugLog is CaptureLog keeping slog's debug lines, which
// captureLog's handler drops.
func CaptureDebugLog(w io.Writer) (restore func()) {
	restore = captureLog(w)
	slog.SetDefault(slog.New(slog.NewJSONHandler(w, &slog.HandlerOptions{Level: slog.LevelDebug})))
	return restore
}

// NamesPartForTest reports whether a version of manifest m names the upload of
// part under prefix (namedParts).
func NamesPartForTest(m *meta.Manifest, prefix string, part uint32) bool {
	var named namedParts
	named.add(m)
	return named.has(prefix, part)
}

// ChecksumBatchForTest writes p, unless it is empty, to the checksum sink of
// req for a body of size bytes, -1 when unknown, as the plaintext stage
// writes its sinks, and returns the size of the CRC64NVME batch the sink
// then holds, 0 for none.
func ChecksumBatchForTest(req *op.ChecksumRequest, size int64, p []byte) (int, error) {
	c, err := newChecksumSink(req, size)
	if err != nil {
		return 0, err
	}
	if len(p) > 0 {
		if _, err := c.Write(p); err != nil {
			return 0, err
		}
	}
	if c.batch == nil {
		return 0, nil
	}
	return c.batch.Size(), nil
}

// ChecksumSinkForTest is the checksum sink of req for a body of size bytes,
// and what finishes it once the body is read.
func ChecksumSinkForTest(req *op.ChecksumRequest, size int64) (sink io.Writer, finish func() error, err error) {
	c, err := newChecksumSink(req, size)
	if err != nil {
		return nil, nil, err
	}
	return c, func() error { _, err := c.finish(denc.Tentacle); return err }, nil
}

// CombineChecksums is combineChecksums for the external specs.
var CombineChecksums = combineChecksums

// ReadAccount is readAccount for the external specs.
var ReadAccount = (*Store).readAccount

// OwnerBucketsObj is ownerBucketsObj for the external specs: the pool and
// oid of an owner's bucket list.
func OwnerBucketsObj(s *Store, owner meta.Owner) (meta.Pool, string) {
	o := s.ownerBucketsObj(owner)
	return o.pool, o.oid
}

// ZoneForTest is the zone a Store from NewStoreForTest serves.
type ZoneForTest struct {
	Params    meta.ZoneParams
	ZoneGroup meta.ZoneGroup
}

// ReadConfigForTest is the read path's options for NewStoreForTest:
// rgw_max_chunk_size, rgw_get_obj_max_req_size and rgw_get_obj_window_size.
type ReadConfigForTest struct{ Chunk, MaxReq, Window uint64 }

// NewStoreForTest builds a Squid Store over cluster that serves zone with
// cfg, skipping Open's zone resolution and control objects, for a spec that
// reaches no cluster.
func NewStoreForTest(cluster radosclient.Cluster, zone ZoneForTest, cfg ReadConfigForTest) *Store {
	s := &Store{
		cluster: cluster,
		release: denc.Squid,
		zone:    &zoneConfig{Params: zone.Params, ZoneGroup: zone.ZoneGroup},
		pools:   newPoolCache(cluster),
		readCfg: readConfig{chunk: cfg.Chunk, maxReq: cfg.MaxReq, window: cfg.Window},
		mem:     newMemBudget(math.MaxInt64, memStartWait),
		bufs:    newBufLists(math.MaxInt64),
		quota:   newStatsCaches(options{bucketQuotaCacheSize: 10000, bucketQuotaTTL: 600 * time.Second}, time.Now),
	}
	s.bgAIO = semaphore.NewWeighted(1)
	return s
}

// SetSweepLimitForTest makes n the most stripes a listing's sweep of a
// head's multipart parts walks.
func (s *Store) SetSweepLimitForTest(n int) { s.sweepLimit = n }

// RetryAfterForTest is retryAfter.
var RetryAfterForTest = retryAfter

// ServedReleaseForTest is servedRelease.
var ServedReleaseForTest = servedRelease

// SetLCSleepForTest makes sleep the wait between tries of a lifecycle shard
// another holder has locked.
func SetLCSleepForTest(s *Store, sleep func(ctx context.Context, d time.Duration) error) {
	s.lc.sleep = sleep
}

// HoldSuggestSlotsForTest takes every slot listing suggestions are sent
// under until release runs.
func HoldSuggestSlotsForTest(s *Store) (release func()) {
	n := int64(max(s.opts.bucketIndexMaxAIO, 1))
	if !s.bgAIO.TryAcquire(n) {
		panic("driver: a suggestion slot is busy")
	}
	return func() { s.bgAIO.Release(n) }
}

// SuggestionsDoneForTest reports whether no listing suggestion of s is under
// way.
func SuggestionsDoneForTest(s *Store) bool {
	n := int64(max(s.opts.bucketIndexMaxAIO, 1))
	if !s.bgAIO.TryAcquire(n) {
		return false
	}
	s.bgAIO.Release(n)
	return true
}

// StoresNullForTest is storesNull.
func StoresNullForTest(st *op.ObjectState) bool { return storesNull(st) }

// SettledPlainForTest is settledPlain.
func SettledPlainForTest(en rgw.DirEntry, bi rgw.BIEntry) bool { return settledPlain(en, bi) }

// DataPoolForTest is dataPool for the external specs.
func (s *Store) DataPoolForTest(rule meta.PlacementRule, bucket meta.BucketID) (meta.Pool, bool) {
	return s.dataPool(rule, bucket)
}

// IndexPoolForTest is indexPool for the external specs.
func (s *Store) IndexPoolForTest(ctx context.Context, rec *op.BucketRecord) (radosclient.Pool, error) {
	return s.indexPool(ctx, &rec.Info)
}

// WriteEntryPoint is writeEntryPoint for the external specs, without attrs
// and at the time now, under a tracker that checks read and sets write when
// each has a Ver; it returns the version the tracker holds after the write.
func WriteEntryPoint(s *Store, ctx context.Context, ep meta.BucketEntryPoint, exclusive bool, read, write meta.ObjVersion) (meta.ObjVersion, error) {
	v := &objv{read: read, write: write}
	err := s.writeEntryPoint(ctx, ep, nil, exclusive, time.Time{}, v)
	return v.read, err
}

// RemoveEntryPoint is removeEntryPoint for the external specs, checking read
// when it has a Ver.
func RemoveEntryPoint(s *Store, ctx context.Context, tenant, name string, read meta.ObjVersion) error {
	var v *objv
	if read.Ver != 0 {
		v = &objv{read: read}
	}
	return s.removeEntryPoint(ctx, tenant, name, v)
}

// WriteInstance is writeInstance for the external specs, without attrs, at
// the time now and setting write.
func WriteInstance(s *Store, ctx context.Context, info meta.BucketInfo, exclusive bool, write meta.ObjVersion) error {
	return s.writeInstance(ctx, &info, nil, exclusive, time.Time{}, &objv{write: write})
}

// RemoveInstance is removeInstance for the external specs, unchecked.
func RemoveInstance(s *Store, ctx context.Context, b meta.BucketID) error {
	return s.removeInstance(ctx, b, nil)
}

// DropCachedEntryPoint drops the entry point of b's name from s's metadata
// cache.
func DropCachedEntryPoint(s *Store, b meta.BucketID) {
	o := s.epObj(b.Tenant, b.Name)
	s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
}

// DropCachedAccount drops the account's record from s's metadata cache.
func DropCachedAccount(s *Store, id string) {
	o := s.accountObj(id)
	s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
}

// DropCachedInstance drops b's instance from s's metadata cache, as an eviction
// does.
func DropCachedInstance(s *Store, b meta.BucketID) {
	o := s.instanceObj(b)
	s.sysobj.cache.invalidateRemove(normalName(o.pool, o.oid))
}

// ReadEntryPoint is readEntryPoint for the external specs: the entry point
// with the attrs and the version it was read with.
func ReadEntryPoint(s *Store, ctx context.Context, tenant, name string) (meta.BucketEntryPoint, map[string][]byte, meta.ObjVersion, error) {
	e, err := s.readEntryPoint(ctx, tenant, name)
	if err != nil {
		return meta.BucketEntryPoint{}, nil, meta.ObjVersion{}, err
	}
	return e.ep, e.attrs, e.v.read, nil
}

// PooledBuffersForTest is the number of read buffers handed back to the free
// list. The list is shared with the head and tail buffers, so this counts
// hand-backs alone, not the read buffers the list holds.
func (s *Store) PooledBuffersForTest() int64 { return s.pooledReadBufs.Load() }

// IdleBufsForTest is the blocks of n bytes s's free list holds.
func (s *Store) IdleBufsForTest(n uint64) int {
	l := s.bufs
	l.mu.Lock()
	defer l.mu.Unlock()
	if bl := l.lists[n]; bl != nil {
		return len(bl.blocks)
	}
	return 0
}

// PutBufForTest hands p to s's free list as a buffer it lent that went
// back.
func (s *Store) PutBufForTest(p *[]byte) {
	l := s.bufs
	l.mu.Lock()
	l.lent += toInt64(uint64(cap(*p)))
	l.mu.Unlock()
	l.put(p)
}

// GetBufForTest takes a block of n bytes from s's free list, as a buffer
// drawn for a read or a write.
func (s *Store) GetBufForTest(n uint64) *[]byte { return s.bufs.get(n) }

// LentBufBytesForTest is the bytes s's free list has lent and not been told
// the fate of.
func (s *Store) LentBufBytesForTest() int64 {
	l := s.bufs
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lent
}

// CountDrawsForTest counts the times s's free list hands out p from then on.
func (s *Store) CountDrawsForTest(p *[]byte) (draws func() int) {
	var n atomic.Int64
	l := s.bufs
	l.mu.Lock()
	defer l.mu.Unlock()
	l.onDraw = func(q *[]byte) {
		if q == p {
			n.Add(1)
		}
	}
	return func() int { return int(n.Load()) }
}

// ReadStoredForTest is readStored for the external specs.
func (s *Store) ReadStoredForTest(ctx context.Context, st *op.ObjectState, ofs, n uint64, w io.Writer) error {
	return s.readStored(ctx, st, ofs, n, w, s.mem.newStage())
}

// SetClock makes now the clock s stamps its metadata and cls_user writes
// with.
func SetClock(s *Store, now func() time.Time) { s.sysobj.now = now }

// LinkBucket is linkBucket for the external specs.
var LinkBucket = (*Store).linkBucket

// UnlinkBucket is buckets::remove
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/buckets.cc#L62-L78):
// owner's entry for b goes by its name, whatever the records say.
func UnlinkBucket(s *Store, ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	wop := radosclient.NewWriteOp()
	user.RemoveBucket(wop, clsBucket(b), s.release)
	_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	return err
}

// SyncBucketOwnerStats is syncOwnerStats for the external specs.
var SyncBucketOwnerStats = (*Store).syncOwnerStats

// ReadOwnerStats is readOwnerStats for the external specs.
var ReadOwnerStats = (*Store).readOwnerStats

// CompleteOwnerStatsSync is completeOwnerStatsSync for the external specs.
var CompleteOwnerStatsSync = (*Store).completeOwnerStatsSync

// ReadShardHeaders is readShardHeaders for the external specs.
var ReadShardHeaders = (*Store).readShardHeaders

// ReadIndexStats is readIndexStats for the external specs.
var ReadIndexStats = (*Store).readIndexStats

// WriteOptions is writeOptions with its fields exported for the specs.
type WriteOptions struct {
	PutWindow, StripeSize, ChunkSize, MaxPutSize uint64
	GCMaxObjs                                    uint32
	GCObjMinWait                                 int64
	GCProcessorMaxTime, GCProcessorPeriod        time.Duration
	GCMaxConcurrentIO, GCMaxTrimChunk            int
	GCMaxQueueSize, GCMaxDeferred                uint64
	GCThreads                                    bool
	MultiObjDelMaxAIO, CopyConcurrentIO          int
	Codec                                        compression.EncoderOptions
}

// WriteOptionsForTest is the write options Open read.
func (s *Store) WriteOptionsForTest() WriteOptions { return s.w.opts.exported() }

// ReadWriteOptionsForTest is the write options a store opened with conf would
// have.
func ReadWriteOptionsForTest(conf *cephconf.Options) (WriteOptions, error) {
	o, err := readWriteOptions(conf)
	return o.exported(), err
}

func (o writeOptions) exported() WriteOptions {
	return WriteOptions{
		PutWindow: o.putWindow, StripeSize: o.stripeSize, ChunkSize: o.chunkSize, MaxPutSize: o.maxPutSize,
		GCMaxObjs: o.gcMaxObjs, GCObjMinWait: o.gcObjMinWait,
		GCProcessorMaxTime: time.Duration(o.gcProcessorMaxTime) * time.Second, GCProcessorPeriod: time.Duration(o.gcProcessorPeriod) * time.Second,
		GCMaxConcurrentIO: o.gcMaxConcurrentIO, GCMaxTrimChunk: o.gcMaxTrimChunk,
		GCMaxQueueSize: o.gcMaxQueueSize, GCMaxDeferred: o.gcMaxDeferred, GCThreads: o.gcThreads,
		MultiObjDelMaxAIO: o.multiObjDelMaxAIO, CopyConcurrentIO: o.copyConcurrentIO, Codec: o.codec,
	}
}

// CompressesForTest reports whether a write into a placement of compression
// type typ, encrypted or not, compresses.
func (s *Store) CompressesForTest(ctx context.Context, typ string, encrypted bool) bool {
	return s.storeFor(ctx, newPlaintext(strings.NewReader(""), 0, s.w.opts.chunkSize), 0, typ, encrypted).comp != nil
}

// StoredStageForTest is the stored stage a client write of body, declared
// long, into a placement of compression type typ reads, and the bytes of block
// buffers its compressor holds.
func (s *Store) StoredStageForTest(ctx context.Context, body io.Reader, declared int64, typ string) (io.Reader, func() int) {
	st := s.storeFor(ctx, newPlaintext(body, s.w.opts.maxPutSize, s.w.opts.chunkSize), declared, typ, false)
	return st, func() int {
		if st.comp == nil {
			return 0
		}
		return cap(st.comp.src) + cap(st.comp.dst)
	}
}

// SetEncoderForTest makes f the source of the encoders s's writes compress
// with.
func (s *Store) SetEncoderForTest(f func(codec string, o compression.EncoderOptions) (compression.Encoder, error)) {
	s.w.newEncoder = f
}

// RandAlnumForTest is randAlnum for the external specs.
func RandAlnumForTest(n int) string { return randAlnum(n) }

// SetRandForTest makes f the source of the random tags s generates.
func (s *Store) SetRandForTest(f func(int) string) { s.w.rand = f }

// SetReshardWaitForTest sets the pause between two reads of a resharding
// shard's status.
func (s *Store) SetReshardWaitForTest(d time.Duration) { s.w.reshardWait = d }

// SetHoldWaitForTest sets the first pause of a completion that asks for its
// lock again.
func (s *Store) SetHoldWaitForTest(d time.Duration) { s.w.holdWait = d }

// EndLifetimeForTest ends the driver's lifetime context, which tail writes
// and discards run under, as Run's stop does.
func (s *Store) EndLifetimeForTest() { s.w.completions.cancel() }

// WorkerNamesForTest is the names of the workers Run starts, in the order it
// starts them.
func (s *Store) WorkerNamesForTest() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := make([]string, 0, len(s.workers))
	for _, w := range s.workers {
		names = append(names, w.name)
	}
	return names
}

// SetIndexAwaitForTest bounds a bucket delete's wait for its index
// completions at d in place of indexAwaitCap.
func SetIndexAwaitForTest(s *Store, d time.Duration) { s.indexAwaitTimeout = d }

// SetSettleForTest bounds what a change does past its caller's end at d in
// place of settleBound.
func SetSettleForTest(s *Store, d time.Duration) { s.settleTimeout = d }

// IndexAwaitCap is indexAwaitCap for the external specs.
const IndexAwaitCap = indexAwaitCap

// UnlistedSettle is unlistedSettle for the external specs.
const UnlistedSettle = unlistedSettle

// AttrMPCompletionTag is attrMPCompletionTag for the external specs.
const AttrMPCompletionTag = attrMPCompletionTag

// UnlistedOIDForTest is the name of info's unlisted-version object.
func UnlistedOIDForTest(info *meta.BucketInfo) string { return unlistedOID(info) }

// UnlistedKeyForTest is key's omap key in the unlisted-version object.
func UnlistedKeyForTest(key meta.ObjKey) string { return unlistedKey(key) }

// ParseUnlistedKeyForTest is parseUnlistedKey for the external specs.
func ParseUnlistedKeyForTest(k string) (meta.ObjKey, bool) { return parseUnlistedKey(k) }

// RunRelistForTest runs the writer's relist of v, a named version whose
// unlink sent olhTag, as refusedRemoval runs it.
func (s *Store) RunRelistForTest(ctx context.Context, rec *op.BucketRecord, v meta.ObjKey, olhTag []byte) error {
	return s.runRelist(ctx, rec, v, func(ctx context.Context, clock *relistClock, rec *op.BucketRecord, v meta.ObjKey) error {
		return s.relistVersion(ctx, clock, rec, v, olhTag)
	})
}

// RecordUnlistedForTest is recordUnlisted for the external specs, each of
// keys recorded with a refused removal under the op tag "go-refused".
func (s *Store) RecordUnlistedForTest(ctx context.Context, rec *op.BucketRecord, keys []meta.ObjKey, olhTag []byte) error {
	vs := make([]unlistedVersion, 0, len(keys))
	for _, k := range keys {
		vs = append(vs, unlistedVersion{key: k, opTag: "go-refused", state: removalRefused})
	}
	return s.recordUnlisted(ctx, rec, vs, olhTag)
}

// RecordRemovalForTest is recordUnlisted for the external specs: key's
// removal under opTag recorded in state, merged as a replay merges it.
func (s *Store) RecordRemovalForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, opTag, state string) error {
	return s.recordUnlisted(ctx, rec, []unlistedVersion{{key: key, opTag: opTag, state: removalState(state)}}, nil)
}

// WriteUnlistedRecordForTest sets key's record to value as it is, as an
// older gateway wrote it.
func (s *Store) WriteUnlistedRecordForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, value []byte) error {
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return err
	}
	w := radosclient.NewWriteOp()
	w.Create(false)
	w.OmapSet(map[string][]byte{unlistedKey(key): value})
	_, err = pool.Write(ctx, unlistedOID(&rec.Info), w, radosclient.OpFlagNone)
	return err
}

// UnlistedRemovalsForTest is the removals key's record names, by op tag, as
// a reader takes them (parseUnlistedNote), and whether the record exists and
// parses.
func (s *Store) UnlistedRemovalsForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (map[string]string, bool) {
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return nil, false
	}
	cur, err := readRecords(ctx, pool, unlistedOID(&rec.Info), []string{unlistedKey(key)})
	if err != nil {
		return nil, false
	}
	v, ok := cur[unlistedKey(key)]
	if !ok {
		return nil, false
	}
	n, ok := parseUnlistedNote(v)
	if !ok {
		return nil, false
	}
	out := map[string]string{}
	for tag, st := range n.Removals {
		out[tag] = string(st)
	}
	return out, true
}

// RemovalRefused, RemovalPending and RemovalStalled are the states a record
// names a removal in, and UnknownRemoval the op tag a record written before records named
// their removals stands for, for the external specs.
const (
	RemovalRefused = string(removalRefused)
	RemovalPending = string(removalPending)
	RemovalStalled = string(removalStalled)
	UnknownRemoval = unknownRemoval
)

// PruneUnlistedForTest is pruneUnlisted for the external specs, as a replay
// runs it once it has recorded keys.
func (s *Store) PruneUnlistedForTest(ctx context.Context, rec *op.BucketRecord, keys []meta.ObjKey) {
	s.pruneUnlisted(ctx, rec, keys)
}

// RelistUnlistedForTest is relistUnlisted with no stop for the external
// specs.
func (s *Store) RelistUnlistedForTest(ctx context.Context, rec *op.BucketRecord) (int, error) {
	return s.relistUnlisted(ctx, rec, unlistedSettle, false, func() bool { return false })
}

// PendingCompletionsForTest is the number of bucket index completions
// submitted or queued and not yet done.
func (s *Store) PendingCompletionsForTest() int { return s.w.completions.pending() }

// HoldPoolsForTest has every look-up of a pool wait, as it does while another
// one is opened, until release is called.
func (s *Store) HoldPoolsForTest() (release func()) {
	s.pools.mu.Lock()
	return s.pools.mu.Unlock
}

// SetLogDataForTest sets whether the zone logs its data, and so the index ops
// the bucket index log records. Call it before the first op.
func (s *Store) SetLogDataForTest(on bool) { s.w.logData = on }

// OrderedEntriesForTest is the number of index entries the completion manager
// keeps an order for, and of those the ones with a completion unanswered.
func (s *Store) OrderedEntriesForTest() (all, unanswered int) {
	m := s.w.completions
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, e := range m.orders {
		if e.unanswered > 0 {
			unanswered++
		}
	}
	return len(m.orders), unanswered
}

// OrderMemoryForTest is how long the completion manager remembers an index
// entry's newest completion.
func (s *Store) OrderMemoryForTest() time.Duration { return s.w.completions.orderMemory }

// SetOrderMemoryForTest replaces it. Call it before the first completion.
func (s *Store) SetOrderMemoryForTest(d time.Duration) { s.w.completions.orderMemory = d }

// ForgetOrdersForTest has the completion manager forget at once the entries
// with no completion unanswered, so that the next one of each goes as
// radosgw's does.
func (s *Store) ForgetOrdersForTest() {
	m := s.w.completions
	m.mu.Lock()
	defer m.mu.Unlock()
	for k, e := range m.orders {
		if e.unanswered == 0 && e.forget.Stop() {
			delete(m.orders, k)
		}
	}
}

// DropOrdersForTest has the completion manager forget every entry, as the timer
// of each would, and leaves the timers running.
func (s *Store) DropOrdersForTest() {
	m := s.w.completions
	m.mu.Lock()
	defer m.mu.Unlock()
	clear(m.orders)
}

// QueuedCompletionsForTest is the number of completions a reshard refused
// that wait for their bucket's retrier to take them.
func (s *Store) QueuedCompletionsForTest() int {
	m := s.w.completions
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.queued
}

// IndexOp is indexOp for the external specs.
type IndexOp = indexOp

// NewIndexOpForTest is newIndexOp for the external specs.
func (s *Store) NewIndexOpForTest(rec *op.BucketRecord, key meta.ObjKey, tag string) *IndexOp {
	return s.newIndexOp(rec, key, tag)
}

// Prepare is prepare for the external specs.
func (x *IndexOp) Prepare(ctx context.Context, mod rgw.ModifyOp) error { return x.prepare(ctx, mod) }

// Complete is complete for the external specs.
func (x *IndexOp) Complete(ver rgw.EntryVer, m rgw.DirEntryMeta) { x.complete(ver, m) }

// CompleteDel is completeDel for the external specs.
func (x *IndexOp) CompleteDel(ver rgw.EntryVer, removedMtime time.Time) {
	x.completeDel(ver, removedMtime)
}

// Cancel is cancel for the external specs.
func (x *IndexOp) Cancel() { x.cancel() }

// PreparedForTest reports whether a prepare of x succeeded.
func (x *IndexOp) PreparedForTest() bool { return x.prepared }

// GCShardForTest is gcShard for the external specs.
func GCShardForTest(s *Store, tag string) int { return s.w.gcShard(tag) }

// GCInitializeForTest is gcInitialize for the external specs.
func (s *Store) GCInitializeForTest(ctx context.Context) error { return s.gcInitialize(ctx) }

// GCWorker is gcWorker for the external specs.
type GCWorker = gcWorker

// GCWorkerForTest is the GC worker Open registers for s.
func (s *Store) GCWorkerForTest() *GCWorker { return newGCWorker(s) }

// SetNow makes now the clock g times its passes and budgets with.
func (g *GCWorker) SetNow(now func() time.Time) { g.now = now }

// SetSleep makes sleep how g waits between passes.
func (g *GCWorker) SetSleep(sleep func(ctx context.Context, d time.Duration) error) { g.sleep = sleep }

// Run is run for the external specs.
func (g *GCWorker) Run(ctx context.Context) error { return g.run(ctx) }

// Process is process for the external specs.
func (g *GCWorker) Process(ctx context.Context, expiredOnly bool) error {
	return g.process(ctx, expiredOnly)
}

// ProcessShardForTest is a pass of process over shard idx alone, with the
// budget given: processShard, then the drain unless ctx has ended.
func (g *GCWorker) ProcessShardForTest(ctx context.Context, idx int, budget time.Duration, expiredOnly bool) error {
	io := newGCIO(g)
	defer io.wait()
	if err := g.processShard(ctx, idx, budget, expiredOnly, io); err != nil {
		return err
	}
	if ctx.Err() == nil {
		io.drain(ctx)
	}
	return nil
}

// TransitionedForTest reports whether g has seen shard idx move to the
// rgw_gc queue.
func (g *GCWorker) TransitionedForTest(idx int) bool { return g.transitioned[idx] }

// Layout is layout with its fields exported for the specs.
type Layout struct {
	HeadPool, TailPool     radosclient.Pool
	HeadRule, TailRule     meta.PlacementRule
	Chunk, Stripe, MaxHead uint64
}

// PlanPutForTest is planPut for the external specs.
func (s *Store) PlanPutForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, storageClass string) (Layout, error) {
	l, err := s.planPut(ctx, rec, key, storageClass)
	return Layout{
		HeadPool: l.headPool, TailPool: l.tailPool, HeadRule: l.headRule, TailRule: l.tailRule,
		Chunk: l.chunk, Stripe: l.stripe, MaxHead: l.maxHead,
	}, err
}

// TailWriter is a tailWriter over the manifest a PUT of a key builds, for
// the external specs.
type TailWriter struct {
	tw *tailWriter
	m  *meta.Manifest
}

// NewTailWriterForTest plans a PUT of key under storageClass and returns
// its tail writer, with the prefix "." plus 31 characters of s's rand and
// "_".
func (s *Store) NewTailWriterForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, storageClass string) (*TailWriter, error) {
	l, err := s.planPut(ctx, rec, key, storageClass)
	if err != nil {
		return nil, err
	}
	m := meta.NewTrivialManifest(meta.Obj{Bucket: rec.Info.Bucket, Key: key}, l.headRule, l.tailRule, "."+s.w.rand(31)+"_", l.maxHead, l.stripe)
	return &TailWriter{tw: s.newTailWriter(&m, l), m: &m}, nil
}

// Consume is consume of body's plaintext stage under rgw_max_put_size, with h
// its sink, stored as it is.
func (t *TailWriter) Consume(ctx context.Context, body io.Reader, size int64, h hash.Hash) (head []byte, n uint64, err error) {
	return t.tw.consume(ctx, storeAsIs(newPlaintext(body, t.tw.s.w.opts.maxPutSize, t.tw.s.w.opts.chunkSize, h)), size)
}

// SetIncompressibleForTest marks the writer's data as compressed, as a
// compressing write's stored stage does.
func (t *TailWriter) SetIncompressibleForTest() { t.tw.incompressible = true }

// PlaintextForTest is newPlaintext over body, held to limit in reads of
// chunk: the stage reader and a count of the bytes it has passed.
func PlaintextForTest(body io.Reader, limit, chunk uint64, sinks ...io.Writer) (io.Reader, func() uint64) {
	p := newPlaintext(body, limit, chunk, sinks...)
	return p, func() uint64 { return p.n }
}

// Drain is drain.
func (t *TailWriter) Drain() error { return t.tw.drain() }

// Discard is discard.
func (t *TailWriter) Discard() { t.tw.discard() }

// Buffered is the bytes of buffers the writer holds.
func (t *TailWriter) Buffered() uint64 {
	t.tw.mu.Lock()
	defer t.tw.mu.Unlock()
	return t.tw.held
}

// MemoryBudget is the memory budget's size, the shares taken and not given
// back, and the most taken at once, every class together.
type MemoryBudget struct{ Size, Held, Peak int64 }

// MemoryBudgetForTest reports s's memory budget.
func (s *Store) MemoryBudgetForTest() MemoryBudget {
	b := s.mem
	b.mu.Lock()
	defer b.mu.Unlock()
	return MemoryBudget{Size: b.size, Held: b.total, Peak: b.peak}
}

// SetMemoryBudgetForTest gives s a memory budget of n bytes whose starting
// draws wait at most wait, 0 for as long as their context lives, and a free
// list it caps.
func (s *Store) SetMemoryBudgetForTest(n int64, wait time.Duration) {
	s.mem = newMemBudget(n, wait)
	s.bufs = newBufLists(n)
}

// MemoryBudgetFloorForTest is the least budget s's options let every request
// run in.
func (s *Store) MemoryBudgetFloorForTest() int64 { return memBudgetFloor(s.readCfg, s.w.opts) }

// MemoryStartWaitForTest is how long a starting draw on s's memory budget
// waits.
func (s *Store) MemoryStartWaitForTest() time.Duration { return s.mem.startWait }

// FillMemoryBudgetForTest takes all the room s's memory budget has left, so
// that every draw that waits does, until release gives it back.
func (s *Store) FillMemoryBudgetForTest() (release func()) {
	b := s.mem
	b.mu.Lock()
	w := b.size - b.total
	b.takeLocked(memPiece, w)
	b.mu.Unlock()
	return sync.OnceFunc(func() { b.release(memPiece, w) })
}

// Tails returns the oids of the tails the writer issued, in issue order.
func (t *TailWriter) Tails() []string {
	t.tw.mu.Lock()
	defer t.tw.mu.Unlock()
	oids := make([]string, 0, len(t.tw.stripes))
	for _, st := range t.tw.stripes {
		oids = append(oids, meta.Stripe{Obj: st.obj}.OID())
	}
	return oids
}

// PeakBuffered is the most bytes of tail buffers the writer held at once.
func (t *TailWriter) PeakBuffered() uint64 {
	t.tw.mu.Lock()
	defer t.tw.mu.Unlock()
	return t.tw.peak
}

// CancelWriteForTest is cancelWrite after a head write that failed with err
// under the conditions ifMatch and ifNoneMatch, through x.
func (s *Store) CancelWriteForTest(x *IndexOp, ifMatch, ifNoneMatch string, err error) (canceled bool, out error) {
	res, out := s.cancelWrite(&headWrite{ifMatch: ifMatch, ifNoneMatch: ifNoneMatch}, x, err)
	return res.canceled, out
}

// SetTickerForTest makes newTicker the source of the tickers s's workers
// run on.
func (s *Store) SetTickerForTest(newTicker func(time.Duration) Ticker) { s.newTicker = newTicker }

// ResetUsageLogForTest starts s's usage log over as radosgw's UsageLogger
// constructor does at now, in the time zone loc.
func (s *Store) ResetUsageLogForTest(now time.Time, loc *time.Location) {
	s.usage.reset(now, loc)
}

// SetUsageFinalFlushTimeoutForTest sets how long s's usage worker goes on
// flushing once its context has ended.
func (s *Store) SetUsageFinalFlushTimeoutForTest(d time.Duration) { s.usage.finalFlush = d }

// UsageOIDForTest is usageOID for the external specs.
func UsageOIDForTest(s *Store, user string, index uint32) string { return s.usageOID(user, index) }

// UsageTrimRoundsForTest is usageTrimRounds for the external specs.
var UsageTrimRoundsForTest = usageTrimRounds

// SetUsageTrimCapFactorForTest makes n the factor of a shard trim's round
// cap until restore runs.
func SetUsageTrimCapFactorForTest(n int) (restore func()) {
	old := usageTrimCapFactor
	usageTrimCapFactor = n
	return func() { usageTrimCapFactor = old }
}

// FlushUsageForTest is flushUsage for the external specs.
func (s *Store) FlushUsageForTest(ctx context.Context) error { return s.flushUsage(ctx) }

// RunUsageFlushForTest is runUsageFlush for the external specs.
func (s *Store) RunUsageFlushForTest(ctx context.Context) error { return s.runUsageFlush(ctx) }

// SetHashNameForTest sets x's index hash source.
func (x *IndexOp) SetHashNameForTest(name string) { x.hashName = name }

// SetRemoveObjsForTest sets the entries x's completion or cancel retires.
func (x *IndexOp) SetRemoveObjsForTest(keys []rgw.ObjKey) { x.removeObjs = keys }

// HeadWriteForTest is the headWrite fields the specs set.
type HeadWriteForTest struct {
	Key                  meta.ObjKey
	Tag                  string
	IfMatch, IfNoneMatch string
	Data                 []byte
	Attrs                map[string][]byte
	Create, NonAtomic    bool
	Pool                 radosclient.Pool
	OID, Loc             string
	Category             uint8
	CompleteMultipart    bool
	Size, AccountedSize  uint64
	Incompressible       bool
	// OLHEpoch is the head write's olhEpoch.
	OLHEpoch *uint64
}

// WriteMetaForTest is writeMeta of hw in rec's bucket through x; it returns
// the head's epoch.
func (s *Store) WriteMetaForTest(ctx context.Context, rec *op.BucketRecord, hw HeadWriteForTest, x *IndexOp) (uint64, error) {
	res, err := s.writeMeta(ctx, &headWrite{
		rec: rec, key: hw.Key, tag: hw.Tag, ifMatch: hw.IfMatch, ifNoneMatch: hw.IfNoneMatch, data: hw.Data, attrs: hw.Attrs, create: hw.Create,
		nonAtomic: hw.NonAtomic, pool: hw.Pool, oid: hw.OID, loc: hw.Loc, category: hw.Category,
		completeMultipart: hw.CompleteMultipart, size: hw.Size, accountedSize: hw.AccountedSize, incompressible: hw.Incompressible,
		olhEpoch: hw.OLHEpoch,
	}, x)
	return res.epoch, err
}

// GuardHeadForTest is guardHead of hw's key and conditions over st, the head
// as read and the state the conditions are checked on, adding the guard's
// steps to w.
func (s *Store) GuardHeadForTest(w *radosclient.WriteOp, hw HeadWriteForTest, st *op.ObjectState) error {
	return s.guardHead(w, &headWrite{key: hw.Key, ifMatch: hw.IfMatch, ifNoneMatch: hw.IfNoneMatch}, st, st, nil)
}

// MetaRef is mpRef with its fields exported for the specs.
type MetaRef struct {
	Pool     radosclient.Pool
	OID, Loc string
	Key      meta.ObjKey
}

func exportRef(r mpRef) MetaRef { return MetaRef{Pool: r.pool, OID: r.oid, Loc: r.loc, Key: r.key} }

// MetaRefForTest is metaRef for the external specs.
func (s *Store) MetaRefForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, uploadID string) (MetaRef, error) {
	r, err := s.metaRef(ctx, rec, key, uploadID)
	return exportRef(r), err
}

// MetaState is metaState with its fields exported for the specs.
type MetaState struct {
	Ref     MetaRef
	Size    uint64
	Mtime   time.Time
	Attrs   map[string][]byte
	Version version.ObjVersion
	Info    meta.MultipartUploadInfo
}

// ReadMetaForTest is readMeta of upload uploadID of key in rec's bucket.
func (s *Store) ReadMetaForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, uploadID string) (*MetaState, error) {
	r, err := s.metaRef(ctx, rec, key, uploadID)
	if err != nil {
		return nil, err
	}
	st, err := s.readMeta(ctx, rec, r)
	if err != nil {
		return nil, err
	}
	return &MetaState{Ref: exportRef(st.ref), Size: st.size, Mtime: st.mtime, Attrs: st.attrs, Version: st.version, Info: st.info}, nil
}

// MPOptionsForTest is the multipart options Open read: the completion lock's
// duration and the minimum part size.
func (s *Store) MPOptionsForTest() (lockMaxTime time.Duration, minPartSize uint64) {
	return s.mp.lockMaxTime, s.mp.minPartSize
}

// NamesUploadObjectsForTest is namesUploadObjects over prefixes.
func NamesUploadObjectsForTest(m *meta.Manifest, prefixes ...string) bool {
	set := map[string]bool{}
	for _, p := range prefixes {
		set[p] = true
	}
	return namesUploadObjects(m, set)
}

// Clock is a clock a spec moves by hand, with the tickers it drives.
type Clock interface {
	Now() time.Time
	NewTicker(d time.Duration) Ticker
}

// SetClockForTest makes c the clock s stamps its writes and times its stats
// caches with, and the source of its workers' tickers.
func SetClockForTest(s *Store, c Clock) {
	s.sysobj.now = c.Now
	s.newTicker = c.NewTicker
}

// WaitQuotaRefreshesForTest waits for the stats caches' background
// refreshes under way.
func WaitQuotaRefreshesForTest(s *Store) {
	s.quota.bucket.wait()
	s.quota.owner.wait()
}

// CachedBucketStatsForTest is the bucket cache's entry for rec, zero when it
// holds none.
func CachedBucketStatsForTest(s *Store, rec *op.BucketRecord) op.Stats {
	st, _ := s.quota.bucket.peek(bucketStatsKey(rec.Info.Bucket))
	return st
}

// CachedOwnerStatsForTest is the owner cache's entry for owner, zero when it
// holds none.
func CachedOwnerStatsForTest(s *Store, owner meta.Owner) op.Stats {
	st, _ := s.quota.owner.peek(ownerStatsKey(owner))
	return st
}

// BucketStatsKeyForTest names rec's bucket in ModifiedBucketsForTest.
func BucketStatsKeyForTest(rec *op.BucketRecord) string { return bucketName(rec.Info.Bucket) }

func bucketName(b meta.BucketID) string { return b.Tenant + "/" + b.Name + ":" + b.ID }

// ModifiedBucketsForTest is the modified-bucket set the bucket sync worker
// drains: each bucket's owner, by BucketStatsKeyForTest's name.
func ModifiedBucketsForTest(s *Store) map[string]meta.Owner {
	s.quota.mu.Lock()
	defer s.quota.mu.Unlock()
	out := map[string]meta.Owner{}
	for _, mb := range s.quota.modified {
		out[bucketName(mb.bucket)] = mb.owner
	}
	return out
}

// RunBucketsSyncForTest is runBucketsSync for the external specs.
func (s *Store) RunBucketsSyncForTest(ctx context.Context) error { return s.runBucketsSync(ctx) }

// RunUserSyncForTest is the user section's runOwnerSync.
func (s *Store) RunUserSyncForTest(ctx context.Context) error { return s.runOwnerSync(ctx, userOwners) }

// RunAccountSyncForTest is the account section's runOwnerSync.
func (s *Store) RunAccountSyncForTest(ctx context.Context) error {
	return s.runOwnerSync(ctx, accountOwners)
}

// SyncAllStatsForTest is syncAllStats for the external specs.
func (s *Store) SyncAllStatsForTest(ctx context.Context, owner meta.Owner) error {
	return s.syncAllStats(ctx, owner)
}

// PartWriter is a part's tailWriter for the external specs, with the
// plaintext stage Consume read its body through.
type PartWriter struct {
	tw    *tailWriter
	plain *plaintext
}

// NewPartWriterForTest is newPartWriter for part n of m over l.
func (s *Store) NewPartWriterForTest(m *meta.Manifest, l Layout, n uint32) *PartWriter {
	return &PartWriter{tw: s.newPartWriter(m, layout{
		headPool: l.HeadPool, tailPool: l.TailPool, headRule: l.HeadRule, tailRule: l.TailRule,
		chunk: l.Chunk, stripe: l.Stripe, maxHead: l.MaxHead,
	}, n)}
}

// Consume is consume of a body of the declared size, -1 when unknown, through
// its plaintext stage under rgw_max_put_size with h its sink; it returns the
// body's length.
func (p *PartWriter) Consume(ctx context.Context, body io.Reader, size int64, h hash.Hash) (uint64, error) {
	p.plain = newPlaintext(body, p.tw.s.w.opts.maxPutSize, p.tw.s.w.opts.chunkSize, h)
	_, n, err := p.tw.consume(ctx, storeAsIs(p.plain), size)
	return n, err
}

// Resume is resume: p takes over prev's kept first stripe and streams the
// rest of body, counted on from what prev's Consume read, with h its sink.
func (p *PartWriter) Resume(ctx context.Context, prev *PartWriter, body io.Reader, h hash.Hash) (uint64, error) {
	p.plain = newPlaintext(body, p.tw.s.w.opts.maxPutSize, p.tw.s.w.opts.chunkSize, h)
	p.plain.n = prev.plain.n
	return p.tw.resume(ctx, prev.tw, storeAsIs(p.plain))
}

// SetIncompressibleForTest marks the writer's data as compressed.
func (p *PartWriter) SetIncompressibleForTest() { p.tw.incompressible = true }

// Drain is drain.
func (p *PartWriter) Drain() error { return p.tw.drain() }

// Discard is discard.
func (p *PartWriter) Discard() { p.tw.discard() }

// First is the first stripe the writer kept when its exclusive create met
// EEXIST, nil when it kept none.
func (p *PartWriter) First() []byte {
	if p.tw.first == nil {
		return nil
	}
	return (*p.tw.first.p)[:p.tw.first.n]
}

// PeakBuffered is the most bytes of buffers the writer held at once.
func (p *PartWriter) PeakBuffered() uint64 {
	p.tw.mu.Lock()
	defer p.tw.mu.Unlock()
	return p.tw.peak
}

// PartLayoutForTest is partLayout for the external specs: the layout and
// whether the part head goes through the bucket index when it is removed.
func (s *Store) PartLayoutForTest(ctx context.Context, rec *op.BucketRecord, dest meta.PlacementRule) (Layout, bool, error) {
	pl, err := s.partLayout(ctx, rec, dest)
	l := pl.layout
	return Layout{
		HeadPool: l.headPool, TailPool: l.tailPool, HeadRule: l.headRule, TailRule: l.tailRule,
		Chunk: l.chunk, Stripe: l.stripe, MaxHead: l.maxHead,
	}, pl.indexedHead, err
}

// AbortMultipartsForTest is abortMultiparts for the external specs.
func AbortMultipartsForTest(s *Store, ctx context.Context, rec *op.BucketRecord) (int, error) {
	return s.abortMultiparts(ctx, rec, nil, nil)
}

// CategoryName is categoryName for the external specs.
var CategoryName = categoryName

// ShardString is shardString for the external specs.
var ShardString = shardString

// SetHolderWalkPageForTest sets the page the key holder walk lists users
// in, restoring it when the spec ends.
func SetHolderWalkPageForTest(n int) (restore func()) {
	old := holderWalkPage
	holderWalkPage = n
	return func() { holderWalkPage = old }
}

// LinkBucketForTest is linkBucket at the clock's time.
func (s *Store) LinkBucketForTest(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	return s.linkBucket(ctx, owner, b, time.Time{})
}

// UnlinkIfRemoved is unlinkIfRemoved for the external specs.
func UnlinkIfRemoved(s *Store, ctx context.Context, owner meta.Owner, b meta.BucketID) {
	s.unlinkIfRemoved(ctx, owner, b)
}

// SyncOneBucketStats is syncOwnerStats for the external specs.
func SyncOneBucketStats(s *Store, ctx context.Context, owner meta.Owner, rec *op.BucketRecord) error {
	_, err := s.syncOwnerStats(ctx, owner, &rec.Info)
	return err
}

// WriteInstanceAttrs creates the instance object of info with attrs, under
// a fresh version.
func WriteInstanceAttrs(s *Store, ctx context.Context, info meta.BucketInfo, attrs map[string][]byte) error {
	return s.writeInstance(ctx, &info, attrs, true, time.Time{}, &objv{write: newWriteVersion()})
}

// HoldClaimForTest marks b's bucket claim with owner as a metadata put does
// before its write, and returns the clear the put makes after it.
func HoldClaimForTest(s *Store, ctx context.Context, b meta.BucketID, owner meta.Owner) (func() error, error) {
	h, err := s.readClaim(ctx, b)
	if err != nil {
		return nil, err
	}
	if err := s.markClaim(ctx, h, owner); err != nil {
		return nil, err
	}
	return func() error { return s.clearClaim(ctx, h) }, nil
}

// CopyDataForTest is copyData for the external specs: src streamed into
// dstKey of dst under storageClass with attrs as its head's, raw or as
// CopyObject streams it.
func (s *Store) CopyDataForTest(ctx context.Context, src *op.ObjectState, dst *op.BucketRecord, dstKey meta.ObjKey, storageClass string, attrs map[string][]byte, raw bool) (*op.PutResult, error) {
	mtime := time.Time{}
	if raw {
		mtime = src.Mtime
	}
	return s.copyData(ctx, src, dst, dstKey, storageClass, attrs, mtime, 0, nil, raw, nil, op.DestConditions{})
}

// HealOLHForTest is healOLH as a read that found nothing runs it: whether
// the key's OLH entry was lost, and whether it was repaired.
func (s *Store) HealOLHForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (lost, healed bool) {
	l := s.healOLH(ctx, s.newOLHIndex(rec, key), &op.ObjectState{Bucket: rec, Key: key}, "", "")
	return l.lost, l.healed
}

// OLHMovedForTest is olhMoved of the OLH entry of key's name, as read before
// between runs.
func (s *Store) OLHMovedForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, between func()) (bool, error) {
	idx := s.newOLHIndex(rec, key)
	_, was, err := idx.getOLHBI(ctx, &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)})
	if err != nil {
		return false, err
	}
	between()
	return idx.olhMoved(ctx, was)
}

// ClearOLHIndexForTest is the index half of radosgw's clear_olh of key's
// name, which radosgw also sends after a head removal that failed: the class
// call alone, without the compare rgw-go's own clear adds.
func (s *Store) ClearOLHIndexForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	head, err := s.readOLHHead(ctx, rec, olhHeadKey(key))
	if err != nil {
		return err
	}
	idx := s.newOLHIndex(rec, key)
	return idx.x.guardedWrite(ctx, func(w *radosclient.WriteOp) { idx.addClear(w, head) })
}

// EditIndexForTest writes the omap keys edit returns to key's index shard, and
// removes the others it returns, given the shard's omap.
func (s *Store) EditIndexForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, edit func(omap map[string][]byte) (set map[string][]byte, rm []string)) error {
	return s.newOLHIndex(rec, key).x.readShard(ctx, func(sh indexShard) error {
		rop := radosclient.NewReadOp()
		all := rop.OmapGetVals("", "", 1000)
		if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		set, rm := edit(all.Values)
		if len(set)+len(rm) == 0 {
			return nil
		}
		w := radosclient.NewWriteOp()
		if len(rm) > 0 {
			w.OmapRmKeys(rm)
		}
		if len(set) > 0 {
			w.OmapSet(set)
		}
		_, err := sh.pool.Write(ctx, sh.oid, w, radosclient.OpFlagNone)
		return err
	})
}

// DropLeftoversForTest removes what radosgw's delete of a version whose OLH
// entry was lost leaves behind: the list entries of key's name, which no
// request removes, and its OLH head, which the pending attr of the version's
// writer keeps.
func (s *Store) DropLeftoversForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	ref, err := s.headRef(ctx, rec, olhHeadKey(key))
	if err != nil {
		return err
	}
	rm := radosclient.NewWriteOp()
	rm.Remove()
	if _, err := ref.pool.Write(ctx, ref.oid, rm, radosclient.OpFlagNone); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		return err
	}
	return s.newOLHIndex(rec, key).x.readShard(ctx, func(sh indexShard) error {
		rop := radosclient.NewReadOp()
		list := rop.OmapGetVals(key.Name, key.Name, 100)
		if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		maps.DeleteFunc(list.Values, func(k string, _ []byte) bool { return !strings.HasPrefix(k, key.Name+"\x00v") })
		if len(list.Values) == 0 {
			return nil
		}
		w := radosclient.NewWriteOp()
		w.OmapRmKeys(slices.Collect(maps.Keys(list.Values)))
		_, err := sh.pool.Write(ctx, sh.oid, w, radosclient.OpFlagNone)
		return err
	})
}

// SettleListChangesForTest is one pass of the worker that settles the changes of
// bucket lists that stopped.
func (s *Store) SettleListChangesForTest(ctx context.Context) error { return s.settleListChanges(ctx) }

// RunListChangesForTest is the worker that settles the notes of stopped changes.
func (s *Store) RunListChangesForTest(ctx context.Context) error { return s.runListChanges(ctx) }

// DropEntryForTest is dropEntry of b.
func DropEntryForTest(s *Store, ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	return s.dropEntry(ctx, owner, b, nil)
}

// RefuseHeldForTest is refuseHeld for the removal of uid.
func RefuseHeldForTest(s *Store, ctx context.Context, uid meta.UserID) error {
	return s.refuseHeld(ctx, uid, false)
}

// NoteMoveForTest leaves the note of a change that stopped as it gave b to owner.
func NoteMoveForTest(s *Store, ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	_, err := s.noteChange(ctx, listChange{Owner: owner.String(), Name: b.EntryPointOID(), ID: b.ID, Moved: true}, nil)
	return err
}

// SaidNotesForTest is how many notes s remembers having logged as unsettled.
func (s *Store) SaidNotesForTest() int {
	s.said.mu.Lock()
	defer s.said.mu.Unlock()
	return len(s.said.at)
}
