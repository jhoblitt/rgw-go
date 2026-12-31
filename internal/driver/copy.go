package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"math"
	"strings"
	"sync"
	"time"

	"golang.org/x/sync/semaphore"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
)

// A copy is RGWRados::copy_obj's local branch (driver/rados/rgw_rados.cc
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4667-L5031 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L4916-L5291 at v20.2.4)
// with copy_obj_data
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5034-L5115,
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5294-L5386).

var (
	// errCopyStreamDone ends a copy's source read once the destination
	// stops taking its bytes.
	errCopyStreamDone = errors.New("driver: copy destination stopped reading")
	// errStopRefs ends the walk of a copy's tails once a reference failed.
	errStopRefs = errors.New("driver: a tail reference failed")
)

// CopyObject implements op.ObjectStore. A source with tails in the
// destination's tail placement and pool shares them: every tail gets a
// refcount reference under the copy's tag, the head's own bytes are copied,
// and a new head names the source's tails; a copy onto itself rewrites the
// head alone and keeps its tails. Anything else streams the source into a new
// object (copyData)
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4847-L4879).
// Either way a copy onto itself (ontoItself) lands only on the head src was
// read from: a write since fails it with ConcurrentModification, a removal
// with NoSuchKey, each an op.ErrCopySourceChanged, on which the op reads the
// source and copies again.
// src is the state the op read with PrefetchObject, as radosgw's object
// context holds it from read_obj_policy, so the head's bytes come from its
// Head without a second read: a named version, or the version current on
// the source key's OLH, whose key it carries. The copy reads src.Head until
// it returns, a head write that outlives the client's context included, so
// the caller releases src (op.ObjectState.ReleaseHead) only after CopyObject
// has returned.
//
// The destination's head write is radosgw's with the epoch RGWCopyObj
// passes, 0 for every S3 request
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L5672 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L6243 at v20.2.4),
// which copy_obj sets on its write
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5010 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5238 at v20.2.4)
// and copy_obj_data on its processor, so the copy is a versioned write
// wherever a PUT would be one, at dstKey's instance (put_versioned.go).
//
// A copy that fails after taking references drops them again, as done_ret
// does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4990-L5031),
// except where its head write timed out and may yet land on the shared
// tails, or landed, and it also drops them when its head write loses a race,
// which radosgw answers as success without dropping them (docs/differences.md,
// "Object write differences").
//
// With conditions on the destination (op.CopyParams.Dest) a copy that another
// writer came before is judged on the version current since
// (DestConditions.Lost), where a PutObject answers as radosgw does.
func (s *Store) CopyObject(ctx context.Context, src *op.ObjectState, dst *op.BucketRecord, dstKey meta.ObjKey, p op.CopyParams) (*op.PutResult, error) {
	res, err := s.copyObject(ctx, src, dst, dstKey, p)
	if !p.Dest.Set() || !errors.Is(err, errDestChanged) && !errors.Is(err, errCondVoid) {
		return res, err
	}
	cur, rerr := s.StatObject(ctx, dst, olhHeadKey(dstKey))
	if rerr != nil {
		return nil, fmt.Errorf("%w: %v; reading what is there since: %v", op.ErrConditionalRequestConflict, err, rerr) //nolint:errorlint // neither may answer for the copy
	}
	return nil, fmt.Errorf("%w: %v", p.Dest.Lost(cur), err) //nolint:errorlint // the answer is Lost's
}

// copyObject is CopyObject but for the answer to a condition on the
// destination that another writer came before.
func (s *Store) copyObject(ctx context.Context, src *op.ObjectState, dst *op.BucketRecord, dstKey meta.ObjKey, p op.CopyParams) (*op.PutResult, error) {
	if !src.Exists {
		return nil, fmt.Errorf("copy source %s: %w", objName(src), op.ErrNoSuchKey)
	}
	attrs, err := s.copyAttrs(src, p.Attrs, p.ReplaceAttrs, p.ReplaceTags)
	if err != nil {
		return nil, err
	}
	// get_max_chunk_size of the destination bucket's head pool
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4814-L4818).
	headPool, _, err := s.dataPoolHandle(ctx, dst.Info.PlacementRule, dst.Info.Bucket)
	if err != nil {
		return nil, err
	}
	align, err := s.poolAlignment(ctx, headPool)
	if err != nil {
		return nil, err
	}
	maxChunk := alignedSize(s.w.opts.chunkSize, align)
	m := src.Manifest
	srcRule := src.Bucket.Info.PlacementRule
	if m != nil && m.TailPlacement.PlacementRule != (meta.PlacementRule{}) {
		srcRule = m.TailPlacement.PlacementRule
	}
	srcPool, ok := s.dataPool(srcRule, src.Bucket.Info.Bucket)
	if !ok {
		return nil, fmt.Errorf("%w: no data pool for placement %q of copy source %s", op.ErrUnknown, srcRule, objName(src))
	}
	// s->dest_placement: the request's storage class on the bucket's
	// placement
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L577-L578).
	destRule := meta.PlacementRule{StorageClass: p.StorageClass}.InheritFrom(dst.Info.PlacementRule)
	dstPool, ok := s.dataPool(destRule, dst.Info.Bucket)
	if !ok {
		return nil, fmt.Errorf("%w: no data pool for placement %q of bucket %s", op.ErrUnknown, destRule, dst.Info.Bucket.Name)
	}
	// "refcounting tail wouldn't work here, just copy the data": a source
	// without a manifest or tails, one whose tails lie under another rule or
	// in another pool, or one whose head holds more than a chunk
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4847-L4866).
	// The rules are compared as rgw_placement_rule's == does (PlacementRule.Equal).
	// A manifest stores its tail rule through to_str, which leaves out a
	// STANDARD class
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_placement_types.h#L102-L107 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_placement_types.h#L102-L107 at v20.2.4),
	// so a source in STANDARD names none, where destRule has the request's
	// class as sent.
	copyData := m == nil || !srcRule.Equal(destRule) || srcPool != dstPool
	copyFirst := false
	if m != nil {
		switch {
		case !m.HasTail():
			copyData = true
		case m.HeadSize > maxChunk:
			copyData = true
		case m.HeadSize > 0:
			copyFirst = true
		}
	}
	// A temporary restore leaves the cloud's tier in the manifest, which the
	// copy of the data goes without
	// (https://github.com/ceph/ceph/blob/b5895e1efe61891197c423ef212f7ae2e0c9b79b/src/rgw/driver/rados/rgw_rados.cc#L5457-L5461).
	copyData = copyData || m.InS3Tier()
	// A copy that shares the tails of an object a radosgw appends to has that
	// object's prefix, under which an append to either writes; tails without a
	// tag have no owner to name to the refcount class
	// (https://github.com/ceph/ceph/blob/02a60f496743753f6b863fbfe34682f80eec399c/src/rgw/driver/rados/rgw_rados.cc#L5426-L5430).
	_, appendable := src.Attrs[meta.AttrAppendPartNum]
	itself := ontoItself(src, dst, dstKey)
	copyData = copyData || !itself && (appendable || len(src.Attrs[meta.AttrTailTag]) == 0)
	if copyData {
		delete(attrs, meta.AttrTailTag)
		delete(attrs, meta.AttrAppendPartNum)
		return s.copyData(ctx, src, dst, dstKey, p.StorageClass, attrs, p.Mtime, 0, nil, false, p.Overwrite, p.Dest)
	}
	if appendable {
		// The copy keeps the manifest that the next append goes on from, which
		// radosgw's copy with REPLACE leaves without its attr.
		attrs[meta.AttrAppendPartNum] = src.Attrs[meta.AttrAppendPartNum]
	}
	tag := p.Tag
	if tag == "" {
		tag = s.w.randTag()
	}
	return s.shareTails(ctx, src, dst, dstKey, attrs, tag, p.Mtime, copyFirst, p.Overwrite, p.Dest)
}

// copyAttrs is copy_obj's attr rewrite
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4755-L4794;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5010-L5049,
// with set_copy_attrs at
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3673-L3700
// and v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3858-L3885):
// the source's attrs with the request's ACL, without delete_at, the
// object-lock attrs other than the request's, the OLH attrs, the storage
// class and the replication attrs; then the
// source's attrs whole for COPY, or the request's with the source's etag and
// tail tag where it has none for REPLACE; then without idtag, pg_ver and
// source_zone, and with the source's compression info.
//
// The tags attr is the source's, or the request's when replaceTags,
// x-amz-tagging-directive REPLACE, none where the one taken has none,
// whatever replace says. radosgw reads no tagging directive and takes the
// tags attr with the rest (docs/ceph-upstream-bugs.md, "radosgw's CopyObject
// ignores x-amz-tagging-directive").
//
// The source's OLH attrs, which a null version's source carries as its key's
// OLH head, describe that key's OLH, so every copy drops them, pending
// modifications included; a destination OLH head keeps its own through the
// head write's reset. copy_obj keeps all but the pending ones in a bucket
// whose versioning is enabled, on a version's own head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L4809-L4813 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5022-L5026 at v20.2.4;
// docs/differences.md, "A copy carries none of its source's OLH attrs").
//
// The storage class is dropped on both releases, as v20.2.4 drops it
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5028),
// so the head write labels the copy from its destination placement alone. A
// Squid radosgw keeps it, and its head write overrides it only with a
// non-empty class
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3258-L3262),
// so a copy into a placement's default class keeps its source's label
// (docs/ceph-upstream-bugs.md).
//
// An encrypted source is NotImplemented on both releases. A Squid radosgw
// refuses it
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4755-L4763);
// a Tentacle one decrypts it and encrypts the copy as the request asks
// (v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5793-L5805
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5813-L5819),
// which needs decryption rgw-go does not implement, and copying its
// ciphertext under a head without its crypt attrs would make it unreadable.
// UploadPartCopy decides its source as get_data does
// (UploadPart.refuseEncryptedSource), and CopyPart refuses a
// non-empty mode (op.RefuseEncryptedPartSource).
func (s *Store) copyAttrs(src *op.ObjectState, req map[string][]byte, replace, replaceTags bool) (map[string][]byte, error) {
	if err := op.RefuseEncryptedSource(src); err != nil {
		return nil, err
	}
	srcAttrs := maps.Clone(src.Attrs)
	if srcAttrs == nil {
		srcAttrs = map[string][]byte{}
	}
	srcAttrs[meta.AttrACL] = req[meta.AttrACL]
	delete(srcAttrs, meta.AttrDeleteAt)
	delete(srcAttrs, meta.AttrObjectRetention)
	delete(srcAttrs, meta.AttrObjectLegalHold)
	for _, n := range []string{meta.AttrObjectRetention, meta.AttrObjectLegalHold} {
		if v, ok := req[n]; ok {
			srcAttrs[n] = v
		}
	}
	maps.DeleteFunc(srcAttrs, func(name string, _ []byte) bool { return strings.HasPrefix(name, meta.AttrOLHPrefix) })
	delete(srcAttrs, meta.AttrStorageClass)
	delete(srcAttrs, meta.AttrReplicationTrace)
	delete(srcAttrs, meta.AttrReplicatedAt)
	delete(srcAttrs, meta.AttrReplicationStatus)
	// The copy was never in a cloud, nor was it deduplicated
	// (https://github.com/ceph/ceph/blob/b5895e1efe61891197c423ef212f7ae2e0c9b79b/src/rgw/driver/rados/rgw_rados.cc#L5360-L5367,
	// https://github.com/ceph/ceph/blob/15a0e8f172406eca23100b72f2fc6955c94cd14b/src/rgw/driver/rados/rgw_rados.cc#L5305-L5308).
	for _, n := range []string{
		meta.AttrTransitionTime, meta.AttrCloudTierStorageClass,
		meta.AttrRestoreStatus, meta.AttrRestoreType, meta.AttrRestoreTime, meta.AttrRestoreExpiryDate, meta.AttrRestoreVersionedEpoch,
		meta.AttrSharedManifest, meta.AttrBlake3,
	} {
		delete(srcAttrs, n)
	}
	attrs := srcAttrs
	if replace {
		attrs = maps.Clone(req)
		if attrs == nil {
			attrs = map[string][]byte{}
		}
		if len(attrs[meta.AttrETag]) == 0 {
			attrs[meta.AttrETag] = srcAttrs[meta.AttrETag]
		}
		if tt, ok := srcAttrs[meta.AttrTailTag]; ok && len(attrs[meta.AttrTailTag]) == 0 {
			attrs[meta.AttrTailTag] = tt
		}
	}
	delete(attrs, meta.AttrIDTag)
	delete(attrs, meta.AttrPGVer)
	delete(attrs, meta.AttrSourceZone)
	if c, ok := srcAttrs[meta.AttrCompression]; ok {
		attrs[meta.AttrCompression] = c
	}
	tagsFrom := srcAttrs
	if replaceTags {
		tagsFrom = req
	}
	if t, ok := tagsFrom[tags.Attr]; ok {
		attrs[tags.Attr] = t
	} else {
		delete(attrs, tags.Attr)
	}
	return attrs, nil
}

// shareTails is copy_obj from its refcount loop on
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4881-L4988):
// a reference under tag on every tail stripe of the source, unless the copy
// is onto itself; the head's bytes when the source's head holds data; then
// the head, written under tag with the source's manifest placed at the
// destination. Until the head's bytes are read, the client leaving stops
// the copy, which drops the references it took; from the head write on the
// copy runs to its end whether or not its client stays. radosgw's runs to
// its end from the start (docs/differences.md, "A client that went away gets
// nothing more").
func (s *Store) shareTails(ctx context.Context, src *op.ObjectState, dst *op.BucketRecord, dstKey meta.ObjKey, attrs map[string][]byte, tag string, mtime time.Time, copyFirst bool, overwrite op.OverwriteCheck, dest op.DestConditions) (*op.PutResult, error) {
	itself := ontoItself(src, dst, dstKey)
	// The head's bytes the prefetch lacks are the copy's memory budget hold,
	// its first draw.
	mem := s.mem.newStage()
	defer mem.done()
	if n := src.Manifest.HeadSize; copyFirst && uint64(len(src.Head)) < n {
		if err := mem.hold(ctx, n); err != nil {
			return nil, err
		}
	}
	m := cloneManifest(src.Manifest)
	var refs []objRef
	if !itself {
		delete(attrs, meta.AttrTailTag)
		if m.TailPlacement.Bucket.Name == "" {
			m.TailPlacement.Bucket = src.Bucket.Info.Bucket
		}
		var err error
		if refs, err = s.refTails(ctx, src, copyFirst, tag); err != nil {
			return nil, err
		}
	}
	// The head's read waits for the memory budget's pieces, under the
	// client's context so that a copy whose client left stops waiting.
	data := []byte{}
	if copyFirst {
		var err error
		if data, err = s.headData(ctx, src, mem); err != nil {
			s.unrefTails(refs, tag)
			return nil, sourceRead(itself, err)
		}
	}
	ctx = context.WithoutCancel(ctx)
	setHead(&m, dst.Info.PlacementRule, meta.Obj{Bucket: dst.Info.Bucket, Key: dstKey}, uint64(len(data)))
	accounted := src.Size
	if c := src.Compression; c != nil && c.Type != compression.None {
		accounted = c.OrigSize
	}
	hw := &headWrite{
		rec: dst, key: dstKey, tag: tag, data: data, manifest: &m, attrs: attrs, mtime: mtime,
		create: true, modifyTail: !itself, keepTail: itself, size: src.Size, accountedSize: accounted,
		olhEpoch: new(uint64(0)), overwrite: overwrite,
	}
	hw.onDest(dest)
	if itself {
		// The head keeps src's tails, which hold no reference of the copy's,
		// so it may land only on the head src was read from. radosgw's
		// write_meta guards on the head as it reads it at the write, or
		// creates it when gone, so a PUT or DELETE since the read lets it
		// land src's manifest on tails already queued for the GC
		// (docs/ceph-upstream-bugs.md).
		hw.expect = src
	}
	res, err := s.writeMeta(ctx, hw, s.newIndexOp(dst, dstKey, tag))
	switch {
	case res.written:
		// A versioned head that landed names these tails whatever its
		// completion or its link answered, so their references stay; a
		// removal of the version queues them under tag, which drops them.
		// done_ret drops them after set_olh fails, which lets the tails go
		// with their source (docs/ceph-upstream-bugs.md, "radosgw's
		// versioned copy drops its tail references when its link fails").
	case errors.Is(err, radosclient.ErrTimedOut):
		// The head may yet land and name these tails, so their references
		// stay, as writer.clear_written leaves a PUT's tails
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L395-L401);
		// done_ret drops them, which lets the tails go with their source
		// (docs/ceph-upstream-bugs.md).
	case err != nil, res.canceled:
		// No head names the tails under tag. radosgw keeps the references
		// of a write that lost its race, leaking the tails.
		s.unrefTails(refs, tag)
	}
	if err != nil {
		return nil, err
	}
	return &op.PutResult{
		ETag: rgwBlStr(attrs[meta.AttrETag]), Size: src.Size, Mtime: res.mtime, Epoch: res.epoch,
		Tags: attrs[tags.Attr], OrigSize: src.OrigSize(),
	}, nil
}

// sourceRead is err, the end of a copy's read of its source's data, for a copy
// that is onto itself or not: the refusal of a head replaced since the source
// was read says op.ErrCopySourceChanged for one that is, as the refusal of its
// head write does.
func sourceRead(itself bool, err error) error {
	if itself && errors.Is(err, radosclient.ErrCanceled) {
		return fmt.Errorf("%w: %w", op.ErrCopySourceChanged, err)
	}
	return err
}

// ontoItself reports whether a copy of src to dstKey of dst writes over the
// very version it reads: rgw_obj's ==, which is rgw_bucket's and
// rgw_obj_key's, the latter comparing the name and instance only
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_obj_types.h#L256-L259 at v19.2.6
// and v20.2.4), but for the null version, whose instance is none and which a
// source may name as "null". copy_obj compares the key as the request named it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L4922 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5150 at v20.2.4),
// so it takes a source named "null" for another object, though both are one
// head, and a key without a version for the null version whatever is current.
// src.Key is the version the source's OLH was followed to: a suspended
// bucket's copy of a key onto itself while a version with an instance is
// current writes the null version over that version's tails, which only
// references of its own keep (docs/ceph-upstream-bugs.md, "radosgw's copy onto
// its own key in a suspended bucket shares the current version's tails without
// references").
func ontoItself(src *op.ObjectState, dst *op.BucketRecord, dstKey meta.ObjKey) bool {
	from := src.Key.Instance
	if from == meta.NullInstance {
		from = ""
	}
	return sameBucketID(src.Bucket.Info.Bucket, dst.Info.Bucket) && src.Key.Name == dstKey.Name && from == dstKey.Instance
}

// sameBucketID is rgw_bucket's ==, which compares tenant, name and id only.
func sameBucketID(a, b meta.BucketID) bool {
	return a.Tenant == b.Tenant && a.Name == b.Name && a.ID == b.ID
}

// cloneManifest copies m deeply enough for setHead to change the copy alone.
func cloneManifest(m *meta.Manifest) meta.Manifest {
	c := *m
	c.Rules = maps.Clone(m.Rules)
	c.Objs = maps.Clone(m.Objs)
	return c
}

// headData is copy_first's read of the source head's bytes
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4959-L4965):
// Read::read serves them from the prefetch and reads only what it lacks
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L7283-L7312),
// and they are the stored bytes, compressed where the source is, as are
// the tails the copy shares. The read draws on mem, whose hold covers the
// buffer.
func (s *Store) headData(ctx context.Context, src *op.ObjectState, mem *memStage) ([]byte, error) {
	n := src.Manifest.HeadSize
	if uint64(len(src.Head)) >= n {
		return src.Head[:n], nil
	}
	var buf bytes.Buffer
	buf.Grow(int(n)) //nolint:gosec // at most one chunk
	if err := s.readStored(ctx, src, 0, n, &buf, mem); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// copyLimit is rgw_max_copy_obj_concurrent_io as make_throttle takes it: an
// unsigned window, so a negative value limits nothing. Open uses a zero as
// 1, and so does copyLimit for a Store built without it.
func (s *Store) copyLimit() int64 {
	switch n := s.w.opts.copyConcurrentIO; {
	case n > 0:
		return int64(n)
	case n < 0:
		return math.MaxInt64
	}
	return 1
}

// refTails is copy_obj's refcount loop
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4906-L4952):
// refcount get(tag + NUL, implicit, src's tail tag) on every stripe of src's
// manifest from obj_begin, the first skipped when the head's bytes are copied,
// rgw_max_copy_obj_concurrent_io at a time. Each get runs under the driver's
// lifetime context, so whether it took its reference is known; the client
// leaving stops further gets. On a failure the references taken are dropped
// again and the first error returned.
func (s *Store) refTails(ctx context.Context, src *op.ObjectState, skipFirst bool, tag string) ([]objRef, error) {
	none := func(error) bool { return false }
	refs, err := s.onTails(ctx, src, skipFirst, none, func(ref objRef) error { return s.takeRef(ref, tag+"\x00", rawTag(src, meta.AttrTailTag)) })
	if err != nil {
		s.unrefTails(refs, tag)
		return nil, err
	}
	return refs, nil
}

// takeRef takes the reference tag on ref, beside the implicit one of an object
// without references, whose holder's tail tag is srcTag, "" where none is known.
func (s *Store) takeRef(ref objRef, tag, srcTag string) error {
	w := radosclient.NewWriteOp()
	refcount.Get(w, tag, true, srcTag, s.release)
	_, err := ref.pool.Write(s.w.completions.ctx, ref.oid, w, radosclient.OpFlagNone)
	return err
}

// onTails calls do, a write, with each object walkTails gives, and returns those
// it landed on, with the first error that pass does not take. The calls are not an
// errgroup: one failing must not cancel the others in flight, whose outcome a
// rollback needs, and the dispatch waits on the request's context, which
// errgroup's limit cannot.
func (s *Store) onTails(ctx context.Context, src *op.ObjectState, skipFirst bool, pass func(error) bool, do func(objRef) error) ([]objRef, error) {
	sem := semaphore.NewWeighted(s.copyLimit())
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		refs  []objRef
		first error
	)
	failed := func() bool {
		mu.Lock()
		defer mu.Unlock()
		return first != nil
	}
	walkErr := s.walkTails(src, skipFirst, func(obj meta.Obj, rule meta.PlacementRule) error {
		if failed() {
			return errStopRefs
		}
		ref, err := s.rawRef(ctx, rule, obj)
		if err != nil {
			return err
		}
		if err := sem.Acquire(ctx, 1); err != nil {
			return err
		}
		wg.Go(func() {
			defer sem.Release(1)
			err := do(ref)
			mu.Lock()
			defer mu.Unlock()
			switch {
			case err == nil:
				refs = append(refs, ref)
			case pass(err):
			case first == nil:
				first = op.FromRADOS(err, op.ScopeObject)
			}
		})
		return nil
	})
	wg.Wait()
	err := first
	if err == nil && !errors.Is(walkErr, errStopRefs) {
		err = walkErr
	}
	return refs, err
}

// walkTails calls fn with the object and placement of each stripe of src's
// manifest from obj_begin to obj_end, the first skipped when skipFirst, and
// stops at fn's first error. A manifest whose walk does not move forward or
// passes meta.MaxWalkStripes stripes fails, where radosgw's loop never ends.
func (s *Store) walkTails(src *op.ObjectState, skipFirst bool, fn func(meta.Obj, meta.PlacementRule) error) error {
	m := src.Manifest
	if m.ObjSize > 0 {
		if err := checkWalkBound(m, 0, m.ObjSize-1); err != nil {
			return manifestErr(src, err)
		}
	}
	it, err := m.Seek(0)
	if err != nil {
		return manifestErr(src, err)
	}
	for n := 0; !it.Done(); n++ {
		if n >= meta.MaxWalkStripes {
			return manifestErr(src, fmt.Errorf("%w: more than %d", meta.ErrTooManyStripes, meta.MaxWalkStripes))
		}
		if n > 0 || !skipFirst {
			obj, rule, _ := it.Location()
			if err := fn(obj, rule); err != nil {
				return err
			}
		}
		prev := it.Ofs()
		if err := it.Next(); err != nil {
			return manifestErr(src, err)
		}
		if !it.Done() && it.Ofs() <= prev {
			return manifestErr(src, fmt.Errorf("%w: manifest iteration does not advance past offset %d", denc.ErrMalformed, prev))
		}
	}
	return nil
}

// unrefTails is done_ret's rollback
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L4990-L5031):
// refcount put(tag + NUL, implicit) under full-try on each object whose get
// succeeded, at the same concurrency, under the driver's lifetime context; a
// failure is logged and leaks the reference. An object whose get failed is
// left alone, which keeps a put of a tag never taken from dropping the
// implicit reference of the tail's writer.
func (s *Store) unrefTails(refs []objRef, tag string) {
	if len(refs) == 0 {
		return
	}
	ctx := s.w.completions.ctx
	sem := semaphore.NewWeighted(s.copyLimit())
	var wg sync.WaitGroup
	for _, ref := range refs {
		if err := sem.Acquire(ctx, 1); err != nil {
			slog.ErrorContext(ctx, "copy reference rollback abandoned; the tails are leaked", slog.String("tag", tag), slog.Any("error", err))
			break
		}
		wg.Go(func() {
			defer sem.Release(1)
			w := radosclient.NewWriteOp()
			refcount.Put(w, tag+"\x00", true, s.release)
			if _, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagFullTry); err != nil {
				slog.ErrorContext(ctx, "copy reference rollback failed; the tail is leaked",
					slog.String("pool", ref.pool.Name()), slog.String("oid", ref.oid), slog.Any("error", err))
			}
		})
	}
	wg.Wait()
}

// copyData is copy_obj_data
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5066-L5153 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5294-L5386 at v20.2.4):
// the source's stored bytes, as Read::read hands them over, streamed through
// AtomicObjectProcessor into a new object under storageClass with a random
// tag and without conditions, attrs its head's, its head written at the OLH
// epoch the processor is given
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5089-L5091 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5317-L5320 at v20.2.4).
// A compressed source's
// compression info, block map included, gives putStream the accounted size.
// No checksum is computed, as copy_obj_data completes with none
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5381-L5385 at v20.2.4).
//
// raw is transition_obj's copy, whose copy_obj_data takes no data-processor
// factory
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5184-L5257 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5417-L5490 at v20.2.4):
// the stored bytes and attrs as they are, a user.rgw.cksum rgw-go cannot read
// included, as radosgw keeps every attr but the two tags
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5227-L5228 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5460-L5461 at v20.2.4).
// It rewrites src in place, dstKey being src's own key, and its head write
// lands only on the head src was read from (headWrite.expect), as
// transition_obj's write is guarded on the write tag its read loaded
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3201-L3203 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3298-L3300 at v20.2.4):
// a write to the head since that read, a PUT during the stream or an attr
// write, fails it with ConcurrentModification, a removal with NoSuchKey,
// and putStream deletes the tails it wrote. radosgw guards no key with an
// instance (docs/differences.md, "A lifecycle transition lands only on the
// version it read"). Once the head write lands, the version names the new
// tails, so a completion or a link that then fails keeps the version and
// them (linkVersion; docs/differences.md, "A lifecycle transition whose index
// completion or link fails keeps the version"), and the version's lock
// state is kept as read, with no default retention added (headWrite.keepLock).
// Without it the copy is
// CopyObject's, whose head write is held to src's head too when it is onto
// itself (ontoItself), but takes the bucket's default retention, as any
// request's write does. Tentacle's RGWCopyObjDPF filters it
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5770-L5893 at v20.2.4):
// an uncompressed source is compressed as the destination placement's
// compression type says, as a PUT is, on Squid too, where radosgw stores it
// as it is; a compressed source is still copied raw, where Tentacle's
// radosgw decodes it and encodes the copy as the destination says
// (docs/differences.md, "A copy that streams a compressed source copies its
// stored bytes"); and a checksum record the copy cannot carry is dropped
// (droppedChecksum).
//
// The copy's first draw on the memory budget is one hold for both its
// sides: the read window and the destination's head and compressor. The
// read side then draws nothing, so its results, which wait in the pipe for
// the write side's pieces, never hold a share those pieces wait for.
func (s *Store) copyData(ctx context.Context, src *op.ObjectState, dst *op.BucketRecord, dstKey meta.ObjKey, storageClass string, attrs map[string][]byte, mtime time.Time, epoch uint64, olhTag []byte, raw bool, overwrite op.OverwriteCheck, dest op.DestConditions) (*op.PutResult, error) {
	l, err := s.planPut(ctx, dst, dstKey, storageClass)
	if err != nil {
		return nil, err
	}
	w := streamWrite{tag: s.w.randTag(), attrs: attrs, size: int64(src.Size), mtime: mtime, olhEpoch: &epoch, overwrite: overwrite, dest: dest} //nolint:gosec // an object size is far below 2^63
	if dst.Info.Versioned() && ontoItself(src, dst, dstKey) {
		w.tag = meta.RewriteTag(w.tag, tailTag(src))
	}
	if raw {
		w.expect, w.keepLock, w.olhTag = src, true, olhTag
	} else {
		if ontoItself(src, dst, dstKey) {
			// Its bytes are src's, so over any other head they would undo the
			// write that put it there.
			w.expect = src
		}
		if b, ok := attrs[meta.AttrCksum]; ok {
			var drop bool
			if drop, err = droppedChecksum(src, b); err != nil {
				return nil, err
			}
			if drop {
				delete(attrs, meta.AttrCksum)
			}
		}
		typ := s.compressionType(l.tailRule)
		if c := src.Compression; c == nil || c.Type == compression.None {
			w.compression = typ
		} else {
			// Tentacle's set_writer marks the copy compressed once the
			// destination's plugin loads, whatever the source
			// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L5826-L5838 at v20.2.4),
			// so its writers hint the stored bytes; Squid's copy marks nothing.
			w.incompressible = s.release >= denc.Tentacle && s.codecLoads(typ)
		}
	}
	mem := s.mem.newStage()
	defer mem.done()
	hold := satAdd(s.readCfg.window, s.putHold(l, w.size, s.compresses(w.compression, w.encrypted)))
	if herr := mem.hold(ctx, hold); herr != nil {
		return nil, herr
	}
	w.mem = s.mem.coveredStage(false)
	pr, pw := io.Pipe()
	read := make(chan struct{})
	go func() {
		defer close(read)
		// An error closes the pipe with it, which consume returns as the
		// body's error, so the tails already written are deleted.
		pw.CloseWithError(sourceRead(!raw && w.expect != nil, s.readStored(ctx, src, 0, src.Size, pw, s.mem.coveredStage(true))))
	}()
	res, err := s.putStream(ctx, dst, dstKey, pr, l, w)
	pr.CloseWithError(errCopyStreamDone)
	<-read
	return res, err
}

// codecLoads reports whether a write into a placement of compression type
// typ finds an encoder for it, as storeFor does: an encoder that refuses its
// options loads, and random or a codec rgw-go has none for does not.
func (s *Store) codecLoads(typ string) bool {
	if typ == "" || typ == compression.None {
		return false
	}
	_, err := s.w.newEncoder(typ, s.w.opts.codec)
	return !errors.Is(err, compression.ErrUnknownCodec)
}

// droppedChecksum reports whether a copy that streams drops b, the
// user.rgw.cksum it would carry from src: an attr cksum.DecodeAttr refuses,
// which radosgw's readers of the copy would read unsafely or each their own
// way (docs/ceph-upstream-bugs.md, "radosgw aborts on a checksum-mode GET of
// an object whose checksum attr has bytes past its record" and "radosgw's
// checksum decode overruns its digest buffer and its type table"), or a
// record compositeChecksum reports.
func droppedChecksum(src *op.ObjectState, b []byte) (bool, error) {
	c, err := cksum.DecodeAttr(b)
	if err != nil {
		return true, nil //nolint:nilerr // an attr no reader takes alike is dropped, not an error
	}
	return compositeChecksum(src, c)
}

// compositeChecksum reports whether c, src's checksum record, would be
// misread on a copy without parts: one whose flags make it composite, or,
// on a source with parts, one with neither V2 nor FULL_OBJECT, which
// get_checksum_type takes for a composite written before CRC combining
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_cksum.h#L382-L399 at v20.2.4).
// Either combines the parts' checksums, which a reader of an object without
// parts would show as the whole object's. A one-part CRC upload's record
// lacks V2 but holds FULL_OBJECT, and its value is the object's CRC
// (docs/ceph-upstream-bugs.md, "radosgw reports a single-part CRC upload's
// full-object checksum as COMPOSITE").
func compositeChecksum(src *op.ObjectState, c cksum.Cksum) (bool, error) {
	switch {
	case c.Composite():
		return true, nil
	case c.Flags&(cksum.FlagV2|cksum.FlagFullObject) != 0 || src.Manifest == nil:
		return false, nil
	}
	parts, err := src.Manifest.PartsCount()
	if err != nil {
		return false, manifestErr(src, err)
	}
	return parts > 0, nil
}
