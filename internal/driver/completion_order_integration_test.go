//go:build integration

package driver_test

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	"github.com/jhoblitt/rgw-go/internal/cephconf"
	"github.com/jhoblitt/rgw-go/internal/cls/gc"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// sendFunc sends a write op as its pool would.
type sendFunc = func() (uint64, error)

// aroundOps is a cluster whose every write goes through around, and that runs
// beforeRead, when it is set, before every read.
type aroundOps struct {
	radosclient.Cluster
	around     func(o *radosclient.WriteOp, send sendFunc) (uint64, error)
	beforeRead func(o *radosclient.ReadOp)
}

func (c *aroundOps) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &aroundOpsPool{Pool: p, c: c}, nil
}

type aroundOpsPool struct {
	radosclient.Pool
	c *aroundOps
}

func (p *aroundOpsPool) Write(ctx context.Context, oid string, o *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	return p.c.around(o, func() (uint64, error) { return p.Pool.Write(ctx, oid, o, flags) })
}

func (p *aroundOpsPool) Read(ctx context.Context, oid string, o *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	if p.c.beforeRead != nil {
		p.c.beforeRead(o)
	}
	return p.Pool.Read(ctx, oid, o, flags)
}

// removesHead reports whether o removes an object's head.
func removesHead(o *radosclient.WriteOp) bool {
	for _, st := range o.Steps() {
		if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "obj_remove" {
			return true
		}
	}
	return false
}

// headWritesOf numbers the head writes sent while it is armed, from 1, and
// runs fn just before each: the first of an unconditional write is its
// exclusive create, the second its first guarded write. A head write fn
// itself sends is not counted.
type headWritesOf struct {
	n    atomic.Int32
	busy atomic.Bool
	fn   func(attempt int)
}

func (h *headWritesOf) around(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
	if storesHead(w) && h.busy.CompareAndSwap(false, true) {
		h.fn(int(h.n.Add(1)))
		h.busy.Store(false)
	}
	return send()
}

// lateCompletions holds a gateway's index completions until after closes, and
// then sends them in the order they came, as librados would have.
type lateCompletions struct {
	after chan struct{}

	mu   sync.Mutex
	last chan struct{} // closed once the latest to come has answered
	vers []rgwcls.EntryVer
}

func (l *lateCompletions) hold(v rgwcls.EntryVer, send sendFunc) (uint64, error) {
	l.mu.Lock()
	before, answered := l.last, make(chan struct{})
	l.last = answered
	l.vers = append(l.vers, v)
	l.mu.Unlock()
	defer close(answered)
	<-l.after
	if before != nil {
		<-before
	}
	return send()
}

var _ = Describe("a write of a key that other requests race for, on a cluster", Label("integration"), func() {
	var (
		key    meta.ObjKey
		conf   string
		writes *driver.Store
		rec    *op.BucketRecord
		attrs  map[string][]byte
		put    func(ctx context.Context, s *driver.Store, tag, body string)
	)
	openWith := func(ctx context.Context, c *aroundOps) *driver.Store {
		GinkgoHelper()
		var site struct{ Realm, ZoneGroup, Zone string }
		cephtest.ReadManifest(conf, &site)
		raw, err := goceph.Connect(ctx, goceph.Config{ConfigFile: conf, Args: []string{
			"--rgw-realm=" + site.Realm, "--rgw-zonegroup=" + site.ZoneGroup, "--rgw-zone=" + site.Zone,
		}})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(raw.Close()).To(Succeed()) })
		c.Cluster = raw
		s, err := driver.Open(ctx, c, cephconf.NewOptions(raw), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		return s
	}
	open := func(ctx context.Context, around func(o *radosclient.WriteOp, send sendFunc) (uint64, error)) *driver.Store {
		GinkgoHelper()
		return openWith(ctx, &aroundOps{around: around})
	}
	del := func(ctx context.Context, s *driver.Store) {
		GinkgoHelper()
		_, err := s.DeleteObject(ctx, rec, key, op.DeleteParams{Again: permitted})
		Expect(err).NotTo(HaveOccurred())
	}
	BeforeEach(func(ctx SpecContext) {
		const name = "rgw-go-order"
		key = meta.ObjKey{Name: "k"}
		conf = cephtest.Conf()
		writes = open(ctx, func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) { return send() })
		user := &op.UserRecord{Info: meta.NewUserInfo()}
		user.Info.UserID, user.Info.DisplayName = meta.UserID{ID: name}, name
		Expect(writes.PutUser(ctx, user, op.PutUserOptions{})).To(Succeed())
		DeferCleanup(func(ctx SpecContext) {
			u, err := writes.GetUser(ctx, user.Info.UserID)
			Expect(err).NotTo(HaveOccurred())
			Expect(writes.RemoveUser(ctx, u)).To(Succeed())
		})
		owner := meta.UserOwner(user.Info.UserID)
		zg := writes.ZoneGroup()
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(owner, name))}
		var err error
		rec, err = writes.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: owner, Zonegroup: zg.ID, Placement: zg.DefaultPlacement, Attrs: attrs, Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func(ctx SpecContext) {
			del(ctx, writes)
			settle(writes)
			Expect(writes.DeleteBucket(ctx, rec)).To(Succeed())
		})
		put = func(ctx context.Context, s *driver.Store, tag, body string) {
			GinkgoHelper()
			_, perr := s.PutObject(ctx, rec, key, strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body)), Tag: tag})
			Expect(perr).NotTo(HaveOccurred())
		}
	})
	isListed := func(ctx context.Context, body string) {
		GinkgoHelper()
		st, err := writes.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue())
		Expect(st.Size).To(BeEquivalentTo(len(body)))
		res, err := writes.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(HaveLen(1), "the write is listed")
		Expect(res.Entries[0].ETag).To(Equal(st.ETag), "the write is listed as itself")
		out, err := cephtest.RadosgwAdmin(ctx, conf, "bucket", "stats", "--bucket="+rec.Info.Bucket.Name)
		Expect(err).NotTo(HaveOccurred())
		var stats struct {
			Usage map[string]struct {
				NumObjects uint64 `json:"num_objects"`
				Size       uint64 `json:"size"`
			} `json:"usage"`
		}
		Expect(json.Unmarshal(out, &stats)).To(Succeed())
		Expect(stats.Usage["rgw.main"].NumObjects).To(BeEquivalentTo(1), "radosgw counts it")
		Expect(stats.Usage["rgw.main"].Size).To(Equal(st.Size), "radosgw counts its size")
	}

	// DELETEs that race for one head and find it gone complete at the version of
	// the one that removed it. The class skips each behind a newer write, unless
	// one of a lower version has landed there first (docs/ceph-upstream-bugs.md,
	// "cls_rgw complete_op writes a stale epoch back when it cancels"). So had a
	// gateway sent the second of its own as a cancel one epoch lower, the third
	// gateway's would remove the write's entry. That one's removes the head, as a
	// DELETE that finds it gone is decided on what is stored.
	It("is listed behind the late DELETEs of the object before it, two through one gateway and one through a third", func(ctx SpecContext) {
		first, third := &lateCompletions{after: make(chan struct{})}, &lateCompletions{after: make(chan struct{})}
		var removals sync.WaitGroup
		removals.Add(3)
		removed := make(chan struct{})
		racing := func(l *lateCompletions) *driver.Store {
			return open(ctx, func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				// One that is decided on its entry follows as a cancel, at the entry's version.
				if cp, ok := completionOf(o); ok && cp.Op != rgwcls.OpCancel {
					return l.hold(cp.Ver, send)
				}
				if removesHead(o) {
					removals.Done()
					removals.Wait()
					if l == third {
						defer close(removed)
					} else {
						<-removed
					}
				}
				return send()
			})
		}
		one, other := racing(first), racing(third)
		put(ctx, writes, "old", "old")
		settle(writes)
		var deletes sync.WaitGroup
		for _, s := range []*driver.Store{one, one, other} {
			deletes.Go(func() {
				defer GinkgoRecover()
				del(ctx, s)
			})
		}
		deletes.Wait()
		const body = "the new one"
		put(ctx, writes, "new", body)
		settle(writes)
		st, err := writes.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		close(first.after)
		settle(one)
		close(third.after)
		settle(other)
		vers := append(first.vers, third.vers...)
		Expect(vers).To(HaveLen(3))
		for _, v := range vers {
			Expect(v.Epoch).To(BeNumerically("<", st.Epoch), "the DELETEs came before the write")
		}
		isListed(ctx, body)
	})

	// The loser's cancel at radosgw's -1:0 would let the first write's completion
	// apply over the second's.
	It("is listed as itself when the write before it, through the same gateway, completes behind a loser's cancel", func(ctx SpecContext) {
		put(ctx, writes, "old", "old")
		settle(writes)
		const body = "the second one"
		held, completed := make(chan struct{}), make(chan struct{})
		var (
			racing atomic.Bool
			one    *driver.Store
		)
		h := &headWritesOf{fn: func(attempt int) {
			if attempt == 2 {
				put(ctx, one, "second", body)
				Eventually(completed).WithTimeout(5*time.Second).Should(BeClosed(), "the second write is completed before the loser cancels")
			}
		}}
		one = open(ctx, func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			cp, ok := completionOf(o)
			switch {
			case ok && cp.Tag == "first":
				<-held
			case ok && cp.Tag == "second":
				defer close(completed)
			case !ok && racing.Load():
				return h.around(o, send)
			}
			return send()
		})
		put(ctx, one, "first", "the first")
		racing.Store(true)
		put(ctx, one, "loser", "a loser")
		Eventually(one.PendingCompletionsForTest).WithTimeout(5*time.Second).Should(Equal(1), "all but the first write's completion have answered")
		close(held)
		settle(one)
		isListed(ctx, body)
	})

	// A completion asks for its upload's lock again once its head is written, and
	// only then queues what it replaced and completes its index entry, which is
	// when the entry's order judges it (docs/differences.md,
	// "CompleteMultipartUpload checks its lock again once its head is written").
	It("is listed as itself when the multipart completion before it, through the same gateway, was still asking for its lock", func(ctx SpecContext) {
		put(ctx, writes, "old", strings.Repeat("o", 5<<20)) // a tail for the completion to queue
		settle(writes)
		up, err := writes.CreateUpload(ctx, rec, key, op.UploadParams{
			Owner: rec.Info.Owner, OwnerName: "rgw-go-order", Placement: rec.Info.PlacementRule, Attrs: attrs,
		})
		Expect(err).NotTo(HaveOccurred())
		part, err := writes.PutPart(ctx, up, 1, strings.NewReader("a part"), op.PutParams{Attrs: attrs, Size: 6})
		Expect(err).NotTo(HaveOccurred())
		settle(writes)
		up.WriteTag = "multipart"

		const body = "the second one"
		var (
			one    *driver.Store
			others atomic.Bool // the other writes run
			landed atomic.Bool // the completion's head is written
			mu     sync.Mutex
			steps  []string // of the completion, in the order they reach the cluster
		)
		did := func(step string) {
			mu.Lock()
			defer mu.Unlock()
			steps = append(steps, step)
		}
		h := &headWritesOf{fn: func(attempt int) {
			if attempt == 2 {
				put(ctx, one, "second", body)
				Eventually(one.PendingCompletionsForTest).WithTimeout(5*time.Second).Should(BeZero(), "the second write is completed before the loser cancels")
			}
		}}
		one = openWith(ctx, &aroundOps{
			around: func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if others.Load() {
					return h.around(o, send)
				}
				cp, ok := completionOf(o)
				switch {
				case ok && cp.Tag == up.WriteTag:
					did("completes its index entry")
				case callsMethod(o.Steps(), gc.MethodQueueEnqueue):
					did("queues the old tail")
				case storesHead(o):
					v, werr := send()
					if werr == nil {
						did("writes its head")
						landed.Store(true)
					}
					return v, werr
				}
				return send()
			},
			beforeRead: func(o *radosclient.ReadOp) {
				if others.Load() || !callsMethod(o.Steps(), "assert_locked") {
					return
				}
				did("asks for its lock")
				if !landed.Load() {
					return // before it writes over the old object
				}
				others.Store(true)
				defer others.Store(false)
				put(ctx, one, "loser", "a loser")
				Eventually(one.PendingCompletionsForTest).WithTimeout(5*time.Second).Should(BeZero(), "the loser has canceled")
			},
		})
		Expect(one.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: part.ETag}})).Error().NotTo(HaveOccurred())
		settle(one)
		Expect(steps).To(Equal([]string{"asks for its lock", "writes its head", "asks for its lock", "queues the old tail", "completes its index entry"}))
		isListed(ctx, body)
	})
})
