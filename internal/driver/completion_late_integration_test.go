//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

var _ = Describe("an index completion that is late behind its own head write", cephtest.CheckCluster, func() {
	var (
		c    *site
		st   *driver.Store
		rec  *op.BucketRecord
		key  meta.ObjKey
		head string
	)
	open := func(ctx context.Context) *driver.Store {
		GinkgoHelper()
		s, err := openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		return s
	}
	put := func(ctx context.Context, s *driver.Store, tag, body string) {
		GinkgoHelper()
		attr := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
		_, err := s.PutObject(ctx, rec, key, strings.NewReader(body), op.PutParams{Attrs: attr, Size: int64(len(body)), Tag: tag})
		Expect(err).NotTo(HaveOccurred())
	}
	remove := func(ctx context.Context, s *driver.Store) {
		GinkgoHelper()
		null := key
		if rec.Info.Versioned() {
			null.Instance = meta.NullInstance
		}
		Expect(s.DeleteObject(ctx, rec, null, op.DeleteParams{})).Error().NotTo(HaveOccurred())
	}
	start := func(ctx context.Context, flags uint32) {
		GinkgoHelper()
		c = newPutSite(ctx)
		rec = testBucket(putBucketID, 11)
		rec.Info.Flags = flags
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		st = open(ctx)
		key = meta.ObjKey{Name: "k"}
		head = putBucketID + "_" + key.Name
	}
	completions := func() cephtap.Match { return cephtap.Calls("bucket_complete_op") }
	// held runs write with its completion held, or its read of the entry that the
	// completion is decided on, runs meanwhile, and lets it go once it is late.
	held := func(ctx context.Context, write, meanwhile func(), at ...cephtap.Match) *cephtap.Log {
		GinkgoHelper()
		if len(at) == 0 {
			at = append(at, completions())
		}
		gate, done := c.On(at...).Hold(), make(chan struct{})
		go func() {
			defer GinkgoRecover()
			defer close(done)
			write()
		}()
		waits, cancel := context.WithTimeout(ctx, soon)
		defer cancel()
		late := gate.Next(waits)
		gate.Disarm()
		log := c.Record(completions())
		meanwhile()
		time.Sleep(1100 * time.Millisecond)
		late.Send()
		Eventually(done).WithTimeout(soon).Should(BeClosed())
		settle(st)
		return log
	}
	// unheard is held for a write whose completion waits for nothing, but the answer
	// to whose head write, once that has landed, comes only then.
	unheard := func(ctx context.Context, write, meanwhile func()) {
		GinkgoHelper()
		var first atomic.Bool
		landed, hears, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
		c.After(func(_ context.Context, o cephtap.Op) {
			if o.Err == nil && first.CompareAndSwap(false, true) {
				close(landed)
				awaits(ctx, hears)
			}
		}, cephtap.Writes, cephtap.Object(head))
		go func() {
			defer GinkgoRecover()
			defer close(done)
			write()
		}()
		Eventually(ctx, landed).Should(BeClosed())
		meanwhile()
		time.Sleep(1100 * time.Millisecond)
		close(hears)
		Eventually(done).WithTimeout(soon).Should(BeClosed())
		settle(st)
	}
	lists := func(etag string, size int) {
		GinkgoHelper()
		en, ok := c.Entry(rookIndexPool, "", indexShardOID(rec, key.Name), key.Name)
		Expect(ok).To(BeTrue())
		Expect(en.Exists).To(BeTrue())
		Expect(en.PendingMap).To(BeEmpty())
		Expect(en.Meta.ETag).To(Equal(etag))
		Expect(en.Meta.Size).To(BeEquivalentTo(size))
	}
	stat := func(ctx context.Context) *op.ObjectState {
		GinkgoHelper()
		got, err := st.StatObject(ctx, rec, key)
		Expect(err).NotTo(HaveOccurred())
		return got
	}
	// lowers has the class leave ver on the entry, as it does that of a cancel.
	lowers := func(ctx context.Context, s *driver.Store, ver rgwcls.EntryVer) {
		GinkgoHelper()
		Expect(s.NewIndexOpForTest(rec, key, "lowers").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		c.Apply(rookIndexPool, "", indexShardOID(rec, key.Name), func(w *radosclient.WriteOp, r denc.Release) {
			rgwcls.BucketCompleteOp(w, rgwcls.CompleteOp{Op: rgwcls.OpCancel, Key: rgwcls.ObjKey{Name: key.Name}, Tag: "lowers", Ver: ver}, r)
		})
	}
	// newerLowered has another gateway write the key, and the version of that write
	// go from the entry.
	newerLowered := func(ctx context.Context) func() {
		other := open(ctx)
		return func() {
			GinkgoHelper()
			put(ctx, other, "newer", "a newer one")
			settle(other)
			en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, key.Name), key.Name)
			lowers(ctx, other, rgwcls.EntryVer{Pool: en.Ver.Pool, Epoch: 1})
		}
	}
	// decides matches the read of the entry that a write in place is decided on.
	decides := func() []cephtap.Match {
		return []cephtap.Match{cephtap.Has[*radosclient.OmapGetValsByKeysStep], cephtap.Object(indexShardOID(rec, key.Name))}
	}
	retag := func() {
		c.edit(testDataPool, "", head, func(o *stored) { o.Xattrs[meta.AttrIDTag] = []byte("a fence\x00") })
	}

	for _, b := range []struct {
		name  string
		flags uint32
	}{{"never versioned", 0}, {"suspended", meta.BucketVersioned | meta.BucketVersionsSuspended}} {
		Context("on a bucket "+b.name, func() {
			BeforeEach(func(ctx SpecContext) {
				start(ctx, b.flags)
				put(ctx, st, "old", "the old one")
				settle(st)
			})

			It("is decided on its entry, and lists the write that is stored", func(ctx SpecContext) {
				log := held(ctx, func() { put(ctx, st, "new", "new") }, func() {})
				Expect(log.Ops()).To(HaveLen(1))
				Expect(slices.ContainsFunc(log.Ops()[0].Steps(), comparesEntry)).To(BeTrue())
				lists(stat(ctx).ETag, 3)
			})

			It("lists the write though a fence has given its head another write tag", func(ctx SpecContext) {
				held(ctx, func() { put(ctx, st, "new", "new") }, retag)
				lists(stat(ctx).ETag, 3)
			})

			It("lists an attribute write's change though a fence has given its head another write tag", func(ctx SpecContext) {
				was := stat(ctx)
				held(ctx, func() {
					Expect(st.SetObjectAttrs(ctx, was, map[string][]byte{"user.rgw.x-amz-meta-a": []byte("a")}, nil)).To(Succeed())
				}, retag, decides()...)
				now := stat(ctx)
				lists(now.ETag, len("the old one"))
				en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, key.Name), key.Name)
				Expect(en.Meta.Mtime).To(BeTemporally("~", now.Mtime, time.Microsecond))
				Expect(en.Ver.Epoch).To(BeNumerically(">", was.Epoch))
			})

			It("leaves the entry to another gateway's newer write, whose completion it finds pending", func(ctx SpecContext) {
				other := open(ctx)
				var newer *cephtap.Held
				done := make(chan struct{})
				held(ctx, func() { put(ctx, st, "new", "new") }, func() {
					gate := c.On(completions()).Hold()
					go func() {
						defer GinkgoRecover()
						defer close(done)
						put(ctx, other, "newer", "a newer one")
					}()
					waits, cancel := context.WithTimeout(ctx, soon)
					defer cancel()
					newer = gate.Next(waits)
					gate.Disarm()
				})
				en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, key.Name), key.Name)
				Expect(en.Meta.Size).NotTo(BeEquivalentTo(3), "the overtaken write was not listed")
				Expect(en.PendingMap).To(HaveLen(1), "its op was ended")
				newer.Send()
				Eventually(done).WithTimeout(soon).Should(BeClosed())
				settle(other)
				lists(stat(ctx).ETag, len("a newer one"))
			})

			// A radosgw's cancel takes the version of the DELETE off the entry.
			It("lists nothing after another gateway's DELETE whose version the entry has lost", func(ctx SpecContext) {
				other := open(ctx)
				held(ctx, func() { put(ctx, st, "new", "new") }, func() {
					remove(ctx, other)
					settle(other)
					lowers(ctx, other, rgwcls.EntryVer{Pool: -1})
				})
				Expect(c.Object(testDataPool, "", head)).To(BeNil())
				en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, key.Name), key.Name)
				Expect(en.Exists).To(BeFalse())
			})

			It("leaves an attribute write behind another gateway's newer write whose version the entry has lost", func(ctx SpecContext) {
				was := stat(ctx)
				held(ctx, func() {
					Expect(st.SetObjectAttrs(ctx, was, map[string][]byte{"user.rgw.x-amz-meta-a": []byte("a")}, nil)).To(Succeed())
				}, newerLowered(ctx), decides()...)
				lists(stat(ctx).ETag, len("a newer one"))
			})

			It("leaves the entry to another gateway's newer write where the answer to its own head write was late", func(ctx SpecContext) {
				unheard(ctx, func() { put(ctx, st, "new", "new") }, newerLowered(ctx))
				lists(stat(ctx).ETag, len("a newer one"))
			}, SpecTimeout(time.Minute))

			It("leaves it so where the answer to an attribute write was late", func(ctx SpecContext) {
				was := stat(ctx)
				unheard(ctx, func() {
					Expect(st.SetObjectAttrs(ctx, was, map[string][]byte{"user.rgw.x-amz-meta-a": []byte("a")}, nil)).To(Succeed())
				}, newerLowered(ctx))
				lists(stat(ctx).ETag, len("a newer one"))
			}, SpecTimeout(time.Minute))

			It("goes as it is when it is not late", func(ctx SpecContext) {
				log := c.Record(completions())
				put(ctx, st, "new", "new")
				settle(st)
				Expect(log.Ops()).To(HaveLen(1))
				Expect(slices.ContainsFunc(log.Ops()[0].Steps(), comparesEntry)).To(BeFalse())
			})
		})
	}

	// On a suspended bucket the newer write waits for the DELETE's completion.
	It("leaves the entry of another gateway's newer write whose version it has lost to a DELETE", func(ctx SpecContext) {
		start(ctx, 0)
		put(ctx, st, "old", "the old one")
		settle(st)
		held(ctx, func() { remove(ctx, st) }, newerLowered(ctx))
		lists(stat(ctx).ETag, len("a newer one"))
	})

	It("leaves it so where the answer to the DELETE's removal was late", func(ctx SpecContext) {
		start(ctx, 0)
		put(ctx, st, "old", "the old one")
		settle(st)
		unheard(ctx, func() { remove(ctx, st) }, newerLowered(ctx))
		lists(stat(ctx).ETag, len("a newer one"))
	}, SpecTimeout(time.Minute))

	It("lists the write that a request awaits, however long other gateways change the entry", func(ctx SpecContext) {
		start(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
		put(ctx, st, "old", "the old one")
		settle(st)
		st.SetLateAfterForTest(-1)
		driver.SetCondSleepForTest(st, func(context.Context, time.Duration) error { return nil })
		other, changes := open(ctx), 0
		c.On(completions(), func(o cephtap.Op) bool { cp, _ := completionOf(o.Write); return cp.Tag == "new" }).
			Times(driver.OLHAttempts + 1).Before(func(within context.Context, _ cephtap.Op) { // the first is withdrawn
			changes++
			Expect(other.NewIndexOpForTest(rec, key, fmt.Sprint("other", changes)).Prepare(within, rgwcls.OpAdd)).To(Succeed())
		}).Send()
		put(ctx, st, "new", "new")
		settle(st)
		en, _ := c.Entry(rookIndexPool, "", indexShardOID(rec, key.Name), key.Name)
		Expect([]any{en.Exists, en.Meta.Size, len(en.PendingMap)}).To(Equal([]any{true, uint64(3), changes}))
	}, SpecTimeout(2*time.Minute))
})
