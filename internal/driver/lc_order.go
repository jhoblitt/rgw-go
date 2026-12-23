package driver

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// lcOrderTries bounds the tries of one removal, each deciding afresh, when
// other writers of its key keep moving the key's OLH entry
// (errOLHEntryMoved). The pass's own removals of one key wait for each other
// (lcKeyLocks), so only another gateway's writes use them up.
const lcOrderTries = 10

// orderHolds reports whether what the listing's order said of e, a version
// of a bucket ever versioned that d removes, still holds, and returns the
// key's OLH entry as read before anything else, which the removal compares
// (olhUnlink.OLH). errOLHEntryMoved asks for another try. Every link and
// unlink at epoch 0, as every one of a request is, rewrites that entry
// (start_modify, https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1503-L1517 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1630-L1644 at v20.2.4),
// so an answer read after it holds until one of them lands. A key with no OLH
// entry is errNoOLHEntry.
func (b *lcBucket) orderHolds(ctx context.Context, rec *op.BucketRecord, rule *lifecycle.Op, d lifecycle.Decision, e *op.ObjectEntry, st lifecycle.State) (holds bool, olh *rgw.BIEntry, err error) {
	key := e.Key
	idx := b.p.s.newOLHIndex(rec, key)
	en, bi, err := idx.getOLHBI(ctx, &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return false, nil, errNoOLHEntry
	case err != nil:
		return false, nil, err
	case d.Action == lifecycle.ActionNoncurrentExpiration:
		holds, err = idx.stillNoncurrent(ctx, en, key, st, rule.NewerNoncurrent)
	default:
		holds, err = b.p.s.nothingBelow(ctx, idx, rec, en, key)
	}
	return holds, &bi, err
}

// stillNoncurrent reports whether key's version, listed noncurrent as st
// says, has been noncurrent ever since, with more than newer versions of its
// name listed before it, olh being the name's OLH entry. It is current when
// the entry names it, listed first or not: a synced link at the entry's own
// epoch can leave another listed before it. It was current for a while, and
// its NoncurrentDays run from the write that ended that, only if every
// version listed before it had gone, so the name's first version as listed
// (State.First) still listed before it says it was not. Where the entry names
// that version, as it does unless the key was written or its current version
// deleted since the listing, that takes no read more.
//
// A null version is looked for in the listing: a write or a delete marker
// replaces it under the same key, which leaves key's version noncurrent,
// while a removal of it and a write after make key's version current in
// between. The OLH's epoch tells the two apart where it can: each of those
// ops raises it by one and gives it to the entry it writes. So a null entry
// one epoch past the listed one was written by the very next op of the name,
// a replacement. Any other is taken for a write after a removal, and key's
// version left to the next pass: one replaced twice, and one replaced after
// another version was written, or removed, since the listed one was written.
// The listing runs from the newest epoch, so an entry older than the version
// looked for ends the search.
//
// The versioned_epoch of key's own entry does not say it: the class promotes
// a version at the epoch it has, whatever epoch its unlink passes
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1946-L1948 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2093-L2095 at v20.2.4;
// docs/ceph-upstream-bugs.md).
func (b *bucketOLHIndex) stillNoncurrent(ctx context.Context, olh rgw.OLHEntry, key meta.ObjKey, st lifecycle.State, newer uint64) (bool, error) {
	v, first := versionKey(key), versionKey(st.First.Key)
	if olh.Key == v {
		return false, nil
	}
	seen := olh.Key == first && first.Instance != ""
	if seen && newer == 0 {
		return true, nil
	}
	above := uint64(0)
	err := b.listVersions(ctx, func(en rgw.DirEntry) bool {
		if en.Key == v {
			return false
		}
		above++
		seen = seen || en.Key == first && (first.Instance != "" || en.VersionedEpoch-st.First.VersionedEpoch <= 1)
		return above <= newer || !seen && en.VersionedEpoch >= st.First.VersionedEpoch
	})
	return seen && above > newer, err
}

// nothingBelow reports whether no version of key's name is older than key's,
// a delete marker, nor can come to be while olh, the name's OLH entry, stays
// as read: removing the marker would make that version current.
//
// A version can come back below the marker without moving the entry: a link
// at an epoch below the entry's writes the version and nothing of the entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1751-L1760 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1892-L1901 at v20.2.4),
// and that is how a version whose removal was refused is listed again
// (relistBelow). Until then the version is stored and unlisted, and its
// removal is in the entry's log or, from before the replay trimmed it there,
// in the bucket's record of such versions (recordUnlisted). So the log, those
// records and the listing are read in that order, and a version either of the
// first two names that is stored and unlisted keeps the marker. A removal
// still in the log may yet be carried out, so the log is replayed and the
// answer is errOLHEntryMoved, for the caller to decide again. The
// null data a refused removal left below a null delete marker is not counted:
// lifecycle removes that marker and leaves the data (StatForRemoval). Only
// multisite sync links below the entry's epoch otherwise (docs/differences.md,
// "Lifecycle removes an object only as it was listed").
//
// The removal's compare of the entry is what joins the three reads: a delete
// of a version listed below that is logged after the entry was read and
// before the records are is in none of them, and may yet be refused.
func (s *Store) nothingBelow(ctx context.Context, idx *bucketOLHIndex, rec *op.BucketRecord, olh rgw.OLHEntry, key meta.ObjKey) (bool, error) {
	pending := map[string]bool{}
	for _, entries := range olh.PendingLog {
		for _, le := range entries {
			if le.Op == rgw.OLHOpRemoveInstance && le.Key.Instance != key.Instance {
				pending[le.Key.Instance] = true
			}
		}
	}
	if len(pending) > 0 {
		head, err := s.readOLHHead(ctx, rec, olhHeadKey(key))
		if err != nil {
			return false, err
		}
		if !head.Exists {
			return false, nil
		}
		if err := s.updateOLH(ctx, rec, head); err != nil && !errors.Is(err, radosclient.ErrCanceled) {
			return false, err
		}
		return false, errOLHEntryMoved
	}
	recorded, err := s.recordedInstances(ctx, rec, key)
	if err != nil {
		return false, err
	}
	for instance := range recorded {
		if instance == key.Instance {
			continue
		}
		held, serr := s.storedUnlisted(ctx, rec, meta.ObjKey{Name: key.Name, NS: key.NS, Instance: instance})
		if serr != nil || held {
			return false, serr
		}
	}
	v, found, below := versionKey(key), false, false
	err = idx.listVersions(ctx, func(en rgw.DirEntry) bool {
		below = found
		found = found || en.Key == v && en.Flags&rgw.FlagDeleteMarker != 0
		return !below
	})
	return found && !below, err
}

// errNoOLHEntry is a key whose versions are listed and whose OLH entry is
// gone, as clear_olh can leave one (docs/ceph-upstream-bugs.md, "radosgw's
// clear_olh clears the index's OLH entry after a failed head removal"). The
// class's unlink takes any version there for the current one, and promotes
// the version below it or ends the key
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1903-L1914 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2050-L2061 at v20.2.4),
// and its link makes the version it is given current, over any a client has
// written. So lifecycle removes and transitions no version of the key. A
// current expiration writes its delete marker as a client's DELETE does.
var errNoOLHEntry = errors.New("the key has no olh entry")

// errOLHEntryBehind is a key whose OLH entry names a version at an epoch no
// later than another version's: a radosgw's write after the entry was lost
// makes it again at epoch 2. A transition's link of the later version at its
// own epoch would make that one current over the client's.
var errOLHEntryBehind = errors.New("the key's olh entry is behind its versions")

// linkPromotes reports whether the class's link of key's version at epoch
// makes it current over the version olh, the name's OLH entry, names
// (start_modify and promote,
// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1751-L1767 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1892-L1908 at v20.2.4).
func linkPromotes(olh rgw.OLHEntry, key meta.ObjKey, epoch uint64) bool {
	return epoch == 0 || epoch > olh.Epoch || epoch == olh.Epoch && olh.Key.Instance >= key.Instance
}

// transitionLinkEpoch is the epoch a transition links key's version at, olh
// being the name's OLH entry as the link compares it, when found: epoch,
// transitionEpoch's choice, unless that would make the version current over
// another the entry names. An object written before versioning, which has no
// epoch until a client's first versioned write converts it, then links at the
// epoch that gave it. What would still make it current is errOLHEntryBehind,
// and a version that has an epoch and no OLH entry is errNoOLHEntry.
func (b *bucketOLHIndex) transitionLinkEpoch(ctx context.Context, key meta.ObjKey, found bool, olh rgw.OLHEntry, epoch uint64) (uint64, error) {
	switch {
	case !found && epoch > 0:
		return 0, errNoOLHEntry
	case !found, olhNames(olh, key), !linkPromotes(olh, key, epoch):
		return epoch, nil
	}
	en, _, err := b.dataEntry(ctx, key)
	switch {
	case err != nil:
		return 0, fmt.Errorf("reading its index entry's epoch: %w", err)
	case linkPromotes(olh, key, en.VersionedEpoch):
		return 0, errOLHEntryBehind
	}
	return en.VersionedEpoch, nil
}

// leaveKey logs that lifecycle leaves key's versions for reason,
// errNoOLHEntry or errOLHEntryBehind, once per key in the bucket's pass.
func (b *lcBucket) leaveKey(ctx context.Context, key meta.ObjKey, reason error) {
	key.Instance = ""
	b.mu.Lock()
	seen := b.noOLH[key]
	if b.noOLH == nil {
		b.noOLH = map[meta.ObjKey]bool{}
	}
	b.noOLH[key] = true
	b.mu.Unlock()
	if seen {
		return
	}
	attrs := []any{slog.String("bucket", b.c.entry.Bucket), slog.String("key", key.Name)}
	if errors.Is(reason, errOLHEntryBehind) {
		slog.WarnContext(ctx, "lifecycle leaves a version later than the one its key's olh entry names in the bucket index", attrs...)
		return
	}
	slog.WarnContext(ctx, "lifecycle leaves the versions of a key whose olh entry is missing from the bucket index", attrs...)
}

// lcKeyLocks makes the removals of one key's versions in one pass wait for
// each other. A versions listing hands a key's versions out together, and the
// compare each removal carries lets one land at a time, so without it the
// pool's slots would refuse each other's work.
type lcKeyLocks struct {
	mu   sync.Mutex
	held map[meta.ObjKey]*lcKeyLock
}

type lcKeyLock struct {
	sync.Mutex
	users int
}

// lock locks key's name and returns its unlock.
func (l *lcKeyLocks) lock(key meta.ObjKey) func() {
	key.Instance = ""
	l.mu.Lock()
	k := l.held[key]
	if k == nil {
		if l.held == nil {
			l.held = map[meta.ObjKey]*lcKeyLock{}
		}
		k = &lcKeyLock{}
		l.held[key] = k
	}
	k.users++
	l.mu.Unlock()
	k.Lock()
	return func() {
		k.Unlock()
		l.mu.Lock()
		defer l.mu.Unlock()
		k.users--
		if k.users == 0 {
			delete(l.held, key)
		}
	}
}
