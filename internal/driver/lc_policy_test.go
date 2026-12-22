package driver_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// lcSeen is what this gateway has handled of another gateway's write when its
// worker goes on.
type lcSeen int

const (
	// lcSeenNotify is the write's cache notify.
	lcSeenNotify lcSeen = iota
	// lcSeenNothing leaves the record cached before the write, as when a
	// worker is resumed after a stop.
	lcSeenNothing
	// lcSeenWatchLost is the loss of the watch the notify would have come
	// through, in place of the notify.
	lcSeenWatchLost
)

var _ = Describe("the lifecycle pass on a bucket another gateway changes", func() {
	const control = "ceph-objectstore.rgw.control"
	var (
		c     *fakerados.Cluster
		clk   *specClock
		s     *driver.Store // the gateway whose worker runs, its cache on
		other *driver.Store
		h     *driver.LCHarness
		logs  *syncBuffer
	)
	open := func(ctx context.Context, slots int) {
		GinkgoHelper()
		kv := map[string]string{
			"rgw_lc_debug_interval": "10", "rgw_lc_max_objs": "1", "rgw_lc_max_wp_worker": strconv.Itoa(slots),
		}
		for _, st := range []**driver.Store{&s, &other} {
			var err error
			*st, err = driver.Open(ctx, c, conf(kv), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			DeferCleanup((*st).Close)
			driver.SetClock(*st, clk.Now)
		}
		h = s.LCHarnessForTest(clk.Now)
		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan error, 1)
		go func() { done <- driver.WatchControlForTest(runCtx, s) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done).WithTimeout(10 * time.Second).WithPolling(time.Millisecond).Should(Receive())
		})
		Eventually(logs.String).WithTimeout(5*time.Second).WithPolling(time.Millisecond).
			Should(ContainSubstring("all control watches registered"), "the metadata cache on")
	}
	BeforeEach(func() {
		c = newPutCluster()
		editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			p.PeriodConfig.BucketQuota = meta.Quota{MaxSize: -1, MaxObjects: -1}
		})
		clk = &specClock{t: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
		c.SetClock(clk.Now)
		logs = &syncBuffer{}
		DeferCleanup(driver.CaptureLog(logs))
	})
	record := func(ctx context.Context, st *driver.Store) *op.BucketRecord {
		GinkgoHelper()
		rec, err := st.GetBucket(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		return rec
	}
	create := func(ctx context.Context, flags uint32, rule lifecycle.Rule) *op.BucketRecord {
		GinkgoHelper()
		rec, err := s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "b", Owner: attrsOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(attrsOwner, "Alice"))}, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		rec.Info.Flags |= flags
		Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
		Expect(s.PutBucketAttrs(ctx, record(ctx, s), map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
		rec = record(ctx, s)
		Expect(s.SetEntry(ctx, rec)).To(Succeed())
		return rec
	}
	put := func(ctx context.Context, rec *op.BucketRecord, name string, attrs map[string][]byte) {
		GinkgoHelper()
		a := attrsWithACL(attrsOwner)
		maps.Copy(a, attrs)
		key := meta.ObjKey{Name: name}
		if rec.Info.VersioningEnabled() {
			key.Instance = meta.NewInstance()
		}
		_, err := s.PutObject(ctx, rec, key, strings.NewReader("v"), op.PutParams{Attrs: a, Size: 1})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
	}
	upload := func(ctx context.Context, st *driver.Store, rec *op.BucketRecord, name string) *op.Upload {
		GinkgoHelper()
		up, err := st.CreateUpload(ctx, rec, meta.ObjKey{Name: name}, op.UploadParams{
			Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
		})
		Expect(err).NotTo(HaveOccurred())
		return up
	}
	// held is every version and multipart meta object of the bucket as listed.
	held := func(ctx context.Context) []string {
		GinkgoHelper()
		settle(s)
		out := []string{}
		for _, p := range []op.ListObjectsParams{
			{MaxKeys: 1000, ListVersions: true}, {MaxKeys: 1000, NS: meta.NSMultipart, NameFilter: meta.IsMultipartMeta},
		} {
			res, err := other.ListObjects(ctx, record(ctx, other), p)
			Expect(err).NotTo(HaveOccurred())
			for _, e := range res.Entries {
				out = append(out, fmt.Sprintf("%s[%s] marker=%t class=%s", e.Key.Name, e.Key.Instance, e.DeleteMarker, e.StorageClass))
			}
		}
		return out
	}
	pass := func(ctx context.Context) {
		GinkgoHelper()
		settle(s)
		h.Pass(ctx)
		settle(s)
	}
	// change makes the other gateway's write with this gateway having handled
	// seen of it, and checks that its cache is stale only for lcSeenNothing.
	change := func(ctx context.Context, seen lcSeen, write func(rec *op.BucketRecord) error) {
		GinkgoHelper()
		before := record(ctx, s).Version
		if seen != lcSeenNotify {
			for i := range 8 {
				c.FailNotify(control, "", "notify."+strconv.Itoa(i), 1000, radosclient.ErrTimedOut)
			}
		}
		Expect(write(record(ctx, other))).To(Succeed())
		if seen == lcSeenWatchLost {
			for i := range 8 {
				c.BreakWatches(control, "", "notify."+strconv.Itoa(i), errors.New("watch timed out"))
			}
			Eventually(logs.String).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).
				Should(ContainSubstring("a control watch is no longer registered"))
		}
		if seen == lcSeenNothing {
			Expect(record(ctx, s).Version).To(Equal(before), "this gateway's cache still holds the old record")
		} else {
			Expect(record(ctx, s).Version).NotTo(Equal(before), "this gateway reads the new record")
		}
	}
	withdraw := func(ctx context.Context) func(rec *op.BucketRecord) error {
		return func(rec *op.BucketRecord) error { return other.PutBucketAttrs(ctx, rec, nil, []string{op.AttrLC}) }
	}
	replace := func(ctx context.Context) func(rec *op.BucketRecord) error {
		return func(rec *op.BucketRecord) error {
			return other.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(expireRule("expire", "other/"))}, nil)
		}
	}
	// onceAt runs do at the nth time the pass reaches step.
	onceAt := func(step driver.LCStep, nth int, do func(ctx context.Context)) *int {
		var mu sync.Mutex
		n := new(int)
		h.SetHook(func(ctx context.Context, at driver.LCStep, _ meta.ObjKey) {
			defer GinkgoRecover()
			mu.Lock()
			defer mu.Unlock()
			if at != step {
				return
			}
			if *n++; *n == nth {
				do(ctx)
			}
		})
		return n
	}

	for _, w := range []struct {
		name  string
		write func(ctx context.Context) func(rec *op.BucketRecord) error
	}{
		{"withdraws its policy", withdraw}, {"replaces its policy by one that expires nothing", replace},
	} {
		DescribeTable("removes nothing more of a page once another gateway "+w.name,
			func(ctx SpecContext, step driver.LCStep, seen lcSeen) {
				open(ctx, 1)
				rec := create(ctx, 0, expireRule("expire", ""))
				for i := range 20 {
					put(ctx, rec, fmt.Sprintf("k%02d", i), nil)
				}
				clk.Advance(lcDay)
				onceAt(step, 6, func(ctx context.Context) { change(ctx, seen, w.write(ctx)) })
				pass(ctx)
				Expect(held(ctx)).To(HaveLen(15), "five of 20 were removed before the policy went")
			},
			Entry("before the object's read again, its notify handled", driver.LCStepDecided, lcSeenNotify),
			Entry("before the object's read again, nothing of it handled", driver.LCStepDecided, lcSeenNothing),
			Entry("before the object's read again, the watch's loss handled", driver.LCStepDecided, lcSeenWatchLost),
			Entry("after the object's read again, its notify handled", driver.LCStepReread, lcSeenNotify),
			Entry("after the object's read again, nothing of it handled", driver.LCStepReread, lcSeenNothing),
			Entry("after the object's read again, the watch's loss handled", driver.LCStepReread, lcSeenWatchLost),
		)
	}

	DescribeTable("takes no other action under a policy another gateway withdrew, nothing of which it has handled",
		func(ctx SpecContext, flags uint32, rule lifecycle.Rule, step driver.LCStep, fill func(ctx context.Context, rec *op.BucketRecord)) {
			open(ctx, 1)
			rule.ID, rule.Status = "rule", "Enabled"
			rec := create(ctx, flags, rule)
			fill(ctx, rec)
			clk.Advance(lcDay)
			before := held(ctx)
			n := onceAt(step, 1, func(ctx context.Context) { change(ctx, lcSeenNothing, withdraw(ctx)) })
			pass(ctx)
			Expect(*n).To(Equal(1), "the actions that came to their check: the one the change met, the others dropped")
			Expect(held(ctx)).To(Equal(before))
			key := ":b:" + rec.Info.Bucket.Marker
			Expect(lcEntries(c)).To(HaveKeyWithValue(key, rgwcls.LCEntry{Bucket: key, StartTime: uint64(clk.Now().Unix()), Status: rgwcls.LCStatusFailed})) //nolint:gosec // a time_t after the epoch
		},
		Entry("a delete marker over a current version", uint32(meta.BucketVersioned), lifecycle.Rule{Expiration: lifecycle.Expiration{Days: "1"}}, driver.LCStepReread,
			func(ctx context.Context, rec *op.BucketRecord) { put(ctx, rec, "a", nil); put(ctx, rec, "b", nil) }),
		Entry("the removal of a noncurrent version", uint32(meta.BucketVersioned), lifecycle.Rule{NoncurExpiration: lifecycle.Expiration{Days: "1"}}, driver.LCStepReread,
			func(ctx context.Context, rec *op.BucketRecord) {
				for range 3 {
					put(ctx, rec, "a", nil)
				}
			}),
		Entry("the removal of an expired delete marker", uint32(meta.BucketVersioned),
			lifecycle.Rule{DMExpiration: true}, driver.LCStepReread,
			func(ctx context.Context, rec *op.BucketRecord) {
				for _, k := range []string{"a", "b"} {
					_, err := s.DeleteObject(ctx, rec, meta.ObjKey{Name: k}, op.DeleteParams{MarkerOwner: attrsOwner})
					Expect(err).NotTo(HaveOccurred())
				}
			}),
		Entry("a transition", uint32(0), lifecycle.Rule{Transitions: map[string]lifecycle.Transition{"COLD": {Days: "1", StorageClass: "COLD"}}},
			driver.LCStepReread, func(ctx context.Context, rec *op.BucketRecord) { put(ctx, rec, "a", nil); put(ctx, rec, "b", nil) }),
		Entry("the abort of a multipart upload", uint32(0), lifecycle.Rule{MPExpiration: lifecycle.Expiration{Days: "1"}}, driver.LCStepUpload,
			func(ctx context.Context, rec *op.BucketRecord) { upload(ctx, s, rec, "a"); upload(ctx, s, rec, "b") }),
	)

	It("aborts no upload when the bucket's record cannot be read again", func(ctx SpecContext) {
		open(ctx, 1)
		rec := create(ctx, 0, lifecycle.Rule{ID: "rule", Status: "Enabled", MPExpiration: lifecycle.Expiration{Days: "1"}})
		upload(ctx, s, rec, "a")
		upload(ctx, s, rec, "b")
		clk.Advance(lcDay)
		n := onceAt(driver.LCStepUpload, 1, func(context.Context) {
			c.FailNextRead(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID(), syscall.EIO)
		})
		pass(ctx)
		Expect(*n).To(Equal(1), "the failed read ends the pass, and the other upload is dropped")
		Expect(held(ctx)).To(HaveLen(2))
		Expect(logs.String()).To(ContainSubstring("lifecycle could not read the bucket's record again; the expired multipart upload stays"))
	})

	It("aborts an upload with the record it read again, taking its size off the new owner's quota once another gateway gave the bucket away", func(ctx SpecContext) {
		open(ctx, 1)
		rec := create(ctx, 0, lifecycle.Rule{ID: "rule", Status: "Enabled", MPExpiration: lifecycle.Expiration{Days: "1"}})
		up := upload(ctx, other, record(ctx, other), "a")
		_, err := other.PutPart(ctx, up, 1, strings.NewReader("part"), op.PutParams{Size: 4})
		Expect(err).NotTo(HaveOccurred())
		settle(other)
		Expect(driver.ModifiedBucketsForTest(s)).To(BeEmpty(), "the abort's adjustment is this gateway's first")
		clk.Advance(lcDay)
		bob := meta.UserOwner(meta.UserID{ID: "bob"})
		onceAt(driver.LCStepUpload, 1, func(ctx context.Context) {
			change(ctx, lcSeenNothing, func(rec *op.BucketRecord) error {
				rec.Info.Owner = bob
				return other.PutBucketInfo(ctx, rec)
			})
		})
		pass(ctx)
		Expect(held(ctx)).To(BeEmpty())
		Expect(driver.ModifiedBucketsForTest(s)).To(Equal(map[string]meta.Owner{driver.BucketStatsKeyForTest(rec): bob}))
	})

	DescribeTable("checks the lock of a bucket whose object lock another gateway enabled, nothing of which it has handled",
		func(ctx SpecContext, flags uint32, rule lifecycle.Rule, puts, want int) {
			open(ctx, 1)
			rule.ID, rule.Status = "rule", "Enabled"
			rec := create(ctx, flags, rule)
			retained := map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: clk.Now().Add(time.Hour)})}
			for range puts {
				put(ctx, rec, "free", nil)
				put(ctx, rec, "retained", retained)
			}
			clk.Advance(lcDay)
			onceAt(driver.LCStepReread, 1, func(ctx context.Context) {
				change(ctx, lcSeenNothing, func(rec *op.BucketRecord) error {
					rec.Info.Flags |= meta.BucketObjLockEnabled
					return other.PutBucketInfo(ctx, rec)
				})
			})
			pass(ctx)
			left := held(ctx)
			Expect(left).To(HaveLen(want))
			Expect(strings.Count(strings.Join(left, "\n"), "retained[")).To(Equal(puts), "decided on a record with no lock, and kept")
		},
		Entry("on a current object", uint32(0), lifecycle.Rule{Expiration: lifecycle.Expiration{Days: "1"}}, 1, 1),
		Entry("on a noncurrent version", uint32(meta.BucketVersioned), lifecycle.Rule{NoncurExpiration: lifecycle.Expiration{Days: "1"}}, 2, 3),
	)

	It("keeps retained null data, writing no null delete marker over it, on a bucket whose object lock another gateway enabled, nothing of which it has handled", func(ctx SpecContext) {
		open(ctx, 1)
		rec := create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, expireRule("expire", ""))
		put(ctx, rec, "free", nil)
		put(ctx, rec, "retained", map[string][]byte{
			meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: clk.Now().Add(time.Hour)}),
		})
		clk.Advance(lcDay)
		onceAt(driver.LCStepReread, 1, func(ctx context.Context) {
			change(ctx, lcSeenNothing, func(rec *op.BucketRecord) error {
				rec.Info.Flags |= meta.BucketObjLockEnabled
				return other.PutBucketInfo(ctx, rec)
			})
		})
		pass(ctx)
		Expect(held(ctx)).To(HaveExactElements(HavePrefix("free[] marker=true"), HavePrefix("retained[] marker=false")))
	})

	It("completes at most one action a pool slot once the policy is withdrawn, those past their check of it", func(ctx SpecContext) {
		const slots = 3
		open(ctx, slots)
		rec := create(ctx, 0, expireRule("expire", ""))
		for i := range 20 {
			put(ctx, rec, fmt.Sprintf("k%02d", i), nil)
		}
		clk.Advance(lcDay)
		var past sync.WaitGroup
		past.Add(slots)
		withdrawn := make(chan struct{})
		var mu sync.Mutex
		n := 0
		h.SetHook(func(_ context.Context, at driver.LCStep, _ meta.ObjKey) {
			if at != driver.LCStepRechecked {
				return
			}
			mu.Lock()
			n++
			first := n <= slots
			mu.Unlock()
			if first {
				past.Done()
				<-withdrawn
			}
		})
		settle(s)
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.Pass(ctx)
		}()
		all := make(chan struct{})
		go func() {
			past.Wait()
			close(all)
		}()
		Eventually(all).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeClosed(), "every slot past its check")
		change(ctx, lcSeenNothing, withdraw(ctx))
		close(withdrawn)
		Eventually(done).WithTimeout(10*time.Second).WithPolling(time.Millisecond).Should(BeClosed(), "the pass")
		Expect(held(ctx)).To(HaveLen(20-slots), "the slots' own removals and no more")
	})

	It("leaves its cached record as it was, for the notify to drop", func(ctx SpecContext) {
		open(ctx, 1)
		rec := create(ctx, 0, expireRule("expire", ""))
		put(ctx, rec, "k", nil)
		clk.Advance(lcDay)
		onceAt(driver.LCStepReread, 1, func(ctx context.Context) { change(ctx, lcSeenNothing, withdraw(ctx)) })
		pass(ctx)
		Expect(held(ctx)).To(HaveLen(1))
		Expect(bytes.Equal(record(ctx, s).Attrs[op.AttrLC], rec.Attrs[op.AttrLC])).To(BeTrue())
	})
})
