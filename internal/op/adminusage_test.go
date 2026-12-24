package op_test

import (
	"context"
	"errors"
	"math"
	"slices"
	"strconv"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/memstore"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/op/opfakes"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("admin usage ops", func() {
	const (
		h1   = uint64(1790596800)
		h2   = h1 + 3600
		acct = "RGW00000000000000001"
	)
	var (
		ctx   context.Context
		store *memstore.Store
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
		if storeless.Current() {
			store, env = nil, &op.Env{Metrics: op.NopMetrics{}}
			return
		}
		pools := meta.NewZonePlacementInfo()
		store = memstore.New(memstore.Config{Params: meta.ZoneParams{
			Name: "z1", PlacementPools: map[string]meta.ZonePlacementInfo{"default-placement": pools},
		}})
		for _, b := range []struct {
			name  string
			owner meta.Owner
		}{
			{"plain", meta.UserOwner(meta.UserID{ID: "alice"})},
			{"acctb", meta.AccountOwner(acct)},
		} {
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
			fake := new(opfakes.FakeUsageReader)
			env.UsageReader = fake
			for _, uid := range []string{"bob", "t$alice", "t$"} {
				_, err := show(func(o *op.ShowUsage) { o.UID = uid; o.Bucket = "plain" })
				Expect(err).To(MatchError(op.ErrInvalidArgument), uid)
			}
			_, err := show(func(o *op.ShowUsage) { o.UID = "bob"; o.Bucket = "acctb" })
			Expect(err).To(MatchError(op.ErrInvalidArgument), "an account owns it")
			Expect(fake.ReadUsageCallCount()).To(BeZero())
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

		It("hands over each page of a listing of several, and merges the summary across them", func() {
			fake := new(opfakes.FakeUsageReader)
			fake.ReadUsageReturnsOnCall(0, []op.UsageRecord{
				{User: "alice", Bucket: "a", Total: op.UsageData{Ops: 1}, Categories: map[string]op.UsageData{"put_obj": {Ops: 1}}},
				{User: "bob", Bucket: "b"},
			}, true, nil)
			fake.ReadUsageReturnsOnCall(1, []op.UsageRecord{
				{User: "alice", Bucket: "c", Total: op.UsageData{Ops: 2}, Categories: map[string]op.UsageData{"put_obj": {Ops: 2}}},
			}, false, nil)
			env.UsageReader = fake
			o, err := show(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(pages).To(HaveLen(2))
			Expect(pages[0]).To(HaveLen(2))
			Expect([]string{pages[0][0].Bucket, pages[0][1].Bucket, pages[1][0].Bucket}).To(Equal([]string{"a", "b", "c"}))
			Expect(pages[1][0].User).To(Equal("alice"), "a user comes back on the later page")
			Expect(o.Summary[0].Total.Ops).To(Equal(uint64(3)), "the summary merges both pages")
			_, user, bucket, start, end, maxRecs, it := fake.ReadUsageArgsForCall(1)
			Expect([]any{user, bucket, start, end, maxRecs}).To(Equal([]any{"", "", uint64(0), uint64(math.MaxUint64), uint32(1000)}))
			Expect(it).NotTo(BeNil())
		})

		It("hands a page over before it reads the next, keeping none of it", func() {
			fake := new(opfakes.FakeUsageReader)
			// A store that reuses the page it handed out: on its next read it
			// overwrites the last page's records, so a page the op still held
			// would reach the sink scribbled over.
			var last []op.UsageRecord
			page := func(user, bucket string) []op.UsageRecord {
				for i := range last {
					last[i] = op.UsageRecord{User: "scribbled", Bucket: "scribbled"}
				}
				last = []op.UsageRecord{{User: user, Bucket: bucket}}
				return last
			}
			calls := 0
			fake.ReadUsageCalls(func(context.Context, string, string, uint64, uint64, uint32, *op.UsageIter) ([]op.UsageRecord, bool, error) {
				calls++
				return page("u"+strconv.Itoa(calls), "b"+strconv.Itoa(calls)), calls < 3, nil
			})
			env.UsageReader = fake
			_, err := show(nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(pages).To(Equal([][]op.UsageRecord{
				{{User: "u1", Bucket: "b1"}},
				{{User: "u2", Bucket: "b2"}},
				{{User: "u3", Bucket: "b3"}},
			}))
		})

		It("stops the listing when its sink fails", func() {
			// The store reports a bounded number of pages, so the loop ends
			// whatever the op does with the page: a store that reported
			// truncated for ever would leave this spec's end resting on the
			// sink's error, and any change that moved the hand-over out of
			// the loop would run the spec until the host ran out of memory.
			fake := new(opfakes.FakeUsageReader)
			fake.ReadUsageReturnsOnCall(0, []op.UsageRecord{{User: "alice", Bucket: "a"}}, true, nil)
			fake.ReadUsageReturnsOnCall(1, []op.UsageRecord{{User: "alice", Bucket: "b"}}, false, nil)
			env.UsageReader = fake
			gone := errors.New("the client is gone")
			o := &op.ShowUsage{End: math.MaxUint64, ShowEntries: true, ShowSummary: true}
			o.Page = func([]op.UsageRecord) error { return gone }
			Expect(runAs(ctx, o, meta.Caps{"usage": meta.CapRead})).To(MatchError(gone))
			Expect(fake.ReadUsageCallCount()).To(Equal(1), "the first page's failure ended the listing")
		})

		It("holds one page of a listing of many, whatever the page count", func(sctx SpecContext) {
			// The store hands out one record at a time from one backing array
			// and overwrites it on the next read, so a record the op still
			// held arrives at the sink scribbled over. The page count is
			// bounded, so an op that kept the pages fails the sum rather than
			// paging without end.
			var handed, widest int
			listing := func(pages int) (sum int, o *op.ShowUsage) {
				handed, widest = 0, 0
				fake := new(opfakes.FakeUsageReader)
				rec := make([]op.UsageRecord, 1)
				n := 0
				fake.ReadUsageCalls(func(context.Context, string, string, uint64, uint64, uint32, *op.UsageIter) ([]op.UsageRecord, bool, error) {
					rec[0] = op.UsageRecord{User: "alice", Owner: "alice", Bucket: "b", Epoch: uint64(n)}
					n++
					return rec, n < pages, nil
				})
				env.UsageReader = fake
				o = &op.ShowUsage{End: math.MaxUint64, ShowEntries: true, ShowSummary: true}
				// The sink sums the epochs as the page arrives and keeps no
				// record, so the spec's own memory does not grow either.
				o.Page = func(recs []op.UsageRecord) error {
					handed++
					widest = max(widest, len(recs))
					for i := range recs {
						sum += int(recs[i].Epoch)
					}
					return nil
				}
				Expect(runAs(sctx, o, meta.Caps{"usage": meta.CapRead})).To(Succeed())
				Expect(fake.ReadUsageCallCount()).To(Equal(pages))
				return sum, o
			}
			for _, pages := range []int{10, 20000} {
				sum, o := listing(pages)
				Expect(sum).To(Equal(pages*(pages-1)/2), "every page's own record reached the sink, with %d pages", pages)
				Expect(handed).To(Equal(pages), "one hand-over per page, with %d pages", pages)
				Expect(widest).To(Equal(1), "no hand-over carried more than the page read, with %d pages", pages)
				Expect(o.Summary).To(HaveLen(1), "the summary is all the op keeps, one entry whatever the page count")
			}
		}, SpecTimeout(60*time.Second))

		It("stops paging when its context ends", func(sctx SpecContext) {
			fake := new(opfakes.FakeUsageReader)
			env.UsageReader = fake
			c, cancel := context.WithCancel(sctx)
			fake.ReadUsageCalls(func(context.Context, string, string, uint64, uint64, uint32, *op.UsageIter) ([]op.UsageRecord, bool, error) {
				cancel()
				return nil, true, nil
			})
			o := &op.ShowUsage{End: math.MaxUint64, ShowEntries: true, ShowSummary: true}
			Expect(runAs(c, o, meta.Caps{"usage": meta.CapRead})).To(MatchError(context.Canceled))
		}, SpecTimeout(10*time.Second))

		It("refuses a caller without usage=read before reading", storeless.Spec, func() {
			fake := new(opfakes.FakeUsageReader)
			env.UsageReader = fake
			for _, caps := range []meta.Caps{nil, {"usage": meta.CapWrite}, {"users": meta.CapAll, "buckets": meta.CapAll}} {
				Expect(runAs(ctx, &op.ShowUsage{End: math.MaxUint64}, caps)).To(MatchError(op.ErrAccessDenied), "caps %v", caps)
			}
			Expect(fake.ReadUsageCallCount()).To(BeZero())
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
			rec, err := store.GetBucket(ctx, "", "plain")
			Expect(err).NotTo(HaveOccurred())
			stale := staleBucket{store, *rec}
			stale.stale.Info.Owner = meta.UserOwner(meta.UserID{ID: "bob"})
			env.Buckets = stale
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

		It("refuses a caller without usage=write before trimming", storeless.Spec, func() {
			for _, caps := range []meta.Caps{nil, {"usage": meta.CapRead}, {"users": meta.CapAll, "buckets": meta.CapAll, "metadata": meta.CapAll}} {
				Expect(runAs(ctx, &op.TrimUsage{End: math.MaxUint64, RemoveAll: true}, caps)).To(MatchError(op.ErrAccessDenied), "caps %v", caps)
			}
		})
	})
})
