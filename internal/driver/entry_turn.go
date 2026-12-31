package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"sync"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// settling is an op that settle has to end: c, x's cancel or its ADD in place.
// ended closes once err says how it went. Two holders of a turn can be at it at
// once (turnWait), so that all but sentAdds stays as it was made until then.
type settling struct {
	x       *indexOp
	c       rgw.CompleteOp
	landing bool // settle
	ended   chan struct{}
	err     error
	// sentAdds counts the ADDs sent of c that no answer says were refused. It is the
	// manager's lock's.
	sentAdds int
}

// decision is what one round makes of an op on the entry as that round read it:
// send is the op's completion as it goes on that entry, and taken what the op
// answers then. It is the round's own: a holder whose turn another has taken over
// decides on the entry that it read all the same, and its op is refused.
type decision struct {
	*settling
	send  rgw.CompleteOp
	taken error
}

// alone reports whether it goes in an op of its own, sent by its own caller: one
// that may be yet to land has the class judge its tag, and one that removes
// other entries has them removed with its own.
func (it *settling) alone() bool { return it.landing || len(it.c.RemoveObjs) > 0 }

// entryTurn is the ops that this gateway has to end on one entry, and whose turn
// it is to end them.
//
// Each op that ends changes the entry, which refuses every other that has read
// it. Sent each by its caller, those of n writers would cost some n*n tries. So
// one caller at a time reads the entry and ends all it can of them in one op
// (settleRound), its own among them, and a refused try is then always another
// write's doing: of a prepare or a completion, or of another gateway.
type entryTurn struct {
	turn
	waiting []*settling
	// adds is set when the last op sent was an ADD, for the cancels to go next.
	adds bool
	// refused counts the tries refused since an op last landed, and shut is
	// closed once the prepares it holds up may go on (admit).
	refused int
	shut    chan struct{}
}

// turn is whose turn it is among users. Its fields are the manager's lock's.
type turn struct {
	users int
	// holder is the one whose turn it is, which began its last try at since, and
	// free holds a value while it is nobody's.
	holder any
	since  time.Time
	free   chan struct{}
}

func newTurn() turn {
	t := turn{free: make(chan struct{}, 1)}
	t.free <- struct{}{}
	return t
}

// leave takes who from t's users, with its turn if it has it. The manager's lock
// is held.
func (t *turn) leave(who any) {
	if t.holder == who {
		t.holder = nil
		t.free <- struct{}{}
	}
	t.users--
}

const (
	// turnWait is how long a try may take before one of those that wait takes the
	// turn over: one, whose own tries then hold off the next.
	turnWait = time.Second
	// A turn refused shutAfter times in a row has this gateway's prepares of the
	// entry wait, so that writers who never pause cannot keep it from ending
	// their ops, and waits longer after each try, up to retryWaitMax, for those
	// under way and for another gateway's.
	shutAfter    = 3
	retryWaitMax = 32 * time.Millisecond
)

func (x *indexOp) entryKey() entryKey { return entryKey{bucket: x.waitKey().bucket, key: x.clsKey()} }

// enter adds it to the ops waiting on the entry k.
func (m *completionManager) enter(k entryKey, it *settling) *entryTurn {
	m.mu.Lock()
	defer m.mu.Unlock()
	t := m.turns[k]
	if t == nil {
		t = &entryTurn{turn: newTurn()}
		m.turns[k] = t
	}
	t.users++
	t.waiting = append(t.waiting, it)
	return t
}

// exit takes it, whose caller stops waiting, from the entry's ops, and gives up
// its turn.
func (m *completionManager) exit(k entryKey, t *entryTurn, it *settling) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.waiting = slices.DeleteFunc(t.waiting, func(o *settling) bool { return o == it })
	t.leave(it)
	if t.users == 0 {
		t.open()
		delete(m.turns, k)
	}
}

// open lets the prepares go on that wait. The manager's lock is held.
func (t *entryTurn) open() {
	t.refused = 0
	if t.shut != nil {
		close(t.shut)
		t.shut = nil
	}
}

// end answers it with err, unless another's try, which it had taken the turn from,
// has.
func (m *completionManager) end(t *entryTurn, it *settling, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	t.waiting = slices.DeleteFunc(t.waiting, func(o *settling) bool { return o == it })
	if !it.hasEnded() {
		it.err = err
		close(it.ended)
	}
}

func (it *settling) hasEnded() bool {
	select {
	case <-it.ended:
		return true
	default:
		return false
	}
}

// admit holds up a prepare on the entry k while this gateway's writes of it keep
// its ops from ending.
func (m *completionManager) admit(ctx context.Context, k entryKey) error {
	m.mu.Lock()
	var shut chan struct{}
	if t := m.turns[k]; t != nil {
		shut = t.shut
	}
	m.mu.Unlock()
	if shut == nil {
		return nil
	}
	select {
	case <-shut:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("waiting to prepare an index op: %w", context.Cause(ctx))
	}
}

// takeTurn waits for who, one of its users, to have its turn on t, and reports
// false when ended closes before, or with an error when ctx ends.
func (m *completionManager) takeTurn(ctx context.Context, t *turn, who any, ended <-chan struct{}) (bool, error) {
	late := time.NewTimer(turnWait)
	defer late.Stop()
	for {
		free := false
		select {
		case <-ended:
			return false, nil
		case <-t.free:
			free = true
		case <-late.C:
		case <-ctx.Done():
			return false, fmt.Errorf("waiting for the other index ops of a key: %w", context.Cause(ctx))
		}
		m.mu.Lock()
		took := time.Since(t.since)
		if free || t.holder != nil && took >= turnWait {
			t.holder, t.since = who, time.Now()
			m.mu.Unlock()
			return true, nil
		}
		m.mu.Unlock()
		late.Reset(max(turnWait-took, time.Millisecond))
	}
}

// linkTurn is the turn that a link of a null version takes among those of its name
// that this gateway sends, once it has lost a round. Such a link compares the
// entry it read, so each that lands refuses all that read the entry before it:
// those of n writers, all at once, cost some n*n/2 refusals and fail the writers
// that lose every round.
type linkTurn struct {
	m *completionManager
	k waitKey
	t *turn
}

// linkTurn waits for a turn of the name k, which the caller ends with done.
func (m *completionManager) linkTurn(ctx context.Context, k waitKey) (*linkTurn, error) {
	m.mu.Lock()
	l := &linkTurn{m: m, k: k, t: m.links[k]}
	if l.t == nil {
		l.t = new(newTurn())
		m.links[k] = l.t
	}
	l.t.users++
	m.mu.Unlock()
	if _, err := m.takeTurn(ctx, l.t, l, nil); err != nil {
		l.done()
		return nil, err
	}
	return l, nil
}

// again keeps the turn for one more round.
func (l *linkTurn) again() {
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	if l.t.holder == l {
		l.t.since = time.Now()
	}
}

// done ends the turn, if there is one.
func (l *linkTurn) done() {
	if l == nil {
		return
	}
	l.m.mu.Lock()
	defer l.m.mu.Unlock()
	l.t.leave(l)
	if l.t.users == 0 {
		delete(l.m.links, l.k)
	}
}

// settle ends c, x's cancel or the ADD of a write in place, or of one that a null
// delete marker refused (completeUnmarked), as settled makes of it on the entry as
// read, comparing that entry. An op that is no longer pending has
// nothing to send, and answers errNotPending.
//
// landing says that the prepare may be yet to land, its outcome unknown. A read
// that finds no op then proves nothing, and c, a cancel, goes all the same:
// librados keeps it behind the prepare, a write to the same object. A prepare
// that landed since the read refuses it, and one that never landed has the class
// refuse it, EINVAL. Either way its version reaches no entry.
//
// The callers of one entry take turns (entryTurn), and the one whose turn it is
// ends the others' ops with its own. An error of its own ends its turn and not
// their ops. It answers ErrCanceled, its op still pending, once other gateways
// have refused olhAttempts of its tries.
func (x *indexOp) settle(ctx context.Context, c rgw.CompleteOp, landing bool) error {
	m, k := x.s.w.completions, x.entryKey()
	it := &settling{x: x, c: c, landing: landing, ended: make(chan struct{})}
	t := m.enter(k, it)
	defer m.exit(k, t, it)
	switch mine, err := m.takeTurn(ctx, &t.turn, it, it.ended); {
	case err != nil:
		return err
	case !mine:
		return it.err
	}
	// The ops of the others outlive this caller, but not the manager.
	octx, cancel := context.WithCancel(context.WithoutCancel(ctx))
	defer cancel()
	defer context.AfterFunc(m.ctx, cancel)()
	for range olhAttempts {
		if it.hasEnded() {
			return it.err
		}
		err := x.settleRound(octx, m, t, it)
		if err != nil && !errors.Is(err, radosclient.ErrCanceled) {
			return err
		}
		if wait := m.tried(t, it, err); wait > 0 {
			if err := x.s.condBackoff(ctx, wait); err != nil {
				return err
			}
		}
	}
	if it.hasEnded() {
		return it.err
	}
	return fmt.Errorf("%w: the index entry changed under each of %d tries to end an op on it", radosclient.ErrCanceled, olhAttempts)
}

// tried records how a try of it went, nil or a refusal, and is how long to wait for
// the next.
func (m *completionManager) tried(t *entryTurn, it *settling, err error) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	if t.holder == it {
		t.since = time.Now()
	}
	if err == nil {
		t.open()
		return 0
	}
	t.refused++
	if t.refused < shutAfter {
		return 0
	}
	if t.shut == nil {
		t.shut = make(chan struct{})
	}
	return 1 + rand.N(min(retryWaitMax, time.Millisecond<<min(t.refused-shutAfter, 10))) //nolint:gosec // jitter
}

// settleRound reads the entry and sends one op, which ends its caller's op own or
// others that wait: the newest ADD, or every cancel. It ends without one those that
// the entry no longer holds.
func (x *indexOp) settleRound(ctx context.Context, m *completionManager, t *entryTurn, own *settling) error {
	items := []*settling{own}
	m.mu.Lock()
	cancelsNext := t.adds
	if !own.alone() {
		items = slices.DeleteFunc(slices.Clone(t.waiting), (*settling).alone)
	}
	m.mu.Unlock()
	e, err := x.ownEntry(ctx, len(items) > 1)
	if err != nil {
		return err
	}
	if e.marker.Data, err = x.clearMarker(ctx, e.marker, items); err != nil {
		return err
	}
	if lerr := x.clearList(ctx, &e, items); lerr != nil {
		return lerr
	}
	head := sync.OnceValues(func() (*op.ObjectState, error) { return x.s.readOLHHead(ctx, x.rec, x.obj.Key) })
	var add *decision
	var send []decision
	for _, it := range items {
		d := decision{settling: it, send: it.c}
		switch {
		case pendingUnder(e.DirEntry, it.x.tag):
			if d.send, d.taken, err = it.x.settled(it.c, e.DirEntry, head); err != nil {
				m.end(t, it, err)
				continue
			}
		case it.landing:
		case m.mayHaveAdded(it):
			m.end(t, it, nil)
			continue
		default:
			m.end(t, it, errNotPending)
			continue
		}
		switch {
		case d.send.Op == rgw.OpCancel:
			send = append(send, d)
		case add == nil || isOlder(add.send.Ver, d.send.Ver):
			add = &d
		}
	}
	if add != nil && (len(send) == 0 || !cancelsNext) {
		send = []decision{*add}
	}
	if len(send) == 0 {
		return nil
	}
	return x.sendSettled(ctx, m, t, &e, send)
}

// clearMarker takes the ops of items from marker, the null delete marker's entry
// as read, and from its list entry, in an op that compares both, and returns what
// the marker's entry is then. The class links
// such a marker with the pending ops of the null entry it replaces, and ends an
// op on the null data's entry alone
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1349-L1357
// and https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1047 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484
// and https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1182 at v20.2.4),
// so nothing else ends them there, and a radosgw's listing then repairs over the
// key's version marker (docs/ceph-upstream-bugs.md, "radosgw's listing repair of a
// null version's list entry overwrites or removes the key's version marker").
func (x *indexOp) clearMarker(ctx context.Context, marker rgw.BIEntry, items []*settling) ([]byte, error) {
	en, left := x.withoutOps(marker, items)
	if left == nil {
		return marker.Data, nil
	}
	list, err := x.unlogged(ctx, en)
	if err != nil {
		return nil, err
	}
	set := map[string][]byte{marker.Idx: left}
	if bytes.Equal(list.Data, marker.Data) { // the class writes the two alike
		set[list.Idx] = left
	}
	return left, x.setComparing(ctx, set, marker, list)
}

// clearList takes the ops of items from the list entry of e, the null version's
// entry as read, in an op that compares both. The class's link writes the list
// entry with the ops pending on the instance entry, and ends an op on the instance
// entry alone, so that the op of a write that another's link passed stays there
// for a radosgw's listing to repair, as clearMarker says of a marker's. An
// ordinary write in place has no link to look for and is not read for.
func (x *indexOp) clearList(ctx context.Context, e *ownedEntry, items []*settling) error {
	if e.Key.Instance != "" || e.Flags&rgw.FlagVer == 0 || e.VersionedEpoch == 0 ||
		!slices.ContainsFunc(items, func(it *settling) bool {
			return !it.x.inPlace || it.c.Op == rgw.OpCancel || skips(it.c.Ver, e.Ver) || !pendingUnder(e.DirEntry, it.x.tag)
		}) {
		return nil
	}
	list, err := x.unlogged(ctx, e.DirEntry)
	if err != nil {
		return err
	}
	if _, left := x.withoutOps(list, items); left != nil {
		return x.setComparing(ctx, map[string][]byte{list.Idx: left}, e.bi, list)
	}
	return nil
}

// withoutOps decodes bi and encodes it without the ops of items, nil where it has
// none of them. An entry that does not encode here as it is stored, a newer
// release's, is left as it is.
func (x *indexOp) withoutOps(bi rgw.BIEntry, items []*settling) (en rgw.DirEntry, left []byte) {
	if len(bi.Data) == 0 {
		return en, nil
	}
	en, err := decodeDirEntry(bi.Data)
	if err != nil || !bytes.Equal(encodeAt(en, x.s.release), bi.Data) {
		return en, nil
	}
	l := en
	l.PendingMap = slices.DeleteFunc(slices.Clone(en.PendingMap), func(p rgw.PendingEntry) bool {
		return slices.ContainsFunc(items, func(it *settling) bool { return it.x.tag == p.Tag })
	})
	if len(l.PendingMap) == len(en.PendingMap) {
		return en, nil
	}
	return en, encodeAt(l, x.s.release)
}

// unlogged is the list entry that en names, for an op to write past the class. A
// v20 shard whose reshard copies from a log, which only the class writes, answers
// ErrBusyResharding.
func (x *indexOp) unlogged(ctx context.Context, en rgw.DirEntry) (rgw.BIEntry, error) {
	list := rgw.BIEntry{Idx: rgw.ListIndexKey(en.Key, en.VersionedEpoch)}
	stored, h, err := x.stored(ctx, []string{list.Idx}, true)
	switch {
	case err != nil:
		return list, err
	case h.NewInstance.ReshardStatus == rgw.ReshardInLogRecord:
		return list, fmt.Errorf("%w: clearing a null version's pending op", radosclient.ErrBusyResharding)
	}
	list.Data = stored[list.Idx]
	return list, nil
}

// setComparing writes set to x's shard in an op that compares cmps.
func (x *indexOp) setComparing(ctx context.Context, set map[string][]byte, cmps ...rgw.BIEntry) error {
	sh, err := x.currentShard(ctx)
	if err != nil {
		return err
	}
	_, err = sh.pool.Write(ctx, sh.oid, x.guardedOp(func(w *radosclient.WriteOp) {
		for _, c := range cmps {
			w.OmapCmp(c.Idx, radosclient.CmpEQ, c.Data)
		}
		w.OmapSet(set)
	}), radosclient.OpFlagNone)
	return err
}

// sendSettled sends items, one ADD or the cancels of one or more, on the entry e,
// and answers them once they have landed.
//
// Several cancels go as the class's of the first and, behind it in the same op,
// what the class would have made of the entry with them all: the class calls of
// one op do not see one another's writes, so that they cannot go as such. An
// entry that does not encode here as it is stored, a newer release's, has its
// cancels sent one by one. So has one of a v20 shard whose reshard copies from a
// log, which only the class writes.
//
// The class removes an entry that does not exist with its last pending op. One
// that a link has listed stays: without it no delete finds the list entry
// (docs/ceph-upstream-bugs.md, "radosgw lists an empty null version when a failed
// null write overlaps a key's first named version"). The last op goes then as an
// ADD (listing), and the version's next delete takes both.
func (x *indexOp) sendSettled(ctx context.Context, m *completionManager, t *entryTurn, e *ownedEntry, items []decision) error {
	cmps, send := []rgw.BIEntry{e.bi}, items[0].send
	if e.marker.Idx != "" { // one linked since has the ops on it (clearMarker)
		cmps = append(cmps, e.marker)
	}
	then := func(*radosclient.WriteOp) {}
	if send.Op == rgw.OpCancel && pendingUnder(e.DirEntry, items[0].x.tag) {
		if len(items) > 1 && !e.batches(x.s.release) {
			items = items[:1]
		}
		left := e.without(items)
		if gone(left) && e.Flags&rgw.FlagVer != 0 {
			list, err := x.listEntry(ctx, e.DirEntry)
			if err != nil {
				return err
			}
			cmps = append(cmps, list)
			switch {
			case len(list.Data) == 0:
			case e.Flags&rgw.FlagDeleteMarker != 0:
				left.Flags = e.Flags
				then = func(w *radosclient.WriteOp) {
					w.OmapSet(map[string][]byte{e.bi.Idx: encodeAt(left, x.s.release)})
				}
			case len(items) > 1:
				items = items[:len(items)-1] // the last goes by itself
				left = e.without(items)
			default:
				send = listing(items[0].c, e.DirEntry)
			}
		}
		if len(items) > 1 {
			then = func(w *radosclient.WriteOp) {
				if gone(left) {
					w.OmapRmKeys([]string{e.bi.Idx})
				} else {
					w.OmapSet(map[string][]byte{e.bi.Idx: encodeAt(left, x.s.release)})
				}
			}
		}
	}
	sh, err := x.currentShard(ctx)
	if err != nil {
		return err
	}
	w := x.guardedOp(func(w *radosclient.WriteOp) {
		for _, c := range cmps {
			w.OmapCmp(c.Idx, radosclient.CmpEQ, c.Data)
		}
		rgw.BucketCompleteOp(w, send, x.s.release)
		then(w)
	})
	add := send.Op == rgw.OpAdd
	if add {
		m.countAdd(items[0].settling, 1) // before it goes: another holder can read the entry it leaves
	}
	if _, err = sh.pool.Write(ctx, sh.oid, w, radosclient.OpFlagNone); err != nil {
		if add && !outcomeUnknown(err) {
			m.countAdd(items[0].settling, -1)
		}
		return err
	}
	m.mu.Lock()
	t.adds = add
	m.mu.Unlock()
	for i := range items {
		m.end(t, items[i].settling, items[i].taken)
	}
	return nil
}

func (m *completionManager) countAdd(it *settling, n int) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it.sentAdds += n
}

// mayHaveAdded reports whether an ADD of it was sent that may have landed, which
// an entry without its op then says.
func (m *completionManager) mayHaveAdded(it *settling) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return it.sentAdds > 0
}

// gone reports whether the class removes en, an entry that a cancel leaves so.
func gone(en rgw.DirEntry) bool { return !en.Exists && len(en.PendingMap) == 0 }

// listing is the ADD that c, the last op pending on en, goes as where a cancel of
// it would take en from under its list entry: c itself, as a write in place, or
// one that leaves en's meta and that the class applies whatever en's version is.
// No older op is left to come in behind that one, and a newer prepares its own.
func listing(c rgw.CompleteOp, en rgw.DirEntry) rgw.CompleteOp {
	if c.Op == rgw.OpAdd && !skips(c.Ver, en.Ver) {
		return c
	}
	c.Op, c.Ver, c.Meta = rgw.OpAdd, rgw.EntryVer{Pool: en.Ver.Pool}, en.Meta
	if c.Meta.Category == rgw.CategoryNone {
		c.Meta.Category = rgw.CategoryMain
	}
	return c
}

// ownedEntry is an entry as ownEntry read it: bi as stored, for an op to compare,
// without a value where there is none, and header the shard's, nil unless asked
// for.
type ownedEntry struct {
	rgw.DirEntry
	bi     rgw.BIEntry
	header *rgw.DirHeader
	// marker is the null delete marker's entry, behind a version marker, without a
	// value where there is none.
	marker rgw.BIEntry
}

// batches reports whether more than one cancel may go on e in one op.
func (e *ownedEntry) batches(r denc.Release) bool {
	return e.header != nil && e.header.NewInstance.ReshardStatus != rgw.ReshardInLogRecord &&
		bytes.Equal(encodeAt(e.DirEntry, r), e.bi.Data)
}

// without is what the class's cancels of items leave of e
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1058-L1130 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1193-L1265 at v20.2.4).
func (e *ownedEntry) without(items []decision) rgw.DirEntry {
	left := e.DirEntry
	left.Flags &= rgw.FlagVer
	if e.header != nil {
		left.IndexVer = e.header.Ver
	}
	left.PendingMap = slices.DeleteFunc(slices.Clone(e.PendingMap), func(p rgw.PendingEntry) bool {
		return slices.ContainsFunc(items, func(d decision) bool { return d.x.tag == p.Tag })
	})
	return left
}
