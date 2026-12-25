package driver

import (
	"context"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// OLHLink is olhLink for the external specs.
type OLHLink = olhLink

// OLHRelinkForTest is the guard of a link that lists a version again over head.
func OLHRelinkForTest(head *op.ObjectState) *olhRelink {
	return &olhRelink{head: head, pendingOK: true}
}

// ErrRelinkMoved is errRelinkMoved for the external specs.
var ErrRelinkMoved = errRelinkMoved

// OLHPass is olhPass for the external specs.
type OLHPass = olhPass

// OLHUnlink is olhUnlink for the external specs.
type OLHUnlink = olhUnlink

// SetOLHForTest is setOLH for the external specs.
func (s *Store) SetOLHForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p OLHLink) error {
	return s.setOLH(ctx, rec, key, p)
}

// UnlinkObjInstanceForTest is unlinkObjInstance for the external specs.
func (s *Store) UnlinkObjInstanceForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, p OLHUnlink) error {
	return s.unlinkObjInstance(ctx, rec, key, p)
}

// UpdateOLHForTest is updateOLH for the external specs.
func (s *Store) UpdateOLHForTest(ctx context.Context, rec *op.BucketRecord, head *op.ObjectState) error {
	return s.updateOLH(ctx, rec, head)
}

// ReplayOLHForTest is replayOLH for a writer of opTag whose own removals
// must find expectTag, for the external specs.
func (s *Store) ReplayOLHForTest(ctx context.Context, rec *op.BucketRecord, head *op.ObjectState, opTag string, expectTag []byte) (refused, err error) {
	return s.replayOLH(ctx, s.newOLHIndex(rec, head.Key), head, &olhReplay{opTag: opTag, expectTag: expectTag})
}

// ReadOLHHeadForTest is readOLHHead for the external specs.
func (s *Store) ReadOLHHeadForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	return s.readOLHHead(ctx, rec, key)
}

// RemoveInstance is removeInstance, keeping no locked version, for the
// external specs.
func (b *OLHIndex) RemoveInstance(ctx context.Context, key meta.ObjKey, expectTag []byte) error {
	return b.removeInstance(ctx, key, expectTag, false)
}

// RemoveInstanceKeepingLocked is removeInstance with keepLocked, as a
// replay removes another writer's version, for the external specs.
func (b *OLHIndex) RemoveInstanceKeepingLocked(ctx context.Context, key meta.ObjKey) error {
	return b.removeInstance(ctx, key, nil, true)
}

// RemoveFailedVersionForTest is removeFailedVersion for the external specs.
func (s *Store) RemoveFailedVersionForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, cause error) {
	s.removeFailedVersion(ctx, rec, key, cause)
}

// NewOLHTailErrorForTest is an olhTailError naming t and wrapping err, for
// the external specs.
func NewOLHTailErrorForTest(t OLHTail, err error) error {
	return &olhTailError{tail: olhLogTail{last: t.Last, clear: t.Clear, keep: t.Keep, keepHead: t.KeepHead, opTag: t.OpTag}, err: err}
}

// SplitOLHTailForTest is splitOLHTail for the external specs: the tail err
// names, whether it names one, and the rest.
func SplitOLHTailForTest(err error) (OLHTail, bool, error) {
	tail, rest := splitOLHTail(err)
	if tail == nil {
		return OLHTail{}, false, rest
	}
	return OLHTail{Last: tail.tail.last, Clear: tail.tail.clear, Keep: tail.tail.keep, KeepHead: tail.tail.keepHead, OpTag: tail.tail.opTag}, true, rest
}

// OLHAttempts, OLHReplayRetries, OLHCondBackoffs and OLHCondListPage are
// olhAttempts, olhReplayRetries, olhCondBackoffs and olhCondListPage for the
// external specs.
const (
	OLHAttempts      = olhAttempts
	OLHReplayRetries = olhReplayRetries
	OLHCondBackoffs  = olhCondBackoffs
	OLHCondListPage  = olhCondListPage
)

// OLHCondBackoffForTest is olhCondBackoff for the external specs.
func OLHCondBackoffForTest(n int) time.Duration { return olhCondBackoff(n) }

// OLHCondStaleForTest is olhCondStale for the external specs.
func OLHCondStaleForTest() time.Duration { return olhCondStale() }

// SetCondSleepForTest makes sleep how s's conditional links wait out a
// backoff.
func SetCondSleepForTest(s *Store, sleep func(ctx context.Context, d time.Duration) error) {
	s.condSleep = sleep
}

// RelistCap is relistCap for the external specs.
const RelistCap = relistCap

// ErrRelistCap is errRelistCap for the external specs.
var ErrRelistCap = errRelistCap

// SetRelistCapForTest caps the retries of s's relists at d in place of
// relistCap.
func SetRelistCapForTest(s *Store, d time.Duration) { s.relistTimeout = d }

// ReshardWait is reshardWait for the external specs.
const ReshardWait = reshardWait

// RelistBackstop is relistBackstop for the external specs.
const RelistBackstop = relistBackstop

// ErrRelistBackstop is errRelistBackstop for the external specs.
var ErrRelistBackstop = errRelistBackstop

// SetRelistBackstopForTest bounds each of s's relists at d in place of
// relistBackstop.
func SetRelistBackstopForTest(s *Store, d time.Duration) { s.relistBackstopTimeout = d }

// PairContextForTest is pairContext for the external specs.
func PairContextForTest(ctx context.Context) (context.Context, context.CancelFunc) {
	return pairContext(ctx)
}

// RelistHeldForTest is the look a relist of key takes, before its link, for a
// newer version held out of the listing (heldNewer).
func (s *Store) RelistHeldForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	en, err := s.getInstanceEntry(ctx, rec, key)
	if err != nil {
		return err
	}
	_, _, err = s.heldNewer(ctx, s.newOLHIndex(rec, key), rec, en)
	return err
}

// SetVersionInstancesPageForTest sets the page of instance entries
// versionInstances reads, so that a spec reaches the pages past the first with
// a handful of versions, and returns the page it replaced. The specs that set
// it are serial, as every spec of the driver suite is.
func SetVersionInstancesPageForTest(n uint32) (restore uint32) {
	restore, versionInstancesPage = versionInstancesPage, n
	return restore
}

// DropOLHPendingForTest takes every pending attr off the OLH head of key's
// name, as they expire.
func (s *Store) DropOLHPendingForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	head, err := s.readOLHHead(ctx, rec, olhHeadKey(key))
	if err != nil {
		return err
	}
	_, names := s.checkPendingOLHEntries(ctx, head)
	return s.removeOLHPendingEntries(ctx, head, names)
}

// OLHEntryForTest is the index's OLH entry of key's name, over its OLH head.
func (s *Store) OLHEntryForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (rgw.OLHEntry, error) {
	head, err := s.readOLHHead(ctx, rec, olhHeadKey(key))
	if err != nil {
		return rgw.OLHEntry{}, err
	}
	return s.newOLHIndex(rec, key).getOLH(ctx, head)
}
