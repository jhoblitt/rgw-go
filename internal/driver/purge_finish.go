package driver

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A version's removal is several writes: the unlink takes its list entry, its
// replay then removes the version's head and its instance entry, and the last
// version's removes the key's OLH head and OLH entry. A gateway that dies
// between two of them leaves a head no listing shows, and so does a pending
// attr it left on the OLH head, which refuses the head's removal until it
// expires. The index still knows of each: the instance entry, the OLH entry
// and the key's version marker each go only after the object they name. So a
// purge reads them before it drops the index, where radosgw's drops them unread
// (docs/ceph-upstream-bugs.md, "radosgw's bucket purge leaves the objects of a
// version whose removal a gateway did not finish").

// purgeFinishPage is the index entries a purge reads at once to finish what
// removals left, the most the class answers. A spec lowers it to read more than
// one page.
var purgeFinishPage uint32 = 1000

// finishPurge removes what the index of rec, a bucket a purge has emptied and
// holds by hold, still knows of (finishRemovals), and answers the bucket as
// hold reads it afterwards, and whether it kept a head for removeKeptHeads. An
// index a reshard moved in between is read again in its new generation, so that
// the bucket answered is at a generation that was finished.
func (s *Store) finishPurge(ctx context.Context, rec *op.BucketRecord, hold op.BucketHold) (cur *op.BucketRecord, kept bool, err error) {
	first := rec.Info.Layout.Current
	for range maxRemoveRetries {
		k, err := s.finishRemovals(ctx, rec, hold)
		if err != nil {
			return nil, false, err
		}
		kept = kept || k
		cur, err := hold(ctx)
		if err != nil {
			return nil, false, err
		}
		if cur.Info.Layout.Current.Gen == rec.Info.Layout.Current.Gen {
			return cur, kept, nil
		}
		rec = cur
	}
	return nil, false, generationRefusal(rec.Info.Bucket, first, rec.Info.Layout.Current)
}

// leftFinish is one finishRemovals: the bucket as hold last answered it and
// when, the objects removed so far, and whether an OLH head was kept.
type leftFinish struct {
	s       *Store
	rec     *op.BucketRecord
	hold    op.BucketHold
	heldAt  time.Time
	removed int
	kept    bool
}

// finishRemovals removes the head of every version, and the null version's data
// of every key, that rec's index still holds an entry of though its listing is
// empty, each with its tails queued for the garbage collector. A version's
// object lock keeps nothing, as in the rest of a purge. It reads one page of
// each shard, all of it for a bucket whose removals all finished, and holds the
// bucket (leftFinish.held) before it deletes what a page names and again as a
// page takes long.
//
// It replays no OLH log, where a reader of the key would (replayOLH): a replay
// keeps a version under a lock, and stops at a damaged entry and at a pending
// attr younger than its timeout. The entries stay in the index, but for the OLH
// entry of a key without its OLH head (clearHeadless), so they still name what a
// finish that dies had left to do, except the tails of a head it had just
// removed, which only that head named.
//
// A key's OLH head stays too, without the null version's data, and it reports
// whether one did: the bucket may be kept yet, and takes writes of the key only
// while both the head and the OLH entry stand (retireOLH). removeKeptHeads
// removes it once the bucket is gone.
//
// A head that cannot be read or removed for now, a RADOS failure, ends the
// purge with the bucket kept, and so does a key that is listed again
// (removeLeft). One no retry could remove (beyondRemoval) is logged by its
// object's name and passed over, so that no damaged entry keeps a bucket.
func (s *Store) finishRemovals(ctx context.Context, rec *op.BucketRecord, hold op.BucketHold) (kept bool, err error) {
	f := &leftFinish{s: s, rec: rec, hold: hold}
	if err := f.each(ctx, f.finishPage); err != nil {
		return false, err
	}
	if f.removed > 0 {
		slog.InfoContext(ctx, "a purge removed objects that removals cut short had left in no listing",
			slog.String("bucket", rec.Info.Bucket.Name), slog.Int("objects", f.removed))
	}
	return f.kept, nil
}

// removeKeptHeads removes the OLH heads finishRemovals kept, and with each what
// a client has written of its key since, from the data pool, once the instance
// of rec is gone and before its index, which names them, goes. What cannot be
// removed is logged. A gateway that dies meanwhile leaves them, as it leaves the
// index: no request reaches either once the bucket is gone.
func (s *Store) removeKeptHeads(ctx context.Context, rec *op.BucketRecord) {
	f := &leftFinish{s: s, rec: rec, hold: func(context.Context) (*op.BucketRecord, error) { return rec, nil }}
	err := f.each(ctx, func(ctx context.Context, page []leftName) error {
		for _, left := range page {
			if err := f.removeKept(ctx, left); err != nil {
				slog.WarnContext(ctx, "could not remove the objects of a key of a removed bucket",
					slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", left.key.Name), slog.Any("error", err))
			}
		}
		return nil
	})
	if err != nil {
		slog.WarnContext(ctx, "could not read the index of a removed bucket for the olh heads left in it",
			slog.String("bucket", rec.Info.Bucket.Name), slog.Any("error", err))
	}
}

func (f *leftFinish) removeKept(ctx context.Context, left leftName) error {
	for _, instance := range left.versions {
		if err := f.removeLeftVersion(ctx, meta.ObjKey{Name: left.key.Name, Instance: instance}); err != nil {
			return err
		}
	}
	for range maxRemoveRetries {
		head, err := f.s.statHeadVia(ctx, f.s.purgeRef, f.rec, left.key, false)
		if err != nil {
			return err
		}
		if err := f.removeLeftOLH(ctx, head); !errors.Is(err, radosclient.ErrCanceled) {
			return err
		}
	}
	return leftChanging(f.rec, left.key)
}

// each runs do with what each page of f's index names, reading the first pages
// of rgw_bucket_index_max_aio shards at once.
func (f *leftFinish) each(ctx context.Context, do func(ctx context.Context, page []leftName) error) error {
	info := &f.rec.Info
	if info.Layout.Current.Layout.Type != meta.IndexNormal {
		return nil
	}
	pool, err := f.s.indexPool(ctx, info)
	if err != nil {
		return err
	}
	group := max(f.s.opts.bucketIndexMaxAIO, 1)
	for oids := range slices.Chunk(shardOIDs(info, info.Layout.Current), group) {
		if err := f.eachOf(ctx, pool, oids, do); err != nil {
			return err
		}
	}
	return nil
}

// held holds the bucket again, always for a new page and otherwise once the
// last hold is RemovalClaimRenew old, so that the claim is renewed, and its
// loss seen, long before RemovalClaimLife lets another owner have the bucket.
func (f *leftFinish) held(ctx context.Context, page bool) error {
	now := f.s.now()
	if !page && now.Sub(f.heldAt) < op.RemovalClaimRenew {
		return nil
	}
	cur, err := f.hold(ctx)
	if err != nil {
		return err
	}
	f.rec, f.heldAt = cur, now
	return nil
}

// finishPage is finishRemovals for what a page names.
func (f *leftFinish) finishPage(ctx context.Context, page []leftName) error {
	for i, left := range page {
		if err := f.held(ctx, i == 0); err != nil {
			return err
		}
		if err := f.removeLeft(ctx, left); err != nil {
			return err
		}
	}
	return nil
}

// eachOf is each for the shards oids, whose first pages it reads at once.
func (f *leftFinish) eachOf(ctx context.Context, pool radosclient.Pool, oids []string, do func(ctx context.Context, page []leftName) error) error {
	shards := make([]leftReader, len(oids))
	pages := make([][]rgw.BIEntry, len(oids))
	g, gctx := errgroup.WithContext(ctx)
	for i, oid := range oids {
		shards[i] = leftReader{s: f.s, pool: pool, oid: oid, bucket: f.rec.Info.Bucket.Name}
		g.Go(func() error {
			var err error
			pages[i], err = shards[i].next(gctx)
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return err
	}
	for i := range shards {
		for page := pages[i]; ; {
			if err := do(ctx, leftNames(ctx, &f.rec.Info, page)); err != nil {
				return err
			}
			if shards[i].done {
				break
			}
			var err error
			if page, err = shards[i].next(ctx); err != nil {
				return err
			}
		}
		pages[i] = nil
	}
	return nil
}

// leftReader reads an index shard's entries, whatever their name, a page at a
// time past after, until done.
type leftReader struct {
	s           *Store
	pool        radosclient.Pool
	oid, bucket string
	after       string
	size        uint32 // of the next page, 0 for purgeFinishPage
	done        bool

	name    string // after's, as an instance entry names it
	reached int    // the instance entries of name read so far
}

// next is the next page. The class refuses a page whole for one entry in it
// that does not decode; such a page is read from the omap (raw), and where that
// cannot start past after, from the class in smaller pages up to the damaged
// entry. A shard that is gone holds nothing.
func (r *leftReader) next(ctx context.Context) ([]rgw.BIEntry, error) {
	for {
		size := cmp.Or(r.size, purgeFinishPage)
		entries, err := r.list(ctx, size)
		if err == nil {
			return entries, nil
		}
		if outcomeUnknown(err) || ctx.Err() != nil {
			return nil, fmt.Errorf("reading the entries left on index shard %s: %w", r.oid, op.FromRADOS(err, op.ScopeBucket))
		}
		if r.size == 0 || size == 1 { // at 1 again, as after may be of a later name by then
			slog.WarnContext(ctx, "an index shard's entries cannot be listed; a purge reads them from its omap",
				slog.String("shard", r.oid), slog.Any("error", err))
			entries, rerr := r.raw(ctx)
			if rerr != nil {
				return nil, fmt.Errorf("reading the omap of index shard %s: %w", r.oid, op.FromRADOS(rerr, op.ScopeBucket))
			}
			if len(entries) > 0 || r.done {
				return entries, nil
			}
		}
		if size == 1 {
			r.skipName(ctx)
			return nil, nil
		}
		r.size = (size + 1) / 2
	}
}

// list reads up to size entries through the class.
func (r *leftReader) list(ctx context.Context, size uint32) ([]rgw.BIEntry, error) {
	rop := radosclient.NewReadOp()
	res := rgw.BIList(rop, r.after, size, r.s.release)
	_, err := r.pool.Read(ctx, r.oid, rop, radosclient.OpFlagNone)
	var ret rgw.BIListRet
	if err == nil {
		ret, err = res.Result()
	}
	if errors.Is(err, radosclient.ErrNotFound) {
		r.done = true
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	n := len(ret.Entries)
	r.done = n == 0 || !ret.IsTruncated
	if n > 0 {
		for _, e := range ret.Entries {
			r.read(e)
		}
		last := ret.Entries[n-1]
		// Past a plain entry above the class's prefix every instance and OLH
		// entry has been listed, and the class would list them again.
		r.done = r.done || last.Type == rgw.BIIndexPlain && last.Idx >= rgw.SpecialIndexStart
	}
	return ret.Entries, nil
}

// raw reads the shard's instance and OLH entries from its omap, without the
// class. A key's version marker, a plain entry, is not read: its OLH entry
// stands for it.
//
// librados takes the key a listing starts after as a C string, so the read
// starts before all of the versions of after's name, and answers none past
// after, with r not done, when those before it fill the read. The OSD may
// answer fewer than it was asked for (osd_max_omap_entries_per_request), so only
// its word says whether more are left.
func (r *leftReader) raw(ctx context.Context) ([]rgw.BIEntry, error) {
	start, _, _ := strings.Cut(max(r.after, rgw.SpecialIndexStart), "\x00")
	rop := radosclient.NewReadOp()
	res := rop.OmapGetVals(start, "", uint64(purgeFinishPage))
	if _, err := r.pool.Read(ctx, r.oid, rop, radosclient.OpFlagNone); errors.Is(err, radosclient.ErrNotFound) {
		r.done = true
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var entries []rgw.BIEntry
	for _, k := range slices.Sorted(maps.Keys(res.Values)) {
		if k >= rgw.SpecialIndexEnd {
			r.done = true
			return entries, nil
		}
		if typ, _, _, _ := rgw.ParseSpecialIndexKey(k); k > r.after {
			entries = append(entries, rgw.BIEntry{Type: typ, Idx: k, Data: res.Values[k]})
			r.read(entries[len(entries)-1])
		}
	}
	r.done = !res.More
	return entries, nil
}

// read moves r past e.
func (r *leftReader) read(e rgw.BIEntry) {
	r.after = e.Idx
	if e.Type != rgw.BIIndexInstance {
		return
	}
	_, key, _, _ := rgw.ParseSpecialIndexKey(e.Idx)
	if key.Name != r.name {
		r.name, r.reached = key.Name, 0
	}
	r.reached++
}

// skipName moves r past the entries of after's name, for a damaged entry that
// follows after and more versions of the name than one read answers: nothing
// tells its key, so neither the class nor the omap can be read from it. It may
// be the next name's, which the next page then reads, or one of this name's,
// whose versions from there on cannot be reached; the log names the key and how
// many of its versions were.
func (r *leftReader) skipName(ctx context.Context) {
	first, _, _ := strings.Cut(r.after, "\x00")
	slog.ErrorContext(ctx, "a damaged index entry follows more versions of a key than one read answers; the objects of any version of the key after it stay in the data pool",
		slog.String("bucket", r.bucket), slog.String("shard", r.oid), slog.String("key", r.name),
		slog.Int("versions_reached", r.reached), slog.String("last_reached", r.after))
	r.after, r.size = rgw.AfterVersions(first), 0
}

// leftName is a name the index still holds an entry of, the instances of the
// versions a page of it names, and when the writes they may still be waiting for
// began (writesBegun).
type leftName struct {
	key      meta.ObjKey
	versions []string
	begun    []time.Time
}

// leftNames is what the index entries of info's bucket name, in their order: a
// version for an instance entry but a delete marker's, which has no head, and
// the name of each instance entry, OLH entry and version marker. Each is named
// by the entry's omap key, so that one whose value does not decode is named
// too; a name in it can only be one of this bucket's, as the head's object name
// is made under the bucket's marker.
//
// Any other plain entry is no version's and is passed over: a listed key's, or
// one of another namespace, whose object the bucket's upload abort did not
// find. An entry in a namespace whose key names a version is logged.
func leftNames(ctx context.Context, info *meta.BucketInfo, entries []rgw.BIEntry) []leftName {
	var names []leftName
	at := map[string]int{}
	add := func(k meta.ObjKey) *leftName {
		i, ok := at[k.Name]
		if !ok {
			i = len(names)
			at[k.Name] = i
			names = append(names, leftName{key: k})
		}
		return &names[i]
	}
	for _, e := range entries {
		d := denc.NewDecoder(e.Data)
		if e.Type == rgw.BIIndexPlain {
			if en := rgw.DecodeDirEntry(d); d.Err() == nil && en.Flags&rgw.FlagVerMarker != 0 {
				if k, ok := meta.ParseIndexKeyName(e.Idx); ok && k.NS == "" && k.Name != "" {
					add(k)
				}
			}
			continue
		}
		_, ik, marker, ok := rgw.ParseSpecialIndexKey(e.Idx)
		key, named := meta.ParseIndexKeyName(ik.Name)
		if !ok || !named || key.NS != "" || key.Name == "" {
			slog.WarnContext(ctx, "an index entry of a purged bucket names no version; it goes with the bucket's index",
				slog.String("bucket", info.Bucket.Name), slog.String("entry", e.Idx))
			continue
		}
		left := add(key)
		if e.Type == rgw.BIIndexInstance {
			en := rgw.DecodeDirEntry(d)
			if !marker && (d.Err() != nil || en.Flags&rgw.FlagDeleteMarker == 0) {
				left.version(ik.Instance)
			}
			if d.Err() == nil {
				left.begun = append(left.begun, writesBegun(&en)...)
			}
		} else {
			rgw.DecodeOLHEntry(d)
		}
		if err := d.Err(); err != nil {
			slog.WarnContext(ctx, "an index entry of a purged bucket does not decode; the object its key names is removed",
				slog.String("bucket", info.Bucket.Name), slog.String("entry", e.Idx), slog.Any("error", err))
		}
	}
	return names
}

// version adds the version instance to l. The null version's data is the
// name's own head.
func (l *leftName) version(instance string) {
	if instance != "" && instance != meta.NullInstance && !slices.Contains(l.versions, instance) {
		l.versions = append(l.versions, instance)
	}
}

// writesBegun is when each write that may not have linked en's version yet
// began: one still pending on it, by its prepare, and one that has completed
// it, by the entry's mtime. Only a link gives an entry its epoch, and flags it
// current
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1410-L1427 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1537-L1554 at v20.2.4).
// A write of the null version completes the entry of the one before, whose
// epoch stays and whose current flag goes
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1064 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1199 at v20.2.4),
// so one that is not current counts too, linked or not.
func writesBegun(en *rgw.DirEntry) []time.Time {
	var begun []time.Time
	for _, p := range en.PendingMap {
		if rgw.ModifyOp(p.Info.Op) == rgw.OpAdd {
			begun = append(begun, p.Info.Timestamp)
		}
	}
	null := en.Key.Instance == "" && en.Flags&rgw.FlagCurrent == 0
	if en.Exists && (en.VersionedEpoch == 0 || null) {
		begun = append(begun, en.Meta.Mtime)
	}
	return begun
}

// removeLeft removes the heads of the versions left names and of those its OLH
// entry logs as removed, and the null version's data, the name's own head. An
// OLH head that matches the OLH entry stays, emptied (retireOLH). Any other goes
// whole, and then the entry (clearHeadless): a key found so takes no better a
// write before that than after a stop in between.
//
// The name is one no listing showed when the bucket's listing read empty. A
// client may have written it since, as the claim of a purge refuses none, and
// its write must not lose the data it was acknowledged on. So a name listed by
// then, or with a write begun within the index's tag timeout and not known to be
// linked (writesBegun), or its null data's entry changed meanwhile, keeps the
// bucket, as op.ErrBucketNotEmpty or as hold judges a bucket another owner took.
// The head is read before the index is, and goes only while it is the one read.
//
// What is left is a write that made its version's index entry after the page was
// read, and whose pending attr was on an OLH head that goes whole. The entries
// read here do not show it, and the attr is no different from one a dead gateway
// left. Linked once the head is gone, its version keeps its data and is listed,
// but the key has no OLH head, and takes no write until a purge succeeds.
func (f *leftFinish) removeLeft(ctx context.Context, left leftName) error {
	idx := f.s.newOLHIndex(f.rec, left.key)
	var first *leftEntries
	for range maxRemoveRetries {
		head, serr := f.s.statHeadVia(ctx, f.s.purgeRef, f.rec, left.key, false)
		beyond := serr != nil && beyondRemoval(serr)
		if serr != nil && !beyond {
			return leftError(f.rec, left.key, serr)
		}
		if beyond {
			f.logBeyond(ctx, left.key, serr)
		}
		e := &leftEntries{}
		if !errors.Is(serr, radosclient.ErrNULName) {
			var ierr error
			if e, ierr = idx.leftEntries(ctx); ierr != nil {
				return leftError(f.rec, left.key, ierr)
			}
		}
		if first == nil {
			first = e
		}
		written := e.listed || !bytes.Equal(e.null, first.null)
		if !written {
			var err error
			if written, err = f.writeUnderway(ctx, idx, append(writesBegun(&e.nullEntry), left.begun...)); err != nil {
				return leftError(f.rec, left.key, err)
			}
		}
		if written {
			return f.refuseWritten(ctx, left.key)
		}
		for _, instance := range e.logged {
			left.version(instance)
		}
		retire := !beyond && e.matches(head)
		if retire {
			err := f.retireOLH(ctx, idx, head, e)
			if errors.Is(err, radosclient.ErrCanceled) {
				continue
			} else if err != nil {
				return leftError(f.rec, left.key, err)
			}
		}
		for _, instance := range left.versions {
			if err := f.held(ctx, false); err != nil {
				return err
			}
			if err := f.removeLeftVersion(ctx, meta.ObjKey{Name: left.key.Name, Instance: instance}); err != nil {
				return err
			}
		}
		if beyond || retire {
			return nil
		}
		left.versions = nil
		if err := f.held(ctx, false); err != nil {
			return err
		}
		err := f.removeLeftOLH(ctx, head)
		if err == nil && e.olh != nil {
			err = f.clearHeadless(ctx, idx, e)
		}
		if errors.Is(err, errLeftWritten) {
			return f.refuseWritten(ctx, left.key)
		}
		if !errors.Is(err, radosclient.ErrCanceled) {
			return err
		}
	}
	return leftChanging(f.rec, left.key)
}

// errLeftWritten is clearHeadless's refusal of a name whose head is there again.
var errLeftWritten = errors.New("written while its bucket was purged")

func (f *leftFinish) refuseWritten(ctx context.Context, key meta.ObjKey) error {
	if err := f.held(ctx, true); err != nil {
		return err
	}
	return fmt.Errorf("%w: %s was written while bucket %s was purged", op.ErrBucketNotEmpty, key.Name, f.rec.Info.Bucket.Name)
}

// writeUnderway reports whether one of begun, when writes began, is within the
// tag timeout of idx's shard, after which the index takes a write for dead. One
// further ahead of the clock than that is no write's under way, so that a wrong
// time cannot keep the bucket for as long as it is ahead.
func (f *leftFinish) writeUnderway(ctx context.Context, idx *bucketOLHIndex, begun []time.Time) (bool, error) {
	if len(begun) == 0 {
		return false, nil
	}
	timeout, err := f.s.indexTagTimeout(ctx, idx.x)
	now := f.s.now()
	return slices.ContainsFunc(begun, func(t time.Time) bool { return now.Sub(t).Abs() <= timeout }), err
}

// leftEntries is what a name has in the index.
type leftEntries struct {
	olh       *rgw.OLHEntry // nil for none or one that does not decode
	olhRaw    []byte
	marked    bool   // that the plain key's entry is the version marker
	null      []byte // the null version's data entry, nullEntry decoded
	nullEntry rgw.DirEntry
	logged    []string // the versions whose removal the OLH entry logs
	listed    bool     // that a listing shows the name
}

// matches reports whether head carries the OLH that e's entry is of or, with no
// such entry, one no link has been replayed on, so that a write links under it:
// a new entry's epochs start below those of a head replayed before.
func (e *leftEntries) matches(head *op.ObjectState) bool {
	switch {
	case !olhTagged(head):
		return false
	case e.olh != nil:
		return e.olh.Tag == headOLHTag(head)
	}
	return len(head.Attrs[meta.AttrOLHVer]) == 0
}

// leftEntries reads the entries of b's name.
func (b *bucketOLHIndex) leftEntries(ctx context.Context) (*leftEntries, error) {
	name := b.olhKey().Name
	olhKey, nullKey := rgw.OLHDataKey(name), nullDataKey(b.x.obj.Key)
	var vals map[string][]byte
	err := b.x.readShard(ctx, func(sh indexShard) error {
		rop := radosclient.NewReadOp()
		res := rop.OmapGetValsByKeys([]string{name, olhKey, nullKey})
		_, rerr := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone)
		vals = res.Values
		return rerr
	})
	if err != nil {
		return nil, err
	}
	e := &leftEntries{olhRaw: vals[olhKey], null: vals[nullKey]}
	if e.olhRaw != nil {
		d := denc.NewDecoder(e.olhRaw)
		if en := rgw.DecodeOLHEntry(d); d.Err() == nil {
			e.olh = &en
			for _, epoch := range slices.Sorted(maps.Keys(en.PendingLog)) {
				for _, le := range en.PendingLog[epoch] {
					if le.Op == rgw.OLHOpRemoveInstance {
						e.logged = append(e.logged, le.Key.Instance)
					}
				}
			}
		}
	}
	if e.null != nil {
		d := denc.NewDecoder(e.null)
		if en := rgw.DecodeDirEntry(d); d.Err() == nil {
			e.nullEntry = en
		}
	}
	if plain := vals[name]; plain != nil {
		d := denc.NewDecoder(plain)
		en := rgw.DecodeDirEntry(d)
		e.marked = d.Err() == nil && en.Flags&rgw.FlagVerMarker != 0
		e.listed = d.Err() == nil && en.Exists && !e.marked
	}
	if !e.listed {
		err = b.listVersions(ctx, func(en rgw.DirEntry) bool {
			e.listed = en.Exists
			return !e.listed
		})
	}
	return e, err
}

// retireOLH leaves head, the OLH head of idx's name, and its OLH entry, e's, as
// those of a key without a version, and answers radosclient.ErrCanceled once
// either has changed since it was read. It removes neither: a write links under
// the two together, so one between their removals, or after a stop there, is
// acknowledged and never listed, or refused.
//
// The entry says that no version is current, before any version's head goes: a
// link demotes the version the entry names, and lists it again. Its tag, its
// epoch and its log stay, for the next write's link and replay. Then the null
// version's data leaves the head, its tails queued, and an olh.info that names
// that version says removed. The attr itself stays, as a modification that is
// canceled removes a head without one
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L7784-L7793 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L8447-L8456 at v20.2.4),
// and so do the pending attrs, which may be a live write's.
func (f *leftFinish) retireOLH(ctx context.Context, idx *bucketOLHIndex, head *op.ObjectState, e *leftEntries) error {
	f.kept = true
	if e.olh != nil && e.olh.Exists {
		olh := *e.olh
		olh.Exists = false
		key := rgw.OLHDataKey(idx.olhKey().Name)
		if err := idx.x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
			w.OmapCmp(key, radosclient.CmpEQ, e.olhRaw)
			w.OmapSet(map[string][]byte{key: encodeAt(olh, f.s.release)})
		}); err != nil {
			return err
		}
	}
	if !holdsNullData(head) && head.Manifest == nil && head.Size == 0 {
		return nil
	}
	w := radosclient.NewWriteOp()
	for _, attr := range []string{meta.AttrIDTag, meta.AttrOLHInfo} {
		w.CmpXattr(attr, radosclient.CmpEQ, head.Attrs[attr])
	}
	rgw.ObjRemove(w, headKeptAttrs(head.Key), f.s.release)
	if b, ok := head.Attrs[meta.AttrOLHInfo]; ok {
		info, err := decodeOLHInfo(head, b)
		if i := info.Target.Key.Instance; err == nil && (i == "" || i == meta.NullInstance) {
			info.Removed = true
			w.SetXattr(meta.AttrOLHInfo, encodeAt(info, f.s.release))
		}
	}
	return f.removeHead(ctx, head, w)
}

// clearHeadless removes the OLH entry and the version marker of idx's name,
// whose head is gone, while the OLH entry and the null version's data entry are
// as e has them, and is radosclient.ErrCanceled otherwise. It is clear_olh, which
// compares the entry's tag alone, and so misses a write filed behind the marker.
// A head that is there again is such a write's, which e may hold already, and is
// errLeftWritten.
func (f *leftFinish) clearHeadless(ctx context.Context, idx *bucketOLHIndex, e *leftEntries) error {
	key := idx.x.obj.Key
	head, err := f.s.statHeadVia(ctx, f.s.purgeRef, f.rec, key, false)
	if err != nil {
		return leftError(f.rec, key, err)
	}
	if head.Exists {
		return errLeftWritten
	}
	name := idx.olhKey().Name
	olhKey := rgw.OLHDataKey(name)
	err = idx.x.guardedWrite(ctx, func(w *radosclient.WriteOp) {
		w.OmapCmp(olhKey, radosclient.CmpEQ, e.olhRaw)
		w.OmapCmp(nullDataKey(key), radosclient.CmpEQ, e.null)
		keys := []string{olhKey}
		if e.marked {
			keys = append(keys, name)
		}
		w.OmapRmKeys(keys)
	})
	if err == nil || errors.Is(err, radosclient.ErrCanceled) {
		return err
	}
	return leftError(f.rec, key, err)
}

// removeLeftVersion removes the head of version key, whole, and queues its
// tails as any delete does, a copy's by its own reference. The removal is
// guarded on the write tag read with the manifest, so that a head another write
// replaced is read again and its own tails queued.
func (f *leftFinish) removeLeftVersion(ctx context.Context, key meta.ObjKey) error {
	for range maxRemoveRetries {
		st, err := f.s.statHeadVia(ctx, f.s.purgeRef, f.rec, key, false)
		if err == nil && !st.Exists {
			return nil
		}
		if err == nil {
			w := radosclient.NewWriteOp()
			w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, st.Attrs[meta.AttrIDTag])
			rgw.ObjRemove(w, nil, f.s.release)
			err = f.removeHead(ctx, st, w)
		}
		switch {
		case err == nil:
			return nil
		case errors.Is(err, radosclient.ErrCanceled):
			continue
		case beyondRemoval(err):
			f.logBeyond(ctx, key, err)
			return nil
		}
		return leftError(f.rec, key, err)
	}
	return leftChanging(f.rec, key)
}

// removeLeftOLH removes head, a name's own head as read, its null data's tails
// queued, while its write tag, its OLH version and its pending attrs are as
// read, and is radosclient.ErrCanceled otherwise. The pending
// attrs go first, as no op can compare the set of them but with none: a write
// that starts from then on puts its own on the head.
func (f *leftFinish) removeLeftOLH(ctx context.Context, head *op.ObjectState) error {
	if !head.Exists {
		return nil
	}
	guard := func() *radosclient.WriteOp {
		w := radosclient.NewWriteOp()
		for _, attr := range []string{meta.AttrIDTag, meta.AttrOLHVer} {
			w.CmpXattr(attr, radosclient.CmpEQ, head.Attrs[attr])
		}
		return w
	}
	var pending []string
	for name := range head.Attrs {
		if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
			pending = append(pending, name)
		}
	}
	for batch := range slices.Chunk(pending, olhPendingRemoveBatch) {
		w := guard()
		for _, name := range batch {
			w.RmXattr(name)
		}
		if err := f.writeHead(ctx, head.Key, w); errors.Is(err, radosclient.ErrNotFound) {
			return fmt.Errorf("%w: %w", radosclient.ErrCanceled, err)
		} else if err != nil {
			return f.leftOLHError(head, err)
		}
	}
	w := guard()
	rgw.ObjCheckAttrsPrefix(w, meta.AttrOLHPendingPrefix, true, f.s.release)
	rgw.ObjRemove(w, nil, f.s.release)
	if err := f.removeHead(ctx, head, w); err != nil {
		return f.leftOLHError(head, err)
	}
	return nil
}

func (f *leftFinish) leftOLHError(head *op.ObjectState, err error) error {
	if errors.Is(err, radosclient.ErrCanceled) {
		return err
	}
	return leftError(f.rec, head.Key, err)
}

// removeHead runs w, the guarded removal of st's object, and queues its tails. An object gone by then, by a removal whose tails
// may not have been queued, is one removed here.
func (f *leftFinish) removeHead(ctx context.Context, st *op.ObjectState, w *radosclient.WriteOp) error {
	if err := f.writeHead(ctx, st.Key, w); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		return err
	}
	if st.Manifest != nil {
		f.s.completeAtomicModification(context.WithoutCancel(ctx), f.rec, st.Key, st)
	}
	f.removed++
	return nil
}

// writeHead runs w on key's head. It outlives ctx: a removal abandoned to a
// canceled context could land with its tails never queued.
func (f *leftFinish) writeHead(ctx context.Context, key meta.ObjKey, w *radosclient.WriteOp) error {
	ref, err := f.s.purgeRef(ctx, f.rec, key)
	if err != nil {
		return err
	}
	_, err = ref.pool.Write(context.WithoutCancel(ctx), ref.oid, w, radosclient.OpFlagFullTry)
	return err
}

func (f *leftFinish) logBeyond(ctx context.Context, key meta.ObjKey, err error) {
	slog.ErrorContext(ctx, "a purge cannot remove an object that a removal cut short left in no listing; it stays in the data pool once the bucket is gone",
		slog.String("bucket", f.rec.Info.Bucket.Name), slog.String("object", meta.Stripe{Obj: meta.Obj{Bucket: f.rec.Info.Bucket, Key: key}}.OID()), slog.Any("error", err))
}

func leftError(rec *op.BucketRecord, key meta.ObjKey, err error) error {
	return fmt.Errorf("removing %s, which a removal cut short left in no listing: %w", versionName(rec, key), op.FromRADOS(err, op.ScopeObject))
}

func leftChanging(rec *op.BucketRecord, key meta.ObjKey) error {
	return fmt.Errorf("%w: %s, which a removal cut short left in no listing, kept changing during its removal", op.ErrConcurrentModification, versionName(rec, key))
}

// beyondRemoval reports whether err, a head's failed read or removal, is one no
// retry gets past: a head that does not decode, whose tails nothing names, or
// a name longer than the OSD takes, or that librados's C API would cut at a NUL.
func beyondRemoval(err error) bool {
	var undecodable *undecodableHead
	return errors.As(err, &undecodable) || errors.Is(err, radosclient.ErrNULName) || errno(err) == syscall.ENAMETOOLONG
}
