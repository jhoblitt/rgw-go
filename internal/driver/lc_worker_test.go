//go:build integration

package driver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// lcWriteCalls is every class call written to the shard, as class.method.
func lcWriteCalls(c *cephstate.Cluster, oid string) []string {
	var calls []string
	for _, w := range c.WritesTo(lcSpecPool, lcSpecNS, oid) {
		for _, st := range w.Steps() {
			if e, ok := st.(*radosclient.ExecStep); ok {
				calls = append(calls, e.Class+"."+e.Method)
			}
		}
	}
	return calls
}

// failNthWrite fails the n-th write op on oid from now with errno.
func failNthWrite(c *cephstate.Cluster, oid string, n int, errno syscall.Errno) {
	seen := 0
	c.BeforeWrite(lcSpecPool, lcSpecNS, oid, func(*cephstate.Object) {
		if seen++; seen == n {
			c.FailNextWrite(lcSpecPool, lcSpecNS, oid, errno)
		}
	})
}

// lcHookFns are what a spec sets on lcHooks, each given an op's class.method
// calls, a read's as read: before runs ahead of the op and after once it has
// landed, both given its context, and hangs reports whether it hangs. A hung
// op models goceph's async op on a PG that is unavailable: it waits for its
// context's end and is abandoned, and never lands. late reports whether an op
// outlasts its context and lands all the same, as one sent to the OSD does,
// and timedOut whether it lands but answers ETIMEDOUT, as one the OSD applies
// after rados_osd_op_timeout does. Each of the last three must take an op.
type lcHookFns struct {
	before func(ctx context.Context, calls []string)
	after  func(ctx context.Context, calls []string)
	hangs  func(calls []string) bool
	late   func(calls []string) bool

	timedOut func(calls []string) bool
}

// lcHooks sets a spec's lcHookFns on the ops that c's client sends.
type lcHooks struct {
	c   *cephstate.Cluster
	end []func()
}

// set puts fns in place of what was set before. An op under way keeps its fate.
func (h *lcHooks) set(fns lcHookFns) {
	GinkgoHelper()
	for _, end := range h.end {
		end()
	}
	h.end = nil
	calls := func(o cephtap.Op) []string {
		if o.Kind == cephtap.KindRead {
			return []string{"read"}
		}
		var calls []string
		for _, st := range o.Steps() {
			if e, ok := st.(*radosclient.ExecStep); ok {
				calls = append(calls, e.Class+"."+e.Method)
			}
		}
		return calls
	}
	ops := cephtap.Is(cephtap.KindRead, cephtap.KindWrite)
	if fns.before != nil {
		h.end = append(h.end, h.c.Before(func(ctx context.Context, o cephtap.Op) { fns.before(ctx, calls(o)) }, ops))
	}
	if fns.after != nil {
		h.end = append(h.end, h.c.After(func(ctx context.Context, o cephtap.Op) { fns.after(ctx, calls(o)) }, ops))
	}
	each := func(takes func(calls []string) bool) cephtap.Pick {
		return h.c.On(ops, func(o cephtap.Op) bool { return takes(calls(o)) }).Every()
	}
	if fns.hangs != nil {
		h.end = append(h.end, each(fns.hangs).MayNotLand().Hold().Disarm)
	}
	if fns.late != nil {
		h.end = append(h.end, each(fns.late).Before(func(ctx context.Context, _ cephtap.Op) { <-ctx.Done() }).LoseReply().Disarm)
	}
	if fns.timedOut != nil {
		h.end = append(h.end, each(fns.timedOut).LoseReply().Disarm)
	}
}

// lcPairValue is an entry in the pair form releases through v15.2.4 stored,
// pair<string, int> of bucket and status.
func lcPairValue(key string, status uint32) []byte {
	e := denc.NewEncoder()
	e.String(key)
	e.U32(status)
	return e.Bytes()
}

// lcKeyOn is an entry key "<prefix>…:1" that files on shard idx of shards.
func lcKeyOn(prefix string, idx, shards uint32) string {
	for n := 0; ; n++ {
		if key := prefix + strconv.Itoa(n) + ":1"; lcShardIndex(key, shards) == idx {
			return key
		}
	}
}

var _ = Describe("the lifecycle worker", cephtest.CheckCluster, func() {
	var (
		c     *cephstate.Cluster
		clock *lcClock
		s     *Store
		rec   *lcRecorder
		waits *lcWaits
		ws    *lcWorkers
		w     *lcWorker
	)
	BeforeEach(func(ctx SpecContext) {
		clock = &lcClock{t: lcT0}
		c = cephstate.New(ctx, cephstate.Config{})
		s = newLCWorkerStore(c, 1)
		rec = &lcRecorder{}
		waits = &lcWaits{}
		ws = newLCWorkers(s, rec)
		ws.now, ws.loc, ws.sleep, ws.perm = clock.now, lcIST, waits.sleep, identityPerm
		w = ws.worker(0)
	})

	pool := func(ctx context.Context) radosclient.Pool {
		GinkgoHelper()
		p, err := s.lcPool(ctx)
		Expect(err).NotTo(HaveOccurred())
		return p
	}
	oidOf := func(key string) string { return lcShardOID(lcShardIndex(key, s.opts.lcMaxObjs)) }
	setEntry := func(ctx context.Context, e rgwcls.LCEntry) {
		GinkgoHelper()
		Expect(lcSetEntry(ctx, pool(ctx), oidOf(e.Bucket), e)).To(Succeed())
	}
	entryOf := func(key string) rgwcls.LCEntry {
		GinkgoHelper()
		return lcStoredEntry(c, oidOf(key), key)
	}
	headOf := func(ctx context.Context, oid string) rgwcls.LCHead {
		GinkgoHelper()
		h, err := lcGetHead(ctx, pool(ctx), oid)
		Expect(err).NotTo(HaveOccurred())
		return h
	}
	putHead := func(ctx context.Context, oid string, h rgwcls.LCHead) {
		GinkgoHelper()
		Expect(lcPutHead(ctx, pool(ctx), oid, h)).To(Succeed())
	}
	putRaw := func(ctx context.Context, oid, key string, value []byte) {
		GinkgoHelper()
		op := radosclient.NewWriteOp()
		op.OmapSet(map[string][]byte{key: value})
		_, err := pool(ctx).Write(ctx, oid, op, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
	}
	uninitial := func(key string) rgwcls.LCEntry { return rgwcls.LCEntry{Bucket: key} }
	now := func() uint64 { return lcSeconds(clock.now()) }
	headWrites := func(oid string) int {
		n := 0
		for _, call := range lcWriteCalls(c, oid) {
			if call == "rgw.lc_put_head" {
				n++
			}
		}
		return n
	}

	Describe("the schedule", func() {
		It("passes when the window holds at the start, then waits for the next start, until ctx ends", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			wctx, cancel := context.WithCancel(ctx)
			defer cancel()
			waits.on = func(_ context.Context, d time.Duration) error {
				clock.advance(d)
				if len(waits.recorded()) == 3 {
					cancel()
					return context.Canceled
				}
				return nil
			}
			w.run(wctx)
			Expect(waits.recorded()).To(Equal([]time.Duration{22*time.Hour + 30*time.Minute, 24 * time.Hour, 24 * time.Hour}))
			Expect(rec.take()).To(Equal([]string{":a:1", ":a:1", ":a:1"}), "a pass at the start, then one at each next 00:00")
		})

		It("passes nothing outside the window", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			clock.advance(12 * time.Hour)
			wctx, cancel := context.WithCancel(ctx)
			defer cancel()
			waits.on = func(context.Context, time.Duration) error {
				cancel()
				return context.Canceled
			}
			w.run(wctx)
			Expect(rec.take()).To(BeEmpty())
			Expect(waits.recorded()).To(Equal([]time.Duration{10*time.Hour + 30*time.Minute}))
		})
	})

	Describe("startup", func() {
		It("runs rgw_lc_max_worker workers until the root context ends", func(ctx SpecContext) {
			s.opts.lcMaxWorker, s.opts.lcMaxObjs = 3, 3
			s.opts.lcDebugInterval = time.Hour
			for i := range uint32(3) {
				setEntry(ctx, uninitial(lcKeyOn(":b", i, 3)))
			}
			ws.perm = rand.Perm
			ws.sleep = func(ctx context.Context, d time.Duration) error {
				if d < time.Second {
					return sleepCtx(ctx, d)
				}
				<-ctx.Done()
				return ctx.Err()
			}
			arrived := make(chan string, 3)
			release := make(chan struct{})
			rec.during = func(ctx context.Context, w *lcWorker, _ lcClaim) error {
				arrived <- w.cookie
				select {
				case <-release:
				case <-ctx.Done():
				}
				return nil
			}
			rctx, cancel := context.WithCancel(ctx)
			done := make(chan error, 1)
			go func() { done <- ws.run(rctx) }()
			var cookies []string
			for range 3 {
				var cookie string
				Eventually(arrived).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(Receive(&cookie))
				cookies = append(cookies, cookie)
			}
			Expect(cookies).To(ConsistOf("lc_thrd: 0", "lc_thrd: 1", "lc_thrd: 2"), "each worker held one claim at once")
			close(release)
			cancel()
			Eventually(done).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(Receive(Succeed()))
		})
	})

	Describe("a pass", func() {
		It("visits every shard once, in a fresh random order each pass", func(ctx SpecContext) {
			s.opts.lcMaxObjs = 8
			ws.perm = rand.Perm
			var order []string
			for i := range uint32(8) {
				oid := lcShardOID(i)
				c.BeforeRead(lcSpecPool, lcSpecNS, oid, func() { order = append(order, oid) })
			}
			var orders [][]string
			for range 6 {
				order = nil
				w.process(ctx)
				order = slices.Compact(order)
				Expect(order).To(ConsistOf("lc.0", "lc.1", "lc.2", "lc.3", "lc.4", "lc.5", "lc.6", "lc.7"))
				orders = append(orders, order)
			}
			Expect(slices.ContainsFunc(orders[1:], func(o []string) bool { return !slices.Equal(o, orders[0]) })).
				To(BeTrue(), "six passes in one order: %v", orders)
		})

		It("skips a shard another holder keeps locked through five tries, waiting 0, 100, 200, 300 and 400 ms", func(ctx SpecContext) {
			s.opts.lcMaxObjs = 2
			held, free := lcKeyOn(":a", 0, 2), lcKeyOn(":b", 1, 2)
			setEntry(ctx, uninitial(held))
			setEntry(ctx, uninitial(free))
			Expect(pool(ctx).LockExclusive(ctx, "lc.0", lcLockName, "lc_thrd: 0 of another gateway", "", time.Hour, 0)).To(Succeed())
			c.ResetCounters()
			w.process(ctx)
			Expect(waits.recorded()).To(Equal([]time.Duration{0, 100 * time.Millisecond, 200 * time.Millisecond, 300 * time.Millisecond, 400 * time.Millisecond}))
			Expect(rec.take()).To(Equal([]string{free}), "the other shard is passed")
			Expect(entryOf(held)).To(Equal(uninitial(held)))
			Expect(c.Reads(lcSpecPool, lcSpecNS, "lc.0")).To(BeZero(), "nothing read under another's lock")
		})

		It("warns with the lock's error when the shard lock fails other than as held, and not when it is held", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			logs := &bytes.Buffer{}
			DeferCleanup(captureLog(logs))
			Expect(pool(ctx).LockExclusive(ctx, "lc.0", lcLockName, "lc_thrd: 0 of another gateway", "", time.Hour, 0)).To(Succeed())
			w.process(ctx)
			Expect(logs.String()).To(BeEmpty(), "a held shard is no warning")
			c.On(cephtap.Calls("lock")).Every().Refuse(cephtap.EIO)
			w.process(ctx)
			Expect(logs.String()).To(And(ContainSubstring(`"level":"WARN"`), ContainSubstring(`"shard":"lc.0"`), ContainSubstring("input/output error")))
			Expect(rec.take()).To(BeEmpty())
		})

		It("skips a shard whose head does not read, releasing the lock", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			c.FailNextRead(lcSpecPool, lcSpecNS, "lc.0", syscall.EIO)
			w.process(ctx)
			Expect(rec.take()).To(BeEmpty())
			Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
		})

		It("claims the first entry, then moves the head on, under the lock, and unlocks for the bucket pass", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			setEntry(ctx, uninitial(":b:1"))
			c.ResetCounters()
			secondPool, err := lcOtherClient(ctx, c).Pool(ctx, lcSpecPool, lcSpecNS)
			Expect(err).NotTo(HaveOccurred())
			var held [][]radosclient.Locker
			c.BeforeWrite(lcSpecPool, lcSpecNS, "lc.0", func(*cephstate.Object) {
				held = append(held, c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName))
			})
			var during []string
			rec.during = func(ctx context.Context, _ *lcWorker, cl lcClaim) error {
				if cl.entry.Bucket != ":a:1" {
					return nil
				}
				Expect(entryOf(":a:1")).To(Equal(rgwcls.LCEntry{Bucket: ":a:1", StartTime: now(), Status: rgwcls.LCStatusProcessing}))
				Expect(headOf(ctx, "lc.0")).To(Equal(rgwcls.LCHead{StartDate: now(), Marker: ":b:1"}))
				Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty(), "unlocked for the bucket")
				Expect(secondPool.LockExclusive(ctx, "lc.0", lcLockName, "lc_thrd: 0", "", time.Minute, 0)).To(Succeed(), "a second client locks the shard")
				Expect(secondPool.Unlock(ctx, "lc.0", lcLockName, "lc_thrd: 0")).To(Succeed())
				during = lcWriteCalls(c, "lc.0")
				return nil
			}
			w.process(ctx)
			Expect(during).To(Equal([]string{"lock.lock", "rgw.lc_set_entry", "rgw.lc_put_head", "lock.unlock"}), "the claim, then the head, under the lock")
			calls := lcWriteCalls(c, "lc.0")
			Expect(calls).To(Equal(slices.Concat(during,
				[]string{"lock.lock", "rgw.lc_set_entry"},                                   // a's post-state
				[]string{"rgw.lc_set_entry", "rgw.lc_put_head", "lock.unlock"},              // b's claim and head
				[]string{"lock.lock", "rgw.lc_set_entry", "rgw.lc_put_head", "lock.unlock"}, // b's post-state, the rollover
			)))
			Expect(held).To(HaveLen(len(calls)))
			for i, call := range calls {
				if strings.HasPrefix(call, "rgw.") {
					Expect(held[i]).To(ConsistOf(HaveField("Cookie", "lc_thrd: 0")), "write %d, %s, under the worker's lock", i, call)
				}
			}
			Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty(), "released at the end")
			Expect(rec.take()).To(Equal([]string{":a:1", ":b:1"}))
		})

		It("stops before the bucket pass, recording nothing, when the claim read back is not its own", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			setEntry(ctx, uninitial(":b:1"))
			other := rgwcls.LCEntry{Bucket: ":a:1", StartTime: now() + 1, Status: rgwcls.LCStatusProcessing}
			seen := 0
			c.BeforeWrite(lcSpecPool, lcSpecNS, "lc.0", func(o *cephstate.Object) {
				if seen++; seen == 3 { // the lock, the claim, then the head's write: another holder's claim lands with it
					o.Omap[":a:1"] = encodeLC(other)
				}
			})
			w.process(ctx)
			Expect(rec.take()).To(BeEmpty())
			Expect(entryOf(":a:1")).To(Equal(other))
			Expect(entryOf(":b:1")).To(Equal(uninitial(":b:1")), "the shard's pass ended")
			Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
		})

		DescribeTable("records the bucket pass's result under the claim's start time",
			func(ctx SpecContext, res error, want *rgwcls.LCEntry) {
				setEntry(ctx, uninitial(":a:1"))
				rec.result = map[string]error{":a:1": res}
				w.process(ctx)
				if want == nil {
					Expect(c.Object(lcSpecPool, lcSpecNS, "lc.0").Omap).NotTo(HaveKey(":a:1"))
					return
				}
				want.StartTime = now()
				Expect(entryOf(":a:1")).To(Equal(*want))
			},
			Entry("success completes it", nil, &rgwcls.LCEntry{Bucket: ":a:1", Status: rgwcls.LCStatusComplete}),
			Entry("a failure fails it", errors.New("listing failed"), &rgwcls.LCEntry{Bucket: ":a:1", Status: rgwcls.LCStatusFailed}),
			Entry("a stale entry is removed", fmt.Errorf("%w: gone", errLCStaleEntry), nil),
		)

		It("goes on past a stale entry whose removal fails", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			setEntry(ctx, uninitial(":b:1"))
			rec.result = map[string]error{":a:1": errLCStaleEntry}
			rec.during = func(context.Context, *lcWorker, lcClaim) error {
				failNthWrite(c, "lc.0", 2, syscall.EIO) // the relock, then the removal
				rec.during = nil
				return errLCStaleEntry
			}
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":a:1", ":b:1"}))
			Expect(entryOf(":b:1").Status).To(Equal(rgwcls.LCStatusComplete))
		})

		It("ends the pass, leaving the entry processing, when its post-state does not write", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			setEntry(ctx, uninitial(":b:1"))
			rec.during = func(context.Context, *lcWorker, lcClaim) error {
				failNthWrite(c, "lc.0", 2, syscall.EIO) // the relock, then the post-state
				return nil
			}
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":a:1"}))
			Expect(entryOf(":a:1").Status).To(Equal(rgwcls.LCStatusProcessing))
			Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
		})

		It("ends the pass without its post-state, leaving the entry processing, when the shard cannot be locked again", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			setEntry(ctx, uninitial(":b:1"))
			rec.during = func(ctx context.Context, _ *lcWorker, _ lcClaim) error {
				Expect(pool(ctx).LockExclusive(ctx, "lc.0", lcLockName, "lc_thrd: 1 of another gateway", "", time.Hour, 0)).To(Succeed())
				return nil
			}
			logs := &bytes.Buffer{}
			DeferCleanup(captureLog(logs))
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":a:1"}))
			Expect(entryOf(":a:1")).To(Equal(rgwcls.LCEntry{Bucket: ":a:1", StartTime: now(), Status: rgwcls.LCStatusProcessing}))
			Expect(waits.recorded()).To(HaveLen(5), "the backoff's five tries")
			Expect(headOf(ctx, "lc.0").Marker).To(Equal(":b:1"))
			Expect(logs.String()).To(And(ContainSubstring("lifecycle could not lock the shard again"), ContainSubstring(`"error":"`)), "the warning names the lock's error")
		})

		It("says the claim could not be read back, not that it was lost, when its read fails after a bucket", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			logs := &bytes.Buffer{}
			DeferCleanup(captureLog(logs))
			rec.during = func(context.Context, *lcWorker, lcClaim) error {
				c.FailNextRead(lcSpecPool, lcSpecNS, "lc.0", syscall.EIO) // the read back after the relock
				return nil
			}
			w.process(ctx)
			Expect(logs.String()).To(And(ContainSubstring("could not read its claim back"), ContainSubstring("input/output error")))
			Expect(logs.String()).NotTo(ContainSubstring("no longer"))
			Expect(entryOf(":a:1").Status).To(Equal(rgwcls.LCStatusProcessing), "nothing recorded")
		})

		It("stamps the rollover date when the head passes the shard's end", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			setEntry(ctx, uninitial(":b:1"))
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":a:1", ":b:1"}))
			Expect(headOf(ctx, "lc.0")).To(Equal(rgwcls.LCHead{StartDate: now(), ShardRolloverDate: now()}))
		})

		It("gives the bucket pass thread_stop_at, a lifecycle day from now", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			w.process(ctx)
			Expect(rec.lastRun().stopAt).To(Equal(time.Unix(clock.now().Unix()+86400, 0)))
			s.opts.lcDebugInterval = 10 * time.Second
			clock.advance(10 * time.Second)
			w.process(ctx)
			Expect(rec.lastRun().stopAt).To(Equal(time.Unix(clock.now().Unix()+10, 0)))
		})

		DescribeTable("starts the shard over from its first entry only with rollover allowed: after 24 h, with none stored, or in debug mode",
			func(ctx SpecContext, rolledAgo time.Duration, debug, startsOver bool) {
				if debug {
					s.opts.lcDebugInterval = 10 * time.Second
				}
				setEntry(ctx, uninitial(":a:1"))
				setEntry(ctx, uninitial(":b:1"))
				rolled := uint64(0)
				if rolledAgo != 0 {
					rolled = lcSeconds(clock.now().Add(-rolledAgo))
				}
				putHead(ctx, "lc.0", rgwcls.LCHead{StartDate: 1, ShardRolloverDate: rolled})
				var during rgwcls.LCHead
				rec.during = func(ctx context.Context, _ *lcWorker, cl lcClaim) error {
					if cl.entry.Bucket == ":a:1" {
						during = headOf(ctx, "lc.0")
					}
					return nil
				}
				w.process(ctx)
				Expect(rec.take()).To(Equal([]string{":a:1", ":b:1"}), "the head's ENOENT walks the shard either way (docs/ceph-upstream-bugs.md)")
				if startsOver {
					Expect(during.ShardRolloverDate).To(BeZero(), "the rollover clears the date")
				} else {
					Expect(during.ShardRolloverDate).To(Equal(rolled), "the head's own walk keeps it")
				}
				Expect(headOf(ctx, "lc.0").ShardRolloverDate).To(Equal(now()), "stamped at the end")
			},
			Entry("none stored", time.Duration(0), false, true),
			Entry("rolled over 24 h and a second ago", 24*time.Hour+time.Second, false, true),
			Entry("rolled over 24 h ago", 24*time.Hour, false, false),
			Entry("rolled over 23 h ago", 23*time.Hour, false, false),
			Entry("rolled over 23 h ago, in debug mode", 23*time.Hour, true, true),
			Entry("a rollover date ahead of now", -time.Hour, false, false),
		)

		It("skips an entry completed today, local time, and claims one completed on an earlier local day", func(ctx SpecContext) {
			clock.advance(-lcT0.Sub(time.Date(2026, 10, 21, 0, 30, 0, 0, lcIST))) // 00:30 local, 19:00Z the day before
			today := rgwcls.LCEntry{Bucket: ":a:1", StartTime: lcSeconds(time.Date(2026, 10, 21, 0, 15, 0, 0, lcIST)), Status: rgwcls.LCStatusComplete}
			yesterday := rgwcls.LCEntry{Bucket: ":b:1", StartTime: lcSeconds(time.Date(2026, 10, 20, 23, 45, 0, 0, lcIST)), Status: rgwcls.LCStatusComplete}
			Expect(time.Unix(int64(yesterday.StartTime), 0).UTC().YearDay()).To(Equal(clock.now().UTC().YearDay()), "the same UTC day")
			setEntry(ctx, today)
			setEntry(ctx, yesterday)
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":b:1"}))
			Expect(entryOf(":a:1")).To(Equal(today))
		})

		It("in debug mode skips an entry completed less than the interval ago", func(ctx SpecContext) {
			s.opts.lcDebugInterval = 10 * time.Second
			setEntry(ctx, rgwcls.LCEntry{Bucket: ":a:1", StartTime: now() - 9, Status: rgwcls.LCStatusComplete})
			setEntry(ctx, rgwcls.LCEntry{Bucket: ":b:1", StartTime: now() - 10, Status: rgwcls.LCStatusComplete})
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":b:1"}))
		})

		DescribeTable("skips an entry processing in a live session, and reclaims one two lifecycle days old",
			func(ctx SpecContext, debug time.Duration, startedAgo uint64, autoClear, reclaimed bool) {
				s.opts.lcDebugInterval, s.opts.lcAutoSessionClear = debug, autoClear
				setEntry(ctx, rgwcls.LCEntry{Bucket: ":a:1", StartTime: now() - startedAgo, Status: rgwcls.LCStatusProcessing})
				w.process(ctx)
				if !reclaimed {
					Expect(rec.take()).To(BeEmpty())
					Expect(entryOf(":a:1").StartTime).To(Equal(now() - startedAgo))
					return
				}
				Expect(rec.take()).To(Equal([]string{":a:1"}))
				Expect(entryOf(":a:1")).To(Equal(rgwcls.LCEntry{Bucket: ":a:1", StartTime: now(), Status: rgwcls.LCStatusComplete}))
			},
			Entry("two days ago, live", -time.Second, uint64(2*86400), true, false),
			Entry("two days and a second ago, expired", -time.Second, uint64(2*86400+1), true, true),
			Entry("two days and a second ago with rgwlc_auto_session_clear off", -time.Second, uint64(2*86400+1), false, false),
			Entry("two debug intervals and a second ago, expired", 10*time.Second, uint64(21), true, true),
			Entry("two debug intervals ago, live", 10*time.Second, uint64(20), true, false),
		)

		It("moves the head past a key the shard no longer holds", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			setEntry(ctx, uninitial(":c:1"))
			putHead(ctx, "lc.0", rgwcls.LCHead{StartDate: 1, Marker: ":b:1", ShardRolloverDate: now()})
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":c:1"}))
		})
	})

	Describe("the head rule", func() {
		It("leaves the head at a refused entry in the middle of a shard, and every other entry processed each day", func(ctx SpecContext) {
			s.opts.lcDebugInterval = 10 * time.Second
			for _, k := range []string{":a:1", ":e:1", ":z:1"} {
				setEntry(ctx, uninitial(k))
			}
			rec.refused = map[string]bool{":e:1": true}
			for day := range 3 {
				c.ResetCounters()
				w.process(ctx)
				Expect(rec.take()).To(ConsistOf(":a:1", ":z:1"), "day %d", day)
				Expect(entryOf(":e:1")).To(Equal(uninitial(":e:1")), "never claimed")
				Expect(headOf(ctx, "lc.0").Marker).To(Equal(":e:1"), "day %d", day)
				if day > 0 {
					Expect(headWrites("lc.0")).To(BeZero(), "no head write after the first day")
				}
				clock.advance(10 * time.Second)
			}
		})

		It("processes every other bucket once each pass in an rgw-go-only zone with refused entries on several shards", func(ctx SpecContext) {
			s.opts.lcDebugInterval, s.opts.lcMaxObjs = 10*time.Second, 8
			ws.perm = rand.Perm
			var keys []string
			for i := range 48 {
				key := fmt.Sprintf("tenant:bucket-%02d:marker-%02d", i, i)
				keys = append(keys, key)
				setEntry(ctx, uninitial(key))
			}
			byShard := map[string][]string{}
			for _, k := range keys {
				byShard[oidOf(k)] = append(byShard[oidOf(k)], k)
			}
			rec.refused = map[string]bool{}
			for _, oid := range slices.Sorted(maps.Keys(byShard)) {
				if ks := byShard[oid]; len(ks) >= 3 && len(rec.refused) < 3 {
					rec.refused[ks[1]] = true // with entries on both sides
				}
			}
			Expect(rec.refused).To(HaveLen(3))
			var want []string
			for _, k := range keys {
				if !rec.refused[k] {
					want = append(want, k)
				}
			}
			for pass := range 4 {
				w.process(ctx)
				Expect(rec.take()).To(ConsistOf(want), "pass %d", pass)
				clock.advance(10 * time.Second)
			}
		})
	})

	Describe("a pair-form entry", func() {
		It("is rewritten where the head was left at it, and the pass goes on", func(ctx SpecContext) {
			putRaw(ctx, "lc.0", ":p:1", lcPairValue(":p:1", rgwcls.LCStatusUninitial))
			setEntry(ctx, uninitial(":z:1"))
			putHead(ctx, "lc.0", rgwcls.LCHead{StartDate: 1, Marker: ":p:1", ShardRolloverDate: now()})
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{":p:1", ":z:1"}))
			Expect(entryOf(":p:1").Status).To(Equal(rgwcls.LCStatusComplete))
		})

		It("is rewritten {bucket, 0, status} under the shard lock", func(ctx SpecContext) {
			putRaw(ctx, "lc.0", ":p:1", lcPairValue(":p:1", rgwcls.LCStatusComplete))
			putHead(ctx, "lc.0", rgwcls.LCHead{StartDate: 1, Marker: ":p:1", ShardRolloverDate: now()})
			var during []radosclient.Locker
			seen := 0
			c.BeforeWrite(lcSpecPool, lcSpecNS, "lc.0", func(*cephstate.Object) {
				if seen++; seen == 2 { // the lock, then the rewrite
					during = c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)
				}
			})
			rec.refused = map[string]bool{":p:1": true}
			w.process(ctx)
			Expect(entryOf(":p:1")).To(Equal(rgwcls.LCEntry{Bucket: ":p:1", Status: rgwcls.LCStatusComplete}))
			Expect(during).To(ConsistOf(HaveField("Cookie", "lc_thrd: 0")))
		})

		It("writes no stray entry for a next entry's pair that names another key", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":a:1"))
			stray := lcPairValue(":q:1", rgwcls.LCStatusFailed)
			putRaw(ctx, "lc.0", ":p:1", stray)
			w.process(ctx)
			omap := c.Object(lcSpecPool, lcSpecNS, "lc.0").Omap
			Expect(slices.Sorted(maps.Keys(omap))).To(Equal([]string{":a:1", ":p:1"}), "no :q:1")
			Expect(omap[":p:1"]).To(Equal(stray))
			Expect(entryOf(":a:1").Status).To(Equal(rgwcls.LCStatusProcessing), "claimed, its head never moved, as radosgw's stall leaves it")
			Expect(rec.take()).To(BeEmpty())
		})

		It("ends the shard's pass with the head unmoved at a value that is neither form, and the next shard is passed", func(ctx SpecContext) {
			s.opts.lcMaxObjs = 2
			bad, good := lcKeyOn(":x", 0, 2), lcKeyOn(":y", 1, 2)
			putRaw(ctx, "lc.0", bad, []byte{0xff})
			head := rgwcls.LCHead{StartDate: 1, Marker: bad, ShardRolloverDate: now()}
			putHead(ctx, "lc.0", head)
			setEntry(ctx, uninitial(good))
			w.process(ctx)
			Expect(rec.take()).To(Equal([]string{good}))
			Expect(headOf(ctx, "lc.0")).To(Equal(head))
			Expect(c.Object(lcSpecPool, lcSpecNS, "lc.0").Omap[bad]).To(Equal([]byte{0xff}))
		})
	})

	Describe("a claim", func() {
		var (
			c2      *cephstate.Cluster
			s2      *Store
			second  *lcWorker
			release chan struct{}
		)
		BeforeEach(func(ctx SpecContext) {
			s.opts.lcDebugInterval = 10 * time.Second
			c2 = lcOtherClient(ctx, c)
			s2 = newLCWorkerStore(c2, 1)
			s2.opts = s.opts
			ws2 := newLCWorkers(s2, rec)
			ws2.now, ws2.loc, ws2.sleep, ws2.perm = clock.now, lcIST, waits.sleep, identityPerm
			second = ws2.worker(0)
			release = make(chan struct{})
		})

		It("held by a worker that dies is skipped until its session expires, then reclaimed and completed under the new start time", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":k:1"))
			entered, dead := make(chan struct{}), make(chan struct{})
			rec.during = func(_ context.Context, w *lcWorker, _ lcClaim) error {
				if w != second {
					close(entered)
					<-dead // a death runs no more code
				}
				return nil
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.process(ctx)
			}()
			DeferCleanup(func() {
				close(dead)
				Eventually(done).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(BeClosed())
			})
			Eventually(entered).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(BeClosed())
			Expect(rec.take()).To(Equal([]string{":k:1"}))
			claimed := rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusProcessing}
			Expect(entryOf(":k:1")).To(Equal(claimed))

			clock.advance(5 * time.Second)
			second.process(ctx)
			Expect(rec.take()).To(BeEmpty(), "the other client skips the live claim")
			clock.advance(15 * time.Second)
			ws.worker(0).process(ctx)
			Expect(rec.take()).To(BeEmpty(), "a worker restarted before the expiry does not process it")
			Expect(entryOf(":k:1")).To(Equal(claimed), "a death leaves the entry processing")

			clock.advance(time.Second)
			second.process(ctx)
			Expect(rec.take()).To(Equal([]string{":k:1"}))
			Expect(entryOf(":k:1")).To(Equal(rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusComplete}))
		})

		Describe("held by a worker that stops during its bucket", func() {
			BeforeEach(func(ctx SpecContext) { setEntry(ctx, uninitial(":k:1")) })

			DescribeTable("records it failed under the claim's start time, under the lock, whatever the cut-short pass returned",
				func(ctx SpecContext, res error) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					rec.during = func(context.Context, *lcWorker, lcClaim) error {
						cancel()
						return res
					}
					var held []radosclient.Locker
					c.BeforeWrite(lcSpecPool, lcSpecNS, "lc.0", func(*cephstate.Object) {
						held = c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)
					})
					w.process(actx)
					Expect(entryOf(":k:1")).To(Equal(rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusFailed}))
					Expect(held).To(ConsistOf(HaveField("Cookie", "lc_thrd: 0")), "the last write, failed, under the worker's lock")
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
					rec.during = nil
					second.process(ctx)
					Expect(rec.take()).To(Equal([]string{":k:1", ":k:1"}), "due again at the next pass")
				},
				Entry("its context's error", context.Canceled),
				Entry("success", nil),
			)

			It("records nothing when the shard cannot be locked again", func(ctx SpecContext) {
				actx, cancel := context.WithCancel(ctx)
				defer cancel()
				rec.during = func(context.Context, *lcWorker, lcClaim) error {
					Expect(pool(ctx).LockExclusive(ctx, "lc.0", lcLockName, "lc_thrd: 1 of another gateway", "", time.Hour, 0)).To(Succeed())
					cancel()
					return nil
				}
				w.process(actx)
				Expect(entryOf(":k:1")).To(Equal(rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusProcessing}))
				Expect(waits.recorded()).To(HaveLen(5), "the backoff's five tries")
			})

			It("records nothing over a claim no longer its own", func(ctx SpecContext) {
				actx, cancel := context.WithCancel(ctx)
				defer cancel()
				rec.during = func(context.Context, *lcWorker, lcClaim) error {
					setEntry(ctx, uninitial(":k:1")) // a configuration put resets it
					cancel()
					return nil
				}
				w.process(actx)
				Expect(entryOf(":k:1")).To(Equal(uninitial(":k:1")))
				Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
			})

			It("gives up, recording nothing, once its bound runs out", func(ctx SpecContext) {
				actx, cancel := context.WithCancel(ctx)
				defer cancel()
				ws.stopBound = 50 * time.Millisecond
				var deadline time.Time
				var bounded bool
				waits.on = func(wctx context.Context, _ time.Duration) error {
					if !bounded {
						deadline, bounded = wctx.Deadline()
						Expect(time.Until(deadline)).To(BeNumerically("<=", 50*time.Millisecond))
					}
					<-wctx.Done() // a wait that would outlast the bound
					return wctx.Err()
				}
				rec.during = func(context.Context, *lcWorker, lcClaim) error {
					Expect(pool(ctx).LockExclusive(ctx, "lc.0", lcLockName, "lc_thrd: 1 of another gateway", "", time.Hour, 0)).To(Succeed())
					cancel()
					return nil
				}
				done := make(chan struct{})
				go func() {
					defer close(done)
					w.process(actx)
				}()
				Eventually(done).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(BeClosed())
				Expect(bounded).To(BeTrue(), "the relock's waits run on a context with a deadline")
				Expect(entryOf(":k:1").Status).To(Equal(rgwcls.LCStatusProcessing))
			})

			Describe("on a pool whose calls can hang", func() {
				var (
					hooks *lcHooks
					hw    *lcWorker
				)
				BeforeEach(func() {
					hooks = &lcHooks{c: c}
					hs := newLCWorkerStore(c, 1)
					hs.opts = s.opts
					hws := newLCWorkers(hs, rec)
					hws.now, hws.loc, hws.sleep, hws.perm = clock.now, lcIST, waits.sleep, identityPerm
					hws.stopBound = time.Second
					hw = hws.worker(0)
				})
				hangAll := func([]string) bool { return true }
				// processWithin runs hw's pass on actx and expects it back
				// within the two bounds, the stop's and its unlock's.
				processWithin := func(actx context.Context) {
					GinkgoHelper()
					done := make(chan struct{})
					go func() {
						defer close(done)
						hw.process(actx)
					}()
					Eventually(done).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(BeClosed())
				}

				It("ends within its bound, writing nothing, when its shard lock never returns", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					rec.during = func(context.Context, *lcWorker, lcClaim) error {
						cancel()
						hooks.set(lcHookFns{hangs: hangAll}) // the shard's PG goes unavailable
						return nil
					}
					processWithin(actx)
					hooks.set(lcHookFns{})
					Expect(entryOf(":k:1")).To(Equal(rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusProcessing}))
				})

				isLock := func(calls []string) bool { return slices.Contains(calls, "lock.lock") }

				It("releases the lock of its pass that lands after the stop", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					hooks.set(lcHookFns{
						before: func(_ context.Context, calls []string) {
							if isLock(calls) {
								cancel()
							}
						},
						late: isLock,
					})
					processWithin(actx)
					hooks.set(lcHookFns{})
					Expect(lcWriteCalls(c, "lc.0")).To(HaveExactElements("rgw.lc_set_entry", "lock.lock", "lock.unlock"),
						"the spec's entry, then the late lock and its release; the backoff's later tries, on the ended context, send nothing")
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
					Expect(entryOf(":k:1")).To(Equal(uninitial(":k:1")))
				})

				It("ends within its stop bound when the unlock after a lock that lands late never returns", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					hooks.set(lcHookFns{
						before: func(_ context.Context, calls []string) {
							if isLock(calls) {
								cancel()
							}
						},
						late:  isLock,
						hangs: func(calls []string) bool { return slices.Contains(calls, "lock.unlock") },
					})
					processWithin(actx)
					hooks.set(lcHookFns{})
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(ConsistOf(HaveField("Cookie", "lc_thrd: 0")),
						"the unlock never landed; the lock lapses after rgw_lc_lock_max_time")
				})

				It("releases a lock that lands but answers ETIMEDOUT, and takes it at the next try", func(ctx SpecContext) {
					timeouts := 0
					hooks.set(lcHookFns{timedOut: func(calls []string) bool {
						if !isLock(calls) {
							return false
						}
						timeouts++
						return timeouts == 1
					}})
					hw.process(ctx)
					hooks.set(lcHookFns{})
					Expect(rec.take()).To(Equal([]string{":k:1"}))
					Expect(entryOf(":k:1").Status).To(Equal(rgwcls.LCStatusComplete))
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
				})

				It("leaves no lock when every try lands but answers ETIMEDOUT", func(ctx SpecContext) {
					hooks.set(lcHookFns{timedOut: isLock})
					hw.process(ctx)
					hooks.set(lcHookFns{})
					Expect(rec.take()).To(BeEmpty())
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
				})

				DescribeTable("sends no unlock after a lock the OSD refused",
					func(ctx SpecContext, cookie string) {
						Expect(pool(ctx).LockExclusive(ctx, "lc.0", lcLockName, cookie, "", time.Hour, 0)).To(Succeed())
						var sent []string
						hooks.set(lcHookFns{before: func(_ context.Context, calls []string) { sent = append(sent, calls...) }})
						hw.process(ctx)
						hooks.set(lcHookFns{})
						Expect(sent).To(Equal(slices.Repeat([]string{"lock.lock"}, lcLockTries)), "the backoff's tries alone")
						Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(ConsistOf(HaveField("Cookie", cookie)))
					},
					Entry("EBUSY, another holder's", "lc_thrd: 1 of another gateway"),
					Entry("EEXIST, its own cookie's", "lc_thrd: 0"),
				)

				DescribeTable("releases the relock after its bucket that lands past the bound",
					func(ctx SpecContext, stopped bool) {
						actx, cancel := context.WithCancel(ctx)
						defer cancel()
						rec.during = func(context.Context, *lcWorker, lcClaim) error {
							if stopped {
								cancel()
							}
							hooks.set(lcHookFns{late: isLock})
							return nil
						}
						processWithin(actx)
						hooks.set(lcHookFns{})
						Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
						Expect(entryOf(":k:1").Status).To(Equal(rgwcls.LCStatusProcessing))
					},
					Entry("stopped during the bucket", true),
					Entry("still running", false),
				)

				It("records failed and ends within its unlock's bound when the unlock never returns", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					rec.during = func(context.Context, *lcWorker, lcClaim) error {
						cancel()
						hooks.set(lcHookFns{hangs: func(calls []string) bool { return slices.Contains(calls, "lock.unlock") }})
						return nil
					}
					processWithin(actx)
					hooks.set(lcHookFns{})
					Expect(entryOf(":k:1")).To(Equal(rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusFailed}))
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(ConsistOf(HaveField("Cookie", "lc_thrd: 0")),
						"the unlock left in flight; the lock lapses after rgw_lc_lock_max_time")
				})

				It("releases its lock on a bound of its own when recording failed used up the first", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					rec.during = func(context.Context, *lcWorker, lcClaim) error {
						cancel()
						hooks.set(lcHookFns{after: func(octx context.Context, calls []string) {
							if slices.Contains(calls, "rgw.lc_set_entry") {
								<-octx.Done() // a slow cluster: the write lands as the bound of a second runs out
							}
						}})
						return nil
					}
					processWithin(actx)
					hooks.set(lcHookFns{})
					Expect(entryOf(":k:1").Status).To(Equal(rgwcls.LCStatusFailed))
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty(), "the unlock had its own bound")
				})

				It("unlocks on lcUnlockTimeout while it runs, before the bucket and between buckets", func(ctx SpecContext) {
					var bounds []time.Duration
					hooks.set(lcHookFns{before: func(octx context.Context, calls []string) {
						if slices.Contains(calls, "lock.unlock") {
							d, ok := octx.Deadline()
							Expect(ok).To(BeTrue(), "the unlock runs on a bounded context")
							bounds = append(bounds, time.Until(d))
						}
					}})
					hw.process(ctx)
					hooks.set(lcHookFns{})
					Expect(bounds).To(HaveExactElements(
						BeNumerically("~", lcUnlockTimeout, time.Second),
						BeNumerically("~", lcUnlockTimeout, time.Second),
					))
					Expect(entryOf(":k:1").Status).To(Equal(rgwcls.LCStatusComplete))
				})

				It("unlocks within its stop bound when the stop lands while it holds the lock between buckets", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					sets := 0
					hooks.set(lcHookFns{
						after: func(_ context.Context, calls []string) {
							if slices.Contains(calls, "rgw.lc_set_entry") {
								if sets++; sets == 2 { // the claim, then the post-state: the bucket is done
									cancel()
								}
							}
						},
						hangs: func(calls []string) bool { return sets == 2 && slices.Contains(calls, "lock.unlock") },
					})
					processWithin(actx)
					hooks.set(lcHookFns{})
					Expect(entryOf(":k:1").Status).To(Equal(rgwcls.LCStatusComplete))
				})

				It("unlocks within its stop bound when the stop lands between the claim's first read back and the bucket", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					var claimed, headStored, stopped bool
					hooks.set(lcHookFns{
						after: func(_ context.Context, calls []string) {
							switch {
							case slices.Contains(calls, "rgw.lc_set_entry"):
								claimed = true
							case claimed && slices.Contains(calls, "rgw.lc_put_head"):
								headStored = true
							case headStored && !stopped && slices.Contains(calls, "read"): // the claim's first read back
								stopped = true
								cancel()
							}
						},
						hangs: func(calls []string) bool { return stopped && slices.Contains(calls, "lock.unlock") },
					})
					processWithin(actx)
					hooks.set(lcHookFns{})
					Expect(rec.take()).To(Equal([]string{":k:1"}), "the bucket pass, reached past the unlock")
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(ConsistOf(HaveField("Cookie", "lc_thrd: 0")),
						"the unlock left in flight; the lock lapses after rgw_lc_lock_max_time")
				})

				It("records a pass that returned on its own though the stop lands at its relock", func(ctx SpecContext) {
					actx, cancel := context.WithCancel(ctx)
					defer cancel()
					rec.during = func(context.Context, *lcWorker, lcClaim) error {
						hooks.set(lcHookFns{before: func(_ context.Context, calls []string) {
							if slices.Contains(calls, "lock.lock") {
								cancel()
							}
						}})
						return nil
					}
					hw.process(actx)
					hooks.set(lcHookFns{})
					Expect(entryOf(":k:1")).To(Equal(rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusComplete}))
					Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
				})

				DescribeTable("records failed when the stop lands between the claim and its first read back",
					func(ctx SpecContext, at string) {
						actx, cancel := context.WithCancel(ctx)
						defer cancel()
						hooks.set(lcHookFns{after: func(_ context.Context, calls []string) {
							if slices.Contains(calls, at) {
								cancel()
							}
						}})
						hw.process(actx)
						hooks.set(lcHookFns{})
						Expect(rec.take()).To(BeEmpty(), "no bucket pass")
						Expect(entryOf(":k:1")).To(Equal(rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusFailed}))
						Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty())
					},
					Entry("at the claim's write", "rgw.lc_set_entry"),
					Entry("at the head's write", "rgw.lc_put_head"),
				)
			})
		})

		It("reclaimed from a stalled worker stops it at its claim's read back, with no post-state", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":k:1"))
			entered := make(chan struct{})
			var lost error
			rec.during = func(ctx context.Context, w *lcWorker, cl lcClaim) error {
				if w != second {
					close(entered)
					<-release
					lost = w.claimHeld(ctx, cl)
					return lost
				}
				return nil
			}
			done := make(chan struct{})
			go func() {
				defer close(done)
				w.process(ctx)
			}()
			Eventually(entered).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(BeClosed())
			clock.advance(21 * time.Second)
			second.process(ctx)
			reclaimed := rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusComplete}
			Expect(entryOf(":k:1")).To(Equal(reclaimed))
			c.ResetCounters()
			close(release)
			Eventually(done).WithTimeout(lcSoon).WithPolling(time.Millisecond).Should(BeClosed())
			Expect(lost).To(MatchError(errLCClaimLost), "the bucket pass's read back at its next page")
			Expect(entryOf(":k:1")).To(Equal(reclaimed))
			Expect(lcWriteCalls(c, "lc.0")).To(Equal([]string{"lock.lock", "lock.unlock"}), "the lock taken again and released, and nothing written")
			Expect(c.Locks(lcSpecPool, lcSpecNS, "lc.0", lcLockName)).To(BeEmpty(), "the lock it took again released")
		})

		It("is read back as lost once reset, removed or reclaimed", func(ctx SpecContext) {
			setEntry(ctx, uninitial(":k:1"))
			mine := lcClaim{entry: rgwcls.LCEntry{Bucket: ":k:1", StartTime: now(), Status: rgwcls.LCStatusProcessing}}
			setEntry(ctx, mine.entry)
			Expect(w.claimHeld(ctx, mine)).To(Succeed())
			setEntry(ctx, rgwcls.LCEntry{Bucket: ":k:1", StartTime: now() + 30, Status: rgwcls.LCStatusProcessing})
			Expect(w.claimHeld(ctx, mine)).To(MatchError(errLCClaimLost))
			setEntry(ctx, uninitial(":k:1"))
			Expect(w.claimHeld(ctx, mine)).To(MatchError(errLCClaimLost))
			Expect(lcRmEntry(ctx, pool(ctx), "lc.0", mine.entry)).To(Succeed())
			Expect(w.claimHeld(ctx, mine)).To(MatchError(errLCClaimLost))
		})
	})

	It("processes every bucket once a day with two workers on two RADOS clients over many shards", func(ctx SpecContext) {
		s.opts.lcMaxObjs, s.opts.lcWorkTime = 8, lcWorkTime{endHour: 23, endMinute: 59}
		s2 := newLCWorkerStore(lcOtherClient(ctx, c), 8)
		s2.opts = s.opts
		realWaits := sleepCtx
		ws.sleep, ws.perm = realWaits, rand.Perm
		ws2 := newLCWorkers(s2, rec)
		ws2.now, ws2.loc, ws2.sleep, ws2.perm = clock.now, lcIST, realWaits, rand.Perm
		var keys []string
		for i := range 60 {
			key := fmt.Sprintf(":bucket-%02d:m", i)
			keys = append(keys, key)
			setEntry(ctx, uninitial(key))
		}
		rec.during = func(context.Context, *lcWorker, lcClaim) error {
			runtime.Gosched() // let the other worker take the shard meanwhile
			return nil
		}
		for day := range 3 {
			var wg sync.WaitGroup
			wg.Go(func() { ws.worker(0).process(ctx) })
			wg.Go(func() { ws2.worker(0).process(ctx) })
			wg.Wait()
			Expect(rec.take()).To(ConsistOf(keys), "day %d", day)
			for _, k := range keys {
				Expect(entryOf(k)).To(Equal(rgwcls.LCEntry{Bucket: k, StartTime: now(), Status: rgwcls.LCStatusComplete}), "day %d", day)
			}
			clock.advance(24 * time.Hour)
		}
	})
})
