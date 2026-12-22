//go:build integration

package integration_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	awss3 "github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// lcVersion is one entry of ListObjectVersions with its time, which
// listedVersion leaves out.
type lcVersion struct {
	Key, ID string
	Marker  bool
	Mtime   time.Time
}

// lcVersions is bucket's versions under prefix through g, each key's newest
// first, in the order of the listing: the times tell no order within a
// second, all that Tentacle's radosgw gives of them.
func lcVersions(ctx context.Context, g vGateway, bucket, prefix string) map[string][]lcVersion {
	GinkgoHelper()
	byKey := map[string][]lcVersion{}
	p := awss3.NewListObjectVersionsPaginator(g.s3, &awss3.ListObjectVersionsInput{Bucket: aws.String(bucket), Prefix: aws.String(prefix)})
	for p.HasMorePages() {
		out, err := p.NextPage(ctx)
		Expect(err).NotTo(HaveOccurred(), "ListObjectVersions of %s through %s", bucket, g.name)
		for _, v := range out.Versions {
			k := aws.ToString(v.Key)
			byKey[k] = append(byKey[k], lcVersion{Key: k, ID: aws.ToString(v.VersionId), Mtime: aws.ToTime(v.LastModified)})
		}
		for _, m := range out.DeleteMarkers {
			k := aws.ToString(m.Key)
			byKey[k] = append(byKey[k], lcVersion{Key: k, ID: aws.ToString(m.VersionId), Marker: true, Mtime: aws.ToTime(m.LastModified)})
		}
	}
	at := map[[2]string]int{}
	for i, v := range listVersions(ctx, g, bucket, 1000) {
		at[[2]string{v.Key, v.VersionID}] = i
	}
	for _, vs := range byKey {
		slices.SortFunc(vs, func(a, b lcVersion) int { return cmp.Compare(at[[2]string{a.Key, a.ID}], at[[2]string{b.Key, b.ID}]) })
	}
	return byKey
}

// lcHead is lifecycle shard oid's head as RADOS holds it.
func lcHead(ctx context.Context, oid string) rgwcls.LCHead {
	GinkgoHelper()
	rop := radosclient.NewReadOp()
	res := rgwcls.LCGetHead(rop)
	_, err := pool(ctx, store.ZoneParams().LCPool).Read(ctx, oid, rop, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred(), "reading the head of %s", oid)
	h, err := res.Result()
	Expect(err).NotTo(HaveOccurred(), "the head of %s", oid)
	return h
}

// putOnto is key's new version through g, for a goroutine or a spec.
func putOnto(ctx context.Context, g vGateway, bucket, key string) (string, error) {
	out, err := g.s3.PutObject(ctx, &awss3.PutObjectInput{Bucket: aws.String(bucket), Key: aws.String(key), Body: strings.NewReader("x")})
	if err != nil {
		return "", err
	}
	return aws.ToString(out.VersionId), nil
}

// lcRetained is a noncurrent version of key in bucket, under a legal hold
// with hold and under a GOVERNANCE retention without.
func lcRetained(ctx context.Context, g vGateway, bucket, key string, hold bool) string {
	GinkgoHelper()
	id := putKey(ctx, g, bucket, key, []byte("kept"))
	if hold {
		Expect(putLegalHold(ctx, g, bucket, key, id)).To(Succeed(), "PutObjectLegalHold of %s", key)
	} else {
		Expect(putRetention(ctx, g, bucket, key, id, s3types.ObjectLockRetentionModeGovernance, time.Now().Add(time.Hour), false)).
			To(Succeed(), "PutObjectRetention of %s", key)
	}
	putKey(ctx, g, bucket, key, []byte("newer"))
	return id
}

// lcReleaseLocks lets the user's removal take bucket's held and retained
// versions away.
func lcReleaseLocks(ctx context.Context, g vGateway, bucket string, held map[string]string) {
	for k, id := range held {
		_, err := g.s3.PutObjectLegalHold(ctx, &awss3.PutObjectLegalHoldInput{
			Bucket: aws.String(bucket), Key: aws.String(k), VersionId: aws.String(id),
			LegalHold: &s3types.ObjectLockLegalHold{Status: s3types.ObjectLockLegalHoldStatusOff},
		})
		_, derr := g.s3.DeleteObject(ctx, &awss3.DeleteObjectInput{
			Bucket: aws.String(bucket), Key: aws.String(k), VersionId: aws.String(id), BypassGovernanceRetention: aws.Bool(true),
		})
		if err = errors.Join(err, derr); err != nil {
			AddReportEntry("cleanup", fmt.Sprintf("releasing %s/%s: %v", bucket, k, err))
		}
	}
}

// lcLockBucket is a bucket of g's with object lock enabled, which endLCSpec
// removes once lcReleaseLocks has released its holds.
func lcLockBucket(ctx context.Context, g vGateway) (string, meta.BucketID) {
	GinkgoHelper()
	name := randName("lc")
	_, err := g.s3.CreateBucket(ctx, &awss3.CreateBucketInput{Bucket: aws.String(name), ObjectLockEnabledForBucket: aws.Bool(true)})
	Expect(err).NotTo(HaveOccurred(), "creating %s through %s", name, g.name)
	rec, err := store.GetBucket(ctx, "", name)
	Expect(err).NotTo(HaveOccurred(), "GetBucket %s", name)
	return name, rec.Info.Bucket
}

// lcJournal is what a spec's writer wrote: each version's key and when its
// PUT began.
type lcJournal struct {
	mu    sync.Mutex
	began map[string]time.Time
	err   error
}

// writeOver puts new versions of keys in turn, through g, until ctx ends.
func (j *lcJournal) writeOver(ctx context.Context, g vGateway, bucket string, keys []string) {
	for i := 0; ctx.Err() == nil; i++ {
		began := time.Now()
		id, err := putOnto(ctx, g, bucket, keys[i%len(keys)])
		j.mu.Lock()
		switch {
		case err == nil:
			j.began[id] = began
		case ctx.Err() == nil:
			j.err = errors.Join(j.err, err)
		}
		j.mu.Unlock()
	}
}

// The mixed lifecycle gate runs both gateways' workers on one zone for
// several lifecycle days, and kills and stalls them. It takes minutes, so
// make admin-gate leaves it to make lc-gate, by its label.
var _ = Describe("the mixed lifecycle gate", Ordered, ContinueOnFailure, Label("integration", "lc-gate", "phase2", "lifecycle"), func() {
	var gateways map[string]vGateway

	BeforeAll(func(ctx SpecContext) {
		removeUserFixtures(ctx, lcWorkersUser)
		DeferCleanup(removeUserFixtures, lcWorkersUser)
		createUser(ctx, lcWorkersUser, lcWorkersKey)
		gateways = newVGateways(lcWorkersKey)
	})

	// Registered first, it runs once the spec's workers are killed. A spec
	// can leave some 9000 versions, whose removal has passed 3 minutes in CI.
	BeforeEach(func(ctx SpecContext) {
		DeferCleanup(endLCSpec, gateways["rgw-go"], lcWatchers(ctx), NodeTimeout(8*time.Minute))
	})

	It("shares the zone's buckets between both gateways' workers, each bucket once a day", func(ctx SpecContext) {
		const (
			day  = 5 * time.Second
			days = 6
		)
		type tracked struct {
			name   string
			shard  string
			held   string
			entry  lcEntryReader
			starts []uint64
			done   map[uint64]bool
		}
		rules := []s3types.LifecycleRule{
			lcExpireNow("due", "due/"),
			{
				ID: aws.String("old"), Status: s3types.ExpirationStatusEnabled, Filter: &s3types.LifecycleRuleFilter{Prefix: aws.String("locked/")},
				NoncurrentVersionExpiration: &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(1)},
			},
		}
		var buckets []*tracked
		var ids []meta.BucketID
		for i := range 10 {
			g := gateways[[]string{"radosgw", "rgw-go"}[i%2]]
			name, id := lcLockBucket(ctx, g)
			putKeys(ctx, g, name, lcKeys("due/", 10), "x")
			b := &tracked{name: name, done: map[uint64]bool{}}
			b.held = lcRetained(ctx, g, name, "locked/k", i%4 < 2)
			DeferCleanup(func(ctx context.Context) { lcReleaseLocks(ctx, g, name, map[string]string{"locked/k": b.held}) }, NodeTimeout(time.Minute))
			buckets, ids = append(buckets, b), append(ids, id)
		}

		workers := map[string]*lcWorker{}
		for _, name := range []string{"radosgw", "rgw-go"} {
			workers[name] = startLCWorker(ctx, name, lcWorkerRun{day: day}, ids...)
		}
		// Each bucket is first claimed by the worker whose pass comes next,
		// so configurations set over more than a day fall to both.
		pace := time.NewTicker(day / 4)
		defer pace.Stop()
		shards := map[string]int{}
		for i, b := range buckets {
			Expect(putLifecycle(ctx, gateways["radosgw"], b.name, rules)).To(Succeed())
			b.entry = lcReader(ctx, ids[i])
			b.shard = b.entry.oid
			shards[b.shard]++
			<-pace.C
		}
		before := map[string]uint64{}
		for s := range shards {
			before[s] = uint64(time.Now().Unix()) //nolint:gosec // after 1970
		}

		By(fmt.Sprintf("watching every entry for %d lifecycle days", days))
		Eventually(func(gm Gomega) int {
			least := days + 1
			for _, b := range buckets {
				e := b.entry.read(ctx, gm)
				gm.Expect(e.Bucket).NotTo(BeEmpty(), "%s's entry", b.name)
				if n := len(b.starts); e.StartTime != 0 && (n == 0 || b.starts[n-1] != e.StartTime) {
					b.starts = append(b.starts, e.StartTime)
				}
				if e.Status == rgwcls.LCStatusComplete {
					b.done[e.StartTime] = true
				}
				least = min(least, len(b.done))
			}
			return least
		}).WithContext(ctx).WithTimeout((days+8)*day).WithPolling(20*time.Millisecond).
			Should(BeNumerically(">=", days), "waiting for each bucket's passes to complete %d times", days)

		claims := map[string]int{}
		for _, b := range buckets {
			for i, s := range b.starts {
				// radosgw stamps a claim with a clock reading it took before
				// it read the entry, and judges the day with a later one, so
				// a stamp can fall a second short of the day
				// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2290,
				// https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_lc.cc#L2153,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2355,
				// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_lc.cc#L2217).
				if i > 0 {
					Expect(s-b.starts[i-1]).To(BeNumerically(">=", uint64(day/time.Second)-1), "%s claimed twice in a day: %v", b.name, b.starts)
				}
				if i < len(b.starts)-1 {
					Expect(b.done).To(HaveKey(s), "%s's pass of %d, which never completed: %v", b.name, s, b.starts)
				}
			}
		}
		for _, m := range radosgwClaimed.FindAllSubmatch(workers["radosgw"].log(), -1) {
			claims[strings.Split(string(m[1]), ":")[1]]++
		}
		byRadosgw, total := 0, 0
		for _, b := range buckets {
			byRadosgw += claims[b.name]
			total += len(b.starts)
		}
		AddReportEntry("mixed workers", fmt.Sprintf("%d buckets on %d shards, %d claims, %d of them radosgw's", len(buckets), len(shards), total, byRadosgw))
		Expect(byRadosgw).To(BeNumerically(">", 0), "the claims radosgw's worker made")
		Expect(byRadosgw).To(BeNumerically("<", total), "the claims radosgw's worker made, of %d", total)

		for s, at := range before {
			// A pass over the shard clears the date until it has done.
			Eventually(func() uint64 { return lcHead(ctx, s).ShardRolloverDate }).WithContext(ctx).WithTimeout(4*day).WithPolling(100*time.Millisecond).
				Should(BeNumerically(">", at), "waiting for a pass over %s to end after its first", s)
		}
		for _, w := range workers {
			w.Kill()
		}
		for i, b := range buckets {
			due := lcVersions(ctx, gateways["radosgw"], b.name, "due/")
			Expect(due).To(HaveLen(10), "%s's expired keys", b.name)
			for k, vs := range due {
				Expect(vs).To(HaveLen(2), "%s/%s's versions: %+v", b.name, k, vs)
				Expect(vs[0].Marker).To(BeTrue(), "%s/%s's newest version is a delete marker", b.name, k)
				Expect(vs[1].Marker).To(BeFalse(), "%s/%s has one delete marker", b.name, k)
			}
			Expect(lcVersions(ctx, gateways["radosgw"], b.name, "locked/")["locked/k"]).
				To(ContainElement(HaveField("ID", b.held)), "%s's version under object lock", b.name)
			// Its three checks take seconds a bucket: one written by each gateway.
			if i < 2 {
				expectBucketChecksClean(ctx, b.name)
			}
		}
	}, SpecTimeout(8*time.Minute))

	It("keeps every version it must while workers of both gateways are killed and stalled", func(ctx SpecContext) {
		const (
			day       = 6 * time.Second
			stageKeys = 150
		)
		radosgw := gateways["radosgw"]
		bucket, id := lcLockBucket(ctx, radosgw)
		held := map[string]string{}
		for i, k := range lcKeys("locked/", 10) {
			held[k] = lcRetained(ctx, gateways[[]string{"radosgw", "rgw-go"}[i%2]], bucket, k, i%4 < 2)
		}
		DeferCleanup(func(ctx context.Context) { lcReleaseLocks(ctx, radosgw, bucket, held) }, NodeTimeout(time.Minute))
		rule := lcExpireNow("due", "")
		rule.Expiration = &s3types.LifecycleExpiration{Days: aws.Int32(1)}
		rule.NoncurrentVersionExpiration = &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(100)}
		locked := lcExpireNow("locked", "locked/")
		locked.Expiration = nil
		locked.NoncurrentVersionExpiration = &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(1)}
		due := func(prefix string) s3types.LifecycleRule {
			r := rule
			r.ID, r.Filter = aws.String(strings.TrimSuffix(prefix, "/")), &s3types.LifecycleRuleFilter{Prefix: aws.String(prefix)}
			return r
		}
		Expect(putLifecycle(ctx, radosgw, bucket, []s3types.LifecycleRule{due("exp/"), due("live/"), locked})).To(Succeed())
		entry := lcReader(ctx, id)

		live := lcKeys("live/", 20)
		journal := &lcJournal{began: map[string]time.Time{}}
		wctx, stop := context.WithCancel(ctx)
		var wg sync.WaitGroup
		wg.Go(func() { journal.writeOver(wctx, gateways["rgw-go"], bucket, live) })
		DeferCleanup(func() { stop(); wg.Wait() })

		run := lcWorkerRun{day: day, workers: 1, slots: 1}
		// takeover has name's worker claim the bucket alone and act on one of
		// a stage's keys, where sig stops it, calls interrupted, and waits
		// for the other's worker to complete a pass over the session it left.
		takeover := func(stage, name string, sig syscall.Signal, interrupted func()) (victim, heir *lcWorker) {
			GinkgoHelper()
			By(fmt.Sprintf("%s: interrupting %s's worker with %s", stage, name, sig))
			prefix := "exp/" + stage + "/"
			putKeys(ctx, radosgw, bucket, lcKeys(prefix, stageKeys), "x")
			// Every key is due before the worker starts: one it came to a
			// moment too early would pass for one it had yet to reach.
			time.Sleep(day)
			at := run
			at.stops = []lcStop{{sig: sig, acts: 1, under: prefix}, {sig: syscall.SIGSTOP}}
			victim = startLCWorker(ctx, name, at, id)
			victim.awaitStop(ctx, 1)
			claim := entry.read(ctx, Default)
			Expect(claim.Status).To(Equal(rgwcls.LCStatusProcessing), "%s's claim when it was interrupted", name)
			if interrupted != nil {
				interrupted()
			}
			heir = startLCWorker(ctx, wpOtherGateway(name), run, id)
			Eventually(func(gm Gomega) {
				e := entry.read(ctx, gm)
				gm.Expect(e.StartTime).To(BeNumerically(">", claim.StartTime+uint64(2*day/time.Second)), "the claim after %s's", name)
				gm.Expect(e.Status).To(Equal(rgwcls.LCStatusComplete), "the pass after %s's", name)
			}).WithContext(ctx).WithTimeout(2*time.Minute).WithPolling(50*time.Millisecond).
				Should(Succeed(), "waiting for a pass over the bucket %s's worker left", name)
			return victim, heir
		}

		_, heir := takeover("1", "rgw-go", syscall.SIGKILL, nil)
		heir.Kill()

		// The stalled worker has listed the stage's keys and acted on few.
		var unreached []string
		stalled, heir := takeover("2", "rgw-go", syscall.SIGSTOP, func() {
			for k, vs := range lcVersions(ctx, radosgw, bucket, "exp/2/") {
				if len(vs) == 1 {
					unreached = append(unreached, k)
				}
			}
			Expect(len(unreached)).To(BeNumerically(">", stageKeys/2), "the keys of its page the stalled worker had yet to reach")
			slices.Sort(unreached)
		})
		// With radosgw's worker dead, a marker over a version put from here
		// to the end of the stalled worker's pass is rgw-go's, and that pass
		// goes on with what it listed before the stall.
		heir.Kill()
		rewritten := map[string]string{}
		for _, k := range unreached[len(unreached)-20:] {
			v, err := putOnto(ctx, radosgw, bucket, k)
			Expect(err).NotTo(HaveOccurred(), "PutObject of %s through radosgw", k)
			rewritten[k] = v
		}
		stalled.Signal(ctx, syscall.SIGCONT)
		stalled.awaitStop(ctx, 2)
		after := lcVersions(ctx, radosgw, bucket, "exp/2/")
		for k, v := range rewritten {
			Expect(after[k][0]).To(And(HaveField("ID", v), HaveField("Marker", false)), "%s's newest version, put after the stalled worker listed the key: %+v", k, after[k])
		}
		Expect(stalled.skipped()).To(ContainElements(slices.Collect(maps.Keys(rewritten))), "the rewritten keys, each of which the stalled worker must have come to")
		passes := stalled.passesEnded()
		stalled.Signal(ctx, syscall.SIGCONT)
		stalled.awaitLog(ctx, "the stalled worker to go on to another pass", func([]byte) bool { return stalled.passesEnded() > passes+1 })
		stalled.Kill()

		_, heir = takeover("3", "radosgw", syscall.SIGKILL, nil)
		start := entry.read(ctx, Default).StartTime
		Eventually(func(gm Gomega) uint64 { return entry.read(ctx, gm).StartTime }).WithContext(ctx).WithTimeout(6*day).WithPolling(100*time.Millisecond).
			Should(BeNumerically(">", start+uint64(day/time.Second)), "waiting for two more days of the last worker")
		stop()
		wg.Wait()
		heir.Kill()
		Expect(journal.err).NotTo(HaveOccurred(), "the writer's PUTs")
		Expect(len(journal.began)).To(BeNumerically(">", len(live)), "the versions the writer put")

		markers, all := 0, lcVersions(ctx, radosgw, bucket, "")
		listed := map[string]bool{}
		for k, vs := range all {
			for i, v := range vs {
				listed[v.ID] = true
				if !v.Marker {
					continue
				}
				markers++
				Expect(i+1).To(BeNumerically("<", len(vs)), "%s's marker over nothing: %+v", k, vs)
				Expect(vs[i+1].Marker).To(BeFalse(), "%s's two markers from one expiry: %+v", k, vs)
			}
		}
		Expect(markers).To(BeNumerically(">=", 3*stageKeys), "the markers over the stages' keys")
		for v := range journal.began {
			Expect(listed).To(HaveKey(v), "a version the writer put, which no rule removes")
		}
		for k, v := range held {
			Expect(all[k]).To(ContainElement(HaveField("ID", v)), "%s's version under object lock", k)
		}
		for _, stage := range []string{"1", "2", "3"} {
			for _, k := range lcKeys("exp/"+stage+"/", stageKeys) {
				if v, ok := rewritten[k]; ok {
					Expect(all[k]).To(ContainElement(HaveField("ID", v)), "%s's version put during the stall", k)
					continue
				}
				Expect(all[k]).To(HaveLen(2), "%s's version and its one marker: %+v", k, all[k])
			}
		}
		AddReportEntry("crash and stall", fmt.Sprintf("%d versions written meanwhile, %d markers; %d of the stalled worker's %d unreached keys rewritten, none under its marker",
			len(journal.began), markers, len(rewritten), len(unreached)))
	}, SpecTimeout(12*time.Minute))

	DescribeTable("records what radosgw's worker does under a policy withdrawn while it is stopped",
		func(ctx SpecContext, long bool) { withdrawPolicy(ctx, gateways, "radosgw", long, false) },
		Entry("within the watch timeout", false, SpecTimeout(4*time.Minute)),
		Entry("past the watch timeout", true, SpecTimeout(4*time.Minute)),
	)

	// A worker stopped between its listing and its actions meets versions
	// written in the meantime. radosgw's outcomes are recorded, for
	// docs/ceph-upstream-bugs.md's "radosgw's lifecycle writes a delete
	// marker over a version put after its listing" and "radosgw's versioned
	// delete of a named version ignores unmod_since, which its lifecycle
	// relies on".
	DescribeTable("leaves alone a version written after the worker listed its key",
		func(ctx SpecContext, name string, suspend bool) {
			const day = 10 * time.Second
			g := gateways[wpOtherGateway(name)]
			keys := lcKeys("k/", 300)
			versioning := s3types.BucketVersioningStatusEnabled
			if suspend {
				versioning = ""
			}
			bucket, id := lcWorkerBucket(ctx, g, versioning)
			putKeys(ctx, g, bucket, keys, "old")
			rule := lcExpireNow("due", "k/")
			if suspend {
				// The null version, noncurrent under a version of its own
				// once versioning is on, is current again when a PUT on the
				// suspended bucket rewrites it.
				setVersioning(ctx, g, bucket, s3types.BucketVersioningStatusEnabled)
				putKeys(ctx, g, bucket, keys, "newer")
				setVersioning(ctx, g, bucket, s3types.BucketVersioningStatusSuspended)
				rule.Expiration = nil
				rule.NoncurrentVersionExpiration = &s3types.NoncurrentVersionExpiration{NoncurrentDays: aws.Int32(1)}
			}
			Expect(putLifecycle(ctx, g, bucket, []s3types.LifecycleRule{rule})).To(Succeed())

			before := lcVersions(ctx, g, bucket, "k/")
			worker := startLCWorker(ctx, name, lcWorkerRun{day: day, workers: 1, slots: 1, stops: []lcStop{{sig: syscall.SIGSTOP, acts: 10}, {sig: syscall.SIGSTOP}}}, id)
			worker.awaitStop(ctx, 1)
			// Both workers list unordered, so the keys it has not reached are
			// those that hold what they did.
			stopped := lcVersions(ctx, g, bucket, "k/")
			unreached := slices.DeleteFunc(slices.Clone(keys), func(k string) bool { return !slices.Equal(stopped[k], before[k]) })
			Expect(len(unreached)).To(BeNumerically(">", 100), "the keys the worker had yet to reach")
			rewritten := map[string]string{}
			for _, k := range unreached[len(unreached)-20:] {
				v, err := putOnto(ctx, g, bucket, k)
				Expect(err).NotTo(HaveOccurred(), "PutObject of %s through %s", k, g.name)
				rewritten[k] = v
			}
			// It stops at its pass's end, before a later one finds the new
			// versions a day old.
			worker.Signal(ctx, syscall.SIGCONT)
			worker.awaitStop(ctx, 2)

			hidden, gone := []string{}, []string{}
			after := lcVersions(ctx, g, bucket, "k/")
			for k := range rewritten {
				_, err := g.s3.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String(k)})
				if err != nil {
					hidden = append(hidden, k)
				}
				want := rewritten[k]
				if suspend {
					want = "null"
				}
				if !slices.ContainsFunc(after[k], func(v lcVersion) bool { return v.ID == want && !v.Marker }) {
					gone = append(gone, k)
				}
			}
			AddReportEntry("written after the listing", fmt.Sprintf("%s, suspended %t: of %d versions written after the listing, %d under a marker or unreadable, %d gone",
				name, suspend, len(rewritten), len(hidden), len(gone)))
			if name == "rgw-go" {
				Expect(hidden).To(BeEmpty(), "the keys whose newest version rgw-go hid")
				Expect(gone).To(BeEmpty(), "the versions rgw-go removed")
				Expect(worker.skipped()).To(ContainElements(slices.Collect(maps.Keys(rewritten))), "the rewritten keys, each of which rgw-go must have come to")
			}
		},
		Entry("rgw-go, an enabled bucket", "rgw-go", false, SpecTimeout(4*time.Minute)),
		Entry("rgw-go, a suspended bucket's null version", "rgw-go", true, SpecTimeout(4*time.Minute)),
		Entry("radosgw, an enabled bucket", "radosgw", false, SpecTimeout(4*time.Minute)),
		Entry("radosgw, a suspended bucket's null version", "radosgw", true, SpecTimeout(4*time.Minute)),
	)

	// docs/ceph-upstream-bugs.md, "radosgw's lifecycle current expiration
	// removes an object under object lock". S3 makes no such bucket, so its
	// flags are stored directly.
	DescribeTable("keeps a held version on a suspended bucket with object lock",
		func(ctx SpecContext, name string) {
			g := gateways[wpOtherGateway(name)]
			bucket, id := lcLockBucket(ctx, g)
			free := putKey(ctx, g, bucket, "free", []byte("x"))
			// Held in the PUT: a hold put later moves the head's mtime off the
			// listed one, for which rgw-go skips the version before it looks
			// at the lock (plan task C16, which adds that form here).
			put, err := g.s3.PutObject(ctx, &awss3.PutObjectInput{
				Bucket: aws.String(bucket), Key: aws.String("held"), Body: strings.NewReader("x"),
				ObjectLockLegalHoldStatus: s3types.ObjectLockLegalHoldStatusOn,
			})
			Expect(err).NotTo(HaveOccurred(), "PutObject under a legal hold through %s", g.name)
			held := aws.ToString(put.VersionId)
			DeferCleanup(func(ctx context.Context) { lcReleaseLocks(ctx, g, bucket, map[string]string{"held": held}) }, NodeTimeout(time.Minute))
			Expect(putLifecycle(ctx, g, bucket, []s3types.LifecycleRule{lcExpireNow("due", "")})).To(Succeed())
			rec, err := store.GetBucketInstance(ctx, id)
			Expect(err).NotTo(HaveOccurred(), "GetBucketInstance %s", bucket)
			rec.Info.Flags |= meta.BucketVersionsSuspended
			Expect(store.PutBucketInfo(ctx, rec)).To(Succeed(), "suspending %s's versioning", bucket)

			entry := lcReader(ctx, id)
			startLCWorker(ctx, name, lcWorkerRun{day: lcLongDay, workers: 1}, id)
			Eventually(func(gm Gomega) uint32 { return entry.read(ctx, gm).Status }).WithContext(ctx).WithTimeout(time.Minute).WithPolling(100*time.Millisecond).
				Should(Equal(rgwcls.LCStatusComplete), "waiting for a completed pass")
			versions := lcVersions(ctx, g, bucket, "")
			has := func(key, version string) bool {
				return slices.ContainsFunc(versions[key], func(v lcVersion) bool { return v.ID == version })
			}
			AddReportEntry("suspended lock bucket", fmt.Sprintf("%s: the held version kept %t, the free one %t", name, has("held", held), has("free", free)))
			if name == "rgw-go" {
				Expect(has("held", held)).To(BeTrue(), "the version under a legal hold")
				for _, k := range []string{"held", "free"} {
					Expect(versions[k]).To(ContainElement(HaveField("Marker", true)), "the null delete marker over %s, which shows that the pass expired it", k)
				}
			}
		},
		Entry("rgw-go", "rgw-go", SpecTimeout(3*time.Minute)),
		Entry("radosgw", "radosgw", SpecTimeout(3*time.Minute)),
	)

	// The worker's half of docs/ceph-upstream-bugs.md, "Squid stores a
	// lifecycle configuration on an indexless bucket, which its worker cannot
	// list"; the lifecycle gate holds the put.
	DescribeTable("removes nothing from an indexless bucket Squid's radosgw gave a configuration",
		func(ctx SpecContext, name string) {
			if manifest.Release != "squid" {
				Skip("Tentacle's radosgw refuses the configuration")
			}
			radosgw := gateways["radosgw"]
			bucket, id := lcWorkerBucket(ctx, radosgw, "")
			setType := func(ctx context.Context, t meta.IndexType) {
				GinkgoHelper()
				rec, err := store.GetBucketInstance(ctx, id)
				Expect(err).NotTo(HaveOccurred(), "GetBucketInstance %s", bucket)
				rec.Info.Layout.Current.Layout.Type = t
				Expect(store.PutBucketInfo(ctx, rec)).To(Succeed(), "giving %s the index type %s", bucket, t)
			}
			setType(ctx, meta.IndexIndexless)
			DeferCleanup(func(ctx context.Context) { setType(ctx, meta.IndexNormal) }, NodeTimeout(time.Minute))
			putKeys(ctx, radosgw, bucket, []string{"due"}, "x")
			Expect(putLifecycle(ctx, radosgw, bucket, []s3types.LifecycleRule{lcExpireNow("due", "")})).To(Succeed())
			entry := lcReader(ctx, id)

			worker := startLCWorker(ctx, name, lcWorkerRun{day: lcLongDay, workers: 1}, id)
			worker.awaitLog(ctx, "the worker's pass to end", func([]byte) bool { return worker.passesEnded() > 0 })
			AddReportEntry("indexless bucket", fmt.Sprintf("%s: the entry after a pass: %+v", name, entry.read(ctx, Default)))
			_, err := radosgw.s3.HeadObject(ctx, &awss3.HeadObjectInput{Bucket: aws.String(bucket), Key: aws.String("due")})
			Expect(err).NotTo(HaveOccurred(), "the due object")
			Expect(entry.read(ctx, Default).Status).NotTo(Equal(rgwcls.LCStatusUninitial), "whether the worker claimed the bucket")
			_, err = radosgw.s3.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String("due")})
			Expect(err).NotTo(HaveOccurred(), "DeleteObject of the due object")
		},
		Entry("rgw-go", "rgw-go", SpecTimeout(3*time.Minute)),
		Entry("radosgw", "radosgw", SpecTimeout(3*time.Minute)),
	)

	// docs/ceph-upstream-bugs.md, "radosgw's lifecycle removes a current
	// delete marker that ends a listing page".
	DescribeTable("keeps a delete marker that ends a listing page while its key has versions",
		func(ctx SpecContext, name string) {
			g := gateways[wpOtherGateway(name)]
			bucket, id := lcWorkerBucket(ctx, g, s3types.BucketVersioningStatusEnabled)
			// On one index shard an unordered listing is in key order, so
			// the marker is the page's last entry.
			admin(ctx, "bucket", "reshard", "--bucket", bucket, "--num-shards", "1", "--yes-i-really-mean-it")
			putKeys(ctx, g, bucket, lcKeys("a/", lcListPage-1), "")
			older := putKey(ctx, g, bucket, "m", []byte("x"))
			_, err := g.s3.DeleteObject(ctx, &awss3.DeleteObjectInput{Bucket: aws.String(bucket), Key: aws.String("m")})
			Expect(err).NotTo(HaveOccurred(), "DeleteObject of m through %s", g.name)
			rule := lcExpireNow("markers", "")
			rule.Expiration = &s3types.LifecycleExpiration{ExpiredObjectDeleteMarker: aws.Bool(true)}
			Expect(putLifecycle(ctx, g, bucket, []s3types.LifecycleRule{rule})).To(Succeed())
			// A marker too young is kept too, so the pass must begin a day after it.
			const day = 3 * time.Second
			written := uint64(time.Now().Unix()) //nolint:gosec // after 1970
			entry := lcReader(ctx, id)
			startLCWorker(ctx, name, lcWorkerRun{day: day, workers: 1}, id)
			Eventually(func(gm Gomega) {
				e := entry.read(ctx, gm)
				gm.Expect(e.StartTime).To(BeNumerically(">", written+uint64(day/time.Second)), "the pass's start")
				gm.Expect(e.Status).To(Equal(rgwcls.LCStatusComplete), "the pass's result")
			}).WithContext(ctx).WithTimeout(time.Minute).WithPolling(100*time.Millisecond).Should(Succeed(), "waiting for a completed pass")

			vs := lcVersions(ctx, g, bucket, "m")["m"]
			kept := slices.ContainsFunc(vs, func(v lcVersion) bool { return v.Marker })
			AddReportEntry("a marker ending a page", fmt.Sprintf("%s: marker kept %t, versions %+v", name, kept, vs))
			Expect(vs).To(ContainElement(HaveField("ID", older)), "the version under the marker")
			if name == "rgw-go" {
				Expect(kept).To(BeTrue(), "the marker rgw-go's worker met at the end of a page")
			}
		},
		Entry("rgw-go", "rgw-go", SpecTimeout(3*time.Minute)),
		Entry("radosgw", "radosgw", SpecTimeout(3*time.Minute)),
	)
})
