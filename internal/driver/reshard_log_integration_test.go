//go:build integration

package driver_test

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/rgwpause"
)

// omapDataLog is a site for a radosgw-admin that reshards. Its data log is in
// omap, since Tentacle writes one of the default kind outside the site's
// namespace (docs/ceph-upstream-bugs.md, "radosgw 20 and later keeps its data
// log outside the namespace of its log pool").
type omapDataLog struct{ *site }

func (r omapDataLog) Args() []string {
	return append(r.site.Args(), "--rgw-default-data-log-backing=omap")
}

// reshard is a whole reshard of the bucket name by the release's radosgw-admin.
func (c *site) reshard(ctx context.Context, name string) {
	GinkgoHelper()
	rgwpause.Admin(ctx, omapDataLog{c}, "bucket", "reshard", "--bucket="+name, "--num-shards=13")
}

// The keys the writes are to.
var (
	reshardKey     = meta.ObjKey{Name: "k"}
	reshardVersion = meta.ObjKey{Name: "k", Instance: "v1"}
)

// A reshard in a zone that logs its data leaves the old index shards behind
// it, since the bucket's log is in them, and they go on refusing guarded
// writes. Each spec has the release's radosgw-admin reshard the bucket.
var _ = Describe("a write to a bucket resharded since the write read it", cephtest.CheckCluster, func() {
	const (
		name = "plain"
		// pause is longer than a write that takes none lasts.
		pause = 10 * time.Second
	)
	var (
		c     *site
		s     *driver.Store
		rec   *op.BucketRecord
		oid   string // k's shard before the reshard
		polls func() int64
		over  time.Time // when the last reshard ended
	)
	// begin opens the gateway of a zone that logs its data or not, and makes the
	// bucket. The gateway's pauses last wait.
	begin := func(ctx context.Context, logsData, versioned bool, wait time.Duration) {
		GinkgoHelper()
		c = newPutSite(ctx)
		if logsData {
			logDataOn(c)
		}
		var err error
		s, err = openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		s.SetReshardWaitForTest(wait)
		rec, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: aliceOwner, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(aliceOwner),
		})
		Expect(err).NotTo(HaveOccurred())
		if versioned {
			rec.Info.Flags |= meta.BucketVersioned
			Expect(s.PutBucketInfo(ctx, rec)).To(Succeed())
		}
		oid = indexShardOID(rec, "k")
		polls = reshardPolls(c)
		index, err := c.Pool(ctx, rookIndexPool, "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) { // a write that still waits for the shard ends
			w := radosclient.NewWriteOp()
			w.AssertExists()
			rgwcls.SetBucketResharding(w, rgwcls.InstanceEntry{ReshardStatus: rgwcls.ReshardNone}, denc.Squid)
			if _, err := index.Write(ctx, oid, w, radosclient.OpFlagNone); !errors.Is(err, radosclient.ErrNotFound) {
				Expect(err).NotTo(HaveOccurred())
			}
		})
	}
	reshard := func(ctx context.Context) {
		GinkgoHelper()
		c.reshard(ctx, name)
		over = time.Now()
	}
	refuses := func(oid string) bool {
		GinkgoHelper()
		return c.Header(rookIndexPool, "", oid).NewInstance.ReshardStatus == rgwcls.ReshardInProgress
	}
	before := func(method string, do func(ctx context.Context)) {
		c.On(cephtap.Calls(method)).Before(func(ctx context.Context, _ cephtap.Op) { do(ctx) }).Send()
	}
	put := func(ctx context.Context, key meta.ObjKey) error {
		_, err := s.PutObject(ctx, rec, key, strings.NewReader("body"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 4})
		return err
	}
	// listed are the versions of k that the index lists which the stored
	// instance names.
	listed := func(ctx context.Context) []meta.ObjKey {
		GinkgoHelper()
		settle(s)
		now, err := s.GetBucketUncached(ctx, "", name)
		Expect(err).NotTo(HaveOccurred())
		Expect(now.Info.Layout.Current.Gen).To(Equal(rec.Info.Layout.Current.Gen+1), "resharded once")
		res, err := s.ListObjects(ctx, now, op.ListObjectsParams{Prefix: "k", MaxKeys: 100, ListVersions: true})
		Expect(err).NotTo(HaveOccurred())
		var keys []meta.ObjKey
		for _, e := range res.Entries {
			keys = append(keys, e.Key)
		}
		return keys
	}

	for _, w := range []struct {
		what      string
		versioned bool
		// start is what the write needs, and write the write.
		start func(ctx context.Context) (write func(ctx context.Context) error)
		at    string
		left  []meta.ObjKey
		// calls are the index operations the old shard refuses, each of which
		// reads its status once.
		calls int
	}{
		{"PUT", false, func(context.Context) func(context.Context) error {
			return func(ctx context.Context) error { return put(ctx, reshardKey) }
		}, "bucket_prepare_op", []meta.ObjKey{reshardKey}, 1},
		{"versioned PUT", true, func(context.Context) func(context.Context) error {
			return func(ctx context.Context) error { return put(ctx, reshardVersion) }
		}, "bucket_prepare_op", []meta.ObjKey{reshardVersion}, 1},
		{"versioned PUT, at its link,", true, func(context.Context) func(context.Context) error {
			return func(ctx context.Context) error { return put(ctx, reshardVersion) }
		}, "bucket_link_olh", []meta.ObjKey{reshardVersion}, 1},
		{"DELETE", false, func(ctx context.Context) func(context.Context) error {
			Expect(put(ctx, reshardKey)).To(Succeed())
			settle(s)
			return func(ctx context.Context) error {
				_, err := s.DeleteObject(ctx, rec, reshardKey, op.DeleteParams{})
				return err
			}
		}, "bucket_prepare_op", nil, 1},
		{"CompleteMultipartUpload", false, func(ctx context.Context) func(context.Context) error {
			up, err := s.CreateUpload(ctx, rec, reshardKey, op.UploadParams{Owner: aliceOwner, Placement: rec.Info.PlacementRule, Attrs: attrsWithACL(aliceOwner)})
			Expect(err).NotTo(HaveOccurred())
			part, err := s.PutPart(ctx, up, 1, strings.NewReader("part"), op.PutParams{Size: 4})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			return func(ctx context.Context) error {
				stored, err := s.GetUpload(ctx, rec, reshardKey, up.ID)
				if err != nil {
					return err
				}
				_, err = s.Complete(ctx, stored, []op.CompletePart{{Number: 1, ETag: part.ETag}})
				return err
			}
		}, "bucket_prepare_op", []meta.ObjKey{reshardKey}, 2}, // the object's entry, and the upload's meta entry
	} {
		It("goes to the new index without a pause: a "+w.what+" held before its index write", func(ctx SpecContext) {
			begin(ctx, true, w.versioned, pause)
			write := w.start(ctx)
			before(w.at, reshard)
			Expect(write(ctx)).To(Succeed())
			Expect(time.Since(over)).To(BeNumerically("<", pause))
			Expect(refuses(oid)).To(BeTrue(), "the reshard left the old shard, which refuses writes")
			Expect(listed(ctx)).To(Equal(w.left))
			Expect(polls()).To(BeEquivalentTo(w.calls))
		}, NodeTimeout(time.Minute), GracePeriod(time.Second))
	}

	It("goes to the new index without a pause: a PUT begun after the reshard, with the record the gateway had cached", func(ctx SpecContext) {
		begin(ctx, true, false, pause)
		driver.EnableCacheForTest(s) // and no watch, so that the reshard's notify is missed
		cached := func() *op.BucketRecord {
			GinkgoHelper()
			got, err := s.GetBucketInstance(ctx, rec.Info.Bucket)
			Expect(err).NotTo(HaveOccurred())
			return got
		}
		cached()
		reshard(ctx)
		rec = cached()
		Expect(indexShardOID(rec, "k")).To(Equal(oid), "the old record is cached")
		Expect(put(ctx, reshardKey)).To(Succeed())
		Expect(time.Since(over)).To(BeNumerically("<", pause))
		Expect(polls()).To(BeEquivalentTo(1))
		Expect(cached().Info.Layout.Current.Gen).To(Equal(rec.Info.Layout.Current.Gen+1), "the record read replaced it")
		Expect(listed(ctx)).To(Equal([]meta.ObjKey{reshardKey}))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("goes to the new index without a pause: a completion the old shard refused, sent again from an old cached record", func(ctx SpecContext) {
		begin(ctx, true, false, pause)
		driver.EnableCacheForTest(s)
		Expect(s.GetBucketInstance(ctx, rec.Info.Bucket)).Error().NotTo(HaveOccurred())
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- driver.RunCompletionsForTest(runCtx, s) }()
		DeferCleanup(func() {
			cancel()
			Eventually(done).WithTimeout(soon).Should(Receive())
		})
		before("bucket_complete_op", reshard)
		Expect(put(ctx, reshardKey)).To(Succeed())
		Eventually(s.PendingCompletionsForTest).WithTimeout(30 * time.Second).WithPolling(10 * time.Millisecond).Should(BeZero())
		Expect(time.Since(over)).To(BeNumerically("<", pause))
		Expect(polls()).To(BeEquivalentTo(1))
		now, err := s.GetBucketUncached(ctx, "", name)
		Expect(err).NotTo(HaveOccurred())
		en, ok := c.Entry(rookIndexPool, "", indexShardOID(now, "k"), "k")
		Expect(ok).To(BeTrue())
		Expect(en.Exists).To(BeTrue())
		Expect(en.PendingMap).To(BeEmpty())
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("goes on after the pause in which the reshard commits", func(ctx SpecContext) {
		begin(ctx, true, false, 10*time.Millisecond)
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		c.On(cephtap.Reads, cephtap.Calls("get_bucket_resharding")).Skip(1). // the read before the pause
											Before(func(ctx context.Context, _ cephtap.Op) { reshard(ctx) }).Send()
		Expect(put(ctx, reshardKey)).To(Succeed())
		Expect(polls()).To(BeEquivalentTo(2))
		Expect(listed(ctx)).To(Equal([]meta.ObjKey{reshardKey}))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("waits out its ten calls of ten rounds, as before, when the reshard was interrupted", func(ctx SpecContext) {
		const wait = time.Millisecond
		begin(ctx, true, false, wait)
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		start := time.Now()
		Expect(put(ctx, reshardKey)).To(MatchError(radosclient.ErrBusyResharding))
		Expect(time.Since(start)).To(BeNumerically(">=", 10*9*wait))
		Expect(polls()).To(BeEquivalentTo(10 * 10))
		Expect(c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(BeNumerically(">=", 10*10), "a read of the instance a round")
	})

	It("answers NoSuchKey at the first round that finds the bucket gone, its shard still refusing", func(ctx SpecContext) {
		begin(ctx, true, false, time.Millisecond)
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		c.On(cephtap.Reads, cephtap.Calls("get_bucket_resharding")).Skip(2).Before(func(context.Context, cephtap.Op) {
			c.Remove(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
		}).Send()
		Expect(put(ctx, reshardKey)).To(MatchError(op.ErrNoSuchKey))
		Expect(polls()).To(BeEquivalentTo(3))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("leaves the bucket's cached record to other requests while it waits", func(ctx SpecContext) {
		begin(ctx, true, false, time.Millisecond)
		driver.EnableCacheForTest(s)
		Expect(s.GetBucketInstance(ctx, rec.Info.Bucket)).Error().NotTo(HaveOccurred())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		instance := c.At(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
		read := c.Record(cephtap.Reads, instance)
		others := 0
		var asking atomic.Bool
		another := func(ctx context.Context, _ cephtap.Op) {
			if !asking.CompareAndSwap(false, true) {
				return // this request's own read
			}
			defer asking.Store(false)
			n := len(read.Ops())
			_, err := s.GetBucketInstance(ctx, rec.Info.Bucket)
			Expect(err).NotTo(HaveOccurred())
			others += len(read.Ops()) - n
		}
		c.On(cephtap.Reads, cephtap.Calls("get_bucket_resharding")).Every().Before(another).Send()
		c.On(cephtap.Reads, instance).Every().Before(another).Send()
		Expect(put(ctx, reshardKey)).To(MatchError(radosclient.ErrBusyResharding))
		Expect(others).To(BeZero(), "the reads of requests that wait for no shard")
		Expect(read.Ops()).To(HaveLen(int(polls())), "the waiting write's one a round")
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("finds the old shard gone where the zone logs no data", func(ctx SpecContext) {
		begin(ctx, false, false, pause)
		before("bucket_prepare_op", reshard)
		Expect(put(ctx, reshardKey)).To(Succeed())
		Expect(c.Object(rookIndexPool, "", oid)).To(BeNil())
		Expect(polls()).To(BeZero())
		Expect(listed(ctx)).To(Equal([]meta.ObjKey{reshardKey}))
	}, NodeTimeout(time.Minute), GracePeriod(time.Second))

	It("sends no read of a status or of the bucket when no shard refuses it", func(ctx SpecContext) {
		begin(ctx, true, false, pause)
		driver.EnableCacheForTest(s) // the bucket's quota reads the instance too
		Expect(s.GetBucketInstance(ctx, rec.Info.Bucket)).Error().NotTo(HaveOccurred())
		written := c.Record(cephtap.Writes, cephtap.In(c.Place(rookIndexPool, "")))
		read := c.Record(cephtap.Reads, c.At(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID()))
		Expect(put(ctx, reshardKey)).To(Succeed())
		settle(s)
		Expect(written.Ops()).To(HaveLen(2), "the prepare and the completion")
		Expect(polls()).To(BeZero())
		Expect(read.Ops()).To(BeEmpty())
	})
})
