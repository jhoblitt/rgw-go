//go:build integration

package driver_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// cancelsOp matches the cancel of an index op of tag.
func cancelsOp(tag string) cephtap.Match {
	return cephtap.Step(func(x *radosclient.ExecStep) bool {
		if x.Method != "bucket_complete_op" {
			return false
		}
		o := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In))
		return o.Op == rgwcls.OpCancel && (tag == "" || o.Tag == tag)
	})
}

// inTime bounds a spec that waits for a gateway with its context, so that it fails,
// and does not hold up the suite, where what it waits for never comes.
const inTime = SpecTimeout(time.Minute)

// awaits holds a hook until done closes, or the spec whose context ctx is ends.
func awaits(ctx context.Context, done <-chan struct{}) {
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// A cancel, by whichever of its senders, of an op on a version's entry.
var _ = Describe("the version of an index entry", cephtest.CheckCluster, func() {
	const pool = 7
	var (
		c       *site
		s, late *driver.Store // late sends what another gateway does
		rec     *op.BucketRecord
		oid     string
		key     meta.ObjKey
	)
	ver := func(epoch uint64) rgwcls.EntryVer { return rgwcls.EntryVer{Pool: pool, Epoch: epoch} }
	prepares := func(ctx context.Context, g *driver.Store, tag string, mod rgwcls.ModifyOp) *driver.IndexOp {
		GinkgoHelper()
		x := g.NewIndexOpForTest(rec, key, tag)
		Expect(x.Prepare(ctx, mod)).To(Succeed())
		return x
	}
	adds := func(g *driver.Store, x *driver.IndexOp, epoch uint64) {
		GinkgoHelper()
		x.Complete(ver(epoch), rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, ETag: strconv.FormatUint(epoch, 10)})
		settle(g)
	}
	removes := func(ctx context.Context, epoch uint64) {
		GinkgoHelper()
		prepares(ctx, late, "removal", rgwcls.OpDel).CompleteDel(ver(epoch), time.Time{})
		settle(late)
	}
	entry := func() (rgwcls.DirEntry, bool) {
		GinkgoHelper()
		return c.InstanceEntry(rookIndexPool, "", oid, rgwcls.ObjKey{Name: "k", Instance: "v1"})
	}
	pending := func(en rgwcls.DirEntry) (tags []string) {
		for _, p := range en.PendingMap {
			tags = append(tags, p.Tag)
		}
		return tags
	}
	BeforeEach(func(ctx SpecContext) {
		c, key = newIndexSite(ctx), meta.ObjKey{Name: "k", Instance: "v1"}
		rec = testBucket("zone-ceph-objectstore.4156.1", 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		oid = indexShardOID(rec, "k")
		for _, g := range []**driver.Store{&s, &late} {
			var err error
			*g, err = openOn(ctx, c, nil, driver.Options{})
			Expect(err).NotTo(HaveOccurred())
		}
	})

	// Each ends an op of gateway s: the one prepared under tag, or without one
	// an op that it prepares itself.
	type sender struct {
		what string
		tag  string
		send func(ctx context.Context, mine *driver.IndexOp) error
	}
	for _, by := range []sender{
		{"a canceled write", "mine", func(_ context.Context, mine *driver.IndexOp) error {
			mine.Cancel()
			settle(s)
			return nil
		}},
		{"an abort that cancels an op past the tag timeout", "mine", func(ctx context.Context, _ *driver.IndexOp) error {
			return s.CancelPendingOpForTest(ctx, rec, key, "mine")
		}},
		{"a relist's reset", "", func(ctx context.Context, _ *driver.IndexOp) error {
			return s.ResetCurrentForTest(ctx, rec, key)
		}},
	} {
		It("stays as it was under "+by.what, func(ctx SpecContext) {
			adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
			prepares(ctx, late, "other", rgwcls.OpAdd)
			var mine *driver.IndexOp
			if by.tag != "" {
				mine = prepares(ctx, s, by.tag, rgwcls.OpAdd)
			}
			Expect(by.send(ctx, mine)).To(Succeed())
			en, _ := entry()
			Expect([]any{en.Exists, en.Meta.ETag, en.Ver}).To(Equal([]any{true, "10", ver(10)}))
			Expect(pending(en)).To(Equal([]string{"other"}))
		}, inTime)
		// What lands between the entry's read and the cancel.
		for _, between := range []struct {
			what   string
			does   func(ctx context.Context)
			leaves func()
		}{
			{"a prepare", func(ctx context.Context) { prepares(ctx, late, "another", rgwcls.OpAdd) }, func() {
				en, _ := entry()
				Expect(en.Ver).To(Equal(ver(10)))
				Expect(pending(en)).To(Equal([]string{"another"}))
			}},
			{"a newer completion", func(ctx context.Context) { adds(late, prepares(ctx, late, "newer", rgwcls.OpAdd), 12) }, func() {
				en, _ := entry()
				Expect([]any{en.Meta.ETag, en.Ver}).To(Equal([]any{"12", ver(12)}))
				Expect(en.PendingMap).To(BeEmpty())
			}},
			{"a removal", func(ctx context.Context) { removes(ctx, 13) }, func() {
				_, ok := entry()
				Expect(ok).To(BeFalse(), "the entry of a version that is gone")
			}},
			{"a removal under a write whose completion is late", func(ctx context.Context) {
				w := prepares(ctx, late, "late", rgwcls.OpAdd)
				removes(ctx, 13)
				DeferCleanup(func() {
					adds(late, w, 11)
					_, ok := entry()
					Expect(ok).To(BeFalse(), "the entry of a version that is gone")
				})
			}, func() {
				en, _ := entry()
				Expect([]any{en.Exists, en.Ver}).To(Equal([]any{false, ver(13)}))
				Expect(pending(en)).To(Equal([]string{"late"}))
			}},
		} {
			It(fmt.Sprintf("is what %s left, where it lands as %s reaches the entry", between.what, by.what), func(ctx SpecContext) {
				adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
				var mine *driver.IndexOp
				if by.tag != "" {
					mine = prepares(ctx, s, by.tag, rgwcls.OpAdd)
				}
				c.On(cancelsOp(by.tag)).Before(func(ctx context.Context, _ cephtap.Op) { between.does(ctx) }).Send()
				Expect(by.send(ctx, mine)).To(Succeed())
				between.leaves()
			}, inTime)
		}
	}

	It("stays as it was under the cancel of an older write by the gateway of a newer", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 20)
		// s knows its own completion at 9, which the class skips.
		older, newer := prepares(ctx, s, "older", rgwcls.OpAdd), prepares(ctx, s, "newer", rgwcls.OpAdd)
		held := c.On(cephtap.Calls("bucket_complete_op")).Hold()
		DeferCleanup(held.Open)
		newer.Complete(ver(9), rgwcls.DirEntryMeta{})
		completion := held.Next(ctx)
		older.Cancel()
		Eventually(s.PendingCompletionsForTest).WithTimeout(soon).Should(Equal(1))
		en, _ := entry()
		Expect(en.Ver).To(Equal(ver(20)))
		completion.Send()
	}, inTime)

	It("waits for the completions of its gateway before an abort's cancel", func(ctx SpecContext) {
		older, newer := prepares(ctx, late, "older", rgwcls.OpAdd), prepares(ctx, s, "newer", rgwcls.OpAdd)
		adds(late, older, 10)
		prepares(ctx, late, "stopped", rgwcls.OpAdd)
		held := c.On(cephtap.Calls("bucket_complete_op")).Hold()
		DeferCleanup(held.Open)
		newer.Complete(ver(12), rgwcls.DirEntryMeta{ETag: "12"})
		completion := held.Next(ctx)
		read := make(chan struct{})
		c.On(cephtap.Reads, cephtap.Object(oid)).Before(func(context.Context, cephtap.Op) { close(read) }).Send()
		done := make(chan error, 1)
		go func() { done <- s.CancelPendingOpForTest(ctx, rec, key, "stopped") }()
		Consistently(read).WithTimeout(100*time.Millisecond).ShouldNot(BeClosed(), "the entry is read before the completion has landed")
		completion.Send()
		held.Open()
		var err error
		Eventually(ctx, done).Should(Receive(&err))
		Expect(err).NotTo(HaveOccurred())
		en, _ := entry()
		Expect([]any{en.Meta.ETag, en.Ver, len(en.PendingMap)}).To(Equal([]any{"12", ver(12), 0}))
	}, inTime)

	It("is a newer write's, whose awaited completion waits for no cancel", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		loser, newer := prepares(ctx, s, "loser", rgwcls.OpAdd), prepares(ctx, s, "newer", rgwcls.OpAdd)
		held := c.On(cancelsOp("loser")).Hold()
		DeferCleanup(held.Open)
		loser.Cancel()
		cancel := held.Next(ctx)
		within, stop := context.WithTimeout(ctx, soon)
		defer stop()
		Expect(newer.CompleteSync(within, ver(12), rgwcls.DirEntryMeta{ETag: "12"})).To(Succeed())
		cancel.Send()
		held.Open()
		settle(s)
		en, _ := entry()
		Expect([]any{en.Meta.ETag, en.Ver, len(en.PendingMap)}).To(Equal([]any{"12", ver(12), 0}))
	}, inTime)

	It("stays as it was under an older removal of the null version", func(ctx SpecContext) {
		null := meta.ObjKey{Name: "k"}
		prepared := func(g *driver.Store, tag string, mod rgwcls.ModifyOp) *driver.IndexOp {
			GinkgoHelper()
			x := g.NewIndexOpForTest(rec, null, tag)
			Expect(x.Prepare(ctx, mod)).To(Succeed())
			return x
		}
		adds(late, prepared(late, "first", rgwcls.OpAdd), 20)
		prepared(late, "other", rgwcls.OpAdd)
		Expect(prepared(s, "mine", rgwcls.OpDel).CompleteDelSyncForTest(ctx, ver(15))).To(Succeed())
		en, _ := c.Entry(rookIndexPool, "", oid, "k")
		Expect([]any{en.Exists, en.Ver}).To(Equal([]any{true, ver(20)}))
		Expect(pending(en)).To(Equal([]string{"other"}))
	}, inTime)

	It("goes with a failed write's new entry", func(ctx SpecContext) {
		prepares(ctx, s, "mine", rgwcls.OpAdd).Cancel()
		settle(s)
		_, ok := entry()
		Expect(ok).To(BeFalse())
	}, inTime)

	It("stays as it was under each cancel by an abort of the writes of a version without a head", func(ctx SpecContext) {
		for _, tag := range []string{"one", "two", "three"} {
			prepares(ctx, late, tag, rgwcls.OpAdd)
		}
		removes(ctx, 13)
		sent := &completeOps{}
		c.After(func(_ context.Context, o cephtap.Op) { sent.record(o.Steps()) }, cephtap.Writes)
		Expect(s.EndDeadWriteForTest(ctx, rec, key)).To(BeTrue())
		Expect(sent.all()).To(HaveLen(3))
		for _, o := range sent.all() {
			Expect([]any{o.Op, o.Ver}).To(Equal([]any{rgwcls.OpCancel, ver(13)}), o.Tag)
		}
		_, ok := entry()
		Expect(ok).To(BeFalse())
	}, inTime)

	It("stays as it was where the entry changes under more tries of a cancel than one call makes", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		mine, others := prepares(ctx, s, "mine", rgwcls.OpAdd), 0
		const races = driver.OLHAttempts + 5
		c.On(cancelsOp("mine")).Every().Before(func(ctx context.Context, _ cephtap.Op) {
			if others < races {
				others++
				prepares(ctx, late, fmt.Sprint("other", others), rgwcls.OpAdd)
			}
		}).Send()
		mine.Cancel()
		Eventually(s.PendingCompletionsForTest).WithTimeout(time.Minute).Should(BeZero())
		en, _ := entry()
		Expect(en.Ver).To(Equal(ver(10)))
		Expect(pending(en)).To(And(HaveLen(races), Not(ContainElement("mine"))))
	}, inTime)

	// cancelsAtOnce cancels an op of s under each of five tags, all of them waiting
	// by the time that the first reads the entry, and is the writes they took.
	cancelsAtOnce := func(ctx context.Context) []cephtap.Op {
		GinkgoHelper()
		ops := make([]*driver.IndexOp, 5)
		for i := range ops {
			ops[i] = prepares(ctx, s, fmt.Sprint("canceled", i), rgwcls.OpAdd)
		}
		read := c.On(cephtap.Reads, c.At(rookIndexPool, "", oid)).Hold()
		DeferCleanup(read.Open)
		ops[0].Cancel()
		held := read.Next(ctx)
		for _, x := range ops[1:] {
			x.Cancel()
		}
		Eventually(s.WaitingToSettleForTest).Should(Equal(len(ops)))
		writes := c.Record(cephtap.Writes)
		held.Send()
		read.Open()
		settle(s)
		Expect(writes.Ops()).To(HaveEach(HaveField("Err", BeNil())))
		return writes.Ops()
	}
	// What cancels sent in one op leave is what radosgw's, one by one, would, but
	// for the version.
	DescribeTable("is what the class would have made of it under many cancels at once",
		func(ctx SpecContext, before func(ctx context.Context), want types.GomegaMatcher) {
			before(ctx)
			Expect(cancelsAtOnce(ctx)).To(HaveLen(2), "the first's, and one for the others")
			en, ok := entry()
			Expect([]any{en, ok}).To(want)
			if ok {
				Expect(en.IndexVer+1).To(Equal(c.Header(rookIndexPool, "", oid).Ver), "the index version of the last write")
			}
		},
		Entry("a write that landed", inTime, func(ctx context.Context) {
			adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		}, HaveExactElements(And(HaveField("Exists", true), HaveField("Ver", ver(10)), HaveField("Meta.ETag", "10"), HaveField("PendingMap", BeEmpty())), true)),
		Entry("an op of another gateway", inTime, func(ctx context.Context) {
			prepares(ctx, late, "other", rgwcls.OpAdd)
		}, HaveExactElements(And(HaveField("Exists", false), HaveField("PendingMap", HaveExactElements(HaveField("Tag", "other")))), true)),
		Entry("nothing", inTime, func(context.Context) {}, HaveExactElements(rgwcls.DirEntry{}, false)),
	)

	DescribeTable("has its cancels go one by one, for the class to write each",
		func(ctx SpecContext, before func(ctx context.Context)) {
			adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
			before(ctx)
			Expect(cancelsAtOnce(ctx)).To(And(HaveLen(5), Not(ContainElement(Satisfy(cephtap.Has[*radosclient.OmapSetStep])))))
			en, _ := entry()
			Expect(en.Ver).To(Equal(ver(10)))
			Expect(en.PendingMap).To(BeEmpty())
		},
		Entry("where a newer release wrote it", inTime, func(context.Context) {
			newer := func() {
				c.Edit(rookIndexPool, "", oid, func(o *cephstate.Object) {
					k := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v1"}, false)
					b := append(slices.Clone(o.Omap[k]), 1) // one more field of the struct
					b[0]++
					binary.LittleEndian.PutUint32(b[2:], uint32(len(b)-6))
					o.Omap[k] = b
				})
			}
			newer()
			c.After(func(context.Context, cephtap.Op) { newer() }, cephtap.Calls("bucket_complete_op"))
		}),
		Entry("where a reshard copies the shard from its log", inTime, cephtest.On(denc.Tentacle), func(ctx context.Context) {
			setReshardStatus(ctx, c, oid, rgwcls.ReshardInLogRecord)
		}),
	)

	It("is let go by a canceled write that the later writes of its gateway would hold back", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		mine, tries, prepared := prepares(ctx, s, "mine", rgwcls.OpAdd), 0, make(chan struct{})
		c.On(cancelsOp("mine")).Every().Before(func(within context.Context, _ cephtap.Op) {
			if tries++; tries <= 3 {
				prepares(within, late, fmt.Sprint("other", tries), rgwcls.OpAdd)
				return
			}
			go func() {
				defer GinkgoRecover()
				defer close(prepared)
				prepares(ctx, s, "later", rgwcls.OpAdd)
			}()
			Consistently(prepared).WithTimeout(100*time.Millisecond).ShouldNot(BeClosed(), "a prepare that refuses the cancel once more")
		}).Send()
		mine.Cancel()
		settle(s)
		Eventually(ctx, prepared).Should(BeClosed())
		Expect(tries).To(Equal(4))
		en, _ := entry()
		Expect(pending(en)).To(ConsistOf("other1", "other2", "other3", "later"))
	}, inTime)

	// The first gateway to read the entry, for the cancel, hears of it after a
	// removal, and after another op of its own has taken the turn over.
	It("stays as it was under a cancel decided on it as two holders of the turn read it", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		mine, inPlace := prepares(ctx, s, "mine", rgwcls.OpAdd), prepares(ctx, s, "in place", rgwcls.OpAdd).InPlaceForTest()
		read, hears, refused, ended := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		c.On(cephtap.Reads, cephtap.Object(oid)).After(func(context.Context, cephtap.Op) {
			close(read)
			awaits(ctx, hears)
		}).Send()
		mine.Cancel()
		Eventually(ctx, read).Should(BeClosed())
		removes(ctx, 20)
		head := c.On(cephtap.Reads, func(o cephtap.Op) bool { return o.OID != oid }).Hold()
		DeferCleanup(head.Open)
		inPlace.Complete(ver(30), rgwcls.DirEntryMeta{ETag: "30"})
		second := head.Next(ctx)
		c.On(cancelsOp("mine")).After(func(_ context.Context, o cephtap.Op) {
			defer GinkgoRecover()
			close(refused)
			awaits(ctx, ended)
			Expect(o.Err).To(HaveOccurred(), "the op that compares the entry before its removal")
		}).Send()
		defer c.After(func(context.Context, cephtap.Op) { close(ended) }, func(o cephtap.Op) bool { return o.Err == nil && cancelsOp("mine")(o) })()
		close(hears)
		Eventually(ctx, refused).Should(BeClosed())
		second.Refuse(cephtap.EIO)
		head.Open()
		settle(s)
		en, _ := entry()
		Expect([]any{en.Exists, en.Ver, pending(en)}).To(Equal([]any{false, ver(20), []string{"in place"}}))
	}, inTime)

	// All the holders hear of the entry at once, and decide on the same ops.
	It("stays as it was under many cancels that three holders of the turn end at once", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		losers := make([]*driver.IndexOp, 200)
		for i := range losers {
			losers[i] = prepares(ctx, s, fmt.Sprint("loser", i), rgwcls.OpAdd)
			if i%2 == 1 {
				losers[i].InPlaceForTest()
			}
		}
		var reads sync.WaitGroup
		reads.Add(3)
		c.On(cephtap.Reads, cephtap.Object(oid)).Times(3).After(func(context.Context, cephtap.Op) {
			reads.Done()
			reads.Wait()
		}).Send()
		for i, x := range losers {
			if i%2 == 1 {
				x.Complete(ver(uint64(5+i%3)), rgwcls.DirEntryMeta{ETag: "older"})
			} else {
				x.Cancel()
			}
		}
		settle(s)
		en, _ := entry()
		Expect([]any{en.Meta.ETag, en.Ver, len(en.PendingMap)}).To(Equal([]any{"10", ver(10), 0}))
	}, inTime)

	// The holder of the turn hangs on its read, with two others waiting.
	It("is freed of the ops that wait behind a holder of the turn that hangs", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		hung, waits, gives := prepares(ctx, s, "hung", rgwcls.OpAdd), prepares(ctx, s, "waits", rgwcls.OpAdd), prepares(ctx, s, "gives up", rgwcls.OpAdd).InPlaceForTest()
		first := c.On(cephtap.Reads, cephtap.Object(oid)).Hold()
		DeferCleanup(first.Open)
		hung.Cancel()
		held, began := first.Next(ctx), time.Now()
		read := make(chan time.Time, 1)
		c.On(cephtap.Reads, cephtap.Object(oid)).Before(func(context.Context, cephtap.Op) { read <- time.Now() }).Send()
		waits.Cancel()
		within, stop := context.WithTimeout(ctx, 300*time.Millisecond)
		defer stop()
		Expect(gives.CompleteSync(within, ver(12), rgwcls.DirEntryMeta{ETag: "12"})).To(MatchError(context.DeadlineExceeded))
		var took time.Time
		Eventually(ctx, read).Should(Receive(&took), "the turn is taken over")
		Expect(took.Sub(began)).To(BeNumerically(">=", 900*time.Millisecond), "while the holder may be about to answer")
		Eventually(func() []string { en, _ := entry(); return pending(en) }).WithTimeout(soon).Should(Equal([]string{"gives up"}), "with the first holder's read still held")
		held.Send()
		settle(s)
		en, _ := entry()
		Expect([]any{en.Meta.ETag, en.Ver, pending(en)}).To(Equal([]any{"10", ver(10), []string{"gives up"}}))
	}, inTime)

	It("answers a write in place whose ADD another holder of the turn finds landed", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		mine, other := prepares(ctx, s, "mine", rgwcls.OpAdd).InPlaceForTest(), prepares(ctx, s, "other", rgwcls.OpAdd)
		landed, hears := make(chan struct{}), make(chan struct{})
		c.On(cephtap.Calls("bucket_complete_op")).After(func(context.Context, cephtap.Op) {
			close(landed)
			awaits(ctx, hears)
		}).Send()
		done := make(chan error, 1)
		go func() { done <- mine.CompleteSync(ctx, ver(12), rgwcls.DirEntryMeta{ETag: "12"}) }()
		Eventually(ctx, landed).Should(BeClosed())
		other.Cancel()
		settle(s) // by the turn that it takes over from mine
		close(hears)
		var err error
		Eventually(ctx, done).Should(Receive(&err))
		Expect(err).NotTo(HaveOccurred())
		en, _ := entry()
		Expect([]any{en.Meta.ETag, en.Ver, len(en.PendingMap)}).To(Equal([]any{"12", ver(12), 0}))
	}, inTime)

	It("answers a late removal whose DEL another holder of the turn finds landed", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		mine, other := prepares(ctx, s, "mine", rgwcls.OpDel).LateForTest(), prepares(ctx, s, "other", rgwcls.OpAdd)
		landed, hears := make(chan struct{}), make(chan struct{})
		c.On(cephtap.Calls("bucket_complete_op"), cephtap.Has[*radosclient.OmapCmpStep]).After(func(context.Context, cephtap.Op) {
			close(landed)
			awaits(ctx, hears)
		}).Send()
		done := make(chan error, 1)
		go func() { done <- mine.CompleteDelSyncForTest(ctx, ver(12)) }()
		Eventually(ctx, landed).Should(BeClosed())
		other.Cancel()
		settle(s) // by the turn that it takes over from mine
		close(hears)
		var err error
		Eventually(ctx, done).Should(Receive(&err))
		Expect(err).NotTo(HaveOccurred())
		en, _ := entry()
		Expect([]any{en.Exists, len(en.PendingMap)}).To(Equal([]any{false, 0}))
	}, inTime)

	It("holds up no prepare once nobody waits for its turn, though no op landed", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		mine, tries, prepared := prepares(ctx, s, "mine", rgwcls.OpAdd).InPlaceForTest(), 0, make(chan struct{})
		c.On(cephtap.Calls("bucket_complete_op")).Times(3).Before(func(within context.Context, _ cephtap.Op) {
			tries++
			prepares(within, late, fmt.Sprint("other", tries), rgwcls.OpAdd)
		}).Send()
		c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
			go func() {
				defer GinkgoRecover()
				defer close(prepared)
				prepares(ctx, s, "later", rgwcls.OpAdd)
			}()
			Consistently(prepared).WithTimeout(100*time.Millisecond).ShouldNot(BeClosed(), "a prepare that refuses the completion once more")
		}).Refuse(cephtap.EIO)
		Expect(mine.CompleteSync(ctx, ver(12), rgwcls.DirEntryMeta{ETag: "12"})).NotTo(Succeed())
		Eventually(prepared).WithTimeout(soon).Should(BeClosed())
	}, inTime)

	// The first try of the round's caller is refused, and the others come to wait by
	// the second.
	It("is freed of the others' ops by a round whose own caller has gone", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		mine := prepares(ctx, s, "mine", rgwcls.OpAdd).InPlaceForTest()
		others := []*driver.IndexOp{prepares(ctx, s, "one", rgwcls.OpAdd), prepares(ctx, s, "two", rgwcls.OpAdd)}
		ends := c.Record(cephtap.Calls("bucket_complete_op"))
		c.On(cephtap.Calls("bucket_complete_op")).Before(func(within context.Context, _ cephtap.Op) {
			prepares(within, late, "another", rgwcls.OpAdd)
			for _, x := range others {
				x.Cancel()
			}
			Eventually(s.WaitingToSettleForTest).Should(Equal(3))
		}).Send()
		gate := c.On(cephtap.Calls("bucket_complete_op")).Hold()
		DeferCleanup(gate.Open)
		within, leaves := context.WithCancel(ctx)
		defer leaves()
		done := make(chan error, 1)
		go func() { done <- mine.CompleteSync(within, ver(5), rgwcls.DirEntryMeta{ETag: "older"}) }()
		held := gate.Next(ctx)
		leaves()
		Consistently(done).WithTimeout(100 * time.Millisecond).ShouldNot(Receive())
		held.Send()
		var err error
		Eventually(ctx, done).Should(Receive(&err))
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		Expect(ends.Ops()).To(HaveExactElements(HaveField("Err", HaveOccurred()), HaveField("Err", BeNil())))
		en, _ := entry()
		Expect([]any{en.Ver, pending(en)}).To(Equal([]any{ver(10), []string{"another"}}))
	}, inTime)

	It("takes the newest of the writes in place that wait, and one op for the others", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		var done sync.WaitGroup
		completes := func(x *driver.IndexOp, epoch uint64) {
			done.Go(func() {
				defer GinkgoRecover()
				Expect(x.CompleteSync(ctx, ver(epoch), rgwcls.DirEntryMeta{ETag: strconv.FormatUint(epoch, 10)})).To(Succeed())
			})
		}
		oldest, middle, newest := prepares(ctx, s, "11", rgwcls.OpAdd), prepares(ctx, s, "12", rgwcls.OpAdd), prepares(ctx, s, "13", rgwcls.OpAdd)
		sent := &completeOps{}
		defer c.After(func(_ context.Context, o cephtap.Op) {
			if o.Err == nil {
				sent.record(o.Steps())
			}
		}, cephtap.Writes)()
		c.On(cephtap.Calls("bucket_complete_op")).Before(func(within context.Context, _ cephtap.Op) {
			prepares(within, late, "another", rgwcls.OpAdd) // refuses the oldest's first try
			completes(newest.InPlaceForTest(), 13)
			completes(middle.InPlaceForTest(), 12)
			Eventually(s.WaitingToSettleForTest).Should(Equal(3))
		}).Send()
		completes(oldest.InPlaceForTest(), 11)
		done.Wait()
		Expect(sent.all()).To(HaveExactElements(
			And(HaveField("Op", rgwcls.OpAdd), HaveField("Ver", ver(13))), And(HaveField("Op", rgwcls.OpCancel), HaveField("Ver", ver(13)))))
		en, _ := entry()
		Expect([]any{en.Meta.ETag, en.Ver, pending(en)}).To(Equal([]any{"13", ver(13), []string{"another"}}))
	}, inTime)

	It("takes few ops of many writes canceled at once", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		losers := make([]*driver.IndexOp, 50)
		for i := range losers {
			losers[i] = prepares(ctx, s, fmt.Sprint("loser", i), rgwcls.OpAdd)
		}
		writes := c.Record(cephtap.Writes)
		for _, x := range losers {
			x.Cancel()
		}
		settle(s)
		Expect(writes.Ops()).To(HaveEach(HaveField("Err", BeNil())))
		Expect(len(writes.Ops())).To(BeNumerically("<=", len(losers)))
		en, _ := entry()
		Expect(en.Ver).To(Equal(ver(10)))
		Expect(en.PendingMap).To(BeEmpty())
	}, inTime)

	// The outcome of the reset's prepare is unknown.
	It("stays as it was under a reset whose prepare landed unheard", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		c.On(cephtap.Calls("bucket_prepare_op")).LoseReply()
		Expect(s.ResetCurrentForTest(ctx, rec, key)).To(MatchError(radosclient.ErrTimedOut))
		en, _ := entry()
		Expect(en.Ver).To(Equal(ver(10)))
		Expect(en.PendingMap).To(BeEmpty())
	}, inTime)
	It("stays as it was under a reset whose prepare never lands", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		en, _ := entry()
		c.On(cephtap.Calls("bucket_prepare_op")).Refuse(cephtap.ETIMEDOUT)
		Expect(s.ResetCurrentForTest(ctx, rec, key)).To(MatchError(radosclient.ErrTimedOut))
		after, _ := entry()
		Expect(after).To(Equal(en))
	}, inTime)
	It("stays as it was under a reset whose prepare lands just before its cancel", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		held := c.On(cephtap.Calls("bucket_prepare_op")).SendLate()
		c.On(cancelsOp("")).Before(func(ctx context.Context, _ cephtap.Op) { Expect(held.Send(ctx)).Error().NotTo(HaveOccurred()) }).Send()
		Expect(s.ResetCurrentForTest(ctx, rec, key)).To(MatchError(radosclient.ErrTimedOut))
		en, _ := entry()
		Expect(en.Ver).To(Equal(ver(10)))
		Expect(en.PendingMap).To(BeEmpty())
	}, inTime)
})

// bucketStates are the buckets of the specs below, and the version of k that
// each writes.
var bucketStates = []struct {
	name     string
	flags    uint32
	instance string
}{
	{"never versioned", 0, ""},
	{"versioned", meta.BucketVersioned, "v1"},
	{"suspended", meta.BucketVersioned | meta.BucketVersionsSuspended, ""},
}

var _ = Describe("the index entry of an attribute write", cephtest.CheckCluster, func() {
	var (
		c        *site
		rec      *op.BucketRecord
		oid      string
		key      meta.ObjKey
		one, two *driver.Store
	)
	start := func(ctx context.Context, flags uint32, instance string) {
		GinkgoHelper()
		c = newPutSite(ctx)
		rec = testBucket(putBucketID, 11)
		rec.Info.Flags = flags
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		oid = indexShardOID(rec, "k")
		key = meta.ObjKey{Name: "k", Instance: instance}
		for _, g := range []**driver.Store{&one, &two} {
			var err error
			release := cephlink.Release()
			*g, err = openOn(ctx, c, nil, driver.Options{Release: &release})
			Expect(err).NotTo(HaveOccurred())
		}
	}
	put := func(ctx context.Context, g *driver.Store, k meta.ObjKey, tag string) {
		GinkgoHelper()
		p := op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: int64(len(tag)), Tag: tag}
		Expect(g.PutObject(ctx, rec, k, strings.NewReader(tag), p)).Error().NotTo(HaveOccurred())
	}
	named := func() meta.ObjKey {
		if rec.Info.Versioned() && key.Instance == "" {
			return meta.ObjKey{Name: "k", Instance: meta.NullInstance}
		}
		return key
	}
	tag := func(ctx context.Context, g *driver.Store) {
		GinkgoHelper()
		st, err := g.StatObject(ctx, rec, named())
		Expect(err).NotTo(HaveOccurred())
		Expect(g.SetObjectAttrs(ctx, st, map[string][]byte{tags.Attr: []byte("t")}, nil)).To(Succeed())
	}
	remove := func(ctx context.Context, g *driver.Store) {
		GinkgoHelper()
		Expect(g.DeleteObject(ctx, rec, named(), op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
		settle(g)
	}
	entry := func() (rgwcls.DirEntry, bool) {
		GinkgoHelper()
		if key.Instance == "" {
			if en, ok := c.Entry(rookIndexPool, "", oid, "k"); ok && en.Flags&rgwcls.FlagVerMarker == 0 {
				return en, ok
			}
		}
		return c.InstanceEntry(rookIndexPool, "", oid, rgwcls.ObjKey{Name: "k", Instance: key.Instance})
	}
	headTag := func() string {
		GinkgoHelper()
		return strings.TrimSuffix(string(c.Object(testDataPool, "", putBucketID+"_"+key.OID()).Xattrs[meta.AttrIDTag]), "\x00")
	}
	// theirs is a radosgw's cancel of an op of its own on the entry.
	theirs := func(ctx context.Context) {
		GinkgoHelper()
		x := two.NewIndexOpForTest(rec, key, "theirs")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		c.Apply(rookIndexPool, "", oid, func(w *radosclient.WriteOp, r denc.Release) {
			rgwcls.BucketCompleteOp(w, rgwcls.CompleteOp{
				Op: rgwcls.OpCancel, Key: rgwcls.ObjKey{Name: "k", Instance: key.Instance}, Tag: "theirs", Ver: rgwcls.EntryVer{Pool: -1},
			}, r)
		})
	}

	for _, b := range bucketStates {
		// The first gateway's completion waits, whatever it is, while the second
		// does what the entry says, and then goes on.
		DescribeTable("is right where its completion is late, on a bucket "+b.name,
			func(ctx SpecContext, meanwhile func(ctx context.Context), leaves func()) {
				start(ctx, b.flags, b.instance)
				put(ctx, two, meta.ObjKey{Name: "k", Instance: b.instance}, "put")
				settle(two)
				gate := c.On(cephtap.Calls("bucket_complete_op")).Hold()
				DeferCleanup(gate.Open)
				done := make(chan struct{})
				go func() {
					defer GinkgoRecover()
					defer close(done)
					tag(ctx, one)
				}()
				held := gate.Next(ctx)
				meanwhile(ctx)
				held.Send()
				gate.Open()
				Eventually(ctx, done).Should(BeClosed())
				settle(one)
				leaves()
			},
			Entry("and nothing else happens", inTime, func(context.Context) {}, func() {
				en, _ := entry()
				Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
				Expect(en.PendingMap).To(BeEmpty())
			}),
			Entry("behind another op's prepare", inTime, func(ctx context.Context) {
				Expect(two.NewIndexOpForTest(rec, key, "other").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			}, func() {
				en, _ := entry()
				Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
				Expect(en.PendingMap).To(HaveLen(1))
			}),
			Entry("behind a removal", inTime, func(ctx context.Context) { remove(ctx, two) }, func() {
				_, ok := entry()
				Expect(ok).To(BeFalse(), "an entry of a version that is gone")
			}),
			Entry("behind a removal and a radosgw's cancel", inTime, func(ctx context.Context) {
				remove(ctx, two)
				theirs(ctx)
			}, func() {
				_, ok := entry()
				Expect(ok).To(BeFalse(), "an entry of a version that is gone")
			}),
			Entry("behind a newer write", inTime, func(ctx context.Context) {
				tag(ctx, two)
				settle(two)
			}, func() {
				en, _ := entry()
				Expect([]any{en.Exists, en.Tag, en.Ver.Pool}).To(Equal([]any{true, headTag(), c.PoolID(testDataPool)}))
				Expect(en.Ver.Epoch).To(Equal(c.Object(testDataPool, "", putBucketID+"_"+key.OID()).Version), "the newer write's")
				Expect(en.PendingMap).To(BeEmpty())
			}),
			Entry("behind a newer write and a radosgw's cancel", inTime, func(ctx context.Context) {
				tag(ctx, two)
				settle(two)
				theirs(ctx)
			}, func() {
				en, _ := entry()
				Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
				Expect(en.PendingMap).To(BeEmpty())
			}),
			Entry("behind a radosgw's cancel alone", inTime, theirs, func() {
				en, _ := entry()
				Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
				Expect(en.PendingMap).To(BeEmpty())
			}),
		)
	}

	It("is made where the completion of the PUT before it is still to come", func(ctx SpecContext) {
		start(ctx, 0, "")
		gate := c.On(cephtap.Calls("bucket_complete_op")).Hold()
		DeferCleanup(gate.Open)
		put(ctx, one, key, "put")
		held := gate.Next(ctx)
		tag(ctx, two)
		settle(two)
		en, _ := entry()
		Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
		held.Send()
		settle(one)
		en, _ = entry()
		Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
		Expect(en.PendingMap).To(BeEmpty())
	}, inTime)

	// The key's OLH head stays where another version is listed, without data.
	It("is not made again of a null version that a removal took from beside another", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned, "")
		put(ctx, two, meta.ObjKey{Name: "k", Instance: "v1"}, "named")
		rec.Info.Flags |= meta.BucketVersionsSuspended
		put(ctx, two, key, "null")
		settle(two)
		gate := c.On(cephtap.Calls("bucket_complete_op")).Hold()
		DeferCleanup(gate.Open)
		done := make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			tag(ctx, one)
		}()
		held := gate.Next(ctx)
		remove(ctx, two)
		theirs(ctx)
		held.Send()
		gate.Open()
		Eventually(ctx, done).Should(BeClosed())
		settle(one)
		Expect(c.Object(testDataPool, "", putBucketID+"_k").Xattrs).NotTo(BeEmpty(), "the key's OLH head")
		en, ok := entry()
		Expect(ok).To(BeFalse(), "%v", en)
	}, inTime)

	// The write was prepared on the key's plain entry, which the first version's
	// link then makes the null version's.
	DescribeTable("holds no op of a write canceled once versioning is enabled",
		func(ctx SpecContext, exists bool, meanwhile func(ctx context.Context)) {
			start(ctx, 0, "")
			if exists {
				put(ctx, two, key, "put")
				settle(two)
			}
			refused := one.NewIndexOpForTest(rec, key, "refused")
			Expect(refused.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			rec.Info.Flags = meta.BucketVersioned
			meanwhile(ctx)
			settle(two)
			refused.Cancel()
			settle(one)
			en, _ := entry()
			Expect(en.PendingMap).To(BeEmpty())
		},
		Entry("and nothing is linked", inTime, true, func(context.Context) {}),
		Entry("and a version is linked", inTime, true, func(ctx context.Context) { put(ctx, two, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") }),
		Entry("and a delete marker is linked", inTime, true, func(ctx context.Context) {
			Expect(two.DeleteObject(ctx, rec, key, op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
		}),
		Entry("and a version is linked, of a key without an object", inTime, false, func(ctx context.Context) { put(ctx, two, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") }),
	)

	// A CompleteMultipartUpload sent again, or an abort, ends the index op of the
	// version that the completion before it recorded.
	It("is not made again of a recorded completion's version that a removal took", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned, "v1")
		gate := c.On(cephtap.Calls("bucket_complete_op")).Refuse(cephtap.ETIMEDOUT)
		p := op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 4, Tag: "recorded"}
		Expect(one.PutObject(ctx, rec, key, strings.NewReader("data"), p)).Error().To(HaveOccurred())
		Expect(gate.Hits()).To(Equal(1))
		cur, err := one.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		en, _ := entry()
		Expect([]any{en.Exists, len(en.PendingMap)}).To(Equal([]any{false, 1}))

		c.Remove(testDataPool, "", putBucketID+"_"+key.OID())
		x := two.NewIndexOpForTest(rec, key, "removal")
		Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
		x.CompleteDel(rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: cur.Epoch + 1}, time.Time{})
		settle(two)
		theirs(ctx)
		Expect(two.CompleteRecordedEntryForTest(ctx, rec, cur, "recorded")).To(MatchError(op.ErrNoSuchKey))
		_, ok := entry()
		Expect(ok).To(BeFalse(), "an entry of a version that is gone")
	}, inTime)
	It("is made of a recorded completion's version that has its head", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned, "v1")
		c.On(cephtap.Calls("bucket_complete_op")).Refuse(cephtap.ETIMEDOUT)
		p := op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 4, Tag: "recorded"}
		Expect(one.PutObject(ctx, rec, key, strings.NewReader("data"), p)).Error().To(HaveOccurred())
		cur, err := one.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		Expect(two.CompleteRecordedEntryForTest(ctx, rec, cur, "recorded")).To(Succeed())
		en, _ := entry()
		Expect([]any{en.Exists, en.Tag, len(en.PendingMap)}).To(Equal([]any{true, "recorded", 0}))
	}, inTime)

	It("loses the op of a canceled write between two tag writes, however many wait", func(ctx SpecContext) {
		start(ctx, 0, "")
		put(ctx, one, key, "before")
		settle(one)
		mine := one.NewIndexOpForTest(rec, key, "mine")
		Expect(mine.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		var done sync.WaitGroup
		tags := func() {
			done.Go(func() {
				defer GinkgoRecover()
				tag(ctx, one)
			})
		}
		read := c.On(cephtap.Reads, c.At(rookIndexPool, "", oid)).Hold()
		DeferCleanup(read.Open)
		sent := &completeOps{}
		c.On(cephtap.Calls("bucket_complete_op")).After(func(context.Context, cephtap.Op) {
			tags()
			Eventually(one.WaitingToSettleForTest).Should(Equal(3))
		}).Send()
		defer c.After(func(_ context.Context, o cephtap.Op) {
			if o.Err == nil {
				sent.record(o.Steps())
			}
		}, cephtap.Writes)()
		tags()
		held := read.Next(ctx)
		mine.Cancel()
		Eventually(one.WaitingToSettleForTest).Should(Equal(2))
		held.Send()
		read.Open()
		done.Wait()
		settle(one)
		Expect(sent.all()).To(HaveExactElements(HaveField("Op", rgwcls.OpAdd), HaveField("Tag", "mine"), HaveField("Op", rgwcls.OpAdd)))
	}, inTime)

	// listed is k's null version, as the list entries of the shard have it.
	listed := func() (null []rgwcls.DirEntry) {
		GinkgoHelper()
		for _, en := range c.ListEntries(rookIndexPool, "", oid, "k") {
			if en.Key.Instance == "" {
				null = append(null, en)
			}
		}
		return null
	}
	It("keeps a listed delete marker, which a DELETE takes, when the last op on it is canceled", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned, "v1")
		put(ctx, one, key, "v1")
		Expect(one.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
		settle(one)
		marker := c.ListEntries(rookIndexPool, "", oid, "k")[0]
		Expect(marker.Flags & rgwcls.FlagDeleteMarker).NotTo(BeZero())
		key.Instance = marker.Key.Instance
		was, _ := entry()
		mine := one.NewIndexOpForTest(rec, key, "mine")
		Expect(mine.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		mine.Cancel()
		settle(one)
		en, ok := entry()
		Expect([]any{ok, en.Flags, len(en.PendingMap)}).To(Equal([]any{true, was.Flags, 0}))
		remove(ctx, one)
		_, ok = entry()
		Expect(ok).To(BeFalse())
		Expect(c.ListEntries(rookIndexPool, "", oid, "k")).To(HaveExactElements(HaveField("Key.Instance", "v1")))
	}, inTime)

	// The marker stays listed until a DELETE takes it. A null one's entry goes with
	// the last of the ops. A named one's stays, without the marker's flags, and
	// after the DELETE too, but no request has an op on such an entry.
	DescribeTable("lets a DELETE take a delete marker from the listing when several ops on its entry have been canceled",
		func(ctx SpecContext, null bool, want types.GomegaMatcher) {
			start(ctx, meta.BucketVersioned, "")
			put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1")
			if null {
				rec.Info.Flags |= meta.BucketVersionsSuspended
				put(ctx, one, key, "null")
			}
			settle(one)
			var ops []*driver.IndexOp
			prepare := func() {
				for i := range 3 {
					x := one.NewIndexOpForTest(rec, key, fmt.Sprint("canceled", i))
					Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
					ops = append(ops, x)
				}
			}
			if null {
				prepare() // the marker's link takes the null version that they are of
			}
			Expect(one.DeleteObject(ctx, rec, meta.ObjKey{Name: "k"}, op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
			settle(one)
			marker := c.ListEntries(rookIndexPool, "", oid, "k")[0]
			Expect(marker.Flags & rgwcls.FlagDeleteMarker).NotTo(BeZero())
			key.Instance = marker.Key.Instance
			if !null {
				prepare()
			}
			read := c.On(cephtap.Reads, c.At(rookIndexPool, "", oid)).Hold()
			DeferCleanup(read.Open)
			ops[0].Cancel()
			held := read.Next(ctx)
			for _, x := range ops[1:] {
				x.Cancel()
			}
			Eventually(one.WaitingToSettleForTest).Should(Equal(len(ops)))
			held.Send()
			settle(one)
			en, ok := c.InstanceEntry(rookIndexPool, "", oid, rgwcls.ObjKey{Name: "k", Instance: key.Instance})
			Expect([]any{ok, en.Exists, len(en.PendingMap)}).To(want)
			Expect(c.ListEntries(rookIndexPool, "", oid, "k")).To(HaveLen(2))
			remove(ctx, one)
			Expect(c.ListEntries(rookIndexPool, "", oid, "k")).To(HaveExactElements(HaveField("Key.Instance", "v1")))
			if null {
				_, ok = c.InstanceEntry(rookIndexPool, "", oid, rgwcls.ObjKey{Name: "k"})
				Expect(ok).To(BeFalse())
				put(ctx, one, key, "next")
				settle(one)
				Expect(listed()).To(HaveLen(1))
			}
		},
		Entry("a named one, whose entry stays", inTime, false, Equal([]any{true, true, 0})),
		Entry("a null one, whose entry goes", inTime, true, Equal([]any{false, false, 0})),
	)

	// The completion that a request awaits gives up, its op still pending. The one
	// after it does not.
	It("is a tag write's in the end, though other gateways keep changing it", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, "")
		put(ctx, two, key, "put")
		settle(two)
		prepared := 0
		c.On(cephtap.Calls("bucket_complete_op")).Times(driver.OLHAttempts).Before(func(within context.Context, _ cephtap.Op) {
			prepared++
			Expect(two.NewIndexOpForTest(rec, key, fmt.Sprint("other", prepared)).Prepare(within, rgwcls.OpAdd)).To(Succeed())
		}).Send()
		tag(ctx, one)
		settle(one)
		en, _ := entry()
		Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
		Expect(en.PendingMap).To(And(HaveLen(driver.OLHAttempts), HaveEach(HaveField("Tag", HavePrefix("other")))))
	}, inTime)

	// All three links have read the entry when the first lands, which refuses the
	// others.
	It("is linked by one write of the null version at a time, once their links have been refused", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, "")
		put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") // has each PUT link the null version
		settle(one)
		links := c.On(cephtap.Calls("bucket_link_olh")).Every().Hold()
		DeferCleanup(links.Open)
		var done sync.WaitGroup
		var held []*cephtap.Held
		for i := range 3 {
			done.Go(func() {
				defer GinkgoRecover()
				put(ctx, one, key, fmt.Sprint("w", i))
			})
			held = append(held, links.Next(ctx))
		}
		for _, h := range slices.Backward(held) { // the last read the entry as it is now
			h.Send()
		}
		Eventually(links.Held).WithTimeout(soon).Should(HaveLen(1))
		Consistently(links.Held).WithTimeout(500*time.Millisecond).Should(HaveLen(1), "a link that the one before it will refuse")
		links.Open()
		done.Wait()
		settle(one)
		en, _ := entry()
		Expect([]any{en.Exists, en.Tag, len(en.PendingMap)}).To(Equal([]any{true, headTag(), 0}))
	}, inTime)

	// changed has each link of the null version find the entry changed since it was
	// read, by a write of g's, until stop, and links is how many those were.
	changed := func(ctx SpecContext, g **driver.Store) (links *atomic.Int64, stop func()) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, "")
		put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") // has each PUT link the null version
		put(ctx, one, key, "before")
		settle(one)
		var prepared sync.WaitGroup
		links = new(atomic.Int64)
		end := c.Before(func(within context.Context, _ cephtap.Op) {
			x, done := (*g).NewIndexOpForTest(rec, key, fmt.Sprint("other", links.Add(1))), make(chan struct{})
			prepared.Go(func() {
				defer GinkgoRecover()
				defer close(done)
				Expect(x.Prepare(context.WithoutCancel(ctx), rgwcls.OpAdd)).To(Succeed())
			})
			select {
			case <-done:
			case <-time.After(300 * time.Millisecond): // held
			}
		}, cephtap.Calls("bucket_link_olh"))
		stop = sync.OnceFunc(func() {
			end()
			prepared.Wait()
		})
		DeferCleanup(stop)
		return links, stop
	}
	It("is linked however many writes of its own gateway keep changing it", func(ctx SpecContext) {
		links, _ := changed(ctx, &one)
		put(ctx, one, key, "mine")
		Expect(links.Load()).To(BeNumerically("<=", 5))
		settle(one)
		Expect(listed()).To(ConsistOf(HaveField("Tag", "mine")))
	}, inTime)
	It("is linked by a link that prepares an op on it itself while it holds others", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, "")
		put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") // has each PUT link the null version
		settle(one)
		c.On(cephtap.Calls("bucket_link_olh")).Times(5).Before(func(within context.Context, _ cephtap.Op) {
			Expect(one.NewIndexOpForTest(rec, key, "").Prepare(within, rgwcls.OpAdd)).To(Succeed())
		}).Send()
		put(ctx, one, key, "mine")
		settle(one)
		Expect(listed()).To(ConsistOf(HaveField("Tag", "mine")))
	}, inTime)
	It("is linked by the retry of a PUT that another gateway's writes had answered SlowDown", func(ctx SpecContext) {
		links, stop := changed(ctx, &two)
		waits := 0
		driver.SetCondSleepForTest(one, func(_ context.Context, d time.Duration) error {
			if d > 0 {
				waits++
			}
			return nil
		})
		p := op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 4, Tag: "mine"}
		Expect(one.PutObject(ctx, rec, key, strings.NewReader("mine"), p)).Error().To(MatchError(op.ErrSlowDown))
		Expect([]any{links.Load(), waits}).To(Equal([]any{int64(driver.OLHAttempts), driver.OLHAttempts - 3}), "links, and waits after the third round lost in a turn")
		stop()
		put(ctx, one, key, "again")
		settle(one)
		Expect(listed()).To(ConsistOf(HaveField("Tag", "again")))
	}, inTime)

	It("leaves no modification pending on the head of a link that waits for its turn", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, "")
		put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") // has each PUT link the null version
		settle(one)
		links := c.On(cephtap.Calls("bucket_link_olh")).Every().Hold()
		DeferCleanup(links.Open)
		var done sync.WaitGroup
		write := func(tag string) {
			done.Go(func() {
				defer GinkgoRecover()
				put(ctx, one, key, tag)
			})
		}
		write("a")
		first := links.Next(ctx)
		Expect(two.NewIndexOpForTest(rec, key, "other").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		first.Send()
		links.Next(ctx)
		Expect(one.LinksInTurnForTest()).To(Equal(1))
		write("b")
		Eventually(one.LinksInTurnForTest).WithTimeout(soon).Should(Equal(2))
		pending := 0
		for name := range c.Object(testDataPool, "", putBucketID+"_k").Xattrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
				pending++
			}
		}
		Expect(pending).To(Equal(1), "that of the link which has the turn")
		links.Open()
		done.Wait()
	}, inTime)

	It("is linked by one link of a gateway at a time once a round outlasts the turn", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, "")
		put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") // has each PUT link the null version
		settle(one)
		links := c.On(cephtap.Calls("bucket_link_olh")).Every().Hold()
		DeferCleanup(links.Open)
		var done sync.WaitGroup
		write := func(tag string) {
			done.Go(func() {
				defer GinkgoRecover()
				put(ctx, one, key, tag)
			})
		}
		refused := func(link *cephtap.Held, tag string) {
			GinkgoHelper()
			Expect(two.NewIndexOpForTest(rec, key, tag).Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			link.Send()
		}
		write("a")
		refused(links.Next(ctx), "other")
		slow := links.Next(ctx)
		write("b")
		links.Next(ctx) // b's, which has taken the turn over
		refused(slow, "another")
		Consistently(links.Held).WithTimeout(300 * time.Millisecond).Should(HaveLen(1))
		links.Open()
		done.Wait()
	}, inTime)

	// The DELETE has marked the key's head as an OLH's, and the index has no OLH entry
	// of the name before its link.
	It("is linked by a PUT that lost a round beside the name's first delete marker", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended, "")
		put(ctx, one, key, "before")
		settle(one)
		marker := c.On(cephtap.Calls("bucket_link_olh")).Hold()
		var deleted sync.WaitGroup
		deleted.Go(func() {
			defer GinkgoRecover()
			Expect(two.DeleteObject(ctx, rec, key, op.DeleteParams{LockDecided: true, Again: permitted})).Error().NotTo(HaveOccurred())
		})
		held := marker.Next(ctx)
		c.On(cephtap.Calls("bucket_link_olh")).Before(func(within context.Context, _ cephtap.Op) {
			Expect(two.NewIndexOpForTest(rec, key, "other").Prepare(within, rgwcls.OpAdd)).To(Succeed())
		}).Send()
		put(ctx, one, key, "mine")
		Expect(listed()).To(ConsistOf(HaveField("Tag", "mine")))
		held.Send()
		deleted.Wait()
	}, inTime)

	It("does not outlast a null version unlinked as the last op on it is canceled", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned, "")
		put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1")
		rec.Info.Flags |= meta.BucketVersionsSuspended
		put(ctx, one, key, "null")
		settle(one)
		mine, gone := one.NewIndexOpForTest(rec, key, "mine"), two.NewIndexOpForTest(rec, key, "gone")
		Expect(mine.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Expect(gone.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
		en, _ := entry()
		c.Apply(rookIndexPool, "", oid, func(w *radosclient.WriteOp, r denc.Release) {
			rgwcls.BucketCompleteOp(w, rgwcls.CompleteOp{
				Op: rgwcls.OpDel, Key: rgwcls.ObjKey{Name: "k"}, Tag: "gone", Ver: rgwcls.EntryVer{Pool: en.Ver.Pool, Epoch: en.Ver.Epoch + 1},
			}, r)
		})
		en, _ = entry()
		Expect([]any{en.Exists, len(listed())}).To(Equal([]any{false, 1}))
		c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
			olh, _ := c.OLHEntry(rookIndexPool, "", oid, "k")
			c.Apply(rookIndexPool, "", oid, func(w *radosclient.WriteOp, r denc.Release) {
				rgwcls.UnlinkInstance(w, rgwcls.UnlinkInstanceOp{Key: rgwcls.ObjKey{Name: "k"}, OpTag: "unlink", OLHEpoch: olh.Epoch + 1, OLHTag: olh.Tag}, r)
			})
			Expect(listed()).To(BeEmpty())
		}).Send()
		mine.Cancel()
		settle(one)
		en, ok := entry()
		Expect(ok).To(BeFalse(), "an entry that no listing has: %+v", en)
	}, inTime)

	// Each writer of the key waits for the answer to its last before the next one.
	DescribeTable("takes no more index writes than its writers' own, and holds none of their ops, with many writers at once",
		func(ctx SpecContext, state int, write func(ctx context.Context, tag string)) {
			b := bucketStates[state]
			start(ctx, b.flags, b.instance)
			if b.instance == "" && rec.Info.Versioned() {
				put(ctx, one, meta.ObjKey{Name: "k", Instance: "v1"}, "v1") // has each PUT link the null version
			}
			put(ctx, one, key, "before")
			settle(one)
			shard := c.At(rookIndexPool, "", oid)
			defer c.Before(func(context.Context, cephtap.Op) { time.Sleep(5 * time.Millisecond) }, shard)()
			const writers, times = 200, 4
			prepares := c.Record(cephtap.Calls("bucket_prepare_op"), shard)
			ends := c.Record(cephtap.Calls("bucket_complete_op"), shard)
			links := c.Record(cephtap.Calls("bucket_link_olh"), shard)
			var all sync.WaitGroup
			for i := range writers {
				all.Go(func() {
					defer GinkgoRecover()
					for j := range times {
						write(ctx, fmt.Sprintf("w%d-%d", i, j))
					}
				})
			}
			all.Wait()
			Eventually(one.PendingCompletionsForTest).WithTimeout(10 * time.Second).Should(BeZero())
			en, _ := entry()
			Expect(en.PendingMap).To(BeEmpty())
			Expect([]any{en.Exists, en.Tag}).To(Equal([]any{true, headTag()}))
			Expect(prepares.Ops()).To(HaveLen(writers * times))
			Expect(len(ends.Ops())).To(BeNumerically("<=", writers*times), "the refused ones too")
			landed := 0
			for _, l := range links.Ops() {
				if l.Err == nil {
					landed++
				}
			}
			Expect(len(links.Ops())).To(BeNumerically("<=", writers+4*landed), "one of each writer before any has a turn, and three refused in the turn of each")
		},
		Entry("PUTs, on a bucket never versioned", SpecTimeout(10*time.Minute), 0, func(ctx context.Context, tag string) { put(ctx, one, key, tag) }),
		Entry("PUTs, on a suspended bucket", SpecTimeout(10*time.Minute), 2, func(ctx context.Context, tag string) { put(ctx, one, key, tag) }),
		Entry("tag writes, on a versioned bucket", SpecTimeout(10*time.Minute), 1, func(ctx context.Context, _ string) {
			st, err := one.StatObject(ctx, rec, named())
			Expect(err).NotTo(HaveOccurred())
			err = one.SetObjectAttrs(ctx, st, map[string][]byte{tags.Attr: []byte("t")}, nil)
			Expect(err).To(Or(Not(HaveOccurred()), MatchError(op.ErrConcurrentModification)))
		}),
	)

	// The requests to Ceph of a write that nothing races.
	DescribeTable("costs no more than its write takes",
		func(ctx SpecContext, state int, want map[string]string) {
			b := bucketStates[state]
			start(ctx, b.flags, b.instance)
			put(ctx, one, key, "before")
			settle(one)
			got := map[string]string{}
			count := func(what string, do func()) {
				GinkgoHelper()
				reads, writes := c.Record(cephtap.Reads), c.Record(cephtap.Writes)
				do()
				settle(one)
				got[what] = fmt.Sprintf("%d reads, %d writes", len(reads.Ops()), len(writes.Ops()))
			}
			count("tag", func() { tag(ctx, one) })
			next := key
			if next.Instance != "" {
				next.Instance = "v2"
			}
			count("PUT", func() { put(ctx, one, next, "after") })
			count("DELETE", func() { remove(ctx, one) })
			Expect(got).To(Equal(want))
		},
		Entry("on a bucket never versioned", inTime, 0, map[string]string{"tag": "2 reads, 3 writes", "PUT": "2 reads, 4 writes", "DELETE": "1 reads, 3 writes"}),
		Entry("on a versioned bucket", inTime, 1, map[string]string{"tag": "2 reads, 3 writes", "PUT": "3 reads, 7 writes", "DELETE": "6 reads, 7 writes"}),
		Entry("on a suspended bucket", inTime, 2, map[string]string{"tag": "2 reads, 3 writes", "PUT": "3 reads, 4 writes", "DELETE": "7 reads, 8 writes"}),
	)
})
