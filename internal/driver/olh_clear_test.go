//go:build integration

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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// racerKey marks the context of the write a spec runs beside a clear.
type racerKey struct{}

// The clear of a key's OLH removes the OLH head and then, in another op, the
// index's OLH entry with the key's version marker. A write that prepared its
// index entry behind that marker and lands its head between the two is a plain
// one, whose entry only the marker names.
var _ = Describe("a null write beside the clear of its key's OLH", cephtest.CheckCluster, func() {
	var (
		c      *site
		s      *driver.Store
		rec    *op.BucketRecord
		rel    denc.Release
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
	AfterEach(func() {
		if s != nil {
			settle(s)
		}
	})
	// open is the fixture: a site of the spec's own and a bucket whose versioning
	// is suspended.
	open := func(ctx context.Context) {
		GinkgoHelper()
		rel = cephlink.Release()
		c = newPutSite(ctx)
		var err error
		s, err = openOn(ctx, c, nil, driver.Options{Release: &rel})
		Expect(err).NotTo(HaveOccurred())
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
		_, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{Again: permitted})
		return err
	}
	// omap is a copy of what the shard holds; setRaw changes it.
	omap := func() map[string][]byte { return c.Object(rookIndexPool, "", shard).Omap }
	setRaw := func(key string, value []byte) {
		GinkgoHelper()
		c.Edit(rookIndexPool, "", shard, func(o *cephstate.Object) { o.Omap[key] = value })
	}
	// await waits for ch, or for the spec's end.
	await := func(ctx context.Context, ch <-chan struct{}) {
		select {
		case <-ch:
		case <-ctx.Done():
		}
	}
	// ofRacer matches the operations of the write that a spec runs beside a clear.
	// Only an operation's context tells whose it is, so it is asked in the hook.
	ofRacer := func(ctx context.Context) bool { return ctx.Value(racerKey{}) != nil }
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
	// ofKey are the omap keys the shard holds for the key, but for what a
	// Tentacle reshard logs of the writes beside it
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L152-L164 at v20.2.4).
	const reshardLog = "\x802001_"
	ofKey := func() []string {
		return slices.DeleteFunc(slices.Sorted(maps.Keys(omap())), func(k string) bool {
			return strings.Contains(k, "src") || strings.HasPrefix(k, reshardLog)
		})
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
		stops := []func(){
			c.After(func(octx context.Context, _ cephtap.Op) {
				if ofRacer(octx) && once.CompareAndSwap(false, true) {
					close(prepared)
					await(ctx, clearing)
				}
			}, cephtap.Calls("bucket_prepare_op")),
			c.Before(func(octx context.Context, _ cephtap.Op) {
				if !ofRacer(octx) && first.CompareAndSwap(false, true) {
					reached()
					select {
					case err := <-wrote:
						wrote <- err
					case <-ctx.Done():
						return
					}
					if held != nil {
						held()
					}
				}
			}, cephtap.Calls("bucket_clear_olh")),
		}
		go func() {
			defer GinkgoRecover()
			wrote <- write(context.WithValue(ctx, racerKey{}, true))
		}()
		Eventually(ctx, prepared).WithTimeout(30 * time.Second).Should(BeClosed())
		err := h.clear(ctx)
		reached()
		Expect(first.Load()).To(BeTrue(), "the request clears the OLH")
		Expect(<-wrote).To(Succeed(), "the write")
		for _, stop := range stops {
			stop()
		}
		return err
	}

	for _, name := range slices.Sorted(maps.Keys(histories())) {
		for _, kind := range slices.Sorted(maps.Keys(writes())) {
			It("lists a "+kind+" that lands before the clear by "+name, func(ctx SpecContext) {
				open(ctx)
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
		It(fmt.Sprintf("lets a delete with If-Match %q begun once the write answered take it, and clears nothing of the delete's", tag), func(ctx SpecContext) {
			open(ctx)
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
	It("finds the write for a delete whose reads the clear lands between", func(ctx SpecContext) {
		open(ctx)
		h := histories()["a GET replaying a delete that stopped"]
		h.seed(ctx)
		peer := startKRadosgw(ctx, c, rec)
		var goOn, marked, cleared atomic.Bool
		letClear, done := make(chan struct{}), make(chan struct{})
		release := sync.OnceFunc(func() { close(letClear) })
		DeferCleanup(release)
		holding := make(chan struct{})
		c.Before(func(context.Context, cephtap.Op) {
			if goOn.CompareAndSwap(false, true) {
				close(holding)
				await(ctx, letClear)
			}
		}, cephtap.Calls("bucket_clear_olh"))
		go func() {
			defer GinkgoRecover()
			defer close(done)
			Expect(h.clear(ctx)).To(Succeed())
		}()
		Eventually(ctx, holding).WithTimeout(30 * time.Second).Should(BeClosed())
		peer.mustPut(ctx)
		c.Before(func(context.Context, cephtap.Op) {
			if cleared.Load() {
				return
			}
			if marked.CompareAndSwap(false, true) {
				return // the plain key's, the marker still there
			}
			if cleared.CompareAndSwap(false, true) {
				release()
				await(ctx, done)
			}
		}, cephtap.Reads, cephtap.Calls("bi_get"))
		Expect(remove(ctx)).To(Succeed())
		Expect(cleared.Load()).To(BeTrue())
		expectNothing(ctx)
	}, SpecTimeout(time.Minute))

	// The second GET reads the OLH head before the first removes it, and the
	// log after: the removal the first carried out is still there until its
	// clear.
	for _, flags := range []uint32{meta.BucketVersioned | meta.BucketVersionsSuspended, 0} {
		It(fmt.Sprintf("keeps a write to a bucket with flags %d from a second replay of the removal its key's OLH head went with", flags), func(ctx SpecContext) {
			open(ctx)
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
			c.Before(func(context.Context, cephtap.Op) {
				if held.CompareAndSwap(false, true) {
					close(read)
					await(ctx, readLog)
				}
			}, cephtap.Calls("bucket_read_olh_log"))
			c.After(func(octx context.Context, _ cephtap.Op) {
				if ofRacer(octx) && begun.CompareAndSwap(false, true) {
					close(prepared)
					await(ctx, letWrite)
				}
			}, cephtap.Calls("bucket_prepare_op"))
			c.Before(func(context.Context, cephtap.Op) {
				if cleared.CompareAndSwap(false, true) {
					close(clearing)
					await(ctx, letClear)
				}
			}, cephtap.Calls("bucket_clear_olh"))
			go func() { wrote <- put(context.WithValue(ctx, racerKey{}, true), plain, "new") }()
			Eventually(ctx, prepared).WithTimeout(30 * time.Second).Should(BeClosed())
			go func() { second <- h.clear(ctx) }()
			Eventually(ctx, read).WithTimeout(30 * time.Second).Should(BeClosed())
			go func() { first <- h.clear(ctx) }()
			Eventually(ctx, clearing).WithTimeout(30 * time.Second).Should(BeClosed())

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
		It(fmt.Sprintf("leaves no removal pending that another replay's clear lands before the completion of, with a write after %t", written), func(ctx SpecContext) {
			open(ctx)
			h := histories()["a GET replaying a delete that stopped"]
			h.seed(ctx)
			taken, complete, first := make(chan struct{}), make(chan struct{}), make(chan error, 1)
			goOn := sync.OnceFunc(func() { close(complete) })
			DeferCleanup(goOn)
			var held atomic.Bool
			c.Before(func(context.Context, cephtap.Op) {
				if held.CompareAndSwap(false, true) {
					close(taken)
					await(ctx, complete)
				}
			}, cephtap.Calls("bucket_complete_op"))
			go func() { first <- h.clear(ctx) }()
			Eventually(ctx, taken).WithTimeout(30 * time.Second).Should(BeClosed())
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
	It("leaves no removal pending whose completion reads the entry while another replay's clear moves it", func(ctx SpecContext) {
		open(ctx)
		h := histories()["a GET replaying a delete that stopped"]
		h.seed(ctx)
		taken, complete, clearing, letClear := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
		first, second := make(chan error, 1), make(chan error, 1)
		goOn, release := sync.OnceFunc(func() { close(complete) }), sync.OnceFunc(func() { close(letClear) })
		DeferCleanup(goOn)
		DeferCleanup(release)
		var clears, refused, marked, between atomic.Bool
		c.On(cephtap.Calls("bucket_complete_op")).
			Before(func(context.Context, cephtap.Op) {
				close(taken)
				await(ctx, complete)
			}).
			After(func(_ context.Context, o cephtap.Op) { refused.Store(errors.Is(o.Err, radosclient.ErrCanceled)) }).Send()
		c.Before(func(context.Context, cephtap.Op) {
			if clears.CompareAndSwap(false, true) {
				close(clearing)
				await(ctx, letClear)
			}
		}, cephtap.Calls("bucket_clear_olh"))
		c.Before(func(context.Context, cephtap.Op) {
			if !refused.Load() || marked.CompareAndSwap(false, true) {
				return
			}
			if between.CompareAndSwap(false, true) {
				release()
				select {
				case err := <-second:
					second <- err
				case <-ctx.Done():
				}
			}
		}, cephtap.Reads, cephtap.Calls("bi_get"))
		go func() { first <- h.clear(ctx) }()
		Eventually(ctx, taken).WithTimeout(30 * time.Second).Should(BeClosed())
		go func() { second <- h.clear(ctx) }()
		Eventually(ctx, clearing).WithTimeout(30 * time.Second).Should(BeClosed())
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
			It(fmt.Sprintf("links no version over data a removal took when the clear moves the entry under the write's read %d, on a bucket with flags %d", nth, flags), func(ctx SpecContext) {
				open(ctx)
				h := histories()["a GET replaying a delete that stopped"]
				onlyNull(ctx)
				// A radosgw's removal, whose op tag does not tell that the write's
				// data is another's, by a clock ahead of the write's.
				c.Apply(rookIndexPool, "", shard, func(w *radosclient.WriteOp, r denc.Release) {
					rgwcls.UnlinkInstance(w, rgwcls.UnlinkInstanceOp{
						Key: rgwcls.ObjKey{Name: "k"}, OpTag: fmt.Sprintf("%016xradosgwradosgw00", time.Now().Add(time.Hour).Unix()),
						OLHTag:     string(c.Object(testDataPool, "", olhOID).Xattrs[meta.AttrOLHIDTag]),
						BILogFlags: rgwcls.BILogFlagVersionedOp | rgwcls.BILogNullVersion,
					}, r)
				})
				rec.Info.Flags = flags
				third := s.NewIndexOpForTest(rec, plain, "third")
				Expect(third.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())

				taken, complete, moving, move, moved := make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{}), make(chan struct{})
				goOn, release := sync.OnceFunc(func() { close(complete) }), sync.OnceFunc(func() { close(move) })
				DeferCleanup(goOn)
				DeferCleanup(release)
				got := make(chan error, 1)
				var linking, completes, waited atomic.Bool
				driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
					if ctx.Value(racerKey{}) != nil && !waited.Load() {
						goOn()
						Eventually(ctx, moving).WithTimeout(30 * time.Second).Should(BeClosed())
						waited.Store(true)
					}
					return nil
				})
				c.Before(func(octx context.Context, _ cephtap.Op) {
					if ofRacer(octx) && linking.CompareAndSwap(false, true) {
						go func() { got <- h.clear(ctx) }()
						Eventually(ctx, taken).WithTimeout(30 * time.Second).Should(BeClosed())
					}
				}, cephtap.Calls("bucket_link_olh"))
				c.Before(func(octx context.Context, _ cephtap.Op) {
					if !ofRacer(octx) && linking.Load() && completes.CompareAndSwap(false, true) {
						close(taken)
						await(ctx, complete)
					}
				}, cephtap.Calls("bucket_complete_op"))
				c.On(cephtap.Calls("bucket_clear_olh"), cephtap.Has[*radosclient.OmapSetStep]).
					Before(func(context.Context, cephtap.Op) {
						close(moving)
						await(ctx, move)
					}).
					After(func(context.Context, cephtap.Op) { close(moved) }).Send()
				var reads atomic.Int64
				stop := c.Before(func(context.Context, cephtap.Op) {
					if waited.Load() && reads.Add(1) == int64(nth) {
						release()
						await(ctx, moved)
					}
				}, cephtap.Reads, cephtap.Step(func(x *radosclient.ExecStep) bool {
					return x.Method == "bi_get" && rgwcls.DecodeBIGetOp(denc.NewDecoder(x.In)).Key.Name == nullKey
				}))
				Expect(put(context.WithValue(ctx, racerKey{}, true), plain, "new")).To(MatchError(op.ErrSlowDown), "its data is gone")
				Expect(reads.Load()).To(BeNumerically(">=", nth))
				Expect(<-got).To(Succeed())
				stop()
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
	It("completes at the plain key a write whose entry the clear moved while it was pending", func(ctx SpecContext) {
		open(ctx)
		histories()["a delete of a plain object"].seed(ctx)
		peer := startKRadosgw(ctx, c, rec)
		var w *kBegun
		c.On(cephtap.Calls("bucket_clear_olh")).Before(func(context.Context, cephtap.Op) {
			w = peer.begin(ctx, peer.aPut(""), kStepCreate)
		}).Send()
		Expect(remove(ctx)).To(Succeed())
		e, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect([]any{e.Flags, e.Exists, len(e.PendingMap)}).To(Equal([]any{uint16(0), false, 1}), "the pending op moved with the entry")
		Expect(ofKey()).To(Equal([]string{"k"}))
		w.mustEnd(ctx)
		Expect(listed(ctx, false)).To(Equal([]string{"null"}))
		Expect(ofKey()).To(Equal([]string{"k"}))
	})

	// beforeMove seeds a plain object, deletes it with a write prepared behind
	// the marker before the clear, and runs fn before the op that moves it.
	beforeMove := func(ctx context.Context, fn func(n int)) error {
		w := newRGWWriter(c, s, rec, rel, "")
		n := 0
		defer c.Before(func(context.Context, cephtap.Op) {
			if n++; n == 1 {
				w.Prepare(ctx)
			} else {
				fn(n - 1)
			}
		}, cephtap.Calls("bucket_clear_olh"))()
		return remove(ctx)
	}

	It("reads the entries again when one changed before the move", func(ctx SpecContext) {
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		moves := 0
		Expect(beforeMove(ctx, func(n int) {
			if moves = n; n == 1 {
				newRGWWriter(c, s, rec, rel, "").Prepare(ctx)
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
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		settle(s)
		repaired := bytes.Clone(omap()["k"])
		Expect(beforeMove(ctx, func(n int) {
			if n == 1 {
				setRaw("k", repaired)
			}
		})).To(Succeed())
		Expect(ofKey()).To(Equal([]string{"k", nullKey}), "the OLH entry alone is gone")
		Expect(omap()["k"]).To(Equal(repaired))
	})

	It("clears the OLH once a write behind the marker took its entry back", func(ctx SpecContext) {
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		Expect(beforeMove(ctx, func(n int) {
			if n == 1 {
				c.RemoveEntry(rookIndexPool, "", shard, nullKey)
			}
		})).To(Succeed())
		Expect(ofKey()).To(BeEmpty())
	})

	It("clears the OLH when the entry that refused the clear is gone by the read that follows", func(ctx SpecContext) {
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		w := newRGWWriter(c, s, rec, rel, "")
		c.On(cephtap.Calls("bucket_clear_olh")).
			Before(func(context.Context, cephtap.Op) { w.Prepare(ctx) }).
			After(func(_ context.Context, o cephtap.Op) {
				Expect(o.Err).To(MatchError(radosclient.ErrCanceled))
				c.RemoveEntry(rookIndexPool, "", shard, nullKey)
			}).Send()
		Expect(remove(ctx)).To(Succeed())
		Expect(ofKey()).To(BeEmpty())
	})

	DescribeTable("leaves the key to the writer that changed its OLH entry before the move",
		func(ctx SpecContext, change func(e *rgwcls.OLHEntry)) {
			open(ctx)
			Expect(put(ctx, plain, "old")).To(Succeed())
			var was map[string][]byte
			Expect(beforeMove(ctx, func(n int) {
				if n > 1 {
					return
				}
				e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue())
				change(&e)
				c.PutEntry(rookIndexPool, "", shard, rgwcls.OLHDataKey("k"), e)
				was = omap()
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
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		changes, tries := 0, 0
		stop := c.Before(func(_ context.Context, o cephtap.Op) {
			if !cephtap.Has[*radosclient.OmapSetStep](o) {
				tries++ // and not the move that follows a refused clear
			}
			changes++
			w := newRGWWriter(c, s, rec, rel, "")
			w.tag = fmt.Sprintf("rgw-tag-%d", changes)
			w.Prepare(ctx)
		}, cephtap.Calls("bucket_clear_olh"))
		Expect(remove(ctx)).To(MatchError(op.ErrUnknown))
		Expect(tries).To(BeNumerically("<=", 2*driver.OLHAttempts), "in a bounded number of clears")
		stop()
		c.RemoveEntry(rookIndexPool, "", shard, nullKey)

		// The key's next write takes the OLH and its marker away.
		Expect(put(ctx, plain, "new")).To(Succeed())
		expectPlain(ctx, "new")
	})

	It("clears the OLH and leaves an entry behind the marker that does not decode", func(ctx SpecContext) {
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		c.On(cephtap.Calls("bucket_clear_olh")).Before(func(context.Context, cephtap.Op) {
			setRaw(nullKey, []byte("damaged"))
		}).Send()
		Expect(remove(ctx)).To(Succeed())
		Expect(ofKey()).To(Equal([]string{nullKey}))
	})

	// leaveStale has the next delete's clear find the null version's entry where
	// a removal whose index completion failed leaves it, naming no data, and
	// runs then once it is there.
	leaveStale := func(then func()) {
		var left []byte
		c.On(cephtap.Calls("bucket_prepare_op")).Before(func(context.Context, cephtap.Op) {
			left = omap()[nullKey]
			Expect(left).NotTo(BeEmpty(), "the null version's entry, unlinked")
		}).Send()
		c.On(cephtap.Calls("bucket_clear_olh")).Before(func(context.Context, cephtap.Op) {
			Expect(omap()).NotTo(HaveKey(nullKey), "the removal completed")
			setRaw(nullKey, left)
			then()
		}).Send()
	}

	It("lists nothing for an entry behind the marker whose data is gone", func(ctx SpecContext) {
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		leaveStale(func() {})
		Expect(remove(ctx)).To(Succeed())
		Expect(ofKey()).To(Equal([]string{nullKey}), "where the delete's failed completion left it")
		Expect(listed(ctx, true)).To(BeEmpty())
	})

	It("lists a write that prepared on an entry behind the marker whose data is gone", func(ctx SpecContext) {
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		settle(s)
		peer := startKRadosgw(ctx, c, rec)
		var w *kBegun
		leaveStale(func() { w = peer.begin(ctx, peer.aPut(""), kStepCreate) })
		Expect(remove(ctx)).To(Succeed())
		Expect(ofKey()).To(Equal([]string{"k"}))
		w.mustEnd(ctx)
		Expect(ofKey()).To(Equal([]string{"k"}))
		Expect(listed(ctx, true)).To(Equal([]string{"null"}))
	})

	// A GET replays under its request's context, which a delete's replay is
	// detached from. A replay's tail is not run again for a request that ended,
	// so the clear alone meets the writes beside it.
	DescribeTable("clears the OLH of a GET whose request ends once the head is gone",
		func(ctx SpecContext, writes int, left []string) {
			open(ctx)
			h := histories()["a GET replaying a delete that stopped"]
			h.seed(ctx)
			rctx, cancel := context.WithCancel(ctx)
			c.Before(func(context.Context, cephtap.Op) {
				if writes > 0 {
					writes--
					newRGWWriter(c, s, rec, rel, "").Prepare(ctx)
				}
			}, cephtap.Calls("bucket_clear_olh"))
			c.On(cephtap.Writes, c.At(testDataPool, "", olhOID), cephtap.Has[*radosclient.RemoveStep]).After(func(context.Context, cephtap.Op) { cancel() }).Send()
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
	// (https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L906-L921).
	It("moves no entry while a reshard logs the shard's writes", cephtest.On(denc.Tentacle), func(ctx SpecContext) {
		open(ctx)
		Expect(put(ctx, plain, "old")).To(Succeed())
		w := newRGWWriter(c, s, rec, rel, "")
		c.On(cephtap.Calls("bucket_clear_olh")).Before(func(context.Context, cephtap.Op) {
			setReshardStatus(ctx, c, shard, rgwcls.ReshardInLogRecord)
			w.Prepare(ctx)
		}).Send()
		moves := 0
		stop := c.Before(func(context.Context, cephtap.Op) { moves++ }, cephtap.Calls("bucket_clear_olh"), cephtap.Has[*radosclient.OmapSetStep])
		Expect(remove(ctx)).To(HaveOccurred())
		Expect(omap()).To(HaveKey(HavePrefix(reshardLog)), "the write's prepare, logged")
		Expect(moves).To(BeZero())
		Expect(ofKey()).To(Equal([]string{"k", nullKey, rgwcls.OLHDataKey("k")}))
		stop()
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
			unlinked := c.On(cephtap.Calls("bucket_unlink_instance")).Before(func(context.Context, cephtap.Op) { before() }).Send()
			stop := c.Before(func(context.Context, cephtap.Op) { clears++ }, cephtap.Calls("bucket_clear_olh"))
			err = remove(ctx)
			stop()
			settle(s)
			Expect(unlinked.Hits()).To(Equal(1))
			return clears, err
		}

		It("keeps the removal another delete logged under the head's own tag", func(ctx SpecContext) {
			open(ctx)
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
			open(ctx)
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

		It("removes the null delete marker of a key whose OLH head was lost and keeps its version", func(ctx SpecContext) {
			open(ctx)
			rec.Info.Flags &^= meta.BucketVersionsSuspended
			Expect(put(ctx, meta.ObjKey{Name: "k", Instance: "v1"}, "one")).To(Succeed())
			rec.Info.Flags |= meta.BucketVersionsSuspended
			settle(s)
			Expect(s.DeleteObject(ctx, rec, plain, op.DeleteParams{})).Error().NotTo(HaveOccurred())
			settle(s)
			Expect(listed(ctx, true)).To(Equal([]string{"null", "v1"}))
			c.Remove(testDataPool, "", olhOID)

			res, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(res.DeleteMarker).To(BeTrue())
			settle(s)
			Expect(listed(ctx, true)).To(Equal([]string{"v1"}))
			e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeTrue())
			Expect([]any{e.Exists, e.Key.Instance}).To(Equal([]any{true, "v1"}))
		})
	})

	Describe("an OLH entry a delete left standing", func() {
		leave := func(ctx context.Context) {
			GinkgoHelper()
			Expect(put(ctx, plain, "old")).To(Succeed())
			clears := c.On(cephtap.Calls("bucket_clear_olh")).Every().Refuse(cephtap.EIO)
			Expect(remove(ctx)).NotTo(Succeed())
			clears.Disarm()
			settle(s)
			Expect(ofKey()).To(Equal([]string{"k", rgwcls.OLHDataKey("k")}))
		}
		It("is cleared by the key's next delete", func(ctx SpecContext) {
			open(ctx)
			leave(ctx)
			Expect(remove(ctx)).To(MatchError(op.ErrNoSuchKey), "a 204: the null version went with the first delete")
			expectNothing(ctx)
		})
		It("blocks no bucket delete", func(ctx SpecContext) {
			open(ctx)
			leave(ctx)
			Expect(listed(ctx, true)).To(BeEmpty())
			seedBucket(c, rec.Info, attrs, meta.ObjVersion{Ver: 1, Tag: "entrypoint"}, meta.ObjVersion{Ver: 1, Tag: "instance"})
			cur, err := s.GetBucket(ctx, rec.Info.Bucket.Tenant, rec.Info.Bucket.Name)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.DeleteBucket(ctx, cur)).To(Succeed())
		})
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
