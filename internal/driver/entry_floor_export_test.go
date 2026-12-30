package driver

import (
	"context"
	"sync"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// SetLateAfterForTest has a completion be late once it follows its head write by
// d. No completion of the store's may be on its way meanwhile.
func (s *Store) SetLateAfterForTest(d time.Duration) { s.w.completions.lateAfter = d }

// CancelPendingOpForTest is cancelPendingOp for the external specs.
func (s *Store) CancelPendingOpForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, tag string) error {
	return s.cancelPendingOp(ctx, rec, key, s.newIndexOp(rec, key, ""), tag)
}

// EndDeadWriteForTest is endDeadWrite of key's entry as it reads now.
func (s *Store) EndDeadWriteForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (bool, error) {
	en, bi, err := s.getInstanceEntryBI(ctx, rec, key)
	if err != nil {
		return false, err
	}
	return s.endDeadWrite(ctx, rec, key, instanceEntry{en: en, bi: bi})
}

// ResetCurrentForTest is resetCurrent of a name without an OLH entry.
func (s *Store) ResetCurrentForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	return s.resetCurrent(ctx, rec, key, &rgw.BIEntry{Type: rgw.BIIndexOLH, Idx: rgw.OLHDataKey(key.Name)})
}

// CompleteDelSyncForTest is completeDelSync of a removal that took no head.
func (x *IndexOp) CompleteDelSyncForTest(ctx context.Context, ver rgw.EntryVer) error {
	return x.completeDelSync(ctx, ver, time.Time{})
}

// CompleteRecordedEntryForTest is completeRecordedEntry of the version whose
// head is cur, which its completion prepared under tag.
func (s *Store) CompleteRecordedEntryForTest(ctx context.Context, rec *op.BucketRecord, cur *op.ObjectState, tag string) error {
	return s.completeRecordedEntry(ctx, rec, cur, recordedLink{key: cur.Key, writeTag: tag})
}

// CancelAsRadosgwForTest cancels the op as radosgw does, at -1:0 whatever the
// entry's version is.
func (x *IndexOp) CancelAsRadosgwForTest(ctx context.Context) error {
	return x.guardedWrite(ctx, func(w *radosclient.WriteOp) { rgw.BucketCompleteOp(w, x.cancellation(), x.s.release) })
}

// CompleteDelAsRadosgwForTest completes the op, a removal, at ver as radosgw does:
// it compares nothing, and no order of this gateway's has it.
func (x *IndexOp) CompleteDelAsRadosgwForTest(ctx context.Context, ver rgw.EntryVer) error {
	c := x.completion(rgw.OpDel, ver, rgw.DirEntryMeta{Category: rgw.CategoryNone})
	return x.guardedWrite(ctx, func(w *radosclient.WriteOp) { rgw.BucketCompleteOp(w, c, x.s.release) })
}

// WaitingToSettleForTest is the number of ops that this gateway has to end on
// their entries (settle).
func (s *Store) WaitingToSettleForTest() (n int) {
	m := s.w.completions
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.turns {
		n += len(t.waiting)
	}
	return n
}

// LinksInTurnForTest is the number of links of null versions that have or wait for
// a turn.
func (s *Store) LinksInTurnForTest() (n int) {
	m := s.w.completions
	m.mu.Lock()
	defer m.mu.Unlock()
	for _, t := range m.links {
		n += t.users
	}
	return n
}

// InPlaceForTest marks the op as one of a write that rewrites a version in place.
func (x *IndexOp) InPlaceForTest() *IndexOp {
	x.inPlace = true
	return x
}

// LateForTest marks the op as one whose head write was sent long ago.
func (x *IndexOp) LateForTest() *IndexOp {
	x.headSent = time.Now().Add(-time.Hour)
	return x
}

// HoldHandingForTest holds up the completions of key's entry, which has an order,
// on their way to librados, as one that librados is slow to take does, until
// release is called.
func (s *Store) HoldHandingForTest(rec *op.BucketRecord, key meta.ObjKey) (release func()) {
	m, k := s.w.completions, s.newIndexOp(rec, key, "").entryKey()
	m.mu.Lock()
	e := m.orders[k]
	m.mu.Unlock()
	e.handing <- struct{}{}
	return sync.OnceFunc(func() { <-e.handing })
}
