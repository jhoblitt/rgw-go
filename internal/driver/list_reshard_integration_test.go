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
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A listing repairs the pending entries it meets on the shard it read. While a
// reshard copies that shard the repair would miss the copy, so the shard
// refuses it on both releases, and a later listing repairs the entry where it
// is by then.
var _ = Describe("a listing's repair of the index beside a reshard", cephtest.CheckCluster, func() {
	const name = "plain"
	var (
		c   *site
		s   *driver.Store
		rec *op.BucketRecord
	)
	begin := func(ctx context.Context, logsData bool) {
		GinkgoHelper()
		c = newPutSite(ctx)
		if logsData {
			logDataOn(c)
		}
		var err error
		s, err = openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		rec, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: name, Owner: aliceOwner, Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(aliceOwner),
		})
		Expect(err).NotTo(HaveOccurred())
		// A write of each key stopped before its completion: stored has its
		// object, gone has none.
		for _, key := range []string{"stored", "gone"} {
			e := entry(key, 1)
			e.PendingMap = []rgwcls.PendingEntry{{Tag: "tx1", Info: rgwcls.PendingInfo{
				State: rgwcls.PendingModify, Timestamp: indexMtime, Op: uint8(rgwcls.OpAdd),
			}}}
			seedIndexEntry(c, rookIndexPool, indexShardOID(rec, key), e)
		}
		c.Store(testDataPool, "", rec.Info.Bucket.Marker+"_stored", &cephstate.Object{Data: []byte("x"), Mtime: indexMtime})
	}
	// list is a listing as a client sees it, once its suggestions are done.
	list := func(ctx context.Context) {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(keys(res.Entries)).To(Equal([]string{"stored"}))
		Expect(res.Truncated).To(BeFalse())
		settleSuggestions(s)
	}
	index := func() map[string]map[string][]byte {
		GinkgoHelper()
		all := map[string]map[string][]byte{}
		for _, oid := range bucketShardOIDs(rec) {
			if o := c.Object(rookIndexPool, "", oid); o != nil {
				all[oid] = o.Omap
			}
		}
		return all
	}
	expectRepaired := func() {
		GinkgoHelper()
		_, ok := c.Entry(rookIndexPool, "", indexShardOID(rec, "gone"), "gone")
		Expect(ok).To(BeFalse())
		en, ok := c.Entry(rookIndexPool, "", indexShardOID(rec, "stored"), "stored")
		Expect(ok).To(BeTrue())
		Expect(en.PendingMap).To(BeEmpty())
	}
	// answers are Ceph's to the suggestions sent from now on.
	answers := func() func() []error {
		sent := c.Record(suggests)
		return func() (errs []error) {
			for _, o := range sent.Ops() {
				errs = append(errs, o.Err)
			}
			sent.Clear()
			return errs
		}
	}
	reread := func(ctx context.Context) {
		GinkgoHelper()
		var err error
		rec, err = s.GetBucketUncached(ctx, "", name)
		Expect(err).NotTo(HaveOccurred())
	}

	It("repairs both entries where there is no reshard", func(ctx SpecContext) {
		begin(ctx, false)
		list(ctx)
		expectRepaired()
	})

	It("leaves a shard marked as resharding as it was, and repairs it once that is over", func(ctx SpecContext) {
		begin(ctx, false)
		mark := func(status uint8) {
			for _, key := range []string{"stored", "gone"} {
				setReshardStatus(ctx, c, indexShardOID(rec, key), status)
			}
		}
		mark(rgwcls.ReshardInProgress)
		was, answered := index(), answers()
		list(ctx)
		Expect(index()).To(Equal(was))
		Expect(answered()).To(And(Not(BeEmpty()), HaveEach(MatchError(radosclient.ErrBusyResharding))))
		mark(rgwcls.ReshardNone)
		list(ctx)
		expectRepaired()
	})

	for what, logsData := range map[string]bool{"keeps the old shards": true, "removes them": false} {
		It("changes no old shard once a reshard that "+what+" is over, and a listing repairs the new ones", func(ctx SpecContext) {
			begin(ctx, logsData)
			held := c.On(suggests).Hold()
			answered := answers()
			res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{Prefix: "gone", MaxKeys: 10})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.Entries).To(BeEmpty())
			sent := held.Next(ctx)
			c.reshard(ctx, name)
			was := index()
			sent.Send()
			settleSuggestions(s)
			Expect(index()).To(Equal(was))
			refusal := radosclient.ErrNotFound
			if logsData {
				refusal = radosclient.ErrBusyResharding
			}
			Expect(answered()).To(HaveExactElements(MatchError(refusal)))

			reread(ctx)
			_, ok := c.Entry(rookIndexPool, "", indexShardOID(rec, "gone"), "gone")
			Expect(ok).To(BeTrue(), "the reshard copied it")
			list(ctx)
			expectRepaired()
		}, NodeTimeout(time.Minute))
	}

	It("drops its suggestion for a shard that is gone, and makes none", func(ctx SpecContext) {
		begin(ctx, false)
		oid := indexShardOID(rec, "gone")
		c.On(suggests, cephtap.Object(oid)).Before(func(context.Context, cephtap.Op) { c.Remove(rookIndexPool, "", oid) }).Send()
		list(ctx)
		Expect(c.Object(rookIndexPool, "", oid)).To(BeNil())
	})
})
