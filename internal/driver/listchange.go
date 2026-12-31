package driver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A creation and a change of a bucket's owner or name write the owner's list
// before the records (ownermark.go), so one that stops in between leaves an entry
// that names no bucket, on which a suspension of the owner by radosgw fails. Each
// therefore notes itself first in one object of rgw-go's own, and takes the note
// out once the list and the records agree. Every gateway goes over the notes each
// minute and settles those older than aheadLife, over again until they are
// listChangeKeep old. radosgw keeps no such object
// (docs/rados-format-opportunities.md).

// listChange is the note of a change that enters Owner's list with the bucket ID
// under the key Name. Moved tells a change of owner or name from a creation: From
// are then the owners it takes the bucket from, and Old the key it renames.
type listChange struct {
	Owner string    `json:"owner"`
	Name  string    `json:"name"`
	ID    string    `json:"id"`
	Moved bool      `json:"moved,omitempty"`
	From  []string  `json:"from,omitempty"`
	Old   string    `json:"old,omitempty"`
	Time  time.Time `json:"time"`
}

const (
	listChangeOID = "list-changes"
	// listChangePage is how many notes one read takes.
	listChangePage = 1000
	// listChangeEvery is the time between two passes over the notes.
	listChangeEvery = time.Minute
	// listChangeKeep is the age up to which a note stays though its change was
	// settled. The change may only be slow, and what it writes next is then settled
	// by a later pass, even when its gateway dies first.
	listChangeKeep = op.RemovalClaimLife
	// listChangeGiveUp is the age at which a note that cannot be settled is
	// dropped, with an error in the log.
	listChangeGiveUp = time.Hour
	// listChangeSay is how long a note that cannot be settled is not logged again.
	listChangeSay = 10 * time.Minute
)

// errNoteStays marks the failure to settle a note, which settleNote has logged.
var errNoteStays = errors.New("a change of a bucket list stays unsettled")

// listChangePool is where the notes are: beside the domain root, as the bucket
// claims are, in a namespace no listing of radosgw's meets.
func (s *Store) listChangePool(ctx context.Context) (radosclient.Pool, error) {
	root := s.zone.Params.DomainRoot
	return s.pools.get(ctx, meta.Pool{Name: root.Name, NS: root.NS + radosclient.ListChangeNSSuffix})
}

// changeNote is a change's note while the change runs. Every way out of the change
// ends it: done once nothing is left to settle, else left, which writes the note
// anew, as a pass may have taken it for that of a change that stopped.
//
// A pass that carries a change on hands it the note it is settling, held, which is
// then the only one: a note of its own for each try would double the notes of a
// change that keeps failing. Whether a held one goes, and when, is the pass's.
type changeNote struct {
	s    *Store
	key  string
	c    listChange
	gone bool
	held bool
	// other is the version of the bucket's instance under the name that the rename
	// carried on under this note does not start from, as the pass judged it, nil for
	// none.
	other *meta.ObjVersion
}

// noteChange notes c, under held when that is not nil.
func (s *Store) noteChange(ctx context.Context, c listChange, held *changeNote) (*changeNote, error) {
	if held != nil {
		err := held.widen(ctx, c)
		return held, err
	}
	n := &changeNote{s: s, key: randAlnum(writeTagLen), c: c}
	err := n.write(ctx)
	return n, err
}

// widen has n name every owner c names too, as c may stop where only n tells of
// them. n keeps its time, and is written only when it lacked one.
func (n *changeNote) widen(ctx context.Context, c listChange) error {
	from := movedFrom(append(append(slices.Clone(n.c.From), c.From...), c.Owner), meta.ParseOwner(n.c.Owner))
	if slices.Equal(from, n.c.From) {
		return nil
	}
	n.c.From = from
	return n.put(ctx)
}

// write stores n with the time it has now.
func (n *changeNote) write(ctx context.Context) error {
	n.c.Time = n.s.sysobj.now().UTC()
	return n.put(ctx)
}

func (n *changeNote) put(ctx context.Context) error {
	val, err := json.Marshal(n.c)
	if err != nil {
		return err
	}
	pool, err := n.s.listChangePool(ctx)
	if err != nil {
		return op.FromRADOS(err, op.ScopeBucket)
	}
	wop := radosclient.NewWriteOp()
	wop.OmapSet(map[string][]byte{n.key: val})
	_, err = pool.Write(ctx, listChangeOID, wop, radosclient.OpFlagNone)
	return op.FromRADOS(err, op.ScopeBucket)
}

// done takes n out.
func (n *changeNote) done(ctx context.Context) {
	if n == nil || n.gone || n.held {
		return
	}
	n.gone = true
	n.s.changeDone(ctx, n.key)
}

// left has n be there, as young as if the change had begun now, unless it is done.
func (n *changeNote) left(ctx context.Context) {
	if n == nil || n.gone || n.held {
		return
	}
	ctx, cancel := n.s.settling(ctx)
	defer cancel()
	if err := n.write(ctx); err != nil {
		slog.WarnContext(ctx, "could not note again a change of a bucket list that leaves something", slog.String("bucket", n.c.Name),
			slog.String("owner", n.c.Owner), slog.Any("error", err))
	}
}

// changeDone takes the note at key out. One that stays is settled later, so a
// failure is logged.
func (s *Store) changeDone(ctx context.Context, key string) {
	ctx, cancel := s.settling(ctx)
	defer cancel()
	pool, err := s.listChangePool(ctx)
	if err == nil {
		wop := radosclient.NewWriteOp()
		wop.OmapRmKeys([]string{key})
		_, err = pool.Write(ctx, listChangeOID, wop, radosclient.OpFlagNone)
	}
	if err != nil {
		slog.WarnContext(ctx, "leaving the note of a finished change of a bucket list", slog.Any("error", err))
	}
}

// runListChanges is the worker that settles the notes of changes that stopped.
func (s *Store) runListChanges(ctx context.Context) error {
	t := s.newTicker(listChangeEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C():
			if err := s.settleListChanges(ctx); err != nil && !errors.Is(err, errNoteStays) && ctx.Err() == nil {
				slog.WarnContext(ctx, "could not go over the notes of every stopped change of a bucket list", slog.Any("error", err))
			}
		}
	}
}

// settleListChanges is one pass of runListChanges. A note that fails stays for
// the next pass, and the last failure is the answer.
func (s *Store) settleListChanges(ctx context.Context) error {
	pool, err := s.listChangePool(ctx)
	if err != nil {
		return err
	}
	var last error
	after := ""
	seen := map[string]bool{}
	for {
		rop := radosclient.NewReadOp()
		page := rop.OmapGetVals(after, "", listChangePage)
		if _, err := pool.Read(ctx, listChangeOID, rop, radosclient.OpFlagNone); err != nil {
			if errors.Is(err, radosclient.ErrNotFound) {
				break
			}
			return err
		}
		for key, val := range page.Values {
			after = max(after, key)
			seen[key] = true
			if err := s.settleNote(ctx, key, val); err != nil {
				last = err
			}
		}
		if len(page.Values) == 0 || !page.More {
			break
		}
	}
	s.said.keep(seen)
	return last
}

// saidNotes are the notes this gateway has logged as unsettled, and when, by which
// it says so once in a while and not each minute.
type saidNotes struct {
	mu sync.Mutex
	at map[string]time.Time
}

// lately reports whether key was logged within listChangeSay of now.
func (n *saidNotes) lately(key string, now time.Time) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	at, ok := n.at[key]
	return ok && now.Sub(at).Abs() < listChangeSay
}

func (n *saidNotes) say(key string, now time.Time) {
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.at == nil {
		n.at = map[string]time.Time{}
	}
	n.at[key] = now
}

// keep forgets every note but those there.
func (n *saidNotes) keep(there map[string]bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	maps.DeleteFunc(n.at, func(key string, _ time.Time) bool { return !there[key] })
}

// quietKey marks the context of a settling whose failure was logged lately.
type quietKey struct{}

// logChange logs what a change of a bucket's list met, but not each minute that a
// pass meets it again.
func logChange(ctx context.Context, level slog.Level, msg string, attrs ...any) {
	if ctx.Value(quietKey{}) == nil {
		slog.Log(ctx, level, msg, attrs...) //nolint:sloglint // each caller's is a literal
	}
}

// settleNote settles the change that val notes, once it is old enough, and takes
// the note out when it is listChangeKeep old.
func (s *Store) settleNote(ctx context.Context, key string, val []byte) error {
	var c listChange
	if err := json.Unmarshal(val, &c); err != nil {
		slog.ErrorContext(ctx, "dropping a note of a bucket list's change that does not decode", slog.Any("error", err))
		s.changeDone(ctx, key)
		return nil
	}
	now := s.sysobj.now()
	age := now.Sub(c.Time).Abs()
	if age < aheadLife {
		return nil
	}
	said := s.said.lately(key, now)
	sctx := ctx
	if said {
		sctx = context.WithValue(ctx, quietKey{}, true)
	}
	err := s.settleChange(sctx, &changeNote{s: s, key: key, c: c, held: true})
	if err == nil && age < listChangeKeep {
		return nil
	}
	if err != nil && age < listChangeGiveUp {
		if !said && ctx.Err() == nil {
			slog.WarnContext(ctx, "could not settle a stopped change of a bucket's owner or name; it is tried again each minute",
				slog.String("bucket", c.Name), slog.String("instance", c.ID), slog.String("owner", c.Owner), slog.Any("error", err))
			s.said.say(key, now)
		}
		return fmt.Errorf("%w: bucket %s in the list of %s: %w", errNoteStays, c.Name, c.Owner, err)
	}
	if err != nil {
		slog.ErrorContext(ctx, "giving up on a stopped change of a bucket's owner or name; send it again",
			slog.String("bucket", c.Name), slog.String("instance", c.ID), slog.String("owner", c.Owner), slog.Any("error", err))
	}
	s.changeDone(ctx, key)
	return nil
}

// settleChange has the lists of the owners n is about agree with the records. A
// creation without its entry point is ended. A change of owner or name that left
// the bucket without a name that loads it is carried on under n, as an operator's
// retry of it would. The records may have moved on since n was written, so each
// step goes by what they say now, and the bucket stays with the owner it has.
func (s *Store) settleChange(ctx context.Context, n *changeNote) error {
	c := n.c
	owner := meta.ParseOwner(c.Owner)
	tenant, name, ok := entryPointKey(c.Name)
	if !ok {
		return nil
	}
	b := meta.BucketID{Tenant: tenant, Name: name, ID: c.ID, Marker: c.ID}
	if !c.Moved {
		if _, err := s.EndCreation(ctx, owner, b); err != nil {
			return err
		}
		return s.agree(ctx, owner, b)
	}
	names := []meta.BucketID{b}
	if c.Old != "" {
		old := b
		old.Tenant, old.Name, _ = entryPointKey(c.Old)
		if err := s.finishRename(ctx, n, old, b); err != nil {
			return err
		}
		names = append(names, old)
	}
	if err := s.nameAgain(ctx, n, owner, b); err != nil {
		return err
	}
	for i := range names {
		if err := s.finishLink(ctx, n, names[i]); err != nil {
			return err
		}
	}
	for _, o := range append([]string{c.Owner}, c.From...) {
		if err := s.agreeAll(ctx, meta.ParseOwner(o), names); err != nil {
			return err
		}
	}
	return nil
}

// agreeAll is agree for each of names, a bucket's. A list has one entry of a name,
// whichever tenant that is in, so of two names that are alike the one an entry
// point gives owner decides, and the other is not asked.
func (s *Store) agreeAll(ctx context.Context, owner meta.Owner, names []meta.BucketID) error {
	if len(names) == 2 && names[0].Name == names[1].Name {
		for i := range names {
			e, err := s.readEntryPointFrom(ctx, names[i].Tenant, names[i].Name, true)
			if err == nil && e.ep.Bucket.ID == names[i].ID && e.ep.Owner.String() == owner.String() {
				return s.agree(ctx, owner, names[i])
			}
			if err != nil && !errors.Is(err, op.ErrNoSuchBucket) {
				return err
			}
		}
	}
	for i := range names {
		if err := s.agree(ctx, owner, names[i]); err != nil {
			return err
		}
	}
	return nil
}

// finishRename carries on the rename of a bucket from old to b that note is of,
// once it has marked an instance, and gives back the name of one that stopped
// before.
//
// A mark comes with the rename's owner, so an instance that has the mark and another
// owner was given away since, by a radosgw, which keeps the mark. A pass takes no
// bucket back from whoever has it so. One given away by its new name is finished for
// the owner it has there; one given away by its old name stays there, and what the
// rename wrote under the new one goes (undoRename). One given away by both, to two
// owners, or by its old name while the new one's instance is not the rename's, is
// an operator's to settle.
//
// A rename finished for another than it began for marks the instances anew, with the
// owner before among those it takes the bucket from, so of two marks the one that
// names more of them is the later.
func (s *Store) finishRename(ctx context.Context, note *changeNote, old, b meta.BucketID) error {
	was, wasBy, err := s.renamed(ctx, note, old, b)
	if err != nil {
		return err
	}
	now, nowBy, err := s.renamed(ctx, note, b, b)
	if err != nil {
		return err
	}
	rec, by, other := was, wasBy, now
	if by == nil || nowBy != nil && len(nowBy.From) > len(by.From) {
		rec, by, other = now, nowBy, was
	}
	if by == nil {
		return s.freeName(ctx, b)
	}
	owner := by.Owner
	// One without a mark is as the rename found it, or was given away since.
	lost := func(rec *op.BucketRecord, mark *op.RenameIntent, had []string) bool {
		if rec == nil {
			return false
		}
		has := rec.Info.Owner.String()
		if mark != nil {
			return has != mark.Owner
		}
		return has != owner && !slices.Contains(had, has)
	}
	wasLost, nowLost := lost(was, wasBy, by.From), lost(now, nowBy, by.Held)
	switch {
	case wasLost && by == wasBy && !nowLost && (now == nil || nowBy != nil):
		return s.undoRename(ctx, was, now, b)
	case wasLost && (!nowLost || was.Info.Owner.String() != now.Info.Owner.String()):
		return fmt.Errorf("bucket %s was given to %s since its rename to %s for %s began: %w", nameOf(old), was.Info.Owner, nameOf(b), owner, op.ErrConcurrentModification)
	case nowLost:
		owner = now.Info.Owner.String()
	}
	note.other = versionOf(other)
	return s.carryOn(ctx, note, rec, meta.ParseOwner(owner), &b)
}

// renamed is the instance under name of a bucket that note's rename moves to b, nil
// for none, and the rename when that has marked it.
func (s *Store) renamed(ctx context.Context, note *changeNote, name, b meta.BucketID) (*op.BucketRecord, *op.RenameIntent, error) {
	rec, err := s.GetBucketInstanceUncached(ctx, name)
	if err != nil {
		return nil, nil, ignoring(err, op.ErrNoSuchBucket)
	}
	i, live, err := s.liveRename(ctx, rec)
	if err != nil {
		return nil, nil, err
	}
	// A pass that finished it for another has noted whom.
	if !live || i.DstTenant != b.Tenant || i.DstName != b.Name || i.Owner != note.c.Owner && !slices.Contains(note.c.From, i.Owner) {
		return rec, nil, nil
	}
	return rec, &i, nil
}

// undoRename takes back a rename to b of the bucket was, which another owner has
// been given by its old name since: now, the instance the rename wrote under b, nil
// for none, then the mark on was, and then b's entry point. While that is there
// nobody else has the name, and one that a pass which stops leaves is found without
// a mark (finishRename).
func (s *Store) undoRename(ctx context.Context, was, now *op.BucketRecord, b meta.BucketID) error {
	if now != nil {
		if err := s.removeInstance(ctx, b, &objv{read: now.Version}); err != nil {
			return err
		}
	}
	cur := *was
	cur.Attrs = maps.Clone(was.Attrs)
	delete(cur.Attrs, op.RenameIntentAttr)
	if err := s.PutBucketInfo(ctx, &cur); err != nil {
		return err
	}
	slog.WarnContext(ctx, "took back a bucket rename that stopped, as the bucket was given to another owner by its old name since",
		slog.String("bucket", nameOf(was.Info.Bucket)), slog.String("new_name", nameOf(b)), slog.String("owner", was.Info.Owner.String()))
	return s.freeName(ctx, b)
}

// freeName gives back b's name when a rename that stopped before it marked an
// instance has reserved it.
func (s *Store) freeName(ctx context.Context, b meta.BucketID) error {
	err := s.RemoveDanglingEntryPoint(ctx, b.Tenant, b.Name)
	if errors.Is(err, op.ErrRenamePending) {
		return err
	}
	return ignoring(ignoring(err, op.ErrConcurrentModification), op.ErrNoSuchBucket)
}

// nameAgain gives b, whose instance is owner's, the name that a link of it by its
// id stopped before it wrote.
func (s *Store) nameAgain(ctx context.Context, note *changeNote, owner meta.Owner, b meta.BucketID) error {
	_, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	if !errors.Is(err, op.ErrNoSuchBucket) {
		return err
	}
	rec, err := s.GetBucketInstanceUncached(ctx, b)
	if err != nil || rec.Info.Owner.String() != owner.String() {
		return ignoring(err, op.ErrNoSuchBucket)
	}
	return s.carryOn(ctx, note, rec, owner, nil)
}

// finishLink has b's entry point name the owner of its instance. The instance
// decides: a link or a chown that stopped gave it to its owner before the entry
// point. A rename, and a chown of radosgw's, write the entry point first, so either
// that stopped there, or that runs and then fails at the instance, has left its
// owner in the entry point of a bucket that is another's.
func (s *Store) finishLink(ctx context.Context, note *changeNote, b meta.BucketID) error {
	e, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	if err != nil {
		return ignoring(err, op.ErrNoSuchBucket)
	}
	if e.ep.Bucket.ID != b.ID {
		return nil
	}
	rec, err := s.GetBucketInstanceUncached(ctx, b)
	if err != nil {
		return ignoring(err, op.ErrNoSuchBucket)
	}
	has := rec.Info.Owner
	if e.ep.Owner.String() == has.String() {
		return nil
	}
	rec.Info.Owner = e.ep.Owner
	return s.chownBucket(ctx, rec, has, "", note)
}

// carryOn sends the change of rec's bucket to owner again, under note.
func (s *Store) carryOn(ctx context.Context, note *changeNote, rec *op.BucketRecord, owner meta.Owner, newName *meta.BucketID) error {
	display := ""
	if owner.User != nil {
		u, err := s.GetUserUncached(ctx, *owner.User)
		if err != nil {
			return err
		}
		display = u.Info.DisplayName
	} else {
		a, err := s.GetAccount(ctx, owner.Account)
		if err != nil {
			return err
		}
		display = a.Info.Name
	}
	return s.changeBucketOwner(ctx, rec, owner, display, newName, note)
}

// agree has owner's list name the bucket b's name loads when that is owner's, and
// b no longer when no record gives it to owner. An entry point of b's whose
// instance EndCreation took goes.
func (s *Store) agree(ctx context.Context, owner meta.Owner, b meta.BucketID) error {
	e, err := s.readEntryPointFrom(ctx, b.Tenant, b.Name, true)
	switch {
	case errors.Is(err, op.ErrNoSuchBucket):
		return s.dropEntry(ctx, owner, b, nil)
	case err != nil:
		return err
	case e.ep.Owner.String() != owner.String():
		return s.dropEntry(ctx, owner, b, nil)
	}
	rec, err := s.GetBucketInstanceUncached(ctx, e.ep.Bucket)
	if errors.Is(err, op.ErrNoSuchBucket) {
		if _, renaming := e.attrs[op.RenameIntentAttr]; renaming || e.ep.Bucket.ID != b.ID {
			return nil
		}
		err = s.removeEntryPoint(ctx, b.Tenant, b.Name, &objv{read: e.v.read})
		if err != nil {
			return ignoring(err, op.ErrNoSuchBucket)
		}
		return s.dropEntry(ctx, owner, b, nil)
	}
	if err != nil {
		return err
	}
	if beingEnded(rec) {
		// Its creation stopped once it had written the entry point.
		if there, kerr := s.keepNew(ctx, rec); kerr != nil || !there {
			return kerr
		}
	}
	if e.ep.Linked {
		linked, lerr := s.restoreEntry(ctx, owner, e.ep.Bucket, e.ep.CreationTime.Time, nil)
		if lerr != nil {
			return op.FromRADOS(lerr, op.ScopeBucket)
		}
		if linked {
			s.unlinkIfRemoved(ctx, owner, e.ep.Bucket)
		}
	}
	return ignoring(s.suspendMoved(ctx, owner, rec), op.ErrNoSuchUser)
}

// movedFrom is owners without to, sorted and each once.
func movedFrom(owners []string, to meta.Owner) []string {
	owners = slices.Clone(owners)
	slices.Sort(owners)
	return slices.DeleteFunc(slices.Compact(owners), func(o string) bool { return o == to.String() })
}
