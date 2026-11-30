package driver

// V22 adversarial harness export: a lifecycle transition of one version, as
// lcBucket.transition runs it from its epoch read on, without the listing,
// the decision or the notification. Copied beside the driver's specs by
// hack/olhsched/run.sh, which its README documents.

import (
	"context"
	"errors"
	"fmt"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// ErrV22KeepCurrent marks a transition whose link landed and whose
// keepCurrent answered an error.
var ErrV22KeepCurrent = errors.New("v22adv: keepCurrent")

// V22TransitionForTest transitions key's version in place, into its own
// class: the head as read, the epoch transitionEpoch picks, the raw copy and
// its link, then keepCurrent. It answers the copy's error, or keepCurrent's
// wrapped in ErrV22KeepCurrent.
func (s *Store) V22TransitionForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	st, err := s.StatObject(ctx, rec, key)
	if err != nil {
		return err
	}
	if !st.Exists {
		return op.ErrNoSuchKey
	}
	en, err := s.getInstanceEntry(ctx, rec, key)
	if err != nil {
		if errors.Is(err, radosclient.ErrNotFound) {
			return op.ErrNoSuchKey
		}
		return err
	}
	// The epoch and the OLH tag the raw copy's head write compares, as
	// transitionEpoch picks them.
	epoch := en.VersionedEpoch
	var olhTag []byte
	olh, oerr := s.newOLHIndex(rec, key).getOLH(ctx, st)
	if oerr == nil {
		olhTag = []byte(olh.Tag)
		if olhNames(olh, key) {
			epoch = olh.Epoch
		}
	}
	wattrs, err := transitionAttrs(st)
	if err != nil {
		return err
	}
	if _, err := s.copyData(ctx, st, rec, key, meta.StorageClassStandard, wattrs, st.Mtime, epoch, olhTag, true); err != nil {
		return err
	}
	b := &lcBucket{p: newLCPass(s), versioned: true}
	if kerr := b.keepCurrent(ctx, rec, key); kerr != nil {
		return fmt.Errorf("%w: %w", ErrV22KeepCurrent, kerr)
	}
	return nil
}
