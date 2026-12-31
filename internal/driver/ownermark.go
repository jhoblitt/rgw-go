package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/user"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A user's removal and a change that gives the user a bucket meet in the user's
// bucket list, which each writes anyway:
//
//   - The removal reads the user, marks the list (op.RemovingAttr) with a value
//     of its own, and only then looks at what the list names. It deletes the
//     user at the version it read, and the list after the user.
//   - A change writes the list's entry before any record names the user, in an
//     op that fails on a marked list; a creation, whose instance is there by
//     then, writes it before the bucket has a name. A change that meets the mark
//     writes the user, which fails that removal, clears the mark and goes on
//     (keepOwner); one that finds the user gone gives up.
//
// A change that is refused, and any other that takes an entry off a list, meets
// the changes under way in the same two objects (dropEntry). It reads the list,
// then what the records say, writes the instance as it is, and removes the entry
// at the version of the list it read. A change reads the instance first, then
// writes the list, even when that names the bucket already, and only then the
// instance, under the version it read. So whichever of the two is first, the
// change has its entry, or loses the instance and has written no record.
//
// So the entry is there before the mark, and the removal finds it, or the mark
// is there before the entry, and the change finds that. An entry whose records
// do not name the user yet may be a change's that is about to write them: the
// removal moves the instance's version on (refuseHeld), which fails a change that
// read it before.
//
// A mark that a removal which died left costs the next change its clearing, and
// holds nobody back, so it carries no time. radosgw neither writes nor reads
// one, and its removal deletes the list with it.

// maxMarkRounds bounds how often a change or a removal starts over on a list
// that another marks or writes meanwhile.
const maxMarkRounds = 20

// listRead is an owner's list as one op read it: whether it is there, the
// version RADOS keeps for it, the mark on it, nil for none, and the entry under
// the name asked for, nil for none, with its stored bytes.
type listRead struct {
	there bool
	at    uint64
	mark  []byte
	ent   *user.BucketEntry
	val   []byte
}

// readList reads owner's list, with the entry under name unless that is empty.
func (s *Store) readList(ctx context.Context, owner meta.Owner, name string) (listRead, error) {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return listRead{}, err
	}
	rop := radosclient.NewReadOp()
	xattrs := rop.GetXattrs()
	var vals *radosclient.OmapResult
	if name != "" {
		vals = rop.OmapGetValsByKeys([]string{name})
	}
	at, err := pool.Read(ctx, oid, rop, radosclient.OpFlagNone)
	if errors.Is(err, radosclient.ErrNotFound) {
		return listRead{}, nil
	}
	if err != nil {
		return listRead{}, err
	}
	l := listRead{there: true, at: at, mark: xattrs.Xattrs[op.RemovingAttr]}
	if vals == nil || vals.Values[name] == nil {
		return l, nil
	}
	l.val = vals.Values[name]
	d := denc.NewDecoder(l.val)
	e := user.DecodeBucketEntry(d)
	if err := d.Err(); err != nil {
		return listRead{}, fmt.Errorf("%w: the entry of bucket %s in %s: %w", op.ErrUnknown, name, oid, err)
	}
	l.ent = &e
	return l, nil
}

// keepOwner stops the removals of owner that are under way, and clears the mark
// they left on the list. A user who is gone is ErrNoSuchUser. An account has no
// such mark, and nothing is done.
func (s *Store) keepOwner(ctx context.Context, owner meta.Owner) error {
	if owner.User == nil {
		return nil
	}
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, "")
		if err != nil {
			return err
		}
		if len(l.mark) == 0 {
			// No mark is no removal, or one that has ended and taken the list.
			_, _, err = s.readUser(ctx, *owner.User, true)
			return err
		}
		err = s.touchUser(ctx, *owner.User)
		if err != nil {
			return err
		}
		wop := radosclient.NewWriteOp()
		wop.CmpXattr(op.RemovingAttr, radosclient.CmpEQ, l.mark)
		wop.RmXattr(op.RemovingAttr)
		_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
		switch {
		case err == nil:
			return nil
		case !radosclient.ReplyVersion(err):
			return err
		}
	}
	return fmt.Errorf("user %s, whose removals keep starting: %w", owner, op.ErrConcurrentModification)
}

// touchUser writes the user as it is, so that whatever read it before fails its
// guarded write or removal.
func (s *Store) touchUser(ctx context.Context, id meta.UserID) error {
	o := s.userObj(id)
	for range maxMarkRounds {
		_, ver, err := s.readUser(ctx, id, true)
		if err != nil {
			return err
		}
		wop := radosclient.NewWriteOp()
		wop.AssertVersion(ver)
		version.Inc(wop, s.release)
		name := normalName(o.pool, o.oid)
		err = s.sysobj.run(ctx, o, name, wop)
		if err == nil {
			s.sysobj.invalidate(ctx, o, name)
			return nil
		}
		if !radosclient.ReplyVersion(err) {
			return mapUserErr(err)
		}
	}
	return fmt.Errorf("user %s keeps changing: %w", id, op.ErrConcurrentModification)
}

// ownerEntryWrite is a write of a change's into an owner's list: the bucket it
// was for, whether it was made, and the entry of another instance it wrote over,
// nil for none.
type ownerEntryWrite struct {
	owner meta.Owner
	b     meta.BucketID
	made  bool
	over  *user.BucketEntry
}

// enterOwner has owner's list name b before a record of b names owner, and
// answers what it wrote, for leaveOwner. The entry carries b's id, or with
// unvouched none: such an entry names the bucket and does not vouch for it to
// the removal of an empty one (refuseOtherNames). One that names b already is
// written again as it is, which moves the list's version: a change to the same
// owner that is refused, or a removal of the name, then finds that this one rests
// on the entry too (dropEntry).
//
// With free, b's name has no entry point, and an entry of another instance may be
// that of a creation under way: that is ErrConcurrentModification while it is
// young, and is ended else (EndCreation). An owner who is gone is ErrNoSuchUser,
// read once the entry is there: from then on a removal of theirs finds it.
func (s *Store) enterOwner(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time, unvouched, free bool) (ownerEntryWrite, error) {
	w := ownerEntryWrite{owner: owner, b: b}
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return w, err
	}
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, b.Name)
		if err != nil {
			return w, err
		}
		if len(l.mark) > 0 {
			err = s.keepOwner(ctx, owner)
			if err != nil {
				return w, err
			}
			continue
		}
		ent := user.BucketEntry{Bucket: clsBucket(b), CreationTime: s.createdOr(created)}
		if unvouched {
			ent.Bucket.BucketID = ""
		}
		switch {
		case l.ent == nil:
		case l.ent.Bucket.BucketID == b.ID || unvouched && l.ent.Bucket.BucketID == "":
			ent = user.BucketEntry{Bucket: l.ent.Bucket, CreationTime: l.ent.CreationTime}
		case l.ent.Bucket.BucketID != "":
			if free {
				err = s.endListed(ctx, owner, meta.BucketID{Tenant: b.Tenant, Name: b.Name, ID: l.ent.Bucket.BucketID, Marker: l.ent.Bucket.Marker})
				if err != nil {
					return w, err
				}
			}
			w.over = l.ent
		}
		wop := radosclient.NewWriteOp()
		if l.there {
			wop.AssertVersion(l.at)
		} else {
			wop.Create(true)
		}
		user.SetBucketsInfo(wop, []user.BucketEntry{ent}, true, s.sysobj.now(), s.release)
		_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
		if radosclient.ReplyVersion(err) {
			continue
		}
		if err != nil {
			return w, err
		}
		w.made = true
		if owner.User == nil {
			return w, nil
		}
		if _, _, err := s.readUser(ctx, *owner.User, true); err != nil {
			s.leaveOwner(ctx, w)
			return w, err
		}
		return w, nil
	}
	return w, fmt.Errorf("the bucket list of %s keeps changing: %w", owner, op.ErrConcurrentModification)
}

// endListed ends the creation of b, which owner's list names under a name without
// an entry point, for a change that is to have the name. A young one is
// ErrConcurrentModification.
func (s *Store) endListed(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	rec, err := s.GetBucketInstanceUncached(ctx, b)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		return nil
	case err != nil:
		return err
	case virgin(rec) && s.sysobj.now().Sub(rec.Info.CreationTime.Time) < aheadLife:
		return fmt.Errorf("bucket %s is being created: %w", b.Name, op.ErrConcurrentModification)
	}
	_, err = s.EndCreation(ctx, owner, b)
	return err
}

// leaveOwner takes back what enterOwner wrote, of a change that then wrote no
// record (dropEntry). A failure is logged: the change's note stays, and settles
// it (listchange.go). It reports whether nothing failed.
func (s *Store) leaveOwner(ctx context.Context, w ownerEntryWrite) bool {
	if !w.made {
		return true
	}
	if err := s.dropEntry(ctx, w.owner, w.b, w.over); err != nil {
		logChange(ctx, slog.LevelWarn, "leaving a bucket another owner holds in the list of the owner a refused change was for",
			slog.String("bucket", w.b.Name), slog.String("owner", w.owner.String()), slog.Any("error", err))
		return false
	}
	return true
}

// dropEntry takes b's entry, with its id or without one, off owner's list unless
// a record gives owner the bucket: the entry point of its name, whichever
// instance it loads, or b's instance. over, when not nil, takes the entry's place.
//
// A change that is giving b to owner has read the instance before it wrote the
// list, which this read before it writes the instance. So that change fails its
// own write of the instance, or wrote the list later, which fails the removal
// here, or has written the instance already, which this finds. A bucket another
// rename holds refuses every such change, and is not written.
func (s *Store) dropEntry(ctx context.Context, owner meta.Owner, b meta.BucketID, over *user.BucketEntry) error {
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, b.Name)
		if err != nil || l.ent == nil || l.ent.Bucket.BucketID != "" && l.ent.Bucket.BucketID != b.ID {
			return err
		}
		held, err := s.heldFor(ctx, owner, b)
		switch {
		case errors.Is(err, op.ErrConcurrentModification):
			continue
		case err != nil || held:
			return err
		}
		if err := s.swapEntry(ctx, owner, b, over, l.at); !radosclient.ReplyVersion(err) {
			return err
		}
	}
	return fmt.Errorf("the bucket list of %s keeps changing: %w", owner, op.ErrConcurrentModification)
}

// takeBack takes the entry that a creation of b wrote off owner's list again, or
// puts over, the one it wrote that over, in its place. An entry of another id is
// not the creation's any more, and stays. What the name loads is not asked: a
// bucket of owner's that the list lacked before was kept off it (restoreEntry).
func (s *Store) takeBack(ctx context.Context, owner meta.Owner, b meta.BucketID, over *user.BucketEntry) error {
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, b.Name)
		if err != nil || l.ent == nil || l.ent.Bucket.BucketID != b.ID {
			return err
		}
		if err := s.swapEntry(ctx, owner, b, over, l.at); !radosclient.ReplyVersion(err) {
			return err
		}
	}
	return fmt.Errorf("the bucket list of %s keeps changing: %w", owner, op.ErrConcurrentModification)
}

// dropNameless is dropEntry for a bucket whose name has gone: the entry goes though
// the instance is still owner's. The list is read before the name, and whoever
// gives the name back writes the list once more after it, so the entry of a name
// that is there stays.
func (s *Store) dropNameless(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, b.Name)
		if err != nil || l.ent == nil || l.ent.Bucket.BucketID != "" && l.ent.Bucket.BucketID != b.ID {
			return err
		}
		_, err = s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
		if err == nil {
			return s.dropEntry(ctx, owner, b, nil)
		}
		if !errors.Is(err, op.ErrNoSuchBucket) {
			return err
		}
		if err := s.takeEntry(ctx, owner, b, l.at); !radosclient.ReplyVersion(err) {
			return err
		}
	}
	return fmt.Errorf("the bucket list of %s keeps changing: %w", owner, op.ErrConcurrentModification)
}

// swapEntry takes the entry of b's name off owner's list, or has over take its
// place, while the list is at the version at. A change that took over's bucket
// from owner meanwhile found no entry of it to remove, so the records are asked
// once over is back.
func (s *Store) swapEntry(ctx context.Context, owner meta.Owner, b meta.BucketID, over *user.BucketEntry, at uint64) error {
	if over == nil {
		return s.takeEntry(ctx, owner, b, at)
	}
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	wop := radosclient.NewWriteOp()
	wop.AssertVersion(at)
	user.SetBucketsInfo(wop, []user.BucketEntry{*over}, true, s.sysobj.now(), s.release)
	_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	if err != nil {
		return err
	}
	back := meta.BucketID{Tenant: b.Tenant, Name: b.Name, ID: over.Bucket.BucketID, Marker: over.Bucket.Marker}
	err = s.dropEntry(ctx, owner, back, nil)
	if radosclient.ReplyVersion(err) {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	return err
}

// heldFor reports whether a record gives owner the bucket of b's name or b's
// instance, and moves the version of an instance that does not on, which is
// ErrConcurrentModification when another write has.
func (s *Store) heldFor(ctx context.Context, owner meta.Owner, b meta.BucketID) (bool, error) {
	e, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
	case err != nil:
		return false, err
	case e.ep.Owner.String() == owner.String():
		return true, nil
	case e.ep.Bucket.ID != b.ID:
		// Another owner's bucket has the name, and b can have it no more.
		return false, nil
	}
	rec, err := s.GetBucketInstanceUncached(ctx, b)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		return false, nil
	case err != nil:
		return false, err
	case rec.Info.Owner.String() == owner.String():
		return true, nil
	case rec.Version.Ver == 0:
		return false, nil
	}
	if _, live, lerr := s.liveRename(ctx, rec); lerr != nil || live {
		return false, lerr
	}
	return false, ignoring(mapBucketErr(s.touchInstance(ctx, rec)), op.ErrNoSuchBucket)
}

// touchInstance writes rec's instance as it is, under the version rec holds, so
// that whatever read it before fails its guarded write.
func (s *Store) touchInstance(ctx context.Context, rec *op.BucketRecord) error {
	return s.sysobj.setAttrs(ctx, s.instanceObj(rec.Info.Bucket), nil, nil, false, &objv{read: rec.Version})
}

// ownerLists is the list of each of owners as it stands before a change writes
// the instance of b, for unlinkBefore.
func (s *Store) ownerLists(ctx context.Context, owners []string, b meta.BucketID) (map[string]listRead, error) {
	lists := make(map[string]listRead, len(owners))
	for _, o := range owners {
		l, err := s.readList(ctx, meta.ParseOwner(o), b.Name)
		if err != nil {
			return nil, op.FromRADOS(err, op.ScopeBucket)
		}
		lists[o] = l
	}
	return lists, nil
}

// unlinkBefore takes b off the lists of owners, whom a change has taken it from,
// each at the version it had before the change wrote the instance: a change that
// gives it back to one of them wrote the list since, or has lost the instance.
// One whose list has moved, or did not name b, is dropEntry's.
func (s *Store) unlinkBefore(ctx context.Context, lists map[string]listRead, owners []string, b meta.BucketID) error {
	for _, o := range owners {
		owner, l := meta.ParseOwner(o), lists[o]
		var err error
		taken := false
		if l.ent != nil && (l.ent.Bucket.BucketID == b.ID || l.ent.Bucket.BucketID == "") {
			err = s.takeEntry(ctx, owner, b, l.at)
			taken = !radosclient.ReplyVersion(err)
		}
		if !taken {
			err = s.dropEntry(ctx, owner, b, nil)
		}
		if err != nil {
			return op.FromRADOS(err, op.ScopeBucket)
		}
	}
	return nil
}

// unvouch takes b's id out of owner's entry for it, which then names the bucket
// for owner without vouching for it to the removal of an empty one
// (refuseOtherNames).
func (s *Store) unvouch(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	pool, oid, err := s.ownerBucketsPool(ctx, owner)
	if err != nil {
		return err
	}
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, b.Name)
		if err != nil || l.ent == nil || l.ent.Bucket.BucketID != b.ID {
			return err
		}
		named := l.ent.Bucket
		named.BucketID = ""
		wop := radosclient.NewWriteOp()
		wop.AssertVersion(l.at)
		user.SetBucketsInfo(wop, []user.BucketEntry{{Bucket: named, CreationTime: l.ent.CreationTime}}, true, s.sysobj.now(), s.release)
		if _, err := pool.Write(ctx, oid, wop, radosclient.OpFlagNone); !radosclient.ReplyVersion(err) {
			return err
		}
	}
	return fmt.Errorf("the bucket list of %s keeps changing: %w", owner, op.ErrConcurrentModification)
}

// createdOr is created, or the clock's time for none.
func (s *Store) createdOr(created time.Time) time.Time {
	if created.IsZero() {
		return s.sysobj.now()
	}
	return created
}

// markList marks id's list for a removal of the user and answers the mark.
// It makes a list where there is none, as a change under way may be about to.
func (s *Store) markList(ctx context.Context, id meta.UserID) ([]byte, error) {
	pool, oid, err := s.ownerBucketsPool(ctx, meta.UserOwner(id))
	if err != nil {
		return nil, err
	}
	mark := []byte(newWriteVersion().Tag)
	wop := radosclient.NewWriteOp()
	wop.Create(false)
	wop.SetXattr(op.RemovingAttr, mark)
	if _, err := pool.Write(ctx, oid, wop, radosclient.OpFlagNone); err != nil {
		return nil, mapUserErr(err)
	}
	return mark, nil
}

// unmarkList clears the mark of a removal of id that is refused, so that the
// user's next bucket does not have to. A failure is logged.
func (s *Store) unmarkList(ctx context.Context, id meta.UserID, mark []byte) {
	ctx, cancel := s.settling(ctx)
	defer cancel()
	if err := s.clearMark(ctx, id, mark); err != nil {
		slog.WarnContext(ctx, "leaving a refused removal's mark on the user's bucket list", slog.String("user", id.String()), slog.Any("error", err))
	}
}

// clearMark takes mark off id's list. One that is another removal's by now stays.
func (s *Store) clearMark(ctx context.Context, id meta.UserID, mark []byte) error {
	pool, oid, err := s.ownerBucketsPool(ctx, meta.UserOwner(id))
	if err != nil {
		return err
	}
	wop := radosclient.NewWriteOp()
	wop.CmpXattr(op.RemovingAttr, radosclient.CmpEQ, mark)
	wop.RmXattr(op.RemovingAttr)
	if _, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone); radosclient.ReplyVersion(err) {
		return nil
	}
	return err
}

// refuseHeld is ErrBucketAlreadyExists, with the bucket's name, while a record
// of a bucket id's list names, by its entry point or by its instance, names id.
// With touch it moves the version of every other bucket's instance on: a change
// that gives the bucket to the user, and read it before its entry got into the
// list, then fails (ownermark.go).
func (s *Store) refuseHeld(ctx context.Context, id meta.UserID, touch bool) error {
	owner := meta.UserOwner(id)
	ents, _, _, err := s.ListUserBuckets(ctx, owner, "", math.MaxInt32)
	if err != nil {
		return mapUserErr(err)
	}
	for i := range ents {
		if err := s.refuseHeldBucket(ctx, owner, ents[i].Bucket, touch); err != nil {
			return err
		}
	}
	return nil
}

// refuseHeldBucket is refuseHeld for the bucket an entry names.
func (s *Store) refuseHeldBucket(ctx context.Context, owner meta.Owner, listed meta.BucketID, touch bool) error {
	for range maxMarkRounds {
		b, named := listed, ""
		e, err := s.readEntryPointFrom(ctx, listed.Tenant, listed.Name, true)
		switch {
		case err == nil:
			b, named = e.ep.Bucket, e.ep.Owner.String()
		case !errors.Is(err, op.ErrNoSuchBucket):
			return err
		}
		held := ""
		rec, err := s.GetBucketInstanceUncached(ctx, b)
		switch {
		case err == nil:
			held = rec.Info.Owner.String()
		case !errors.Is(err, op.ErrNoSuchBucket):
			return err
		}
		if named == "" && held == owner.String() {
			// A creation holds nobody's removal back.
			var ended bool
			ended, err = s.EndCreation(ctx, owner, b)
			if err != nil {
				return err
			}
			if ended {
				return nil
			}
		}
		if named == owner.String() || held == owner.String() {
			return fmt.Errorf("removing user %s, whom bucket %s names as its owner (instance: %q, entry point: %q; a link of the bucket makes the two agree): %w",
				owner, listed.Name, held, named, op.ErrBucketAlreadyExists)
		}
		if !touch || rec == nil || rec.Version.Ver == 0 {
			return nil
		}
		err = s.touchInstance(ctx, rec)
		if !radosclient.ReplyVersion(err) {
			return mapBucketErr(err)
		}
	}
	return fmt.Errorf("bucket %s keeps changing: %w", listed.Name, op.ErrConcurrentModification)
}

// dropMarkedList deletes the list of a user who is gone, while it carries mark
// and as it was read. One that names a bucket whose record names the user, which
// a radosgw beside this removal can leave, stays for a user made again. With keep
// the list stays whatever it names, without the mark. The user is gone by then,
// so a failure is logged.
func (s *Store) dropMarkedList(ctx context.Context, id meta.UserID, mark []byte, keep bool) {
	if err := s.tryDropMarkedList(ctx, id, mark, keep); err != nil {
		slog.WarnContext(ctx, "leaving the bucket list of a removed user", slog.String("user", id.String()), slog.Any("error", err))
	}
}

func (s *Store) tryDropMarkedList(ctx context.Context, id meta.UserID, mark []byte, keep bool) error {
	if keep {
		return s.clearMark(ctx, id, mark)
	}
	owner := meta.UserOwner(id)
	for range maxMarkRounds {
		l, err := s.readList(ctx, owner, "")
		if err != nil || !l.there || !bytes.Equal(l.mark, mark) {
			return err
		}
		err = s.refuseHeld(ctx, id, false)
		if err != nil {
			return err
		}
		err = s.sysobj.removeAt(ctx, s.ownerBucketsObj(owner), l.at)
		if !radosclient.ReplyVersion(err) {
			return err
		}
	}
	return fmt.Errorf("it keeps changing: %w", op.ErrConcurrentModification)
}
