package driver

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// LinkTransitionForTest is linkTransition, the link of a version a lifecycle
// transition rewrote under write tag tag, having read its epoch under OLH tag
// olhTag, for the external specs.
func (s *Store) LinkTransitionForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, tag string, olhTag []byte, p OLHLink) error {
	return s.linkTransition(ctx, rec, key, tag, olhTag, p)
}

// KeepCurrentForTest is a lifecycle pass's keepCurrent of key's version, on a
// bucket ever versioned, for the external specs.
func (s *Store) KeepCurrentForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	return (&lcBucket{p: newLCPass(s), versioned: true}).keepCurrent(ctx, rec, key)
}

// FenceHeadForTest is fenceHead of key's head as it reads it, the fence a
// reader gives the remover of key's version before it cancels its DEL, for the
// external specs.
func (s *Store) FenceHeadForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (bool, error) {
	st, err := s.readOLHHead(ctx, rec, key)
	if err != nil {
		return false, err
	}
	_, gone, _, err := s.fenceHead(ctx, rec, key, st)
	return gone, err
}

// WriteRecordForTest sets key's record to one naming removals, by the tag
// each is keyed under, written now under olhTag, as a replay or a linker of
// an earlier generation left it.
func (s *Store) WriteRecordForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, olhTag []byte, removals map[string]string) error {
	n := unlistedNote{Time: s.now(), OLHTag: olhTag, Removals: map[string]removalState{}}
	for tag, st := range removals {
		n.Removals[tag] = removalState(st)
	}
	v, err := json.Marshal(n)
	if err != nil {
		return err
	}
	return s.WriteUnlistedRecordForTest(ctx, rec, key, v)
}

// UnlistedOLHTagForTest is the OLH tag key's record holds, and whether the
// record exists and parses.
func (s *Store) UnlistedOLHTagForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) ([]byte, bool) {
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return nil, false
	}
	cur, err := readRecords(ctx, pool, unlistedOID(&rec.Info), []string{unlistedKey(key)})
	if err != nil {
		return nil, false
	}
	n, ok := parseUnlistedNote(cur[unlistedKey(key)])
	return n.OLHTag, ok
}

// ReadRecordsForTest is the read of key's name's records that a relist looks for
// newer versions in, for the external specs.
func (s *Store) ReadRecordsForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) error {
	_, err := s.recordedInstances(ctx, rec, key)
	return err
}

// TransitionVersionForTest is a lifecycle transition of key's version into
// class, from the read it is decided on to keepCurrent, on a bucket ever
// versioned, for the external specs.
func (s *Store) TransitionVersionForTest(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, class string) error {
	st, err := s.StatObject(ctx, rec, key)
	if err != nil {
		return err
	}
	if !st.Exists {
		return op.ErrNoSuchKey
	}
	en, err := s.getInstanceEntry(ctx, rec, key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return op.ErrNoSuchKey
	case err != nil:
		return err
	}
	b := &lcBucket{p: newLCPass(s), versioned: true}
	epoch, olh, err := b.transitionEpoch(ctx, rec, key, st, &op.ObjectEntry{VersionedEpoch: en.VersionedEpoch})
	if err != nil {
		return err
	}
	var tag []byte
	if olh != nil {
		tag = []byte(olh.Tag)
	}
	attrs, err := transitionAttrs(st)
	if err != nil {
		return err
	}
	if _, err = s.copyData(ctx, st, rec, key, class, attrs, st.Mtime, epoch, tag, true, nil, op.DestConditions{}); err != nil {
		return err
	}
	return b.keepCurrent(ctx, rec, key)
}
