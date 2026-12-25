package driver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// A version whose head and instance entry stay while its list entry is gone
// is in no listing, and lifecycle, the listing and DeleteBucket's emptiness
// check find versions through the listing alone, as radosgw's do
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L365-L380 and
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L5259-L5304 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L365-L380 and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L5723-L5768 at v20.2.4).
// rgw-go's replay leaves a version so when it refuses a removal its writer
// guarded or keeps another writer's version for its object lock. It records
// each such version in the bucket's unlisted-version object before the
// replay's head op, so before the trim that drops the removal from the OLH
// log: a gateway that stops after that record and before the relist leaves
// the version named, and one that stops before it leaves the removal logged
// for a later replay. Lifecycle's pass, DeleteBucket and the purge read the
// record and list each version again (relistUnlisted). radosgw writes no such
// record and neither reads nor removes it (docs/rados-format-opportunities.md,
// "An rgw-go object naming the versions a replay left unlisted").

// unlistedOIDPrefix starts the name of a bucket's unlisted-version object,
// whose omap names each version a replay left unlisted. It lives in the
// bucket's index pool, beside the shards, under a name no shard or other
// radosgw object takes.
const unlistedOIDPrefix = "rgw-go.unlisted."

// unlistedSettle is how old a version's record is before lifecycle or
// DeleteBucket acts on it, and how long another reader's claim on it holds:
// relistBackstop, the bound on the writer's own relist up to its link. It
// keeps a reader from relisting while that relist or the writer's check after
// its replay (checkRemoval) usually still runs, measured from the recording
// gateway's clock on the reader's, so clocks that disagree by more than a
// few seconds shift it. It guarantees nothing: the backstop counts from the
// relist's start, after the record, and the relist's replay after its link
// runs to its end. Two relists of one version are safe without it, as each
// links nothing once the version is listed (relistVersion, relistBelow) and
// resets nothing once another's link has moved the OLH entry (resetCurrent).
const unlistedSettle = relistBackstop

// unlistedPage is the records one read of the object takes.
const unlistedPage uint64 = 1000

// unlistedPrunePerRecord is the records a prune examines after the
// object's prune cursor for each record its write added (pruneUnlisted).
const unlistedPrunePerRecord = 2

// unlistedCursorAttr is the xattr of the unlisted-version object holding the
// last key a prune examined.
const unlistedCursorAttr = "rgw-go.prune-cursor"

// unlistedNote is a version's record: when a replay or a linker last changed
// it; the OLH tag the version's removal or link was read under, which
// relistVersion compares with the OLH entry's to find an entry cleared and
// made again since (remade); the removals of the version left undone, each
// keyed by the op tag of the writer that logged it or, for a removal a linker
// gave way to (removalStalled), by the tag of the removal's prepare on the
// version's data entry; and the claim of the reader relisting it, while one
// does. A record with no removals field, written before records named their
// removals, reads as one pending removal of a writer no tag names
// (parseUnlistedNote).
type unlistedNote struct {
	Time     time.Time               `json:"time"`
	OLHTag   []byte                  `json:"olh_tag,omitempty"`
	Removals map[string]removalState `json:"removals"`
	Claim    *unlistedClaim          `json:"claim,omitempty"`
}

// removalState is where a removal a replay left undone stands.
type removalState string

const (
	// removalRefused is a writer's removal that the write tag the writer
	// held it to refused (errRemovalRefused), in the writer's own replay or
	// its check after it: that writer removes nothing more.
	removalRefused removalState = "refused"
	// removalPending is another writer's removal, which a replay kept for
	// the version's lock (errRemovalLocked): that writer's check after its
	// own replay may still remove the version, or answer, until it ends and
	// settles the removal (checkRemoval).
	removalPending removalState = "pending"
	// removalStalled is a removal whose DEL is pending on the version's data
	// entry, between its prepare and its index completion, still after a
	// linker's wait, keyed by that DEL's tag (recordGaveWay): its remover may
	// still finish it, or have stopped, and no writer's check settles it. A
	// reader of the record fences the remover, cancels the DEL once it is
	// past the shard's tag timeout, or whatever its age for a purge, and
	// takes the entry out (clearStaleRemovals, takeListed, settleListed).
	removalStalled removalState = "stalled"
)

// unknownRemoval is the op tag of the removal a record written before
// records named their removals stands for: one still pending, of a writer
// no tag names.
const unknownRemoval = ""

// unlistedMergeTries bounds the tries of a write that merges into a record,
// each reading the record and comparing it as read, so that a write another
// writer made in between is merged, not overwritten.
const unlistedMergeTries = 10

// errRecordContended marks a merge into a record whose compare other writers
// refused every try. It wraps no ECANCELED, which a replay takes for another
// writer having moved past.
var errRecordContended = fmt.Errorf("every one of %d tries lost its compare to another writer of the record", unlistedMergeTries)

// unlistedVersion is a version a replay leaves unlisted, or a linker leaves
// as its removal leaves it, with the tag its record keys the removal under,
// the op tag of the writer that logged it or a stalled DEL's tag, and where
// that removal stands.
type unlistedVersion struct {
	key   meta.ObjKey
	opTag string
	state removalState
}

// parseUnlistedNote parses a record's value, reporting whether it parses. A
// record with no removals field, written before records named them, is given
// one pending removal under unknownRemoval.
func parseUnlistedNote(v []byte) (unlistedNote, bool) {
	var n unlistedNote
	if json.Unmarshal(v, &n) != nil {
		return n, false
	}
	if n.Removals == nil {
		n.Removals = map[string]removalState{unknownRemoval: removalPending}
	}
	return n, true
}

// holds reports whether n names a removal in state.
func (n *unlistedNote) holds(state removalState) bool {
	for _, st := range n.Removals {
		if st == state {
			return true
		}
	}
	return false
}

// listableFirst reports whether e records a version a relist may list again
// before its own: one with a refused removal and none still pending or
// stalled, so that none of its writers removes it and no link of it gives way
// to a DEL. A record that does not parse, or one written before records named
// their removals, is not.
func listableFirst(e unlistedEntry) bool {
	n, ok := parseUnlistedNote(e.v)
	return ok && n.holds(removalRefused) && !n.holds(removalPending) && !n.holds(removalStalled)
}

// merge adds u's removal to n: a refusal, which only its writer's own replay
// or check records, replaces whatever n holds under its op tag, and a
// pending or stalled removal is added only when n holds none under that tag,
// so that a replay meeting a log entry another replay recorded first, or a
// second give-way to one DEL, changes nothing of it.
func (n *unlistedNote) merge(u unlistedVersion) {
	if _, ok := n.Removals[u.opTag]; ok && u.state != removalRefused {
		return
	}
	n.Removals[u.opTag] = u.state
}

// unlistedClaim is a reader's claim on a record: a token of its own and when
// it claimed.
type unlistedClaim struct {
	By string    `json:"by"`
	At time.Time `json:"at"`
}

// unlistedOID is the unlisted-version object of info's bucket.
func unlistedOID(info *meta.BucketInfo) string { return unlistedOIDPrefix + info.Bucket.ID }

// unlistedEscaper percent-encodes the bytes a record key cannot hold as they
// are: the escape itself, the separator, and NUL, at which librados cuts an
// omap listing's start key (docs/cgo-limitations.md, "go-ceph cuts object
// names at a NUL byte").
var unlistedEscaper = strings.NewReplacer("%", "%25", "/", "%2F", "\x00", "%00")

// unlistedKey is key's omap key in the object: its index key name and its
// instance, each escaped (unlistedEscaper), joined by a slash.
func unlistedKey(key meta.ObjKey) string {
	return unlistedEscaper.Replace(key.IndexKeyName()) + "/" + unlistedEscaper.Replace(key.Instance)
}

// parseUnlistedKey is the version unlistedKey names, and whether k is one.
func parseUnlistedKey(k string) (meta.ObjKey, bool) {
	name, instance, ok := strings.Cut(k, "/")
	if !ok || name == "" || strings.Contains(instance, "/") {
		return meta.ObjKey{}, false
	}
	n, nerr := url.PathUnescape(name)
	i, ierr := url.PathUnescape(instance)
	if nerr != nil || ierr != nil {
		return meta.ObjKey{}, false
	}
	return indexToObjKey(rgw.ObjKey{Name: n, Instance: i}), true
}

// recordUnlisted records vs, versions of rec's bucket a replay leaves
// unlisted or a linker leaves as its removal leaves them, each with the
// removal it left, in one write that creates the object when it is missing.
// Each version's record is read and merged into (unlistedNote.merge), in vs's
// order, and the write compares each as read, so a record another writer
// changed in between is read and merged again, up to unlistedMergeTries
// times: no writer's record drops a removal another recorded. A record the
// merge leaves as it was is not written, so that replays of one log entry,
// readers following a key among them, write its record once rather than
// contend on it; when none needs writing nothing is. A record written takes
// the new time and loses any reader's claim, whose compare then refuses.
//
// olhTag is the OLH tag the writer read its removals or its link under, and
// only a record this write makes takes it: a record that exists keeps the tag
// it holds, whatever it holds. That tag is the one the version's unlink was
// sent under, or the one its linker held when it decided to link, which is
// the generation the version's instance epoch belongs to; a tag read later,
// after the OLH entry was cleared and made again, names another generation,
// under which a reader would take the version for one of the current OLH and
// link it current over a newer write (relistVersion's remade test). So the
// replay's recorder and a linker's give-way follow one rule, and neither
// writes the other's generation over the record (bucketOLHIndex.recordUnlisted,
// recordGaveWay).
//
// A replay prunes the object once its head op and trim are done
// (pruneUnlisted); a linker's give-way prunes nothing.
func (s *Store) recordUnlisted(ctx context.Context, rec *op.BucketRecord, vs []unlistedVersion, olhTag []byte) error {
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return err
	}
	oid := unlistedOID(&rec.Info)
	byKey := map[string][]unlistedVersion{}
	for _, u := range vs {
		k := unlistedKey(u.key)
		byKey[k] = append(byKey[k], u)
	}
	keys := slices.Sorted(maps.Keys(byKey))
	for range unlistedMergeTries {
		cur, err := readRecords(ctx, pool, oid, keys)
		if err != nil {
			return fmt.Errorf("reading the records of %d unlisted versions of bucket %s: %w", len(keys), rec.Info.Bucket.Name, err)
		}
		w := radosclient.NewWriteOp()
		w.Create(false)
		kv := make(map[string][]byte, len(keys))
		for _, k := range keys {
			n, ok := parseUnlistedNote(cur[k])
			if !ok {
				n = unlistedNote{Removals: map[string]removalState{}}
			}
			read := maps.Clone(n.Removals)
			for _, u := range byKey[k] {
				n.merge(u)
			}
			tag := olhTag
			if ok {
				tag = n.OLHTag
			}
			if ok && maps.Equal(read, n.Removals) && bytes.Equal(n.OLHTag, tag) {
				continue
			}
			n.Time, n.OLHTag, n.Claim = s.now(), tag, nil
			v, merr := json.Marshal(n)
			if merr != nil {
				return merr
			}
			w.OmapCmp(k, radosclient.CmpEQ, cur[k])
			kv[k] = v
		}
		if len(kv) == 0 {
			return nil
		}
		w.OmapSet(kv)
		_, err = pool.Write(ctx, oid, w, radosclient.OpFlagNone)
		switch {
		case err == nil:
			return nil
		case !errors.Is(err, radosclient.ErrCanceled):
			return fmt.Errorf("recording %d unlisted versions of bucket %s: %w", len(keys), rec.Info.Bucket.Name, err)
		}
	}
	return fmt.Errorf("recording %d unlisted versions of bucket %s: %w", len(keys), rec.Info.Bucket.Name, errRecordContended)
}

// readRecords reads the records keys name; a key with none is absent from
// the map, as is every key when the object does not exist.
func readRecords(ctx context.Context, pool radosclient.Pool, oid string, keys []string) (map[string][]byte, error) {
	rop := radosclient.NewReadOp()
	res := rop.OmapGetValsByKeys(keys)
	_, err := pool.Read(ctx, oid, rop, radosclient.OpFlagNone)
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
		return map[string][]byte{}, nil
	case err != nil:
		return nil, err
	}
	return res.Values, nil
}

// settleRemoval settles, in key's record, the removal its writer logged
// under opTag, once that writer's check after its replay has ended
// (checkRemoval): refused, the check's refusal, marks it refused, and any
// other end takes it out. It reports whether the record, as read before
// that write, named the removal in any state, or a pending one under
// unknownRemoval: a replay then kept or refused it, so its writer did not
// remove the version through it. A record that does not parse is taken to
// name it. No record, one that does not name the removal, and one that
// names it refused already are left as they are. The write compares the
// record as read, retried as recordUnlisted's is, and changes nothing else
// of it.
func (s *Store) settleRemoval(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, opTag string, refused bool) (bool, error) {
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return false, err
	}
	oid, k := unlistedOID(&rec.Info), unlistedKey(key)
	for range unlistedMergeTries {
		cur, err := readRecords(ctx, pool, oid, []string{k})
		if err != nil {
			return false, err
		}
		v, ok := cur[k]
		if !ok {
			return false, nil
		}
		n, ok := parseUnlistedNote(v)
		if !ok {
			return true, nil
		}
		state, has := n.Removals[opTag]
		named := has || n.Removals[unknownRemoval] == removalPending
		switch {
		case !has, state == removalRefused:
			return named, nil
		case refused:
			n.Removals[opTag] = removalRefused
		default:
			delete(n.Removals, opTag)
		}
		to, err := json.Marshal(n)
		if err != nil {
			return named, err
		}
		w := radosclient.NewWriteOp()
		w.AssertExists()
		w.OmapCmp(k, radosclient.CmpEQ, v)
		w.OmapSet(map[string][]byte{k: to})
		_, err = pool.Write(ctx, oid, w, radosclient.OpFlagNone)
		switch {
		case err == nil, errors.Is(err, radosclient.ErrNotFound):
			return named, nil
		case !errors.Is(err, radosclient.ErrCanceled):
			return named, err
		}
	}
	return true, errRecordContended
}

// removalKept reports whether key's record names the removal its writer logged
// under opTag, in any state: a replay kept or refused it. A record that cannot
// be read is taken to name it, for that writer's check (checkRemoval) to judge.
func (s *Store) removalKept(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, opTag string) bool {
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return true
	}
	k := unlistedKey(key)
	cur, err := readRecords(ctx, pool, unlistedOID(&rec.Info), []string{k})
	if err != nil {
		return true
	}
	v, ok := cur[k]
	if !ok {
		return false
	}
	n, ok := parseUnlistedNote(v)
	_, named := n.Removals[opTag]
	return !ok || named
}

// pruneUnlisted bounds the object by the versions still left unlisted, once
// the replay that recorded keys has landed its head op and trim: it examines
// unlistedPrunePerRecord records for each of keys after the key
// unlistedCursorAttr names, wrapping to the first, but for keys' own, and
// removes each whose version is not stored and unlisted (storedUnlisted),
// then moves the cursor to the last it examined. A record naming a pending
// removal stays while it is younger than unlistedSettle, whatever its
// version: that removal's writer reads it in its check after its replay
// (checkRemoval), and without it a version a relist has listed again would
// read as one that writer's removal never reached. A record naming a
// stalled removal stays while its version is stored, listed or not: a
// reader acts on it once its DEL is stale (settleUnlisted), keepCurrent's
// version among them, which is listed. A write that adds k records has its
// prune examine 2k, so a cycle of the cursor through the object removes every
// record stale when it began while adding at most half as many, and the
// object holds at most about twice the records of versions still unlisted,
// of those whose pending removals are younger than unlistedSettle, and of
// those a stalled removal holds. For k records it costs three reads of the
// object, up to 6k index or head reads, and up to 2k+1 writes. A failure is
// logged and changes no answer: the readers remove stale records too.
func (s *Store) pruneUnlisted(ctx context.Context, rec *op.BucketRecord, keys []meta.ObjKey) {
	attrs := []any{slog.String("bucket", rec.Info.Bucket.Name)}
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		slog.WarnContext(ctx, "could not open the index pool to prune a bucket's unlisted versions", append(attrs, slog.Any("error", err))...)
		return
	}
	oid := unlistedOID(&rec.Info)
	written := make(map[string]bool, len(keys))
	for _, k := range keys {
		written[unlistedKey(k)] = true
	}
	batch := min(unlistedPrunePerRecord*uint64(len(written)), unlistedPage)
	rop := radosclient.NewReadOp()
	xr := rop.GetXattrs()
	if _, err = pool.Read(ctx, oid, rop, radosclient.OpFlagNone); err != nil {
		slog.WarnContext(ctx, "could not read the prune cursor of a bucket's unlisted versions", append(attrs, slog.Any("error", err))...)
		return
	}
	cursor := string(xr.Xattrs[unlistedCursorAttr])
	examined, err := s.unlistedAfter(ctx, pool, oid, cursor, batch)
	if err == nil && uint64(len(examined)) < batch && cursor != "" {
		var more []unlistedEntry
		more, err = s.unlistedAfter(ctx, pool, oid, "", batch-uint64(len(examined)))
		for _, e := range more {
			if !slices.ContainsFunc(examined, func(x unlistedEntry) bool { return x.k == e.k }) {
				examined = append(examined, e)
			}
		}
	}
	if err != nil {
		slog.WarnContext(ctx, "could not read a bucket's unlisted versions to prune them", append(attrs, slog.Any("error", err))...)
		return
	}
	for _, e := range examined {
		if written[e.k] {
			continue
		}
		key, ok := parseUnlistedKey(e.k)
		if ok {
			n, parsed := parseUnlistedNote(e.v)
			if parsed && n.holds(removalPending) && s.now().Sub(n.Time) < unlistedSettle {
				continue
			}
			if parsed && n.holds(removalStalled) {
				if stored, serr := s.versionStored(ctx, rec, key); serr != nil || stored {
					continue
				}
			}
			kept, kerr := s.storedUnlisted(ctx, rec, key)
			if kerr != nil || kept {
				continue
			}
		}
		s.removeRecord(ctx, rec, pool, oid, e.k, e.v)
	}
	if len(examined) == 0 {
		return
	}
	w := radosclient.NewWriteOp()
	w.AssertExists()
	w.SetXattr(unlistedCursorAttr, []byte(examined[len(examined)-1].k))
	if _, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		slog.WarnContext(ctx, "could not move the prune cursor of a bucket's unlisted versions", append(attrs, slog.Any("error", err))...)
	}
}

// unlistedEntry is one record as read: its omap key and value.
type unlistedEntry struct {
	k string
	v []byte
}

// unlistedAfter reads up to n records after key after, in key order.
func (s *Store) unlistedAfter(ctx context.Context, pool radosclient.Pool, oid, after string, n uint64) ([]unlistedEntry, error) {
	rop := radosclient.NewReadOp()
	res := rop.OmapGetVals(after, "", n)
	if _, err := pool.Read(ctx, oid, rop, radosclient.OpFlagNone); err != nil {
		return nil, err
	}
	out := make([]unlistedEntry, 0, len(res.Values))
	for _, k := range slices.Sorted(maps.Keys(res.Values)) {
		out = append(out, unlistedEntry{k: k, v: res.Values[k]})
	}
	return out, nil
}

// relistUnlisted lists again each version rec's unlisted-version object
// names whose record is settle old, and returns how many it listed. For each
// it reads the version's head, the OLH head for the null version, and its
// instance entry (storedUnlisted). The record of a version gone, or left
// without data, which no link can list, is removed, and so is that of a
// version listed but for one a stalled removal holds (settleListed). One
// still stored and unlisted is claimed (claimUnlisted), skipped while another
// reader's claim is younger than settle. The reader then fences the remover
// of each DEL pending on its data entry past the shard's tag timeout and
// cancels the DEL, a removal whose remover stopped after its prepare, to
// which the relist would give way (clearStaleRemovals, linkEntry); a version
// found gone there has its record removed and nothing linked, and while a
// younger DEL is pending, or a recorded multipart completion's head stands
// unfenced, the reader gives its claim back, logged, and lists nothing, for
// the next pass. It then settles a removal of the version the key's OLH log
// still holds, to which the relist would give way (settleLogged), which may
// remove the version: its record is then removed and nothing linked. The
// version then goes through the relist a refused
// removal runs (runRelist): relistNull for the null version, relistVersion
// for a named one, under the OLH tag its record carries. The record of a
// version the relist listed loses the refused and the stalled removals it
// named when claimed, the latter's DELs canceled or gone by then, and is
// removed once it names no other (takeListed); one whose relist did not list
// it, or that a young DEL or a completion's head held, gets its unclaimed
// record back for the next reader, logged; both run, with the read before them, whatever ctx does, as
// the relist does. Each removal or rewrite compares the record as last read
// or written, so one a later replay wrote in between stays. A record that
// does not parse is removed, logged. No relist starts once stop reports true
// or ctx has ended. A purge passes settle 0 and purge, as it removes every
// version: its reader cancels each DEL whatever its age, so that the version
// is listed and the purge deletes it rather than leave its head with the
// bucket gone.
func (s *Store) relistUnlisted(ctx context.Context, rec *op.BucketRecord, settle time.Duration, purge bool, stop func() bool) (int, error) {
	pool, err := s.indexPool(ctx, &rec.Info)
	if err != nil {
		return 0, err
	}
	oid := unlistedOID(&rec.Info)
	listed := 0
	for after := ""; ; {
		page, err := s.unlistedAfter(ctx, pool, oid, after, unlistedPage)
		switch {
		case errors.Is(err, radosclient.ErrNotFound):
			return listed, nil
		case err != nil:
			return listed, fmt.Errorf("reading the unlisted versions of bucket %s: %w", rec.Info.Bucket.Name, err)
		}
		for _, e := range page {
			if ctx.Err() != nil || stop() {
				return listed, ctx.Err()
			}
			if s.settleUnlisted(ctx, rec, pool, oid, e, settle, purge) {
				listed++
			}
		}
		if uint64(len(page)) < unlistedPage {
			return listed, nil
		}
		after = page[len(page)-1].k
	}
}

// settleUnlisted acts on record e (relistUnlisted), reporting whether its
// version was listed again; purge is relistUnlisted's.
func (s *Store) settleUnlisted(ctx context.Context, rec *op.BucketRecord, pool radosclient.Pool, oid string, e unlistedEntry, settle time.Duration, purge bool) bool {
	attrs := []any{slog.String("bucket", rec.Info.Bucket.Name)}
	key, ok := parseUnlistedKey(e.k)
	var note unlistedNote
	if ok {
		note, ok = parseUnlistedNote(e.v)
	}
	if !ok {
		slog.WarnContext(ctx, "removing a record of an unlisted version that does not parse", append(attrs, slog.String("record", e.k))...)
		s.removeRecord(ctx, rec, pool, oid, e.k, e.v)
		return false
	}
	attrs = append(attrs, slog.String("key", key.Name), slog.String("instance", key.Instance))
	now := s.now()
	if now.Sub(note.Time) < settle || note.Claim != nil && now.Sub(note.Claim.At) < settle {
		return false
	}
	kept, err := s.storedUnlisted(ctx, rec, key)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "could not read a version a replay left unlisted; the next pass reads it again", append(attrs, slog.Any("error", err))...)
		return false
	case !kept && note.holds(removalStalled):
		s.settleListed(ctx, rec, pool, oid, e, note, key, purge, attrs)
		return false
	case !kept:
		s.removeRecord(ctx, rec, pool, oid, e.k, e.v)
		return false
	}
	claimed, ok := s.claimUnlisted(ctx, rec, pool, oid, e, note)
	if !ok {
		return false
	}
	// The rest runs detached, so its outcome is read and the claim released
	// or the record removed whatever ctx does: a reader whose client left
	// must not hold its claim for the settle age.
	dctx := context.WithoutCancel(ctx)
	replayed := false
	left, judged, cerr := s.clearStaleRemovals(dctx, rec, key, purge)
	if cerr == nil && left == removalsCleared {
		left, replayed, cerr = s.settleLogged(dctx, rec, key, judged, false, purge)
		if left == versionGone {
			// Another replay took the null data since the reader judged it.
			var done bool
			if done, replayed, cerr = s.finishNullRemoval(dctx, rec, key, purge); cerr == nil && !done {
				left = removalsYoung
			}
		}
	}
	if replayed {
		if e, note, claimed, ok = s.claimReplayed(dctx, rec, pool, oid, e, note, claimed); !ok {
			return false
		}
	}
	switch {
	case cerr != nil:
		slog.WarnContext(ctx, "could not settle the removals pending on a version a replay left unlisted; the next pass tries again", append(attrs, slog.Any("error", cerr))...)
		s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
		return false
	case left == versionGone:
		s.removeRecord(dctx, rec, pool, oid, e.k, claimed)
		return false
	case left != removalsCleared:
		leftToRemoval(ctx, left, attrs)
		s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
		return false
	}
	if replayed {
		stored, serr := s.versionStored(dctx, rec, key)
		switch {
		case serr != nil:
			slog.WarnContext(ctx, "could not read a version again after replaying its removal; the next pass reads it again", append(attrs, slog.Any("error", serr))...)
			s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
			return false
		case !stored:
			slog.InfoContext(ctx, "carried out the logged removal of a version left unlisted", attrs...)
			s.removeRecord(dctx, rec, pool, oid, e.k, claimed)
			return false
		}
	}
	relist := s.relistNull
	if key.Instance != "" {
		relist = func(ctx context.Context, clock *relistClock, rec *op.BucketRecord, v meta.ObjKey) error {
			return s.relistVersion(ctx, clock, rec, v, note.OLHTag)
		}
	}
	rerr := s.runRelist(ctx, rec, key, relist)
	kept, err = s.storedUnlisted(dctx, rec, key)
	switch {
	case err != nil, kept:
		slog.WarnContext(ctx, "listing again a version a replay left unlisted did not list it; the next pass tries again",
			append(attrs, slog.Any("error", errors.Join(rerr, err)))...)
		s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
		return false
	}
	slog.InfoContext(ctx, "listed again a version a replay left unlisted", attrs...)
	s.takeListed(dctx, rec, pool, oid, e.k, note)
	return true
}

// settleListed acts on record e, note parsed, of key's version found not
// stored and unlisted while the record holds a stalled removal: a linker gave
// way to a DEL on it. A version gone has its record removed, once what its
// removal left is finished where the null version's remover stopped half way
// (finishNullRemoval). One stored and listed is keepCurrent's, whose link gave way: the transition's link landed
// and left it listed, not current, under the OLH entry that names it, as it
// would have stayed had no DEL been there for keepCurrent's link to give way
// to. The reader claims the record, fences the DELs' removers and cancels
// each DEL past the shard's tag timeout, or any with purge
// (clearStaleRemovals), dropping the record with nothing linked when that
// finds the version gone, and, while a younger DEL is pending or a recorded
// multipart completion's head stands unfenced, gives its claim back, logged,
// linking nothing. Otherwise, when the OLH entry read
// under the claim still names the version under the OLH tag the record holds,
// it runs keepCurrent's own link under that tag, which lists the version
// current again unless the entry names another since or the version is
// current already, both of which it logs apart; a give-way or a lost bound
// there gives the claim back, the record kept for a later pass. It then removes the record, as for any
// version listed: with the OLH entry naming another version, or under another
// tag, the version is noncurrent and listed, and nothing is linked over a
// newer write, the stalled removals with it, their DELs canceled or gone.
// Each removal or rewrite compares the record as claimed, so one a later
// give-way wrote in between stays.
func (s *Store) settleListed(ctx context.Context, rec *op.BucketRecord, pool radosclient.Pool, oid string, e unlistedEntry, note unlistedNote, key meta.ObjKey, purge bool, attrs []any) {
	stored, err := s.versionStored(ctx, rec, key)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "could not read a version a linker gave way to a removal of; the next pass reads it again", append(attrs, slog.Any("error", err))...)
		return
	case !stored && key.Instance != "":
		s.removeRecord(ctx, rec, pool, oid, e.k, e.v)
		return
	}
	claimed, ok := s.claimUnlisted(ctx, rec, pool, oid, e, note)
	if !ok {
		return
	}
	dctx := context.WithoutCancel(ctx)
	if !stored {
		done, replayed, ferr := s.finishNullRemoval(dctx, rec, key, purge)
		if replayed {
			if e, _, claimed, ok = s.claimReplayed(dctx, rec, pool, oid, e, note, claimed); !ok {
				return
			}
		}
		if ferr != nil || !done {
			slog.WarnContext(ctx, "could not finish the removal of a recorded null version; the next pass tries again", append(attrs, slog.Any("error", ferr))...)
			s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
			return
		}
		s.removeRecord(dctx, rec, pool, oid, e.k, claimed)
		return
	}
	left, _, err := s.clearStaleRemovals(dctx, rec, key, purge)
	switch {
	case err != nil:
		slog.WarnContext(ctx, "could not cancel the stale removals pending on a version a linker gave way to; the next pass tries again", append(attrs, slog.Any("error", err))...)
		s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
		return
	case left == versionGone:
		s.removeRecord(dctx, rec, pool, oid, e.k, claimed)
		return
	case left != removalsCleared:
		leftToRemoval(ctx, left, attrs)
		s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
		return
	}
	olh, err := s.newOLHIndex(rec, key).getOLH(dctx, &op.ObjectState{Bucket: rec, Key: olhHeadKey(key)})
	switch {
	case errors.Is(err, radosclient.ErrNotFound):
	case err != nil:
		slog.WarnContext(ctx, "could not read the olh entry of a version a linker gave way to; the next pass reads it again", append(attrs, slog.Any("error", err))...)
		s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
		return
	case olhNames(olh, key) && len(note.OLHTag) > 0 && olh.Tag == string(note.OLHTag):
		linked, kerr := s.keepCurrent(dctx, rec, key, note.OLHTag)
		switch {
		case kerr != nil:
			slog.WarnContext(ctx, "listing current again a version a linker gave way to did not link it; the next pass tries again", append(attrs, slog.Any("error", kerr))...)
			s.swapRecord(dctx, rec, pool, oid, e.k, claimed, e.v)
			return
		case linked:
			slog.InfoContext(ctx, "listed current again a version a linker gave way to, under the olh entry that names it", attrs...)
		default:
			slog.InfoContext(ctx, "left a version a linker gave way to as the key's writers left it; its record is taken", attrs...)
		}
	}
	s.removeRecord(dctx, rec, pool, oid, e.k, claimed)
}

// leftToRemoval logs a reader that leaves a recorded version, linking nothing,
// and why. At removalsHeld a recorded multipart completion wrote the version's
// head, and its DELs stay whatever their age until the upload is aborted or
// the head replaced. At removalsYoung a DEL on its data entry is younger than
// the shard's tag timeout, a removal that may still be live: a purge then
// leaves the version's head and tails with the bucket gone, and a lifecycle
// pass or a bucket delete acts on it at a later one. At removalsUnjudged and
// removalsUnclear settleLogged could not tell what the version's logged removal
// names, and a later pass asks again.
func leftToRemoval(ctx context.Context, left staleRemovals, attrs []any) {
	switch left {
	case removalsHeld:
		slog.InfoContext(ctx, "a recorded multipart completion wrote the head of a recorded version; it leaves the version and the removals pending on it until the upload is aborted or the head replaced", attrs...)
		return
	case removalsUnjudged:
		slog.InfoContext(ctx, "a removal of a recorded version was logged while the one before it was settled; it leaves the version", attrs...)
		return
	case removalsUnclear:
		slog.InfoContext(ctx, "a modification of a recorded version's key is pending, and its data may be newer than its logged removal; it leaves the version", attrs...)
		return
	default:
	}
	slog.WarnContext(ctx, "a removal younger than the tag timeout is pending on a recorded version; it leaves it", attrs...)
}

// takeListed takes out of record k, once a relist has listed its version,
// the removals listedOn, the record as the relist claimed it, names refused,
// and those it names stalled, whose DELs the reader canceled or found gone
// before the relist (clearStaleRemovals), so that no record keeps a removal
// that no longer exists, and removes the record once it names no removal. A
// removal pending, named when the record was claimed or merged in since,
// stays, as does the record that names it: its writer's check after its own
// replay reads it to learn that a replay kept its removal (checkRemoval), and
// the version listed again is still one no replay removed for that writer. The record left loses its
// claim and keeps its time, so the prune takes it once that is unlistedSettle
// old (pruneUnlisted). Each write compares the record as read, and a compare
// another writer refused reads and takes out again, up to
// unlistedMergeTries; a record that does not parse, or a failure, is left
// for the next reader, logged.
func (s *Store) takeListed(ctx context.Context, rec *op.BucketRecord, pool radosclient.Pool, oid, k string, listedOn unlistedNote) {
	attrs := []any{slog.String("bucket", rec.Info.Bucket.Name), slog.String("record", k)}
	for range unlistedMergeTries {
		cur, err := readRecords(ctx, pool, oid, []string{k})
		if err != nil {
			slog.WarnContext(ctx, "could not read the record of a version listed again; the next pass reads it again", append(attrs, slog.Any("error", err))...)
			return
		}
		v, ok := cur[k]
		if !ok {
			return
		}
		n, ok := parseUnlistedNote(v)
		if !ok {
			return
		}
		for tag, st := range listedOn.Removals {
			if (st == removalRefused || st == removalStalled) && n.Removals[tag] == st {
				delete(n.Removals, tag)
			}
		}
		w := radosclient.NewWriteOp()
		w.OmapCmp(k, radosclient.CmpEQ, v)
		if len(n.Removals) == 0 {
			w.OmapRmKeys([]string{k})
		} else {
			n.Claim = nil
			to, merr := json.Marshal(n)
			if merr != nil {
				return
			}
			w.OmapSet(map[string][]byte{k: to})
		}
		_, err = pool.Write(ctx, oid, w, radosclient.OpFlagNone)
		switch {
		case err == nil, errors.Is(err, radosclient.ErrNotFound):
			return
		case !errors.Is(err, radosclient.ErrCanceled):
			slog.WarnContext(ctx, "could not take the refused removals out of the record of a version listed again; the next pass reads it again", append(attrs, slog.Any("error", err))...)
			return
		}
	}
	slog.WarnContext(ctx, "could not take the refused removals out of the record of a version listed again; the next pass reads it again", append(attrs, slog.Any("error", errRecordContended))...)
}

// claimUnlisted claims record e, whose value parsed is note, for this reader:
// it rewrites the record with a claim of a fresh token and the time, under a
// compare of the value read, and returns the claimed value. A compare that
// fails, another reader's claim or a later replay's record landing since the
// read, reports false, and the reader leaves the record.
func (s *Store) claimUnlisted(ctx context.Context, rec *op.BucketRecord, pool radosclient.Pool, oid string, e unlistedEntry, note unlistedNote) ([]byte, bool) {
	note.Claim = &unlistedClaim{By: meta.NewOLHTag(), At: s.now()}
	claimed, err := json.Marshal(note)
	if err != nil {
		return nil, false
	}
	return claimed, s.swapRecord(ctx, rec, pool, oid, e.k, e.v, claimed)
}

// claimReplayed is record e, note its value parsed, as the replay settleLogged
// ran under this reader's claim left it: as it was while it still holds
// claimed, and otherwise, the replay having merged a removal it refused or
// kept into it and so dropped the claim, read and claimed again. It reports
// false, and the reader stops, when the record is gone or no longer parses, or
// another writer holds it, and when the read fails, logged: the claim then
// lapses as a dead reader's does.
func (s *Store) claimReplayed(ctx context.Context, rec *op.BucketRecord, pool radosclient.Pool, oid string, e unlistedEntry, note unlistedNote, claimed []byte) (unlistedEntry, unlistedNote, []byte, bool) {
	cur, err := readRecords(ctx, pool, oid, []string{e.k})
	if err != nil {
		slog.WarnContext(ctx, "could not read a version's record again after replaying its removal; a later pass reads it again",
			slog.String("bucket", rec.Info.Bucket.Name), slog.String("record", e.k), slog.Any("error", err))
		return e, note, nil, false
	}
	v, ok := cur[e.k]
	if ok && bytes.Equal(v, claimed) {
		return e, note, claimed, true
	}
	now, parsed := parseUnlistedNote(v)
	if !ok || !parsed || now.Claim != nil {
		return e, note, nil, false
	}
	e.v = v
	claimed, ok = s.claimUnlisted(ctx, rec, pool, oid, e, now)
	return e, now, claimed, ok
}

// swapRecord rewrites record k from from to to, comparing from, and reports
// whether it did. A compare that fails or a record object gone is no error.
func (s *Store) swapRecord(ctx context.Context, rec *op.BucketRecord, pool radosclient.Pool, oid, k string, from, to []byte) bool {
	w := radosclient.NewWriteOp()
	w.AssertExists()
	w.OmapCmp(k, radosclient.CmpEQ, from)
	w.OmapSet(map[string][]byte{k: to})
	_, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone)
	if err != nil && !errors.Is(err, radosclient.ErrCanceled) && !errors.Is(err, radosclient.ErrNotFound) {
		slog.WarnContext(ctx, "could not rewrite the record of an unlisted version", slog.String("bucket", rec.Info.Bucket.Name), slog.Any("error", err))
	}
	return err == nil
}

// removeRecord removes record k while it holds v.
func (s *Store) removeRecord(ctx context.Context, rec *op.BucketRecord, pool radosclient.Pool, oid, k string, v []byte) {
	w := radosclient.NewWriteOp()
	w.OmapCmp(k, radosclient.CmpEQ, v)
	w.OmapRmKeys([]string{k})
	if _, err := pool.Write(ctx, oid, w, radosclient.OpFlagNone); err != nil && !errors.Is(err, radosclient.ErrCanceled) && !errors.Is(err, radosclient.ErrNotFound) {
		slog.WarnContext(ctx, "could not remove the record of a version listed again or gone; the next pass reads it again",
			slog.String("bucket", rec.Info.Bucket.Name), slog.Any("error", err))
	}
}

// storedUnlisted reports whether key's version, of rec's bucket, is stored
// and unlisted: its head is there, the OLH head holding the null version's
// data, and its instance entry names no list entry (unlistedVersion).
func (s *Store) storedUnlisted(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (bool, error) {
	st, err := s.readOLHHead(ctx, rec, key)
	if err != nil || !st.Exists {
		return false, err
	}
	return s.unlistedVersion(ctx, rec, key, st)
}

// RelistUnlisted implements op.BucketStore for a purge: every version rec's
// unlisted-version object names is listed again whatever its record's age,
// so that the purge's listing deletes it (relistUnlisted).
func (s *Store) RelistUnlisted(ctx context.Context, rec *op.BucketRecord) (int, error) {
	return s.relistUnlisted(ctx, rec, 0, true, func() bool { return false })
}

// removeUnlistedRecords removes info's unlisted-version object with its
// bucket, logging a failure: what it leaves is an object no request reads.
func (s *Store) removeUnlistedRecords(ctx context.Context, info *meta.BucketInfo) {
	pool, err := s.indexPool(ctx, info)
	if err == nil {
		w := radosclient.NewWriteOp()
		w.Remove()
		_, err = pool.Write(ctx, unlistedOID(info), w, radosclient.OpFlagNone)
	}
	if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		slog.WarnContext(ctx, "could not remove the removed bucket's record of unlisted versions", slog.String("bucket", info.Bucket.Name), slog.Any("error", err))
	}
}
