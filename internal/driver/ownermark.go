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

// ownerEntryWrite is a write of a change's into an owner's list: whether it was
// made, and the version RADOS then keeps for the list.
type ownerEntryWrite struct {
	owner meta.Owner
	b     meta.BucketID
	made  bool
	at    uint64
}

// enterOwner has owner's list name b before a record of b names owner, and
// answers what it wrote, for leaveOwner. The entry carries b's id, or with
// unvouched none: such an entry names the bucket and does not vouch for it to
// the removal of an empty one (refuseOtherNames). One that names b already
// stays as it is, but with fresh, of a name that had no entry point, one without
// an id is written again: a removal of the name that left it may be about to
// take it (RemoveDanglingEntryPoint). An owner who is gone is ErrNoSuchUser, read once the entry is
// there: from then on a removal of theirs finds it.
func (s *Store) enterOwner(ctx context.Context, owner meta.Owner, b meta.BucketID, created time.Time, unvouched, fresh bool) (ownerEntryWrite, error) {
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
		left := unvouched && l.ent != nil && l.ent.Bucket.BucketID == ""
		if l.ent == nil || l.ent.Bucket.BucketID != b.ID && (!left || fresh) {
			named := clsBucket(b)
			if unvouched {
				named.BucketID = ""
			}
			wop := radosclient.NewWriteOp()
			if l.there {
				wop.AssertVersion(l.at)
			} else {
				wop.Create(true)
			}
			user.SetBucketsInfo(wop, []user.BucketEntry{{Bucket: named, CreationTime: s.createdOr(created)}}, true, s.sysobj.now(), s.release)
			w.at, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
			if radosclient.ReplyVersion(err) {
				continue
			}
			if err != nil {
				return w, err
			}
			w.made = !left
		}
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

// leaveOwner takes back what enterOwner wrote, of a change that then wrote no
// record. It does so only while nothing else has written the list: another
// change to the same owner rests on the entry too. An entry left of a bucket
// another holds gives nothing, so what fails is logged.
func (s *Store) leaveOwner(ctx context.Context, w ownerEntryWrite) {
	if !w.made {
		return
	}
	pool, oid, err := s.ownerBucketsPool(ctx, w.owner)
	if err == nil {
		wop := radosclient.NewWriteOp()
		wop.AssertVersion(w.at)
		user.RemoveBucket(wop, clsBucket(w.b), s.release)
		_, err = pool.Write(ctx, oid, wop, radosclient.OpFlagNone)
	}
	if err != nil {
		slog.WarnContext(ctx, "leaving a bucket another owner holds in the list of the owner a refused change was for",
			slog.String("bucket", w.b.Name), slog.String("owner", w.owner.String()), slog.Any("error", err))
	}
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
		if named == "" && held == owner.String() && s.sysobj.now().Sub(rec.Info.CreationTime.Time) >= op.RemovalClaimLife {
			// What a creation that stopped left holds nobody's removal back.
			var gone bool
			gone, err = s.neverMade(ctx, owner, b)
			if err != nil {
				return err
			}
			if gone {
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
		err = s.sysobj.setAttrs(ctx, s.instanceObj(b), nil, nil, false, &objv{read: rec.Version})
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
