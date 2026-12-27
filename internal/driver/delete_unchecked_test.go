//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The store is the last to see the version that a delete removes, and its
// caller may have decided on a bucket's record older than the version's lock.
var _ = Describe("the store's delete of a locked version, on a bucket without object lock", cephtest.CheckCluster, func() {
	var d *taggedDeletes
	BeforeEach(func(ctx SpecContext) { d = newTaggedDeletes(ctx, cephlink.Release()) })
	legalHold := func(status string) map[string][]byte {
		return map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: status})}
	}
	ended := func() map[string][]byte {
		return map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: time.Now().Add(-time.Hour)})}
	}

	shapes := []struct { //nolint:ginkgolinter // the specs are generated from it
		name           string
		seed           func(ctx context.Context)
		named, removed string
	}{
		{"a plain object", func(ctx context.Context) { d.put(ctx, "", "") }, "", meta.NullInstance},
		{"a named version", func(ctx context.Context) { d.enable(ctx); d.put(ctx, "v1", "") }, "v1", "v1"},
		{"a null version by its id", func(ctx context.Context) { d.put(ctx, "", ""); d.enable(ctx) }, meta.NullInstance, meta.NullInstance},
		{"a null version that a delete marker replaces", func(ctx context.Context) { d.suspend(ctx); d.put(ctx, "", "") }, "", meta.NullInstance},
	}
	for _, sh := range shapes {
		for _, lock := range []struct {
			name  string
			attrs func() map[string][]byte
		}{
			{"a legal hold", func() map[string][]byte { return legalHold("ON") }},
			{"a legal hold that is off", func() map[string][]byte { return legalHold("OFF") }},
			{"a retention that has ended", ended},
		} {
			It("is refused with nothing written, and made by a caller that decided the lock: "+sh.name+" under "+lock.name, func(ctx SpecContext) {
				sh.seed(ctx)
				Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, sh.removed), lock.attrs(), nil)).To(Succeed())
				settle(d.s)
				listed := d.listed()
				writes := d.c.Record(cephtap.Writes)
				_, err := d.s.DeleteObject(ctx, d.rec, versionOfK(sh.named), op.DeleteParams{Again: permitted})
				Expect(err).To(MatchError(op.ErrLockUnchecked))
				settle(d.s)
				if sh.name != "a plain object" {
					Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(sh.named), op.DeleteParams{Expect: d.stat(ctx, sh.removed)})).
						Error().To(MatchError(op.ErrLockUnchecked), "one held to a state its caller judged for something else")
				}
				settle(d.s)
				Expect(writes.Ops()).To(BeEmpty())
				Expect(d.exists(ctx, sh.removed)).To(BeTrue())
				Expect(d.listed()).To(Equal(listed))

				Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(sh.named), op.DeleteParams{Unjudged: true, LockDecided: true})).Error().NotTo(HaveOccurred())
				Expect(d.exists(ctx, sh.removed)).To(BeFalse())
			})
		}
	}

	for _, sh := range shapes {
		// The round after a refused removal reads the bucket's record after the
		// version, so what it finds there of object lock is current.
		It("is made by its own later round, on a record as read after the lock: "+sh.name, func(ctx SpecContext) {
			sh.seed(ctx)
			d.c.On(cephtap.Writes, cephtap.Calls("obj_remove")).Before(func(ctx context.Context, _ cephtap.Op) {
				defer GinkgoRecover()
				Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, sh.removed), legalHold("ON"), nil)).To(Succeed())
			}).Send()
			Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(sh.named), op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
			Expect(d.exists(ctx, sh.removed)).To(BeFalse())
		})
		if sh.name == "a plain object" {
			continue
		}
		// The replay left to another delete keeps no GOVERNANCE retention, which
		// some deletes pass.
		It("makes its own replay, though told to leave it to another delete: "+sh.name, func(ctx SpecContext) {
			sh.seed(ctx)
			logged := func(o cephtap.Op) bool {
				return cephtap.Calls("bucket_unlink_instance")(o) || cephtap.Calls("bucket_link_olh")(o)
			}
			d.c.On(cephtap.Writes, logged).After(func(ctx context.Context, _ cephtap.Op) {
				defer GinkgoRecover()
				retained := map[string][]byte{meta.AttrObjectRetention: encode(meta.ObjectRetention{Mode: "GOVERNANCE", RetainUntil: time.Now().Add(time.Hour)})}
				Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, sh.removed), retained, nil)).To(Succeed())
			}).Send()
			_, err := d.s.DeleteObject(ctx, d.rec, versionOfK(sh.named), op.DeleteParams{SkipOLHUpdate: true})
			Expect(err).To(MatchError(op.ErrSlowDown), "refused, with nothing to judge another round")
			Expect(d.s.UpdateOLH(ctx, d.rec, versionOfK(""))).To(Succeed())
			Expect(d.exists(ctx, sh.removed)).To(BeTrue())
			Expect(d.stat(ctx, sh.removed).Attrs).To(HaveKey(meta.AttrObjectRetention))
		})
	}

	// Nothing reads the version again for a delete that asks for no judgement, so
	// its later round has checked no lock either.
	It("is refused by its own later round when nothing judged that one", func(ctx SpecContext) {
		d.enable(ctx)
		d.put(ctx, "v1", "")
		d.c.On(cephtap.Writes, cephtap.Calls("obj_remove")).Before(func(ctx context.Context, _ cephtap.Op) {
			defer GinkgoRecover()
			Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, "v1"), legalHold("ON"), nil)).To(Succeed())
		}).Send()
		Expect(d.s.DeleteObject(ctx, d.rec, versionOfK("v1"), op.DeleteParams{Unjudged: true, Again: permitted})).Error().To(MatchError(op.ErrLockUnchecked))
		Expect(d.exists(ctx, "v1")).To(BeTrue())
	})

	It("is not asked about by a delete marker that removes nothing", func(ctx SpecContext) {
		d.put(ctx, "", "")
		d.enable(ctx)
		Expect(d.s.SetObjectAttrs(ctx, d.stat(ctx, meta.NullInstance), legalHold("ON"), nil)).To(Succeed())
		settle(d.s)
		links := d.c.Record(cephtap.Writes, cephtap.Calls("bucket_link_olh"))
		Expect(d.s.DeleteObject(ctx, d.rec, versionOfK(""), op.DeleteParams{Again: permitted})).To(HaveField("DeleteMarker", true))
		settle(d.s)
		Expect(links.Ops()).To(HaveLen(1))
		Expect(d.exists(ctx, meta.NullInstance)).To(BeTrue())
	})

	It("removes every version of a key whose deletes run side by side", func(ctx SpecContext) {
		const versions = 32
		d.store(ctx, func(rec *op.BucketRecord) {
			rec.Info.Flags |= meta.BucketVersioned
			rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
		})
		for i := range versions {
			d.put(ctx, fmt.Sprintf("v%d", i), "")
		}
		var wg sync.WaitGroup
		errs := make([]error, versions)
		reads, writes := d.c.Record(cephtap.Reads), d.c.Record(cephtap.Writes)
		start := time.Now()
		for i := range versions {
			wg.Go(func() {
				_, errs[i] = d.s.DeleteObject(ctx, d.rec, versionOfK(fmt.Sprintf("v%d", i)), op.DeleteParams{Again: permitted, SkipOLHUpdate: i < versions-1})
			})
		}
		wg.Wait()
		took := time.Since(start)
		Expect(errs).To(HaveEach(BeNil()))
		Expect(d.s.UpdateOLH(ctx, d.rec, versionOfK(""))).To(Succeed())
		settle(d.s)
		AddReportEntry("deletes of one key", fmt.Sprintf("%d versions: %s, %d reads, %d writes", versions, took, len(reads.Ops()), len(writes.Ops())), ReportEntryVisibilityAlways)
		Expect(d.listed()).To(BeEmpty())
	})

	// Each delete replays the key's log, so deletes that ran at once would pay
	// for each other's.
	DescribeTable("deletes the versions of one key through DeleteObjects at a cost that each adds alone", func(ctx SpecContext, flags uint32, reads, writes int) {
		cost := func(versions int) (int, int) {
			GinkgoHelper()
			d.store(ctx, func(rec *op.BucketRecord) {
				rec.Info.Flags |= meta.BucketVersioned | flags
				rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
			})
			entries := make([]op.DeleteObjectsEntry, versions)
			for i := range entries {
				entries[i].Key = versionOfK(fmt.Sprintf("v%d", i))
				d.put(ctx, entries[i].Key.Instance, "")
			}
			d.env.Conf = conf(map[string]string{"rgw_multi_obj_del_max_aio": "16"})
			var errs []error
			r, w := d.c.Record(cephtap.Reads), d.c.Record(cephtap.Writes)
			Expect(op.Run(ctx, &op.DeleteObjects{
				Parse:  func([]byte) ([]op.DeleteObjectsEntry, error) { return entries, nil },
				Status: func(err error) { Expect(err).NotTo(HaveOccurred()) },
				Begin:  func() error { return nil },
				Result: func(res op.DeleteResult) { errs = append(errs, res.Err) },
			}, &op.Request{
				Method: http.MethodPost, Bucket: "b", Identity: d.alice, Env: d.env, Header: http.Header{"Content-Length": {"1"}},
				Query: url.Values{"delete": {""}}, Body: strings.NewReader("x"), ContentLength: 1,
			})).To(Succeed())
			settle(d.s)
			Expect(errs).To(And(HaveLen(versions), HaveEach(BeNil())))
			Expect(d.listed()).To(BeEmpty())
			return len(r.Ops()), len(w.Ops())
		}
		fewReads, fewWrites := cost(8)
		manyReads, manyWrites := cost(40)
		AddReportEntry("requests", fmt.Sprintf("8 versions: %d reads, %d writes; 40: %d, %d", fewReads, fewWrites, manyReads, manyWrites), ReportEntryVisibilityAlways)
		Expect(manyReads-fewReads).To(BeNumerically("<=", 32*reads), "reads of 32 more versions")
		Expect(manyWrites-fewWrites).To(BeNumerically("<=", 32*writes), "writes of 32 more versions")
	},
		Entry("without object lock", uint32(0), 6, 7),
		Entry("with object lock", uint32(meta.BucketObjLockEnabled), 8, 7),
	)
})
