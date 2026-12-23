package driver_test

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// unlinkedWorld is an upload of k in a versioned bucket over a partWorld,
// whose recorded version v1 a gateway wrote and never linked, and which a
// radosgw may complete again.
type unlinkedWorld struct {
	*partWorld
	rel  denc.Release
	up   *op.Upload
	mOID string
	// parts is what the next completion names.
	parts []op.CompletePart
}

const sharedPart = 5 << 20

// newUnlinkedWorld uploads two parts and completes them as v1, whose gateway
// stops at the first write op calling stop, and lets every lock and pending
// modification it left lapse.
func newUnlinkedWorld(ctx context.Context, rel denc.Release, stop string) *unlinkedWorld {
	GinkgoHelper()
	return newUnlinkedWorldOf(ctx, rel, stop, func(*unlinkedWorld) {})
}

// newUnlinkedWorldOf is newUnlinkedWorld with before run once the parts are
// sent.
func newUnlinkedWorldOf(ctx context.Context, rel denc.Release, stop string, before func(*unlinkedWorld)) *unlinkedWorld {
	GinkgoHelper()
	w := &unlinkedWorld{partWorld: newPartWorld(ctx, rel, nil), rel: rel}
	w.rec.Info.Flags |= meta.BucketVersioned
	Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
	if stop == "bucket_link_olh" {
		// Until a version of the key is linked, its index holds no OLH log and
		// an abort does not take a link that was begun for settled.
		w.putOver(ctx, "base")
	}
	w.up = w.create(ctx)
	w.mOID = metaOID(w.rec, "k", w.up.ID)
	w.parts = []op.CompletePart{{Number: 1, ETag: w.put(ctx, w.up, 1, sharedPart)}, {Number: 2, ETag: w.put(ctx, w.up, 2, 100)}}
	settle(w.s)
	before(w)

	gateway, ac := w.gateway(ctx)
	ac.set(onFirst(stop, failWith(syscall.ETIMEDOUT)))
	gateway.SetRandForTest(fixedRand(strings.Repeat("V", 64)))
	u := *w.up
	u.Key.Instance = "v1"
	Expect(gateway.Complete(ctx, &u, w.parts)).Error().To(MatchError(op.ErrRequestTimedOut))
	settle(gateway)
	driver.WaitQuotaRefreshesForTest(gateway)
	w.later(2 * time.Hour)
	Expect(w.head("v1")).NotTo(BeNil(), "v1's head was written")
	return w
}

func (w *unlinkedWorld) headOID(instance string) string {
	if instance == "" {
		return w.rec.Info.Bucket.Marker + "_k"
	}
	return w.rec.Info.Bucket.Marker + "__:" + instance + "_k"
}

func (w *unlinkedWorld) head(instance string) *fakerados.Object {
	return w.c.Object(testDataPool, "", w.headOID(instance))
}

func (w *unlinkedWorld) entry(instance string) (rgwcls.DirEntry, bool) {
	return w.c.InstanceEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), rgwcls.ObjKey{Name: "k", Instance: instance})
}

// asRadosgw takes off the meta object what tells rgw-go of the earlier
// completion, the record and the lock's xattr, so that a completion writes a
// head as a radosgw's does. restore puts the record back.
func (w *unlinkedWorld) asRadosgw() (restore func()) {
	attrs := func() map[string][]byte { return w.c.Object(extraPoolName, "", w.mOID).Xattrs }
	saved := maps.Clone(attrs())
	maps.DeleteFunc(saved, func(k string, _ []byte) bool { return !strings.HasPrefix(k, "user.rgw.mp_completion_") })
	w.dropRecord(w.up)
	delete(attrs(), "lock.RGWCompleteMultipart")
	return func() {
		w.dropRecord(w.up)
		maps.Copy(attrs(), saved)
	}
}

// radosgwCompletes completes the upload as the version instance, answered 200,
// the meta object's removal failing.
func (w *unlinkedWorld) radosgwCompletes(ctx context.Context, instance string) {
	GinkgoHelper()
	restore, u, writes := w.asRadosgw(), *w.up, 0
	u.Key.Instance = instance
	w.c.BeforeWrite(extraPoolName, "", w.mOID, func(*fakerados.Object) {
		if writes++; writes == 3 { // the lock, the record, the removal
			w.c.FailNextWrite(extraPoolName, "", w.mOID, syscall.EIO)
		}
	})
	Expect(w.complete(ctx, &u, w.parts...)).To(Succeed())
	w.c.BeforeWrite(extraPoolName, "", w.mOID, nil)
	restore()
	w.later(time.Hour)
}

// whole expects the version instance to have every object its manifest names,
// once the GC has run.
func (w *unlinkedWorld) whole(ctx context.Context, instance string) {
	GinkgoHelper()
	w.later(3 * time.Hour)
	w.collect(ctx)
	st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: cmp.Or(instance, meta.NullInstance)})
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Exists).To(BeTrue())
	Expect(slices.Collect(maps.Keys(w.c.Objects(testDataPool, "")))).To(ContainElements(w.stripes(ctx, instance)), "the objects %q names", instance)
}

// stripes is the objects the version instance's manifest names.
func (w *unlinkedWorld) stripes(ctx context.Context, instance string) []string {
	GinkgoHelper()
	st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: cmp.Or(instance, meta.NullInstance)})
	Expect(err).NotTo(HaveOccurred())
	stripes, err := st.Manifest.Stripes()
	Expect(err).NotTo(HaveOccurred())
	oids := make([]string, len(stripes))
	for i := range stripes {
		oids[i] = stripes[i].OID()
	}
	return oids
}

// unlinkedGone expects v1's entry and head to be gone.
func (w *unlinkedWorld) unlinkedGone() {
	GinkgoHelper()
	settle(w.s)
	_, ok := w.entry("v1")
	Expect(ok).To(BeFalse(), "v1's instance entry")
	Expect(w.head("v1")).To(BeNil(), "v1's head")
}

// putOver puts another version of the key, which becomes its current one.
func (w *unlinkedWorld) putOver(ctx context.Context, instance string) {
	GinkgoHelper()
	_, err := w.s.PutObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: instance}, strings.NewReader("x"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1})
	Expect(err).NotTo(HaveOccurred())
	settle(w.s)
}

// resend sends part n again.
func (w *unlinkedWorld) resend(ctx context.Context, n, size int) {
	GinkgoHelper()
	w.parts = slices.Clone(w.parts)
	w.parts[n-1].ETag = w.put(ctx, w.up, n, size)
	settle(w.s)
}

// prepared leaves an index op of kind mod pending on instance's entry under
// tag, as a gateway that stopped after its prepare does.
func (w *unlinkedWorld) prepared(ctx context.Context, instance, tag string, mod rgwcls.ModifyOp) {
	GinkgoHelper()
	Expect(w.s.NewIndexOpForTest(w.rec, meta.ObjKey{Name: "k", Instance: instance}, tag).Prepare(ctx, mod)).To(Succeed())
}

// reshard moves the bucket to its next index generation, the entries copied and
// the old shards kept as they were. w's next requests begin with the new
// record; stale is the upload as a request that read the old one has it.
func (w *unlinkedWorld) reshard(ctx context.Context) (stale *op.Upload) {
	GinkgoHelper()
	settle(w.s)
	stale, next := w.up, *w.rec
	next.Info.Layout.Current.Gen++
	seedShards(w.c, &next)
	for i := range max(next.Info.Layout.Current.Layout.Normal.NumShards, 1) {
		from := w.c.Object(rookIndexPool, "", w.rec.Info.IndexShardOID(w.rec.Info.Layout.Current, i))
		to := w.c.Object(rookIndexPool, "", next.Info.IndexShardOID(next.Info.Layout.Current, i))
		maps.Copy(to.Omap, from.Omap)
		to.OmapHdr = slices.Clone(from.OmapHdr)
	}
	Expect(w.s.PutBucketInfo(ctx, &next)).To(Succeed())
	up := *w.up
	up.Bucket = &next
	w.rec, w.up = &next, &up
	return stale
}

// dataLeft is the data pool's objects once the GC has run, but the key's OLH
// head and the version base's.
func (w *unlinkedWorld) dataLeft(ctx context.Context) []string {
	GinkgoHelper()
	w.later(3 * time.Hour)
	w.collect(ctx)
	return slices.DeleteFunc(w.state().data, func(oid string) bool { return oid == w.headOID("") || oid == w.headOID("base") })
}

// gateway is another store over the world's cluster, whose write ops ac may
// hold.
func (w *unlinkedWorld) gateway(ctx context.Context) (*driver.Store, *aroundCluster) {
	GinkgoHelper()
	ac := &aroundCluster{Cluster: w.c}
	s, err := driver.Open(ctx, ac, conf(nil), driver.Options{Release: &w.rel})
	Expect(err).NotTo(HaveOccurred())
	driver.SetClock(s, w.clock.Now)
	DeferCleanup(func() { settle(s); driver.WaitQuotaRefreshesForTest(s) })
	return s, ac
}

// abortStopped aborts the upload on a gateway that stops at its k-th write,
// whatever it answers, and reports how many it tried. Two hours then pass.
func (w *unlinkedWorld) abortStopped(ctx context.Context, k int) int {
	GinkgoHelper()
	s, ac := w.gateway(ctx)
	var writes atomic.Int64
	ac.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
		if writes.Add(1) >= int64(k) {
			return failWith(syscall.EIO)(send)
		}
		return send()
	})
	_ = s.Abort(ctx, w.up) //nolint:errcheck // the caller judges what it left
	settle(s)
	driver.WaitQuotaRefreshesForTest(s)
	w.later(2 * time.Hour)
	return int(writes.Load())
}

var _ = Describe("an abort of an upload whose recorded version was never linked", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %v", rel), func() {
			for _, stop := range []string{"bucket_link_olh", "bucket_complete_op"} {
				It("keeps the version a radosgw completed the same parts into, v1 stopping at "+stop, func(ctx SpecContext) {
					w := newUnlinkedWorld(ctx, rel, stop)
					w.radosgwCompletes(ctx, "v2")
					Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
					w.unlinkedGone()
					w.whole(ctx, "v2")
					Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload), "again")
					w.whole(ctx, "v2")
				})
			}
			It("keeps a version completed after a part was sent again", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.resend(ctx, 1, sharedPart+1)
				w.radosgwCompletes(ctx, "v2")
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
				w.unlinkedGone()
				w.whole(ctx, "v2")
				Expect(w.dataLeft(ctx)).To(ConsistOf(append(w.stripes(ctx, "v2"), w.headOID("v2"))))
			})
			It("keeps a noncurrent version", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.radosgwCompletes(ctx, "v2")
				w.putOver(ctx, "v3")
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
				w.unlinkedGone()
				w.whole(ctx, "v2")
			})
			It("keeps the null version", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.rec.Info.Flags |= meta.BucketVersionsSuspended
				Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
				w.radosgwCompletes(ctx, "")
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
				w.unlinkedGone()
				w.whole(ctx, "")
			})
			for _, repeated := range []bool{false, true} {
				It(fmt.Sprintf("keeps the parts of a version prepared and not written, v1 already removed: %v", repeated), func(ctx SpecContext) {
					w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
					restore, aborted := w.asRadosgw(), false
					w.c.BeforeWrite(testDataPool, "", w.headOID("v2"), func(*fakerados.Object) {
						w.c.BeforeWrite(testDataPool, "", w.headOID("v2"), nil)
						restore()
						delete(w.c.Object(extraPoolName, "", w.mOID).Xattrs, "lock.RGWCompleteMultipart") // its lock lapsed
						if repeated {
							writes := 0
							w.c.BeforeWrite(extraPoolName, "", w.mOID, func(*fakerados.Object) {
								if writes++; writes == 3 { // the lock, its assertion, the removal
									w.c.BeforeWrite(extraPoolName, "", w.mOID, nil)
									w.c.FailNextWrite(extraPoolName, "", w.mOID, syscall.EIO)
								}
							})
							Expect(w.s.Abort(ctx, w.up)).NotTo(Succeed())
							w.unlinkedGone()
						}
						Expect(w.s.Abort(ctx, w.up)).To(Succeed(), "no version stands")
						w.unlinkedGone()
						Expect(w.c.Object(extraPoolName, "", w.mOID)).To(BeNil())
						aborted = true
					})
					u := *w.up
					u.Key.Instance = "v2"
					Expect(w.complete(ctx, &u, w.parts...)).To(Succeed())
					Expect(aborted).To(BeTrue())
					w.whole(ctx, "v2")
				})
			}

			It("frees everything when no other version stands, and the bucket can be deleted", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_complete_op")
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				w.unlinkedGone()
				Expect(w.c.Object(extraPoolName, "", w.mOID)).To(BeNil())
				queued := chainOIDs(allGCEntries(w.c))
				Expect(slices.Compact(slices.Sorted(slices.Values(queued)))).To(HaveLen(len(queued)), "each once")
				Expect(w.dataLeft(ctx)).To(BeEmpty())
				Expect(w.state().stats).To(BeEmpty())
				Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusNoContent))
			})
			It("reads each other version's head once, before it frees anything", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.putOver(ctx, "v0")
				w.putOver(ctx, "v3")
				w.c.ResetCounters()
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				Expect(w.c.Reads(testDataPool, "", w.headOID("v0"))).To(Equal(1))
				Expect(w.dataLeft(ctx)).To(ConsistOf(w.headOID("v0"), w.headOID("v3")))
			})
			// Part 2 is sent three times: v1 names the second upload, of two
			// stripes, and the third has one, so what the part's record says of
			// the second names its first stripe alone.
			for _, again := range []bool{false, true} {
				It(fmt.Sprintf("frees the stripes only v1 names, another version standing: %v", again), func(ctx SpecContext) {
					w := newUnlinkedWorldOf(ctx, rel, "bucket_link_olh", func(w *unlinkedWorld) { w.resend(ctx, 2, sharedPart) })
					w.resend(ctx, 2, 100)
					if !again {
						Expect(w.s.Abort(ctx, w.up)).To(Succeed())
						Expect(w.dataLeft(ctx)).To(BeEmpty())
						return
					}
					w.radosgwCompletes(ctx, "v2")
					Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
					w.whole(ctx, "v2")
					Expect(w.dataLeft(ctx)).To(ConsistOf(append(w.stripes(ctx, "v2"), w.headOID("v2"))))
				})
			}
			It("keeps the parts a later completion can still take, though no version names them", func(ctx SpecContext) {
				w := newUnlinkedWorldOf(ctx, rel, "bucket_link_olh", func(w *unlinkedWorld) { w.resend(ctx, 2, sharedPart) })
				second := w.c.Object(extraPoolName, "", w.mOID).Omap["part.00000002"]
				w.resend(ctx, 2, 100)
				w.radosgwCompletes(ctx, "v2")
				// The part's record is again the one v1 was completed from.
				w.c.Object(extraPoolName, "", w.mOID).Omap["part.00000002"] = second
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
				Expect(chainOIDs(allGCEntries(w.c))).NotTo(ContainElement(HaveSuffix(".2_1")))
			})
			It("keeps what a version names of a part sent again since", func(ctx SpecContext) {
				w := newUnlinkedWorldOf(ctx, rel, "bucket_link_olh", func(w *unlinkedWorld) { w.resend(ctx, 2, sharedPart) })
				w.radosgwCompletes(ctx, "v2")
				w.resend(ctx, 2, 100)
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
				w.whole(ctx, "v2")
			})
			It("queues nothing under the upload's own prefix, which a part sent later can be written under again", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.resend(ctx, 1, sharedPart)
				w.resend(ctx, 2, 100)
				w.radosgwCompletes(ctx, "v2")
				settle(w.s)
				queued := chainOIDs(allGCEntries(w.c)) // by v2's completion, every earlier upload of its parts
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
				settle(w.s)
				Expect(chainOIDs(allGCEntries(w.c))).To(ConsistOf(queued))
				w.whole(ctx, "v2")
			})
			It("changes nothing but v1 when another version cannot be read", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.radosgwCompletes(ctx, "v2")
				w.putOver(ctx, "v3")
				w.c.FailNextRead(testDataPool, "", w.headOID("v2"), syscall.EIO)
				Expect(w.s.Abort(ctx, w.up)).NotTo(Or(Succeed(), MatchError(op.ErrNoSuchUpload)))
				w.whole(ctx, "v2")
			})

			Describe("after a reshard that its request did not see, the old shards kept", func() {
				It("keeps a version written since", func(ctx SpecContext) {
					w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
					stale := w.reshard(ctx)
					w.radosgwCompletes(ctx, "v2")
					w.putOver(ctx, "v3")
					Expect(w.s.Abort(ctx, stale)).To(MatchError(op.ErrNoSuchUpload))
					w.unlinkedGone()
					w.whole(ctx, "v2")
				})
				It("keeps v1 when it was linked since", func(ctx SpecContext) {
					w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
					stale := w.reshard(ctx)
					Expect(w.s.SetOLHForTest(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "v1"}, driver.OLHLink{})).To(Succeed())
					w.later(2 * time.Hour)
					Expect(w.s.Abort(ctx, stale)).To(Succeed())
					w.whole(ctx, "v1")
				})
				It("leaves nothing in the new shards", func(ctx SpecContext) {
					w := newUnlinkedWorld(ctx, rel, "bucket_complete_op")
					Expect(w.s.Abort(ctx, w.reshard(ctx))).To(Succeed())
					w.unlinkedGone()
					Expect(w.dataLeft(ctx)).To(BeEmpty())
					Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusNoContent))
				})
				for _, replay := range []bool{false, true} {
					It(fmt.Sprintf("keeps a version completed beside a linked v1, in a replay: %v", replay), func(ctx SpecContext) {
						w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
						Expect(w.s.SetOLHForTest(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "v1"}, driver.OLHLink{})).To(Succeed())
						w.later(2 * time.Hour)
						one := w.parts
						stale := w.reshard(ctx)
						w.parts = append(slices.Clone(one), op.CompletePart{})
						w.parts[1].ETag = w.put(ctx, w.up, 2, sharedPart)
						w.parts[2] = op.CompletePart{Number: 3, ETag: w.put(ctx, w.up, 3, 200)}
						w.radosgwCompletes(ctx, "v2")
						w.putOver(ctx, "v3")
						if replay {
							Expect(w.complete(ctx, stale, one...)).To(Succeed())
						} else {
							Expect(w.s.Abort(ctx, stale)).To(Succeed())
						}
						Expect(w.c.Object(extraPoolName, "", w.mOID)).To(BeNil())
						w.whole(ctx, "v2")
					})
				}
			})

			It("leaves every version and the upload whole wherever it stops, and an abort repeated then ends", func(ctx SpecContext) {
				for k := 1; ; k++ {
					w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
					w.radosgwCompletes(ctx, "v2")
					tried := w.abortStopped(ctx, k)
					w.whole(ctx, "v2")
					Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload), "write %d", k)
					w.unlinkedGone()
					w.whole(ctx, "v2")
					if tried < k {
						Expect(k).To(BeNumerically(">", 4))
						return
					}
				}
			})
			It("leaves an upload a radosgw can complete wherever it stops, and frees all when repeated", func(ctx SpecContext) {
				for k := 1; ; k++ {
					w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
					tried := w.abortStopped(ctx, k)
					stands := w.c.Object(extraPoolName, "", w.mOID) != nil
					if stands {
						w.radosgwCompletes(ctx, "v2")
						w.whole(ctx, "v2")
						Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload), "write %d", k)
						w.unlinkedGone()
						w.whole(ctx, "v2")

						w = newUnlinkedWorld(ctx, rel, "bucket_link_olh")
						w.abortStopped(ctx, k)
						Expect(w.s.Abort(ctx, w.up)).To(Succeed(), "write %d", k)
						w.unlinkedGone()
						Expect(w.dataLeft(ctx)).To(BeEmpty(), "write %d", k)
					}
					if tried < k {
						Expect(stands).To(BeFalse())
						Expect(w.dataLeft(ctx)).To(BeEmpty())
						Expect(k).To(BeNumerically(">", 6))
						return
					}
				}
			})
		})
	}
})
