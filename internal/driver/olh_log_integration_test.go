//go:build integration

package driver_test

import (
	"context"
	"maps"
	"slices"
	"strconv"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// olhLog is the bucket index of one key, for a spec of what a replay does with
// a log of its choice. The class's own link and unlink write the log (past,
// logs), or, where none of its calls leaves such a one, the spec does
// (damage). The store then reads and changes it with its own index operations,
// and asked says what it sent.
type olhLog struct {
	c     *site
	s     *driver.Store
	rec   *op.BucketRecord
	key   meta.ObjKey
	shard string
	tag   string // the OLH tag the writers link and unlink under
	sent  *cephtap.Log
	nulls int // the writes of the null version
	aside int // the operations of sent that are another writer's, see meanwhile
	mine  []cephtap.Op
}

func newOLHLog(c *site, s *driver.Store, rec *op.BucketRecord, name string) *olhLog {
	GinkgoHelper()
	l := &olhLog{c: c, s: s, rec: rec, key: meta.ObjKey{Name: name}, shard: indexShardOID(rec, name), tag: olhTag}
	seedRecordInstance(c, rec)
	c.PutShard(rookIndexPool, "", l.shard, rgwcls.DirHeader{})
	l.sent = c.Record(cephtap.Is(cephtap.KindRead, cephtap.KindWrite))
	return l
}

// index is the index a request of s's works through.
func (l *olhLog) index(s *driver.Store) *driver.OLHIndex { return s.NewOLHIndexForTest(l.rec, l.key) }

func (l *olhLog) version(instance string) meta.ObjKey {
	return meta.ObjKey{Name: l.key.Name, Instance: instance}
}

// olhStep is a writer's link or unlink of a version, under its op tag.
type olhStep struct {
	instance, tag  string
	marker, unlink bool
	write          bool // the link's version is written anew, though it is stored
	epoch          uint64
}

func links(instance, tag string) olhStep { return olhStep{instance: instance, tag: tag} }

// puts is a write of the version and its link.
func puts(instance, tag string) olhStep { return olhStep{instance: instance, tag: tag, write: true} }

func marks(instance, tag string) olhStep { return olhStep{instance: instance, tag: tag, marker: true} }

func unlinks(instance, tag string) olhStep {
	return olhStep{instance: instance, tag: tag, unlink: true}
}

// at is the step naming its epoch, where any other takes the next. In past it
// stands for a history of that length. A transition's link names its version's
// own epoch, the OLH entry's only where the entry names that version too
// (transitionEpoch). Another version's step at the epoch the OLH entry already has comes
// from a radosgw alone, from its sync or a system request that gives an epoch
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.h#L2125-L2136 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.h#L2288-L2299 at v20.2.4),
// neither of them in rgw-go's scope. A spec with such a step says so.
func (st olhStep) at(epoch uint64) olhStep {
	st.epoch = epoch
	return st
}

// run sends the class's call for each step. A link of a version of data that
// is not stored writes it first.
func (l *olhLog) run(ctx context.Context, steps ...olhStep) {
	GinkgoHelper()
	idx := l.index(l.s)
	head := &op.ObjectState{Bucket: l.rec, Key: l.key, Exists: true, Attrs: map[string][]byte{meta.AttrOLHIDTag: []byte(l.tag)}}
	for _, st := range steps {
		key := l.version(st.instance)
		switch {
		case st.unlink:
			Expect(idx.UnlinkInstance(ctx, head, key, st.tag, st.epoch, st.instance == "")).To(Succeed(), "unlinking %q", st.instance)
		default:
			if !st.marker && (st.write || !l.stored(st.instance)) {
				l.data(st.instance)
				l.record(ctx, st.instance)
			}
			Expect(idx.LinkOLH(ctx, head, key, st.tag, driver.OLHLinkFields{DeleteMarker: st.marker, Epoch: st.epoch})).To(Succeed(), "linking %q", st.instance)
		}
	}
}

// past runs the steps that a replay has applied, and trims their log.
func (l *olhLog) past(ctx context.Context, steps ...olhStep) {
	GinkgoHelper()
	l.run(ctx, steps...)
	e, ok := l.entry()
	Expect(ok).To(BeTrue(), "the key's OLH entry is there")
	head := &op.ObjectState{Bucket: l.rec, Key: l.key, Exists: true, Attrs: map[string][]byte{meta.AttrOLHIDTag: []byte(l.tag)}}
	Expect(l.index(l.s).TrimLog(ctx, head, e.Epoch)).To(Succeed())
}

// logs runs the steps, which must leave the pending log want.
func (l *olhLog) logs(ctx context.Context, want map[uint64][]rgwcls.OLHLogEntry, steps ...olhStep) {
	GinkgoHelper()
	l.run(ctx, steps...)
	for epoch, entries := range want {
		for i := range entries {
			entries[i].Epoch = epoch
		}
	}
	Expect(l.log()).To(Equal(want), "what the class logged")
}

// damage puts log in the place of the pending log: one no writer leaves.
func (l *olhLog) damage(log map[uint64][]rgwcls.OLHLogEntry) {
	GinkgoHelper()
	e, ok := l.entry()
	Expect(ok).To(BeTrue(), "the key's OLH entry is there")
	e.PendingLog, e.Epoch = log, slices.Max(slices.Collect(maps.Keys(log)))
	l.c.PutEntry(rookIndexPool, "", l.shard, rgwcls.OLHDataKey(l.key.IndexKeyName()), e)
}

func (l *olhLog) entry() (rgwcls.OLHEntry, bool) {
	GinkgoHelper()
	return l.c.OLHEntry(rookIndexPool, "", l.shard, l.key.IndexKeyName())
}

// log is the pending log as stored; the key must have an OLH entry.
func (l *olhLog) log() map[uint64][]rgwcls.OLHLogEntry {
	GinkgoHelper()
	e, ok := l.entry()
	Expect(ok).To(BeTrue(), "the key's OLH entry is there")
	return e.PendingLog
}

// data stores a version's data, on the OLH head for the null version.
func (l *olhLog) data(instance string) {
	GinkgoHelper()
	if instance == "" {
		l.c.Edit(testDataPool, "", olhHeadOID(l.key), func(o *cephstate.Object) {
			l.nulls++
			n := strconv.Itoa(l.nulls)
			o.Data, o.Xattrs[meta.AttrETag] = []byte("data-"+n), []byte("etag-"+n)
		})
		return
	}
	key := l.version(instance)
	l.c.Store(testDataPool, "", instanceHeadOID(key), &cephstate.Object{
		Data:   []byte("data-" + instance),
		Xattrs: map[string][]byte{meta.AttrIDTag: []byte(versionWriteTag(key)), meta.AttrETag: []byte("etag-" + instance)},
	})
}

// record gives a version the index entry its write leaves before its link.
func (l *olhLog) record(ctx context.Context, instance string) {
	GinkgoHelper()
	x := l.s.NewIndexOpForTest(l.rec, l.version(instance), "write-"+instance)
	Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
	Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: l.c.PoolID(testDataPool), Epoch: 1}, versionMeta(l.version(instance)))).To(Succeed())
}

// change changes the head of a named version, which is stored.
func (l *olhLog) change(instance, attr string, value []byte) {
	GinkgoHelper()
	l.c.Edit(testDataPool, "", l.oid(instance), func(o *cephstate.Object) { o.Xattrs[attr] = value })
}

// lock puts a legal hold on the version.
func (l *olhLog) lock(instance string) {
	GinkgoHelper()
	l.change(instance, meta.AttrObjectLegalHold, objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"}))
}

// oid is the object that holds the version, the OLH head for the null one.
func (l *olhLog) oid(instance string) string {
	if instance == "" {
		return olhHeadOID(l.key)
	}
	return instanceHeadOID(l.version(instance))
}

// stored reports whether the version's data is there.
func (l *olhLog) stored(instance string) bool {
	GinkgoHelper()
	o := l.c.Object(testDataPool, "", l.oid(instance))
	return o != nil && len(o.Data) > 0
}

// read is the pending log as s reads it for head. asked starts again from here.
func (l *olhLog) read(ctx context.Context, s *driver.Store, head *op.ObjectState) map[uint64][]rgwcls.OLHLogEntry {
	GinkgoHelper()
	ret, err := l.index(s).ReadLog(ctx, head, 0)
	Expect(err).NotTo(HaveOccurred(), "reading the log")
	Expect(ret.IsTruncated).To(BeFalse(), "one page of the log")
	l.reset()
	return ret.Log
}

func (l *olhLog) reset() {
	l.sent.Clear()
	l.mine, l.aside = nil, 0
}

// meanwhile runs fn, another writer's requests, which asked leaves out.
func (l *olhLog) meanwhile(fn func()) {
	l.take()
	fn()
	l.aside = len(l.sent.Ops())
}

// take adds to mine what was sent since the last meanwhile.
func (l *olhLog) take() {
	ops := l.sent.Ops()
	l.mine = append(l.mine, ops[l.aside:]...)
	l.aside = len(ops)
}

// olhCall is one thing a replay asked of the index, told from its requests by
// where they go and what they do.
type olhCall struct {
	Method string      // olhIndex's
	Key    meta.ObjKey // removeInstance's version, or the key trimLog, clear and getOLH named
	Guard  []byte      // the write tag removeInstance's op on the version's head compared, nil when it sent none
	Ver    uint64      // trimLog's
	Tag    string      // the OLH tag trimLog and clear gave, which with Key is all the index takes of a head
	Page   uint64      // how many records pruneUnlisted looked at, at most
	Writes int         // the head ops of the replay before the call
}

// asked is what the gateway has asked for since the last read, in order.
// Requests of one removal, of one read of the null data's record, and of one
// clear, which reads the head where the null version has a record, are one call.
func (l *olhLog) asked() []olhCall {
	GinkgoHelper()
	l.take()
	var all []olhCall
	index, data := l.c.Place(rookIndexPool, ""), l.c.Place(testDataPool, "")
	head, unlisted := olhHeadOID(l.key), driver.UnlistedOIDForTest(&l.rec.Info)
	writes := 0
	ended := false // whether the removal under way has sent its index completion, its last request
	under := ""    // the call the next request may belong to
	add := func(c olhCall) {
		c.Writes, under = writes, c.Method
		all = append(all, c)
	}
	for _, o := range l.mine {
		switch {
		case o.Pool == data && o.Kind == cephtap.KindRead && under == "clear":
		case o.Pool == data && (o.Kind == cephtap.KindRead || o.OID != head || callsMethod(o.Steps(), "obj_remove")):
			key := l.key
			if o.OID != head {
				rest, _ := strings.CutPrefix(o.OID, putBucketID+"__:")
				instance, _, ok := strings.Cut(rest, "_")
				Expect(ok).To(BeTrue(), "%s is the head of a version", o.OID)
				key = l.version(instance)
			}
			if under != "removeInstance" || all[len(all)-1].Key != key || ended {
				add(olhCall{Method: "removeInstance", Key: key})
				ended = false
			}
			for _, st := range o.Steps() {
				if x, ok := st.(*radosclient.CmpXattrStep); ok && x.Name == meta.AttrIDTag {
					all[len(all)-1].Guard = append([]byte{}, x.Value...)
				}
			}
		case o.Pool == data:
			writes++
			under = ""
		case o.Pool == index && o.OID == unlisted && cephtap.Has[*radosclient.OmapSetStep](o):
			add(olhCall{Method: "recordUnlisted"})
		case o.Pool == index && o.OID == unlisted && cephtap.Has[*radosclient.GetXattrsStep](o):
			add(olhCall{Method: "pruneUnlisted"})
		case o.Pool == index && o.OID == unlisted && under == "pruneUnlisted":
			for _, st := range o.Steps() {
				if x, ok := st.(*radosclient.OmapGetValsStep); ok && all[len(all)-1].Page == 0 {
					all[len(all)-1].Page = x.Max
				}
			}
		case o.Pool == index && o.OID == l.shard:
			for _, st := range o.Steps() {
				x, ok := st.(*radosclient.ExecStep)
				if !ok {
					continue
				}
				switch d := denc.NewDecoder(x.In); x.Method {
				case "bucket_trim_olh_log":
					t := rgwcls.DecodeTrimOLHLogOp(d)
					add(olhCall{Method: "trimLog", Key: meta.ObjKey{Name: t.OLH.Name}, Ver: t.Ver, Tag: t.OLHTag})
				case "bucket_clear_olh":
					if under != "clear" {
						cl := rgwcls.DecodeClearOLHOp(d)
						add(olhCall{Method: "clear", Key: meta.ObjKey{Name: cl.Key.Name}, Tag: cl.OLHTag})
					}
				case "bucket_complete_op":
					// A refused removal's cancel can come under the next one.
					ended = ended || under == "removeInstance" && rgwcls.DecodeCompleteOp(d).Key.Instance == all[len(all)-1].Key.Instance
				case "bi_get":
					get := rgwcls.DecodeBIGetOp(d)
					switch olh := get.Type == rgwcls.BIIndexOLH; {
					case under == "removeInstance":
					case olh:
						add(olhCall{Method: "getOLH", Key: meta.ObjKey{Name: get.Key.Name}})
					case under != "nullDataStored":
						add(olhCall{Method: "nullDataStored"})
					}
				}
			}
		}
	}
	return all
}

// methods is the Method of each of asked.
func (l *olhLog) methods() []string {
	GinkgoHelper()
	out := []string{}
	for _, c := range l.asked() {
		out = append(out, c.Method)
	}
	return out
}

// removals is the instance of each version whose removal the gateway began.
func (l *olhLog) removals() []string {
	GinkgoHelper()
	var out []string
	for _, c := range l.asked() {
		if c.Method == "removeInstance" {
			out = append(out, c.Key.Instance)
		}
	}
	return out
}
