package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A version another gateway stored at an instance that names no version
// (meta.AliasedInstance) is served to no request, and it is still one of its
// key's versions: a write's or a delete's condition is judged on it while it
// is current, and it may name the parts of an upload of the key. headRef's
// refusal, answered there, would fail a request that never named the version,
// so the two kinds of check read it as below, each no further than it needs
// (docs/differences.md, "A version id holding an underscore names no
// version").

// aliasedRead reads the version current on a key whose instance names no
// version, for a check that must see it (currentVia).
type aliasedRead func(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error)

// currentVia is objectState of key's name without an instance, reading a
// current version whose instance names no version through aliased, where
// objectState answers headRef's refusal of it.
func (s *Store) currentVia(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, aliased aliasedRead) (*op.ObjectState, error) {
	st, err := s.headState(ctx, rec, olhHeadKey(key), false)
	if err != nil {
		return nil, err
	}
	if _, olh := st.Attrs[meta.AttrOLHVer]; olh {
		return s.followHead(ctx, rec, st, false, aliased)
	}
	return st, nil
}

// aliasedEntry is the state of key's version, whose instance names no
// version, as a condition compares it: its existence, ETag, size and mtime,
// from its instance entry on the shard of key's name. The entry is key's own,
// where the head the instance spells may hold another key's version, whose
// ETag a condition would otherwise disclose to a requester authorized on key.
// radosgw reads that head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6624-L6644 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7238-L7258 at v20.2.4),
// whose write gave the entry the same values.
func (s *Store) aliasedEntry(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	st := &op.ObjectState{Bucket: rec, Key: key}
	en, err := s.getInstanceEntry(ctx, rec, key)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return st, nil
	case err != nil:
		return nil, op.FromRADOS(fmt.Errorf("reading the index entry of %s: %w", versionName(rec, key), err), op.ScopeObject)
	case !en.Exists || en.Flags&rgw.FlagDeleteMarker != 0:
		return st, nil
	}
	st.Exists, st.Size, st.Mtime, st.ETag = true, en.Meta.Size, en.Meta.Mtime, en.Meta.ETag
	st.Attrs = map[string][]byte{}
	if en.Meta.ETag != "" {
		st.Attrs[meta.AttrETag] = []byte(en.Meta.ETag)
	}
	return st, nil
}

// uploadHead is the head of key's version read without following the OLH, as
// a check for an upload's parts reads it (uploadVersion): readOLHHead, but
// past headRef's refusal for an instance that names no version, through
// purgeRef. A completion naming such an instance on a bucket whose versioning
// is not enabled writes a head that names its upload's parts, and radosgw
// leaves the upload's meta object when its removal fails
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6501-L6513 at v19.2.7),
// so a check that passed the version over would have an abort send a stored
// object's data to the GC. The head may hold another key's version, so a
// caller uses what it reads only once its manifest names the upload's own
// objects (namesUploadObjects), and writes nothing to it.
func (s *Store) uploadHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	if !meta.AliasedInstance(key.Instance) {
		return s.readOLHHead(ctx, rec, key)
	}
	slog.DebugContext(ctx, "reading a version whose id holds an underscore to learn whether it names an upload's parts",
		slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.String("instance", key.Instance))
	return s.statHeadVia(ctx, s.purgeRef, rec, key, false)
}
