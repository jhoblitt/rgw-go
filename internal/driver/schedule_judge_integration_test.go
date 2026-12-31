//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"

	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
)

// The faults a schedule's end state can have, whatever its requests were.
const (
	listedNoData    = "LISTED-NO-DATA"
	storedNotListed = "STORED-NOT-LISTED"
	storedNoEntry   = "STORED-NO-ENTRY"
	// The same of data whose write was answered an error.
	refusedNotListed = "REFUSED-NOT-LISTED"
	entryStuck       = "ENTRY-STUCK"
	pendingLeft      = "PENDING-LEFT"
	currents         = "CURRENTS"
	stats            = "STATS"
	olhMissing       = "OLH-NAMES-MISSING"
	logLeft          = "LOG-LEFT"
	tailsQueued      = "HEAD-WITH-TAILS-QUEUED"
	tailsGone        = "HEAD-WITH-TAILS-GONE"
	tailsLeft        = "TAILS-LEFT"
	queuedTwice      = "QUEUED-TWICE"
	servedOther      = "SERVED-OTHER"
	unreadable       = "UNREADABLE"
	listedTwice      = "LISTED-TWICE"
	entryOther       = "ENTRY-OF-ANOTHER"
	entryLowered     = "CANCEL-LOWERED-ENTRY"
	olhSplit         = "OLH-HEAD-AND-INDEX-DIFFER"
	strayHead        = "HEAD-WITHOUT-OBJECT"
	keyServes        = "KEY-SERVES-ANOTHER-VERSION"
	otherVersion     = "OTHER-VERSION-CHANGED"
	copyBroken       = "COPY-BROKEN"
	// Those below are about what the requests were answered.
	writeLost     = "ACKED-WRITE-LOST"
	writeHidden   = "ACKED-WRITE-NOT-CURRENT"
	deleteKept    = "ACKED-DELETE-KEPT"
	noMarker      = "ACKED-DELETE-WITHOUT-MARKER"
	refusedStored = "REFUSED-WRITE-STORED"
	tagsCarried   = "TAGS-CARRIED"
	tagsLost      = "TAGS-LOST"
	wrongAnswer   = "WRONG-ANSWER"
	unanswered    = "UNANSWERED"
)

// placed is an object of the bucket's data in one of the site's pools.
type placed struct{ pool, oid string }

func (p placed) String() string { return p.oid + " in the pool " + p.pool }

// headVersion is a version of k as its head and its tails have it. All of the
// head is of one read, so that its tags are those of its data and its manifest
// names the tails of that data, whatever a gateway's read of the key, which
// follows the OLH, would come to.
type headVersion struct {
	attrs map[string][]byte
	data  string
	// tails are the objects the manifest names beside the head, and gone those
	// of them that there are none of.
	tails, gone []placed
}

// keyState is what the cluster has of k when nothing is under way, read past
// the gateways and their clients' memory.
type keyState struct {
	// versions are those with data, by instance: "" is the null version, which
	// is on the key's OLH head.
	versions map[string]*headVersion
	// olhAttrs are the OLH head's, nil when there is none.
	olhAttrs map[string][]byte
	// entries are the data entries of k by the key the shard has them under:
	// the plain one, where the null version's is when the key has no OLH and
	// where a version marker is otherwise, and one for each version.
	entries map[string]rgwcls.DirEntry
	olh     *rgwcls.OLHEntry
	// listed is what the class lists of k, which is what every gateway lists.
	listed []rgwcls.DirEntry
	header rgwcls.DirHeader
	// others counts what else is in the shard: the bucket's uploads.
	others rgwcls.CategoryStats
	// queued are the objects that wait for garbage collection, where the queue
	// says they are, with the tags they are queued under.
	queued map[placed][]string
	// refs are who holds each queued object that is there now, and once the
	// collector has come to it.
	refs map[placed]tailRefs
	// loose are the bucket's objects of data that the gateways wrote, that are
	// there and that no head names.
	loose []placed
	// uploadIDs are schedEnv's.
	uploadIDs []string
	// kept are the copies of k in the other bucket, by their key.
	kept map[string]*headVersion
	// refused says that the null version is of a write answered an error.
	refused bool
	// died are the tags of the index operations of requests that died.
	died map[string]bool
}

// tailRefs are the references to a tail by tag, "" one that no tag names: the
// object that it was written for has that. shared says that a copy of an object
// has taken one too.
type tailRefs struct {
	now, swept map[string]bool
	shared     bool
}

// sweep is what cls_rc_refcount_put leaves of refs for each of tags in turn, as
// the collector calls it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/refcount/cls_refcount.cc#L88-L139 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/refcount/cls_refcount.cc#L88-L139 at v20.2.4).
// Nothing left is the object's end. A tag that is among retired has given its
// reference back before, and gives back no other.
func sweep(refs map[string]bool, retired, tags []string) map[string]bool {
	left := maps.Clone(refs)
	for _, tag := range tags {
		if slices.Contains(retired, tag) {
			continue
		}
		retired = append(slices.Clip(retired), tag)
		if !left[tag] {
			tag = ""
		}
		delete(left, tag)
	}
	return left
}

// holds reports whether the head v still has its reference to the object. It is
// the one its tail tag names, or for the head the object was written for, the
// one that no tag names.
func (r tailRefs) holds(v *headVersion) bool {
	tag := string(v.attrs[meta.AttrTailTag])
	if !r.now[tag] {
		tag = ""
	}
	return r.swept[tag]
}

const readAll = 1 << 20

// get reads an object, and reports whether it is there.
func (e *schedEnv) get(pool, oid string, o *radosclient.ReadOp) bool {
	_, err := e.lane.pools[pool].Read(context.Background(), oid, o, radosclient.OpFlagNone)
	if errors.Is(err, radosclient.ErrNotFound) {
		return false
	}
	schedMust("reading "+oid, err)
	return true
}

func schedDecode[T any](what string, b []byte, dec func(*denc.Decoder) T) T {
	d := denc.NewDecoder(b)
	v := dec(d)
	schedMust("decoding "+what, d.Err())
	return v
}

// state reads k, whose versions besides the null one are of instances.
func (e *schedEnv) state(instances ...string) *keyState {
	st := &keyState{versions: map[string]*headVersion{}, entries: map[string]rgwcls.DirEntry{}, queued: map[placed][]string{}, refs: map[placed]tailRefs{}, kept: map[string]*headVersion{}, uploadIDs: e.uploadIDs, died: map[string]bool{}}
	heads := map[string]bool{}
	named := map[placed]bool{}
	for _, in := range append([]string{""}, instances...) {
		heads[e.headOID(in)] = true
		o := radosclient.NewReadOp()
		x, d := o.GetXattrs(), o.Read(0, readAll)
		if !e.get(schedData, e.headOID(in), o) {
			continue
		}
		if in == "" {
			st.olhAttrs = x.Xattrs
		}
		raw, ok := x.Xattrs[meta.AttrManifest]
		if !ok {
			continue
		}
		v := &headVersion{attrs: x.Xattrs}
		v.data = e.dataOf(schedDecode("a manifest", raw, meta.DecodeManifest), d.Data, v)
		st.versions[in] = v
		for _, t := range v.tails {
			named[t] = true
		}
	}
	for _, name := range e.kept {
		o := radosclient.NewReadOp()
		x, d := o.GetXattrs(), o.Read(0, readAll)
		if !e.get(schedData, keptOID(name), o) {
			continue
		}
		v := &headVersion{attrs: x.Xattrs}
		v.data = e.dataOf(schedDecode("a manifest", x.Xattrs[meta.AttrManifest], meta.DecodeManifest), d.Data, v)
		st.kept[name] = v
		for _, t := range v.tails {
			named[t] = true
		}
	}
	e.readShard(st)
	e.readQueue(st)
	e.readRefs(st)
	for _, pool := range []string{schedData, schedCold} {
		for _, oid := range e.lane.site.WriteOrder(pool, "") {
			at := placed{pool, oid}
			if heads[oid] || named[at] || slices.Contains(st.loose, at) || !strings.HasPrefix(oid, e.rec.Info.Bucket.Marker+"_") {
				continue
			}
			stat := radosclient.NewReadOp()
			stat.Stat()
			if e.get(pool, oid, stat) {
				st.loose = append(st.loose, at)
			}
		}
	}
	if r := e.holder(st); r != nil {
		st.refused = r.Err != nil
	}
	e.lane.prepared.Range(func(tag, who any) bool {
		st.died[fmt.Sprint(tag)] = slices.ContainsFunc(e.requests, func(r *request) bool { return r.Name == who && !r.Done })
		return true
	})
	return st
}

// dataOf reads what the manifest puts together, of which head is the head's
// part, and notes its tails in v.
func (e *schedEnv) dataOf(m meta.Manifest, head []byte, v *headVersion) string {
	var data strings.Builder
	it, err := m.Seek(0)
	for ; err == nil && !it.Done(); err = it.Next() {
		obj, _, inHead := it.Location()
		if inHead {
			data.Write(head[:min(uint64(len(head)), it.StripeSize())])
			continue
		}
		at := placed{schedData, meta.Stripe{Obj: obj}.OID()}
		o := radosclient.NewReadOp()
		d := o.Read(0, readAll)
		there := e.get(at.pool, at.oid, o)
		if !there {
			o = radosclient.NewReadOp()
			d = o.Read(0, readAll)
			if there = e.get(schedCold, at.oid, o); there {
				at.pool = schedCold
			} else {
				v.gone = append(v.gone, at)
			}
		}
		v.tails = append(v.tails, at)
		data.Write(d.Data)
	}
	schedMust("walking a manifest", err)
	return data.String()
}

// readShard reads k's entries and its listing, of one moment.
func (e *schedEnv) readShard(st *keyState) {
	o := radosclient.NewReadOp()
	list := rgwcls.BucketList(o, rgwcls.ListOp{NumEntries: 1000, ListVersions: true}, cephlink.Release())
	omap := o.OmapGetVals("", "", 1000)
	if !e.get(schedIndex, schedShard(e.rec), o) {
		schedMust("reading the index", errors.New("the shard is gone"))
	}
	ret, err := list.Result()
	schedMust("listing the shard", err)
	st.header = ret.Dir.Header
	for key, b := range omap.Values {
		typ, k, marker, special := rgwcls.ParseSpecialIndexKey(key)
		switch {
		case !special && key == "k":
			st.entries[key] = schedDecode("an entry", b, rgwcls.DecodeDirEntry)
		case special && k.Name == "k" && typ == rgwcls.BIIndexOLH:
			st.olh = new(schedDecode("the OLH's entry", b, rgwcls.DecodeOLHEntry))
		case special && k.Name == "k" && !marker:
			st.entries[key] = schedDecode("an entry", b, rgwcls.DecodeDirEntry)
		case !special:
			if en := schedDecode("an entry", b, rgwcls.DecodeDirEntry); en.Exists && en.Key.Name != "k" {
				st.others.NumEntries++
				st.others.TotalSize += en.Meta.AccountedSize
			}
		}
	}
	for _, key := range slices.Sorted(maps.Keys(ret.Dir.Entries)) {
		if en := ret.Dir.Entries[key]; en.Key.Name == "k" && en.Flags&rgwcls.FlagVerMarker == 0 {
			st.listed = append(st.listed, en)
		}
	}
}

func (e *schedEnv) readQueue(st *keyState) {
	o := radosclient.NewReadOp()
	list := gc.QueueList(o, "", 1000, false, cephlink.Release())
	if !e.get(schedGC, gc.ShardOID(0), o) {
		schedMust("reading the garbage collection queue", errors.New("it is gone"))
	}
	ret, err := list.Result()
	schedMust("listing the garbage collection queue", err)
	for _, en := range ret.Entries {
		for _, x := range en.Chain {
			at := placed{x.Pool, x.Key.Name}
			for _, pool := range []string{schedData, schedCold} {
				if e.lane.site.Place(pool, "").String() == x.Pool {
					at.pool = pool
				}
			}
			if tags := st.queued[at]; !slices.Contains(tags, en.Tag) {
				st.queued[at] = append(tags, en.Tag)
			}
		}
	}
}

// readRefs reads who holds the objects that are queued and there.
func (e *schedEnv) readRefs(st *keyState) {
	for at, tags := range st.queued {
		if at.pool != schedData && at.pool != schedCold {
			continue
		}
		o := radosclient.NewReadOp()
		x := o.GetXattrs()
		if !e.get(at.pool, at.oid, o) {
			continue
		}
		r := tailRefs{now: map[string]bool{"": true}}
		var retired []string
		if b, ok := x.Xattrs[refcount.XattrName]; ok {
			held := schedDecode("a tail's references", b, refcount.DecodeRefcount)
			r.now, retired, r.shared = held.Refs, held.RetiredRefs, true
		}
		r.swept = sweep(r.now, retired, tags)
		st.refs[at] = r
	}
}

// isCurrent is rgw_bucket_dir_entry::is_current: an entry without a version is
// its key's only one
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_types.h#L446-L451 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_types.h#L446-L451 at v20.2.4).
func isCurrent(en *rgwcls.DirEntry) bool {
	return en.Flags&rgwcls.FlagVer == 0 || en.Flags&rgwcls.FlagCurrent != 0
}

// nullData is the null version, as what a fault is about.
const nullData = ""

// found is a fault, with what it is about: a version by its instance, a tail by
// its name or a request by its own. An empty one is of a read that gave an object
// without data, and extra is how many entries the shard counts beyond those it has.
type found struct {
	cephsched.Fault
	about string
	empty bool
	extra int64
}

type verdict []found

func (v *verdict) add(on bool, kind, about, format string, args ...any) {
	if on {
		*v = append(*v, found{Kind: kind, What: fmt.Sprintf(format, args...), about: about})
	}
}

func shown(instance string) string {
	if instance == "" {
		return "the null version"
	}
	return "version " + instance
}

// faults are what is wrong with the state whatever led to it.
func (st *keyState) faults() (out verdict) {
	st.listingFaults(&out)
	st.entryFaults(&out)
	st.olhFaults(&out)
	st.tailFaults(&out)
	return out
}

func (st *keyState) listingFaults(out *verdict) {
	times, current := map[string]int{}, 0
	for i := range st.listed {
		en := &st.listed[i]
		if isCurrent(en) {
			current++
		}
		if en.Flags&rgwcls.FlagDeleteMarker != 0 {
			continue
		}
		in := en.Key.Instance
		times[in]++
		out.add(times[in] == 2, listedTwice, in, "%s is listed more than once", shown(in))
		out.add(st.versions[in] == nil, listedNoData, in, "%s is listed and has no data", shown(in))
		st.compare(out, "is listed with", en)
	}
	out.add(len(st.listed) > 0 && current != 1, currents, "", "%d of the %d versions listed are current", current, len(st.listed))
	for _, in := range slices.Sorted(maps.Keys(st.versions)) {
		kind, what := storedNotListed, "has data"
		if in == "" && st.refused {
			kind, what = refusedNotListed, "has data, of a write answered an error,"
		}
		out.add(times[in] == 0, kind, in, "%s %s and is not listed", shown(in), what)
	}
}

// compare compares what en says of its version's data with the version's head.
func (st *keyState) compare(out *verdict, how string, en *rgwcls.DirEntry) {
	v := st.versions[en.Key.Instance]
	if v == nil || len(v.gone) > 0 {
		return
	}
	etag := strings.Trim(string(v.attrs[meta.AttrETag]), "\x00")
	out.add(en.Meta.ETag != etag || en.Meta.AccountedSize != uint64(len(v.data)), entryOther, en.Key.Instance,
		"%s %s the ETag %s, %d bytes and the tag %q, and its head has %s and %d bytes",
		shown(en.Key.Instance), how, en.Meta.ETag, en.Meta.AccountedSize, en.Tag, etag, len(v.data))
}

func (st *keyState) entryFaults(out *verdict) {
	listed := func(in string) bool {
		return slices.ContainsFunc(st.listed, func(en rgwcls.DirEntry) bool {
			return en.Key.Instance == in && en.Flags&rgwcls.FlagDeleteMarker == 0
		})
	}
	has := map[string]bool{}
	objects, size := st.others.NumEntries, st.others.TotalSize
	for _, key := range slices.Sorted(maps.Keys(st.entries)) {
		en := st.entries[key]
		// What a dead gateway has pending stays until something finds it older
		// than the shard's tag timeout.
		died := slices.ContainsFunc(en.PendingMap, func(p rgwcls.PendingEntry) bool { return st.died[p.Tag] })
		if en.Flags&rgwcls.FlagVerMarker == 0 {
			in := en.Key.Instance
			has[in] = true
			out.add(st.versions[in] == nil && !listed(in) && !died, entryStuck, in,
				"%s has the entry %q, exists %t, and no data", shown(in), key, en.Exists)
			if en.Exists && en.Flags&rgwcls.FlagDeleteMarker == 0 {
				st.compare(out, "has an entry with", &en)
			}
		}
		if en.Exists && en.Flags&(rgwcls.FlagDeleteMarker|rgwcls.FlagVerMarker) == 0 {
			objects++
			size += en.Meta.AccountedSize
		}
		for _, p := range en.PendingMap {
			out.add(!st.died[p.Tag], pendingLeft, en.Key.Instance, "the entry %q has a pending operation %d of tag %q", key, p.Info.Op, p.Tag)
		}
	}
	for _, in := range slices.Sorted(maps.Keys(st.versions)) {
		out.add(!has[in] && (in != "" || !st.refused), storedNoEntry, in, "%s has data and no entry", shown(in))
	}
	var counted rgwcls.CategoryStats
	for _, s := range st.header.Stats {
		counted.NumEntries += s.NumEntries
		counted.TotalSize += s.TotalSize
	}
	if counted.NumEntries != objects || counted.TotalSize != size {
		*out = append(*out, found{
			Kind:  stats,
			What:  fmt.Sprintf("the shard counts %d objects of %d bytes, and has %d of %d", counted.NumEntries, counted.TotalSize, objects, size),
			extra: int64(counted.NumEntries) - int64(objects), //nolint:gosec // a handful of entries
		})
	}
}

// olhFaults compares the key's OLH, on its head and in the index, with each
// other and with the versions there are. A removal of the last version leaves
// both, with the log of it, where a writer's pending attribute refused the clear:
// they name nothing any more, and the key's next write or delete takes them up.
func (st *keyState) olhFaults(out *verdict) {
	for _, name := range slices.Sorted(maps.Keys(st.olhAttrs)) {
		out.add(strings.HasPrefix(name, meta.AttrOLHPendingPrefix), logLeft, "", "the OLH head has a pending attribute")
	}
	out.add(st.olhAttrs != nil && st.versions[""] == nil && st.olh == nil, strayHead, "", "the key has a head without data, and the index no OLH")
	var names meta.OLHInfo
	info := st.olhAttrs[meta.AttrOLHInfo]
	if len(st.versions) == 0 && len(st.listed) == 0 {
		return
	}
	if len(info) > 0 {
		names = schedDecode("the OLH", info, meta.DecodeOLHInfo)
		target := names.Target.Key.Instance
		out.add(!names.Removed && st.versions[target] == nil && !slices.ContainsFunc(st.listed, func(en rgwcls.DirEntry) bool {
			return en.Key.Instance == target && en.Flags&rgwcls.FlagDeleteMarker != 0
		}), olhMissing, target, "the OLH head names %s, which there is none of", shown(target))
	}
	if st.olh == nil {
		return
	}
	// A log says what the head is still to be told.
	out.add(len(info) > 0 && st.olh.Exists && len(st.olh.PendingLog) == 0 && (names.Target.Key.Instance != st.olh.Key.Instance || names.Removed != st.olh.DeleteMarker), olhSplit, "",
		"the OLH head names %s, removed %t, and the index's entry %s, a delete marker %t",
		shown(names.Target.Key.Instance), names.Removed, shown(st.olh.Key.Instance), st.olh.DeleteMarker)
	target := st.olh.Key.Instance
	out.add(st.olh.Exists && !st.olh.DeleteMarker && st.versions[target] == nil, olhMissing, target, "the OLH's entry names %s, which has no data", shown(target))
	out.add(len(st.olh.PendingLog) > 0, logLeft, "", "the OLH's entry has a log of %d epochs", len(st.olh.PendingLog))
}

// tailFaults compares the tails with the garbage collection queue. A head in
// place breaks once the collector gives up its reference to a tail, if not at
// once then with the last other head that shares the tail. A tail that no head
// names stays for good when nobody queued it for every reference it has, where
// it is.
func (st *keyState) tailFaults(out *verdict) {
	for _, in := range slices.Sorted(maps.Keys(st.versions)) {
		v := st.versions[in]
		out.add(len(v.gone) > 0, tailsGone, in, "the head of %s names %v, which there are none of", shown(in), v.gone)
		for _, t := range v.tails {
			r, ok := st.refs[t]
			out.add(ok && !r.holds(v), tailsQueued, in, "the head of %s names %s, which is queued for garbage collection under %q", shown(in), t, st.queued[t])
		}
	}
	for _, name := range slices.Sorted(maps.Keys(st.kept)) {
		v := st.kept[name]
		out.add(len(v.gone) > 0, copyBroken, name, "the copy %s names %v, which there are none of", name, v.gone)
		for _, t := range v.tails {
			r, ok := st.refs[t]
			out.add(ok && !r.holds(v), copyBroken, name, "the copy %s names %s, whose reference is queued for garbage collection under %q", name, t, st.queued[t])
		}
	}
	for _, t := range st.loose {
		r, ok := st.refs[t]
		out.add(!ok, tailsLeft, t.oid, "no head names %s, and it is not queued for garbage collection", t)
		out.add(len(r.swept) > 0, tailsLeft, t.oid, "no head names %s, and what is queued for garbage collection leaves the references %q", t, slices.Sorted(maps.Keys(r.swept)))
	}
	for _, t := range slices.SortedFunc(maps.Keys(st.queued), func(a, b placed) int { return strings.Compare(a.String(), b.String()) }) {
		under := slices.DeleteFunc(slices.Clone(st.queued[t]), func(tag string) bool { return slices.Contains(st.uploadIDs, tag) })
		out.add(len(under) > 1 && !st.refs[t].shared, queuedTwice, t.oid, "%s is queued under %q", t, under)
	}
}

// holder is the request whose data the null version has, nil when it has none
// or nobody's.
func (e *schedEnv) holder(st *keyState) *request {
	v := st.versions[""]
	if v == nil {
		return nil
	}
	for _, r := range e.requests {
		if r.stores != "" && r.stores == v.data {
			return r
		}
	}
	return nil
}

// answered204 reports whether the client of a DELETE that has ended was told that
// the version is gone, as DeleteObject tells it for these errors of the store's
// too (DeleteObject.Execute).
func answered204(r *request) bool {
	return r.Err == nil || errors.Is(r.Err, op.ErrNoSuchKey) || errors.Is(r.Err, op.ErrConcurrentModification)
}

// over is the step by which the removal r is over: the first at which a client
// was told so. That is r's own, or one whose request followed the key's OLH once
// the removal was logged there, and with that carried it out or found it so. It
// is math.MaxInt when nobody was told.
func (e *schedEnv) over(r *request) int {
	at, logged := math.MaxInt, r.logged
	if r.Done && r.Began > 0 {
		at = r.Ended
	}
	if r.Began > 0 {
		logged = math.MaxInt
		for _, method := range []string{"bucket_unlink_instance", "bucket_link_olh"} {
			for _, st := range e.calls(method) {
				if st.Who == r.Name {
					logged = min(logged, st.At)
				}
			}
		}
	}
	for _, st := range e.headReads() {
		if o := e.request(st.Who); st.At > logged && o != r && o.stores == "" && o.Done && (o.Err == nil || errors.Is(o.Err, op.ErrNoSuchKey)) {
			at = min(at, o.Ended)
		}
	}
	return at
}

// answerFaults compares what is stored of the key with what the requests were
// answered. A write answered 200 is stored, or a request that was not over
// before the write began took its place, and a delete answered 204 left nothing
// of a write that ended before it began.
func (e *schedEnv) answerFaults(st *keyState) (out verdict) {
	holds := e.holder(st)
	out.add(st.versions[""] != nil && holds == nil && len(st.versions[""].gone) == 0, unreadable, "", "the null version's data is nobody's")
	// removed reports whether a removal was not over before r began, and changed
	// whether that or another write was not.
	removed := func(r *request) bool {
		return slices.ContainsFunc(e.requests, func(o *request) bool { return o != r && o.removes && e.over(o) > r.Began })
	}
	changed := func(r *request) bool {
		return removed(r) || slices.ContainsFunc(e.requests, func(o *request) bool {
			return o != r && o.stores != "" && (!o.Done || o.Ended > r.Began)
		})
	}
	var current *rgwcls.DirEntry
	if i := slices.IndexFunc(st.listed, func(en rgwcls.DirEntry) bool { return isCurrent(&en) }); i >= 0 {
		current = &st.listed[i]
	}
	for _, r := range e.requests {
		if !r.Done {
			out.add(r.Began > 0 && r.Dies == nil, unanswered, r.Name, "%s was never answered", r.Name)
			continue
		}
		out.add(r.Began > 0 && r.Err != nil && !slices.ContainsFunc(r.may, func(err error) bool { return errors.Is(r.Err, err) }), wrongAnswer, r.Name, "%s was answered %v", r.Name, r.Err)
		if r.Err != nil && (!r.removes || !answered204(r)) {
			// A write answered SlowDown may be stored: the client is to send it
			// again.
			out.add(r == holds && !errors.Is(r.Err, op.ErrSlowDown), refusedStored, r.Name, "%s was answered an error and is stored", r.Name)
			continue
		}
		switch {
		case r.stores != "" && r != holds:
			out.add(holds != nil && holds.Done && holds.Ended < r.Began, writeLost, r.Name, "%s was answered 200, and the key holds what %s stored before it began", r.Name, holds.name())
			out.add(holds == nil && !removed(r), writeLost, r.Name, "%s was answered 200, and the key holds nothing", r.Name)
		case r.stores != "":
			out.add(!removed(r) && (current == nil || current.Key.Instance != "" || current.Flags&rgwcls.FlagDeleteMarker != 0), writeHidden, r.Name,
				"%s was answered 200 and is stored, and is not what the listing calls current", r.Name)
		case r.removes:
			out.add(holds != nil && holds.Done && holds.Ended < r.Began, deleteKept, r.Name, "%s was answered 204, and the key holds what %s stored before it began", r.Name, holds.name())
			out.add(r.marks && r.Err == nil && !changed(r) && (current == nil || current.Flags&rgwcls.FlagDeleteMarker == 0), noMarker, r.Name, "%s was answered 204, and no delete marker is current", r.Name)
		}
	}
	if e.keeps {
		v := st.versions["v1"]
		out.add(v == nil, otherVersion, "v1", "version v1 is gone")
		out.add(v != nil && len(v.gone) == 0 && v.data != e.body("one"), otherVersion, "v1", "version v1 has other data than it was given")
	}
	return out
}

func (r *request) name() string {
	if r == nil {
		return "nobody"
	}
	return r.Name
}

// serveFaults compares what a GET of the null version and one of the key give
// with what is stored and listed. A GET can write, so they come after the state
// is read.
func (e *schedEnv) serveFaults(st *keyState) (out verdict) {
	null := schedKey("")
	if e.rec.Info.Versioned() {
		null.Instance = meta.NullInstance
	}
	e.serves(&out, "the null version", null, "", st.versions[""], servedOther)
	// What the key gives is what the listing calls current.
	for _, en := range st.listed {
		if !isCurrent(&en) {
			continue
		}
		var v *headVersion
		if en.Flags&rgwcls.FlagDeleteMarker == 0 {
			v = st.versions[en.Key.Instance]
		}
		e.serves(&out, "the key", schedKey(""), en.Key.Instance, v, keyServes)
		return out
	}
	e.serves(&out, "the key", schedKey(""), "", nil, keyServes)
	return out
}

// serves compares what a GET of key gives with v, the data of the instance it
// stands for, nil for none.
func (e *schedEnv) serves(out *verdict, what string, key meta.ObjKey, instance string, v *headVersion, other string) {
	var got strings.Builder
	ctx, g := context.Background(), e.gateways[len(e.gateways)-1]
	o, err := g.StatObject(ctx, e.rec, key)
	there := err == nil && o.Exists && !o.DeleteMarker
	if errors.Is(err, op.ErrNoSuchKey) {
		err = nil
	}
	if there {
		err = g.ReadStoredForTest(ctx, o, 0, o.Size, &got)
	}
	switch {
	case v == nil:
		if there {
			*out = append(*out, found{Kind: other, What: fmt.Sprintf("a GET of %s gives %q, and there is none", what, got.String()), about: instance, empty: got.Len() == 0})
		}
		out.add(err != nil, unreadable, instance, "a GET of %s, which there is none of, gives %v", what, err)
	case len(v.gone) == 0:
		out.add(err != nil, unreadable, instance, "a GET of %s gives %v", what, err)
		out.add(err == nil && !there, other, instance, "a GET of %s finds none, and %q is stored", what, v.data)
		out.add(err == nil && there && got.String() != v.data, other, instance, "a GET of %s gives %q, and %q is stored", what, got.String(), v.data)
	}
}

// judge is the schedule's outcome: every fault of the state st, with the task
// that mends the defect where the schedule has the steps of a known one.
func (e *schedEnv) judge(st *keyState, more verdict) cephsched.Outcome {
	return e.outcome(slices.Concat(st.faults(), e.answerFaults(st), more, e.serveFaults(st)), e.known,
		"%s; %v holds the null version, %d listed", e.answers(), e.holder(st).name(), len(st.listed))
}

// cancelFaults are the cancels, whatever came of them, that gave an entry of the
// key a version below its own, or that did not compare the entry and so could
// have. No defect is known by them: rgw-go's leave an entry its version
// (docs/differences.md, "A cancel leaves an index entry its version").
func (e *schedEnv) cancelFaults() (out verdict) {
	for _, st := range e.calls("bucket_complete_op") {
		compared := map[string][]byte{}
		for _, step := range st.Op.Steps() {
			if c, ok := step.(*radosclient.OmapCmpStep); ok {
				compared[c.Key] = c.Value
			}
			x, ok := step.(*radosclient.ExecStep)
			if !ok || x.Method != "bucket_complete_op" {
				continue
			}
			o := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In))
			if o.Op != rgwcls.OpCancel || o.Key.Name != "k" {
				continue
			}
			en, found := rgwcls.DirEntry{}, false
			for _, key := range []string{o.Key.Name, rgwcls.InstanceIndexKey(o.Key, false)} {
				if b := compared[key]; !found && len(b) > 0 && (key != "k" || o.Key.Instance == "") {
					en = schedDecode("a compared entry", b, rgwcls.DecodeDirEntry)
					found = en.Flags&rgwcls.FlagVerMarker == 0
				}
			}
			out.add(!found, entryLowered, o.Key.Instance, "%s canceled an op of %s without a compare of its entry", st.Who, shown(o.Key.Instance))
			out.add(found && (o.Ver.Pool != en.Ver.Pool || o.Ver.Epoch < en.Ver.Epoch), entryLowered, o.Key.Instance,
				"%s's cancel left the entry of %s a version below its own", st.Who, shown(o.Key.Instance))
		}
	}
	return out
}

// outcome is what a schedule came to that has the faults, each with the task
// that known gives it.
func (e *schedEnv) outcome(faults verdict, known func(f *found) string, line string, args ...any) cephsched.Outcome {
	out := cephsched.Outcome{Line: fmt.Sprintf(line, args...)}
	for _, f := range slices.Concat(faults, e.cancelFaults()) {
		if slices.Contains(e.unjudged, f.Kind) || e.leftByTheDead(&f) {
			continue
		}
		f.Known = known(&f)
		out.Faults = append(out.Faults, f.Fault)
	}
	return out
}
