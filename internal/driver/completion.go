package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// completion is one bucket_complete_op request and the index change it
// belongs to, a copy of the request's own so that the request and the
// completion never share it. k is the wait set of its entry, retried its
// retry's flight once a reshard refused its first send, nil for one no OLH
// call waits for, and order its entry's, nil for one that is sent as it is
// whatever else the entry has.
type completion struct {
	x       indexOp
	c       rgw.CompleteOp
	k       waitKey
	retried *flight
	order   *entryOrder
}

// onEntry reports whether comp is decided on the entry as read (settle).
func (comp *completion) onEntry() bool {
	return comp.c.Op == rgw.OpCancel || comp.x.inPlace && comp.c.Op == rgw.OpAdd
}

// completionID is what makes two completions a reshard refused the same
// request: the bucket's queue holds one of them (retryQueue).
type completionID struct {
	name    string
	key     rgw.ObjKey
	op      rgw.ModifyOp
	tag     string
	ver     rgw.EntryVer
	unraced bool
}

func (comp *completion) id() completionID {
	return completionID{name: comp.k.name, key: comp.c.Key, op: comp.c.Op, tag: comp.c.Tag, ver: comp.c.Ver, unraced: comp.x.unraced}
}

// entry is the index entry comp changes.
func (comp *completion) entry() entryKey { return entryKey{bucket: comp.k.bucket, key: comp.c.Key} }

// waitKey names a wait set: the index entries of a bucket whose shard is
// found from one name (indexOp.waitKey). bucket is the bucket's key, which a
// reshard keeps, and a reshard moves an entry by that name, so a completion
// and an OLH call that share a wait set meet on one shard whatever the
// bucket's index layout.
type waitKey struct {
	bucket string
	name   string
}

// flight is a send of a completion that later index calls wait for: done
// closes once it has answered, and then, set before that under the
// manager's lock, is the retry it handed over to when a reshard refused it.
// cancel marks one of a cancel, which a completion does not wait for
// (awaitCompleted).
type flight struct {
	done   chan struct{}
	then   *flight
	cancel bool
}

func newFlight(c rgw.CompleteOp) *flight {
	return &flight{done: make(chan struct{}), cancel: c.Op == rgw.OpCancel}
}

// entryKey names an index entry of a bucket, whose key a reshard keeps.
type entryKey struct {
	bucket string
	key    rgw.ObjKey
}

// orderMemory is how long an entry's newest completion is remembered once all
// of the entry's have answered (entryOrder). It outlasts the lag of a
// completion behind its head write, in which a newer write's can land and
// answer. The OSD answers one gateway's writes of an object in order, so the
// lag is that of a goroutine the host has yet to run and, for a put over an
// object with a tail, of queueing that tail for garbage collection
// (completeAtomicModification). A multipart completion asks for its lock again
// first, which outlasts it only when another request holds the upload or the
// asks fail (completionHold.check).
const orderMemory = time.Second

// entryOrder is what the completions of one index entry know of one another.
//
// Every completion, one the class skips included, leaves its own version on
// the entry, and the class skips one that is not newer than that
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1081-L1095 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1216-L1230 at v20.2.4).
// So the older of two overlapping writes clears the way for a third older than
// the first when it completes last (tracker #80894). One older than the newest
// therefore goes as a cancel (leave), which leaves the entry its version
// (settle).
//
// None waits for another's answer, but for those that settle decides on the
// entry, and each waits for the submission of the one before (submission). A DEL
// that lands later than radosgw would send it may land behind a newer write of
// another gateway, and removes that write's entry if a radosgw's cancel, or a
// stale completion, has lowered the entry's version meanwhile.
type entryOrder struct {
	newest rgw.EntryVer // of the completions submitted, cancels aside
	// newestTag is the write tag of the last one submitted at newest. A removal
	// that found nothing completes at the version of the last write to its
	// placement group, which can be that of the removal before it.
	newestTag string
	// handing holds a value while a completion of the entry is on its way from
	// being judged to librados having it (submission).
	handing    chan struct{}
	unanswered int
	idle       time.Time // since when none is unanswered
	forget     *time.Timer
}

// completionManager is RGWIndexCompletionManager
// (driver/rados/rgw_rados.cc): bucket_complete_op writes sent off the
// request path, and the worker that sends again the ones a reshard refused.
// Each submitted write runs in its own goroutine, and each bucket's retries
// in one goroutine of the bucket's, under the manager's context, which Run's
// context ending cancels; the worker runs as the Store's index-completions
// worker.
type completionManager struct {
	s      *Store
	ctx    context.Context
	cancel context.CancelFunc
	wake   chan struct{}
	wg     sync.WaitGroup

	mu       sync.Mutex
	closed   bool // run has stopped: nothing is sent any more
	inflight int  // submitted or being retried, and not yet done
	queued   int  // refused by a reshard, in a bucket's queue
	// retries holds, per bucket key, the completions a reshard refused until
	// the bucket's retrier takes them (retryBucket).
	retries map[string]*retryQueue
	// waits holds, per wait set, the flights an OLH call to it waits for:
	// each submitted completion's first send until it answers, and each
	// refused one's retry until it has answered or been abandoned
	// (awaitSent).
	waits map[waitKey]map[*flight]struct{}
	// orders holds the order of each entry that has a completion unanswered,
	// or had one within orderMemory, which specs change.
	orders      map[entryKey]*entryOrder
	orderMemory time.Duration
	// lateAfter is lateAfter, which specs change.
	lateAfter time.Duration
	// turns holds each entry that this gateway has an op to settle on.
	turns map[entryKey]*entryTurn
	// links holds the turns of each name's links of its null version (linkTurn).
	links map[waitKey]*turn
}

// newCompletionManager returns the manager of s's completions, its context
// carrying ctx's values but not its cancellation.
func newCompletionManager(ctx context.Context, s *Store) *completionManager {
	mctx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	return &completionManager{
		s: s, ctx: mctx, cancel: cancel, wake: make(chan struct{}, 1),
		retries: map[string]*retryQueue{}, waits: map[waitKey]map[*flight]struct{}{},
		orders: map[entryKey]*entryOrder{}, orderMemory: orderMemory, lateAfter: lateAfter,
		turns: map[entryKey]*entryTurn{},
		links: map[waitKey]*turn{},
	}
}

// submit is cls_obj_complete_op's aio_operate and handle_completion
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L9514-L9518,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L994-L1021):
// the write runs in its own goroutine and the request does not wait
// for it, though the OLH calls to its wait set after it wait for its first
// send to answer, and for its retry when a reshard refused that send
// (awaitSent). A busy-resharding answer queues the completion for its
// bucket's retrier (retryBucket); any other failure is logged and the
// completion dropped, leaving the pending entry for listing to reconcile.
//
// The completions of an entry know the newest among them (entryOrder). In a
// zone that logs its bucket index each goes as it is all the same: the class
// logs a completion and no cancel, so a cancel in its place would hide the
// write from another zone.
func (m *completionManager) submit(x *indexOp, c rgw.CompleteOp) {
	comp := completion{x: *x, c: c, k: x.waitKey()}
	m.mu.Lock()
	if m.closed {
		m.mu.Unlock()
		slog.WarnContext(m.ctx, "bucket index completion dropped: the completion manager has stopped",
			slog.String("bucket", x.obj.Bucket.Name), slog.String("key", c.Key.Name), slog.Int("op", int(c.Op)))
		return
	}
	m.inflight++
	m.wg.Add(1)
	var sent *flight
	if !x.unraced {
		sent = newFlight(c)
		m.addWait(comp.k, sent)
		if !m.s.w.logData {
			comp.order = m.join(&comp)
		}
	}
	m.mu.Unlock()
	go func() {
		defer m.wg.Done()
		x := &comp.x
		sh, err := x.currentShard(m.ctx)
		if err == nil {
			err = m.send(&comp, sh, comp.x.obj.Key.Locator())
		}
		busy := errors.Is(err, radosclient.ErrBusyResharding)
		m.mu.Lock()
		m.inflight--
		queued := busy && !m.closed
		var retried *flight
		if queued {
			retried = m.enqueue(comp)
		}
		if sent != nil {
			sent.then = retried
			m.answered(comp.k, sent)
		}
		if !queued {
			m.finish(&comp)
		}
		m.mu.Unlock()
		if err != nil && !queued {
			slog.WarnContext(m.ctx, "bucket index completion failed; the pending entry is left for listing to reconcile",
				slog.String("bucket", x.obj.Bucket.Name), slog.String("key", c.Key.Name), slog.Int("op", int(c.Op)), slog.Any("error", err))
		}
	}()
}

// send sends comp to sh with locator, as its entry's order has it leave. One
// whose op is no longer pending on the entry, or whose version a removal took,
// has ended.
func (m *completionManager) send(comp *completion, sh indexShard, locator string) error {
	m.leave(comp)
	c := comp.c
	c.Locator = locator
	if !comp.onEntry() {
		sent, err := m.sendAsIs(m.ctx, comp, sh, comp.x.completeOp(c))
		if sent {
			return err
		}
		c = comp.c
		c.Locator = locator
	}
	err := comp.x.settle(m.ctx, c, false)
	for errors.Is(err, radosclient.ErrCanceled) && m.ctx.Err() == nil {
		err = comp.x.settle(m.ctx, c, false) // no request waits for it: it goes on until it lands
	}
	if errors.Is(err, errNotPending) || errors.Is(err, errVersionTaken) {
		slog.DebugContext(m.ctx, "bucket index completion has nothing to complete",
			slog.String("bucket", comp.x.obj.Bucket.Name), slog.String("key", c.Key.Name), slog.Int("op", int(c.Op)), slog.Any("reason", err))
		return nil
	}
	return err
}

// join adds comp, about to be sent, to its entry's order. A cancel of an entry
// that has none joins none, as it is never the newest. m.mu is held.
func (m *completionManager) join(comp *completion) *entryOrder {
	k := comp.entry()
	e := m.orders[k]
	switch {
	case e == nil && comp.c.Op == rgw.OpCancel:
		return nil
	case e == nil:
		e = &entryOrder{newest: comp.c.Ver, newestTag: comp.x.tag, handing: make(chan struct{}, 1)}
		m.orders[k] = e
	case comp.c.Op != rgw.OpCancel && !isOlder(comp.c.Ver, e.newest):
		e.newest, e.newestTag = comp.c.Ver, comp.x.tag
	}
	e.unanswered++
	return e
}

// isOlder reports whether ver is before newest as the class compares the two,
// which applies one of another pool, or at epoch 0, over any.
func isOlder(ver, newest rgw.EntryVer) bool {
	return ver.Pool == newest.Pool && ver.Epoch != 0 && ver.Epoch < newest.Epoch
}

// leave has comp go as a cancel when it is older than its entry's newest
// (entryOrder), or was submitted before another of the same version, as the
// class skips the second of those. It looks each time comp is about to be sent, since a newer one
// may have been submitted since. One turned into a cancel keeps the
// entries its op removes with its own (RemoveObjs): the class removes them for a
// cancel too, as for a completion it skips, and they are of parts that comp's
// request has deleted, so no newer completion of the entry wrote them.
func (m *completionManager) leave(comp *completion) {
	m.mu.Lock()
	defer m.mu.Unlock()
	e := comp.order
	if e == nil || comp.c.Op == rgw.OpCancel {
		return
	}
	if isOlder(comp.c.Ver, e.newest) || comp.c.Ver == e.newest && comp.c.Ver.Epoch != 0 && comp.x.tag != e.newestTag {
		comp.c = comp.x.cancellation()
	}
}

// finish records that comp has answered, the retry of one a reshard refused
// included, or been given up. m.mu is held.
func (m *completionManager) finish(comp *completion) {
	e := comp.order
	if e == nil {
		return
	}
	e.unanswered--
	if e.unanswered > 0 {
		return
	}
	e.idle = time.Now()
	if e.forget != nil {
		e.forget.Reset(m.orderMemory)
		return
	}
	k := comp.entry()
	e.forget = time.AfterFunc(m.orderMemory, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.orders[k] == e && e.unanswered == 0 && time.Since(e.idle) >= m.orderMemory {
			delete(m.orders, k)
		}
	})
}

// enqueue queues comp, which a reshard refused, for its bucket's retrier,
// and returns the retry flight a call waiting on its first send follows. A
// completion that is the same request as one still queued is not queued
// again, and hands over to that one's retry: a listing during a reshard
// sends the same DEL for a part on every pass (deleteObjIndex), and the
// queue so holds each distinct refused request once. m.mu is held.
func (m *completionManager) enqueue(comp completion) *flight {
	q := m.retries[comp.k.bucket]
	if q == nil {
		q = newRetryQueue()
		m.retries[comp.k.bucket] = q
	}
	id := comp.id()
	if f, ok := q.ids[id]; ok {
		m.finish(&comp)
		return f
	}
	if !comp.x.unraced {
		comp.retried = newFlight(comp.c)
		m.addWait(comp.k, comp.retried)
	}
	q.push(id, comp)
	m.queued++
	if !q.running {
		select {
		case m.wake <- struct{}{}:
		default:
		}
	}
	return comp.retried
}

// pending returns the completions submitted or queued and not yet done.
func (m *completionManager) pending() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.inflight + m.queued
}

// addWait adds f to k's wait set. m.mu is held.
func (m *completionManager) addWait(k waitKey, f *flight) {
	set := m.waits[k]
	if set == nil {
		set = map[*flight]struct{}{}
		m.waits[k] = set
	}
	set[f] = struct{}{}
}

// answered closes f, a flight of k's wait set that has answered or been
// abandoned, and drops it from the set. m.mu is held.
func (m *completionManager) answered(k waitKey, f *flight) {
	close(f.done)
	set := m.waits[k]
	delete(set, f)
	if len(set) == 0 {
		delete(m.waits, k)
	}
}

// awaitSent waits until every completion submitted to k's wait set before
// the call has had its first send answered, and the retry of each a reshard
// refused has answered, or ctx ends. librados applies the operations one
// client sends to one object in the order it sent them, so radosgw's
// unawaited completion reaches the shard before any later call of the same
// gateway there; rgw-go's runs in a goroutine of its own and keeps no order
// (docs/cgo-limitations.md, "Bucket index completions to one shard can land
// out of order"). The OLH calls, their reads included, wait so: a null
// delete marker's link takes the pending ops of the plain or null entry it
// replaces, and a completion landing after it clears its op from the null
// data key alone, leaving the marker pending for good
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1349-L1357 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484 at v20.2.4),
// and a read sent before the completion lands finds the entry without the
// meta the completion writes, which a versioned delete's conditions compare.
// Both concern the entries of the call's own name, so the call waits for
// those completions alone, wherever their shard. A reshard copies the plain
// entry with its pending op to the shard that follows, where the retry goes,
// which radosgw's retry thread does not order against the link
// (docs/ceph-upstream-bugs.md, "radosgw's listing repair of a null version's
// list entry overwrites or removes the key's version marker"). A send whose
// reshard refusal handed it over to its retry is followed into the retry,
// and the name's queued retries go ahead of the bucket's others (want). A
// completion the manager drops is waited for no longer and leaves its
// pending op, as radosgw's dropped one does.
func (m *completionManager) awaitSent(ctx context.Context, k waitKey) error {
	_, err := m.await(ctx, k, func(*flight) bool { return true })
	return err
}

// awaitCompleted is awaitSent for an ADD or DEL about to be sent, which waits for
// the others and for no cancel. A cancel leaves the entry its version and is
// sent on the entry as read (settle), so either order leaves the same. The
// cancels of a key's many losers can take several tries, and a completion that
// waited for them would come behind a newer one of another gateway, whose
// version it then lowers (entryOrder): of 1000 runs of 50 writers of one null
// version through two gateways, 48 so ended with an older write listed, and 1
// without that wait. waited says that there were any.
func (m *completionManager) awaitCompleted(ctx context.Context, k waitKey) (waited bool, err error) {
	return m.await(ctx, k, func(f *flight) bool { return !f.cancel })
}

// await waits for the flights of k's wait set that picked picks, and reports
// whether there were any.
func (m *completionManager) await(ctx context.Context, k waitKey, picked func(*flight) bool) (waited bool, err error) {
	m.mu.Lock()
	waits := slices.DeleteFunc(slices.Collect(maps.Keys(m.waits[k])), func(f *flight) bool { return !picked(f) })
	if len(waits) > 0 {
		m.want(k)
	}
	m.mu.Unlock()
	for _, f := range waits {
		for f != nil {
			select {
			case <-f.done:
			case <-ctx.Done():
				return true, fmt.Errorf("waiting for the bucket index completions of %s: %w", k.name, ctx.Err())
			}
			m.mu.Lock()
			if f = f.then; f != nil {
				m.want(k)
			}
			m.mu.Unlock()
		}
	}
	return len(waits) > 0, nil
}

// awaitBucket is awaitSent for every wait set of bucket, a bucket key, that
// holds a flight when the call begins. A multipart part's completion, which
// joins no wait set, is not waited for.
func (m *completionManager) awaitBucket(ctx context.Context, bucket string) error {
	m.mu.Lock()
	var keys []waitKey
	for k := range m.waits {
		if k.bucket == bucket {
			keys = append(keys, k)
		}
	}
	m.mu.Unlock()
	for _, k := range keys {
		if err := m.awaitSent(ctx, k); err != nil {
			return err
		}
	}
	return nil
}

// want has k's queued retries sent before the rest of its bucket's queue.
// m.mu is held.
func (m *completionManager) want(k waitKey) {
	if q := m.retries[k.bucket]; q != nil {
		q.want(k.name)
	}
}

// run is RGWIndexCompletionManager::process
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L875-L938)
// as the Store's worker: it starts a retrier for each bucket with completions
// a reshard refused and none running (retryBucket). process sends every
// bucket's completions in turn from one thread, but an OLH call waits for
// the retries of its name's completions (awaitSent), so a retry waiting out
// one bucket's reshard would hold another bucket's calls behind it. When ctx
// ends, the writes in flight are canceled and awaited and the queued ones
// abandoned, as the manager's stop abandons them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L804-L819).
func (m *completionManager) run(ctx context.Context) error {
	stop := context.AfterFunc(ctx, m.cancel)
	defer stop()
	for {
		select {
		case <-ctx.Done():
			m.mu.Lock()
			m.closed = true
			for bucket, q := range m.retries {
				for _, nq := range q.byName {
					for i := range nq.comps {
						if f := nq.comps[i].retried; f != nil {
							m.answered(nq.comps[i].k, f)
						}
						m.finish(&nq.comps[i])
					}
				}
				q.clear()
				if !q.running {
					delete(m.retries, bucket)
				}
			}
			m.queued = 0
			m.mu.Unlock()
			m.cancel()
			m.wg.Wait()
			return nil
		case <-m.wake:
			m.mu.Lock()
			for bucket, q := range m.retries {
				if !q.running && q.n > 0 {
					q.running = true
					m.wg.Add(1)
					go m.retryBucket(bucket, q)
				}
			}
			m.mu.Unlock()
		}
	}
}

// retryBucket is process's loop over one bucket's completions, q: it takes
// them one at a time and sends each again (retry), until q is empty; a
// completion refused meanwhile joins q. The first waits the reshard out in
// its guard, polling the shard's status, while the rest wait in q, and then
// find the reshard over, so the bucket's completions cost one poller however
// many there are: a listing during a reshard queues one for every multipart
// part it sweeps (deleteObjIndex), and its reads take no reshard guard. q
// hands out first the completions of the names an OLH call waits on, so
// once the reshard is over such a call waits for the retry being sent, those
// of the names other calls began waiting on before it, and its own name's,
// not for the bucket's whole queue. One taken before Run's context ended,
// and not yet sent, is abandoned as the queued ones are.
func (m *completionManager) retryBucket(bucket string, q *retryQueue) {
	defer m.wg.Done()
	for {
		m.mu.Lock()
		comp, ok := q.pop()
		if !ok {
			q.running = false
			if m.retries[bucket] == q {
				delete(m.retries, bucket)
			}
			m.mu.Unlock()
			return
		}
		m.queued--
		m.inflight++
		m.mu.Unlock()
		if m.ctx.Err() == nil {
			m.retry(&comp)
		}
		m.mu.Lock()
		m.inflight--
		if comp.retried != nil {
			m.answered(comp.k, comp.retried)
		}
		m.finish(&comp)
		m.mu.Unlock()
	}
}

// retry is one pass of process's loop
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L890-L937):
// the bucket instance read again and the completion sent to the shard it
// names, under the reshard guard. Unlike the first attempt, process sends
// the request without the object locator: its cls_rgw_bucket_complete_op
// call leaves it at its default
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L918-L919).
// A failure is logged and the completion dropped.
func (m *completionManager) retry(comp *completion) {
	x := &comp.x
	rec, err := m.s.GetBucketInstance(m.ctx, x.rec.Info.Bucket)
	if err != nil {
		slog.ErrorContext(m.ctx, "bucket index completion dropped: the bucket instance cannot be read again",
			slog.String("bucket", x.obj.Bucket.Name), slog.String("key", comp.c.Key.Name), slog.Any("error", err))
		return
	}
	x.rec, x.shard = rec, nil
	err = x.guardReshard(m.ctx, func(sh indexShard) error {
		return m.send(comp, sh, "")
	})
	if err != nil {
		slog.ErrorContext(m.ctx, "bucket index completion failed after a reshard; the pending entry is left for listing to reconcile",
			slog.String("bucket", x.obj.Bucket.Name), slog.String("key", comp.c.Key.Name), slog.Any("error", err))
	}
}

// retryQueue is one bucket's completions a reshard refused, waiting for the
// bucket's retrier. Each name's completions go in the order the reshard
// refused them; the names an OLH call waits on go first, in the order the
// calls began waiting, and the rest in the order each name was queued. Each
// distinct request is queued once (enqueue).
type retryQueue struct {
	running bool // the bucket's retrier runs
	n       int  // completions queued
	byName  map[string]*nameQueue
	// order and wanted name the names to take from, a name whose queue has
	// since emptied being passed over.
	order  []string
	wanted []string
	// ids holds each queued completion, with its retry flight.
	ids map[completionID]*flight
}

// nameQueue is one name's completions in a retryQueue, and whether an OLH
// call waits on them.
type nameQueue struct {
	comps  []completion
	wanted bool
}

func newRetryQueue() *retryQueue {
	return &retryQueue{byName: map[string]*nameQueue{}, ids: map[completionID]*flight{}}
}

// push queues comp, whose id is id.
func (q *retryQueue) push(id completionID, comp completion) {
	nq := q.byName[id.name]
	if nq == nil {
		nq = &nameQueue{}
		q.byName[id.name] = nq
		q.order = append(q.order, id.name)
	}
	nq.comps = append(nq.comps, comp)
	q.ids[id] = comp.retried
	q.n++
}

// want moves name's queued completions ahead of the other names'.
func (q *retryQueue) want(name string) {
	if nq := q.byName[name]; nq != nil && !nq.wanted {
		nq.wanted = true
		q.wanted = append(q.wanted, name)
	}
}

// pop takes the next completion: the first of the name a call has waited on
// longest, else of the name queued longest.
func (q *retryQueue) pop() (completion, bool) {
	name, ok := q.next()
	if !ok {
		return completion{}, false
	}
	nq := q.byName[name]
	comp := nq.comps[0]
	nq.comps[0] = completion{}
	if nq.comps = nq.comps[1:]; len(nq.comps) == 0 {
		delete(q.byName, name)
	}
	delete(q.ids, comp.id())
	q.n--
	return comp, true
}

// next is the name pop takes from, passing over the names whose queue has
// emptied since they were listed.
func (q *retryQueue) next() (string, bool) {
	for len(q.wanted) > 0 {
		if nq := q.byName[q.wanted[0]]; nq != nil && nq.wanted {
			return q.wanted[0], true
		}
		q.wanted = q.wanted[1:]
	}
	for len(q.order) > 0 {
		if q.byName[q.order[0]] != nil {
			return q.order[0], true
		}
		q.order = q.order[1:]
	}
	return "", false
}

// clear empties q.
func (q *retryQueue) clear() {
	q.byName, q.order, q.wanted, q.ids, q.n = map[string]*nameQueue{}, nil, nil, map[completionID]*flight{}, 0
}
