package driver

import (
	"context"
	"time"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// LCStep is a point in a lifecycle action at which a harness's hook runs.
type LCStep = lcStep

// The points of an action.
const (
	LCStepDecided   = lcStepDecided
	LCStepReread    = lcStepReread
	LCStepRechecked = lcStepRechecked
	LCStepUpload    = lcStepUpload
	LCStepListed    = lcStepListed
	LCStepPaged     = lcStepPaged
)

// LCOrderTries is lcOrderTries for the external specs.
const LCOrderTries = lcOrderTries

// LCHarness runs the bucket pass Open gives a Store's lifecycle workers in
// worker 0, on a spec's clock, waits, notifier and hook.
type LCHarness struct {
	ws   *lcWorkers
	pass *lcPass
}

// LCHarnessForTest is a harness over s at now in UTC, the shards in order
// and its waits returning at once.
func (s *Store) LCHarnessForTest(now func() time.Time) *LCHarness {
	p := newLCPass(s)
	ws := newLCWorkers(s, p)
	ws.now, ws.loc, ws.perm = now, time.UTC, identityPerm
	ws.sleep = func(context.Context, time.Duration) error { return nil }
	return &LCHarness{ws: ws, pass: p}
}

// SetSleep makes sleep the workers' waits.
func (h *LCHarness) SetSleep(sleep func(ctx context.Context, d time.Duration) error) {
	h.ws.sleep = sleep
}

// SetNotifier makes n the pass's notifier.
func (h *LCHarness) SetNotifier(n lifecycle.Notifier) { h.pass.notifier = n }

// SetHook makes hook run at each point of each action.
func (h *LCHarness) SetHook(hook func(ctx context.Context, at LCStep, key meta.ObjKey)) {
	h.pass.hook = hook
}

// Pass runs worker 0's pass over every shard.
func (h *LCHarness) Pass(ctx context.Context) { h.ws.worker(0).process(ctx) }

// RunForTest runs the bucket pass on the bucket of entry key in worker 0,
// as after a claim, though none is made: its entry as SetEntry wrote it
// stands for the claim.
func (h *LCHarness) RunForTest(ctx context.Context, key string) error {
	w := h.ws.worker(0)
	return h.pass.run(ctx, w, lcClaim{shard: lcShardIndex(key, h.ws.s.opts.lcMaxObjs), entry: rgwcls.LCEntry{Bucket: key, Status: rgwcls.LCStatusUninitial}}, w.stopAt())
}

// ClaimForTest claims rec's bucket for worker 0 at the harness's clock and
// returns the bucket pass on that claim. On a cluster other gateways share,
// their workers skip a bucket whose entry is processing, where one of them
// could claim the entry SetEntry writes and end the harness's pass.
func (h *LCHarness) ClaimForTest(ctx context.Context, rec *op.BucketRecord) (run func(context.Context) error, err error) {
	w, s := h.ws.worker(0), h.ws.s
	c := lcClaim{shard: lcShardIndex(lcBucketKey(rec.Info.Bucket), s.opts.lcMaxObjs)}
	err = s.guardLCModify(ctx, rec.Info.Bucket, func(ctx context.Context, pool radosclient.Pool, oid string, e rgwcls.LCEntry) error {
		e.StartTime, e.Status = lcSeconds(w.now()), rgwcls.LCStatusProcessing
		c.entry = e
		return lcSetEntry(ctx, pool, oid, e)
	})
	return func(ctx context.Context) error { return h.pass.run(ctx, w, c, w.stopAt()) }, err
}

// EnableCacheForTest turns the metadata cache of s on, as its control
// watches registering would once s runs.
func EnableCacheForTest(s *Store) { s.sysobj.cache.setEnabled(true) }

// CacheEnabledForTest reports whether the metadata cache of s is on.
func CacheEnabledForTest(s *Store) bool { return cacheEnabled(s.sysobj.cache) }

// WatchControlForTest keeps s's control watches registered until ctx ends, as
// Run does, and with them its metadata cache on, but runs no worker.
func WatchControlForTest(ctx context.Context, s *Store) error { return s.sysobj.notify.run(ctx) }

// RunCompletionsForTest runs the index completion worker of s until ctx ends, and
// no control watch beside it.
func RunCompletionsForTest(ctx context.Context, s *Store) error { return s.w.completions.run(ctx) }

// LCStatesForTest is lcStates of a rule's first page for the external specs:
// the states of kept, page's entries at at, over a new Lister.
func LCStatesForTest(page, kept []op.ObjectEntry, at []int, truncated bool) []lifecycle.State {
	var l lifecycle.Lister
	_, states := lcStates(&l, page, kept, at, truncated)
	return states
}

// LCProbeForTest is the Probe a pass at now decides an entry of rec by.
func (s *Store) LCProbeForTest(rec *op.BucketRecord, now time.Time) lifecycle.Probe {
	return &lcProbe{s: s, rec: rec, now: now}
}

// LCAttrDrift is lcAttrDrift for the external specs.
const LCAttrDrift = lcAttrDrift
