package driver

import (
	"context"
	"errors"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// ErrRemovalRefused is errRemovalRefused for the external specs.
var ErrRemovalRefused = errRemovalRefused

// ErrRemovalLocked is errRemovalLocked for the external specs.
var ErrRemovalLocked = errRemovalLocked

// ErrRemovalRelisted is errRemovalRelisted for the external specs.
var ErrRemovalRelisted = errRemovalRelisted

// ErrTransitionGaveWay is errTransitionGaveWay for the external specs.
var ErrTransitionGaveWay = errTransitionGaveWay

// ErrOLHEntryBehind is errOLHEntryBehind for the external specs.
var ErrOLHEntryBehind = errOLHEntryBehind

// OLHCondGuard is olhCondGuard with its fields exported for the specs.
type OLHCondGuard struct {
	Info      []byte
	NoPending bool
	Ver       []byte
	CheckVer  bool
}

// OLHInitModificationForTest is olhInitModification with no expected write
// tag for the external specs.
func (s *Store) OLHInitModificationForTest(ctx context.Context, head *op.ObjectState, cond *OLHCondGuard) (opTag string, ver []byte, err error) {
	return s.OLHInitModificationExpectingForTest(ctx, head, cond, nil)
}

// OLHInitModificationExpectingForTest is olhInitModification for the
// external specs.
func (s *Store) OLHInitModificationExpectingForTest(ctx context.Context, head *op.ObjectState, cond *OLHCondGuard, expectTag []byte) (opTag string, ver []byte, err error) {
	var g *olhCondGuard
	if cond != nil {
		g = &olhCondGuard{info: cond.Info, noPending: cond.NoPending, ver: cond.Ver, checkVer: cond.CheckVer}
	}
	return s.olhInitModification(ctx, head, g, expectTag, "")
}

// OLHCancelModificationForTest is olhCancelModification for the external
// specs.
func (s *Store) OLHCancelModificationForTest(ctx context.Context, head *op.ObjectState, opTag string) {
	s.olhCancelModification(ctx, s.newOLHIndex(head.Bucket, head.Key), head, opTag)
}

// CheckPendingOLHEntriesForTest is checkPendingOLHEntries for the external
// specs.
func (s *Store) CheckPendingOLHEntriesForTest(ctx context.Context, head *op.ObjectState) (expired, pending []string) {
	return s.checkPendingOLHEntries(ctx, head)
}

// RemoveOLHPendingEntriesForTest is removeOLHPendingEntries for the external
// specs.
func (s *Store) RemoveOLHPendingEntriesForTest(ctx context.Context, head *op.ObjectState, names []string) error {
	return s.removeOLHPendingEntries(ctx, head, names)
}

// FollowOLHForTest is followOLH for the external specs.
func (s *Store) FollowOLHForTest(ctx context.Context, head *op.ObjectState, update func(context.Context, *op.ObjectState) error) (meta.ObjKey, bool, error) {
	return s.followOLH(ctx, head, update)
}

// ApplyOLHLogForTest is applyOLHLog over idx for the external specs, of a
// page no later page of whose replay links a version's data.
func (s *Store) ApplyOLHLogForTest(ctx context.Context, idx *OLHIndex, head *op.ObjectState, log map[uint64][]rgw.OLHLogEntry, opTag string, expectTag []byte) (uint64, error) {
	last, _, err := s.applyOLHLog(ctx, idx, head, log, opTag, expectTag, nil)
	return last, err
}

// ApplyOLHLogRefusedForTest is ApplyOLHLogForTest, returning as well the
// versions whose removal, the writer's own, expectTag refused.
func (s *Store) ApplyOLHLogRefusedForTest(ctx context.Context, idx *OLHIndex, head *op.ObjectState, log map[uint64][]rgw.OLHLogEntry, opTag string, expectTag []byte) (uint64, []meta.ObjKey, error) {
	return s.applyOLHLog(ctx, idx, head, log, opTag, expectTag, nil)
}

// OLHTail is olhLogTail with its fields exported for the specs.
type OLHTail struct {
	Last     uint64
	Clear    bool
	Keep     bool
	KeepHead bool
	HeldNull bool
	OpTag    string
}

// UnfinishedOLHTail is the tail an unfinished replay's error names, and
// whether it names one.
func UnfinishedOLHTail(err error) (OLHTail, bool) {
	var te *olhTailError
	if !errors.As(err, &te) {
		return OLHTail{}, false
	}
	t := te.tail
	return OLHTail{Last: t.last, Clear: t.clear, Keep: t.keep, KeepHead: t.keepHead, HeldNull: t.heldNull, OpTag: t.opTag}, true
}

// ErrRefusalUnsettled is errRefusalUnsettled for the external specs.
var ErrRefusalUnsettled = errRefusalUnsettled

// FinishOLHLogForTest is finishOLHLog over idx for the external specs.
func (s *Store) FinishOLHLogForTest(ctx context.Context, idx *OLHIndex, head *op.ObjectState, t OLHTail) error {
	return s.finishOLHLog(ctx, idx, head, olhLogTail{last: t.Last, clear: t.Clear, keep: t.Keep, keepHead: t.KeepHead, heldNull: t.HeldNull, opTag: t.OpTag})
}

// ClearOLHHeadForTest is clearOLHHead over idx for the external specs.
func (s *Store) ClearOLHHeadForTest(ctx context.Context, idx *OLHIndex, head *op.ObjectState, ver uint64) error {
	return s.clearOLHHead(ctx, idx, head, ver, false)
}

// RepairOLHForTest is repairOLH over idx for the external specs.
func (s *Store) RepairOLHForTest(ctx context.Context, idx *OLHIndex, head *op.ObjectState) error {
	_, err := s.repairOLH(ctx, idx, head, "")
	return err
}
