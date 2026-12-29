//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("an index completion that a request awaits", cephtest.CheckCluster, func() {
	const inTime = SpecTimeout(2 * time.Minute)
	var (
		c   *site
		st  *driver.Store
		rec *op.BucketRecord
		key meta.ObjKey
	)
	ver := func(epoch uint64) rgwcls.EntryVer { return rgwcls.EntryVer{Pool: 7, Epoch: epoch} }
	data := func(tag string) rgwcls.DirEntryMeta {
		return rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, ETag: tag}
	}
	prepared := func(ctx context.Context, g *driver.Store, tag string, mod rgwcls.ModifyOp) *driver.IndexOp {
		GinkgoHelper()
		x := g.NewIndexOpForTest(rec, key, tag)
		Expect(x.Prepare(ctx, mod)).To(Succeed())
		return x
	}
	entry := func() rgwcls.DirEntry {
		GinkgoHelper()
		en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, key.Name), key.Name)
		return en
	}
	completes := func(tag string) cephtap.Match {
		return func(o cephtap.Op) bool {
			if o.Kind != cephtap.KindWrite {
				return false
			}
			cp, ok := completionOf(o.Write)
			return ok && cp.Tag == tag
		}
	}
	// landed is how each completion that landed did.
	landed := func(log *cephtap.Log) (as []rgwcls.ModifyOp) {
		for _, o := range log.Ops() {
			if cp, _ := completionOf(o.Write); o.Err == nil && o.Sent > 0 {
				as = append(as, cp.Op)
			}
		}
		return as
	}
	BeforeEach(func(ctx SpecContext) {
		c, key = newIndexSite(ctx), meta.ObjKey{Name: "k"}
		rec = testBucket("zone-ceph-objectstore.4156.1", 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		var err error
		st, err = openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
	})
	first := func(ctx context.Context) {
		GinkgoHelper()
		Expect(prepared(ctx, st, "first", rgwcls.OpAdd).CompleteSync(ctx, ver(1), data("first"))).To(Succeed())
	}

	type sync func(ctx context.Context, x *driver.IndexOp) error
	adds := func(ctx context.Context, x *driver.IndexOp) error {
		return x.CompleteSync(ctx, ver(3), data("awaited"))
	}
	inPlace := func(ctx context.Context, x *driver.IndexOp) error { return adds(ctx, x.InPlaceForTest()) }

	DescribeTable("is of its entry's order until it is answered, and no longer", func(ctx SpecContext, mod rgwcls.ModifyOp, end sync) {
		const memory = 50 * time.Millisecond
		st.SetOrderMemoryForTest(memory)
		first(ctx)
		older, awaited := prepared(ctx, st, "older", rgwcls.OpAdd), prepared(ctx, st, "awaited", mod)
		way := c.On(completes("awaited")).Hold()
		DeferCleanup(way.Open)
		done := make(chan error, 1)
		go func() { done <- end(ctx, awaited) }()
		held := way.Next(ctx)
		time.Sleep(3 * memory)
		log := c.Record(completes("older"))
		older.Complete(ver(2), data("older"))
		settle(st)
		Expect(landed(log)).To(Equal([]rgwcls.ModifyOp{rgwcls.OpCancel}))
		held.Send()
		var err error
		Eventually(ctx, done).Should(Receive(&err))
		Expect(err).NotTo(HaveOccurred())
		en := entry()
		Expect([]any{en.Exists, len(en.PendingMap)}).To(Equal([]any{mod == rgwcls.OpAdd, 0}))
		Eventually(func() int { all, _ := st.OrderedEntriesForTest(); return all }).WithTimeout(soon).Should(BeZero())
	},
		Entry("a new write's", inTime, rgwcls.OpAdd, sync(adds)),
		Entry("that of a write in place", inTime, rgwcls.OpAdd, sync(inPlace)),
		Entry("the null version's removal", inTime, rgwcls.OpDel, sync(func(ctx context.Context, x *driver.IndexOp) error {
			return x.CompleteDelSyncForTest(ctx, ver(3))
		})),
	)

	DescribeTable("joins its entry's order once those before it have landed, as they are", func(ctx SpecContext, end sync) {
		first(ctx)
		older, awaited := prepared(ctx, st, "older", rgwcls.OpAdd), prepared(ctx, st, "awaited", rgwcls.OpAdd)
		handed := st.HoldHandingForTest(rec, key)
		DeferCleanup(handed)
		log := c.Record(cephtap.Calls("bucket_complete_op"))
		older.Complete(ver(2), data("older"))
		done := make(chan error, 1)
		go func() { done <- end(ctx, awaited) }()
		Consistently(done).WithTimeout(300 * time.Millisecond).ShouldNot(Receive())
		handed()
		var err error
		Eventually(ctx, done).Should(Receive(&err))
		Expect(err).NotTo(HaveOccurred())
		settle(st)
		Expect(landed(log)).To(Equal([]rgwcls.ModifyOp{rgwcls.OpAdd, rgwcls.OpAdd}))
		en := entry()
		Expect([]any{en.Meta.ETag, en.Ver, len(en.PendingMap)}).To(Equal([]any{"awaited", ver(3), 0}))
	},
		Entry("a new write's", inTime, sync(adds)),
		Entry("that of a write in place", inTime, sync(inPlace)),
	)

	It("leaves none of its op on the entry where a newer one overtook it, however long other gateways change the entry", func(ctx SpecContext) {
		driver.SetCondSleepForTest(st, func(context.Context, time.Duration) error { return nil })
		other, err := openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		older, newer := prepared(ctx, st, "older", rgwcls.OpAdd), prepared(ctx, st, "newer", rgwcls.OpAdd)
		Expect(newer.CompleteSync(ctx, ver(3), data("newer"))).To(Succeed())
		changes := 0
		c.On(completes("older")).Times(driver.OLHAttempts + 1).Before(func(within context.Context, _ cephtap.Op) { // the first is withdrawn
			changes++
			prepared(within, other, fmt.Sprint("other", changes), rgwcls.OpAdd)
		}).Send()
		Expect(older.CompleteSync(ctx, ver(2), data("older"))).To(Succeed())
		settle(st)
		en := entry()
		Expect([]any{en.Meta.ETag, en.Ver}).To(Equal([]any{"newer", ver(3)}))
		Expect(en.PendingMap).To(And(HaveLen(changes), Not(ContainElement(HaveField("Tag", "older")))))
	}, inTime)
})
