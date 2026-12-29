//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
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

var _ = Describe("the lifecycle pass on a bucket another gateway changes", cephtest.CheckCluster, func() {
	const control = "ceph-objectstore.rgw.control"
	var (
		c     *site
		clk   *specClock
		s     *driver.Store // the gateway whose worker runs, its cache on
		other *driver.Store
		h     *driver.LCHarness
		logs  *syncBuffer
		// release is the gateways' release, the cluster's when nil.
		release *denc.Release
	)
	open := func(ctx context.Context, slots int) {
		GinkgoHelper()
		kv := map[string]string{
			"rgw_lc_debug_interval": "10", "rgw_lc_max_objs": "1", "rgw_lc_max_wp_worker": strconv.Itoa(slots),
		}
		for _, st := range []**driver.Store{&s, &other} {
			var err error
			*st, err = openOn(ctx, c, kv, driver.Options{Release: release})
			Expect(err).NotTo(HaveOccurred())
			driver.SetClock(*st, clk.Now)
		}
		h = s.LCHarnessForTest(clk.Now)
		runCtx, cancel := context.WithCancel(context.WithoutCancel(ctx))
		done := make(chan error, 1)
		go func() { done <- driver.WatchControlForTest(runCtx, s) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done).WithTimeout(soon).WithPolling(time.Millisecond).Should(Receive())
		})
		Eventually(func() bool { return driver.CacheEnabledForTest(s) }).WithTimeout(soon).WithPolling(time.Millisecond).
			Should(BeTrue(), "the metadata cache on")
	}
	BeforeEach(func(ctx SpecContext) {
		c = newPutSite(ctx)
		editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
			p.PeriodConfig.BucketQuota = meta.Quota{MaxSize: -1, MaxObjects: -1}
		})
		clk = &specClock{t: time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)}
		logs, release = &syncBuffer{}, nil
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
			c.On(cephtap.Is(cephtap.KindNotify)).Every().Refuse(cephtap.ETIMEDOUT)
		}
		Expect(write(record(ctx, other))).To(Succeed())
		if seen == lcSeenWatchLost {
			// The OSD disconnects the watchers of an object that is removed.
			for oid := range c.Objects(control, "") {
				c.Remove(control, "", oid)
			}
			Eventually(func() meta.ObjVersion { return record(ctx, s).Version }).WithTimeout(soon).WithPolling(time.Millisecond).
				ShouldNot(Equal(before), "the loss of the watch empties the cache")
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

	DescribeTable("expires what carries a retention on a bucket without object lock, where no check protects it",
		func(ctx SpecContext, flags uint32, rule lifecycle.Rule, puts int, want ...string) {
			open(ctx, 1)
			rule.ID, rule.Status = "rule", "Enabled"
			rec := create(ctx, flags, rule)
			for range puts {
				put(ctx, rec, "k", map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "COMPLIANCE", RetainUntil: clk.Now().Add(30 * lcDay)})})
			}
			clk.Advance(lcDay)
			pass(ctx)
			left := held(ctx)
			Expect(left).To(HaveLen(len(want)))
			for i, w := range want {
				Expect(left[i]).To(ContainSubstring(w))
			}
		},
		Entry("a current object", uint32(0), lifecycle.Rule{Expiration: lifecycle.Expiration{Days: "1"}}, 1),
		Entry("the null version of a suspended bucket", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), lifecycle.Rule{Expiration: lifecycle.Expiration{Days: "1"}}, 1, "marker=true"),
		Entry("a noncurrent version", uint32(meta.BucketVersioned), lifecycle.Rule{NoncurExpiration: lifecycle.Expiration{Days: "1"}}, 2, "marker=false"),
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
		Eventually(all).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeClosed(), "every slot past its check")
		change(ctx, lcSeenNothing, withdraw(ctx))
		close(withdrawn)
		Eventually(done).WithTimeout(soon).WithPolling(time.Millisecond).Should(BeClosed(), "the pass")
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

	// versions is the instances of k as listed, newest first, a delete marker
	// as "DM" and the null version as "".
	versions := func(ctx context.Context) []string {
		GinkgoHelper()
		settle(s)
		settle(other)
		res, err := other.ListObjects(ctx, record(ctx, other), op.ListObjectsParams{MaxKeys: 1000, ListVersions: true})
		Expect(err).NotTo(HaveOccurred())
		out := []string{}
		for _, e := range res.Entries {
			if e.DeleteMarker {
				out = append(out, "DM")
				continue
			}
			out = append(out, e.Key.Instance)
		}
		return out
	}
	version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
	// putK writes k's version instance through the other gateway.
	putK := func(ctx context.Context, instance string) {
		GinkgoHelper()
		_, err := other.PutObject(ctx, record(ctx, other), version(instance), strings.NewReader("v"), op.PutParams{Attrs: attrsWithACL(attrsOwner), Size: 1})
		Expect(err).NotTo(HaveOccurred())
		settle(other)
		clk.Advance(time.Second)
	}
	// delK removes k's version instance through the other gateway, or writes a
	// delete marker for none.
	delK := func(ctx context.Context, instance string) {
		GinkgoHelper()
		_, err := other.DeleteObject(ctx, record(ctx, other), version(instance), op.DeleteParams{MarkerOwner: attrsOwner})
		Expect(err).NotTo(HaveOccurred())
		settle(other)
	}
	noncurrent := func(newer string) lifecycle.Rule {
		return lifecycle.Rule{ID: "noncurrent", Status: "Enabled", NoncurExpiration: lifecycle.Expiration{Days: "1", NewerNoncurrent: newer}}
	}
	markers := func() lifecycle.Rule { return lifecycle.Rule{ID: "markers", Status: "Enabled", DMExpiration: true} }
	const gaveUp = "lifecycle leaves an expired version whose key other writers keep changing to a later pass"

	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %s, in the order of a key's versions", r), cephtest.On(r), func() {
			BeforeEach(func() { release = &r })

			DescribeTable("keeps a noncurrent version another gateway's delete made current",
				func(ctx SpecContext, step driver.LCStep) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, noncurrent(""))
					putK(ctx, "v1")
					putK(ctx, "v2")
					clk.Advance(lcDay)
					n := onceAt(step, 1, func(ctx context.Context) { delK(ctx, "v2") })
					pass(ctx)
					Expect(*n).To(BeNumerically(">=", 1))
					Expect(versions(ctx)).To(Equal([]string{"v1"}))
					st, err := other.StatObject(ctx, record(ctx, other), version(""))
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeTrue(), "the key still reads")
				},
				Entry("before its decision", driver.LCStepListed),
				Entry("before its read again", driver.LCStepDecided),
				Entry("after its read again, before the bucket's", driver.LCStepReread),
				Entry("after the last read, before its unlink", driver.LCStepRechecked),
			)

			DescribeTable("keeps as many noncurrent versions as NewerNoncurrentVersions names when another gateway deletes one",
				func(ctx SpecContext, step driver.LCStep) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, noncurrent("1"))
					for _, v := range []string{"v1", "v2", "v3"} {
						putK(ctx, v)
					}
					clk.Advance(lcDay)
					onceAt(step, 1, func(ctx context.Context) { delK(ctx, "v2") })
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v3", "v1"}))
				},
				Entry("before its read again", driver.LCStepDecided),
				Entry("after the last read, before its unlink", driver.LCStepRechecked),
			)

			It("removes every noncurrent version past NewerNoncurrentVersions", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, noncurrent("2"))
				for i := range 40 {
					putK(ctx, fmt.Sprintf("v%02d", i))
				}
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v39", "v38", "v37"}))
			})

			DescribeTable("counts a noncurrent version's days anew when it was current meanwhile",
				func(ctx SpecContext, flags uint32, newest string, step driver.LCStep) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, noncurrent(""))
					putK(ctx, "v1")
					change(ctx, lcSeenNotify, func(rec *op.BucketRecord) error {
						rec.Info.Flags |= flags
						return other.PutBucketInfo(ctx, rec)
					})
					putK(ctx, newest)
					clk.Advance(lcDay)
					onceAt(step, 1, func(ctx context.Context) {
						if newest == "" {
							delK(ctx, meta.NullInstance)
						} else {
							delK(ctx, newest)
						}
						next := newest
						if next != "" {
							next = "v3"
						}
						putK(ctx, next)
					})
					pass(ctx)
					Expect(versions(ctx)).To(HaveLen(2), "noncurrent since a moment ago")
					clk.Advance(lcDay)
					pass(ctx)
					Expect(versions(ctx)).To(HaveLen(1), "due once a day has passed")
				},
				Entry("before its read again", uint32(0), "v2", driver.LCStepDecided),
				Entry("after the last read, before its unlink", uint32(0), "v2", driver.LCStepRechecked),
				Entry("the null version written again under its own key, before its read again", uint32(meta.BucketVersionsSuspended), "", driver.LCStepDecided),
				Entry("the null version written again under its own key, after the last read", uint32(meta.BucketVersionsSuspended), "", driver.LCStepRechecked),
			)

			DescribeTable("removes a noncurrent version of a key only written since",
				func(ctx SpecContext, flags uint32, newest string, step driver.LCStep, tries int) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, noncurrent(""))
					putK(ctx, "v1")
					change(ctx, lcSeenNotify, func(rec *op.BucketRecord) error {
						rec.Info.Flags |= flags
						return other.PutBucketInfo(ctx, rec)
					})
					putK(ctx, newest)
					clk.Advance(lcDay)
					decided := 0
					h.SetHook(func(ctx context.Context, at driver.LCStep, _ meta.ObjKey) {
						defer GinkgoRecover()
						if at == driver.LCStepDecided {
							decided++
						}
						if at == step && decided == 1 {
							change(ctx, lcSeenNotify, func(rec *op.BucketRecord) error {
								rec.Info.Flags &^= meta.BucketVersionsSuspended
								return other.PutBucketInfo(ctx, rec)
							})
							putK(ctx, "v3")
						}
					})
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v3", newest}))
					Expect(decided).To(Equal(tries))
				},
				Entry("before its read again", uint32(0), "v2", driver.LCStepDecided, 1),
				Entry("after the last read, deciding again", uint32(0), "v2", driver.LCStepReread, 2),
			)

			It("keeps the version the OLH names though another is listed first, as after a synced link at the OLH's own epoch", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, noncurrent(""))
				putK(ctx, "v1")
				putK(ctx, "v2")
				clk.Advance(lcDay)
				oid := indexShardOID(record(ctx, other), "k")
				olh, ok := c.OLHEntry(rookIndexPool, "", oid, "k")
				Expect(ok).To(BeTrue())
				olh.Key.Instance = "v1"
				c.PutEntry(rookIndexPool, "", oid, rgwcls.OLHDataKey("k"), olh)
				n := onceAt(driver.LCStepDecided, 1, func(context.Context) {})
				pass(ctx)
				Expect(*n).To(Equal(1), "due as listed")
				Expect(versions(ctx)).To(Equal([]string{"v2", "v1"}))
			})

			It("removes a noncurrent version under an unchanged null version", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, noncurrent(""))
				putK(ctx, "v1")
				putK(ctx, "")
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{""}))
			})

			It("removes every due version of one key in one pass, one at a time", func(ctx SpecContext) {
				const slots, due = 4, 8
				open(ctx, slots)
				create(ctx, meta.BucketVersioned, noncurrent(""))
				for i := range due + 1 {
					putK(ctx, fmt.Sprintf("v%d", i))
				}
				clk.Advance(lcDay)
				var mu sync.Mutex
				decided, in, most := 0, 0, 0
				h.SetHook(func(_ context.Context, at driver.LCStep, _ meta.ObjKey) {
					mu.Lock()
					defer mu.Unlock()
					switch at { //nolint:exhaustive // the other steps are not this spec's
					case driver.LCStepDecided:
						decided++
					case driver.LCStepRechecked:
						in++
						most = max(most, in)
						mu.Unlock()
						time.Sleep(10 * time.Millisecond) // room for another slot to get here
						mu.Lock()
						in--
					}
				})
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v8"}))
				Expect(most).To(Equal(1), "slots at one key's unlink together")
				Expect(decided).To(Equal(due), "no removal refused")
			})

			DescribeTable("decides the removal on the shard a reshard moved the key to",
				func(ctx SpecContext, promote bool, want []string) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, noncurrent(""))
					putK(ctx, "v1")
					putK(ctx, "v2")
					clk.Advance(lcDay)
					onceAt(driver.LCStepRechecked, 1, func(ctx context.Context) {
						if promote {
							delK(ctx, "v2")
						}
						rec := record(ctx, other)
						oid := indexShardOID(rec, "k")
						c.BeforeWrite(rookIndexPool, "", oid, func(*cephstate.Object) {
							c.BeforeWrite(rookIndexPool, "", oid, nil)
							next := &op.BucketRecord{Info: rec.Info, Attrs: rec.Attrs}
							next.Info.Layout.Current.Gen++
							seedShards(c, next)
							c.CopyShard(rookIndexPool, "", oid, indexShardOID(next, "k"))
							seedInstance(c, next.Info, next.Attrs, meta.ObjVersion{Ver: 100, Tag: "resharded"})
							c.Remove(rookIndexPool, "", oid)
						})
					})
					pass(ctx)
					fresh, err := openOn(ctx, c, nil, driver.Options{})
					Expect(err).NotTo(HaveOccurred())
					after := record(ctx, fresh)
					Expect(after.Info.Layout.Current.Gen).To(BeEquivalentTo(1), "resharded")
					res, err := fresh.ListObjects(ctx, after, op.ListObjectsParams{MaxKeys: 10, ListVersions: true})
					Expect(err).NotTo(HaveOccurred())
					got := []string{}
					for _, e := range res.Entries {
						got = append(got, e.Key.Instance)
					}
					Expect(got).To(Equal(want))
				},
				Entry("removing one still noncurrent", false, []string{"v2"}),
				Entry("keeping one made current", true, []string{"v1"}),
			)

			It("decides again when another replay trims the key's log before the unlink", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, noncurrent(""))
				for _, v := range []string{"v1", "v2", "v3"} {
					putK(ctx, v)
				}
				clk.Advance(lcDay)
				Expect(other.UnlinkObjInstanceForTest(ctx, record(ctx, other), version("v1"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				decided := 0
				h.SetHook(func(ctx context.Context, at driver.LCStep, _ meta.ObjKey) {
					defer GinkgoRecover()
					if at == driver.LCStepDecided {
						decided++
					}
					if at == driver.LCStepRechecked && decided == 1 {
						head, err := other.ReadOLHHeadForTest(ctx, record(ctx, other), version(""))
						Expect(err).NotTo(HaveOccurred())
						Expect(other.UpdateOLHForTest(ctx, record(ctx, other), head)).To(Succeed())
					}
				})
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"v3"}))
				Expect(decided).To(Equal(2))
			})

			It("leaves a version whose key is written at every try to the next pass", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, noncurrent(""))
				putK(ctx, "v1")
				putK(ctx, "v2")
				clk.Advance(lcDay)
				tries := 0
				h.SetHook(func(ctx context.Context, at driver.LCStep, _ meta.ObjKey) {
					defer GinkgoRecover()
					if at == driver.LCStepRechecked {
						tries++
						putK(ctx, fmt.Sprintf("w%02d", tries))
					}
				})
				pass(ctx)
				Expect(tries).To(Equal(driver.LCOrderTries))
				Expect(versions(ctx)).To(ContainElement("v1"))
				Expect(logs.String()).To(ContainSubstring(gaveUp))
				h.SetHook(nil)
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(HaveLen(1), "the newest version alone")
			})

			DescribeTable("keeps a version whose key's versions cannot be read again",
				func(ctx SpecContext, rule lifecycle.Rule, reads int) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, rule)
					for _, v := range []string{"v1", "v2", "v3"} {
						putK(ctx, v)
					}
					clk.Advance(lcDay)
					oid := indexShardOID(record(ctx, other), "k")
					onceAt(driver.LCStepDecided, 1, func(context.Context) {
						n := 0
						c.BeforeRead(rookIndexPool, "", oid, func() {
							if n++; n == reads {
								c.BeforeRead(rookIndexPool, "", oid, nil)
								c.FailNextRead(rookIndexPool, "", oid, syscall.EIO)
							}
						})
					})
					pass(ctx)
					Expect(logs.String()).To(ContainSubstring("lifecycle could not read an expired version's place among its key's versions again; it stays"))
					Expect(versions(ctx)).To(ContainElement("v1"))
				},
				Entry("the olh entry", noncurrent("1"), 1),
				Entry("the listing", noncurrent("1"), 2),
			)

			// unlisted leaves k a delete marker over v1, whose removal is unlinked and
			// not yet replayed, so that the marker is all a listing shows of k.
			unlisted := func(ctx context.Context, attrs map[string][]byte) {
				GinkgoHelper()
				a := attrsWithACL(attrsOwner)
				maps.Copy(a, attrs)
				_, err := other.PutObject(ctx, record(ctx, other), version("v1"), strings.NewReader("v"), op.PutParams{Attrs: a, Size: 1})
				Expect(err).NotTo(HaveOccurred())
				settle(other)
				delK(ctx, "")
				Expect(other.UnlinkObjInstanceForTest(ctx, record(ctx, other), version("v1"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
				Expect(versions(ctx)).To(Equal([]string{"DM"}))
				clk.Advance(lcDay)
			}
			stored := func(ctx context.Context, instance string) bool {
				GinkgoHelper()
				st, err := other.ReadOLHHeadForTest(ctx, record(ctx, other), version(instance))
				Expect(err).NotTo(HaveOccurred())
				return st.Exists
			}
			for _, by := range []struct {
				name string
				rule lifecycle.Rule
			}{{"ExpiredObjectDeleteMarker", markers()}, {"a current version's expiration", expireRule("expire", "")}} {
				DescribeTable("keeps a delete marker over a version stored and unlisted, by "+by.name,
					func(ctx SpecContext, recorded bool, relistAt driver.LCStep) {
						open(ctx, 1)
						create(ctx, meta.BucketVersioned, by.rule)
						unlisted(ctx, nil)
						rec := record(ctx, other)
						if recorded {
							olh, ok := c.OLHEntry(rookIndexPool, "", indexShardOID(rec, "k"), "k")
							Expect(ok).To(BeTrue())
							Expect(other.RecordUnlistedForTest(ctx, rec, []meta.ObjKey{version("v1")}, []byte(olh.Tag))).To(Succeed())
							trimOLHLog(ctx, other, rec, version(""))
						}
						if relistAt >= 0 {
							onceAt(relistAt, 1, func(ctx context.Context) {
								clk.Advance(driver.UnlistedSettle)
								n, err := other.RelistUnlistedForTest(ctx, rec)
								Expect(err).NotTo(HaveOccurred())
								Expect(n).To(Equal(1))
							})
						}
						pass(ctx)
						Expect(versions(ctx)).To(ContainElement("DM"))
						Expect(stored(ctx, "v1")).To(BeTrue())
						st, err := other.StatObject(ctx, rec, version(""))
						if err == nil {
							Expect(st.DeleteMarker || !st.Exists).To(BeTrue(), "the key still reads deleted")
						}
					},
					Entry("its removal refused and recorded", true, driver.LCStep(-1)),
					Entry("listed again before the marker's read again", true, driver.LCStepDecided),
				)
			}

			It("keeps a delete marker over a version whose logged removal the replay keeps for its legal hold", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, markers())
				unlisted(ctx, map[string][]byte{meta.AttrObjectLegalHold: encode(meta.ObjectLegalHold{Status: "ON"})})
				pass(ctx)
				Expect(versions(ctx)).To(ContainElement("DM"))
				Expect(stored(ctx, "v1")).To(BeTrue())
			})

			It("removes a delete marker once the logged removal of the last version under it is replayed", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, markers())
				unlisted(ctx, nil)
				pass(ctx)
				Expect(versions(ctx)).To(BeEmpty())
				Expect(stored(ctx, "v1")).To(BeFalse())
			})

			It("moves no version another gateway's delete made current by a noncurrent transition", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, noncurrentTo("move", "COLD"))
				putK(ctx, "v1")
				putK(ctx, "v2")
				clk.Advance(lcDay)
				onceAt(driver.LCStepListed, 2, func(ctx context.Context) { delK(ctx, "v2") })
				pass(ctx)
				left := held(ctx)
				Expect(left).To(HaveLen(1))
				Expect(left[0]).NotTo(ContainSubstring("COLD"))
			})

			DescribeTable("reads the key's order again at the cost of",
				func(ctx SpecContext, rule lifecycle.Rule, want int) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, rule)
					for _, v := range []string{"v1", "v2", "v3"} {
						putK(ctx, v)
					}
					clk.Advance(lcDay)
					oid := indexShardOID(record(ctx, other), "k")
					var from, reads int
					h.SetHook(func(_ context.Context, at driver.LCStep, _ meta.ObjKey) {
						switch at { //nolint:exhaustive // the other steps are not this spec's
						case driver.LCStepDecided:
							from = c.Reads(rookIndexPool, "", oid)
						case driver.LCStepReread:
							reads = c.Reads(rookIndexPool, "", oid) - from
						}
					})
					pass(ctx)
					Expect(reads).To(Equal(want), "beside the reads of its head and its removal")
				},
				Entry("one index read", noncurrent(""), 1),
				Entry("two with NewerNoncurrentVersions", noncurrent("1"), 2),
			)

			// The null version as the removal's target. Its head is the key's OLH
			// head, which every link and unlink of the key writes.
			DescribeTable("keeps the null version once deletes made it current",
				func(ctx SpecContext, enabled bool, newer []string, step driver.LCStep) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, noncurrent(""))
					putK(ctx, "")
					if enabled {
						change(ctx, lcSeenNotify, func(rec *op.BucketRecord) error {
							rec.Info.Flags &^= meta.BucketVersionsSuspended
							return other.PutBucketInfo(ctx, rec)
						})
					}
					for _, v := range newer {
						putK(ctx, v)
					}
					clk.Advance(lcDay)
					done := false
					h.SetHook(func(ctx context.Context, at driver.LCStep, key meta.ObjKey) {
						defer GinkgoRecover()
						if done || at != step || strings.TrimPrefix(key.Instance, meta.NullInstance) != "" {
							return
						}
						done = true
						for _, v := range slices.Backward(newer) {
							delK(ctx, v)
						}
					})
					pass(ctx)
					Expect(done).To(BeTrue())
					Expect(versions(ctx)).To(Equal([]string{""}))
				},
				Entry("on a suspended bucket, before its decision", false, []string{"v1"}, driver.LCStepListed),
				Entry("on a suspended bucket, before its read again", false, []string{"v1"}, driver.LCStepDecided),
				Entry("on a suspended bucket, after the last read", false, []string{"v1"}, driver.LCStepRechecked),
				Entry("on an enabled bucket, before its read again", true, []string{"v1"}, driver.LCStepDecided),
				Entry("on an enabled bucket, after the last read", true, []string{"v1"}, driver.LCStepRechecked),
			)

			current := func(ctx context.Context) string {
				GinkgoHelper()
				st, err := other.StatObject(ctx, record(ctx, other), version(""))
				Expect(err).NotTo(HaveOccurred())
				if !st.Exists || st.DeleteMarker {
					return "none"
				}
				return st.Key.Instance
			}

			objTags := func(v string) map[string][]byte {
				return map[string][]byte{tags.Attr: encode(tags.Set{Tags: []tags.Tag{{Key: "keep", Value: v}}})}
			}
			// asks are the rules that read the version to decide on it.
			for _, asks := range []struct {
				name   string
				flags  uint32
				filter lifecycle.Filter
			}{
				{"no filter", 0, lifecycle.Filter{}},
				{"a size filter", 0, lifecycle.Filter{SizeLT: "1000"}},
				{"a tag filter", 0, lifecycle.Filter{Tags: tags.Set{Tags: []tags.Tag{{Key: "keep", Value: "no"}}}}},
				{"object lock", meta.BucketObjLockEnabled, lifecycle.Filter{}},
			} {
				due := func(ctx context.Context, slots int, newer ...string) {
					GinkgoHelper()
					open(ctx, slots)
					rule := noncurrent("")
					rule.Filter = asks.filter
					create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended|asks.flags, rule)
					for _, v := range append([]string{""}, newer...) {
						a := attrsWithACL(attrsOwner)
						maps.Copy(a, objTags("no"))
						_, err := other.PutObject(ctx, record(ctx, other), version(v), strings.NewReader("v"), op.PutParams{Attrs: a, Size: 1})
						Expect(err).NotTo(HaveOccurred())
						settle(other)
						clk.Advance(time.Second)
					}
					clk.Advance(lcDay)
				}
				It("removes a null version beside other due versions of its key in one pass, under "+asks.name, func(ctx SpecContext) {
					due(ctx, 3, "v1", "v2", "v3")
					var once sync.Once
					handed := make(chan struct{})
					h.SetHook(func(_ context.Context, at driver.LCStep, key meta.ObjKey) {
						switch {
						case at == driver.LCStepListed && key.Instance == "":
							close(handed)
						case at == driver.LCStepRechecked:
							once.Do(func() { // the null version is decided on while this slot holds the key
								<-handed
								time.Sleep(20 * time.Millisecond)
							})
						}
					})
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v3"}))
				})
				It("removes a null version whose first try a newer write refused, under "+asks.name, func(ctx SpecContext) {
					due(ctx, 1, "v1")
					n := onceAt(driver.LCStepRechecked, 1, func(ctx context.Context) { putK(ctx, "v2") })
					pass(ctx)
					Expect(*n).To(Equal(2))
					Expect(versions(ctx)).To(Equal([]string{"v2", "v1"}))
				})
			}

			DescribeTable("decides again on what a refused try's successor reads of a null version",
				func(ctx SpecContext, filter lifecycle.Filter, attrs map[string][]byte) {
					open(ctx, 1)
					rule := noncurrent("")
					rule.Filter = filter
					create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended|meta.BucketObjLockEnabled, rule)
					a := attrsWithACL(attrsOwner)
					maps.Copy(a, objTags("no"))
					_, err := other.PutObject(ctx, record(ctx, other), version(""), strings.NewReader("v"), op.PutParams{Attrs: a, Size: 1})
					Expect(err).NotTo(HaveOccurred())
					settle(other)
					clk.Advance(time.Second)
					putK(ctx, "v1")
					clk.Advance(lcDay)
					onceAt(driver.LCStepRechecked, 1, func(ctx context.Context) {
						putK(ctx, "v2")
						// An attr write whose gateway stopped before its index
						// completion: the null version's entry is as listed.
						c.Edit(testDataPool, "", record(ctx, other).Info.Bucket.Marker+"_k", func(o *cephstate.Object) {
							maps.Copy(o.Xattrs, attrs)
						})
					})
					pass(ctx)
					Expect(versions(ctx)).To(Equal([]string{"v2", "v1", ""}))
				},
				Entry("a tag its filter no longer matches", lifecycle.Filter{Tags: tags.Set{Tags: []tags.Tag{{Key: "keep", Value: "no"}}}}, objTags("yes")),
				Entry("a legal hold", lifecycle.Filter{SizeLT: "1000"},
					map[string][]byte{meta.AttrObjectLegalHold: encode(meta.ObjectLegalHold{Status: "ON"})}),
			)

			It("moves a null version by a noncurrent transition though its key's head was written since the decision", func(ctx SpecContext) {
				open(ctx, 1)
				rule := noncurrentTo("move", "COLD")
				rule.Filter = lifecycle.Filter{SizeLT: "1000"}
				create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, rule)
				putK(ctx, "")
				putK(ctx, "v1")
				clk.Advance(lcDay)
				onceAt(driver.LCStepDecided, 1, func(ctx context.Context) { putK(ctx, "v2") })
				pass(ctx)
				Expect(held(ctx)).To(ContainElement(And(HavePrefix("k[]"), HaveSuffix("class=COLD"))))
			})

			It("marks the current null version deleted though its key's head was written since the decision", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, lifecycle.Rule{ID: "expire", Status: "Enabled", Expiration: lifecycle.Expiration{Days: "1"}, Filter: lifecycle.Filter{SizeLT: "1000"}})
				putK(ctx, "v1")
				putK(ctx, "")
				clk.Advance(lcDay)
				onceAt(driver.LCStepDecided, 1, func(ctx context.Context) { delK(ctx, "v1") })
				pass(ctx)
				Expect(current(ctx)).To(Equal("none"))
			})

			It("removes a noncurrent version whose null successor was replaced once since the listing", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, noncurrent(""))
				putK(ctx, "v1")
				putK(ctx, "")
				clk.Advance(lcDay)
				onceAt(driver.LCStepDecided, 1, func(ctx context.Context) { putK(ctx, "") })
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{""}))
			})

			// failNth fails the nth read of an object from the step on.
			failNth := func(step driver.LCStep, pool string, oid func() string, nth int) {
				onceAt(step, 1, func(context.Context) {
					n, o := 0, oid()
					c.BeforeRead(pool, "", o, func() {
						if n++; n == nth {
							c.BeforeRead(pool, "", o, nil)
							c.FailNextRead(pool, "", o, syscall.EIO)
						}
					})
				})
			}
			shardOf := func(ctx context.Context) func() string {
				return func() string { return indexShardOID(record(ctx, other), "k") }
			}
			// recordedBelow is unlisted with v1's removal recorded and its log
			// trimmed.
			recordedBelow := func(ctx context.Context, attrs map[string][]byte) *op.BucketRecord {
				GinkgoHelper()
				unlisted(ctx, attrs)
				rec := record(ctx, other)
				olh, ok := c.OLHEntry(rookIndexPool, "", indexShardOID(rec, "k"), "k")
				Expect(ok).To(BeTrue())
				Expect(other.RecordUnlistedForTest(ctx, rec, []meta.ObjKey{version("v1")}, []byte(olh.Tag))).To(Succeed())
				trimOLHLog(ctx, other, rec, version(""))
				return rec
			}
			relist := func(ctx context.Context, rec *op.BucketRecord) {
				GinkgoHelper()
				clk.Advance(driver.UnlistedSettle)
				n, err := other.RelistUnlistedForTest(ctx, rec)
				Expect(err).NotTo(HaveOccurred())
				Expect(n).To(Equal(1))
			}
			const unread = "lifecycle could not read an expired version's place among its key's versions again; it stays"

			It("keeps a delete marker when the records of the key's unlisted versions cannot be read", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, markers())
				rec := recordedBelow(ctx, nil)
				failNth(driver.LCStepDecided, rookIndexPool, func() string { return driver.UnlistedOIDForTest(&rec.Info) }, 1)
				pass(ctx)
				Expect(logs.String()).To(ContainSubstring(unread))
				Expect(versions(ctx)).To(Equal([]string{"DM"}))
			})

			It("keeps a delete marker when a recorded version below it cannot be read", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, markers())
				rec := recordedBelow(ctx, nil)
				failNth(driver.LCStepDecided, testDataPool, func() string { return rec.Info.Bucket.Marker + "_" + version("v1").OID() }, 1)
				pass(ctx)
				Expect(logs.String()).To(ContainSubstring(unread))
				Expect(versions(ctx)).To(Equal([]string{"DM"}))
			})

			It("keeps a delete marker when the key's versions cannot be listed", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, markers())
				delK(ctx, "")
				clk.Advance(lcDay)
				failNth(driver.LCStepDecided, rookIndexPool, shardOf(ctx), 4) // the marker twice, the olh entry, the listing
				pass(ctx)
				Expect(logs.String()).To(ContainSubstring(unread))
				Expect(versions(ctx)).To(Equal([]string{"DM"}))
			})

			It("moves no version whose place among its key's versions cannot be read", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, noncurrentTo("move", "COLD"))
				putK(ctx, "v1")
				putK(ctx, "")
				clk.Advance(lcDay)
				at := 0
				h.SetHook(func(_ context.Context, step driver.LCStep, key meta.ObjKey) {
					if step != driver.LCStepDecided || key.Instance != "v1" || at != 0 {
						return
					}
					at++
					n, oid := 0, shardOf(ctx)()
					c.BeforeRead(rookIndexPool, "", oid, func() {
						if n++; n == 2 { // the olh entry, the listing
							c.BeforeRead(rookIndexPool, "", oid, nil)
							c.FailNextRead(rookIndexPool, "", oid, syscall.EIO)
						}
					})
				})
				pass(ctx)
				Expect(logs.String()).To(ContainSubstring("lifecycle could not read the place of an object due for transition"))
				Expect(held(ctx)).NotTo(ContainElement(ContainSubstring("COLD")))
			})

			// The delete of v1 is in none of the three reads: it is logged after
			// the OLH entry is read, recorded only once a replay keeps v1, and has
			// taken v1 off the listing.
			It("keeps a delete marker when a delete of the version below it is logged between the reads of its place", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, markers())
				rec := recordedBelow(ctx, map[string][]byte{meta.AttrObjectLegalHold: encode(meta.ObjectLegalHold{Status: "ON"})})
				unlinked := 0
				onceAt(driver.LCStepDecided, 1, func(ctx context.Context) {
					relist(ctx, rec)
					Expect(versions(ctx)).To(Equal([]string{"DM", "v1"}))
					oid := driver.UnlistedOIDForTest(&rec.Info)
					c.BeforeRead(rookIndexPool, "", oid, func() {
						defer GinkgoRecover()
						c.BeforeRead(rookIndexPool, "", oid, nil)
						unlinked++
						Expect(other.UnlinkObjInstanceForTest(ctx, rec, version("v1"), driver.OLHUnlink{SkipUpdate: true})).To(Succeed())
					})
				})
				pass(ctx)
				Expect(unlinked).To(Equal(1))
				Expect(versions(ctx)).To(ContainElement("DM"))
				Expect(stored(ctx, "v1")).To(BeTrue())
			})

			const noEntry = "lifecycle leaves the versions of a key whose olh entry is missing from the bucket index"
			// lose takes k's OLH entry and version marker from the index, as
			// clear_olh does.
			lose := func(oid string) {
				GinkgoHelper()
				c.Edit(rookIndexPool, "", oid, func(o *cephstate.Object) {
					Expect(o.Omap).To(HaveKey(rgwcls.OLHDataKey("k")))
					delete(o.Omap, rgwcls.OLHDataKey("k"))
					delete(o.Omap, "k")
				})
			}
			// loseAtLink writes k's version instance and loses the entry between
			// its link and its replay's read of the log, as a clear_olh whose head
			// removal failed takes a racing writer's link: the writer's pending
			// attr stays on the head, and the write answers success.
			loseAtLink := func(ctx context.Context, instance string) {
				GinkgoHelper()
				oid, lost := shardOf(ctx)(), false
				c.BeforeRead(rookIndexPool, "", oid, func() {
					defer GinkgoRecover()
					if e, ok := c.OLHEntry(rookIndexPool, "", oid, "k"); ok && e.Key.Instance == instance && !lost {
						lost = true
						lose(oid)
					}
				})
				putK(ctx, instance)
				c.BeforeRead(rookIndexPool, "", oid, nil)
				Expect(lost).To(BeTrue())
				head, err := other.ReadOLHHeadForTest(ctx, record(ctx, other), version(""))
				Expect(err).NotTo(HaveOccurred())
				Expect(slices.Collect(maps.Keys(head.Attrs))).To(ContainElement(HavePrefix(meta.AttrOLHPendingPrefix)))
			}

			DescribeTable("leaves the versions of a key whose olh entry is missing, and says so once a pass",
				func(ctx SpecContext, rule lifecycle.Rule, atLink bool) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, rule)
					putK(ctx, "v0")
					putK(ctx, "v1")
					if atLink {
						loseAtLink(ctx, "v2")
					} else {
						putK(ctx, "v2")
						lose(shardOf(ctx)())
					}
					before := held(ctx)
					for n := range 2 {
						clk.Advance(lcDay)
						pass(ctx)
						Expect(held(ctx)).To(Equal(before))
						Expect(versions(ctx)).To(Equal([]string{"v2", "v1", "v0"}))
						Expect(strings.Count(logs.String(), noEntry)).To(Equal(n + 1))
						Expect(logs.String()).NotTo(ContainSubstring(gaveUp))
					}
				},
				Entry("under a noncurrent expiration", noncurrent(""), false),
				Entry("under a noncurrent expiration, the last writer's link taken", noncurrent(""), true),
				Entry("under a noncurrent transition", noncurrentTo("move", "COLD"), false),
				Entry("under a noncurrent transition, the last writer's link taken", noncurrentTo("move", "COLD"), true),
			)

			It("leaves a delete marker, the key's only version, whose olh entry is missing", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, markers())
				delK(ctx, "")
				lose(shardOf(ctx)())
				clk.Advance(lcDay)
				pass(ctx)
				Expect(versions(ctx)).To(Equal([]string{"DM"}))
				Expect(strings.Count(logs.String(), noEntry)).To(Equal(1))
			})

			const behind = "lifecycle leaves a version later than the one its key's olh entry names in the bucket index"
			// tiering is a current transition, and a noncurrent expiration that
			// takes a version the transition's link put behind another.
			tiering := func() lifecycle.Rule {
				rule := noncurrent("")
				rule.Transitions = map[string]lifecycle.Transition{"COLD": {Days: "1", StorageClass: "COLD"}}
				return rule
			}
			// rewritten reports whether a transition moved the head of k's version
			// instance to its class, whatever its listing says.
			rewritten := func(ctx context.Context, instance string) bool {
				GinkgoHelper()
				o := c.Object(testDataPool, "", record(ctx, other).Info.Bucket.Marker+"_"+version(instance).OID())
				Expect(o).NotTo(BeNil())
				return string(o.Xattrs[meta.AttrStorageClass]) == "COLD"
			}
			// atLink runs fn at the first init on k's OLH head after the rewrite
			// of the version instance landed: between the link's read of the OLH
			// entry and the link.
			atLink := func(ctx context.Context, headOID string, fn func()) *int {
				n := new(int)
				olhHead := record(ctx, other).Info.Bucket.Marker + "_k"
				c.AfterWrite(testDataPool, "", headOID, func() {
					if *n == 0 {
						*n++
						c.AfterWrite(testDataPool, "", headOID, nil)
						afterOLHInit(c, olhHead, fn)
					}
				})
				return n
			}

			// asRadosgws gives k's version instance, written since the entry was
			// lost and current, the epoch a radosgw's link leaves it at.
			asRadosgws := func(ctx context.Context, instance string) {
				GinkgoHelper()
				oid := shardOf(ctx)()
				olh, ok := c.OLHEntry(rookIndexPool, "", oid, "k")
				Expect(ok).To(BeTrue())
				Expect([]any{olh.Key.Instance, len(olh.PendingLog)}).To(Equal([]any{instance, 0}))
				inst := rgwcls.InstanceIndexKey(olh.Key, false)
				c.Edit(rookIndexPool, "", oid, func(o *cephstate.Object) {
					en := rgwcls.DecodeDirEntry(denc.NewDecoder(o.Omap[inst]))
					delete(o.Omap, rgwcls.ListIndexKey(olh.Key, en.VersionedEpoch))
					en.VersionedEpoch, olh.Epoch = 2, 2
					o.Omap[inst], o.Omap[rgwcls.ListIndexKey(olh.Key, 2)] = encodeAt(en, r), encodeAt(en, r)
					o.Omap[rgwcls.OLHDataKey("k")] = encodeAt(olh, r)
				})
				c.Edit(testDataPool, "", record(ctx, other).Info.Bucket.Marker+"_k", func(o *cephstate.Object) { o.Xattrs[meta.AttrOLHVer] = []byte("2") })
			}

			It("transitions no version over the one a client wrote after the key's olh entry was lost", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, tiering())
				loseAtLink(ctx, "v2")
				putK(ctx, "v3")
				Expect(current(ctx)).To(Equal("v3"))
				for n := range 3 {
					clk.Advance(lcDay)
					pass(ctx)
					Expect(current(ctx)).To(Equal("v3"))
					Expect(versions(ctx)).To(ConsistOf("v3", "v2"))
					Expect(rewritten(ctx, "v2")).To(BeFalse())
					Expect(strings.Count(logs.String(), behind)).To(Equal(n + 1))
				}
			})

			DescribeTable("transitions no noncurrent version over the one a client wrote after the key's olh entry was lost",
				func(ctx SpecContext, radosgw bool) {
					open(ctx, 1)
					create(ctx, meta.BucketVersioned, noncurrentTo("move", "COLD"))
					putK(ctx, "v0")
					putK(ctx, "v1") // linked at epoch 3
					loseAtLink(ctx, "v2")
					putK(ctx, "v3")
					if radosgw {
						asRadosgws(ctx, "v3")
					}
					for range 3 {
						clk.Advance(lcDay)
						pass(ctx)
						olh, ok := c.OLHEntry(rookIndexPool, "", shardOf(ctx)(), "k")
						Expect(ok).To(BeTrue())
						Expect(olh.Key.Instance).To(Equal("v3"))
						Expect(current(ctx)).To(Equal("v3"))
					}
					Expect(rewritten(ctx, "v1")).To(Equal(!radosgw))
					Expect(strings.Contains(logs.String(), behind)).To(Equal(radosgw))
				},
				Entry("through a radosgw, which makes the entry again at epoch 2", true),
				Entry("through rgw-go, above every version listed", false),
			)

			It("leaves a version a client replaced between the listing and a current transition's read in its class", func(ctx SpecContext) {
				open(ctx, 1)
				rule := tiering()
				rule.NoncurExpiration = lifecycle.Expiration{}
				create(ctx, meta.BucketVersioned, rule)
				putK(ctx, "v2")
				clk.Advance(lcDay)
				onceAt(driver.LCStepDecided, 1, func(ctx context.Context) { putK(ctx, "v3") })
				pass(ctx)
				Expect(current(ctx)).To(Equal("v3"))
				Expect(rewritten(ctx, "v2")).To(BeFalse())
			})

			It("links no transitioned version whose key's olh entry went between its read and the link", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, tiering())
				putK(ctx, "v2")
				clk.Advance(lcDay)
				v2Head := record(ctx, other).Info.Bucket.Marker + "_" + version("v2").OID()
				c.AfterWrite(testDataPool, "", v2Head, func() {
					defer GinkgoRecover()
					c.AfterWrite(testDataPool, "", v2Head, nil)
					lose(shardOf(ctx)())
				})
				pass(ctx)
				Expect(rewritten(ctx, "v2")).To(BeTrue())
				Expect(strings.Count(logs.String(), noEntry)).To(Equal(1))
				_, ok := c.OLHEntry(rookIndexPool, "", shardOf(ctx)(), "k")
				Expect(ok).To(BeFalse())
			})

			It("transitions no current version of a key whose olh entry is missing", func(ctx SpecContext) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, tiering())
				loseAtLink(ctx, "v2")
				clk.Advance(lcDay)
				pass(ctx)
				Expect(rewritten(ctx, "v2")).To(BeFalse())
				Expect(strings.Count(logs.String(), noEntry)).To(Equal(1))
			})

			DescribeTable("keeps a client's write that lands between a transition's read and its link, the olh entry lost with it", func(ctx SpecContext, radosgw bool) {
				open(ctx, 1)
				create(ctx, meta.BucketVersioned, tiering())
				putK(ctx, "v2")
				clk.Advance(lcDay)
				n := atLink(ctx, record(ctx, other).Info.Bucket.Marker+"_"+version("v2").OID(), func() {
					defer GinkgoRecover()
					lose(shardOf(ctx)())
					c.Edit(testDataPool, "", record(ctx, other).Info.Bucket.Marker+"_k", func(head *cephstate.Object) {
						delete(head.Xattrs, meta.AttrOLHInfo)
						head.Xattrs[meta.AttrOLHVer] = []byte("1")
					})
					putK(ctx, "v3")
					if radosgw {
						asRadosgws(ctx, "v3")
					}
				})
				pass(ctx)
				Expect(*n).To(Equal(1))
				Expect(strings.Contains(logs.String(), behind)).To(Equal(radosgw))
				Expect(current(ctx)).To(Equal("v3"))
				clk.Advance(lcDay)
				pass(ctx)
				Expect(current(ctx)).To(Equal("v3"))
			},
				Entry("through a radosgw", true),
				Entry("through rgw-go", false),
			)

			DescribeTable("keeps a client's write current that lands between a current transition's read and its link",
				func(ctx SpecContext, flags uint32, instance string, inWindow bool) {
					open(ctx, 1)
					rec := create(ctx, 0, tiering())
					if flags != 0 && instance != "" {
						change(ctx, lcSeenNotify, func(rec *op.BucketRecord) error {
							rec.Info.Flags |= flags
							return other.PutBucketInfo(ctx, rec)
						})
					}
					putK(ctx, instance)
					if flags != 0 && instance == "" {
						change(ctx, lcSeenNotify, func(rec *op.BucketRecord) error {
							rec.Info.Flags |= flags
							return other.PutBucketInfo(ctx, rec)
						})
					}
					clk.Advance(lcDay)
					headOID := rec.Info.Bucket.Marker + "_" + version(instance).OID()
					if inWindow {
						n := 0
						c.AfterWrite(testDataPool, "", headOID, func() {
							if n++; n == 1 {
								putK(ctx, "v3")
							}
						})
						defer func() { Expect(n).To(BeNumerically(">", 0)) }()
					}
					pass(ctx)
					c.AfterWrite(testDataPool, "", headOID, nil)
					if !inWindow {
						Expect(held(ctx)).To(ConsistOf(HaveSuffix("class=COLD")))
						Expect(current(ctx)).To(Equal(instance))
						return
					}
					Expect(current(ctx)).To(Equal("v3"))
					Expect(versions(ctx)).To(HaveExactElements("v3", instance))
					Expect(held(ctx)).To(ContainElement(And(HavePrefix("k["+instance+"]"), HaveSuffix("class=COLD"))))
					Expect(logs.String()).NotTo(ContainSubstring(behind))
				},
				Entry("on an enabled bucket", uint32(meta.BucketVersioned), "v2", true),
				Entry("of an object written before versioning", uint32(meta.BucketVersioned), "", true),
				Entry("none, on an enabled bucket", uint32(meta.BucketVersioned), "v2", false),
				Entry("none, of an object written before versioning", uint32(meta.BucketVersioned), "", false),
				Entry("none, on a suspended bucket", uint32(meta.BucketVersioned|meta.BucketVersionsSuspended), "", false),
				Entry("none, on a bucket never versioned", uint32(0), "", false),
			)
		})
	}
})

// trimOLHLog trims the pending log of key's OLH, as the replay that recorded
// what it names does.
func trimOLHLog(ctx context.Context, s *driver.Store, rec *op.BucketRecord, key meta.ObjKey) {
	GinkgoHelper()
	head, err := s.ReadOLHHeadForTest(ctx, rec, key)
	Expect(err).NotTo(HaveOccurred())
	idx := s.NewOLHIndexForTest(rec, key)
	olh, err := idx.GetOLH(ctx, head)
	Expect(err).NotTo(HaveOccurred())
	Expect(idx.TrimLog(ctx, head, olh.Epoch)).To(Succeed())
}
