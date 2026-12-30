package driver

import (
	"cmp"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// What a completion or an abort retires, as RadosMultipartUpload's
// complete, cleanup_orphaned_parts, cleanup_part_history and abort do
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3038-L3263
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3433-L3640 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3882-L4107
// and
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4279-L4490 at v20.2.4).

// completeLockName is the cls_lock lock RGWCompleteMultipart takes on an
// upload's meta object
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6434 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7248 at v20.2.4).
const completeLockName = "RGWCompleteMultipart"

// lockXattrPrefix is LOCK_PREFIX, which cls_lock names a lock's xattr with
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/lock/cls_lock.cc#L103-L117 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/lock/cls_lock.cc#L103-L117 at v20.2.4).
const lockXattrPrefix = "lock."

// mpOptions are the multipart tunables, read once at Open. The defaults in
// the comments are rgw.yaml.in's, identical at v19.2.6 and v20.2.4.
type mpOptions struct {
	// lockMaxTime is rgw_mp_lock_max_time, 10 min, an int of seconds that
	// RGWCompleteMultipart narrows to an int and utime_t to a u32
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6430-L6432 at v19.2.6).
	lockMaxTime time.Duration
	minPartSize uint64 // rgw_multipart_min_part_size, 5 MiB
}

// readMPOptions reads the multipart options through conf, failing on the
// first option librados does not know or whose value does not parse.
func readMPOptions(conf *cephconf.Options) (mpOptions, error) {
	var r reads
	secs := readOption(&r, conf.Int64, "rgw_mp_lock_max_time")
	o := mpOptions{minPartSize: readOption(&r, conf.Size, "rgw_multipart_min_part_size")}
	if r.err != nil {
		return mpOptions{}, fmt.Errorf("reading the multipart options: %w", r.err)
	}
	o.lockMaxTime = time.Duration(uint32(secs)) * time.Second //nolint:gosec // narrowed as utime_t's seconds narrow it
	return o, nil
}

// newLockCookie is the cookie one completion or abort takes the
// RGWCompleteMultipart lock under, which no other hold shares: 128 random
// bits in hex. A cls_lock locker is the request's entity and its cookie
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock.cc#L174-L178,
// and locker_id_t's ordering,
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock_types.h#L80-L86, at v19.2.6
// and v20.2.4), and every request of this gateway is one entity, so only the
// cookie tells one attempt's hold from another's on this gateway: an unlock
// releases the hold of its own cookie alone, and answers ENOENT for any other
// (remove_lock,
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock.cc#L282-L304);
// a renewal under LOCK_FLAG_MUST_RENEW fails once its own hold is gone
// (lock_obj,
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock.cc#L190-L199);
// and an abort's assert_locked fails on the OSD then too
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock.cc#L507-L519).
// The exclusive lock refuses a second holder whatever its cookie
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock.cc#L201-L212).
// radosgw's serializer never sets a cookie and locks under ""
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock_client.h#L79;
// MPRadosSerializer,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.h#L848-L860 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.h#L905-L916 at v20.2.4),
// which is safe there because it unlocks only a hold its lock's reply confirmed;
// a radosgw gateway is another entity, so the cookie changes nothing in how its
// locks and these exclude each other.
func newLockCookie() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b) //nolint:errcheck // crypto/rand.Read never fails
	return hex.EncodeToString(b)
}

// lockMeta is MPRadosSerializer::try_lock
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3750-L3760;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L4613-L4624):
// one write op on the meta object, assert_exists then an exclusive
// lock under cookie, the attempt's own (newLockCookie), for
// rgw_mp_lock_max_time. The seam's error comes back for the caller's
// mapping: ENOENT for a missing meta object, EBUSY for another holder.
//
// A context that ends while the lock is in flight returns its error with the
// lock possibly landed, which would refuse every completion and abort of the
// upload for rgw_mp_lock_max_time; radosgw waits for the lock's reply
// whatever the client does (rgw_rados_operate,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_tools.cc#L235-L248 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_tools.cc#L260-L274 at v20.2.4),
// so it never leaves one it did not see. That hold is released under the
// same cookie (unlockMeta), which, being the attempt's own, releases nothing
// another request of this gateway holds; its ENOENT, for a lock that did
// not land, is ignored. A context already ended sends neither.
//
// first reports that no completion or abort ever held the lock before this
// one, so that no head can name the upload's parts and none has to be read
// (earlierCompletion): every completion at both floors locks the meta object
// before it writes a head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L6437-L6449 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7248-L7260 at v20.2.4),
// and the lock's xattr outlives it, since an unlock, a break and an expiry
// rewrite the xattr without the locker and none removes it
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/lock/cls_lock.cc#L282-L315 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/lock/cls_lock.cc#L282-L315 at v20.2.4).
// The op that takes the lock compares the xattr as absent, so no completion
// comes between the two; a compare that fails, ECANCELED, takes the lock in a
// second op without it.
func (s *Store) lockMeta(ctx context.Context, ref mpRef, cookie string) (first bool, err error) {
	if ctxErr := ctx.Err(); ctxErr != nil {
		return false, ctxErr
	}
	for _, first = range []bool{true, false} {
		w := radosclient.NewWriteOp()
		w.AssertExists()
		if first {
			w.CmpXattr(lockXattrPrefix+completeLockName, radosclient.CmpEQ, nil)
		}
		lock.Lock(w, lock.LockOp{Name: completeLockName, Type: lock.TypeExclusive, Cookie: cookie, Duration: s.mp.lockMaxTime}, s.release)
		_, err = ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone)
		if ctxErr := ctx.Err(); ctxErr != nil && errors.Is(err, ctxErr) {
			s.unlockMeta(ctx, ref, cookie)
			return false, err
		}
		if !errors.Is(err, radosclient.ErrCanceled) {
			break
		}
	}
	return first && err == nil, err
}

// The completion record, the attrs ceph/ceph#72103 (tracker #80896, in
// review after v19.2.6 and v20.2.4) writes on the meta object before the
// head write: the ID tag the completion's head carries, NUL included, and
// the version instance of that head (recordedInstance), "null" for the key's
// own head. A later completion or abort that finds them checks whether that
// head still carries the tag before it touches the parts (docs/differences.md,
// "A CompleteMultipartUpload records itself on the meta object before its
// head write").
const (
	attrMPCompletionTag      = meta.AttrPrefix + "mp_completion_tag"
	attrMPCompletionInstance = meta.AttrPrefix + "mp_completion_instance"
)

// recordedInstance is the instance a completion of key records, as
// ceph/ceph#72103 at 2c1db8239cc records it: key's own, which a completion
// takes on a bucket whose versioning is enabled, and "null", the key's own
// head, for a key without one.
func recordedInstance(key meta.ObjKey) string {
	if key.Instance == "" {
		return meta.NullInstance
	}
	return key.Instance
}

// recordedHead is the head a completion record names, read without following
// the key's OLH: the version of the recorded instance, the key's own head for
// "null" and for a record without one, as 2c1db8239cc's recorded_head reads
// it.
func (s *Store) recordedHead(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, metaAttrs map[string][]byte) (*op.ObjectState, error) {
	return s.readOLHHead(ctx, rec, recordedKey(key, metaAttrs))
}

// recordedKey is the key of recordedHead's head.
func recordedKey(key meta.ObjKey, metaAttrs map[string][]byte) meta.ObjKey {
	k := olhHeadKey(key)
	if inst, ok := metaAttrs[attrMPCompletionInstance]; ok && string(inst) != meta.NullInstance {
		k.Instance = string(inst)
	}
	return k
}

// renewAndRecord renews the completion's hold under cookie for another
// rgw_mp_lock_max_time, failing unless it still holds it, and in the same
// op writes the completion record for a head written under tag at instance:
// assert_exists, lock_exclusive with LOCK_FLAG_MUST_RENEW, as radosgw's
// renewal sends it since tracker #75375's fix (ceph/ceph#67696, after
// v19.2.6 and v20.2.4), and the record's two setxattrs.
func (s *Store) renewAndRecord(ctx context.Context, ref mpRef, cookie, tag, instance string) error {
	w := radosclient.NewWriteOp()
	w.AssertExists()
	lock.Lock(w, lock.LockOp{Name: completeLockName, Type: lock.TypeExclusive, Cookie: cookie, Duration: s.mp.lockMaxTime, Flags: lock.FlagMustRenew}, s.release)
	w.SetXattr(attrMPCompletionTag, []byte(tag+"\x00"))
	w.SetXattr(attrMPCompletionInstance, []byte(instance))
	_, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone)
	return err
}

// clearRecord removes the completion record of tag after a head write that
// certainly did not land, or whose head was removed again (removeRefused), so
// a retry may still complete the upload. It compares the tag, since the lock
// may have lapsed and the record be a later completion's. A failure is logged:
// the record then stays, and a retry is refused rather than completed.
func (s *Store) clearRecord(ctx context.Context, ref mpRef, tag string) {
	ctx = context.WithoutCancel(ctx)
	w := radosclient.NewWriteOp()
	w.CmpXattr(attrMPCompletionTag, radosclient.CmpEQ, []byte(tag+"\x00"))
	w.RmXattr(attrMPCompletionTag)
	w.RmXattr(attrMPCompletionInstance)
	if _, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone); err != nil {
		slog.WarnContext(ctx, "failed to remove the completion record; a retry of the upload will be refused",
			slog.String("oid", ref.oid), slog.Any("error", err))
	}
}

// unlockMeta is the serializer's unlock (Lock::unlock) of this client's
// hold under cookie, which RGWCompleteMultipart::complete sends whenever the
// lock was not released with the meta object
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_op.cc#L6582-L6593 at v19.2.6,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L7506-L7517 at v20.2.4).
// It runs to its end whatever the client does, and a failure is logged; a
// lock no longer held answers ENOENT, which is not.
func (s *Store) unlockMeta(ctx context.Context, ref mpRef, cookie string) {
	ctx = context.WithoutCancel(ctx)
	w := radosclient.NewWriteOp()
	lock.Unlock(w, completeLockName, cookie, s.release)
	if _, err := ref.pool.Write(ctx, ref.oid, w, radosclient.OpFlagNone); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
		slog.WarnContext(ctx, "failed to unlock the multipart meta object", slog.String("oid", ref.oid), slog.Any("error", err))
	}
}

// listPartsChunk is the page complete, cleanup_orphaned_parts and abort list
// the parts by
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3046,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3177,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3456).
const listPartsChunk = 1000

// registeredParts is every part an upload's meta object registers. parts are
// those numbered from 1, by number, which radosgw's completion and abort list
// and a completion assembles. rest are the others, which both leave behind
// (docs/ceph-upstream-bugs.md, "radosgw registers a part numbered below 1,
// which no completion or abort lists"): the parts numbered below 1, which a
// radosgw stores, and, for an upload without a v2 id, a part whose number
// another key spells too. No completed object names a part numbered below 1.
type registeredParts struct {
	parts, rest []meta.UploadPartInfo
}

// all is every registered part.
func (r registeredParts) all() []meta.UploadPartInfo {
	if len(r.rest) == 0 {
		return r.parts
	}
	return slices.Concat(r.parts, r.rest)
}

// belowOne reports that p is numbered below 1, as the int radosgw's part
// numbers are.
func belowOne(p *meta.UploadPartInfo) bool { return int32(p.Num) < 1 } //nolint:gosec // part_num is an int

// listAllParts drains listPartsPage in pages of listPartsChunk. A page that
// is truncated holds exactly listPartsChunk parts, so parts[i] is on page
// i / listPartsChunk.
func (s *Store) listAllParts(ctx context.Context, ref mpRef, uploadID string) (registeredParts, error) {
	var reg registeredParts
	for marker, more := 0, true; more; {
		page, err := s.listPartsPage(ctx, ref, uploadID, marker, listPartsChunk, marker == 0)
		if err != nil {
			return registeredParts{}, err
		}
		reg.parts, reg.rest = append(reg.parts, page.parts...), append(reg.rest, page.rest...)
		marker, more = lastPartNumber(page.parts), page.truncated && len(page.parts) > 0
	}
	return reg, nil
}

// partCleanup accumulates what a completion or an abort retires: the index
// entries the closing class call removes, the parts' uploads whose objects go to
// the GC (retired), those of a manifest of their own and the earlier ones, with
// what search finds of them, and the prefixes already handled for each part
// number, processed_prefixes.
type partCleanup struct {
	removeObjs []rgw.ObjKey
	uploads    []partUpload
	earlier    []*earlierUpload
	strays     []rgw.GCObj // objects of theirs that no manifest names (retireHead)
	search     *earlierSearch
	prefixes   map[uint32]map[string]bool
	// tag is, for an abort, that of a completion which stored no head, though it may
	// have given one references on the parts (completionHold.own), or empty.
	tag string
}

// partUpload is an upload of part num by the manifest the part registered with,
// which lays out stripes stripes.
type partUpload struct {
	num      uint32
	manifest meta.Manifest
	stripes  int
}

// seen reports that prefix was handled for part already, marking it handled.
func (c *partCleanup) seen(part uint32, prefix string) bool {
	if c.prefixes == nil {
		c.prefixes = map[uint32]map[string]bool{}
	}
	if c.prefixes[part] == nil {
		c.prefixes[part] = map[string]bool{}
	}
	if c.prefixes[part][prefix] {
		return true
	}
	c.prefixes[part][prefix] = true
	return false
}

// underPrefix is the part manifest m with its objects under prefix.
func underPrefix(m meta.Manifest, prefix string) meta.Manifest {
	m.Prefix = prefix
	m.Rules = maps.Clone(m.Rules)
	for k, r := range m.Rules {
		r.OverridePrefix = ""
		m.Rules[k] = r
	}
	return m
}

// stripesOf is every stripe of the part manifest m under prefix, as GC
// chain entries: the pool as rgw_pool::to_str renders it, the oid and the
// locator, as cleanup_part_history pushes them
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3123-L3130),
// and the index key of its first stripe, the part head. A rule's override
// prefix is dropped, so only prefix's objects are named: radosgw writes
// none on a part, and one would name another upload of the part. An empty
// part has its head alone, which radosgw's walk, over no byte, does not
// reach (docs/ceph-upstream-bugs.md, "radosgw's abort leaves an empty part's
// head and its index entry").
func (s *Store) stripesOf(m meta.Manifest, prefix string) (chain []rgw.GCObj, headKey string, err error) {
	m = underPrefix(m, prefix)
	if !m.ExplicitObjs {
		m.ObjSize = max(m.ObjSize, 1)
	}
	stripes, err := m.Stripes()
	if err != nil {
		return nil, "", fmt.Errorf("%w: walking the part manifest under %s: %w", op.ErrUnknown, prefix, err)
	}
	for i := range stripes {
		st := &stripes[i]
		pool, _ := s.dataPool(st.Placement, st.Obj.Bucket)
		chain = append(chain, rgw.GCObj{Pool: pool.String(), Key: rgw.ObjKey{Name: st.OID()}, Loc: st.Locator()})
	}
	if len(stripes) > 0 {
		headKey = stripes[0].Obj.Key.IndexKeyName()
	}
	return chain, headKey, nil
}

// retirePart adds what a completion retires of part p, which it assembles: its
// earlier uploads, and the head of an empty part. The object's manifest lays
// out no byte of an empty part, so no read, copy or delete of the object by
// rgw-go or a radosgw comes to that head, and nothing frees it later
// (docs/ceph-upstream-bugs.md, "radosgw's abort leaves an empty part's head and
// its index entry").
func (s *Store) retirePart(p meta.UploadPartInfo, c *partCleanup) error {
	if m := p.Manifest; m.ObjSize == 0 && !m.ExplicitObjs && m.Prefix != "" {
		chain, _, err := s.stripesOf(m, m.Prefix)
		if err != nil {
			return err
		}
		c.uploads = append(c.uploads, partUpload{num: p.Num, manifest: m, stripes: len(chain)})
	}
	return s.retireEarlier(p, c)
}

// retireEarlier is cleanup_part_history
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3103-L3148;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_sal_rados.cc#L3947-L3993)
// for one part: each past prefix not yet handled has its part head's
// entry removed from the index, and its stripes go to the GC
// (lookEarlier), where radosgw queues those the part's last upload has. It
// names every entry "<prefix>.<n>" in the multipart namespace, but part 0's
// head is "<prefix>0" in the shadow one (get_implicit_location,
// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_manifest.cc#L209-L258 at v19.2.7
// and v20.2.4), so the entry is taken from the manifest.
func (s *Store) retireEarlier(p meta.UploadPartInfo, c *partCleanup) error {
	var part *resentPart
	for _, pp := range p.PastPrefixes {
		if c.seen(p.Num, pp) {
			continue
		}
		if part == nil {
			last, _, err := s.stripesOf(p.Manifest, pp)
			if err != nil {
				return err
			}
			part = &resentPart{num: p.Num, last: p.Manifest, stripes: uint64(len(last))}
			if c.search == nil {
				c.search = &earlierSearch{}
			}
			c.search.knows(part.num, part.stripes)
		}
		one := p.Manifest
		one.ObjSize = min(one.ObjSize, 1)
		_, headKey, err := s.stripesOf(one, pp)
		if err != nil {
			return err
		}
		if headKey == "" {
			headKey = meta.ObjKey{Name: meta.MultipartPartName(pp, p.Num), NS: meta.NSMultipart}.IndexKeyName()
		}
		if err := s.retireHead(c, &p.Manifest, headKey); err != nil {
			return err
		}
		if !p.Manifest.ExplicitObjs { // whose pieces are the last upload's
			c.earlier = append(c.earlier, c.search.upload(part, pp))
		}
	}
	return nil
}

// retireCurrentPart adds what cleanup_orphaned_parts and abort retire of a
// part's current upload
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3061-L3078,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L3194-L3214):
// every stripe of its manifest, the part head included, as update_gc_chain
// with the meta object as the head walks it, and the part head's index
// entry. A part without a manifest or a prefix, or whose prefix was
// handled, adds nothing.
func (s *Store) retireCurrentPart(p meta.UploadPartInfo, c *partCleanup) error {
	prefix := p.Manifest.Prefix
	if partManifestEmpty(p.Manifest) || prefix == "" || c.seen(p.Num, prefix) {
		return nil
	}
	chain, headKey, err := s.stripesOf(p.Manifest, prefix)
	if err != nil {
		return err
	}
	c.uploads = append(c.uploads, partUpload{num: p.Num, manifest: p.Manifest, stripes: len(chain)})
	if headKey == "" {
		return nil
	}
	return s.retireHead(c, &p.Manifest, headKey)
}

// retireParts adds every upload of each of parts, current and past, to c,
// but those c handled already.
func (s *Store) retireParts(parts []meta.UploadPartInfo, c *partCleanup) error {
	for i := range parts {
		if err := s.retireCurrentPart(parts[i], c); err != nil {
			return err
		}
		if err := s.retireEarlier(parts[i], c); err != nil {
			return err
		}
	}
	return nil
}

// partManifestEmpty is RGWObjManifest::empty
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_obj_manifest.h#L384-L388 at v19.2.6
// and v20.2.4).
func partManifestEmpty(m meta.Manifest) bool {
	if m.ExplicitObjs {
		return len(m.Objs) == 0
	}
	return len(m.Rules) == 0
}

// uploadPrefixes is every prefix the parts of upload uploadID of key were
// written under: the upload's own, and each part's current and past ones.
func uploadPrefixes(key, uploadID string, parts []meta.UploadPartInfo) map[string]bool {
	out := map[string]bool{meta.MultipartPrefix(key, uploadID): true}
	for i := range parts {
		if p := parts[i].Manifest.Prefix; p != "" {
			out[p] = true
		}
		for _, pp := range parts[i].PastPrefixes {
			out[pp] = true
		}
	}
	return out
}

// partPrefix is the prefix name, a stripe of a part numbered from 1, was
// written under: the name up to its last dot, as "<prefix>.<part>" and
// "<prefix>.<part>_<stripe>" name a part's head and stripes, or empty.
func partPrefix(name string) string {
	return name[:max(strings.LastIndexByte(name, '.'), 0)]
}

// manifestPrefixes is every prefix the manifest m names objects under: each
// rule's, or for an explicit manifest each piece's (partPrefix). An object
// completed from an upload names its parts so.
func manifestPrefixes(m *meta.Manifest) map[string]bool {
	out := map[string]bool{}
	if m == nil {
		return out
	}
	if m.ExplicitObjs {
		for ofs := range m.Objs {
			if p := partPrefix(m.Objs[ofs].Loc.Key.Name); p != "" {
				out[p] = true
			}
		}
		return out
	}
	for _, r := range m.Rules {
		out[cmp.Or(r.OverridePrefix, m.Prefix)] = true
	}
	return out
}

// uploadVersion is a stored version of up's key whose manifest names an object
// written under one of prefixes, an earlier completion's of up, or nil when
// none does. Its parts are that version's: an abort must not queue them for
// the GC and a completion must not write a second version over them.
//
// Only a version's own head says what it names. A completion that stops after
// its head write leaves the version's list entry, when it has one, as an
// earlier write of the same instance made it, with that write's ETag and
// mtime, so nothing is taken from an entry but the instance it names. Every
// version is read, partHeadStats at a time: the key's current version, its OLH
// followed, the key's own head, which holds the null version's data, and each
// instance the key's index shard holds a list entry or an instance entry of
// (versionInstances), listed or not. A head that cannot be read or decoded is
// an error, which leaves the parts where they are.
//
// That is a head read for each version, so a caller asks only when a
// completion may have written one (lockMeta's first). A version with neither
// index entry nor the OLH naming it, whose index entries were lost, is not
// found (docs/differences.md, "AbortMultipartUpload leaves a completed
// upload's parts alone").
func (s *Store) uploadVersion(ctx context.Context, up *op.Upload, parts []meta.UploadPartInfo) (*op.ObjectState, error) {
	prefixes := uploadPrefixes(up.Key.Name, up.ID, parts)
	rec, key := up.Bucket, olhHeadKey(up.Key)
	cur, err := s.currentVia(ctx, rec, key, s.uploadHead)
	if err != nil {
		return nil, err
	}
	if cur.Exists && namesUploadObjects(cur.Manifest, prefixes) {
		return cur, nil
	}
	instances, _, err := s.versionInstances(ctx, rec, key, "")
	if err != nil {
		return nil, err
	}
	keys := versionKeys(key, instances)
	named := make([]*op.ObjectState, len(keys))
	if err := s.eachUploadHead(ctx, rec, keys, func(i int, st *op.ObjectState) {
		if st.Exists && namesUploadObjects(st.Manifest, prefixes) {
			named[i] = st
		}
	}); err != nil {
		return nil, err
	}
	for _, st := range named {
		if st != nil {
			return st, nil
		}
	}
	return nil, nil
}

// versionKeys is the key's own head, which holds the null version's data, and
// each named version of instances.
func versionKeys(key meta.ObjKey, instances []string) []meta.ObjKey {
	keys := []meta.ObjKey{key}
	for _, instance := range instances {
		if v := (meta.ObjKey{Name: key.Name, NS: key.NS, Instance: instance}); !isNullVersion(v) {
			keys = append(keys, v)
		}
	}
	return keys
}

// eachUploadHead reads the head of each of keys (uploadHead), partHeadStats at
// a time, and gives it to visit with its place in keys. visit runs on
// goroutines of its own.
func (s *Store) eachUploadHead(ctx context.Context, rec *op.BucketRecord, keys []meta.ObjKey, visit func(int, *op.ObjectState)) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(partHeadStats)
	for i, v := range keys {
		g.Go(func() error {
			st, err := s.uploadHead(gctx, rec, v)
			if err == nil {
				visit(i, st)
			}
			return err
		})
	}
	return g.Wait()
}

// freshUpload is up with its bucket read again, past the metadata cache. The
// caller holds up's lock, so the record names the index that shows every
// completion of up that ended: the one the request began with may name shards a
// reshard has since replaced, which a zone that logs data keeps, and which
// show no version written after it.
func (s *Store) freshUpload(ctx context.Context, up *op.Upload) (*op.Upload, error) {
	rec, err := s.GetBucketInstanceUncached(ctx, up.Bucket.Info.Bucket)
	if err != nil {
		return nil, fmt.Errorf("reading the bucket of upload %s: %w", up.ID, err)
	}
	fresh := *up
	fresh.Bucket = rec
	return &fresh, nil
}

// keyVersions is what a key's stored versions name.
type keyVersions struct {
	// heads are the versions' heads, the current one's first, which may come
	// twice, and a missing one among them.
	heads []*op.ObjectState
	// all reports that no version of the key can come to name anything else.
	all bool
	// headless are the entries of the versions without a head that a write is
	// prepared on, and null is the null version's entry.
	headless []instanceEntry
	null     rgw.DirEntry
}

// prefixes is every prefix the versions name objects under.
func (v keyVersions) prefixes() map[string]bool {
	out := map[string]bool{}
	for _, st := range v.heads {
		maps.Copy(out, manifestPrefixes(st.Manifest))
	}
	return out
}

// naming is a version whose manifest names an object under one of prefixes, or
// nil.
func (v keyVersions) naming(prefixes map[string]bool) *op.ObjectState {
	for _, st := range v.heads {
		if st.Exists && namesUploadObjects(st.Manifest, prefixes) {
			return st
		}
	}
	return nil
}

// readKeyVersions reads the stored versions of up's key, up being freshUpload's.
// They are not all while a write other than tag's is prepared on an entry of
// the key, since its head may be yet to land, over another or not. A completion
// prepares its index op before it writes its head, and the entries are read
// before the heads, so one that prepared is seen by either, unless a listing
// has since dropped the pending op, which it does to one past the shard's tag
// timeout. No listing reads the entry of a named version that was never
// linked, so an op on one without a head, past that timeout, is ended here
// (endDeadWrites). Nor does one read the null version's once the key has
// another version, whose op nothing ends. An indexless bucket shows neither
// its versions nor its writes.
func (s *Store) readKeyVersions(ctx context.Context, up *op.Upload, tag string) (keyVersions, error) {
	v, err := s.scanKeyVersions(ctx, up, tag)
	// Every write is judged before one is ended, as one that stays keeps the
	// parts whatever the others do.
	if err != nil || !v.all || len(v.headless) == 0 {
		return v, err
	}
	v.all, err = s.endDeadWrites(ctx, up.Bucket, olhHeadKey(up.Key), v.headless)
	return v, err
}

// scanKeyVersions is readKeyVersions but for the writes of versions without a
// head, which it gives in headless and all does not count. It does not replay the
// key's OLH log, since a replay trims the link by which a completion's retry
// knows that its version is yet to be shown (showLinked).
func (s *Store) scanKeyVersions(ctx context.Context, up *op.Upload, tag string) (keyVersions, error) {
	rec, key := up.Bucket, olhHeadKey(up.Key)
	blind := s.newOLHIndex(rec, key).x.blind()
	instances, writes, err := s.versionInstances(ctx, rec, key, tag)
	if err != nil {
		return keyVersions{}, err
	}
	var own rgw.DirEntry
	if !blind {
		if own, err = s.getInstanceEntry(ctx, rec, key); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
			return keyVersions{}, op.FromRADOS(fmt.Errorf("reading the index entry of %s: %w", versionName(rec, key), err), op.ScopeObject)
		}
	}
	keys := versionKeys(key, instances)
	heads := make([]*op.ObjectState, len(keys))
	err = s.eachUploadHead(ctx, rec, keys, func(i int, st *op.ObjectState) { heads[i] = st })
	if err != nil {
		return keyVersions{}, err
	}
	cur, err := s.shownHead(ctx, rec, keys, heads)
	if err != nil {
		return keyVersions{}, err
	}
	missing := map[string]bool{} // by named version
	for i, st := range heads {
		if keys[i].Instance != "" {
			missing[keys[i].Instance] = !st.Exists
		}
	}
	v := keyVersions{heads: append([]*op.ObjectState{cur}, heads...), null: own}
	for i := range writes {
		if missing[writes[i].en.Key.Instance] {
			v.headless = append(v.headless, writes[i])
		}
	}
	v.all = !blind && !beingWritten(&own, tag) && len(v.headless) == len(writes)
	return v, nil
}

// shownHead is the head of the version that heads[0], the key's own head, names
// as the current one, or heads[0] itself where it names none. A version
// whose index entries were lost is not among keys, the versions heads are of.
func (s *Store) shownHead(ctx context.Context, rec *op.BucketRecord, keys []meta.ObjKey, heads []*op.ObjectState) (*op.ObjectState, error) {
	instance, ok, err := shownVersion(heads[0])
	if err != nil {
		return nil, err
	}
	shown := meta.ObjKey{Name: keys[0].Name, NS: keys[0].NS, Instance: instance}
	if !ok || isNullVersion(shown) {
		return heads[0], nil
	}
	if i := slices.Index(keys, shown); i >= 0 {
		return heads[i], nil
	}
	return s.uploadHead(ctx, rec, shown)
}

// endDeadWrites reports whether no op pending on writes, the entries of
// versions of key whose heads were found missing after the entries were read,
// can still make a version, and sees to it for those older than the shard's tag
// timeout (indexTagTimeout), which dir_suggest_changes takes for dead: a
// removal writes no head, and a write's op is canceled, in an op that compares
// the entry as it was read.
//
// Age alone does not end a write: its gateway may have stalled between its
// prepare and its head write, a completion past the term of its lock, and go
// on. The cancel does. It removes the entry, which does not exist and has no
// other op pending
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1095-L1110 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1230-L1245 at v20.2.4),
// a writer prepares it once
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L3321-L3327 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L3442-L3448 at v20.2.4),
// and it cannot link its version without it: bucket_link_olh answers a
// radosgw's link ENOENT (removeUnlinkedRecorded), and an rgw-go sends none, as
// complete_op answers its awaited index completion EINVAL (linkVersion). So a
// head that lands afterwards is no version of the key: nothing lists it, no
// OLH names it and no client was told its version id. A link needs the head,
// which was missing once the entry had been read, so none came before the
// compare without changing the entry. The null version has no such end, since
// its head is the key's own object, which a GET reads without a link.
//
// The age is this gateway's clock against the OSD's stamp (indexTagTimeout),
// so a clock that is ahead ends a live write, which fails and loses nothing it
// was told is stored.
//
// An entry that is in any other state, or that changed since it was read,
// answers false, which keeps the parts.
func (s *Store) endDeadWrites(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, writes []instanceEntry) (bool, error) {
	timeout, err := s.indexTagTimeout(ctx, s.newIndexOp(rec, key, ""))
	if err != nil {
		return false, err
	}
	now := s.now()
	isDel := func(p rgw.PendingEntry) bool { return p.Info.Op == uint8(rgw.OpDel) }
	for i := range writes {
		w, dels := &writes[i], 0
		for _, p := range w.en.PendingMap {
			if !now.After(p.Info.Timestamp.Add(timeout)) {
				return false, nil
			}
			if isDel(p) {
				dels++
			}
		}
		if dels != len(w.en.PendingMap) && (dels > 0 || w.en.Exists || w.en.VersionedEpoch != 0) {
			return false, nil
		}
	}
	for i := range writes {
		if slices.ContainsFunc(writes[i].en.PendingMap, isDel) {
			continue
		}
		if ended, eerr := s.endDeadWrite(ctx, rec, key, writes[i]); eerr != nil || !ended {
			return false, eerr
		}
	}
	return true, nil
}

// endDeadWrite cancels the ops pending on w, the entry of a version of key,
// which removes it, and reports whether it did. Each cancel but the last leaves
// an entry of other bytes, which is read again and must hold no op but those w
// held.
func (s *Store) endDeadWrite(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, w instanceEntry) (bool, error) {
	v := meta.ObjKey{Name: key.Name, NS: key.NS, Instance: w.en.Key.Instance}
	left := slices.Clone(w.en.PendingMap)
	for {
		p := left[0]
		slog.WarnContext(ctx, "canceling a write of a version that has no head past the tag timeout",
			slog.String("bucket", rec.Info.Bucket.Name), slog.String("key", v.Name), slog.String("instance", v.Instance),
			slog.String("tag", p.Tag), slog.Time("since", p.Info.Timestamp))
		x := s.newIndexOp(rec, v, p.Tag)
		x.bilogFlags = rgw.BILogFlagVersionedOp
		err := x.completeAsRead(ctx, w.bi, canceling(x.cancellation(), w.en))
		switch {
		case errors.Is(err, errNotRemovable):
			return false, nil
		case err != nil:
			return false, err
		}
		if left = left[1:]; len(left) == 0 {
			return true, nil
		}
		if w.en, w.bi, err = s.getInstanceEntryBI(ctx, rec, v); err != nil {
			return false, op.FromRADOS(fmt.Errorf("reading the index entry of %s: %w", versionName(rec, v), err), op.ScopeObject)
		}
		if w.en.Exists || w.en.VersionedEpoch != 0 || !slices.EqualFunc(w.en.PendingMap, left, func(a, b rgw.PendingEntry) bool { return a.Tag == b.Tag }) {
			return false, nil
		}
	}
}

// beingWritten reports whether an op of a write other than tag's is prepared on
// en. A removal's counts too: it only keeps more.
func beingWritten(en *rgw.DirEntry, tag string) bool {
	return slices.ContainsFunc(en.PendingMap, func(p rgw.PendingEntry) bool { return p.Tag != tag })
}

// instanceEntry is a version's instance entry, decoded and as stored.
type instanceEntry struct {
	en rgw.DirEntry
	bi rgw.BIEntry
}

// versionInstancesPage is the instance entries instanceEntries reads at once,
// the most the class answers. A spec lowers it to read more than one page.
var versionInstancesPage uint32 = 1000

// versionInstances is the instance of every version of key's name its index
// shard holds an entry of: the list entries' in the listing's order, newest
// first, then those only an instance entry names, a version whose link never
// landed or whose unlink did (rgw.BIListInstances). An entry that does not
// decode is the class's error. An indexless bucket has none, and is not read:
// the one Tentacle creates has no shard object. writes are the instance entries
// a write other than tag's is prepared on.
func (s *Store) versionInstances(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey, tag string) (instances []string, writes []instanceEntry, err error) {
	idx := s.newOLHIndex(rec, key)
	if idx.x.blind() {
		return nil, nil, nil
	}
	seen := map[string]bool{}
	add := func(instance string) {
		if !seen[instance] {
			seen[instance] = true
			instances = append(instances, instance)
		}
	}
	if err := idx.listVersions(ctx, func(en rgw.DirEntry) bool {
		add(en.Key.Instance)
		return true
	}); err != nil {
		return nil, nil, err
	}
	if err := idx.instanceEntries(ctx, func(e instanceEntry) {
		add(e.en.Key.Instance)
		if beingWritten(&e.en, tag) {
			writes = append(writes, e)
		}
	}); err != nil {
		return nil, nil, err
	}
	return instances, writes, nil
}

// instanceEntries visits the instance entries of b's name on its shard, a page
// of versionInstancesPage at a time (rgw.BIListInstances), an entry that does
// not decode being the class's error.
func (b *bucketOLHIndex) instanceEntries(ctx context.Context, visit func(instanceEntry)) error {
	name := b.olhKey().Name
	what := versionName(b.x.rec, b.x.obj.Key)
	for after, more := "", true; more; {
		var ret rgw.BIListRet
		err := b.x.readShard(ctx, func(sh indexShard) error {
			rop := radosclient.NewReadOp()
			res := rgw.BIListInstances(rop, name, after, versionInstancesPage, b.x.s.release)
			if _, err := sh.pool.Read(ctx, sh.oid, rop, radosclient.OpFlagNone); err != nil {
				return err
			}
			var err error
			ret, err = res.Result()
			return err
		})
		if err != nil {
			return op.FromRADOS(fmt.Errorf("listing the instance entries of %s: %w", what, err), op.ScopeObject)
		}
		more = ret.IsTruncated && len(ret.Entries) > 0
		for _, e := range ret.Entries {
			if e.Type != rgw.BIIndexInstance {
				return nil
			}
			en, err := decodeDirEntry(e.Data)
			if err != nil {
				return fmt.Errorf("decoding the index entry %q of %s: %w", e.Idx, what, err)
			}
			visit(instanceEntry{en: en, bi: e})
			after = e.Idx
		}
	}
	return nil
}

// isNullVersion reports whether key names its name's null version.
func isNullVersion(key meta.ObjKey) bool {
	return key.Instance == "" || key.Instance == meta.NullInstance
}

// entryMtime is the mtime of the index entry of up's meta object, and
// whether the entry's shard lists one. An indexless bucket has no entry and
// no shard, and is not read.
func (s *Store) entryMtime(ctx context.Context, up *op.Upload, ref mpRef) (time.Time, bool, error) {
	x := s.newIndexOp(up.Bucket, ref.key, "")
	if x.blind() {
		return time.Time{}, false, nil
	}
	x.hashName = up.Key.Name
	name := ref.key.IndexKeyName()
	var (
		en rgw.DirEntry
		ok bool
	)
	err := x.readShard(ctx, func(sh indexShard) error {
		ret, _, err := s.bucketList(ctx, sh.pool, sh.oid, rgw.ListOp{NumEntries: 1, FilterPrefix: name})
		en, ok = ret.Dir.Entries[name]
		return err
	})
	switch {
	case err != nil:
		return time.Time{}, false, fmt.Errorf("reading the index entry of upload %s: %w", up.ID, err)
	case !ok:
		return time.Time{}, false, nil
	}
	return en.Meta.Mtime, true, nil
}

// namesUploadObjects reports that the manifest m names an object written
// under one of prefixes. No other writer uses a prefix of the form
// "<key>.<upload id or 32 random characters>".
func namesUploadObjects(m *meta.Manifest, prefixes map[string]bool) bool {
	for p := range manifestPrefixes(m) {
		if prefixes[p] {
			return true
		}
	}
	return false
}

// namedParts is what stored versions of a key name of an upload: single
// uploads of parts, and prefixes, under which any part may be named.
type namedParts struct {
	heads    map[string]bool // by the part head's name (meta.MultipartPartName)
	prefixes map[string]bool
}

// has reports whether a version names the upload of part under prefix.
func (n *namedParts) has(prefix string, part uint32) bool {
	return n.prefixes[prefix] || n.heads[meta.MultipartPartName(prefix, part)]
}

// add adds what the version of manifest m names. Parts that share a prefix are
// told apart, since a prefix a version names for one part may be that of an
// earlier upload of another. An empty part, which the walk does not come to,
// is not named (retirePart). An explicit manifest, and one that cannot be
// walked, name every part under their prefixes.
func (n *namedParts) add(m *meta.Manifest) {
	if m == nil {
		return
	}
	heads, err := walkedParts(m)
	if err != nil || m.ExplicitObjs {
		n.addPrefixes(manifestPrefixes(m))
		return
	}
	if n.heads == nil {
		n.heads = map[string]bool{}
	}
	maps.Copy(n.heads, heads)
}

// walkedParts is the parts m lays out bytes of, by their heads' names.
func walkedParts(m *meta.Manifest) (map[string]bool, error) {
	heads := map[string]bool{}
	w, err := m.WalkParts()
	for err == nil && !w.Done() {
		n, _, first := w.Part()
		if prefix := partPrefix(first.Key.Name); prefix != "" {
			heads[meta.MultipartPartName(prefix, uint32(n))] = true //nolint:gosec // part_num is an int
		}
		_, err = w.Skip()
	}
	return heads, err
}

// addPrefixes adds every part under each of prefixes.
func (n *namedParts) addPrefixes(prefixes map[string]bool) {
	if n.prefixes == nil {
		n.prefixes = map[string]bool{}
	}
	maps.Copy(n.prefixes, prefixes)
}

// retainedCleanup is what finishing or aborting an upload whose object head
// already stands retires: of each part's current and earlier uploads, one a
// version names keeps its objects and loses only its index entry; any other
// goes to the GC with its entry, as an orphan or a part's history does. A part
// numbered below 1 is retired under any prefix: no head names one
// (registeredParts), and its number is in the name of every object of it.
// search is what an earlier round found.
func (s *Store) retainedCleanup(ctx context.Context, uploadID string, parts []meta.UploadPartInfo, named namedParts, search *earlierSearch) (partCleanup, error) {
	c := partCleanup{search: search}
	for i := range parts {
		p := &parts[i]
		for _, prefix := range append([]string{p.Manifest.Prefix}, p.PastPrefixes...) {
			if prefix != "" && named.has(prefix, p.Num) && !belowOne(p) && !c.seen(p.Num, prefix) {
				key := meta.ObjKey{Name: meta.MultipartPartName(prefix, p.Num), NS: meta.NSMultipart}
				if err := s.retireHead(&c, &p.Manifest, key.IndexKeyName()); err != nil {
					return partCleanup{}, err
				}
			}
		}
		if err := s.retireCurrentPart(*p, &c); err != nil {
			return partCleanup{}, err
		}
		if err := s.retireEarlier(*p, &c); err != nil {
			return partCleanup{}, err
		}
	}
	s.lookEarlier(ctx, uploadID, &c)
	return c, nil
}

// standingCleanup is what an upload with a stored version head retires, tag
// being the write tag of the completion that wrote it: retainedCleanup of
// every part, by the parts every stored version of the key names. head is
// not always the only one: a radosgw knows no completion record, so it
// completes again, with the parts sent since, an upload whose meta object
// outlived rgw-go's completion. The versions are read only when a part has an
// upload head does not name, and where they do not tell all a version may name
// (readKeyVersions), every part keeps its objects: a leak is recoverable
// and an object's data is not. settled says that no write underway may name one,
// as besideStored found. The parts' entries go either way, since no
// later request can retire them once the meta object is gone, and an entry no
// listing shows keeps the bucket from being deleted (checkIndexCount).
//
// up is freshUpload's. The caller holds the upload's lock, which every
// completion takes, and frees what is retired only once the meta object is gone
// by an op that asserts that hold, so no completion starts between this read and
// that. One whose own hold lapsed before it prepared its index op, or
// whose pending op a listing has since dropped, is not seen
// (docs/differences.md, "AbortMultipartUpload leaves a completed upload's
// parts alone").
func (s *Store) standingCleanup(ctx context.Context, up *op.Upload, ref mpRef, head *op.ObjectState, tag []byte, settled bool, search *earlierSearch) (partCleanup, error) {
	reg, err := s.listAllParts(ctx, ref, up.ID)
	if err != nil {
		return partCleanup{}, err
	}
	parts := reg.all()
	var named namedParts
	named.add(head.Manifest)
	if hasUnnamed(parts, named) {
		versions, err := s.readKeyVersions(ctx, up, strings.TrimSuffix(string(tag), "\x00"))
		if err != nil {
			return partCleanup{}, err
		}
		for _, st := range versions.heads {
			named.add(st.Manifest)
		}
		if !versions.all && !settled {
			slog.WarnContext(ctx, "keeping the parts of a completed upload that a write underway may name", slog.String("upload", up.ID))
			named.addPrefixes(uploadPrefixes(up.Key.Name, up.ID, parts))
		}
	}
	return s.retainedCleanup(ctx, up.ID, parts, named, search)
}

// landed reports whether the removal of hold's meta object that failed with err
// was carried out all the same: the meta object is gone, while nobody else could
// have taken its lock.
func (s *Store) landed(ctx context.Context, rec *op.BucketRecord, hold *completionHold, err error) bool {
	if errors.Is(err, radosclient.ErrNotFound) || errors.Is(err, radosclient.ErrCanceled) || errno(err) == syscall.EBUSY {
		return false
	}
	_, err = s.readMeta(ctx, rec, hold.ref)
	return errors.Is(err, radosclient.ErrNotFound) && hold.left() > 0
}

// hasUnnamed reports whether a part a version can name, one numbered from 1,
// has an upload not in named.
func hasUnnamed(parts []meta.UploadPartInfo, named namedParts) bool {
	return slices.ContainsFunc(parts, func(p meta.UploadPartInfo) bool {
		return !belowOne(&p) && slices.ContainsFunc(append([]string{p.Manifest.Prefix}, p.PastPrefixes...), func(prefix string) bool {
			return prefix != "" && !named.has(prefix, p.Num)
		})
	})
}

// retireStanding ends an upload an earlier completion completed as head, for
// the completion under hold that found it: the meta object's removal with the
// parts' entries, and then the objects standingCleanup frees to the GC. Unlike
// retireUpload it frees them last, and the removal asserts the hold, so that a
// completion that takes the lock over finds either no upload or every part in
// place. An ECANCELED, a part registered meanwhile, starts again. A removal that
// fails, or is refused as the hold lapsed, is logged, as retireUpload logs it, and
// leaves the upload to a later request: head has references of its own
// (besideStored, keepNull), so its data stays whoever completes the upload again.
// Beside the null version that is an error all the same, since a radosgw that does
// replaces it, over the parts' first reference, which may be spent. sole is
// besideStored's, for the removal to drop the parts' first one. released reports
// that the lock went with the meta object.
func (s *Store) retireStanding(ctx context.Context, up *op.Upload, hold *completionHold, ms *metaState, head *op.ObjectState, tag []byte, sole bool) (released bool, err error) {
	if up, err = s.freshUpload(ctx, up); err != nil {
		return false, err
	}
	ref, search := hold.ref, earlierSearch{until: hold.searchUntil()}
	for attempt := 1; ; attempt++ {
		cleanup, err := s.standingCleanup(ctx, up, ref, head, tag, !indexless(up.Bucket), &search)
		if err != nil {
			return false, err
		}
		err = s.deleteMeta(ctx, metaDelete{
			rec: up.Bucket, key: up.Key, ref: ref, version: ms.version, mtime: ms.mtime,
			removeObjs: cleanup.removeObjs, accounted: ms.size, abort: true, cookie: hold.cookie,
		})
		if err == nil {
			s.queueRetired(ctx, up, &cleanup, uploadGone)
		}
		if sole && (err == nil || s.landed(ctx, up.Bucket, hold, err)) {
			s.dropFirstRef(ctx, up, head.Manifest)
		}
		logUnanswered(ctx, up, &cleanup, err)
		if errors.Is(err, radosclient.ErrCanceled) && attempt < maxMetaDeleteRetries {
			if ms, err = s.readMeta(ctx, up.Bucket, ref); err == nil {
				continue
			}
		}
		if err != nil && !errors.Is(err, radosclient.ErrNotFound) {
			slog.ErrorContext(ctx, "failed to remove the multipart meta object", slog.String("oid", ref.oid), slog.Any("error", err))
			if isNullVersion(head.Key) {
				return false, fmt.Errorf("%w: finishing upload %s: %w", op.ErrCompletionInProgress, up.ID, errNotEnded)
			}
			return false, nil
		}
		return true, nil
	}
}

// metaDelete is one removal of an upload's meta object, as
// RGWRados::Object::Delete::delete_obj makes it for the multipart callers.
type metaDelete struct {
	rec *op.BucketRecord
	// key is the upload's key, whose shard holds the meta object's entry.
	key     meta.ObjKey
	ref     mpRef
	version version.ObjVersion // as read; 0 sends no check
	mtime   time.Time          // the meta object's, for complete_del
	// removeObjs are the entries the completion or cancel retires with the
	// meta object's.
	removeObjs []rgw.ObjKey
	// accounted is what the quota cache drops with the object: the meta
	// object's own size for a completion, the parts' total for an abort.
	accounted uint64
	// abort makes the removal an abort's, that of a completion that found the
	// upload completed (retireStanding), or that of one that stored a version or
	// frees parts sent since it listed them (retireUpload), which must leave the upload whole
	// whenever it does not remove it: the op first asserts the
	// RGWCompleteMultipart lock this client holds under cookie, so the OSD
	// fails it with EBUSY, however late it runs, once that hold lapsed or
	// was broken, whoever holds the lock since: a cls_lock locker is the
	// request's entity and its cookie
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock.cc#L174-L178
	// and
	// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/lock/cls_lock.cc#L507-L519 at
	// v19.2.6 and v20.2.4), so a completion of this gateway, the same
	// entity under a cookie of its own, does not pass for an abort's hold
	// under the abort's; a cancel retires none of removeObjs, where
	// delete_obj's cancel retires them
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5969)
	// from an upload that stands; and a meta object already gone comes back
	// as radosclient.ErrNotFound without the quota cache change, as
	// delete_obj returns -ENOENT before it
	// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5979-L5984).
	abort bool
	// cookie is the lock cookie the assertion names.
	cookie string
	// deadline bounds the wait for the removal's reply; zero waits as long as
	// the op takes. A removal past it is answered as one that timed out.
	deadline time.Duration
}

// deleteMeta is Delete::delete_obj on the meta object
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5757-L5987;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6445-L6739)
// as delete_object(FLAG_PREVENT_VERSIONING) reaches it, so without a bucket
// index log entry
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_sal_rados.cc#L2924-L2945):
// the index prepare DEL under a random tag on the shard of the upload's key,
// obj_remove keeping the olh attrs, cls_version_check EQ when a version was
// read (RGWObjVersionTracker::version_for_check,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_common.h#L950-L955 at v19.2.6),
// under pool_full_try. A removal that worked, or found no object, completes
// the DEL with d.removeObjs and drops one object and d.accounted bytes from
// the quota cache; ETIMEDOUT leaves the pending entry for a listing to
// reconcile and answers ErrRequestTimedOut, as does a reply not in by
// d.deadline; anything else cancels with d.removeObjs, as radosgw does
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5969),
// or without them for an abort (metaDelete.abort). ECANCELED, a part
// registered since the version was read, comes back as radosclient.ErrCanceled
// for the caller's retry.
func (s *Store) deleteMeta(ctx context.Context, d metaDelete) error {
	ctx = context.WithoutCancel(ctx)
	x := s.newIndexOp(d.rec, d.ref.key, "")
	x.hashName = d.key.Name
	x.noLog = true
	x.removeObjs = d.removeObjs
	if err := x.prepare(ctx, rgw.OpDel); err != nil {
		return op.FromRADOS(err, op.ScopeUpload)
	}
	w := radosclient.NewWriteOp()
	if d.abort {
		// First: past obj_remove the op's object has no lock to assert.
		lock.AssertLocked(w, completeLockName, lock.TypeExclusive, d.cookie, "", s.release)
	}
	rgw.ObjRemove(w, []string{meta.AttrOLHPrefix}, s.release)
	if d.version.Ver != 0 {
		version.Check(w, d.version, version.CondEQ, s.release)
	}
	wctx := ctx
	if d.deadline > 0 {
		var cancel context.CancelFunc
		wctx, cancel = context.WithTimeout(ctx, d.deadline)
		defer cancel()
	}
	epoch, err := d.ref.pool.Write(wctx, d.ref.oid, w, radosclient.OpFlagFullTry)
	switch {
	case errors.Is(err, radosclient.ErrTimedOut), errors.Is(err, context.DeadlineExceeded):
		return op.FromRADOS(err, op.ScopeUpload)
	case err == nil || errors.Is(err, radosclient.ErrNotFound):
		x.completeDel(rgw.EntryVer{Pool: d.ref.pool.ID(), Epoch: epoch}, d.mtime)
		if err != nil && d.abort {
			return err
		}
		if aerr := s.AdjustStats(ctx, d.rec, d.rec.Info.Owner, -1, 0, int64(d.accounted)); aerr != nil { //nolint:gosec // object sizes are far below 2^63
			slog.WarnContext(ctx, "quota cache adjustment failed", slog.String("bucket", d.rec.Info.Bucket.Name), slog.Any("error", aerr))
		}
		return nil
	default:
		if d.abort {
			x.removeObjs = nil
		}
		x.cancel()
		if errors.Is(err, radosclient.ErrCanceled) {
			return err
		}
		return op.FromRADOS(err, op.ScopeUpload)
	}
}
