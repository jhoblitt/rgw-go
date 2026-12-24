package cephstate

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported
	. "github.com/onsi/gomega"    //nolint:revive // Gomega's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// The readers of a bucket index shard fail the spec when there is no such
// shard: a bucket has all its shards for as long as it lives, so the name is
// wrong, or the spec wants Object to say that the shard is gone.

// Entry decodes the bucket index entry the shard keeps under key, reporting
// false when there is none.
func (c *Cluster) Entry(pool, ns, oid, key string) (rgwcls.DirEntry, bool) {
	GinkgoHelper()
	return omapValue(c, pool, ns, oid, key, rgwcls.DecodeDirEntry)
}

// InstanceEntry decodes the instance entry the shard keeps for key: for an
// empty instance the null version's data entry, never its delete marker's. It
// reports false when there is none.
func (c *Cluster) InstanceEntry(pool, ns, oid string, key rgwcls.ObjKey) (rgwcls.DirEntry, bool) {
	GinkgoHelper()
	return c.Entry(pool, ns, oid, rgwcls.InstanceIndexKey(key, false))
}

// OLHEntry decodes the OLH entry the shard keeps for name, reporting false
// when there is none.
func (c *Cluster) OLHEntry(pool, ns, oid, name string) (rgwcls.OLHEntry, bool) {
	GinkgoHelper()
	return omapValue(c, pool, ns, oid, rgwcls.OLHDataKey(name), rgwcls.DecodeOLHEntry)
}

// ListEntries decodes the list entries the shard keeps for name's versions,
// those after its plain key, in key order, which for epochs below 2^32 is
// newest first.
func (c *Cluster) ListEntries(pool, ns, oid, name string) []rgwcls.DirEntry {
	GinkgoHelper()
	o := c.shard(pool, ns, oid)
	var out []rgwcls.DirEntry
	for _, k := range slices.Sorted(maps.Keys(o.Omap)) {
		if strings.HasPrefix(k, name+"\x00") {
			out = append(out, decode(oid+" at "+k, o.Omap[k], rgwcls.DecodeDirEntry))
		}
	}
	return out
}

// PendingEntries returns the shard's entries that an operation has prepared and
// not completed. A gateway completes a write's entry after it has answered the
// write, and one that died never does.
func (c *Cluster) PendingEntries(pool, ns, oid string) []rgwcls.DirEntry {
	GinkgoHelper()
	o := c.shard(pool, ns, oid)
	var pending []rgwcls.DirEntry
	for _, k := range slices.Sorted(maps.Keys(o.Omap)) {
		if strings.HasPrefix(k, "\x80") && !strings.HasPrefix(k, rgwcls.SpecialIndexStart) {
			continue // an OLH entry, or the index log's
		}
		if en := decode(oid+" at "+k, o.Omap[k], rgwcls.DecodeDirEntry); len(en.PendingMap) > 0 {
			pending = append(pending, en)
		}
	}
	return pending
}

func (c *Cluster) shard(pool, ns, oid string) *Object {
	GinkgoHelper()
	o := c.load(pool, ns, oid)
	Expect(o).NotTo(BeNil(), noShard, oid)
	return o
}

const noShard = "there is no index shard %s"

func omapValue[T any](c *Cluster, pool, ns, oid, key string, dec func(*denc.Decoder) T) (v T, found bool) {
	GinkgoHelper()
	op := radosclient.NewReadOp()
	res := op.OmapGetValsByKeys([]string{key})
	Expect(c.read(pool, ns, oid, op)).To(BeTrue(), noShard, oid)
	b, ok := res.Values[key]
	if !ok {
		return v, false
	}
	return decode(oid+" at "+key, b, dec), true
}

func decode[T any](what string, b []byte, dec func(*denc.Decoder) T) T {
	GinkgoHelper()
	d := denc.NewDecoder(b)
	v := dec(d)
	Expect(d.Err()).NotTo(HaveOccurred(), "decoding %q", what)
	return v
}

// read runs op on the object, reporting false when it does not exist.
func (c *Cluster) read(pool, ns, oid string, op *radosclient.ReadOp) bool {
	GinkgoHelper()
	ctx, cancel := c.context()
	defer cancel()
	_, err := c.direct(pool, ns).Read(ctx, oid, op, radosclient.OpFlagNone)
	if errors.Is(err, radosclient.ErrNotFound) {
		return false
	}
	Expect(err).NotTo(HaveOccurred(), "reading %s", oid)
	return true
}

// Header returns the shard's header as the class reads it, the zero one when
// it has none.
func (c *Cluster) Header(pool, ns, oid string) rgwcls.DirHeader {
	GinkgoHelper()
	op := radosclient.NewReadOp()
	res := rgwcls.GetDirHeader(op, c.Release())
	Expect(c.read(pool, ns, oid, op)).To(BeTrue(), noShard, oid)
	ret, err := res.Result()
	Expect(err).NotTo(HaveOccurred(), "the header of %s", oid)
	return ret.Dir.Header
}

// The class's calls that radosgw's reshard fills a new shard with.
const (
	methodBIPut       = "bi_put"
	methodUpdateStats = "bucket_update_stats"
)

// Encoder is what an index entry, or any other type radosgw stores, encodes
// itself with.
type Encoder interface {
	Encode(e *denc.Encoder, r denc.Release)
}

func encode(v Encoder, r denc.Release) []byte {
	e := denc.NewEncoder()
	v.Encode(e, r)
	return e.Bytes()
}

// PutShard stores an index shard with the header h and no entries, in place of
// any there is. The class writes the header and counts its version, so h.Ver
// is 0 for the count it comes to or a number above that, and a spec that names
// a master version or a marker, which come with a shard's log, fails.
func (c *Cluster) PutShard(pool, ns, oid string, h rgwcls.DirHeader) {
	GinkgoHelper()
	c.putShard(pool, ns, oid, h, &Object{})
}

// PutHeader gives the index shard the header h, as PutShard does, and keeps
// its entries. The shard must exist.
func (c *Cluster) PutHeader(pool, ns, oid string, h rgwcls.DirHeader) {
	GinkgoHelper()
	c.putShard(pool, ns, oid, h, c.shard(pool, ns, oid))
}

// CopyShard stores the index shard from again as the shard to, in place of any
// there is, as a reshard does: its attributes, its entries, and what its
// header says of them. The new shard counts its header's version afresh.
func (c *Cluster) CopyShard(pool, ns, from, to string) {
	GinkgoHelper()
	o := c.load(pool, ns, from)
	Expect(o).NotTo(BeNil(), "there is no shard %s to copy", from)
	h := c.Header(pool, ns, from)
	c.putShard(pool, ns, to, rgwcls.DirHeader{Stats: h.Stats, TagTimeout: h.TagTimeout, NewInstance: h.NewInstance}, o)
}

// putShard takes an operation for each call that writes the header, since a
// class reads the object as it was before the operation it is called in.
func (c *Cluster) putShard(pool, ns, oid string, h rgwcls.DirHeader, with *Object) {
	GinkgoHelper()
	Expect(h).To(Equal(rgwcls.DirHeader{Ver: h.Ver, Stats: h.Stats, TagTimeout: h.TagTimeout, NewInstance: h.NewInstance}),
		"the class sets the rest of a header itself")
	c.remove(pool, ns, oid)
	c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
		w.Create(true)
		rgwcls.BucketInitIndex(w)
		for k, v := range with.Xattrs {
			w.SetXattr(k, v)
		}
		for _, k := range slices.Sorted(maps.Keys(with.Omap)) {
			putEntry(w, k, with.Omap[k], r)
		}
	})
	c.setStats(pool, ns, oid, h.Stats)
	if h.TagTimeout != 0 {
		c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) { rgwcls.BucketSetTagTimeout(w, h.TagTimeout, r) })
	}
	if h.NewInstance.ReshardStatus != 0 {
		c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) { rgwcls.SetBucketResharding(w, h.NewInstance, r) })
	}
	if h.Ver == 0 {
		return
	}
	ver := c.Header(pool, ns, oid).Ver
	Expect(h.Ver).To(BeNumerically(">=", ver), "the class has counted more versions than that by the time the shard is as the spec wants it")
	for ; ver < h.Ver; ver++ {
		c.setStats(pool, ns, oid, h.Stats)
	}
}

// setStats calls bucket_update_stats, whose input is
// rgw_cls_bucket_update_stats_op, ENCODE_START(1, 1)
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_ops.h#L492-L504 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_ops.h#L490-L502 at v20.2.4).
func (c *Cluster) setStats(pool, ns, oid string, stats map[uint8]rgwcls.CategoryStats) {
	GinkgoHelper()
	c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
		e := denc.NewEncoder()
		f := e.BeginStruct(1, 1)
		const absolute = true
		e.Bool(absolute)
		denc.EncodeMap(e, stats, (*denc.Encoder).U8, func(e *denc.Encoder, s rgwcls.CategoryStats) { s.Encode(e, r) })
		e.EndStruct(f)
		w.Exec(rgwcls.Class, methodUpdateStats, e.Bytes())
	})
}

// PutEntry stores an entry of a bucket index shard under key, in place of any
// there is, through the class, as a reshard does. The shard must exist. Its
// header is as it was: the entry is not in its statistics.
func (c *Cluster) PutEntry(pool, ns, oid, key string, en Encoder) {
	GinkgoHelper()
	c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
		w.AssertExists()
		putEntry(w, key, encode(en, r), r)
	})
}

// putEntry adds bi_put, whose input is rgw_cls_bi_put_op, ENCODE_START(1, 1)
// around the entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_ops.h#L730-L739 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw_ops.h#L732-L741 at v20.2.4).
func putEntry(w *radosclient.WriteOp, key string, data []byte, r denc.Release) {
	typ := rgwcls.BIIndexPlain
	if t, _, _, ok := rgwcls.ParseSpecialIndexKey(key); ok {
		typ = t
	}
	e := denc.NewEncoder()
	f := e.BeginStruct(1, 1)
	rgwcls.BIEntry{Type: typ, Idx: key, Data: data}.Encode(e, r)
	e.EndStruct(f)
	w.Exec(rgwcls.Class, methodBIPut, e.Bytes())
}

// RemoveEntry removes what the shard keeps under key, which must be there. The
// class has no call that removes an entry and nothing else, so a shard without
// it, and with a header that still counts it, is a damaged one.
func (c *Cluster) RemoveEntry(pool, ns, oid, key string) {
	GinkgoHelper()
	Expect(c.shard(pool, ns, oid).Omap).To(HaveKey(key), "there is no such entry to remove from %s", oid)
	c.Apply(pool, ns, oid, func(w *radosclient.WriteOp, _ denc.Release) {
		w.AssertExists()
		w.OmapRmKeys([]string{key})
	})
}

// GCEntries returns the entries of a garbage collection shard's queue, oldest
// first.
func (c *Cluster) GCEntries(pool, ns, oid string) []rgwcls.GCObjInfo {
	GinkgoHelper()
	st := radosclient.NewReadOp()
	size := st.Stat()
	if !c.read(pool, ns, oid, st) || size.Size == 0 {
		return nil
	}
	var out []rgwcls.GCObjInfo
	for marker := ""; ; {
		op := radosclient.NewReadOp()
		res := gc.QueueList(op, marker, omapPerRead, false, c.Release())
		if !c.read(pool, ns, oid, op) {
			return nil
		}
		ret, err := res.Result()
		Expect(err).NotTo(HaveOccurred(), "the queue of %s", oid)
		out = append(out, ret.Entries...)
		if !ret.Truncated {
			return out
		}
		marker = ret.NextMarker
	}
}

// Locks returns the holders of the object's lock name that have not expired.
func (c *Cluster) Locks(pool, ns, oid, name string) []radosclient.Locker {
	GinkgoHelper()
	ctx, cancel := c.context()
	defer cancel()
	held, err := c.direct(pool, ns).ListLockers(ctx, oid, name)
	if errors.Is(err, radosclient.ErrNotFound) {
		return nil
	}
	Expect(err).NotTo(HaveOccurred(), "the lock %s of %s", name, oid)
	return held
}

// UsageEntries decodes the usage records the object keeps, each once though
// the class files each under two keys, by hour, then user, then bucket.
func (c *Cluster) UsageEntries(pool, ns, oid string) []rgwcls.UsageLogEntry {
	GinkgoHelper()
	o := c.load(pool, ns, oid)
	if o == nil {
		return nil
	}
	var out []rgwcls.UsageLogEntry
	for _, key := range slices.Sorted(maps.Keys(o.Omap)) {
		en := decode(oid+" at "+key, o.Omap[key], rgwcls.DecodeUsageLogEntry)
		if key == usageKeyByTime(en) {
			out = append(out, en)
		}
	}
	return out
}

// usageKeyByTime is usage_record_name_by_time
// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L3536-L3541 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L3938-L3943 at v20.2.4).
// The class files a record under its payer, or its owner when it has none.
func usageKeyByTime(en rgwcls.UsageLogEntry) string {
	user := en.Payer
	if meta.ParseUserID(user).ID == "" {
		user = en.Owner
	}
	return fmt.Sprintf("%011d_%s_%s", en.Epoch, user, en.Bucket)
}
