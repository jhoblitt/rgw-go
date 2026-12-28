package driver

import (
	"bytes"
	"cmp"
	"context"
	"crypto/md5" //nolint:gosec // generate_fake_tag's digest, not a security boundary
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The head write is RGWRados::Object::Write::write_meta over _do_write_meta
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3124-L3440 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3234-L3594 at v20.2.4).

// errRetryGuarded is _do_write_meta's -EEXIST on the assume-no-entry pass
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3305-L3308):
// the caller reads the head and runs the guarded pass.
var errRetryGuarded = errors.New("driver: object exists; retry guarded")

// headRefused is a head write over st, the head as its pass read it, that the
// OSD refused with err: nothing was written, and the write's index entry is
// still prepared. writeMeta judges what refused it.
type headRefused struct {
	st  *op.ObjectState
	err error
}

func (e *headRefused) Error() string { return "driver: head write refused: " + e.err.Error() }

func (e *headRefused) Unwrap() error { return e.err }

// headWrite is RGWRados::Object::Write::meta for one write_meta call.
type headWrite struct {
	rec                  *op.BucketRecord
	key                  meta.ObjKey
	tag                  string
	data                 []byte            // the head's bytes; written with write_full even when empty
	manifest             *meta.Manifest    // nil for set_attrs-style writes
	attrs                map[string][]byte // set in byte order of the names; empty values skipped
	rmAttrs              []string
	mtime                time.Time // zero means now
	ifMatch, ifNoneMatch string
	// dest is a copy's conditions, which ifMatch and ifNoneMatch then repeat
	// for the guards they decide (onDest, check).
	dest                 op.DestConditions
	create               bool // PUT_OBJ_CREATE: reset the object
	modifyTail, keepTail bool
	size, accountedSize  uint64
	// nonAtomic takes prepare_atomic_modification's branch for an object
	// never set atomic
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6497-L6505;
	// v20.2.4
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7334-L7343):
	// no guard and no idtag or tail_tag, and a reset is create(false)
	// and obj_remove whether the object exists or not. radosgw writes
	// the multipart meta object and the part heads so, without
	// conditions, and writeMeta refuses a non-atomic write that carries
	// any.
	nonAtomic bool
	// pool, oid and loc place the head where the key's oid in the bucket's
	// data pool would not: the meta object in the data-extra pool, a part
	// head in its upload's tail pool. As in an objRef, the pool handle
	// already carries loc when there is one. A nil pool keeps headRef's
	// placement.
	pool     radosclient.Pool
	oid, loc string
	// category is the index entry's; 0 is Main.
	category uint8
	// owner is the index entry's; nil is the ACL's, as entryOwner reads it.
	owner *acl.Owner
	// completeMultipart adds no bytes to the quota cache, which the parts
	// already added
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3359-L3366;
	// v20.2.4
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3512-L3519).
	completeMultipart bool
	// uploadPrefixes is, for a completion, every prefix a part of its upload was
	// stored under when it listed them (uploadPrefixes): a head that names one
	// is another completion's, or a copy of what that wrote.
	uploadPrefixes map[string]bool
	// expect is the head as the caller read it, for a write that rewrites
	// that head and is only safe on it: there is no assume-no-entry pass and
	// no read of its own, the guard compares against expect, and a head
	// replaced or removed since fails the write with the guard's error
	// instead of counting as success. A versioned write with expect rewrites
	// an existing version, which no failure of its completion or link
	// removes (linkVersion). A copy onto itself, whether it shares its tails
	// or streams, and a lifecycle transition's raw copy make such writes,
	// where radosgw guards on a head it may read again (docs/differences.md,
	// "A copy onto itself is guarded on the head it read" and "A lifecycle
	// transition lands only on the version it read").
	expect *op.ObjectState
	// keepLock marks a write that keeps the version's lock state as it is,
	// a lifecycle transition's: no default retention is added
	// (finalizeHeadAttrs; docs/differences.md, "A lifecycle transition adds no
	// default retention"). It also marks the transition for linkVersion,
	// whose link then keeps the refusal of a version a delete took first, so
	// a writer that sets it for another reason takes that answer too.
	keepLock bool
	// overwrite is op.PutParams.Overwrite.
	overwrite op.OverwriteCheck
	// incompressible marks data radosgw's compressor made: its write_full is
	// followed by the incompressible hint, as _do_write_meta follows it for
	// an object set_compressed marked
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3230-L3238 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3327-L3335 at v20.2.4).
	incompressible bool
	// olhEpoch is meta.olh_epoch. Set, a write that is a versioned op links
	// its version under the key's OLH at that epoch, 0 letting the class
	// take the OLH entry's next (put_versioned.go). Nil links nothing and
	// keeps the unversioned head write: radosgw gives no epoch to the
	// multipart meta object or a part head.
	olhEpoch *uint64
	// olhTag is, for a lifecycle transition (keepLock), the OLH tag its epoch
	// was read under before the head write (transitionEpoch), which a
	// give-way of its link records (linkTransition).
	olhTag []byte
	// hold is a completion's hold of its upload, checked again around its head
	// write; nil for any other write.
	hold *completionHold
}

// headResult is what write_meta leaves behind.
type headResult struct {
	epoch    uint64
	poolID   int64
	mtime    time.Time
	canceled bool // the write lost a race radosgw answers as success
	// written reports a head write that landed: the head names the write's
	// tails whatever its completion or its link then answered.
	written bool
	// removed reports that the head of a completion is gone again, with its index
	// entry: its link was refused (removeRefused), or another request ended its
	// upload, or a radosgw holds it (loseHold).
	removed bool
}

// now is the gateway's clock, which stamps a write without an mtime.
func (s *Store) now() time.Time { return s.sysobj.now() }

// entryOwner is the owner of the ACL in attrs, decoded as set_attrs decodes
// it for the index entry, through decode_policy, which reads the owner alone
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6694-L6700 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7494-L7500 at v20.2.4):
// a policy whose grants do not decode still names its owner, and a missing
// ACL or one whose owner does not decode names none. A PUT or COPY's index
// entry takes radosgw's request owner instead (obj_op.meta.owner,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L382,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L522
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L743 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L412,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L558
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L787 at v20.2.4),
// the owner the ACL the ops hand the driver is built with, so both read
// alike, unless the bucket's owner owns what another writes: an anonymous
// user's object, or one the bucket's Ownership gives it (acl.CannedFor). The
// entry then names the object's owner, as Amazon S3's listing does, where
// radosgw's names the requester until its next set_attrs (docs/differences.md,
// "rgw-go stores and enforces ownership controls a floor radosgw ignores").
// An upload's meta object is the one head whose entry names the requester
// here too (CreateUpload).
func entryOwner(attrs map[string][]byte) (id, displayName string) {
	o, err := policyOwner(attrs[meta.AttrACL])
	if err != nil {
		return "", ""
	}
	return o.ID, o.DisplayName
}

// rawTag is the stored user.rgw.idtag or tail_tag bytes, NUL included, as
// bufferlist::to_str keeps them; "" when absent.
func rawTag(st *op.ObjectState, name string) string { return string(st.Attrs[name]) }

// rgwBlStr is rgw_bl_str
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L2063-L2072 at v19.2.6):
// the attr's bytes without their trailing NULs.
func rgwBlStr(b []byte) string { return strings.TrimRight(string(b), "\x00") }

// checkPreconditions is check_preconditions for a write's If-Match and
// If-None-Match
// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7286-L7328 at v20.2.4,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6672-L6714 at v19.2.7),
// which both releases apply to a PutObject alike. A
// CompleteMultipartUpload's conditions reach it on Squid too, where v19.2.7
// reads none (docs/differences.md, "Write conditions are Tentacle's on Squid
// too"). An ETag in either matches as op.CheckIfMatch says; If-None-Match with
// one passes an object that has none.
func (s *Store) checkPreconditions(st *op.ObjectState, ifMatch, ifNoneMatch string) error {
	if err := op.CheckIfMatch(ifMatch, st); err != nil {
		return err
	}
	etag, hasETag := st.Attrs[meta.AttrETag]
	if ifNoneMatch != "" {
		switch {
		case ifNoneMatch == "*":
			if st.Exists {
				return op.ErrPreconditionFailed
			}
		case hasETag && strings.HasPrefix(op.Unquote(ifNoneMatch), string(etag)):
			return op.ErrPreconditionFailed
		}
	}
	return nil
}

// onDest makes c, a copy's conditions on its destination, hw's.
func (hw *headWrite) onDest(c op.DestConditions) {
	if c.Set() {
		hw.dest, hw.ifMatch, hw.ifNoneMatch = c, c.IfMatch, c.IfNoneMatch
	}
}

// check judges hw's conditions on cur, the version current on its key.
func (s *Store) check(hw *headWrite, cur *op.ObjectState) error {
	if hw.dest.Set() {
		return hw.dest.Recheck(cur)
	}
	return s.checkPreconditions(cur, hw.ifMatch, hw.ifNoneMatch)
}

// errDestChanged ends a copy with a condition on its destination whose head
// write another writer came before. CopyObject answers for it.
var errDestChanged = errors.New("driver: the copy's destination changed after its condition held")

// writeMeta is RGWRados::Object::Write::write_meta
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3419-L3440;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3572-L3594):
// without conditions an assume-no-entry pass, which reads nothing and
// creates the head exclusively; when the head exists, one read of it and the
// guarded pass. With conditions, the read and the guarded pass alone, its
// conditions checked on condState's state. Every pass shares x, which
// prepares once, but for renew. The mtime is taken once, as meta.set_mtime is, and the
// attrs are finalized once with it (finalizeHeadAttrs).
//
// A guarded pass whose head write is refused because the head changed
// (judgedRefusal) reads the head again. While no other write's data is there
// (replacedData), nothing took the place of this write, and the guarded pass
// runs again on the head just read, its conditions checked anew, up to
// olhAttempts times, then SlowDown; radosgw answers success with the write's
// data dropped whatever moved the head (docs/differences.md, "An overwrite is
// not lost to a change that leaves the old object's data"). Another write's
// data there is the race radosgw judges (cancelWrite), a success but under a
// condition naming an ETag. A head that is this write's own (holdsWrite) was
// written by a head write the OSD ran twice, its first reply lost. The write
// then answers as one that timed out, since a pass over its own head would
// queue the tails the head names.
//
// A write held to one head (headWrite.expect) has one pass, and what refuses
// it is final. A copy onto itself that streamed its data and a lifecycle
// transition still read the head that refused them, since their caller frees
// the tails they stored: they stay when that head is the write's own or cannot
// be read.
func (s *Store) writeMeta(ctx context.Context, hw *headWrite, x *indexOp) (headResult, error) {
	if hw.key.Name == "" {
		// _do_write_meta's "cannot write object with empty name", -EIO
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3153-L3156).
		return headResult{}, fmt.Errorf("%w: cannot write an object with an empty name in bucket %s", op.ErrUnknown, hw.rec.Info.Bucket.Name)
	}
	mtime := hw.mtime
	if mtime.IsZero() {
		mtime = s.now()
	}
	if hw.nonAtomic && (hw.ifMatch != "" || hw.ifNoneMatch != "") {
		// radosgw's non-atomic writers, RadosMultipartUpload::init and
		// MultipartObjectProcessor::complete, set no conditions on Squid
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_putobj_processor.cc#L515-L529 at v19.2.6).
		// Tentacle's complete passes UploadPart's
		// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_putobj_processor.cc#L563-L564 at v20.2.4),
		// which rgw-go ignores (docs/differences.md, "UploadPart ignores
		// If-Match and If-None-Match"), so a caller that passes them asks
		// for a write rgw-go never makes.
		return headResult{}, fmt.Errorf("%w: a non-atomic head write of %s carries write conditions", op.ErrInternalError, hw.key.Name)
	}
	// PUT_OBJ_CREATE alone: the multipart meta object's create is
	// PUT_OBJ_CREATE_EXCL
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_sal_rados.cc#L3308 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4148 at v20.2.4).
	attrs, ferr := s.finalizeHeadAttrs(hw.rec, mtime, hw.create && !hw.nonAtomic && !hw.keepLock, hw.attrs)
	if ferr != nil {
		return headResult{}, ferr
	}
	hw.attrs, hw.mtime = attrs, mtime
	missing := &op.ObjectState{Bucket: hw.rec, Key: hw.key}
	if hw.nonAtomic {
		// Without conditions write_meta's only pass assumes no entry
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3429-L3436),
		// and its create(false) cannot fail with EEXIST.
		return s.doWriteMeta(ctx, hw, x, missing, missing, mtime, true, nil)
	}
	if hw.expect != nil {
		x.inPlace = true
		res, err := s.expectedWrite(ctx, hw, x, mtime)
		refused, ok := errors.AsType[*headRefused](err)
		if !ok {
			return res, err
		}
		switch st, rerr := s.readWriteHead(ctx, hw); {
		case rerr != nil:
			return headResult{}, inDoubt(hw, rerr)
		case s.holdsWrite(st, hw):
			return headResult{}, inDoubt(hw, errOwnHead)
		}
		return s.cancelWrite(hw, x, refused.err)
	}
	assumeNoent := hw.ifMatch == "" && hw.ifNoneMatch == ""
	if assumeNoent {
		res, err := s.doWriteMeta(ctx, hw, x, missing, missing, mtime, true, nil)
		if !errors.Is(err, errRetryGuarded) {
			return res, err
		}
	}
	st, err := s.readWriteHead(ctx, hw)
	if err != nil && !assumeNoent {
		return x.abandon(err)
	}
	for attempt := 0; ; attempt++ {
		switch {
		case err != nil:
			return headResult{}, inDoubt(hw, err)
		case s.holdsWrite(st, hw):
			return headResult{}, inDoubt(hw, errOwnHead)
		case attempt == olhAttempts:
			return x.abandon(fmt.Errorf("%w: writing %s: the head changed under every one of %d attempts",
				op.ErrSlowDown, versionName(hw.rec, hw.key), olhAttempts))
		}
		res, werr := s.guardedWrite(ctx, hw, x, st, mtime)
		refused, ok := errors.AsType[*headRefused](werr)
		if !ok {
			return res, werr
		}
		st, err = s.readWriteHead(ctx, hw)
		if err != nil || s.holdsWrite(st, hw) {
			continue
		}
		switch {
		case s.completedUpload(st, hw):
			return s.cancelWrite(hw, x, refused.err)
		case s.completedOtherwise(st, hw):
			return x.abandon(errUploadHeld)
		case replacedData(refused.st, st, hw.attrs[meta.AttrETag]):
			if hw.hold != nil {
				// To yield is to answer 200, which is not true of an upload
				// another request ended.
				if herr := hw.hold.check(ctx); herr != nil {
					return x.abandon(herr)
				}
			}
			// A lock answers this write as it answers one that comes now, which
			// tells its client that the data was not stored.
			if lerr := s.checkOverwrite(ctx, hw, st); lerr != nil {
				return x.abandon(lerr)
			}
			return s.cancelWrite(hw, x, refused.err)
		}
	}
}

// expectedWrite is the one pass of a write held to the head it expects. The
// version a copy onto the null version judges its conditions on is whatever is
// current on the key.
func (s *Store) expectedWrite(ctx context.Context, hw *headWrite, x *indexOp, mtime time.Time) (headResult, error) {
	if nullCondWrite(hw, hw.expect) {
		return s.writeNullVersion(ctx, hw, x, copyOLHHead(hw.expect), mtime)
	}
	return s.doWriteMeta(ctx, hw, x, hw.expect, hw.expect, mtime, false, s.unguardedNullInit(hw, hw.expect))
}

// guardedWrite is one guarded pass of writeMeta over st, the head as read.
func (s *Store) guardedWrite(ctx context.Context, hw *headWrite, x *indexOp, st *op.ObjectState, mtime time.Time) (headResult, error) {
	if nullCondWrite(hw, st) {
		return s.writeNullVersion(ctx, hw, x, st, mtime)
	}
	cur, err := s.condState(ctx, hw, st)
	if err != nil {
		return x.abandon(err)
	}
	return s.doWriteMeta(ctx, hw, x, st, cur, mtime, false, s.unguardedNullInit(hw, st))
}

// errOwnHead is inDoubt's cause for a head that is the write's own.
var errOwnHead = errors.New("the head is the write's own, refused as its own successor")

// inDoubt is the answer of hw once a head write of it was refused and cause
// keeps writeMeta from telling what refused it. An OSD that lost the reply of
// a write it ran can run it again and have the first run refuse the second,
// so the head may be this write's: the answer says radosclient.ErrTimedOut,
// on which the callers keep the tails, whatever cause is, and the prepared
// entry stays for a listing to judge, as a head write that timed out leaves
// both.
func inDoubt(hw *headWrite, cause error) error {
	return op.FromRADOS(fmt.Errorf("a head write of %s was refused and may have landed before: %w: %s",
		versionName(hw.rec, hw.key), radosclient.ErrTimedOut, cause.Error()), op.ScopeObject)
}

// checkOverwrite is hw's Overwrite check on st, the head as read, which hw
// would replace in place, its lock with its data. It is asked only over a head
// that carries a retention or a legal hold, and a write without a check is
// refused there with op.ErrLockUnchecked. A transition keeps the lock it finds
// (headWrite.keepLock), and a completion replaces no head its own upload wrote
// (completedUpload, completedOtherwise). The head write's compare refuses hw
// when a lock is written after the read (guardHead). The pass that reads the head
// again checks it again, and so does writeMeta before hw yields to another write's
// data.
func (s *Store) checkOverwrite(ctx context.Context, hw *headWrite, st *op.ObjectState) error {
	if !replacesHead(hw, st) || hw.keepLock || !carriesLock(st) ||
		hw.hold != nil && (s.completedUpload(st, hw) || s.completedOtherwise(st, hw)) {
		return nil
	}
	err := op.ErrLockUnchecked
	if hw.overwrite != nil {
		err = hw.overwrite(ctx, st)
	}
	if err != nil {
		return fmt.Errorf("writing %s: %w", versionName(hw.rec, hw.key), err)
	}
	return nil
}

// abandon ends a head write no attempt of which landed or may yet land with
// err, canceling its index entry when a pass prepared it. A read or an index
// op of the write that timed out leaves no head write in doubt, so its answer
// is a timeout that does not say radosclient.ErrTimedOut, on which the
// callers keep the tails a head may yet name.
func (x *indexOp) abandon(err error) (headResult, error) {
	if x.prepared {
		x.cancel()
	}
	if errors.Is(err, radosclient.ErrTimedOut) {
		err = fmt.Errorf("%w: before the head write: %v", op.ErrRequestTimedOut, err) //nolint:errorlint // the cause must not be wrapped
	}
	return headResult{}, err
}

// renew drops the entry x prepared when hw's pass over st, the head as read,
// can no longer complete it, so that the pass prepares another. On a bucket
// whose versioning was set, a delete of the null version turns the plain
// entry, with what is pending on it, into the null version's own, and once the
// key's OLH is cleared nothing names that entry: the class refuses the
// completion, and the object the pass stores is never listed
// (convert_plain_entry_to_versioned and rgw_bucket_complete_op,
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1587-L1625
// and
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1067-L1073 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1715-L1753
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1202-L1208 at v20.2.4).
// Such a delete may have run when the head is gone, or when the pass before,
// which was guarded, was refused. An unrefused write renews nothing. The
// cancel is awaited, as the class would count both prepares under one tag.
func (x *indexOp) renew(ctx context.Context, hw *headWrite, st *op.ObjectState, versioned bool) error {
	if !x.prepared || versioned || st.Exists && !x.guarded || !hw.rec.Info.Versioned() || hw.key.NS != "" {
		return nil
	}
	x.cancel()
	x.prepared = false
	return x.s.w.completions.awaitSent(ctx, x.waitKey())
}

// judgedRefusal reports whether err, the failure of hw's head write, says that
// the head is no longer the one the pass read, so that writeMeta must see what
// changed it: a refused compare, and, for a write without conditions, a head
// removed or created. radosgw answers those as success, another writer taken
// to have won, but for a condition naming an ETag, whose refused compare it
// answers as an error though the ETag may stand. If-None-Match: * compares no
// tag, so its only refusal says the key exists. A write whose outcome is unknown,
// one that rewrites the head it names (headWrite.expect) and a non-atomic one
// are never sent again. Of the writes with expect only one that stored tails of
// its own, a copy that streamed or a lifecycle transition, is judged, on a
// refused compare: a copy that shares its tails frees none, and a head that is
// gone names none.
func judgedRefusal(hw *headWrite, err error) bool {
	switch {
	case hw.nonAtomic:
		return false
	case hw.expect != nil:
		return hw.modifyTail && errors.Is(err, radosclient.ErrCanceled)
	}
	if errors.Is(err, radosclient.ErrCanceled) {
		return true
	}
	return hw.ifMatch == "" && hw.ifNoneMatch == "" &&
		(errors.Is(err, radosclient.ErrNotFound) || errors.Is(err, radosclient.ErrExists))
}

// replacedData reports whether now, a key's head, holds data another write
// put there since was, the same head, was read. etag is the ETag of the write
// that asks. The write tag does not say: an attribute write, a reader's fence
// (fenceHead) and the first OLH modification of a plain object
// (olhInitModification) give the head a fresh one and leave its data.
//
//   - The mtime of a head tells two writes of data apart, each stamped with
//     its own time in nanoseconds. What stores the old data anew keeps it: a
//     lifecycle transition, a rewrite by radosgw-admin, and a Tentacle cloud
//     restore, which changes the ETag, to the remote's header as received
//     (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_lc_tier.cc#L252 and
//     https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5604 at v20.2.4).
//     So do the attribute writes. A multisite fetch, the one writer handed
//     another object's mtime, stores that very object.
//   - A head with another mtime and the old ETag still holds the old bytes:
//     v19.2.7's cloud transition stamps them anew, as does a copy of a short
//     object onto itself. So does another client's write of the same bytes,
//     and the write that asks then lands after it, as it would had it read the
//     head a moment later.
//   - But when those bytes are also its own, nothing is lost by taking the
//     other write for the winner, and writers of one content would refuse
//     each other a round at a time. The tail tag tells that write from an
//     attribute write, the manifest's tier type from a cloud transition.
//   - A head without an ETag is told by its manifest, whose prefix every write
//     draws at random, a short object's too
//     (RGWObjManifest::generator::create_begin,
//     https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_obj_manifest.cc#L239-L248 at v19.2.7,
//     https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_obj_manifest.cc#L239-L248 at v20.2.4).
//
// A head that holds no data, its object removed, was replaced by nothing,
// and a removal is not always a later request's: it may be lifecycle's, of
// the object now overwritten, or the replay of one answered long before.
//
// What it cannot tell is a radosgw AppendObject, which keeps the old bytes
// under a new tail tag, ETag and mtime; rgw-go serves none (appendUnserved).
func replacedData(was, now *op.ObjectState, etag []byte) bool {
	switch {
	case !holdsData(now):
		return false
	case !holdsData(was):
		return true
	case now.Mtime.Equal(was.Mtime):
		return false
	}
	old := was.Attrs[meta.AttrETag]
	if len(old) == 0 {
		return !bytes.Equal(was.Attrs[meta.AttrManifest], now.Attrs[meta.AttrManifest])
	}
	if !bytes.Equal(old, now.Attrs[meta.AttrETag]) {
		return true
	}
	tiered := now.Manifest != nil && now.Manifest.TierType != ""
	return bytes.Equal(old, etag) && !tiered && !bytes.Equal(was.Attrs[meta.AttrTailTag], now.Attrs[meta.AttrTailTag])
}

// holdsWrite reports whether st, a key's head as read, is the one hw wrote:
// it carries its tail tag and names its data.
func (s *Store) holdsWrite(st *op.ObjectState, hw *headWrite) bool {
	return bytes.Equal(st.Attrs[meta.AttrTailTag], []byte(hw.tag+"\x00")) && s.namesData(st, hw)
}

// completedUpload reports whether hw is a multipart completion and st, a key's
// head as read, the head another completion of the same upload wrote: it
// names the parts hw names, and a pass over it would queue them for the GC.
// The ETag does not tell it from an older object of the same parts' bytes. The
// manifest is read as stored, since st.Manifest is what set_head made of it.
func (*Store) completedUpload(st *op.ObjectState, hw *headWrite) bool {
	if !hw.completeMultipart || hw.manifest == nil {
		return false
	}
	stored, err := decodeAttr(st.Attrs[meta.AttrManifest], meta.DecodeManifest)
	return err == nil && hw.manifest.SameParts(stored)
}

// completedOtherwise reports whether hw is a multipart completion and st, a
// key's head as read, names another set of its upload's parts: another
// completion wrote it, before or after a part was sent again or added, and may
// have answered 200. A pass over st would queue its parts for the GC, those hw
// names among them, and to yield to it would free the parts it names of what hw
// does not. So hw fails and frees nothing, as a completion that finds such a
// version before it writes does (uploadVersion).
func (s *Store) completedOtherwise(st *op.ObjectState, hw *headWrite) bool {
	return hw.completeMultipart && holdsData(st) && namesUploadObjects(st.Manifest, hw.uploadPrefixes) &&
		!s.completedUpload(st, hw) && !s.holdsWrite(st, hw)
}

// namesData reports whether st's manifest is, byte for byte, the one hw writes.
func (s *Store) namesData(st *op.ObjectState, hw *headWrite) bool {
	return hw.manifest != nil && bytes.Equal(st.Attrs[meta.AttrManifest], encodeAt(*hw.manifest, s.release))
}

// holdsData reports whether st, a key's head as read, holds an object's
// data, and not an OLH's attrs alone.
func holdsData(st *op.ObjectState) bool {
	return st.Exists && (!isOLHHead(st) || holdsNullData(st))
}

// unguardedNullInit is the init an unconditional write of the null
// version's data over st, the key's OLH head as read, carries in its head
// write (nullInit), nil for any other write. Its failure is judged as the
// head write's own, a lost race being success as radosgw judges it
// (cancelWrite), since its guard, on the OLH tag, refuses only what another
// writer's replacement of the head refuses too.
func (s *Store) unguardedNullInit(hw *headWrite, st *op.ObjectState) *nullInit {
	if !nullDataWrite(hw, st) {
		return nil
	}
	return s.newNullInit(hw, st, nil)
}

// doWriteMeta is one pass of _do_write_meta
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3124-L3417;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3234-L3570)
// over st, the head as read, or as missing on the assume-no-entry pass, the
// conditions checked on cur. A versioned op (versionedOp) carries
// VERSIONED_OP on its index op, sets the OLH tag of an OLH head it writes
// over again, and once its head write lands adds to the quota cache and
// links its version (linkVersion); any other write completes its index entry
// unawaited, and one that may find its key's OLH left stranded by a delete
// clears it before its prepare (clearStrandedOLH). in, when not nil, is the
// init of a null write's modification on st, which the head write's op
// carries (nullInit): its guards come first, its sets after the reset, a
// refusal of a conditional write's init's guards answers errOLHGuardRefused
// with nothing written, and the link is made under its op tag. A refusal
// because the head changed is a headRefused, for writeMeta to judge.
func (s *Store) doWriteMeta(ctx context.Context, hw *headWrite, x *indexOp, st, cur *op.ObjectState, mtime time.Time, assumeNoent bool, in *nullInit) (headResult, error) {
	ref, err := s.headWriteRef(ctx, hw)
	if err != nil {
		return headResult{}, err
	}
	w := radosclient.NewWriteOp()
	if hw.nonAtomic {
		if hw.create {
			w.Create(false)
			rgw.ObjRemove(w, []string{meta.AttrOLHPrefix}, s.release)
		}
	} else {
		if gerr := s.guardHead(w, hw, st, cur, in); gerr != nil {
			return x.abandon(gerr)
		}
		if lerr := s.checkOverwrite(ctx, hw, st); lerr != nil {
			return x.abandon(lerr)
		}
		if hw.create {
			if st.Exists {
				w.Create(false)
				rgw.ObjRemove(w, headKeptAttrs(hw.key), s.release)
			} else {
				w.Create(true)
			}
		}
		tag := []byte(hw.tag + "\x00")
		w.SetXattr(meta.AttrIDTag, tag)
		if hw.modifyTail {
			w.SetXattr(meta.AttrTailTag, tag)
		}
	}
	if isOLHHead(st) {
		// _do_write_meta sets the OLH tag it read again, which the reset
		// keeps anyway
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3223-L3225 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3320-L3322 at v20.2.4).
		w.SetXattr(meta.AttrOLHIDTag, in.olhIDTag(st))
	}
	if in != nil {
		in.addSets(w, st, s.release)
	}
	w.SetMtime(mtime)
	if hw.data != nil {
		w.WriteFull(hw.data)
		if hw.incompressible {
			w.SetAllocHint(0, 0, allocHintIncompressible)
		}
	}
	for _, name := range hw.rmAttrs {
		w.RmXattr(name)
	}
	attrs := maps.Clone(hw.attrs)
	var storageClass string
	if hw.manifest != nil {
		storageClass = hw.manifest.TailPlacement.PlacementRule.StorageClass
		delete(attrs, meta.AttrManifest)
		w.SetXattr(meta.AttrManifest, encodeAt(hw.manifest, s.release))
	}
	var etag, contentType string
	for _, name := range slices.Sorted(maps.Keys(attrs)) {
		v := attrs[name]
		if len(v) == 0 {
			continue
		}
		w.SetXattr(name, v)
		switch name {
		case meta.AttrETag:
			etag = rgwBlStr(v)
		case meta.AttrContentType:
			contentType = rgwBlStr(v)
		}
	}
	if _, ok := attrs[meta.AttrPGVer]; !ok {
		rgw.ObjStorePGVer(w, meta.AttrPGVer, s.release)
	}
	if _, ok := attrs[meta.AttrSourceZone]; !ok {
		w.SetXattr(meta.AttrSourceZone, binary.LittleEndian.AppendUint32(nil, s.w.shortZoneID))
	}
	if storageClass != "" {
		w.SetXattr(meta.AttrStorageClass, []byte(storageClass))
	}
	origExists, origSize := st.Exists, st.Size
	if st.Compression != nil {
		origSize = st.Compression.OrigSize
	}
	if !hw.create {
		// A multipart part's head is immutable
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3272-L3278).
		origExists, origSize = false, 0
	}
	versioned := versionedOp(hw, st)
	if versioned {
		x.bilogFlags |= rgw.BILogFlagVersionedOp
	} else {
		x.bilogFlags &^= rgw.BILogFlagVersionedOp
	}
	if err = x.renew(ctx, hw, st, versioned); err != nil {
		return x.abandon(op.FromRADOS(err, op.ScopeObject))
	}
	x.guarded = !assumeNoent
	if hw.hold.needsOwn() {
		if err = hw.hold.takeOwn(ctx); err != nil {
			return x.abandon(err)
		}
	}
	if !x.prepared {
		if meetsStrandedOLH(hw, st, x) {
			// Before the prepare, which the class would write behind a version
			// marker (olh_stranded.go). A failure writes nothing yet, and a
			// retry clears again, where a write that went on would leave an
			// entry behind the marker that blocks every later clear.
			if _, err = s.clearStrandedOLH(ctx, hw.rec, hw.key); err != nil {
				return x.abandon(op.FromRADOS(err, op.ScopeObject))
			}
		}
		if err = x.prepare(ctx, rgw.OpAdd); err != nil {
			return x.abandon(op.FromRADOS(err, op.ScopeObject))
		}
	}
	if hw.hold != nil {
		if err = hw.hold.checkBefore(ctx); err != nil {
			return x.abandon(err)
		}
		if s.completedUpload(st, hw) {
			// Another completion of the upload wrote st before this pass read it.
			return s.cancelWrite(hw, x, radosclient.ErrCanceled)
		}
		if s.completedOtherwise(st, hw) {
			return x.abandon(errUploadHeld)
		}
		if holdsData(st) {
			// st may be another completion's and name no part this one knows,
			// where the lock lapsed in a stall no clock here saw. References take a
			// while on a large object, so the hold is checked again after them.
			err = hw.hold.check(ctx)
			if err == nil && hw.hold.needsOwn() {
				if err = hw.hold.takeOwn(ctx); err == nil {
					err = hw.hold.check(ctx)
				}
			}
			if err != nil {
				return x.abandon(err)
			}
		}
	}
	epoch, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone)
	if err != nil {
		if assumeNoent && !hw.nonAtomic && errors.Is(err, radosclient.ErrExists) {
			return headResult{}, errRetryGuarded
		}
		if in != nil && in.guard != nil && s.olhGuardRefused(ctx, hw, st, err) {
			return headResult{}, errOLHGuardRefused
		}
		if judgedRefusal(hw, err) {
			return headResult{}, &headRefused{st: st, err: err}
		}
		return s.cancelWrite(hw, x, err)
	}
	if hw.hold != nil {
		if err = hw.hold.check(ctx); err != nil {
			return s.loseHold(ctx, hw, x, st, in, ref, epoch, err)
		}
	}
	if st.Manifest != nil && !hw.keepTail {
		s.completeAtomicModification(ctx, hw.rec, hw.key, st)
	}
	owner, display := entryOwner(attrs)
	if hw.owner != nil {
		owner, display = hw.owner.ID, hw.owner.DisplayName
	}
	ver := rgw.EntryVer{Pool: ref.pool.ID(), Epoch: epoch}
	m := rgw.DirEntryMeta{
		Category: cmp.Or(hw.category, rgw.CategoryMain), Size: hw.size, AccountedSize: hw.accountedSize, Mtime: mtime,
		ETag: etag, Owner: owner, OwnerDisplayName: display, ContentType: contentType, StorageClass: storageClass,
	}
	if !versioned {
		s.completePlain(ctx, hw.rec, hw.key, x, ver, m)
	}
	added := int64(1)
	if origExists {
		added = 0
	}
	addBytes := int64(hw.accountedSize) //nolint:gosec // object sizes are far below 2^63
	if hw.completeMultipart {
		addBytes = 0
	}
	if err := s.AdjustStats(ctx, hw.rec, hw.rec.Info.Owner, added, addBytes, int64(origSize)); err != nil { //nolint:gosec // object sizes are far below 2^63
		slog.WarnContext(ctx, "quota cache adjustment failed", slog.String("bucket", hw.rec.Info.Bucket.Name), slog.Any("error", err))
	}
	res := headResult{epoch: epoch, poolID: ref.pool.ID(), mtime: mtime, written: true}
	if versioned {
		// The cache is adjusted before the link, where radosgw adjusts it
		// only once set_olh has succeeded
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3369-L3398 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3490-L3519 at v20.2.4),
		// so that the removal of a version the link could not make, or
		// voided, takes back what the write added.
		removed, lerr := s.linkVersion(ctx, hw, x, ver, m, in)
		res.removed = removed
		return res, lerr
	}
	return res, nil
}

// headWriteRef is where hw writes: the object its pool override names, or
// the key's head in the bucket's data pool.
func (s *Store) headWriteRef(ctx context.Context, hw *headWrite) (objRef, error) {
	if hw.pool == nil {
		return s.headRef(ctx, hw.rec, hw.key)
	}
	return objRef{pool: hw.pool, oid: hw.oid, loc: hw.loc}, nil
}

// guardHead checks the write's conditions on cur, condState's state, then
// adds to w prepare_atomic_modification's guard on st, the head as read
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3201-L3203
// and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6731-L6735 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3298-L3300
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L7345-L7349 at v20.2.4):
// a cmpxattr on the head's write tag when the head has a manifest or a tag
// radosgw did not fake (tagGuarded), and over an OLH head always
// (nullOverOLH). Both releases of radosgw guard alike: neither
// compares the tag for If-None-Match: *, which the exclusive create guards,
// or for a versioned instance. rgw-go compares it wherever hw replaces a head's
// data, or that there is none: every attribute write gives the head a new tag, so
// a lock written since the read refuses hw. in, when not nil, puts the guards of
// the init the head write carries on the OLH head st ahead of that guard and of an
// expected head's (nullInit).
func (s *Store) guardHead(w *radosclient.WriteOp, hw *headWrite, st, cur *op.ObjectState, in *nullInit) error {
	if err := s.check(hw, cur); err != nil {
		return err
	}
	if in != nil {
		in.addGuards(w, st, s.release)
	}
	if hw.expect != nil {
		for _, name := range tellingAttrs(hw.expect) {
			w.CmpXattr(name, radosclient.CmpEQ, hw.expect.Attrs[name])
		}
		return nil
	}
	switch {
	case nullOverOLH(hw, st):
		w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, expectTag(st))
	case tagGuarded(hw, st) || replacesHead(hw, st):
		w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, st.Attrs[meta.AttrIDTag])
	}
	return nil
}

// replacesHead reports whether hw resets st, a head that holds an object's data
// as read, in place: a version named by an instance has a head of its own.
func replacesHead(hw *headWrite, st *op.ObjectState) bool {
	return holdsData(st) && hw.create && !hw.nonAtomic && hw.key.Instance == ""
}

// tellingAttrs names the attrs that a write held to head compares: the write
// tag, or, for a head whose tag radosgw would fake, the tag's absence, which
// every write since ends, an attribute write too, and what an OLH head whose
// data a delete removed has not: its stored manifest, which names the tails the
// write keeps, or without one its ETag.
func tellingAttrs(head *op.ObjectState) []string {
	switch {
	case len(head.Attrs[meta.AttrIDTag]) > 0:
		return []string{meta.AttrIDTag}
	case len(head.Attrs[meta.AttrManifest]) > 0:
		return []string{meta.AttrIDTag, meta.AttrManifest}
	}
	return []string{meta.AttrIDTag, meta.AttrETag}
}

// isExpected reports whether head, as read since, still is expect, by what
// guardHead compares.
func isExpected(head, expect *op.ObjectState) bool {
	return !slices.ContainsFunc(tellingAttrs(expect), func(name string) bool {
		return !bytes.Equal(head.Attrs[name], expect.Attrs[name])
	})
}

// nullOverOLH reports whether hw writes the null version over st, the key's OLH
// head as read. Such a write always compares the head's write tag, as absent on
// a head without one, which a removal of the null version leaves and a null
// delete marker stands on. radosgw compares none there, nor for If-None-Match: *
// on any head, so its write lands on whatever another has stored since: that
// one's tails stay, and a version locked in between is replaced.
func nullOverOLH(hw *headWrite, st *op.ObjectState) bool {
	return hw.key.Instance == "" && isOLHHead(st)
}

// tagGuarded reports whether hw's head write over st compares the head's
// write tag. get_obj_state_impl fakes a tag for a head with a manifest and
// none
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6238-L6245);
// a fake tag is never compared.
func tagGuarded(hw *headWrite, st *op.ObjectState) bool {
	fake := st.Manifest != nil && st.WriteTag == ""
	guard := (st.Manifest != nil || st.WriteTag != "") && !fake
	return guard && hw.key.Instance == "" && hw.ifNoneMatch != "*"
}

// completeAtomicModification is complete_atomic_modification
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5382-L5407):
// the overwritten head's tails go to the GC under its tail_tag, or, when it
// has none, its object tag: its idtag, or the tag radosgw fakes for a head
// with a manifest and no idtag. A chain that cannot be built is logged and
// left, as radosgw logs complete_atomic_modification's failure without
// failing the write
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3314-L3317).
// st is key's head in rec's bucket as the write or the delete read it.
func (s *Store) completeAtomicModification(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, st *op.ObjectState) {
	chain, err := s.gcChain(st.Manifest, rec.Info.PlacementRule)
	if err != nil {
		slog.ErrorContext(ctx, "the overwritten object's tails cannot be listed; they are leaked",
			slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.Any("error", err))
		return
	}
	if len(chain) == 0 {
		return
	}
	// The head is already replaced or removed: its old tails are queued even
	// when the request's client has gone.
	s.enqueueGC(context.WithoutCancel(ctx), chain, gcTag(st))
}

// gcTag is the tag complete_atomic_modification queues st's tails under: its
// tail_tag, else its object tag.
func gcTag(st *op.ObjectState) string {
	if tag := cmp.Or(rawTag(st, meta.AttrTailTag), rawTag(st, meta.AttrIDTag)); tag != "" {
		return tag
	}
	return fakeTag(st)
}

// fakeTag is generate_fake_tag
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6052-L6083 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6806-L6837 at v20.2.4),
// the object tag get_obj_state_impl gives a head with a manifest and no idtag
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L6238-L6245):
// the oid of the manifest's first stripe, or of its second when it has a
// tail, and "_", then the hex MD5 of the stored manifest attr and the etag
// attr, NUL-terminated. st.Manifest is the manifest after set_head, as
// radosgw walks it.
func fakeTag(st *op.ObjectState) string {
	var tag string
	if it, err := st.Manifest.Seek(0); err == nil && !it.Done() {
		// "first object usually points at the head, let's skip to a more
		// unique part"
		if !st.Manifest.HasTail() || it.Next() == nil {
			obj, _, _ := it.Location()
			tag = meta.Stripe{Obj: obj}.OID() + "_"
		}
	}
	h := md5.New() //nolint:gosec // generate_fake_tag's digest, not a security boundary
	h.Write(st.Attrs[meta.AttrManifest])
	h.Write(st.Attrs[meta.AttrETag])
	return tag + hex.EncodeToString(h.Sum(nil)) + "\x00"
}

// completePlain sends the ADD completion of a write to key of rec that links
// no version: a head write's, or an attr write's (SetObjectAttrs). The write
// of an object's plain or null entry, its key in no namespace and its
// instance empty or null, on a bucket whose flags carry BUCKET_VERSIONED,
// awaits it (indexOp.completeSync), under a context its caller's end does not
// cancel, as the completion manager's is not: the key's next delete there
// links the null delete marker, which takes the pending op of the null entry
// it replaces, and a completion landing after that link clears the op from
// the null data key alone, leaving the marker pending for good
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1349-L1357 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1476-L1484 at v20.2.4;
// docs/cgo-limitations.md, "Bucket index completions to one shard can land
// out of order"). A failure is logged and left for listing to reconcile, as
// the unawaited completion leaves it. Any other write sends it without
// waiting, as radosgw does.
func (s *Store) completePlain(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, x *indexOp, ver rgw.EntryVer, m rgw.DirEntryMeta) {
	if !rec.Info.Versioned() || key.NS != "" || key.Instance != "" && key.Instance != meta.NullInstance {
		x.complete(ver, m)
		return
	}
	err := x.completeSync(context.WithoutCancel(ctx), ver, m)
	if errors.Is(err, radosclient.ErrCanceled) {
		x.complete(ver, m) // other gateways kept changing the entry (settle)
		return
	}
	if err != nil && !errors.Is(err, errVersionTaken) {
		slog.WarnContext(ctx, "bucket index completion failed; listing reconciles the entry",
			slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", key.Name), slog.Any("error", err))
	}
}

// cancelWrite is done_cancel
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L3369-L3416;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3522-L3569):
// the index entry is canceled unless the write timed out, which may yet
// land, then the race is judged. Without conditions a replaced, removed or
// created head is success; If-Match: * fails on a removed head and succeeds
// on a replaced one; If-None-Match: * fails on a created head and succeeds
// on a removed one. The cancel is not awaited. A refused compare reaches it
// only for a head that holds another write's data (writeMeta).
func (s *Store) cancelWrite(hw *headWrite, x *indexOp, err error) (headResult, error) {
	canceled := false
	if !errors.Is(err, radosclient.ErrTimedOut) {
		x.cancel()
		canceled = true
	}
	res := headResult{canceled: canceled}
	if hw.expect != nil {
		// A replaced head is ECANCELED, ConcurrentModification, and a removed
		// one ENOENT, NoSuchKey.
		answer := op.FromRADOS(err, op.ScopeObject)
		if errors.Is(err, radosclient.ErrCanceled) || errors.Is(err, radosclient.ErrNotFound) {
			answer = fmt.Errorf("%w: %w", op.ErrCopySourceChanged, answer)
		}
		return res, answer
	}
	raced := errors.Is(err, radosclient.ErrCanceled) || errors.Is(err, radosclient.ErrNotFound) || errors.Is(err, radosclient.ErrExists)
	if hw.dest.Set() && raced {
		return res, fmt.Errorf("%w: %w", errDestChanged, op.FromRADOS(err, op.ScopeObject))
	}
	if hw.ifMatch == "" && hw.ifNoneMatch == "" {
		if raced {
			return res, nil
		}
		return res, op.FromRADOS(err, op.ScopeObject)
	}
	// Each condition judges r as the one before it left it.
	r := err
	if hw.ifMatch == "*" {
		switch {
		case errors.Is(r, radosclient.ErrNotFound):
			r = op.ErrPreconditionFailed
		case errors.Is(r, radosclient.ErrCanceled):
			r = nil
		}
	}
	if hw.ifNoneMatch == "*" {
		switch {
		case errors.Is(r, radosclient.ErrExists):
			r = op.ErrPreconditionFailed
		case errors.Is(r, radosclient.ErrNotFound):
			r = nil
		}
	}
	return res, op.FromRADOS(r, op.ScopeObject)
}
