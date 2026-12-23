package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// syncBuffer is a log sink the completion goroutines write while a spec
// reads it.
type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// completeOps records the bucket_complete_op requests the pools of a
// hookCluster send, in order.
type completeOps struct {
	mu  sync.Mutex
	ops []rgwcls.CompleteOp
}

func (r *completeOps) record(_ string, w *radosclient.WriteOp) {
	for _, st := range w.Steps() {
		if e, ok := st.(*radosclient.ExecStep); ok && e.Method == "bucket_complete_op" {
			r.mu.Lock()
			r.ops = append(r.ops, rgwcls.DecodeCompleteOp(denc.NewDecoder(e.In)))
			r.mu.Unlock()
		}
	}
}

func (r *completeOps) all() []rgwcls.CompleteOp {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]rgwcls.CompleteOp(nil), r.ops...)
}

// pollCluster is a cluster whose pools count the get_bucket_resharding reads
// they send, the polls of a wait for a reshard.
type pollCluster struct {
	radosclient.Cluster
	polls atomic.Int64
}

func (c *pollCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &pollPool{Pool: p, polls: &c.polls}, nil
}

type pollPool struct {
	radosclient.Pool
	polls *atomic.Int64
}

func (p *pollPool) Read(ctx context.Context, oid string, rop *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	if callsMethod(rop.Steps(), "get_bucket_resharding") {
		p.polls.Add(1)
	}
	return p.Pool.Read(ctx, oid, rop, flags)
}

// runStore starts s's workers until the returned stop is called, and stop
// reports what Run returned.
func runStore(ctx context.Context, s *driver.Store) (stop func() error) {
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.Run(runCtx) }()
	return func() error {
		cancel()
		var err error
		Eventually(done).WithTimeout(5 * time.Second).Should(Receive(&err))
		return err
	}
}

// bucketShardOIDs is every index shard object of rec's current layout.
func bucketShardOIDs(rec *op.BucketRecord) []string {
	var oids []string
	for i := range rec.Info.Layout.Current.Layout.Normal.NumShards {
		oids = append(oids, rec.Info.IndexShardOID(rec.Info.Layout.Current, i))
	}
	return oids
}

var _ = Describe("the completion manager", func() {
	const bucketID = "zone-ceph-objectstore.4156.1"
	var (
		c    *fakerados.Cluster
		sent *completeOps
		s    *driver.Store
		rec  *op.BucketRecord
		key  meta.ObjKey
		oid  string
	)
	BeforeEach(func(ctx SpecContext) {
		c = newIndexCluster()
		key = meta.ObjKey{Name: "k"}
		sent = &completeOps{}
		var err error
		s, err = driver.Open(ctx, &hookCluster{Cluster: c, afterWrite: sent.record}, conf(nil), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		s.SetReshardWaitForTest(20 * time.Millisecond)
		rec = testBucket(bucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		oid = indexShardOID(rec, "k")
	})
	// run starts the Store's workers until the returned stop is called, and
	// stop reports what Run returned.
	run := func(ctx context.Context) (stop func() error) {
		runCtx, cancel := context.WithCancel(ctx)
		done := make(chan error, 1)
		go func() { done <- s.Run(runCtx) }()
		return func() error {
			cancel()
			var err error
			Eventually(done).WithTimeout(5 * time.Second).Should(Receive(&err))
			return err
		}
	}
	exists := func(oid, name string) func() bool {
		return func() bool { en, ok := c.Entry(rookIndexPool, "", oid, name); return ok && en.Exists }
	}

	It("retries a busy-resharding complete from the worker once the shard is free again", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		stop := run(ctx)

		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(s.PendingCompletionsForTest).Should(Equal(1), "queued for the retry worker")
		Eventually(func() int { return c.Reads(rookIndexPool, "", oid) }).WithTimeout(5*time.Second).Should(BeNumerically(">=", 1), "the worker waits out the reshard")
		Consistently(exists(oid, "k")).WithTimeout(30 * time.Millisecond).Should(BeFalse())
		Expect(s.PendingCompletionsForTest()).To(Equal(1), "a retry counts until it is done")

		setReshardStatus(ctx, c, oid, rgwcls.ReshardNone)
		Eventually(exists(oid, "k")).WithTimeout(5 * time.Second).Should(BeTrue())
		Eventually(s.PendingCompletionsForTest).Should(BeZero())
		Expect(stop()).To(Succeed())
	})

	// completeSyncLater sends y's awaited completion in a goroutine and returns
	// its answer.
	completeSyncLater := func(ctx context.Context, y *driver.IndexOp) chan error {
		done := make(chan error, 1)
		go func() {
			done <- y.CompleteSync(ctx, rgwcls.EntryVer{Pool: 7, Epoch: 2}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		}()
		return done
	}

	It("holds a later index call to the shard behind the retry of a completion a reshard refused, which the reshard leaves pending", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() []rgwcls.CompleteOp { return sent.all() }).Should(HaveLen(1), "refused, and queued for the retry worker, which is not running yet")
		setReshardStatus(ctx, c, oid, rgwcls.ReshardNone)

		y := s.NewIndexOpForTest(rec, key, "other")
		Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		done := completeSyncLater(ctx, y)
		Consistently(done).WithTimeout(200*time.Millisecond).ShouldNot(Receive(), "the call waits for the refused completion's retry")
		stop := run(ctx)
		Eventually(done).WithTimeout(5 * time.Second).Should(Receive(Succeed()))
		ops := sent.all()
		Expect(ops).To(HaveLen(3))
		Expect([]string{ops[1].Tag, ops[2].Tag}).To(Equal([]string{"tag", "other"}), "the retry lands before the later call")
		Eventually(s.PendingCompletionsForTest).Should(BeZero())
		Expect(stop()).To(Succeed())
	})

	// nameOnShard is the first of o0, o1, ... whose shard of rec is oid when
	// same, and another when not.
	nameOnShard := func(oid string, same bool) string {
		for i := 0; ; i++ {
			if name := fmt.Sprintf("o%d", i); (indexShardOID(rec, name) == oid) == same {
				return name
			}
		}
	}

	It("holds a later index call to the same name, on the shard the reshard moves it to, behind that retry, and lets it go once Run stops abandoning the retry", func(ctx SpecContext) {
		s.SetReshardWaitForTest(time.Hour)
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		stop := run(ctx)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() int { return c.Reads(rookIndexPool, "", oid) }).WithTimeout(5*time.Second).Should(BeNumerically(">=", 1), "the worker's retry waits out the reshard")

		next := resharded(rec)
		seedShards(c, next)
		Expect(indexShardOID(next, "k")).NotTo(Equal(oid))
		y := s.NewIndexOpForTest(next, key, "other")
		Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		done := completeSyncLater(ctx, y)
		Consistently(done).WithTimeout(200*time.Millisecond).ShouldNot(Receive(), "the reshard moves the entry by its name, so a call to that name waits on any shard")
		Expect(stop()).To(Succeed())
		Eventually(done).WithTimeout(5*time.Second).Should(Receive(Succeed()), "the abandoned retry no longer holds it")
	})

	It("lets a later index call to another name of the bucket go while a refused completion's retry waits out the reshard", func(ctx SpecContext) {
		s.SetReshardWaitForTest(time.Hour)
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		stop := run(ctx)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() int { return c.Reads(rookIndexPool, "", oid) }).WithTimeout(5*time.Second).Should(BeNumerically(">=", 1), "the worker's retry waits out the reshard")

		y := s.NewIndexOpForTest(rec, meta.ObjKey{Name: nameOnShard(oid, false)}, "other")
		Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Eventually(completeSyncLater(ctx, y)).WithTimeout(5*time.Second).Should(Receive(Succeed()), "the retried completion's pending op is on k's entry, which no other name's call can take")
		Expect(exists(oid, "k")()).To(BeFalse(), "the retry still waits out the reshard")
		Expect(stop()).To(Succeed())
	})

	It("holds a later index call behind the completions in flight for its name alone, whatever the shard", func(ctx SpecContext) {
		ac := &aroundCluster{Cluster: c}
		st, err := driver.Open(ctx, ac, conf(nil), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		x := st.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		y := st.NewIndexOpForTest(rec, meta.ObjKey{Name: nameOnShard(oid, true)}, "other")
		Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		next := resharded(rec)
		seedShards(c, next)
		z := st.NewIndexOpForTest(next, key, "moved")
		Expect(z.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())

		arrived, held := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		DeferCleanup(release)
		ac.set(onFirst("bucket_complete_op", func(send sendFunc) (uint64, error) {
			close(arrived)
			<-held
			return send()
		}))
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(arrived).WithTimeout(5 * time.Second).Should(BeClosed())
		Eventually(completeSyncLater(ctx, y)).WithTimeout(5*time.Second).Should(Receive(Succeed()), "another name's entry, though on k's shard")
		moved := completeSyncLater(ctx, z)
		Consistently(moved).WithTimeout(200*time.Millisecond).ShouldNot(Receive(), "k's entry, on the shard a reshard moves it to")
		release()
		Eventually(moved).WithTimeout(5 * time.Second).Should(Receive(Succeed()))
		Eventually(st.PendingCompletionsForTest).Should(BeZero())
	})

	It("queues a refused completion once while an identical one waits for its retry, and holds a call waiting on either behind that one retry", func(ctx SpecContext) {
		ac := &aroundCluster{Cluster: c}
		st, err := driver.Open(ctx, ac, conf(nil), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		x := st.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		y := st.NewIndexOpForTest(rec, key, "other")
		Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)

		arrived, held := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(held) })
		DeferCleanup(release)
		var holding atomic.Bool
		ac.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if callsMethod(w.Steps(), "bucket_complete_op") && holding.CompareAndSwap(false, true) {
				close(arrived)
				<-held
			}
			v, err := send()
			sent.record("", w)
			return v, err
		})
		ver, m := rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain}
		x.Complete(ver, m)
		Eventually(arrived).WithTimeout(5 * time.Second).Should(BeClosed())
		done := completeSyncLater(ctx, y)
		Consistently(done).WithTimeout(100*time.Millisecond).ShouldNot(Receive(), "the call waits on the first send, held")
		x.Complete(ver, m)
		Eventually(st.QueuedCompletionsForTest).WithTimeout(5*time.Second).Should(Equal(1), "the second, refused and queued")
		release()
		Eventually(func() int { return len(sent.all()) }).WithTimeout(5*time.Second).Should(Equal(2), "the first, refused")
		Eventually(st.PendingCompletionsForTest).WithTimeout(5*time.Second).Should(Equal(1), "the first is not queued again")
		Consistently(done).WithTimeout(100*time.Millisecond).ShouldNot(Receive(), "the call waiting on the first follows it into the queued retry")

		setReshardStatus(ctx, c, oid, rgwcls.ReshardNone)
		stop := runStore(ctx, st)
		Eventually(done).WithTimeout(5 * time.Second).Should(Receive(Succeed()))
		ops := sent.all()
		Expect(ops).To(HaveLen(4), "two refused first sends, one retry, and the call")
		Expect([]string{ops[2].Tag, ops[3].Tag}).To(Equal([]string{"tag", "other"}), "the retry lands before the call")
		Eventually(st.PendingCompletionsForTest).Should(BeZero())
		Expect(stop()).To(Succeed())
	})

	// refusedSends counts the completions tagged tag that reached a shard.
	refusedSends := func(tag string) func() int {
		return func() int {
			n := 0
			for _, c := range sent.all() {
				if c.Tag == tag {
					n++
				}
			}
			return n
		}
	}

	// The call that waits shares the refused completion's shard in both specs
	// below, so it waits whether it reads the manager's state before the
	// refused send hands over to its retry or after.
	It("lets a later call to one bucket go once that bucket's refused completion is retried, while another bucket's retry still waits out its reshard", func(ctx SpecContext) {
		s.SetReshardWaitForTest(time.Hour)
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		stop := run(ctx)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() int { return c.Reads(rookIndexPool, "", oid) }).WithTimeout(5*time.Second).Should(BeNumerically(">=", 1), "bucket A's retry waits out its reshard")

		recB := testBucket("zone-ceph-objectstore.4156.2", 11)
		seedShards(c, recB)
		seedRecordInstance(c, recB)
		oidB := indexShardOID(recB, "k")
		xb := s.NewIndexOpForTest(recB, key, "tag-b")
		Expect(xb.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		yb := s.NewIndexOpForTest(recB, key, "other-b")
		Expect(yb.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		c.FailNextWrite(rookIndexPool, "", oidB, syscall.Errno(2300))
		xb.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(refusedSends("tag-b")).WithTimeout(5*time.Second).Should(BeNumerically(">=", 1), "bucket B's completion refused, its reshard already over")

		done := completeSyncLater(ctx, yb)
		Eventually(done).WithTimeout(5*time.Second).Should(Receive(Succeed()), "B's call answers once B's retry lands")
		Expect(exists(oidB, "k")()).To(BeTrue(), "B's retry landed")
		Expect(exists(oid, "k")()).To(BeFalse(), "A's retry is still waiting out A's reshard")
		Expect(stop()).To(Succeed())
	})

	It("lets a call waiting on a refused completion's retry go when Run stops, whether it stops before the retry starts or as the retry runs", func(ctx SpecContext) {
		for round := range 20 {
			st, err := driver.Open(ctx, &hookCluster{Cluster: c, afterWrite: sent.record}, conf(nil), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			tag := fmt.Sprintf("tag-%d", round)
			x := st.NewIndexOpForTest(rec, key, tag)
			Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			y := st.NewIndexOpForTest(rec, key, fmt.Sprintf("other-%d", round))
			Expect(y.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			c.FailNextWrite(rookIndexPool, "", oid, syscall.Errno(2300))
			x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: uint64(round) + 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
			Eventually(st.QueuedCompletionsForTest).WithTimeout(5*time.Second).Should(Equal(1), "round %d: refused, and queued for a worker not yet running", round)
			Expect(refusedSends(tag)()).To(Equal(1), "round %d: sent once", round)
			done := completeSyncLater(ctx, y)

			// Run's select takes either its stop or its wake first: the queued
			// retry is released as Run stops, or started and then canceled.
			runCtx, cancel := context.WithCancel(ctx)
			cancel()
			Expect(st.Run(runCtx)).To(Succeed())
			Eventually(done).WithTimeout(5*time.Second).Should(Receive(Succeed()), "round %d: the call is released", round)
			Expect(st.PendingCompletionsForTest()).To(BeZero(), "round %d", round)
			Expect(st.Close()).To(Succeed())
		}
	})

	It("waits a bucket's reshard out with one poller for all the completions the reshard refused, those refused while it waits included, and sends every one once it ends", func(ctx SpecContext) {
		const n = 20
		wait := 50 * time.Millisecond
		pc := &pollCluster{Cluster: &hookCluster{Cluster: c, afterWrite: sent.record}}
		st, err := driver.Open(ctx, pc, conf(nil), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(st.Close)
		st.SetReshardWaitForTest(wait)
		names := make([]string, n)
		xs := make([]*driver.IndexOp, n)
		for i := range names {
			names[i] = fmt.Sprintf("k%d", i)
			xs[i] = st.NewIndexOpForTest(rec, meta.ObjKey{Name: names[i]}, "tag-"+names[i])
			Expect(xs[i].Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		}
		for _, o := range bucketShardOIDs(rec) {
			setReshardStatus(ctx, c, o, rgwcls.ReshardInProgress)
		}
		stop := runStore(ctx, st)
		start := time.Now()
		xs[0].Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(pc.polls.Load).WithTimeout(5*time.Second).Should(BeNumerically(">=", 1), "the bucket's retrier waits the reshard out")
		for _, x := range xs[1:] {
			x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		}
		Eventually(func() int { return len(sent.all()) }).WithTimeout(5*time.Second).Should(BeNumerically(">=", n), "every first send refused")
		// One poller reads the status once per wait, and once more without a
		// wait when a pass of the guard ends.
		Consistently(func() int64 { return pc.polls.Load() - int64(time.Since(start)/wait) }).
			WithTimeout(400*time.Millisecond).WithPolling(5*time.Millisecond).Should(BeNumerically("<=", 3), "one poller for the bucket")

		for _, o := range bucketShardOIDs(rec) {
			setReshardStatus(ctx, c, o, rgwcls.ReshardNone)
		}
		for _, name := range names {
			Eventually(exists(indexShardOID(rec, name), name)).WithTimeout(5*time.Second).Should(BeTrue(), "%s's retry landed", name)
		}
		Eventually(st.PendingCompletionsForTest).WithTimeout(5 * time.Second).Should(BeZero())
		Expect(stop()).To(Succeed())
	})

	It("reissues a refused completion as radosgw's retry thread does, against the fresh instance's shard and without the object locator", func(ctx SpecContext) {
		u := meta.ObjKey{Name: "_u"}
		uOID := indexShardOID(rec, "_u")
		x := s.NewIndexOpForTest(rec, u, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, uOID, rgwcls.ReshardInProgress)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() []rgwcls.CompleteOp { return sent.all() }).Should(HaveLen(1))
		Expect(s.PendingCompletionsForTest()).To(Equal(1))

		// The reshard finishes: the instance names generation 1, whose
		// shard holds the entry the reshard copied.
		next := nextGeneration(c, rec)
		nextOID := indexShardOID(next, "_u")
		c.Object(rookIndexPool, "", nextOID).Omap["__u"] = c.Object(rookIndexPool, "", uOID).Omap["__u"]
		stop := run(ctx)
		Eventually(exists(nextOID, "__u")).WithTimeout(5 * time.Second).Should(BeTrue())
		Eventually(s.PendingCompletionsForTest).Should(BeZero())
		Expect(stop()).To(Succeed())

		ops := sent.all()
		Expect(ops).To(HaveLen(2))
		Expect(ops[0].Locator).To(Equal("_u"), "cls_obj_complete_op passes obj.key.get_loc(), rgw_rados.cc:9512-9513 at v19.2.6")
		retried := ops[0]
		retried.Locator = ""
		Expect(ops[1]).To(Equal(retried), "process() leaves cls_rgw_bucket_complete_op's locator at its default, rgw_rados.cc:918-919 at v19.2.6")
	})

	It("retries a queued completion whose shard a reshard removed on the shard the bucket now names", func(ctx SpecContext) {
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() []rgwcls.CompleteOp { return sent.all() }).Should(HaveLen(1))

		// The worker reads the instance, which still names the old shard, and
		// the reshard commits before its completion reaches that shard.
		next := commitReshardBefore(c, rec, "k")
		nextOID := indexShardOID(next, "k")
		stop := run(ctx)
		Eventually(exists(nextOID, "k")).WithTimeout(5 * time.Second).Should(BeTrue())
		Eventually(s.PendingCompletionsForTest).Should(BeZero())
		Expect(stop()).To(Succeed())
		Expect(sent.all()).To(HaveLen(3), "the refused first attempt, the retry the missing shard refused, and the retry that landed")
		Expect(c.Reads(rookIndexPool, "", oid)).To(BeZero(), "the guard re-read the bucket without waiting: rgw_rados.cc:905, :7929-7933 at v19.2.7")
	})

	// The specs below hold the completions of the tags hold is given until open
	// is called, and record every one as it lands.
	var st *driver.Store
	// left has the held tags whose completion is on its way.
	var left sync.Map
	BeforeEach(func() { left.Clear() })
	holdOn := func(ctx context.Context, r denc.Release, tags ...string) (open func(tag string)) {
		GinkgoHelper()
		gate, lands := map[string]chan struct{}{}, sent
		DeferCleanup(func() { settle(st) }) // once the gates below are open
		opens := map[string]func(){}
		for _, tag := range tags {
			ch := make(chan struct{})
			gate[tag], opens[tag] = ch, sync.OnceFunc(func() { close(ch) })
			DeferCleanup(opens[tag])
		}
		ac := &aroundCluster{Cluster: c}
		ac.setWriteCtx(func(ctx context.Context, w *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if cp, ok := completionOf(w); ok && gate[cp.Tag] != nil {
				left.Store(cp.Tag, true)
				select {
				case <-gate[cp.Tag]:
				case <-ctx.Done():
					return 0, ctx.Err()
				}
			}
			ver, err := send()
			lands.record("", w)
			return ver, err
		})
		var err error
		st, err = driver.Open(ctx, ac, conf(nil), driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		st.SetReshardWaitForTest(20 * time.Millisecond)
		return func(tag string) { opens[tag]() }
	}
	hold := func(ctx context.Context, tags ...string) (open func(tag string)) {
		GinkgoHelper()
		return holdOn(ctx, denc.Squid, tags...)
	}
	landed := func() []string {
		var tags []string
		for _, o := range sent.all() {
			tags = append(tags, o.Tag)
		}
		return tags
	}
	prepared := func(ctx context.Context, k meta.ObjKey, tag string) *driver.IndexOp {
		GinkgoHelper()
		x := st.NewIndexOpForTest(rec, k, tag)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		return x
	}
	ver := func(epoch uint64) rgwcls.EntryVer { return rgwcls.EntryVer{Pool: 7, Epoch: epoch} }
	complete := func(op string, x *driver.IndexOp, v rgwcls.EntryVer) {
		switch op {
		case "ADD":
			x.Complete(v, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, ETag: strconv.FormatUint(v.Epoch, 10)})
		case "DEL":
			x.CompleteDel(v, time.Time{})
		default: // the version is its own
			x.Cancel()
		}
	}
	hasLeft := func(tag string) {
		GinkgoHelper()
		Eventually(func() bool { _, ok := left.Load(tag); return ok }).WithPolling(time.Millisecond).Should(BeTrue(), tag)
	}
	drained := func() {
		GinkgoHelper()
		Eventually(st.PendingCompletionsForTest).WithTimeout(5 * time.Second).Should(BeZero())
		_, unanswered := st.OrderedEntriesForTest()
		Expect(unanswered).To(BeZero())
	}
	forgotten := func() {
		GinkgoHelper()
		drained()
		Eventually(func() int { all, _ := st.OrderedEntriesForTest(); return all }).WithTimeout(5 * time.Second).Should(BeZero())
	}
	// listsAs expects the entry to be that of the ADD at epoch, or gone for 0.
	listsAs := func(epoch uint64) {
		GinkgoHelper()
		en, ok := c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(Equal(epoch != 0))
		if ok {
			Expect(en.Meta.ETag).To(Equal(strconv.FormatUint(epoch, 10)))
			Expect(en.PendingMap).To(BeEmpty())
		}
	}

	for _, ops := range [][2]string{{"ADD", "ADD"}, {"ADD", "DEL"}, {"DEL", "ADD"}, {"DEL", "DEL"}} {
		It(fmt.Sprintf("sends an entry's newer %s at once though the %s before it has not answered", ops[1], ops[0]), func(ctx SpecContext) {
			open := hold(ctx, "first")
			first, second := prepared(ctx, key, "first"), prepared(ctx, key, "second")
			complete(ops[0], first, ver(2))
			hasLeft("first")
			complete(ops[1], second, ver(3))
			Eventually(landed).Should(Equal([]string{"second"}))
			open("first")
			drained()
			for i, op := range []string{ops[1], ops[0]} {
				Expect(sent.all()[i].Op).To(Equal(map[string]rgwcls.ModifyOp{"ADD": rgwcls.OpAdd, "DEL": rgwcls.OpDel}[op]))
			}
			listsAs(map[string]uint64{"ADD": 3, "DEL": 0}[ops[1]])
		})
	}

	It("sends every completion at once, an older one and a cancel one epoch below the newest", func(ctx SpecContext) {
		open := hold(ctx, "first")
		steps := []struct {
			op    string
			at    uint64
			goes  rgwcls.ModifyOp
			below uint64
		}{
			{"ADD", 6, rgwcls.OpCancel, 6},
			{"DEL", 6, rgwcls.OpCancel, 6},
			{"DEL", 7, rgwcls.OpDel, 7}, // of the newest's version
			{"CANCEL", 0, rgwcls.OpCancel, 6},
			{"ADD", 9, rgwcls.OpAdd, 9},
			{"DEL", 8, rgwcls.OpCancel, 8},
			{"CANCEL", 0, rgwcls.OpCancel, 8},
		}
		first := prepared(ctx, key, "first")
		var xs []*driver.IndexOp
		for i := range steps {
			xs = append(xs, prepared(ctx, key, fmt.Sprintf("tag-%d", i)))
		}
		complete("ADD", first, ver(7))
		hasLeft("first")
		for i, s := range steps {
			complete(s.op, xs[i], ver(s.at))
			Eventually(landed).WithPolling(time.Millisecond).Should(HaveLen(i+1), "while the first has not answered")
			o := sent.all()[i]
			Expect([]any{o.Op, o.Ver}).To(Equal([]any{s.goes, ver(s.below)}), "%d: %s", i, s.op)
		}
		open("first")
		drained()
		listsAs(9)
	})

	It("knows the newest completion of each entry alone", func(ctx SpecContext) {
		hold(ctx)
		other := prepared(ctx, meta.ObjKey{Name: nameOnShard(oid, true)}, "another entry on the shard")
		version := prepared(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "a version of the object")
		recB := testBucket("zone-ceph-objectstore.4156.2", 11)
		seedShards(c, recB)
		bucket := st.NewIndexOpForTest(recB, key, "the key in another bucket")
		Expect(bucket.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		complete("ADD", prepared(ctx, key, "newest"), ver(5))
		complete("ADD", other, ver(3))
		complete("ADD", version, ver(2))
		complete("ADD", bucket, ver(1))
		drained()
		Expect(landed()).To(HaveLen(4))
		for _, o := range sent.all() {
			Expect(o.Op).To(Equal(rgwcls.OpAdd), o.Tag)
		}
	})

	// Submitted together, most are overtaken before they leave.
	It("sends a completion that a newer one overtakes before it leaves as a cancel", func(ctx SpecContext) {
		hold(ctx)
		const n = 200
		var xs []*driver.IndexOp
		for i := range n {
			xs = append(xs, prepared(ctx, key, fmt.Sprintf("tag-%d", i)))
		}
		for i, x := range xs {
			complete("ADD", x, ver(uint64(i+1))) //nolint:gosec // a small index
		}
		drained()
		en, _ := c.Entry(rookIndexPool, "", oid, "k")
		Expect(en.PendingMap).To(BeEmpty())
		cancels := 0
		for _, o := range sent.all() {
			if o.Op == rgwcls.OpCancel {
				cancels++
				i, err := strconv.ParseUint(strings.TrimPrefix(o.Tag, "tag-"), 10, 64)
				Expect(err).NotTo(HaveOccurred())
				Expect(o.Ver.Epoch).To(And(BeNumerically(">=", i+1), BeNumerically("<", n)), o.Tag)
			}
		}
		Expect(cancels).NotTo(BeZero())
	})

	It("sends a completion that a newer one overtakes while its shard is looked up as a cancel", func(ctx SpecContext) {
		hold(ctx)
		prepared(ctx, key, "older")
		older, newer := st.NewIndexOpForTest(rec, key, "older"), prepared(ctx, key, "newer") // older has yet to look its shard up
		release := sync.OnceFunc(st.HoldPoolsForTest())
		DeferCleanup(release)
		complete("ADD", older, ver(2))
		stacks := make([]byte, 1<<22)
		goroutines := func() string { return string(stacks[:runtime.Stack(stacks, true)]) }
		Eventually(goroutines).WithTimeout(10*time.Second).Should(ContainSubstring("driver.(*poolCache).get("), "the look-up waits")
		complete("ADD", newer, ver(3))
		Eventually(landed).WithTimeout(5 * time.Second).Should(Equal([]string{"newer"}))
		release()
		drained()
		o := sent.all()[1]
		Expect([]any{o.Tag, o.Op, o.Ver}).To(Equal([]any{"older", rgwcls.OpCancel, ver(2)}))
		listsAs(3)
	})

	It("remembers an entry's newest completion for a second after the last has answered, and has older ones go below it", func(ctx SpecContext) {
		hold(ctx)
		Expect(st.OrderMemoryForTest()).To(Equal(time.Second))
		const memory = 500 * time.Millisecond
		st.SetOrderMemoryForTest(memory)
		newest, loser, older := prepared(ctx, key, "newest"), prepared(ctx, key, "loser"), prepared(ctx, key, "older")
		complete("ADD", newest, ver(9))
		drained()
		time.Sleep(memory * 3 / 5)
		complete("CANCEL", loser, rgwcls.EntryVer{})
		drained()
		time.Sleep(memory * 3 / 5) // the memory runs anew from the cancel's answer
		complete("ADD", older, ver(8))
		drained()
		listsAs(9)
		for _, o := range sent.all()[1:] {
			Expect(o.Op).To(Equal(rgwcls.OpCancel), o.Tag)
			Expect(o.Ver).To(Equal(ver(8)), o.Tag)
		}
		forgotten()

		complete("ADD", prepared(ctx, key, "later"), ver(8))
		drained()
		Expect(sent.all()[3].Op).To(Equal(rgwcls.OpAdd), "as it is")
		listsAs(9) // the class skips it
	})

	It("keeps an entry's order while a completion is unanswered, however long", func(ctx SpecContext) {
		open := hold(ctx, "slow")
		const memory = 50 * time.Millisecond
		st.SetOrderMemoryForTest(memory)
		first, slow, last := prepared(ctx, key, "first"), prepared(ctx, key, "slow"), prepared(ctx, key, "last")
		complete("ADD", first, ver(2))
		drained()
		complete("ADD", slow, ver(4))
		time.Sleep(3 * memory)
		complete("ADD", last, ver(3))
		Eventually(landed).Should(Equal([]string{"first", "last"}))
		Expect(sent.all()[1].Op).To(Equal(rgwcls.OpCancel))
		open("slow")
		forgotten()
		listsAs(4)
	})

	It("keeps an entry's order though the timer of one before it, already forgotten, fires", func(ctx SpecContext) {
		open := hold(ctx, "newest")
		const memory = 100 * time.Millisecond
		st.SetOrderMemoryForTest(memory)
		before, newest, older := prepared(ctx, key, "before"), prepared(ctx, key, "newest"), prepared(ctx, key, "older")
		complete("ADD", before, ver(2))
		drained()
		st.DropOrdersForTest()
		complete("ADD", newest, ver(4))
		time.Sleep(2 * memory)
		complete("ADD", older, ver(3))
		Eventually(landed).Should(Equal([]string{"before", "older"}))
		Expect(sent.all()[1].Op).To(Equal(rgwcls.OpCancel))
		open("newest")
		drained()
		listsAs(4)
	})

	It("keeps no order for an entry whose only completions are cancels", func(ctx SpecContext) {
		open := hold(ctx, "loser")
		complete("CANCEL", prepared(ctx, key, "loser"), rgwcls.EntryVer{})
		all, _ := st.OrderedEntriesForTest()
		Expect(all).To(BeZero())
		open("loser")
		drained()
		Expect(sent.all()[0].Ver).To(Equal(rgwcls.EntryVer{Pool: -1}))
	})

	for _, tc := range []struct {
		name, op string
		v, below rgwcls.EntryVer
		lists    uint64
	}{
		{"an ADD of another pool", "ADD", rgwcls.EntryVer{Pool: 8, Epoch: 3}, rgwcls.EntryVer{Pool: 8, Epoch: 2}, 3},
		{"a DEL at epoch 0", "DEL", ver(0), ver(0), 0},
	} {
		It(fmt.Sprintf("takes %s for the newest, as the class applies it over any", tc.name), func(ctx SpecContext) {
			hold(ctx)
			high, last := prepared(ctx, key, "high"), prepared(ctx, key, "last")
			complete("ADD", high, ver(9))
			drained()
			complete(tc.op, last, tc.v)
			drained()
			listsAs(tc.lists)
			complete("CANCEL", prepared(ctx, key, "loser"), rgwcls.EntryVer{})
			drained()
			Expect(sent.all()[2].Ver).To(Equal(tc.below))
		})
	}

	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		It(fmt.Sprintf("lists the newest of three overlapping writes when the oldest completes last, on %s", r), func(ctx SpecContext) {
			open := holdOn(ctx, r, "newest", "middle")
			newest, middle, oldest := prepared(ctx, key, "newest"), prepared(ctx, key, "middle"), prepared(ctx, key, "oldest")
			complete("ADD", newest, ver(5))
			complete("ADD", middle, ver(4))
			open("newest")
			Eventually(landed).Should(Equal([]string{"newest"}))
			open("middle")
			drained()
			complete("ADD", oldest, ver(3))
			drained()
			listsAs(5)
		})
		It(fmt.Sprintf("lists the newest write though one of an older epoch comes after the cancel of a third, on %s", r), func(ctx SpecContext) {
			open := holdOn(ctx, r, "newest")
			newest, loser, older := prepared(ctx, key, "newest"), prepared(ctx, key, "loser"), prepared(ctx, key, "older")
			complete("ADD", newest, ver(9))
			complete("CANCEL", loser, rgwcls.EntryVer{})
			complete("ADD", older, ver(8))
			open("newest")
			drained()
			listsAs(9)
		})
	}

	// elsewhere opens another gateway of the bucket.
	elsewhere := func(ctx context.Context, r denc.Release) *driver.Store {
		GinkgoHelper()
		g, err := driver.Open(ctx, c, conf(nil), driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		return g
	}
	preparedBy := func(ctx context.Context, g *driver.Store, k meta.ObjKey, tag string) *driver.IndexOp {
		GinkgoHelper()
		x := g.NewIndexOpForTest(rec, k, tag)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		return x
	}
	// DELETEs that find the object gone complete at the version of the removal
	// that took it, or later ones as other objects of its placement group are
	// written. The class skips every one of them behind a newer write, as long
	// as no cancel leaves the entry a version below theirs.
	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		isWrites := func() {
			GinkgoHelper()
			listsAs(9)
			Expect(c.Header(rookIndexPool, "", oid).Stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(1))
		}
		It(fmt.Sprintf("leaves another gateway's newer write listed when the first of two DELs of one epoch lands behind it, on %s", r), func(ctx SpecContext) {
			open := holdOn(ctx, r, "first")
			first, second := prepared(ctx, key, "first"), prepared(ctx, key, "second")
			writer := elsewhere(ctx, r)
			write := preparedBy(ctx, writer, key, "write")
			complete("DEL", first, ver(8))
			hasLeft("first")
			complete("ADD", write, ver(9))
			settle(writer)
			complete("DEL", second, ver(8))
			Consistently(func() string { en, _ := c.Entry(rookIndexPool, "", oid, "k"); return en.Tag }).
				WithTimeout(100*time.Millisecond).Should(Equal("write"), "time for the second to land")
			open("first")
			drained()
			isWrites()
		})
		It(fmt.Sprintf("leaves another gateway's newer write listed when a third's DEL of the epoch of two before it lands last, on %s", r), func(ctx SpecContext) {
			holdOn(ctx, r)
			first, second := prepared(ctx, key, "first"), prepared(ctx, key, "second")
			writer, deleter := elsewhere(ctx, r), elsewhere(ctx, r)
			write, third := preparedBy(ctx, writer, key, "write"), preparedBy(ctx, deleter, key, "third")
			complete("ADD", write, ver(9))
			settle(writer)
			complete("DEL", first, ver(8))
			complete("DEL", second, ver(8))
			drained()
			complete("DEL", third, ver(8))
			settle(deleter)
			isWrites()
		})
		It(fmt.Sprintf("leaves another gateway's newer write listed when it lands between the DELs of rising epochs of this one, on %s", r), func(ctx SpecContext) {
			open := holdOn(ctx, r, "first")
			first, second, third := prepared(ctx, key, "first"), prepared(ctx, key, "second"), prepared(ctx, key, "third")
			writer := elsewhere(ctx, r)
			write := preparedBy(ctx, writer, key, "write")
			complete("DEL", first, ver(6))
			hasLeft("first")
			complete("DEL", second, ver(7))
			time.Sleep(50 * time.Millisecond) // for the second to land, if none holds it
			complete("ADD", write, ver(9))
			settle(writer)
			complete("DEL", third, ver(8))
			time.Sleep(50 * time.Millisecond) // and the third
			open("first")
			drained()
			isWrites()
		})
	}

	It("lists the newest write though the only ones after it are older", func(ctx SpecContext) {
		open := hold(ctx, "newest", "oldest", "older")
		newest, oldest, older := prepared(ctx, key, "newest"), prepared(ctx, key, "oldest"), prepared(ctx, key, "older")
		complete("ADD", newest, ver(9))
		complete("ADD", oldest, ver(6))
		complete("ADD", older, ver(7))
		open("newest")
		Eventually(landed).Should(Equal([]string{"newest"}))
		open("oldest")
		Eventually(landed).Should(Equal([]string{"newest", "oldest"}))
		open("older")
		drained()
		listsAs(9)
	})

	It("removes with an older DEL the entries it lists, and their stats", func(ctx SpecContext) {
		hold(ctx)
		for _, name := range []string{"p1", "p2"} {
			x := st.NewIndexOpForTest(rec, meta.ObjKey{Name: name}, "t-"+name)
			x.SetHashNameForTest("k")
			Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			x.Complete(ver(1), rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Size: 10, AccountedSize: 10})
		}
		drained()
		stats := func() uint64 { return c.Header(rookIndexPool, "", oid).Stats[rgwcls.CategoryMain].NumEntries }
		Expect(stats()).To(BeEquivalentTo(2))
		newest, older := prepared(ctx, key, "newest"), prepared(ctx, key, "older")
		older.SetRemoveObjsForTest([]rgwcls.ObjKey{{Name: "p1"}, {Name: "p2"}})
		complete("DEL", newest, ver(4))
		drained()
		complete("DEL", older, ver(3))
		drained()
		all := sent.all()
		Expect(all[len(all)-1].Op).To(Equal(rgwcls.OpCancel))
		for _, name := range []string{"p1", "p2"} {
			_, ok := c.Entry(rookIndexPool, "", oid, name)
			Expect(ok).To(BeFalse(), name)
		}
		Expect(stats()).To(BeZero())
	})

	It("sends each completion at once as it is in a zone that logs its bucket index", func(ctx SpecContext) {
		open := hold(ctx, "first")
		st.SetLogDataForTest(true)
		xs := []*driver.IndexOp{prepared(ctx, key, "first"), prepared(ctx, key, "second"), prepared(ctx, key, "third"), prepared(ctx, key, "older")}
		for i, epoch := range []uint64{2, 3, 5, 4} {
			complete("ADD", xs[i], ver(epoch))
		}
		Eventually(landed).Should(ConsistOf("second", "third", "older"))
		open("first")
		drained()
		for _, o := range sent.all() {
			Expect(o.Op).To(Equal(rgwcls.OpAdd), "%s: the class logs no cancel", o.Tag)
			Expect(o.LogOp).To(BeTrue(), o.Tag)
		}
	})

	It("lists the newest write when a reshard refused its completion before those of two older ones", func(ctx SpecContext) {
		open := hold(ctx, "oldest", "older")
		oldest, older, newest := prepared(ctx, key, "oldest"), prepared(ctx, key, "older"), prepared(ctx, key, "newest")
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		complete("ADD", oldest, ver(2))
		hasLeft("oldest")
		complete("ADD", older, ver(3))
		hasLeft("older")
		complete("ADD", newest, ver(4))
		Eventually(st.QueuedCompletionsForTest).Should(Equal(1))
		open("oldest")
		Eventually(st.QueuedCompletionsForTest).Should(Equal(2))
		open("older")
		Eventually(st.QueuedCompletionsForTest).Should(Equal(3))
		setReshardStatus(ctx, c, oid, rgwcls.ReshardNone)
		stop := runStore(ctx, st)
		drained()
		Expect(landed()[3:]).To(Equal([]string{"newest", "oldest", "older"}), "the retries")
		listsAs(4)
		Expect(stop()).To(Succeed())
	})

	It("forgets an entry whose completion the queue already holds the same as", func(ctx SpecContext) {
		hold(ctx)
		x := prepared(ctx, key, "tag")
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		complete("ADD", x, ver(0))
		complete("ADD", x, ver(0))
		Eventually(landed).WithTimeout(5 * time.Second).Should(Equal([]string{"tag", "tag"}))
		setReshardStatus(ctx, c, oid, rgwcls.ReshardNone)
		stop := runStore(ctx, st)
		forgotten()
		Expect(landed()).To(HaveLen(3), "one retry for both")
		Expect(stop()).To(Succeed())
	})

	It("forgets an entry once the retry of its one completion has answered, or a stop has abandoned it", func(ctx SpecContext) {
		hold(ctx)
		refused := func(tag string, epoch uint64) {
			GinkgoHelper()
			x := prepared(ctx, key, tag)
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
			complete("ADD", x, ver(epoch))
			Eventually(st.QueuedCompletionsForTest).Should(Equal(1))
			_, unanswered := st.OrderedEntriesForTest()
			Expect(unanswered).To(Equal(1))
		}
		refused("retried", 2)
		setReshardStatus(ctx, c, oid, rgwcls.ReshardNone)
		stop := runStore(ctx, st)
		forgotten()
		Expect(stop()).To(Succeed())

		hold(ctx)
		refused("abandoned", 3)
		ended, cancel := context.WithCancel(ctx)
		cancel()
		Expect(st.Run(ended)).To(Succeed())
		forgotten()
	})

	It("drops a complete the class refuses for any other reason, and logs it", func(ctx SpecContext) {
		var buf syncBuffer
		DeferCleanup(driver.CaptureLog(&buf))
		x := s.NewIndexOpForTest(rec, key, "never-prepared")
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() []rgwcls.CompleteOp { return sent.all() }).Should(HaveLen(1))
		Eventually(s.PendingCompletionsForTest).Should(BeZero())
		Eventually(buf.String).Should(ContainSubstring("bucket index completion failed"))
		_, ok := c.Entry(rookIndexPool, "", oid, "k")
		Expect(ok).To(BeFalse(), "EINVAL: the tag was never pending (cls_rgw.cc:1069-1078)")
	})

	It("drops a queued completion whose bucket instance cannot be read again, and logs it", func(ctx SpecContext) {
		var buf syncBuffer
		DeferCleanup(driver.CaptureLog(&buf))
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		c.Remove(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() []rgwcls.CompleteOp { return sent.all() }).Should(HaveLen(1))
		stop := run(ctx)
		Eventually(s.PendingCompletionsForTest).WithTimeout(5 * time.Second).Should(BeZero())
		Expect(buf.String()).To(ContainSubstring("bucket index completion dropped"))
		Expect(sent.all()).To(HaveLen(1), "process() continues past a BucketShard it cannot init, rgw_rados.cc:898-903 at v19.2.6")
		en, _ := c.Entry(rookIndexPool, "", oid, "k")
		Expect(en.PendingMap).To(HaveLen(1), "left pending for listing to reconcile")
		Expect(stop()).To(Succeed())
	})

	It("drops a retried completion the shard refuses for another reason, and logs it", func(ctx SpecContext) {
		var buf syncBuffer
		DeferCleanup(driver.CaptureLog(&buf))
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() []rgwcls.CompleteOp { return sent.all() }).Should(HaveLen(1))
		c.Remove(rookIndexPool, "", oid)
		stop := run(ctx)
		Eventually(s.PendingCompletionsForTest).WithTimeout(5 * time.Second).Should(BeZero())
		Expect(buf.String()).To(ContainSubstring("bucket index completion failed after a reshard"))
		Expect(sent.all()).To(HaveLen(2), "the retry was sent once: the bucket read again names the same missing shard, and process() logs and moves on, rgw_rados.cc:925-929 at v19.2.6")
		Expect(stop()).To(Succeed())
	})

	It("stops with Run, abandoning the retry it is waiting on", func(ctx SpecContext) {
		s.SetReshardWaitForTest(time.Hour)
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		setReshardStatus(ctx, c, oid, rgwcls.ReshardInProgress)
		stop := run(ctx)
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Eventually(func() int { return c.Reads(rookIndexPool, "", oid) }).WithTimeout(5 * time.Second).Should(BeNumerically(">=", 1))
		Expect(stop()).To(Succeed())
		Eventually(s.PendingCompletionsForTest).Should(BeZero())
	})

	It("sends nothing once Run has stopped", func(ctx SpecContext) {
		var buf syncBuffer
		DeferCleanup(driver.CaptureLog(&buf))
		x := s.NewIndexOpForTest(rec, key, "tag")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		stop := run(ctx)
		Expect(stop()).To(Succeed())
		x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		Expect(s.PendingCompletionsForTest()).To(BeZero())
		Expect(sent.all()).To(BeEmpty())
		Expect(buf.String()).To(ContainSubstring("bucket index completion dropped"))
	})
})
