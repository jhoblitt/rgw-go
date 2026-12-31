//go:build integration

package driver_test

import (
	"context"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("an index completion on its way to librados", cephtest.CheckCluster, func() {
	// The class skips the older of two that change places here, and leaves its version
	// on the entry.
	It("is overtaken by no newer one of its entry between being judged and being handed over", func(ctx SpecContext) {
		c := newIndexSite(ctx)
		rec := testBucket("zone-ceph-objectstore.4156.1", 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		st, err := openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		complete := func(tag string, epoch uint64) {
			GinkgoHelper()
			x := st.NewIndexOpForTest(rec, meta.ObjKey{Name: "k"}, tag)
			Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			x.Complete(rgwcls.EntryVer{Pool: 7, Epoch: epoch}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, ETag: tag})
		}
		judged, free := make(chan struct{}), make(chan struct{})
		c.AsHanded(func(context.Context, cephtap.Op) {
			close(judged)
			awaits(ctx, free)
		}, func(o cephtap.Op) bool {
			cp, ok := rgwcls.CompleteOp{}, false
			if o.Kind == cephtap.KindWrite {
				cp, ok = completionOf(o.Write)
			}
			return ok && cp.Tag == "older"
		})
		complete("older", 2)
		Eventually(ctx, judged).Should(BeClosed())
		complete("newer", 3)
		Consistently(st.PendingCompletionsForTest).WithTimeout(300*time.Millisecond).Should(Equal(2), "the newer waits")
		close(free)
		settle(st)
		en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, "k"), "k")
		Expect([]any{en.Meta.ETag, en.Ver.Epoch, len(en.PendingMap)}).To(Equal([]any{"newer", uint64(3), 0}))
	})

	It("holds up the later ones of its entry alone, and a stop ends their wait", func(ctx SpecContext) {
		c := newIndexSite(ctx)
		rec := testBucket("zone-ceph-objectstore.4156.1", 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		st, err := openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		ver := func(epoch uint64) rgwcls.EntryVer { return rgwcls.EntryVer{Pool: 7, Epoch: epoch} }
		complete := func(name, tag string, epoch uint64) {
			GinkgoHelper()
			x := st.NewIndexOpForTest(rec, meta.ObjKey{Name: name}, tag)
			Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			x.Complete(ver(epoch), rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, ETag: tag})
		}
		complete("k", "first", 2) // the entry has an order, which its memory keeps
		settle(st)
		handed := st.HoldHandingForTest(rec, meta.ObjKey{Name: "k"})
		complete("k", "second", 3)
		complete("k", "third", 4)
		complete("other", "another entry's", 1)
		Eventually(st.PendingCompletionsForTest).WithTimeout(soon).Should(Equal(2))
		Consistently(st.PendingCompletionsForTest).WithTimeout(200 * time.Millisecond).Should(Equal(2))
		en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, "k"), "k")
		Expect(en.Meta.ETag).To(Equal("first"))

		handed()
		settle(st)
		en, _ = c.Entry(rookIndexPool, "", indexShardOID(rec, "k"), "k")
		Expect(en.Meta.ETag).To(Equal("third"))

		handed = st.HoldHandingForTest(rec, meta.ObjKey{Name: "k"})
		DeferCleanup(handed)
		complete("k", "fourth", 5)
		Consistently(st.PendingCompletionsForTest).WithTimeout(200 * time.Millisecond).Should(Equal(1))
		ended, cancel := context.WithCancel(ctx)
		cancel()
		stopped := make(chan error, 1)
		go func() { stopped <- st.Run(ended) }()
		Eventually(stopped).WithTimeout(soon).Should(Receive(BeNil()))
		Expect(st.PendingCompletionsForTest()).To(BeZero())
	})

	DescribeTable("is judged against one that a request awaited", func(ctx SpecContext, mod rgwcls.ModifyOp, end func(ctx context.Context, x *driver.IndexOp, ver rgwcls.EntryVer) error) {
		c := newIndexSite(ctx)
		rec := testBucket("zone-ceph-objectstore.4156.1", 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		st, err := openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		ver := func(epoch uint64) rgwcls.EntryVer { return rgwcls.EntryVer{Pool: 7, Epoch: epoch} }
		prepared := func(tag string, mod rgwcls.ModifyOp) *driver.IndexOp {
			GinkgoHelper()
			x := st.NewIndexOpForTest(rec, meta.ObjKey{Name: "k"}, tag)
			Expect(x.Prepare(ctx, mod)).To(Succeed())
			return x
		}
		data := rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain}
		Expect(prepared("first", rgwcls.OpAdd).CompleteSync(ctx, ver(1), data)).To(Succeed())
		older, awaited := prepared("older", rgwcls.OpAdd), prepared("awaited", mod)
		Expect(end(ctx, awaited, ver(3))).To(Succeed())
		log := c.Record(cephtap.Calls("bucket_complete_op"))
		older.Complete(ver(2), data)
		settle(st)
		Expect(log.Ops()).To(HaveLen(1))
		sent, ok := completionOf(log.Ops()[0].Write)
		Expect(ok).To(BeTrue())
		Expect(sent.Op).To(Equal(rgwcls.OpCancel))
	},
		Entry("a new write's", rgwcls.OpAdd, func(ctx context.Context, x *driver.IndexOp, ver rgwcls.EntryVer) error {
			return x.CompleteSync(ctx, ver, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		}),
		Entry("that of a write in place", rgwcls.OpAdd, func(ctx context.Context, x *driver.IndexOp, ver rgwcls.EntryVer) error {
			return x.InPlaceForTest().CompleteSync(ctx, ver, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain})
		}),
		Entry("the null version's removal", rgwcls.OpDel, func(ctx context.Context, x *driver.IndexOp, ver rgwcls.EntryVer) error {
			return x.CompleteDelSyncForTest(ctx, ver)
		}),
	)
})
