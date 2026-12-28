package driver

import (
	"context"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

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

// CancelAsRadosgwForTest cancels the op as radosgw does, at -1:0 whatever the
// entry's version is.
func (x *IndexOp) CancelAsRadosgwForTest(ctx context.Context) error {
	return x.guardedWrite(ctx, func(w *radosclient.WriteOp) { rgw.BucketCompleteOp(w, x.cancellation(), x.s.release) })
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
