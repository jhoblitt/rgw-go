//go:build integration

package integration_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"golang.org/x/sync/errgroup"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// lcWorkersUser owns the lifecycle workers' buckets. Its name and keys are
// fixed, so a run that stopped partway leaves it for the next run to remove
// first.
const lcWorkersUser = "lifecycle-workers"

var lcWorkersKey = keyPair{access: "LCWORKERSEXAMPLE0001", secret: "lcWorkersExampleKey" + strings.Repeat("0", 20) + "1"}

const (
	// lcListPage is the entries a worker lists at once, both gateways'
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L380 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L380 at v20.2.4).
	lcListPage = 1000
	// lcWatchTimeout is osd_client_watch_timeout's default, after which an
	// OSD drops the watch of a client it has not heard from; the client's
	// last word may be some seconds older than the stop. It is also
	// osd_default_notify_timeout's, the longest a notify waits for one.
	lcWatchTimeout = 30 * time.Second
	// lcLongDay is a lifecycle day no spec outlasts: a worker makes one pass
	// and keeps its claim to it throughout.
	lcLongDay = time.Hour
)

// lcPast is a date an expiration by date has passed, so that what it names
// is due whatever its age.
var lcPast = time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)

// lcExpireNow is an enabled rule that expires every current object under
// prefix at once.
func lcExpireNow(id, prefix string) s3types.LifecycleRule {
	return s3types.LifecycleRule{
		ID: aws.String(id), Status: s3types.ExpirationStatusEnabled,
		Filter:     &s3types.LifecycleRuleFilter{Prefix: aws.String(prefix)},
		Expiration: &s3types.LifecycleExpiration{Date: aws.Time(lcPast)},
	}
}

// lcKeys is n keys under prefix, in the order a listing has them.
func lcKeys(prefix string, n int) []string {
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("%s%04d", prefix, i)
	}
	return keys
}

// putKeys writes body to each of keys in bucket through g.
func putKeys(ctx context.Context, g vGateway, bucket string, keys []string, body string) {
	GinkgoHelper()
	eg, ctx := errgroup.WithContext(ctx)
	eg.SetLimit(16)
	for _, k := range keys {
		eg.Go(func() error {
			_, err := g.s3.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(k), Body: strings.NewReader(body)})
			return err
		})
	}
	Expect(eg.Wait()).To(Succeed(), "writing %d keys to %s through %s", len(keys), bucket, g.name)
}

// currentKeys is the keys ListObjectsV2 of bucket serves through g.
func currentKeys(ctx context.Context, g vGateway, bucket string) []string {
	GinkgoHelper()
	keys := []string{}
	p := awss3.NewListObjectsV2Paginator(g.s3, &awss3.ListObjectsV2Input{Bucket: aws.String(bucket)})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		Expect(err).NotTo(HaveOccurred(), "listing %s through %s", bucket, g.name)
		for _, o := range out.Contents {
			keys = append(keys, aws.ToString(o.Key))
		}
	}
	return keys
}

// lcWorkerBucket is a bucket of g's, which endLCSpec removes.
func lcWorkerBucket(ctx context.Context, g vGateway, versioning s3types.BucketVersioningStatus) (string, meta.BucketID) {
	GinkgoHelper()
	bucket, id := lcGateBucket(ctx, g)
	if versioning != "" {
		setVersioning(ctx, g, bucket, versioning)
	}
	return bucket, id
}

// withdrawPolicy stops name's worker in the middle of a page, changes the
// bucket's configuration through radosgw, by replacing it or deleting it,
// resumes the worker and records what it then does. rgw-go's is held to it.
//
// A worker stopped in the middle of a page holds decisions made on a
// configuration a client then takes away. rgw-go reads the bucket's record
// again before each action, so once it runs again it may finish the action
// each pool slot had begun, and no other. This does not show that it reads
// past its metadata cache, which the change reaches within milliseconds of
// the worker's waking: after a short stop by the notify that waited for it,
// after one past osd_client_watch_timeout by the OSD's word that the watch is
// gone, which turns the cache off. withdrawUnannounced shows that.
// radosgw's worker reads the configuration once a pass
// (docs/ceph-upstream-bugs.md, "radosgw's lifecycle pass acts on the bucket
// record it loaded at its start").
func withdrawPolicy(ctx context.Context, gateways map[string]vGateway, name string, long, replace bool) {
	GinkgoHelper()
	w, r := gateways[wpOtherGateway(name)], gateways["radosgw"]
	bucket, id := lcWorkerBucket(ctx, w, "")
	putKeys(ctx, w, bucket, lcKeys("due/", 600), "x")
	Expect(putLifecycle(ctx, w, bucket, []s3types.LifecycleRule{lcExpireNow("due", "due/")})).To(Succeed())
	stored := bucketAttrs(ctx, bucket)[op.AttrLC]
	Expect(stored).NotTo(BeEmpty(), "the stored configuration")
	entry := lcReader(ctx, id)

	const slots = 3
	before := lcWatchers(ctx)
	started := time.Now()
	worker := startLCWorker(ctx, name, lcWorkerRun{day: lcLongDay, workers: 1, slots: slots, stops: []lcStop{{sig: syscall.SIGSTOP, acts: 30}}}, id)
	worker.awaitStop(ctx, 1)
	claimed := entry.read(ctx, Default)
	Expect(claimed.Status).To(Equal(rgwcls.LCStatusProcessing), "the stopped worker's claim")

	if long {
		By("waiting until the OSDs drop the stopped worker's watches")
		Eventually(func() map[string]string {
			now := lcWatchers(ctx)
			maps.DeleteFunc(now, func(c, _ string) bool { _, ok := before[c]; return ok })
			return now
		}).WithContext(ctx).WithTimeout(3*lcWatchTimeout).WithPolling(time.Second).
			Should(BeEmpty(), "waiting for the stopped worker's watches of notify.0 to go")
	}
	By("changing the configuration through radosgw")
	// radosgw answers once every watcher has acknowledged the change
	// or the notify timed out, and the stopped worker does not.
	answered := make(chan error, 1)
	go func() {
		if replace {
			answered <- putLifecycle(ctx, r, bucket, []s3types.LifecycleRule{lcExpireNow("due", "none/")})
		} else {
			answered <- deleteLifecycle(ctx, r, bucket)
		}
	}()
	Eventually(func() []byte { return bucketAttrs(ctx, bucket)[op.AttrLC] }).
		WithContext(ctx).WithTimeout(20*time.Second).WithPolling(100*time.Millisecond).
		ShouldNot(Equal(stored), "waiting for radosgw to store the change")
	if long {
		Eventually(answered).WithContext(ctx).WithTimeout(time.Minute).Should(Receive(BeNil()), "radosgw's answer to the change")
	}
	present := currentKeys(ctx, r, bucket)
	Expect(len(present)).To(BeNumerically(">", 100), "the objects the stopped worker had left")

	worker.Signal(ctx, syscall.SIGCONT)
	ran := time.Since(started)
	if !long {
		Eventually(answered).WithContext(ctx).WithTimeout(time.Minute).Should(Receive(BeNil()), "radosgw's answer to the change")
	}
	worker.awaitLog(ctx, "the woken worker's pass to end", func([]byte) bool { return worker.passesEnded() > 0 })
	if !long && name == "rgw-go" {
		Expect(worker.logged("a control watch is no longer registered")).To(BeZero(),
			"watches lost within %s of the worker's start, so this entry is no other than the long one; the host was too slow for it", ran)
	}

	left := currentKeys(ctx, r, bucket)
	removed := len(present) - len(left)
	after := "none"
	if es := lcEntries(ctx, id); len(es) > 0 {
		after = fmt.Sprintf("%+v", entry.read(ctx, Default))
	}
	AddReportEntry("withdrawn policy", fmt.Sprintf("%s: long %t, %d objects undecided, %d removed after waking; entry %+v, then %s",
		name, long, len(present), removed, claimed, after))
	if name == "radosgw" {
		return
	}
	Expect(removed).To(BeNumerically("<=", slots), "objects removed under a policy no longer there, against the %d actions that could have begun", slots)
	if replace {
		Expect(entry.read(ctx, Default)).To(Equal(rgwcls.LCEntry{Bucket: claimed.Bucket}), "the entry the replacement set")
	} else {
		expectNoLCEntry(ctx, id, "after the withdrawn pass")
	}
}

// withdrawUnannounced has rgw-go's worker meet a policy withdrawn with no
// word of it: its watches hold, no notify comes, and the bucket's lifecycle
// entry is still its claim. A gateway that dies while it deletes a
// configuration leaves that. It writes the bucket's record, then notifies the
// other gateways' caches
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/services/svc_sys_obj_cache.cc#L331-L346 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_sys_obj_cache.cc#L331-L346 at v20.2.4),
// then removes the entry
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2677-L2690 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2744-L2757 at v20.2.4).
// No signal lands between the first two reliably, so the spec takes the
// configuration off the stored record itself. The worker's cached record
// still has it, and only a read past the cache keeps the objects.
func withdrawUnannounced(ctx context.Context, gateways map[string]vGateway) {
	GinkgoHelper()
	r := gateways["radosgw"]
	bucket, id := lcWorkerBucket(ctx, r, "")
	putKeys(ctx, r, bucket, lcKeys("due/", 600), "x")
	Expect(putLifecycle(ctx, r, bucket, []s3types.LifecycleRule{lcExpireNow("due", "due/")})).To(Succeed())
	entry := lcReader(ctx, id)

	const slots = 3
	// Far enough into its pass for its watches, which it registers meanwhile.
	worker := startLCWorker(ctx, "rgw-go", lcWorkerRun{day: lcLongDay, workers: 1, slots: slots, stops: []lcStop{{sig: syscall.SIGSTOP, acts: 100}}}, id)
	worker.awaitStop(ctx, 1)
	claimed := entry.read(ctx, Default)
	Expect(claimed.Status).To(Equal(rgwcls.LCStatusProcessing), "the stopped worker's claim")
	Expect(worker.logged("all control watches registered")).To(Equal(1), "whether the worker's metadata cache is on")

	wop := radosclient.NewWriteOp()
	wop.RmXattr(op.AttrLC)
	_, err := pool(ctx, store.ZoneParams().DomainRoot).Write(ctx, id.InstanceOID(), wop, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred(), "taking the configuration off %s's record", bucket)
	present := currentKeys(ctx, r, bucket)
	Expect(len(present)).To(BeNumerically(">", 100), "the objects the stopped worker had left")

	worker.Signal(ctx, syscall.SIGCONT)
	worker.awaitLog(ctx, "the woken worker's pass to end", func([]byte) bool { return worker.passesEnded() > 0 })
	Expect(worker.logged("a control watch is no longer registered")).To(BeZero(),
		"watches lost, which turns the worker's metadata cache off; the host was too slow for this spec's schedule")

	removed := len(present) - len(currentKeys(ctx, r, bucket))
	after := entry.read(ctx, Default)
	AddReportEntry("withdrawn unannounced", fmt.Sprintf("rgw-go: %d objects undecided, %d removed after waking; entry %+v, then %+v",
		len(present), removed, claimed, after))
	Expect(removed).To(BeNumerically("<=", slots), "objects removed under a policy no longer there, against the %d actions that could have begun", slots)
	Expect(after).To(Equal(rgwcls.LCEntry{Bucket: claimed.Bucket, StartTime: claimed.StartTime, Status: rgwcls.LCStatusFailed}),
		"the worker's own claim, which it records as failed")
	// The dead gateway's delete, made again, brings every cache up to date.
	Expect(deleteLifecycle(ctx, r, bucket)).To(Succeed(), "DeleteBucketLifecycle through radosgw")
}

// The lifecycle workers' specs run a gateway's lifecycle worker over buckets
// the other gateway wrote, and set one gateway's worker against the other's.
// The deployed gateways serve every request and their own workers stay off;
// the workers are processes of the spec's, which it can stop, resume and kill
// (lcWorker). A spec's buckets are the only ones with a lifecycle
// configuration while it runs.
var _ = Describe("the lifecycle workers", Ordered, ContinueOnFailure, Label("integration", "rgw-go", "phase2", "lifecycle"), func() {
	var gateways map[string]vGateway

	BeforeAll(func(ctx SpecContext) {
		removeUserFixtures(ctx, lcWorkersUser)
		DeferCleanup(removeUserFixtures, lcWorkersUser)
		createUser(ctx, lcWorkersUser, lcWorkersKey)
		gateways = newVGateways(lcWorkersKey)
	})

	// Registered first, it runs once the spec's workers are killed.
	BeforeEach(func(ctx SpecContext) {
		DeferCleanup(endLCSpec, gateways["rgw-go"], lcWatchers(ctx), NodeTimeout(3*time.Minute))
	})

	DescribeTable("acts on no policy withdrawn while the worker is stopped",
		func(ctx SpecContext, long, replace bool) { withdrawPolicy(ctx, gateways, "rgw-go", long, replace) },
		Entry("deleted within the watch timeout", false, false, SpecTimeout(4*time.Minute)),
		Entry("deleted past the watch timeout", true, false, SpecTimeout(4*time.Minute)),
		Entry("replaced within the watch timeout", false, true, SpecTimeout(4*time.Minute)),
		Entry("replaced past the watch timeout", true, true, SpecTimeout(4*time.Minute)),
	)

	It("acts on no policy withdrawn by a gateway that died before it told the others", func(ctx SpecContext) {
		withdrawUnannounced(ctx, gateways)
	}, SpecTimeout(3*time.Minute))

	// A stopped rgw-go worker whose session another gateway's has reclaimed
	// finds that out at its next listing page: it may finish the page it was
	// on, each of whose actions reads its object again, and acts on no later
	// one, and it leaves the entry to its new owner. Its pass is by then also
	// past its stop time, a lifecycle day after its start, which alone would
	// end it at that page; only the claim keeps it off the entry. Both workers list
	// unordered, so the page is known by its size and not by its keys.
	// radosgw is stopped too once it owns the entry, so that what the entry
	// and the bucket then show is rgw-go's doing.
	DescribeTable("stops at the next page when its session was reclaimed while it was stopped",
		func(ctx SpecContext, midPage bool) {
			const (
				day   = 12 * time.Second
				total = lcListPage + 200
			)
			radosgw := gateways["radosgw"]
			bucket, id := lcWorkerBucket(ctx, radosgw, s3types.BucketVersioningStatusEnabled)
			putKeys(ctx, radosgw, bucket, lcKeys("due/", total), "x")
			Expect(putLifecycle(ctx, radosgw, bucket, []s3types.LifecycleRule{lcExpireNow("due", "due/")})).To(Succeed())
			entry := lcReader(ctx, id)

			// It stops again at its pass's end, before a later pass of its
			// own can find the session radosgw's worker then holds expired.
			run := lcWorkerRun{day: day, workers: 1, stops: []lcStop{{sig: syscall.SIGSTOP, acts: 20}, {sig: syscall.SIGSTOP}}}
			if !midPage {
				// It waits between the pages, for less than radosgw's
				// worker needs to reclaim its session.
				run.delay, run.stops[0].acts = 2*day, lcListPage
			}
			// The keys a worker has expired have a second version, a marker.
			expired := func() int { return len(listVersions(ctx, radosgw, bucket, 1000)) - total }
			stale := startLCWorker(ctx, "rgw-go", run, id)
			stale.awaitStop(ctx, 1)
			lost := entry.read(ctx, Default)
			Expect(lost.Status).To(Equal(rgwcls.LCStatusProcessing), "the stopped worker's claim")
			before := expired()
			if midPage {
				Expect(before).To(BeNumerically("<", lcListPage), "the entries rgw-go acted on before it was stopped")
			} else {
				Expect(before).To(Equal(lcListPage), "the entries rgw-go acted on before it waited for its second page")
			}

			By("letting radosgw's worker reclaim the session, and stopping it")
			owner := startLCWorker(ctx, "radosgw", lcWorkerRun{day: day, workers: 1, slots: 1, stops: []lcStop{{sig: syscall.SIGSTOP, acts: 5}}}, id)
			owner.awaitStop(ctx, 1)
			held := entry.read(ctx, Default)
			Expect(held.Status).To(Equal(rgwcls.LCStatusProcessing), "radosgw's claim, which it had completed before it was stopped")
			Expect(held.StartTime).To(BeNumerically(">", lost.StartTime+uint64(2*day/time.Second)), "when radosgw claimed the entry rgw-go had claimed")
			owner.awaitLog(ctx, "radosgw's log of its claim", radosgwClaimed.Match)
			both := expired()

			stale.Signal(ctx, syscall.SIGCONT)
			stale.awaitStop(ctx, 2)

			all, after := stale.acts(), expired()
			AddReportEntry("stale claim", fmt.Sprintf("rgw-go: %d actions before it was stopped, %d after waking; claim %d, radosgw's %d with %d actions",
				before, after-both, lost.StartTime, held.StartTime, both-before))
			Expect(len(all)).To(BeNumerically("<=", lcListPage), "the entries rgw-go acted on, all of the one page it had listed")
			if midPage {
				Expect(after).To(BeNumerically(">", both), "the page rgw-go went on with")
			} else {
				Expect(after).To(Equal(both), "what rgw-go did after waking between two pages")
			}
			Expect(entry.read(ctx, Default)).To(Equal(held), "radosgw's claim after the stale worker's pass")
			Expect(string(stale.log())).To(ContainSubstring("lifecycle claim no longer this worker's; recording nothing"), "rgw-go's log")
			markers := map[string]int{}
			for _, v := range listVersions(ctx, radosgw, bucket, 1000) {
				if v.Marker {
					markers[v.Key]++
				}
			}
			Expect(slices.Collect(maps.Values(markers))).To(HaveEach(1), "the delete markers each key has")
			Expect(len(markers)).To(BeNumerically("<", total), "the keys expired, some of which neither worker reached")
			stale.Kill()
			owner.Kill()
			expectBucketCheckClean(ctx, bucket)
		},
		Entry("in the middle of a page", true, SpecTimeout(5*time.Minute)),
		Entry("between two pages", false, SpecTimeout(5*time.Minute)),
	)

	// A worker killed in the middle of a bucket leaves its claim: the other
	// gateway's worker leaves the bucket alone until the session expires, two
	// lifecycle days on, and then does what is left. The configuration has
	// two rules and the victim waits after the first one's page, where it is
	// killed.
	DescribeTable("reclaims a bucket whose worker was killed once its session has expired, and not before",
		func(ctx SpecContext, victim string) {
			const day = 12 * time.Second
			survivor := wpOtherGateway(victim)
			w := gateways[survivor]
			bucket, id := lcWorkerBucket(ctx, w, "")
			first, second, kept := lcKeys("a/", 5), lcKeys("b/", 5), lcKeys("keep/", 2)
			putKeys(ctx, w, bucket, slices.Concat(first, second, kept), "x")
			Expect(putLifecycle(ctx, w, bucket, []s3types.LifecycleRule{lcExpireNow("a", "a/"), lcExpireNow("b", "b/")})).To(Succeed())
			entry := lcReader(ctx, id)

			startHeir := prepareLCWorker(ctx, survivor, lcWorkerRun{day: day, workers: 1}, id)
			began := uint64(time.Now().Unix()) //nolint:gosec // after 1970
			dying := startLCWorker(ctx, victim, lcWorkerRun{day: day, workers: 1, delay: time.Minute, stops: []lcStop{{sig: syscall.SIGKILL, acts: len(first)}}}, id)
			dying.awaitStop(ctx, 1)
			claim := entry.read(ctx, Default)
			Expect(claim.Status).To(Equal(rgwcls.LCStatusProcessing), "the entry the killed worker left")
			Expect(claim.StartTime).To(BeNumerically(">=", began), "when %s claimed the entry, which the other gateway counts its session from", victim)
			Expect(currentKeys(ctx, w, bucket)).To(Equal(slices.Concat(second, kept)), "what the killed worker left")

			heir := startHeir(ctx)
			expires := claim.StartTime + uint64(2*day/time.Second)
			Expect(time.Now().Unix()).To(BeNumerically("<", expires), "the survivor started after the session expired, so it could not be seen to wait")
			samples := 0
			var got rgwcls.LCEntry
			Eventually(func(gm Gomega) uint32 {
				got = entry.read(ctx, gm)
				if got.StartTime == claim.StartTime {
					samples++
					if got.Status != rgwcls.LCStatusProcessing {
						StopTrying(fmt.Sprintf("the killed worker's entry changed within its session: %+v", got)).Now()
					}
				} else if got.StartTime <= expires {
					StopTrying(fmt.Sprintf("the survivor claimed the entry at %d, and the session of %d holds until %d", got.StartTime, claim.StartTime, expires)).Now()
				}
				return got.Status
			}).WithContext(ctx).WithTimeout(6*day).WithPolling(20*time.Millisecond).
				Should(Equal(rgwcls.LCStatusComplete), "waiting for the survivor to reclaim the entry and complete it")

			Expect(currentKeys(ctx, w, bucket)).To(Equal(kept), "what the survivor left")
			keysOf := func(w *lcWorker) []string {
				keys := []string{}
				for _, a := range w.acts() {
					Expect(a.bucket).To(Equal(bucket), "the bucket %s acted on", w.name)
					keys = append(keys, a.key)
				}
				slices.Sort(keys)
				return keys
			}
			Expect(keysOf(dying)).To(Equal(first), "the keys %s removed before it was killed", victim)
			Expect(keysOf(heir)).To(Equal(second), "the keys %s removed", survivor)
			AddReportEntry("crash", fmt.Sprintf("%s killed in its session of %d; %s's claim %d, %d samples of the dead session, day %s",
				victim, claim.StartTime, survivor, got.StartTime, samples, day))
			Expect(samples).To(BeNumerically(">", 0), "samples of the dead worker's session")
		},
		Entry("rgw-go killed, radosgw reclaims", "rgw-go", SpecTimeout(4*time.Minute)),
		Entry("radosgw killed, rgw-go reclaims", "radosgw", SpecTimeout(4*time.Minute)),
	)

	DescribeTable("applies every kind of rule to what the other gateway wrote",
		func(ctx SpecContext, name string) {
			const day = 5 * time.Second
			w := gateways[wpOtherGateway(name)]
			versioned := s3types.BucketVersioningStatusEnabled
			set := func(bucket string, rules ...s3types.LifecycleRule) {
				GinkgoHelper()
				Expect(putLifecycle(ctx, w, bucket, rules)).To(Succeed(), "PutBucketLifecycleConfiguration of %s through %s", bucket, w.name)
			}
			rule := func(id string) s3types.LifecycleRule {
				return s3types.LifecycleRule{ID: aws.String(id), Status: s3types.ExpirationStatusEnabled, Filter: &s3types.LifecycleRuleFilter{Prefix: aws.String("")}}
			}

			By("writing what each kind of rule acts on through " + w.name)
			plain, plainID := lcWorkerBucket(ctx, w, "")
			putKeys(ctx, w, plain, []string{"due/1", "due/2", "keep/1"}, "x")

			current, currentID := lcWorkerBucket(ctx, w, versioned)
			due := putKey(ctx, w, current, "due/1", []byte("x"))
			keep := putKey(ctx, w, current, "keep/1", []byte("x"))

			noncurrent, noncurrentID := lcWorkerBucket(ctx, w, versioned)
			var versions []string
			for i := range 4 {
				versions = append(versions, putKey(ctx, w, noncurrent, "k", []byte{byte('0' + i)}))
			}

			lone, loneID := lcWorkerBucket(ctx, w, versioned)
			under := putKey(ctx, w, lone, "covered", []byte("x"))
			for _, k := range []string{"covered", "lone"} {
				_, err := w.s3.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(lone), Key: aws.String(k)})
				Expect(err).NotTo(HaveOccurred(), "DeleteObject of %s through %s", k, w.name)
			}

			uploads, uploadsID := lcWorkerBucket(ctx, w, "")
			up, err := w.s3.CreateMultipartUpload(ctx, &awss3.CreateMultipartUploadInput{Bucket: aws.String(uploads), Key: aws.String("u")})
			Expect(err).NotTo(HaveOccurred(), "CreateMultipartUpload through %s", w.name)
			_, err = w.s3.UploadPart(ctx, &awss3.UploadPartInput{
				Bucket: aws.String(uploads), Key: aws.String("u"), UploadId: up.UploadId, PartNumber: aws.Int32(1), Body: strings.NewReader(strings.Repeat("u", 5<<20)),
			})
			Expect(err).NotTo(HaveOccurred(), "UploadPart through %s", w.name)

			moved, movedID := lcWorkerBucket(ctx, w, "")
			bodies := map[string][]byte{"small": []byte("small"), "large": compressibleBody(9<<20, 31)}
			for k, b := range bodies {
				putKey(ctx, w, moved, k, b)
			}

			suspended, suspendedID := lcWorkerBucket(ctx, w, versioned)
			older := putKey(ctx, w, suspended, "k", []byte("older"))
			newer := putKey(ctx, w, suspended, "k", []byte("newer"))
			setVersioning(ctx, w, suspended, s3types.BucketVersioningStatusSuspended)

			set(plain, lcExpireNow("due", "due/"))
			set(current, lcExpireNow("due", "due/"))
			r := rule("noncurrent")
			r.NoncurrentVersionExpiration = &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(1), NewerNoncurrentVersions: aws.Int32(1)}
			set(noncurrent, r)
			r = rule("lone")
			r.Expiration = &s3types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)}
			set(lone, r)
			r = rule("uploads")
			r.AbortIncompleteMultipartUpload = &s3types.AbortIncompleteMultipartUpload{DaysAfterInitiation: aws.Int32(1)}
			set(uploads, r)
			r = rule("moved")
			r.Transitions = []s3types.Transition{{Date: aws.Time(lcPast), StorageClass: "LUKEWARM"}}
			set(moved, r)
			set(suspended, lcExpireNow("due", ""))
			ids := []meta.BucketID{plainID, currentID, noncurrentID, loneID, uploadsID, movedID, suspendedID}
			written := uint64(time.Now().Unix()) //nolint:gosec // after 1970

			By("running " + name + "'s worker until a pass over each bucket has completed that began a day after")
			startLCWorker(ctx, name, lcWorkerRun{day: day}, ids...)
			for _, id := range ids {
				entry := lcReader(ctx, id)
				Eventually(func(gm Gomega) {
					e := entry.read(ctx, gm)
					gm.Expect(e.StartTime).To(BeNumerically(">", written+uint64(day/time.Second)+1), "the pass's start")
					gm.Expect(e.Status).To(Equal(rgwcls.LCStatusComplete), "the pass's result")
				}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(100*time.Millisecond).
					Should(Succeed(), "waiting for a completed pass over %s", id.Name)
			}

			By("reading what it left through both gateways")
			for _, g := range gateways {
				Expect(currentKeys(ctx, g, plain)).To(Equal([]string{"keep/1"}), "the expired bucket through %s", g.name)
			}
			ls := expectSameVersions(ctx, gateways, current)
			Expect(ls).To(HaveLen(3), "the versioned bucket's versions: %+v", ls)
			Expect(ls[0]).To(And(HaveField("Key", "due/1"), HaveField("Marker", true), HaveField("Latest", true)), "the marker over the expired version")
			Expect(ls[1]).To(And(HaveField("VersionID", due), HaveField("Latest", false)), "the expired version")
			Expect(ls[2]).To(And(HaveField("VersionID", keep), HaveField("Latest", true)), "the version no rule names")

			left := []string{}
			for _, v := range expectSameVersions(ctx, gateways, noncurrent) {
				left = append(left, v.VersionID)
			}
			Expect(left).To(Equal([]string{versions[3], versions[2]}), "the current version and the one newer noncurrent version the rule keeps")

			ls = expectSameVersions(ctx, gateways, lone)
			Expect(ls).To(HaveLen(2), "the versions beside the expired marker: %+v", ls)
			Expect(ls[0]).To(And(HaveField("Key", "covered"), HaveField("Marker", true)), "the marker over a version")
			Expect(ls[1].VersionID).To(Equal(under), "the version under the marker")

			for _, g := range gateways {
				out, uerr := g.s3.ListMultipartUploads(ctx, &awss3.ListMultipartUploadsInput{Bucket: aws.String(uploads)})
				Expect(uerr).NotTo(HaveOccurred(), "ListMultipartUploads through %s", g.name)
				Expect(out.Uploads).To(BeEmpty(), "the uploads left, through %s", g.name)
			}

			for k, b := range bodies {
				for _, g := range gateways {
					expectReads(ctx, g.s3, g.name, moved, k, md5Hex(b), b)
				}
				o := objectStat(ctx, moved, k)
				Expect(o.Attrs).To(HaveKeyWithValue(meta.AttrStorageClass, "LUKEWARM"), "%s's storage class", k)
				// The class whose pool both gateways then read the tail from.
				Expect(o.manifest().TailPlacement.PlacementRule).To(Equal("default-placement/LUKEWARM"), "%s's tail placement", k)
			}

			// S3 writes a null delete marker there, as rgw-go does (C-D2);
			// radosgw removes the current version and the older one is
			// current again (docs/ceph-upstream-bugs.md, "radosgw's
			// lifecycle expiration deletes the current version of a
			// versioning-suspended bucket").
			// One page, since radosgw pages past the versions under a null
			// delete marker (docs/ceph-upstream-bugs.md, "radosgw's
			// ListObjectVersions skips a key's older versions after a null
			// delete marker").
			ls = listVersions(ctx, gateways["rgw-go"], suspended, 1000)
			Expect(listVersions(ctx, gateways["radosgw"], suspended, 1000)).To(Equal(ls), "the suspended bucket's versions through both gateways")
			left = []string{}
			for _, v := range ls {
				left = append(left, v.VersionID)
			}
			AddReportEntry("suspended bucket", fmt.Sprintf("%s: versions %q before, %q after", name, []string{newer, older}, left))
			if name == "rgw-go" {
				Expect(left).To(Equal([]string{"null", newer, older}), "the suspended bucket's versions")
				Expect(ls[0].Marker).To(BeTrue(), "the null version is a delete marker")
			} else {
				Expect(left).NotTo(ContainElement(newer), "the current version radosgw's worker removed")
			}

			for _, b := range []string{plain, uploads, moved} {
				expectBucketCheckClean(ctx, b)
			}
			for _, b := range []string{current, noncurrent, lone, suspended} {
				expectBucketChecksClean(ctx, b)
			}
		},
		Entry("rgw-go's worker over radosgw's objects", "rgw-go", SpecTimeout(5*time.Minute)),
		Entry("radosgw's worker over rgw-go's objects", "radosgw", SpecTimeout(5*time.Minute)),
	)
})
