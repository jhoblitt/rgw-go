package driver

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// OLHIndexCall is one call a FakeOLHIndex took: the method's name and the
// arguments it was given. Writes counts the writes to the OLH head the
// spec's WritesBefore had seen when the call came, so a spec can tell
// whether a call came before or after a head op.
type OLHIndexCall struct {
	Method     string
	Head       *op.ObjectState
	Marker     uint64
	Ver        uint64
	Key        meta.ObjKey
	ExpectTag  []byte
	KeepLocked bool
	Writes     int
}

// FakeOLHIndex is an olhIndex for the specs, which records each call and
// answers from its fields. olhIndex's methods are unexported, so no
// generated fake can implement it from another package.
type FakeOLHIndex struct {
	Calls []OLHIndexCall
	// WritesBefore, when set, counts the writes to the OLH head so far.
	WritesBefore func() int
	// During, when set, runs as each call is taken, before it answers, so a
	// spec can act as another writer between the replay's steps.
	During func(method string)

	// Log is the pending log readLog answers. A trimLog that succeeds drops
	// every epoch of it at or below its ver, as the class's trim does.
	Log      rgw.ReadOLHLogRet
	LogErr   error
	TrimErr  error
	ClearErr error
	// RemoveErr answers removeInstance by the instance it names.
	RemoveErr map[string]error
	OLH       rgw.OLHEntry
	OLHErr    error
	// NullData and NullDataErr answer nullDataStored.
	NullData    bool
	NullDataErr error
	// Unlisted collects the versions recordUnlisted took, UnlistedRemovals
	// the removal each was recorded with, as "op tag=state", and RecordErr
	// answers it.
	Unlisted         []meta.ObjKey
	UnlistedRemovals []string
	RecordErr        error
	// Pruned collects the keys of each pruneUnlisted call, and PrunedDetached
	// whether its context was one no cancellation reaches.
	Pruned         [][]meta.ObjKey
	PrunedDetached []bool
}

var _ olhIndex = (*FakeOLHIndex)(nil)

// ErrRemovalRefused is errRemovalRefused for the external specs.
var ErrRemovalRefused = errRemovalRefused

// ErrRemovalLocked is errRemovalLocked for the external specs.
var ErrRemovalLocked = errRemovalLocked

// ErrRemovalRelisted is errRemovalRelisted for the external specs.
var ErrRemovalRelisted = errRemovalRelisted

// ErrTransitionGaveWay is errTransitionGaveWay for the external specs.
var ErrTransitionGaveWay = errTransitionGaveWay

func (f *FakeOLHIndex) record(c OLHIndexCall) {
	if f.WritesBefore != nil {
		c.Writes = f.WritesBefore()
	}
	f.Calls = append(f.Calls, c)
	if f.During != nil {
		f.During(c.Method)
	}
}

// Methods is the name of each call, in call order.
func (f *FakeOLHIndex) Methods() []string {
	out := make([]string, 0, len(f.Calls))
	for _, c := range f.Calls {
		out = append(out, c.Method)
	}
	return out
}

func (f *FakeOLHIndex) readLog(_ context.Context, head *op.ObjectState, marker uint64) (rgw.ReadOLHLogRet, error) {
	f.record(OLHIndexCall{Method: "readLog", Head: head, Marker: marker})
	return f.Log, f.LogErr
}

func (f *FakeOLHIndex) trimLog(_ context.Context, head *op.ObjectState, ver uint64) error {
	f.record(OLHIndexCall{Method: "trimLog", Head: head, Ver: ver})
	if f.TrimErr != nil {
		return f.TrimErr
	}
	maps.DeleteFunc(f.Log.Log, func(epoch uint64, _ []rgw.OLHLogEntry) bool { return epoch <= ver })
	return nil
}

func (f *FakeOLHIndex) clear(_ context.Context, head *op.ObjectState) error {
	f.record(OLHIndexCall{Method: "clear", Head: head})
	return f.ClearErr
}

func (f *FakeOLHIndex) removeInstance(_ context.Context, key meta.ObjKey, expectTag []byte, keepLocked bool) error {
	f.record(OLHIndexCall{Method: "removeInstance", Key: key, ExpectTag: slices.Clone(expectTag), KeepLocked: keepLocked})
	return f.RemoveErr[key.Instance]
}

func (f *FakeOLHIndex) getOLH(_ context.Context, head *op.ObjectState) (rgw.OLHEntry, error) {
	f.record(OLHIndexCall{Method: "getOLH", Head: head})
	return f.OLH, f.OLHErr
}

func (f *FakeOLHIndex) nullDataStored(_ context.Context, head *op.ObjectState) (bool, error) {
	f.record(OLHIndexCall{Method: "nullDataStored", Head: head})
	return f.NullData, f.NullDataErr
}

func (f *FakeOLHIndex) recordUnlisted(_ context.Context, head *op.ObjectState, vs []unlistedVersion) error {
	f.record(OLHIndexCall{Method: "recordUnlisted", Head: head})
	if f.RecordErr != nil {
		return f.RecordErr
	}
	for _, u := range vs {
		f.Unlisted = append(f.Unlisted, u.key)
		f.UnlistedRemovals = append(f.UnlistedRemovals, u.opTag+"="+string(u.state))
	}
	return nil
}

func (f *FakeOLHIndex) pruneUnlisted(ctx context.Context, keys []meta.ObjKey) {
	f.Pruned = append(f.Pruned, slices.Clone(keys))
	f.PrunedDetached = append(f.PrunedDetached, ctx.Done() == nil)
	f.record(OLHIndexCall{Method: "pruneUnlisted"})
}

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
func (s *Store) ApplyOLHLogForTest(ctx context.Context, idx *FakeOLHIndex, head *op.ObjectState, log map[uint64][]rgw.OLHLogEntry, opTag string, expectTag []byte) (uint64, error) {
	last, _, err := s.applyOLHLog(ctx, idx, head, log, opTag, expectTag, nil)
	return last, err
}

// ApplyOLHLogRefusedForTest is ApplyOLHLogForTest, returning as well the
// versions whose removal, the writer's own, expectTag refused.
func (s *Store) ApplyOLHLogRefusedForTest(ctx context.Context, idx *FakeOLHIndex, head *op.ObjectState, log map[uint64][]rgw.OLHLogEntry, opTag string, expectTag []byte) (uint64, []meta.ObjKey, error) {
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
func (s *Store) FinishOLHLogForTest(ctx context.Context, idx *FakeOLHIndex, head *op.ObjectState, t OLHTail) error {
	return s.finishOLHLog(ctx, idx, head, olhLogTail{last: t.Last, clear: t.Clear, keep: t.Keep, keepHead: t.KeepHead, heldNull: t.HeldNull, opTag: t.OpTag})
}

// ClearOLHHeadForTest is clearOLHHead over idx for the external specs.
func (s *Store) ClearOLHHeadForTest(ctx context.Context, idx *FakeOLHIndex, head *op.ObjectState, ver uint64) error {
	return s.clearOLHHead(ctx, idx, head, ver, false)
}

// RepairOLHForTest is repairOLH over idx for the external specs.
func (s *Store) RepairOLHForTest(ctx context.Context, idx *FakeOLHIndex, head *op.ObjectState) error {
	_, err := s.repairOLH(ctx, idx, head, "")
	return err
}
