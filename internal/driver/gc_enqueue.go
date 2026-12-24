package driver

import (
	"context"
	"errors"
	"iter"
	"log/slog"
	"slices"
	"sync"

	"github.com/cespare/xxhash/v2"
	"golang.org/x/sync/semaphore"

	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	"github.com/jhoblitt/rgw-go/internal/cls/refcount"
	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/cls/version"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// An overwritten object's tails go to the GC queue, as radosgw's
// complete_atomic_modification sends them (driver/rados/rgw_rados.cc and
// rgw_gc.cc; v20.2.4 keeps the rgw_gc.cc code the v19.2.6 links below
// cite).

// gcSeed is RGWGC::seed
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.h#L27).
const gcSeed = 8675309

// gcShard is RGWGC::tag_index
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.cc#L63-L66):
// XXH64 of the tag's bytes, NUL included, under RGWGC::seed, reduced by
// rgw_shards_mod. Its hval parameter is an unsigned int, so the 64-bit
// hash reaches the modulo as its low 32 bits.
func (w *writer) gcShard(tag string) int {
	d := xxhash.NewWithSeed(gcSeed)
	_, _ = d.WriteString(tag) //nolint:errcheck // a Digest's writes never fail
	hval := uint32(d.Sum64()) //nolint:gosec // rgw_shards_mod(unsigned hval, ...) keeps the low 32 bits
	return int(meta.ShardsMod(hval, w.opts.gcMaxObjs))
}

// gcChain is update_gc_chain
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5409-L5421;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6132-L6144):
// every stripe of m by its pool, oid and locator, but the one that is the
// head object placed by headRule. A stripe whose placement gives no pool
// keeps an empty one, as the iterator's get_raw_obj ignores obj_to_raw's
// failure
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L2460-L2465).
func (s *Store) gcChain(m *meta.Manifest, headRule meta.PlacementRule) ([]rgw.GCObj, error) {
	return s.gcChainWithout(m, headRule, func(*meta.Stripe) bool { return false })
}

// gcChainWithout is gcChain without the stripes spared takes.
func (s *Store) gcChainWithout(m *meta.Manifest, headRule meta.PlacementRule, spared func(*meta.Stripe) bool) ([]rgw.GCObj, error) {
	stripes, err := m.Stripes()
	if err != nil {
		return nil, err
	}
	head := meta.Stripe{Obj: m.Obj}
	headPool, _ := s.dataPool(headRule, m.Obj.Bucket)
	var chain []rgw.GCObj
	for i := range stripes {
		st := &stripes[i]
		pool, _ := s.dataPool(st.Placement, st.Obj.Bucket)
		oid, loc := st.OID(), st.Locator()
		if pool == headPool && oid == head.OID() && loc == head.Locator() || spared(st) {
			continue
		}
		chain = append(chain, rgw.GCObj{Pool: pool.String(), Key: rgw.ObjKey{Name: oid}, Loc: loc})
	}
	return chain, nil
}

// gcObjSize is cls_rgw_obj::estimate_encoded_size
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.h#L1149-L1157 at v19.2.6,
// with rgw_obj_index_key's,
// https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/rgw_obj_types.h#L98-L104),
// the bytes send_split_chain counts for one object of a chain.
func gcObjSize(o rgw.GCObj) int {
	return 6 + 4 + len(o.Pool) + 4 + len(o.Key.Name) + 4 + len(o.Loc) + 6 + 4 + len(o.Key.Name) + 4 + len(o.Key.Instance)
}

// gcBaseSize is cls_rgw_gc_set_entry_op::estimate_encoded_size
// (https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_ops.h#L995-L999,
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.h#L1203-L1211
// and
// https://github.com/ceph/ceph/blob/v19.2.6/src/cls/rgw/cls_rgw_types.h#L1254-L1260 at v19.2.6)
// with an empty chain: the request around the tag.
func gcBaseSize(tag string) int { return 6 + 4 + 6 + 4 + len(tag) + 8 + 6 + 4 }

// enqueueGC is complete_atomic_modification's GC half
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5394-L5405)
// through send_split_chain
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.cc#L68-L118):
// the chain is queued under tag in entries whose estimated encoding stays
// within rgw_max_chunk_size, and when an entry is refused, the objects it and
// the rest of the chain hold are deleted inline. It never fails the caller.
func (s *Store) enqueueGC(ctx context.Context, chain []rgw.GCObj, tag string) {
	s.enqueueGCWhile(ctx, slices.Values(chain), tag, func() bool { return true })
}

// enqueueGCWhile is enqueueGC for a chain made as it is sent, of which it holds
// one entry at a time. It asks may before each entry and each inline delete, and
// once that refuses it leaves the rest of the chain alone: all is then false, and
// sent how many objects came before.
func (s *Store) enqueueGCWhile(ctx context.Context, chain iter.Seq[rgw.GCObj], tag string, may func() bool) (sent int, all bool) {
	limit := int(min(s.w.opts.chunkSize, uint64(1<<62))) //nolint:gosec // bounded above
	base := gcBaseSize(tag)
	total := base
	var batch []rgw.GCObj
	refused := false
	// send ends batch and leaves in it what the next entry starts with.
	send := func() bool {
		if refused {
			n := s.deleteInline(ctx, batch, tag, may)
			ok := n == len(batch)
			sent, batch = sent+n, batch[:0]
			return ok
		}
		if !may() {
			return false
		}
		err := s.sendGCChain(ctx, batch, tag)
		if err == nil {
			sent, batch = sent+len(batch), batch[:0]
			return true
		}
		slog.WarnContext(ctx, "gc enqueue failed; deleting the tails inline", slog.String("tag", tag), slog.Any("error", err))
		refused = true
		n, last := s.deleteInline(ctx, batch, tag, may), len(batch)-1
		// send_split_chain's --it repeats the refused entry's last object
		// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.cc#L89-L96),
		// which counts once.
		sent, batch = sent+min(n, last), append(batch[:0], batch[last])
		return n > last
	}
	for o := range chain {
		size := gcObjSize(o)
		if len(batch) > 0 && total+size > limit {
			if !send() {
				return sent, false
			}
			total = base
		}
		batch = append(batch, o)
		total += size
	}
	all = len(batch) == 0 || send()
	return sent, all
}

// sendGCChain is RGWGC::send_chain
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_gc.cc#L120-L138):
// gc_log_enqueue2, a version check for a shard that moved to the rgw_gc
// queue and the enqueue, and on a shard that has not moved (ECANCELED) or
// refuses (EPERM), the omap-era gc_set_entry instead.
func (s *Store) sendGCChain(ctx context.Context, objs []rgw.GCObj, tag string) error {
	pool, err := s.pools.get(ctx, s.ZoneParams().GCPool)
	if err != nil {
		return err
	}
	oid := s.w.gcShards[s.w.gcShard(tag)]
	info := rgw.GCObjInfo{Tag: tag, Chain: objs}
	exp := gcExpiration(s.w.opts.gcObjMinWait, s.now())
	w := radosclient.NewWriteOp()
	version.Check(w, version.ObjVersion{Ver: 1}, version.CondEQ, s.release)
	gc.QueueEnqueue(w, exp, info, s.release)
	_, err = pool.Write(ctx, oid, w, radosclient.OpFlagNone)
	if !errors.Is(err, radosclient.ErrCanceled) && !errors.Is(err, radosclient.ErrPermission) {
		return err
	}
	w = radosclient.NewWriteOp()
	rgw.GCSetEntry(w, exp, info, s.release)
	_, err = pool.Write(ctx, oid, w, radosclient.OpFlagNone)
	return err
}

// deleteInline is delete_objs_inline
// (https://github.com/ceph/ceph/blob/v19.2.6/src/rgw/driver/rados/rgw_rados.cc#L5432-L5462;
// v20.2.4
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L6155-L6194):
// refcount put(tag, implicit) under full-try on every object,
// rgw_multi_obj_del_max_aio at a time, failures logged. v19.2.6 sends them
// one at a time; the requests are the same. It asks may before each, and
// stops once that refuses: it returns how many objects it is done with.
func (s *Store) deleteInline(ctx context.Context, objs []rgw.GCObj, tag string, may func() bool) int {
	sem := semaphore.NewWeighted(int64(s.w.opts.multiObjDelMaxAIO))
	var wg sync.WaitGroup
	defer wg.Wait()
	for i, o := range objs {
		if err := sem.Acquire(ctx, 1); err != nil {
			slog.WarnContext(ctx, "inline tail delete abandoned; the tails are leaked", slog.String("tag", tag), slog.Any("error", err))
			break
		}
		if !may() {
			return i
		}
		wg.Go(func() {
			defer sem.Release(1)
			pool, err := s.pools.get(ctx, meta.ParsePool(o.Pool))
			if err != nil {
				slog.WarnContext(ctx, "inline tail delete failed", slog.String("pool", o.Pool), slog.String("oid", o.Key.Name), slog.Any("error", err))
				return
			}
			if o.Loc != "" {
				pool = pool.WithLocator(o.Loc)
			}
			w := radosclient.NewWriteOp()
			refcount.Put(w, tag, true, s.release)
			if _, err := pool.Write(ctx, o.Key.Name, w, radosclient.OpFlagFullTry); err != nil {
				slog.WarnContext(ctx, "inline tail delete failed", slog.String("pool", o.Pool), slog.String("oid", o.Key.Name), slog.Any("error", err))
			}
		})
	}
	return len(objs)
}
