//go:build integration

package op_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("admin usage ops", cephtest.CheckCluster, func() {
	const (
		h1   = uint64(1790596800)
		h2   = h1 + 3600
		acct = "RGW00000000000000001"
	)
	var (
		ctx   context.Context
		store *cephsite.Store
		env   *op.Env
		// pages is what ShowUsage handed its sink, one entry per page, each
		// copied when the page arrived, as the route renders it then.
		pages [][]op.UsageRecord
	)
	put := func(user, bucket string, epoch uint64, cat string, ops uint64) {
		store.AddUsage(op.UsageRecord{
			Owner: user, Bucket: bucket, Epoch: epoch,
			Categories: map[string]op.UsageData{cat: {BytesReceived: 10 * ops, Ops: ops, SuccessfulOps: ops}},
		})
	}
	BeforeEach(func() {
		ctx = context.Background()
		pages = nil
		pools := meta.NewZonePlacementInfo()
		store = cephsite.New(ctx, cephsite.Config{Params: meta.ZoneParams{
			Name: "z1", PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools},
		}})
		for _, b := range []struct {
			name  string
			owner meta.Owner
		}{
			{"plain", meta.UserOwner(meta.UserID{ID: "alice"})},
			{"acctb", meta.AccountOwner(acct)},
		} {
			store.AddOwner(b.owner)
			_, err := store.CreateBucket(ctx, op.CreateBucketParams{
				Name: b.name, Owner: b.owner, Placement: meta.PlacementRule{Name: "default-placement"},
			})
			Expect(err).NotTo(HaveOccurred())
		}
		env = &op.Env{Zone: store, Users: store, Buckets: store, UsageReader: store, Metrics: op.NopMetrics{}}
		put("alice", "plain", h1, "put_obj", 1)
		put("alice", "plain", h2, "get_obj", 2)
		put("alice", "other", h1, "put_obj", 3)
		put("bob", "b", h2, "get_obj", 4)
	})
	runAs := func(c context.Context, o op.Op, caps meta.Caps) error {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		u.Caps = caps
		return op.Run(c, o, &op.Request{Env: env, Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: caps,
		}})
	}
	show := func(mod func(o *op.ShowUsage)) (*op.ShowUsage, error) {
		pages = nil
		o := &op.ShowUsage{End: math.MaxUint64, ShowEntries: true, ShowSummary: true}
		// The sink copies its page as the route's renderer consumes it, when
		// it arrives, so a page the op kept past the next read shows up
		// changed.
		o.Page = func(recs []op.UsageRecord) error {
			pages = append(pages, slices.Clone(recs))
			return nil
		}
		if mod != nil {
			mod(o)
		}
		return o, runAs(ctx, o, meta.Caps{"usage": meta.CapRead})
	}
	trim := func(o *op.TrimUsage) error { return runAs(ctx, o, meta.Caps{"usage": meta.CapWrite}) }
	left := func() []string {
		GinkgoHelper()
		recs, _, err := store.ReadUsage(ctx, "", "", 0, math.MaxUint64, 1000, &op.UsageIter{})
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for _, r := range recs {
			out = append(out, r.User+"/"+r.Bucket)
		}
		return out
	}

	Describe("ShowUsage", func() {
		It("hands the records to its sink in page order and sums each user's summary", func() {
			o, err := show(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(pages).To(HaveLen(1), "one page took the whole log")
			Expect(pages[0]).To(HaveLen(3))
			Expect(pages[0][0]).To(And(HaveField("User", "alice"), HaveField("Bucket", "other"), HaveField("Epoch", h1)))
			Expect(pages[0][1]).To(And(HaveField("User", "alice"), HaveField("Bucket", "plain"), HaveField("Epoch", h1),
				HaveField("Total", op.UsageData{BytesReceived: 30, Ops: 3, SuccessfulOps: 3})), "the first hour's epoch, both hours' sums")
			Expect(pages[0][2]).To(And(HaveField("User", "bob"), HaveField("Bucket", "b")))
			Expect(o.Summary).To(Equal([]op.UsageSummary{
				{
					User: "alice",
					Categories: map[string]op.UsageData{
						"put_obj": {BytesReceived: 40, Ops: 4, SuccessfulOps: 4},
						"get_obj": {BytesReceived: 20, Ops: 2, SuccessfulOps: 2},
					},
					Total: op.UsageData{BytesReceived: 60, Ops: 6, SuccessfulOps: 6},
				},
				{
					User:       "bob",
					Categories: map[string]op.UsageData{"get_obj": {BytesReceived: 40, Ops: 4, SuccessfulOps: 4}},
					Total:      op.UsageData{BytesReceived: 40, Ops: 4, SuccessfulOps: 4},
				},
			}))
		})

		It("filters the summary's categories, total and s3select by the categories asked for", func() {
			store.AddUsage(op.UsageRecord{
				Owner: "carol", Bucket: "c", Epoch: h1, S3Select: op.S3SelectUsage{BytesProcessed: 7},
				Categories: map[string]op.UsageData{"get_obj": {Ops: 1}},
			})
			o, err := show(func(o *op.ShowUsage) { o.Categories = map[string]bool{"get_obj": true} })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Summary[0]).To(Equal(op.UsageSummary{
				User:       "alice",
				Categories: map[string]op.UsageData{"get_obj": {BytesReceived: 20, Ops: 2, SuccessfulOps: 2}},
				Total:      op.UsageData{BytesReceived: 20, Ops: 2, SuccessfulOps: 2},
			}))
			Expect(o.Summary[2].S3Select).To(BeZero(), "s3select is a category the filter leaves out")
			Expect(pages[0][1].Categories).To(HaveLen(2), "a record keeps its categories for the dump to filter")
			o, err = show(func(o *op.ShowUsage) { o.Categories = map[string]bool{"s3select": true} })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Summary[2]).To(Equal(op.UsageSummary{User: "carol", S3Select: op.S3SelectUsage{BytesProcessed: 7}}))
		})

		It("hands over no page when the entries are not shown", func() {
			o, err := show(func(o *op.ShowUsage) { o.ShowEntries = false })
			Expect(err).NotTo(HaveOccurred())
			Expect(pages).To(BeEmpty())
			Expect(o.Summary).To(HaveLen(2))
		})

		It("reads a user's usage, or a bucket's under its owner", func() {
			_, err := show(func(o *op.ShowUsage) { o.UID = "bob" })
			Expect(err).NotTo(HaveOccurred())
			Expect(pages[0]).To(ConsistOf(HaveField("User", "bob")))
			for _, uid := range []string{"", "alice", "$$alice"} {
				_, err = show(func(o *op.ShowUsage) { o.UID = uid; o.Bucket = "plain" })
				Expect(err).NotTo(HaveOccurred(), uid)
				Expect(pages).To(HaveLen(1), uid)
				Expect(pages[0]).To(ConsistOf(And(HaveField("User", "alice"), HaveField("Bucket", "plain"))), uid)
			}
		})

		It("refuses a user who does not own the bucket, reading nothing", func() {
			reads := store.Site.Record(cephtap.Calls("user_usage_log_read"))
			for _, uid := range []string{"bob", "t$alice", "t$"} {
				_, err := show(func(o *op.ShowUsage) { o.UID = uid; o.Bucket = "plain" })
				Expect(err).To(MatchError(op.ErrInvalidArgument), uid)
			}
			_, err := show(func(o *op.ShowUsage) { o.UID = "bob"; o.Bucket = "acctb" })
			Expect(err).To(MatchError(op.ErrInvalidArgument), "an account owns it")
			Expect(reads.Ops()).To(BeEmpty())
		})

		It("reads the epochs in [start, end)", func() {
			o, err := show(func(o *op.ShowUsage) { o.Start = h2 })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Summary).To(HaveLen(2))
			Expect(o.Summary[0].Total.Ops).To(Equal(uint64(2)))
			o, err = show(func(o *op.ShowUsage) { o.End = h2 })
			Expect(err).NotTo(HaveOccurred())
			Expect(o.Summary).To(ConsistOf(HaveField("User", "alice")))
		})

		It("answers NoSuchKey for a bucket that does not exist, as load_bucket's ENOENT", func() {
			_, err := show(func(o *op.ShowUsage) { o.Bucket = "missing" })
			Expect(err).To(MatchError(op.ErrNoSuchKey))
		})

		It("answers UnknownError, ENOTSUP, for an account's bucket", func() {
			_, err := show(func(o *op.ShowUsage) { o.Bucket = "acctb" })
			Expect(op.AsError(err)).To(And(HaveField("Code", "UnknownError"), HaveField("Status", 500), HaveField("Errno", int(syscall.ENOTSUP))))
		})

		// The specs of a log longer than a page: its shards give 1000 records a
		// read, a page's worth (usageShowPage).
		const h3 = h2 + 3600
		var seen []string
		// fill stores n records of alice's in the hour h3, one a bucket, the
		// i-th with i+1 requests, and one of bob's.
		fill := func(n int) {
			GinkgoHelper()
			entry := func(user, bucket string, ops uint64) rgwcls.UsageLogEntry {
				d := rgwcls.UsageData{Ops: ops, SuccessfulOps: ops}
				return rgwcls.UsageLogEntry{Owner: user, Bucket: bucket, Epoch: h3, TotalUsage: d, UsageMap: map[string]rgwcls.UsageData{"put_obj": d}}
			}
			add := func(user string, es []rgwcls.UsageLogEntry) {
				GinkgoHelper()
				pool, ns, oid := store.UsageShard(user)
				store.Site.Apply(pool, ns, oid, func(w *radosclient.WriteOp, r denc.Release) {
					rgwcls.UsageLogAdd(w, rgwcls.UsageLogInfo{Entries: es}, r)
				})
			}
			es := make([]rgwcls.UsageLogEntry, n)
			for i := range es {
				es[i] = entry("alice", fmt.Sprintf("b%05d", i), uint64(i+1))
			}
			for part := range slices.Chunk(es, 1000) {
				add("alice", part)
			}
			add("bob", []rgwcls.UsageLogEntry{entry("bob", "b", 1)})
		}
		// long shows the hour h3, and leaves in seen the order in which the
		// log was read and pages reached the sink, the reads between two
		// pages as one.
		long := func(c context.Context, sink func([]op.UsageRecord) error) (*op.ShowUsage, error) {
			seen = nil
			p := store.ZoneParams().UsageLogPool
			stop := store.Site.Before(func(context.Context, cephtap.Op) { seen = append(seen, "read") }, cephtap.Reads, cephtap.In(store.Site.Place(p.Name, p.NS)))
			defer stop()
			o := &op.ShowUsage{Start: h3, End: math.MaxUint64, ShowEntries: true, ShowSummary: true}
			o.Page = func(recs []op.UsageRecord) error {
				seen = append(seen, "page")
				return sink(recs)
			}
			err := runAs(c, o, meta.Caps{"usage": meta.CapRead})
			seen = slices.Compact(seen)
			return o, err
		}
		collect := func(recs []op.UsageRecord) error {
			pages = append(pages, slices.Clone(recs))
			return nil
		}

		It("hands over each page of a listing of several, and merges the summary across them", func() {
			fill(1500)
			o, err := long(ctx, collect)
			Expect(err).NotTo(HaveOccurred())
			Expect(pages).To(HaveLen(2))
			Expect(pages[0]).To(HaveLen(1000))
			Expect(pages[1]).To(HaveLen(501))
			Expect(pages).To(HaveEach(ContainElement(HaveField("User", "alice"))), "a user comes back on the later page")
			var buckets []string
			for _, p := range pages {
				for _, rec := range p {
					if rec.User == "alice" {
						buckets = append(buckets, rec.Bucket)
					}
				}
			}
			Expect(buckets).To(HaveLen(1500))
			Expect(slices.IsSorted(buckets)).To(BeTrue(), "the second page goes on where the first ended")
			Expect(slices.Compact(buckets)).To(HaveLen(1500), "no record twice")
			Expect(o.Summary).To(HaveExactElements(
				And(HaveField("User", "alice"), HaveField("Total.Ops", uint64(1500*1501/2))),
				And(HaveField("User", "bob"), HaveField("Total.Ops", uint64(1))),
			), "the summary merges both pages")
		})

		It("hands a page over before it reads the next, keeping none of it", func() {
			fill(2500)
			_, err := long(ctx, collect)
			Expect(err).NotTo(HaveOccurred())
			Expect(seen).To(Equal([]string{"read", "page", "read", "page", "read", "page"}))
			Expect(pages).To(HaveExactElements(HaveLen(1000), HaveLen(1000), HaveLen(501)))
		})

		It("stops the listing when its sink fails", func() {
			fill(1500)
			gone := errors.New("the client is gone")
			_, err := long(ctx, func([]op.UsageRecord) error { return gone })
			Expect(err).To(MatchError(gone))
			Expect(seen).To(Equal([]string{"read", "page"}), "the first page's failure ended the listing")
		})

		It("holds one page of a listing of many, whatever the page count", func(sctx SpecContext) {
			fill(9998)
			var handed, widest int
			var sum uint64
			// The sink sums the requests as the page arrives and keeps no
			// record.
			o, err := long(sctx, func(recs []op.UsageRecord) error {
				handed++
				widest = max(widest, len(recs))
				for i := range recs {
					sum += recs[i].Total.Ops
				}
				return nil
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(sum).To(Equal(uint64(9998*9999/2+1)), "every page's own record reached the sink")
			Expect(handed).To(Equal(10), "one hand-over per page")
			Expect(widest).To(Equal(1000), "no hand-over carried more than the page read")
			Expect(o.Summary).To(HaveLen(2), "the summary is all the op keeps, one entry a user whatever the page count")
		}, SpecTimeout(60*time.Second))

		It("stops paging when its context ends", func(sctx SpecContext) {
			fill(1500)
			c, cancel := context.WithCancel(sctx)
			defer cancel()
			_, err := long(c, func([]op.UsageRecord) error {
				cancel()
				return nil
			})
			Expect(err).To(MatchError(context.Canceled))
			Expect(seen).To(Equal([]string{"read", "page"}))
		}, SpecTimeout(10*time.Second))
		It("refuses a caller without usage=read before reading", func() {
			asked := store.Site.Record()
			for _, caps := range []meta.Caps{nil, {"usage": meta.CapWrite}, {"users": meta.CapAll, "buckets": meta.CapAll}} {
				Expect(runAs(ctx, &op.ShowUsage{End: math.MaxUint64}, caps)).To(MatchError(op.ErrAccessDenied), "caps %v", caps)
			}
			Expect(asked.Ops()).To(BeEmpty())
		})
	})

	Describe("TrimUsage", func() {
		It("refuses to trim everything without remove-all", func() {
			Expect(trim(&op.TrimUsage{End: math.MaxUint64})).To(MatchError(op.ErrInvalidArgument))
			Expect(trim(&op.TrimUsage{UID: "t$", End: math.MaxUint64})).To(MatchError(op.ErrInvalidArgument), "a uid without an id is no user")
			Expect(left()).To(Equal([]string{"alice/other", "alice/plain", "bob/b"}))
		})

		It("trims everything with remove-all", func() {
			Expect(trim(&op.TrimUsage{End: math.MaxUint64, RemoveAll: true})).To(Succeed())
			Expect(left()).To(BeEmpty())
		})

		It("trims a range of every user's usage with remove-all alone", func() {
			for _, o := range []op.TrimUsage{{Start: h2, End: math.MaxUint64}, {End: h2}, {UID: "t$", Start: h2, End: math.MaxUint64}} {
				Expect(trim(&o)).To(MatchError(op.ErrInvalidArgument))
			}
			Expect(left()).To(Equal([]string{"alice/other", "alice/plain", "bob/b"}))
			Expect(trim(&op.TrimUsage{Start: h2, End: math.MaxUint64, RemoveAll: true})).To(Succeed())
			Expect(left()).To(Equal([]string{"alice/other", "alice/plain"}))
		})

		It("trims only the user named", func() {
			Expect(trim(&op.TrimUsage{UID: "alice", End: math.MaxUint64})).To(Succeed())
			Expect(left()).To(Equal([]string{"bob/b"}))
		})

		It("trims only the bucket named, under its owner, and refuses another user", func() {
			for _, bucket := range []string{"plain", "acctb"} {
				Expect(trim(&op.TrimUsage{UID: "bob", Bucket: bucket, End: math.MaxUint64, RemoveAll: true})).To(MatchError(op.ErrInvalidArgument), bucket)
			}
			Expect(left()).To(Equal([]string{"alice/other", "alice/plain", "bob/b"}))
			for _, uid := range []string{"alice", ""} {
				put("alice", "plain", h1, "put_obj", 1)
				Expect(trim(&op.TrimUsage{UID: uid, Bucket: "plain", End: math.MaxUint64})).To(Succeed(), uid)
				Expect(left()).To(Equal([]string{"alice/other", "bob/b"}), uid)
			}
		})

		It("trims the usage of the bucket's owner, not of the one a stale cache names", func() {
			// plain was bob's when this gateway read it.
			alice := meta.UserOwner(meta.UserID{ID: "alice"})
			editBucket(ctx, store, func(rec *op.BucketRecord) { rec.Info.Owner = meta.UserOwner(meta.UserID{ID: "bob"}) })
			env.Buckets = staleGateway(ctx, store, "plain", func(rec *op.BucketRecord) { rec.Info.Owner = alice })
			put("bob", "plain", h1, "put_obj", 1)
			Expect(trim(&op.TrimUsage{UID: "bob", Bucket: "plain", End: math.MaxUint64})).To(MatchError(op.ErrInvalidArgument))
			Expect(left()).To(ContainElements("alice/plain", "bob/plain"))
			Expect(trim(&op.TrimUsage{UID: "alice", Bucket: "plain", End: math.MaxUint64})).To(Succeed())
			Expect(left()).To(Equal([]string{"alice/other", "bob/b", "bob/plain"}))
			put("alice", "plain", h1, "put_obj", 1)
			Expect(trim(&op.TrimUsage{Bucket: "plain", End: math.MaxUint64})).To(Succeed())
			Expect(left()).To(Equal([]string{"alice/other", "bob/b", "bob/plain"}))
		})

		It("answers NoSuchKey for a missing bucket and UnknownError for an account's, trimming nothing", func() {
			Expect(trim(&op.TrimUsage{Bucket: "missing", End: math.MaxUint64})).To(MatchError(op.ErrNoSuchKey))
			err := trim(&op.TrimUsage{Bucket: "acctb", End: math.MaxUint64})
			Expect(op.AsError(err)).To(And(HaveField("Code", "UnknownError"), HaveField("Errno", int(syscall.ENOTSUP))))
			Expect(left()).To(Equal([]string{"alice/other", "alice/plain", "bob/b"}))
		})
	})
})
