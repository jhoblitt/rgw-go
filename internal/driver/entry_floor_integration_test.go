//go:build integration

package driver_test

import (
	"context"
	"encoding/binary"
	"fmt"
	"slices"
	"strconv"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
	"github.com/onsi/gomega/types"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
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
		})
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
			})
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
	})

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
	})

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
	})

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
	})

	It("goes with a failed write's new entry", func(ctx SpecContext) {
		prepares(ctx, s, "mine", rgwcls.OpAdd).Cancel()
		settle(s)
		_, ok := entry()
		Expect(ok).To(BeFalse())
	})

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
	})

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
	})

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
		Entry("a write that landed", func(ctx context.Context) {
			adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		}, HaveExactElements(And(HaveField("Exists", true), HaveField("Ver", ver(10)), HaveField("Meta.ETag", "10"), HaveField("PendingMap", BeEmpty())), true)),
		Entry("an op of another gateway", func(ctx context.Context) {
			prepares(ctx, late, "other", rgwcls.OpAdd)
		}, HaveExactElements(And(HaveField("Exists", false), HaveField("PendingMap", HaveExactElements(HaveField("Tag", "other")))), true)),
		Entry("nothing", func(context.Context) {}, HaveExactElements(rgwcls.DirEntry{}, false)),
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
		Entry("where a newer release wrote it", func(context.Context) {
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
		Entry("where a reshard copies the shard from its log", cephtest.On(denc.Tentacle), func(ctx context.Context) {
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
	})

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
	})

	// The outcome of the reset's prepare is unknown.
	It("stays as it was under a reset whose prepare landed unheard", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		c.On(cephtap.Calls("bucket_prepare_op")).LoseReply()
		Expect(s.ResetCurrentForTest(ctx, rec, key)).To(MatchError(radosclient.ErrTimedOut))
		en, _ := entry()
		Expect(en.Ver).To(Equal(ver(10)))
		Expect(en.PendingMap).To(BeEmpty())
	})
	It("stays as it was under a reset whose prepare never lands", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		en, _ := entry()
		c.On(cephtap.Calls("bucket_prepare_op")).Refuse(cephtap.ETIMEDOUT)
		Expect(s.ResetCurrentForTest(ctx, rec, key)).To(MatchError(radosclient.ErrTimedOut))
		after, _ := entry()
		Expect(after).To(Equal(en))
	})
	It("stays as it was under a reset whose prepare lands just before its cancel", func(ctx SpecContext) {
		adds(late, prepares(ctx, late, "first", rgwcls.OpAdd), 10)
		held := c.On(cephtap.Calls("bucket_prepare_op")).SendLate()
		c.On(cancelsOp("")).Before(func(ctx context.Context, _ cephtap.Op) { Expect(held.Send(ctx)).Error().NotTo(HaveOccurred()) }).Send()
		Expect(s.ResetCurrentForTest(ctx, rec, key)).To(MatchError(radosclient.ErrTimedOut))
		en, _ := entry()
		Expect(en.Ver).To(Equal(ver(10)))
		Expect(en.PendingMap).To(BeEmpty())
	})
})
