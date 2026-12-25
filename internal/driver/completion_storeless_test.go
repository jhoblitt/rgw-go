package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"runtime"
	"strconv"
	"strings"
	"sync"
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

// completeOps records the bucket_complete_op requests that gateways send, in
// order.
type completeOps struct {
	mu  sync.Mutex
	ops []rgwcls.CompleteOp
}

func (r *completeOps) record(steps []radosclient.Step) {
	for _, st := range steps {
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

// runStore starts s's workers until the returned stop is called, and stop
// reports what Run returned.
func runStore(ctx context.Context, s *driver.Store) (stop func() error) {
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- s.Run(runCtx) }()
	return func() error {
		cancel()
		var err error
		Eventually(done).WithTimeout(10 * time.Second).Should(Receive(&err))
		return err
	}
}

// nameOnShard is the first of o0, o1, ... whose shard of rec is oid when
// same, and another when not.
func nameOnShard(rec *op.BucketRecord, oid string, same bool) string {
	for i := 0; ; i++ {
		if name := fmt.Sprintf("o%d", i); (indexShardOID(rec, name) == oid) == same {
			return name
		}
	}
}

// The order of an entry's completions as one gateway sends them.
var _ = Describe("the completion manager", func() {
	const bucketID = "zone-ceph-objectstore.4156.1"
	var (
		c    *fakerados.Cluster
		sent *completeOps
		rec  *op.BucketRecord
		key  meta.ObjKey
		oid  string
	)
	BeforeEach(func() {
		c = newIndexCluster()
		key = meta.ObjKey{Name: "k"}
		sent = &completeOps{}
		rec = testBucket(bucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		oid = indexShardOID(rec, "k")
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
			lands.record(w.Steps())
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
		other := prepared(ctx, meta.ObjKey{Name: nameOnShard(rec, oid, true)}, "another entry on the shard")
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
})
