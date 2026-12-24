package driver_test

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// racerKey marks the context of the write a spec runs beside a clear.
type racerKey struct{}

// The clear of a key's OLH removes the OLH head and then, in another op, the
// index's OLH entry with the key's version marker. A write that prepared its
// index entry behind that marker and lands its head between the two is a plain
// one, whose entry only the marker names.
var _ = Describe("a null write beside the clear of its key's OLH", func() {
	var (
		c      *fakerados.Cluster
		ac     *aroundCluster
		s      *driver.Store
		rec    *op.BucketRecord
		shard  string
		olhOID string
		attrs  map[string][]byte

		null, plain meta.ObjKey
		nullKey     string
	)
	BeforeEach(func() {
		null, plain = meta.ObjKey{Name: "k", Instance: meta.NullInstance}, meta.ObjKey{Name: "k"}
		nullKey = rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)
	})
	open := func(ctx context.Context, r denc.Release) {
		GinkgoHelper()
		var clock atomic.Int64
		clock.Store(time.Date(2026, 12, 23, 12, 0, 0, 0, time.UTC).UnixNano())
		now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
		c = newPutCluster()
		c.SetClock(now)
		ac = &aroundCluster{Cluster: c}
		var err error
		s, err = driver.Open(ctx, ac, conf(nil), driver.Options{Release: &r})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(s.Close()).To(Succeed()) })
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
		rec = testBucket(putBucketID, 11)
		rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
		olhOID = olhHeadOID(plain)
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	}
	put := func(ctx context.Context, key meta.ObjKey, body string) error {
		_, err := s.PutObject(ctx, rec, key, strings.NewReader(body), op.PutParams{Attrs: attrs, Size: int64(len(body)), Tag: "tag-" + body})
		return err
	}
	remove := func(ctx context.Context) error {
		_, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{})
		return err
	}
	omap := func() map[string][]byte { return c.Object(rookIndexPool, "", shard).Omap }
	listed := func(ctx context.Context, versions bool) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{Prefix: "k", ListVersions: versions, MaxKeys: 1000})
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for _, e := range res.Entries {
			out = append(out, cmp.Or(e.Key.Instance, meta.NullInstance))
		}
		return out
	}
	// ofKey are the omap keys the shard holds for the key.
	ofKey := func() []string {
		return slices.DeleteFunc(slices.Sorted(maps.Keys(omap())), func(k string) bool { return strings.Contains(k, "src") })
	}
	counted := func() uint64 {
		n := uint64(0)
		gen := rec.Info.Layout.Current
		for i := range max(gen.Layout.Normal.NumShards, 1) {
			n += c.Header(rookIndexPool, "", rec.Info.IndexShardOID(gen, i)).Stats[rgwcls.CategoryMain].NumEntries
		}
		return n
	}
	// expectPlain is the key as a write on a bucket never versioned leaves it.
	expectPlain := func(ctx context.Context, want string) {
		GinkgoHelper()
		settle(s)
		Expect(ofKey()).To(Equal([]string{"k"}), "the plain entry alone")
		e, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect([]any{e.Flags, e.VersionedEpoch, e.Exists, len(e.PendingMap)}).To(Equal([]any{uint16(0), uint64(0), true, 0}))
		Expect(listed(ctx, false)).To(Equal([]string{"null"}), "ListObjects")
		Expect(listed(ctx, true)).To(Equal([]string{"null"}), "ListObjectVersions")
		st, err := s.StatObject(ctx, rec, plain)
		Expect(err).NotTo(HaveOccurred())
		var b bytes.Buffer
		Expect(s.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &b)).To(Succeed())
		Expect(b.String()).To(Equal(want))
	}
	expectNothing := func(ctx context.Context) {
		GinkgoHelper()
		settle(s)
		Expect(ofKey()).To(BeEmpty())
		Expect(c.Object(testDataPool, "", olhOID)).To(BeNil())
		Expect(listed(ctx, true)).To(BeEmpty())
	}

	// The key before, and the request whose replay clears its OLH.
	type history struct {
		seed  func(ctx context.Context)
		clear func(ctx context.Context) error
	}
	onlyNull := func(ctx context.Context) {
		GinkgoHelper()
		rec.Info.Flags = meta.BucketVersioned
		Expect(put(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "one")).To(Succeed())
		settle(s)
		rec.Info.Flags |= meta.BucketVersionsSuspended
		Expect(put(ctx, plain, "old")).To(Succeed())
		_, err := s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: "v1"}, op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		_, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue(), "the null version is the OLH's only one")
	}
	histories := func() map[string]history {
		return map[string]history{
			"a delete of a plain object": {
				seed:  func(ctx context.Context) { Expect(put(ctx, plain, "old")).To(Succeed()); settle(s) },
				clear: remove,
			},
			"a delete of the key's only version": {seed: onlyNull, clear: remove},
			"a GET replaying a delete that stopped": {
				seed: func(ctx context.Context) {
					onlyNull(ctx)
					Expect(s.UnlinkObjInstanceForTest(ctx, rec, plain, driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())
					settle(s)
				},
				clear: func(ctx context.Context) error {
					_, err := existing(s.StatObject(ctx, rec, plain)) // the write's data, or none before it
					if errors.Is(err, op.ErrNoSuchKey) {
						return nil
					}
					return err
				},
			},
		}
	}
	// writes are the requests that store "new", each prepared for by its first
	// call.
	writes := func() map[string]func(ctx context.Context) func(ctx context.Context) error {
		return map[string]func(ctx context.Context) func(ctx context.Context) error{
			"PutObject": func(context.Context) func(context.Context) error {
				return func(ctx context.Context) error { return put(ctx, plain, "new") }
			},
			"CopyObject": func(ctx context.Context) func(context.Context) error {
				GinkgoHelper()
				src := meta.ObjKey{Name: "src"}
				Expect(put(ctx, src, "new")).To(Succeed())
				settle(s)
				from, err := s.PrefetchObject(ctx, rec, src)
				Expect(err).NotTo(HaveOccurred())
				return func(ctx context.Context) error {
					_, err := s.CopyObject(ctx, from, rec, plain, op.CopyParams{Attrs: attrs, Tag: "tag-copy"})
					return err
				}
			},
			"CompleteMultipartUpload": func(ctx context.Context) func(context.Context) error {
				GinkgoHelper()
				up, err := s.CreateUpload(ctx, rec, plain, op.UploadParams{
					Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
				})
				Expect(err).NotTo(HaveOccurred())
				part, err := s.PutPart(ctx, up, 1, strings.NewReader("new"), op.PutParams{Attrs: attrs, Size: 3})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				return func(ctx context.Context) error {
					_, err := s.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
					return err
				}
			},
		}
	}
	// race runs write from its prepare, with the entry prepared before h's
	// request begins, to its answer while h's bucket_clear_olh is held, then runs
	// held, if any, and lets the clear go. It answers the request's error.
	race := func(ctx context.Context, h history, write func(context.Context) error, held func()) error {
		GinkgoHelper()
		prepared, clearing, wrote := make(chan struct{}), make(chan struct{}), make(chan error, 1)
		reached := sync.OnceFunc(func() { close(clearing) })
		DeferCleanup(reached)
		var once, first atomic.Bool
		ac.setWriteCtx(func(ctx context.Context, o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			racer := ctx.Value(racerKey{}) != nil
			switch {
			case racer && callsMethod(o.Steps(), "bucket_prepare_op") && once.CompareAndSwap(false, true):
				v, err := send()
				close(prepared)
				<-clearing
				return v, err
			case !racer && callsMethod(o.Steps(), "bucket_clear_olh") && first.CompareAndSwap(false, true):
				reached()
				err := <-wrote
				wrote <- err
				if held != nil {
					held()
				}
			}
			return send()
		})
		go func() {
			defer GinkgoRecover()
			wrote <- write(context.WithValue(ctx, racerKey{}, true))
		}()
		Eventually(ctx, prepared).Should(BeClosed())
		err := h.clear(ctx)
		reached()
		Expect(first.Load()).To(BeTrue(), "the request clears the OLH")
		Expect(<-wrote).To(Succeed(), "the write")
		ac.setWriteCtx(nil)
		return err
	}

	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, name := range slices.Sorted(maps.Keys(histories())) {
			for _, kind := range slices.Sorted(maps.Keys(writes())) {
				It("lists a "+kind+" that lands before the clear by "+name+", on "+r.String(), func(ctx SpecContext) {
					open(ctx, r)
					h := histories()[name]
					h.seed(ctx)
					run := writes()[kind](ctx)
					Expect(race(ctx, h, run, nil)).To(Succeed())
					expectPlain(ctx, "new")
					Expect(counted()).To(Equal(uint64(1 + strings.Count(kind, "Copy"))))

					Expect(remove(ctx)).To(Succeed())
					expectNothing(ctx)
				}, SpecTimeout(time.Minute))
			}
		}

		for _, tag := range []string{"", md5hex("new")} {
			It(fmt.Sprintf("lets a delete with If-Match %q begun once the write answered take it, and clears nothing of the delete's, on %s", tag, r), func(ctx SpecContext) {
				open(ctx, r)
				h := histories()["a GET replaying a delete that stopped"]
				h.seed(ctx)
				Expect(race(ctx, h, func(ctx context.Context) error { return put(ctx, plain, "new") }, func() {
					Expect(s.DeleteObject(context.WithValue(ctx, racerKey{}, true), rec, null, op.DeleteParams{IfMatch: tag})).Error().NotTo(HaveOccurred())
				})).To(Succeed())
				expectNothing(ctx)
			}, SpecTimeout(time.Minute))
		}

		// The entry is read in up to three reads: the plain key's, then the two
		// behind the marker it finds.
		It("finds the write for a delete whose reads the clear lands between, on "+r.String(), func(ctx SpecContext) {
			open(ctx, r)
			h := histories()["a GET replaying a delete that stopped"]
			h.seed(ctx)
			w := newRGWWriter(c, s, rec, r, "")
			var goOn, marked, cleared atomic.Bool
			letClear, done := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(letClear) })
			DeferCleanup(release)
			holding := make(chan struct{})
			ac.setWriteCtx(func(_ context.Context, o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if callsMethod(o.Steps(), "bucket_clear_olh") && goOn.CompareAndSwap(false, true) {
					w.Prepare(ctx)
					w.HeadWrite(ctx)
					w.Complete(ctx)
					close(holding)
					<-letClear
				}
				return send()
			})
			go func() {
				defer GinkgoRecover()
				defer close(done)
				Expect(h.clear(ctx)).To(Succeed())
			}()
			Eventually(ctx, holding).Should(BeClosed())
			ac.setBeforeRead(func(o *radosclient.ReadOp) {
				if !callsMethod(o.Steps(), "bi_get") || cleared.Load() {
					return
				}
				if marked.CompareAndSwap(false, true) {
					return // the plain key's, the marker still there
				}
				if cleared.CompareAndSwap(false, true) {
					release()
					<-done
				}
			})
			Expect(remove(ctx)).To(Succeed())
			Expect(cleared.Load()).To(BeTrue())
			expectNothing(ctx)
		}, SpecTimeout(time.Minute))

		// The second GET reads the OLH head before the first removes it, and the
		// log after: the removal the first carried out is still there until its
		// clear.
		for _, flags := range []uint32{meta.BucketVersioned | meta.BucketVersionsSuspended, 0} {
			It(fmt.Sprintf("keeps a write to a bucket with flags %d from a second replay of the removal its key's OLH head went with, on %s", flags, r), func(ctx SpecContext) {
				open(ctx, r)
				h := histories()["a GET replaying a delete that stopped"]
				h.seed(ctx)
				rec.Info.Flags = flags
				prepared, letWrite, read, readLog, clearing, letClear := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				wrote, second, first := make(chan error, 1), make(chan error, 1), make(chan error, 1)
				land, goOn, release := sync.OnceFunc(func() { close(letWrite) }), sync.OnceFunc(func() { close(readLog) }), sync.OnceFunc(func() { close(letClear) })
				DeferCleanup(land)
				DeferCleanup(goOn)
				DeferCleanup(release)
				var held, cleared, begun atomic.Bool
				ac.setBeforeRead(func(o *radosclient.ReadOp) {
					if callsMethod(o.Steps(), "bucket_read_olh_log") && held.CompareAndSwap(false, true) {
						close(read)
						<-readLog
					}
				})
				ac.setWriteCtx(func(ctx context.Context, o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					switch {
					case ctx.Value(racerKey{}) != nil && callsMethod(o.Steps(), "bucket_prepare_op") && begun.CompareAndSwap(false, true):
						v, err := send()
						close(prepared)
						<-letWrite
						return v, err
					case callsMethod(o.Steps(), "bucket_clear_olh") && cleared.CompareAndSwap(false, true):
						close(clearing)
						<-letClear
					}
					return send()
				})
				go func() { wrote <- put(context.WithValue(ctx, racerKey{}, true), plain, "new") }()
				Eventually(ctx, prepared).Should(BeClosed())
				go func() { second <- h.clear(ctx) }()
				Eventually(ctx, read).Should(BeClosed())
				go func() { first <- h.clear(ctx) }()
				Eventually(ctx, clearing).Should(BeClosed())

				land()
				Expect(<-wrote).To(Succeed())
				goOn()
				Expect(<-second).To(Succeed())
				release()
				Expect(<-first).To(Succeed())
				expectPlain(ctx, "new")
			}, SpecTimeout(time.Minute))
		}

		// The first replay has taken the data and not yet completed its removal
		// when the second ends the log and clears the OLH.
		for _, written := range []bool{false, true} {
			It(fmt.Sprintf("leaves no removal pending that another replay's clear lands before the completion of, with a write after %t, on %s", written, r), func(ctx SpecContext) {
				open(ctx, r)
				h := histories()["a GET replaying a delete that stopped"]
				h.seed(ctx)
				taken, complete, first := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				goOn := sync.OnceFunc(func() { close(complete) })
				DeferCleanup(goOn)
				var held atomic.Bool
				ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_complete_op") && held.CompareAndSwap(false, true) {
						close(taken)
						<-complete
					}
					return send()
				})
				go func() { first <- h.clear(ctx) }()
				Eventually(ctx, taken).Should(BeClosed())
				Expect(h.clear(ctx)).To(Succeed())
				_, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeFalse(), "the second replay cleared the OLH")
				if written {
					Expect(put(ctx, plain, "new")).To(Succeed())
				}
				goOn()
				Expect(<-first).To(Succeed())
				if written {
					expectPlain(ctx, "new")
				} else {
					expectNothing(ctx)
				}
			}, SpecTimeout(time.Minute))
		}

		// The first replay's completion is refused, as the second changed the
		// entry, and reads it again: the plain key, a version marker, and then,
		// the clear having landed in between, a key that holds nothing.
		It("leaves no removal pending whose completion reads the entry while another replay's clear moves it, on "+r.String(), func(ctx SpecContext) {
			open(ctx, r)
			h := histories()["a GET replaying a delete that stopped"]
			h.seed(ctx)
			taken, complete, clearing, letClear := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
			first, second := make(chan error, 1), make(chan error, 1)
			goOn, release := sync.OnceFunc(func() { close(complete) }), sync.OnceFunc(func() { close(letClear) })
			DeferCleanup(goOn)
			DeferCleanup(release)
			var completes, clears, refused, marked, between atomic.Bool
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				switch {
				case callsMethod(o.Steps(), "bucket_complete_op") && completes.CompareAndSwap(false, true):
					close(taken)
					<-complete
					v, err := send()
					refused.Store(errors.Is(err, radosclient.ErrCanceled))
					return v, err
				case callsMethod(o.Steps(), "bucket_clear_olh") && clears.CompareAndSwap(false, true):
					close(clearing)
					<-letClear
				}
				return send()
			})
			ac.setBeforeRead(func(o *radosclient.ReadOp) {
				if !refused.Load() || !callsMethod(o.Steps(), "bi_get") || marked.CompareAndSwap(false, true) {
					return
				}
				if between.CompareAndSwap(false, true) {
					release()
					err := <-second
					second <- err
				}
			})
			go func() { first <- h.clear(ctx) }()
			Eventually(ctx, taken).Should(BeClosed())
			go func() { second <- h.clear(ctx) }()
			Eventually(ctx, clearing).Should(BeClosed())
			goOn()
			Expect(<-first).To(Succeed())
			Expect(between.Load()).To(BeTrue(), "the clear landed between the completion's reads")
			Expect(<-second).To(Succeed())
			expectNothing(ctx)
		}, SpecTimeout(time.Minute))

		// A GET's replay takes the data of a write that is about to link, and
		// completes that removal while the write waits for it. What is left behind
		// the marker is the op of a third write, not under way yet, whose entry
		// names no data. The write reads it once for its link, once for the version
		// it gives way to and once more before it links an entry that is gone, and
		// the replay's clear moves it under the last of these reads.
		for _, flags := range []uint32{meta.BucketVersioned | meta.BucketVersionsSuspended, 0} {
			for _, nth := range []int{1, 2, 3} {
				It(fmt.Sprintf("links no version over data a removal took when the clear moves the entry under the write's read %d, on a bucket with flags %d, on %s", nth, flags, r), func(ctx SpecContext) {
					open(ctx, r)
					h := histories()["a GET replaying a delete that stopped"]
					h.seed(ctx)
					rec.Info.Flags = flags
					third := s.NewIndexOpForTest(rec, plain, "third")
					Expect(third.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())

					taken, complete, moving, move, moved := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
					goOn, release := sync.OnceFunc(func() { close(complete) }), sync.OnceFunc(func() { close(move) })
					DeferCleanup(goOn)
					DeferCleanup(release)
					got := make(chan error, 1)
					var linking, completes, moves, waited atomic.Bool
					driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
						if ctx.Value(racerKey{}) != nil && !waited.Load() {
							goOn()
							Eventually(ctx, moving).Should(BeClosed())
							waited.Store(true)
						}
						return nil
					})
					ac.setWriteCtx(func(wctx context.Context, o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						writer := wctx.Value(racerKey{}) != nil
						sets := slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool { _, ok := st.(*radosclient.OmapSetStep); return ok })
						switch {
						case writer && callsMethod(o.Steps(), "bucket_link_olh") && linking.CompareAndSwap(false, true):
							go func() { got <- h.clear(ctx) }()
							Eventually(ctx, taken).Should(BeClosed())
						case !writer && linking.Load() && callsMethod(o.Steps(), "bucket_complete_op") && completes.CompareAndSwap(false, true):
							close(taken)
							<-complete
						case !writer && callsMethod(o.Steps(), "bucket_clear_olh") && sets && moves.CompareAndSwap(false, true):
							close(moving)
							<-move
							v, err := send()
							close(moved)
							return v, err
						}
						return send()
					})
					var reads atomic.Int64
					ac.setBeforeRead(func(o *radosclient.ReadOp) {
						if !waited.Load() || !slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
							x, ok := st.(*radosclient.ExecStep)
							return ok && x.Method == "bi_get" && rgwcls.DecodeBIGetOp(denc.NewDecoder(x.In)).Key.Name == nullKey
						}) {
							return
						}
						if reads.Add(1) == int64(nth) {
							release()
							<-moved
						}
					})
					Expect(put(context.WithValue(ctx, racerKey{}, true), plain, "new")).To(MatchError(op.ErrSlowDown), "its data is gone")
					Expect(reads.Load()).To(BeNumerically(">=", nth))
					Expect(<-got).To(Succeed())
					ac.setWriteCtx(nil)
					ac.setBeforeRead(nil)
					settle(s)
					Expect(listed(ctx, true)).To(BeEmpty())
					_, err := existing(s.StatObject(ctx, rec, plain))
					Expect(err).To(MatchError(op.ErrNoSuchKey))

					third.Cancel()
					expectNothing(ctx)
				}, SpecTimeout(time.Minute))
			}
		}

		// The write's completion comes after the clear and finds its pending op
		// at the plain key.
		It("completes at the plain key a write whose entry the clear moved while it was pending, on "+r.String(), func(ctx SpecContext) {
			open(ctx, r)
			histories()["a delete of a plain object"].seed(ctx)
			w := newRGWWriter(c, s, rec, r, "")
			ac.set(onFirst("bucket_clear_olh", func(send sendFunc) (uint64, error) {
				w.Prepare(ctx)
				return send()
			}))
			Expect(remove(ctx)).To(Succeed())
			ac.set(nil)
			e, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeTrue())
			Expect([]any{e.Flags, e.Exists, len(e.PendingMap)}).To(Equal([]any{uint16(0), false, 1}), "the pending op moved with the entry")
			Expect(ofKey()).To(Equal([]string{"k"}))
			w.HeadWrite(ctx)
			w.Complete(ctx)
			Expect(listed(ctx, false)).To(Equal([]string{"null"}))
			Expect(ofKey()).To(Equal([]string{"k"}))
		})
	}

	// beforeMove seeds a plain object, deletes it with a write prepared behind
	// the marker before the clear, and runs fn before the op that moves it.
	beforeMove := func(ctx context.Context, fn func(n int)) error {
		w := newRGWWriter(c, s, rec, denc.Tentacle, "")
		n := 0
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if callsMethod(o.Steps(), "bucket_clear_olh") {
				if n++; n == 1 {
					w.Prepare(ctx)
				} else {
					fn(n - 1)
				}
			}
			return send()
		})
		defer ac.set(nil)
		return remove(ctx)
	}

	It("reads the entries again when one changed before the move", func(ctx SpecContext) {
		open(ctx, denc.Tentacle)
		Expect(put(ctx, plain, "old")).To(Succeed())
		moves := 0
		Expect(beforeMove(ctx, func(n int) {
			if moves = n; n == 1 {
				newRGWWriter(c, s, rec, denc.Tentacle, "").Prepare(ctx)
			}
		})).To(Succeed())
		Expect(moves).To(Equal(3), "a refused move, a refused clear and the move")
		e, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect(e.PendingMap).To(HaveLen(2), "both writes' pending ops")
		Expect(ofKey()).To(Equal([]string{"k"}))
	})

	// A listing's repair of the plain entry it read before the delete lands over
	// the marker (docs/ceph-upstream-bugs.md, "radosgw's listing repair of a
	// key's plain entry lands after a delete and overwrites the version marker").
	It("keeps a plain entry that took the marker's place before the move", func(ctx SpecContext) {
		open(ctx, denc.Tentacle)
		Expect(put(ctx, plain, "old")).To(Succeed())
		settle(s)
		repaired := bytes.Clone(omap()["k"])
		Expect(beforeMove(ctx, func(n int) {
			if n == 1 {
				omap()["k"] = repaired
			}
		})).To(Succeed())
		Expect(ofKey()).To(Equal([]string{"k", nullKey}), "the OLH entry alone is gone")
		Expect(omap()["k"]).To(Equal(repaired))
	})

	It("clears the OLH once a write behind the marker took its entry back", func(ctx SpecContext) {
		open(ctx, denc.Tentacle)
		Expect(put(ctx, plain, "old")).To(Succeed())
		Expect(beforeMove(ctx, func(n int) {
			if n == 1 {
				delete(omap(), nullKey)
			}
		})).To(Succeed())
		Expect(ofKey()).To(BeEmpty())
	})

	DescribeTable("leaves the key to the writer that changed its OLH entry before the move",
		func(ctx SpecContext, change func(e *rgwcls.OLHEntry)) {
			open(ctx, denc.Squid)
			Expect(put(ctx, plain, "old")).To(Succeed())
			var was map[string][]byte
			Expect(beforeMove(ctx, func(n int) {
				if n > 1 {
					return
				}
				e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue())
				change(&e)
				omap()[rgwcls.OLHDataKey("k")] = encode(e)
				was = maps.Clone(omap())
			})).To(Succeed())
			Expect(ofKey()).To(Equal([]string{"k", nullKey, rgwcls.OLHDataKey("k")}))
			for k, v := range was {
				Expect(omap()[k]).To(Equal(v), "%q", k)
			}
		},
		Entry("a link under a tag of its own", func(e *rgwcls.OLHEntry) { e.Tag = "another" }),
		Entry("an entry that holds a version", func(e *rgwcls.OLHEntry) { e.Exists, e.PendingRemoval = true, false }),
	)

	It("fails when other writers change the key under every attempt", func(ctx SpecContext) {
		open(ctx, denc.Squid)
		Expect(put(ctx, plain, "old")).To(Succeed())
		tries := 0
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if callsMethod(o.Steps(), "bucket_clear_olh") {
				tries++
				return 0, &radosclient.Error{Errno: int32(syscall.ECANCELED), Op: "write"}
			}
			return send()
		})
		Expect(remove(ctx)).To(MatchError(op.ErrUnknown))
		Expect(tries).To(BeNumerically("<=", 2*driver.OLHAttempts), "in a bounded number of clears")
		ac.set(nil)

		// The key's next write takes the OLH and its marker away.
		Expect(put(ctx, plain, "new")).To(Succeed())
		expectPlain(ctx, "new")
	})

	It("clears the OLH and leaves an entry behind the marker that does not decode", func(ctx SpecContext) {
		open(ctx, denc.Squid)
		Expect(put(ctx, plain, "old")).To(Succeed())
		ac.set(onFirst("bucket_clear_olh", func(send sendFunc) (uint64, error) {
			omap()[nullKey] = []byte("damaged")
			return send()
		}))
		Expect(remove(ctx)).To(Succeed())
		Expect(ofKey()).To(Equal([]string{nullKey}))
	})

	// leaveStale has the next delete's clear find the null version's entry where
	// a removal whose index completion failed leaves it, naming no data, and
	// runs then once it is there.
	leaveStale := func(then func()) {
		var left []byte
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if callsMethod(o.Steps(), "bucket_prepare_op") && left == nil {
				left = bytes.Clone(omap()[nullKey])
				Expect(left).NotTo(BeEmpty(), "the null version's entry, unlinked")
			}
			if callsMethod(o.Steps(), "bucket_clear_olh") && omap()[nullKey] == nil {
				omap()[nullKey] = left
				then()
			}
			return send()
		})
	}

	It("lists nothing for an entry behind the marker whose data is gone", func(ctx SpecContext) {
		open(ctx, denc.Squid)
		Expect(put(ctx, plain, "old")).To(Succeed())
		leaveStale(func() {})
		Expect(remove(ctx)).To(Succeed())
		Expect(ofKey()).To(Equal([]string{nullKey}), "where the delete's failed completion left it")
		Expect(listed(ctx, true)).To(BeEmpty())
	})

	It("lists a write that prepared on an entry behind the marker whose data is gone", func(ctx SpecContext) {
		open(ctx, denc.Squid)
		Expect(put(ctx, plain, "old")).To(Succeed())
		w := newRGWWriter(c, s, rec, denc.Squid, "")
		leaveStale(func() { w.Prepare(ctx) })
		Expect(remove(ctx)).To(Succeed())
		Expect(ofKey()).To(Equal([]string{"k"}))
		w.HeadWrite(ctx)
		w.Complete(ctx)
		Expect(ofKey()).To(Equal([]string{"k"}))
		Expect(listed(ctx, true)).To(Equal([]string{"null"}))
	})

	// A GET replays under its request's context, which a delete's replay is
	// detached from. A replay's tail is not run again for a request that ended,
	// so the clear alone meets the writes beside it.
	DescribeTable("clears the OLH of a GET whose request ends once the head is gone",
		func(ctx SpecContext, writes int, left []string) {
			open(ctx, denc.Squid)
			h := histories()["a GET replaying a delete that stopped"]
			h.seed(ctx)
			rctx, cancel := context.WithCancel(ctx)
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if callsMethod(o.Steps(), "bucket_clear_olh") && writes > 0 {
					writes--
					newRGWWriter(c, s, rec, denc.Squid, "").Prepare(ctx)
				}
				v, err := send()
				if slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool { _, ok := st.(*radosclient.RemoveStep); return ok }) {
					cancel()
				}
				return v, err
			})
			Expect(h.clear(rctx)).To(MatchError(context.Canceled))
			Expect(rctx.Err()).To(HaveOccurred(), "the head's removal ran")
			Expect(writes).To(BeZero())
			Expect(ofKey()).To(Equal(left))
		},
		Entry("alone", 0, []string(nil)),
		Entry("beside writes that prepare before the clear and before the move", 2, []string{"k"}),
	)

	// A Tentacle reshard copies a shard and then what its log says was written
	// since, and the class's calls alone write that log. Its guard lets writes
	// through meanwhile, below the log's threshold
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L906-L921),
	// where the emulator's refuses them, so each write here is sent with the
	// status lifted.
	It("moves no entry while a reshard logs the shard's writes", func(ctx SpecContext) {
		open(ctx, denc.Tentacle)
		Expect(put(ctx, plain, "old")).To(Succeed())
		w := newRGWWriter(c, s, rec, denc.Tentacle, "")
		moves := 0
		logging := false
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			clears := callsMethod(o.Steps(), "bucket_clear_olh")
			if clears && !logging {
				logging = true
				w.Prepare(ctx)
			}
			if !logging {
				return send()
			}
			if clears && slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool { _, ok := st.(*radosclient.OmapSetStep); return ok }) {
				moves++
			}
			setReshardStatus(ctx, c, shard, rgwcls.ReshardNone)
			defer setReshardStatus(ctx, c, shard, rgwcls.ReshardInLogRecord)
			return send()
		})
		Expect(remove(ctx)).To(HaveOccurred())
		Expect(moves).To(BeZero())
		Expect(ofKey()).To(Equal([]string{"k", nullKey, rgwcls.OLHDataKey("k")}))
		ac.set(nil)
		setReshardStatus(ctx, c, shard, rgwcls.ReshardNone)
		Expect(put(ctx, plain, "new")).To(Succeed())
		settle(s)
		Expect(ofKey()).To(Equal([]string{"k"}))
		Expect(listed(ctx, false)).To(Equal([]string{"null"}))
	})

	// What a delete of a plain object finds in the index and does not clear:
	// neither is what a replay left once it had removed the head.
	Describe("a delete of a plain object that meets an OLH entry", func() {
		clearsOf := func(ctx context.Context, before func()) (clears int, err error) {
			GinkgoHelper()
			unlinked := false
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				switch {
				case callsMethod(o.Steps(), "bucket_unlink_instance") && !unlinked:
					unlinked = true
					before()
				case callsMethod(o.Steps(), "bucket_clear_olh"):
					clears++
				}
				return send()
			})
			err = remove(ctx)
			ac.set(nil)
			settle(s)
			Expect(unlinked).To(BeTrue())
			return clears, err
		}

		It("keeps the removal another delete logged under the head's own tag", func(ctx SpecContext) {
			open(ctx, denc.Squid)
			Expect(put(ctx, plain, "old")).To(Succeed())
			settle(s)
			clears, err := clearsOf(ctx, func() {
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, plain, driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())
			})
			Expect(err).NotTo(HaveOccurred())
			Expect(clears).To(Equal(1), "the replay's, of both removals")
			expectNothing(ctx)
		})

		It("keeps the versions of a key whose OLH head was lost", func(ctx SpecContext) {
			open(ctx, denc.Squid)
			rec.Info.Flags &^= meta.BucketVersionsSuspended
			Expect(put(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "one")).To(Succeed())
			rec.Info.Flags |= meta.BucketVersionsSuspended
			settle(s)
			c.Remove(testDataPool, "", olhOID)
			Expect(put(ctx, plain, "new")).To(Succeed())
			settle(s)
			clears, err := clearsOf(ctx, func() {})
			Expect(err).NotTo(HaveOccurred())
			Expect(clears).To(BeZero())
			e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeTrue())
			Expect([]any{e.Exists, e.Key.Instance}).To(Equal([]any{true, "v1"}))
			Expect(listed(ctx, true)).To(ContainElement("v1"))
		})
	})

	Describe("an OLH entry a delete left standing", func() {
		leave := func(ctx context.Context) {
			GinkgoHelper()
			Expect(put(ctx, plain, "old")).To(Succeed())
			ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
				if callsMethod(o.Steps(), "bucket_clear_olh") {
					return 0, &radosclient.Error{Errno: int32(syscall.EIO), Op: "write"}
				}
				return send()
			})
			Expect(remove(ctx)).NotTo(Succeed())
			ac.set(nil)
			settle(s)
			Expect(ofKey()).To(Equal([]string{"k", rgwcls.OLHDataKey("k")}))
		}
		for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
			It("is cleared by the key's next delete, on "+r.String(), func(ctx SpecContext) {
				open(ctx, r)
				leave(ctx)
				Expect(remove(ctx)).To(MatchError(op.ErrNoSuchKey), "a 204: the null version went with the first delete")
				expectNothing(ctx)
			})
			It("blocks no bucket delete, on "+r.String(), func(ctx SpecContext) {
				open(ctx, r)
				leave(ctx)
				Expect(listed(ctx, true)).To(BeEmpty())
				seedBucket(c, rec.Info, attrs, meta.ObjVersion{Ver: 1, Tag: "entrypoint"}, meta.ObjVersion{Ver: 1, Tag: "instance"})
				cur, err := s.GetBucket(ctx, rec.Info.Bucket.Tenant, rec.Info.Bucket.Name)
				Expect(err).NotTo(HaveOccurred())
				Expect(s.DeleteBucket(ctx, cur)).To(Succeed())
			})
		}
	})
})

// existing is a read of a head as the handlers take it: a missing one is
// NoSuchKey.
func existing(st *op.ObjectState, err error) (*op.ObjectState, error) {
	if err == nil && !st.Exists {
		err = op.ErrNoSuchKey
	}
	return st, err
}
