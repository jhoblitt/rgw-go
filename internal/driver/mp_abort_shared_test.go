package driver_test

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"sync"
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
		w.putOver(ctx, "base")
	}
	w.start(ctx)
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
	s.SetHoldWaitForTest(time.Microsecond)
	DeferCleanup(func() { settle(s); driver.WaitQuotaRefreshesForTest(s) })
	return s, ac
}

// cancels matches the write op that cancels the index op tag.
func cancels(tag string) func(*radosclient.WriteOp) bool {
	return func(o *radosclient.WriteOp) bool {
		return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
			x, ok := st.(*radosclient.ExecStep)
			return ok && x.Method == "bucket_complete_op" && rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)).Tag == tag
		})
	}
}

// start starts the upload and sends its two parts.
func (w *unlinkedWorld) start(ctx context.Context) {
	GinkgoHelper()
	w.up = w.create(ctx)
	w.mOID = metaOID(w.rec, "k", w.up.ID)
	w.parts = []op.CompletePart{{Number: 1, ETag: w.put(ctx, w.up, 1, sharedPart)}, {Number: 2, ETag: w.put(ctx, w.up, 2, 100)}}
	settle(w.s)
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
	const old, young = 121 * time.Second, 120 * time.Second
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
					named, restore, aborted := w.stripes(ctx, "v1"), w.asRadosgw(), false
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
					// It finds its upload gone and removes its head, and no part.
					Expect(w.complete(ctx, &u, w.parts...)).To(MatchError(op.ErrCompletionInProgress))
					Expect(aborted).To(BeTrue())
					Expect(w.dataLeft(ctx)).To(ContainElements(named), "the parts v2 was to name")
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
			// A completion prepares its index op before it writes its head. One
			// that lands between the abort's two reads is seen in this order alone.
			It("reads the index entries of its key before the head of another version", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.putOver(ctx, "v0")
				s, ac := w.gateway(ctx)
				var mu sync.Mutex
				var reads []string
				ac.setReadOID(func(oid string) error {
					mu.Lock()
					defer mu.Unlock()
					switch oid {
					case w.headOID("v0"):
						reads = append(reads, "head")
					case indexShardOID(w.rec, "k"):
						reads = append(reads, "index")
					}
					return nil
				})
				Expect(s.Abort(ctx, w.up)).To(Succeed())
				settle(s)
				first := slices.Index(reads, "head")
				Expect(first).To(BeNumerically(">", 0))
				Expect(reads[first:]).NotTo(ContainElement("index"), "%v", reads)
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
				settle(w.s)
				queued := chainOIDs(allGCEntries(w.c)) // by v2's completion, every earlier upload of its parts
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrNoSuchUpload))
				settle(w.s)
				Expect(chainOIDs(allGCEntries(w.c))).To(ConsistOf(queued))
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

			Describe("beside a write that stopped", func() {
				var w *unlinkedWorld
				BeforeEach(func(ctx SpecContext) { w = newUnlinkedWorld(ctx, rel, "bucket_link_olh") })
				entries := func(instance string) bool { _, ok := w.entry(instance); return ok }
				freed := func(ctx context.Context) {
					GinkgoHelper()
					Expect(w.s.Abort(ctx, w.up)).To(Succeed())
					w.unlinkedGone()
					Expect(w.dataLeft(ctx)).NotTo(ContainElement(ContainSubstring(w.up.ID)))
				}
				kept := func(ctx context.Context) {
					GinkgoHelper()
					Expect(w.s.Abort(ctx, w.up)).To(Succeed())
					w.unlinkedGone()
					Expect(w.dataLeft(ctx)).To(ContainElements(HaveSuffix(w.up.ID+".1"), HaveSuffix(w.up.ID+".1_1"), HaveSuffix(w.up.ID+".2")))
					Expect(w.state().index).NotTo(ContainElement(ContainSubstring(w.up.ID)), "the parts' entries go")
				}
				It("frees the parts once its op on a version without a head is older than the tag timeout, ending it", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.later(old)
					freed(ctx)
					Expect(entries("crash")).To(BeFalse())
					Expect(w.s.SetOLHForTest(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "crash"}, driver.OLHLink{})).NotTo(Succeed(), "a link of it, which a radosgw sends whatever its index completion answered")
				})
				It("keeps a part sent again, which the write may name, while the op is no older", func(ctx SpecContext) {
					had := w.state().data
					w.resend(ctx, 1, 100)
					again := slices.DeleteFunc(w.state().data, func(oid string) bool { return slices.Contains(had, oid) })
					Expect(again).To(HaveLen(1))
					Expect(again[0]).NotTo(ContainSubstring(w.up.ID), "not under the upload's own prefix")
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.later(young)
					Expect(w.s.Abort(ctx, w.up)).To(Succeed())
					w.unlinkedGone()
					Expect(w.dataLeft(ctx)).To(ContainElements(again))
				})
				It("keeps the parts while the op is no older", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.later(young)
					kept(ctx)
					Expect(entries("crash")).To(BeTrue())
				})
				It("ends every op on every such version", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.prepared(ctx, "crash", "tx-2", rgwcls.OpAdd)
					w.prepared(ctx, "crash2", "tx-3", rgwcls.OpAdd)
					w.later(old)
					freed(ctx)
					Expect(entries("crash") || entries("crash2")).To(BeFalse())
				})
				It("ends none when one is younger", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.later(old)
					w.prepared(ctx, "crash2", "tx-2", rgwcls.OpAdd)
					kept(ctx)
					Expect(entries("crash") && entries("crash2")).To(BeTrue())
				})
				It("frees the parts beside a removal as old, and leaves its op", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpDel)
					w.later(old)
					freed(ctx)
					Expect(entries("crash")).To(BeTrue())
				})
				It("keeps the parts beside a younger removal", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpDel)
					w.later(young)
					kept(ctx)
				})
				It("keeps the parts beside a write and a removal of one version, as the removal's op keeps the entry a link needs", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.prepared(ctx, "crash", "tx-2", rgwcls.OpDel)
					w.later(old)
					kept(ctx)
				})
				for what, change := range map[string]func(*rgwcls.DirEntry){
					"exists":       func(en *rgwcls.DirEntry) { en.Exists = true },
					"has an epoch": func(en *rgwcls.DirEntry) { en.VersionedEpoch = 2 },
				} {
					It("keeps the parts beside an old op on an entry without its head that "+what, func(ctx SpecContext) {
						w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
						en, ok := w.entry("crash")
						Expect(ok).To(BeTrue())
						change(&en)
						w.c.Object(rookIndexPool, "", indexShardOID(w.rec, "k")).Omap[rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "crash"}, false)] = encodeAt(en, rel)
						w.later(old)
						kept(ctx)
						Expect(entries("crash")).To(BeTrue())
					})
				}
				It("keeps the parts beside an old op on a version with a head, its entry not completed", func(ctx SpecContext) {
					w.putOver(ctx, "v0")
					w.putOver(ctx, "v3")
					delete(w.c.Object(rookIndexPool, "", indexShardOID(w.rec, "k")).Omap, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v0"}, false))
					w.prepared(ctx, "v0", "tx-1", rgwcls.OpAdd)
					w.later(old)
					kept(ctx)
					Expect(entries("v0")).To(BeTrue())
				})
				It("keeps the parts beside an old op on the null version, whose head needs no link", func(ctx SpecContext) {
					w.prepared(ctx, "", "tx-1", rgwcls.OpAdd)
					w.later(old)
					for _, listing := range []string{"/plain", "/plain?versions"} {
						Expect(w.send(ctx, http.MethodGet, listing, "").Code).To(Equal(http.StatusOK))
					}
					settle(w.s)
					Expect(entries("")).To(BeTrue(), "no listing reads the entry it is on")
					kept(ctx)
				})
				It("keeps the parts when the entry changes under the end of its op", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.later(old)
					s, ac := w.gateway(ctx)
					ac.set(onFirstMatching(cancels("tx-1"), func(send sendFunc) (uint64, error) {
						w.prepared(ctx, "crash", "tx-2", rgwcls.OpAdd)
						return send()
					}))
					Expect(s.Abort(ctx, w.up)).To(Succeed())
					settle(s)
					Expect(w.dataLeft(ctx)).To(ContainElement(HaveSuffix(w.up.ID + ".1")))
				})
				It("keeps the parts when another write of the version begins between the ends of two", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.prepared(ctx, "crash", "tx-2", rgwcls.OpAdd)
					w.later(old)
					s, ac := w.gateway(ctx)
					ac.set(onFirstMatching(cancels("tx-1"), func(send sendFunc) (uint64, error) {
						ver, err := send()
						w.prepared(ctx, "crash", "tx-3", rgwcls.OpAdd)
						return ver, err
					}))
					Expect(s.Abort(ctx, w.up)).To(Succeed())
					settle(s)
					Expect(w.dataLeft(ctx)).To(ContainElement(HaveSuffix(w.up.ID + ".1")))
				})
				It("takes the tag timeout of the shard's header", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					o := w.c.Object(rookIndexPool, "", indexShardOID(w.rec, "k"))
					h := rgwcls.DecodeDirHeader(denc.NewDecoder(o.OmapHdr))
					h.TagTimeout = 600
					o.OmapHdr = encode(h)
					w.later(10 * time.Minute)
					kept(ctx)
				})
				for _, replay := range []bool{false, true} {
					It(fmt.Sprintf("goes by the op's age for a part that v1, linked, does not name, in a replay: %v", replay), func(ctx SpecContext) {
						for _, age := range []time.Duration{young, old} {
							w = newUnlinkedWorld(ctx, rel, "bucket_link_olh")
							Expect(w.s.SetOLHForTest(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "v1"}, driver.OLHLink{})).To(Succeed())
							w.put(ctx, w.up, 3, 100) // under the upload's own prefix, which v1 names
							settle(w.s)
							had := w.state().data
							w.put(ctx, w.up, 3, 100)
							settle(w.s)
							third := slices.DeleteFunc(w.state().data, func(oid string) bool { return slices.Contains(had, oid) })
							Expect(third).To(HaveLen(1))
							w.later(2 * time.Hour)
							w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
							w.later(age)
							if replay {
								Expect(w.complete(ctx, w.up, w.parts...)).To(Succeed())
							} else {
								Expect(w.s.Abort(ctx, w.up)).To(Succeed())
							}
							w.whole(ctx, "v1")
							Expect(slices.Contains(w.dataLeft(ctx), third[0])).To(Equal(age == young))
						}
					})
				}
				It("answers the error of a cancel that fails, with the upload whole", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.later(old)
					s, ac := w.gateway(ctx)
					ac.set(onFirstMatching(cancels("tx-1"), failWith(syscall.EIO)))
					Expect(s.Abort(ctx, w.up)).NotTo(Succeed())
					settle(s)
					Expect(w.dataLeft(ctx)).To(ContainElement(HaveSuffix(w.up.ID + ".1")))
					w.later(time.Hour)
					freed(ctx)
				})
			})

			// The completion's gateway pauses between its index prepare and its
			// head write until its lock lapsed and its op is past the tag
			// timeout, and goes on once the abort is done.
			It("ends a completion that stalled past its lock, which then links no version over the freed parts", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				restore, aborted := w.asRadosgw(), false
				w.c.BeforeWrite(testDataPool, "", w.headOID("v2"), func(*fakerados.Object) {
					w.c.BeforeWrite(testDataPool, "", w.headOID("v2"), nil)
					restore()
					w.later(11 * time.Minute)
					en, ok := w.entry("v2")
					Expect(ok).To(BeTrue())
					Expect(en.PendingMap).To(HaveLen(1))
					Expect(w.s.Abort(ctx, w.up)).To(Succeed())
					aborted = true
				})
				u := *w.up
				u.Key.Instance = "v2"
				err := w.complete(ctx, &u, w.parts...)
				Expect(aborted).To(BeTrue())
				Expect(err).To(HaveOccurred(), "it is not acknowledged")
				_, ok := w.entry("v2")
				Expect(ok).To(BeFalse())
				Expect(w.dataLeft(ctx)).NotTo(ContainElement(ContainSubstring(w.up.ID)))
				st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Key.Instance).To(Equal("base"))
				Expect(w.send(ctx, http.MethodGet, "/plain?versions", "").Body.String()).NotTo(ContainSubstring("v2"))
			})

			// v1 is the key's first version, its link timed out: no link of the key
			// landed, so its index has no OLH entry.
			firstVersion := func(ctx context.Context, link func(send sendFunc) (uint64, error)) *unlinkedWorld {
				GinkgoHelper()
				w := &unlinkedWorld{partWorld: newPartWorld(ctx, rel, nil), rel: rel}
				w.rec.Info.Flags |= meta.BucketVersioned
				Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
				w.start(ctx)
				s, ac := w.gateway(ctx)
				ac.set(onFirst("bucket_link_olh", link))
				u := *w.up
				u.Key.Instance = "v1"
				Expect(s.Complete(ctx, &u, w.parts)).Error().To(MatchError(op.ErrRequestTimedOut))
				settle(s)
				driver.WaitQuotaRefreshesForTest(s)
				Expect(w.head("v1")).NotTo(BeNil())
				return w
			}
			It("frees everything when v1 is the first version of its key, once its link's modification expired", func(ctx SpecContext) {
				w := firstVersion(ctx, failWith(syscall.ETIMEDOUT))
				w.later(59 * time.Minute)
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrInternalError), "the link may still land")
				Expect(w.head("v1")).NotTo(BeNil())
				w.later(2 * time.Minute)
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				w.unlinkedGone()
				Expect(w.c.Object(extraPoolName, "", w.mOID)).To(BeNil())
				Expect(w.dataLeft(ctx)).To(BeEmpty())
				Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusNoContent))
			})
			It("changes nothing while the key's OLH entry is not its head's", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.c.Object(testDataPool, "", w.headOID("")).Xattrs[meta.AttrOLHIDTag] = []byte("another")
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrInternalError))
				Expect(w.head("v1")).NotTo(BeNil())
				Expect(w.c.Object(extraPoolName, "", w.mOID)).NotTo(BeNil())
			})
			It("keeps an upload whose first version's OLH entry cannot be read", func(ctx SpecContext) {
				w := firstVersion(ctx, failWith(syscall.ETIMEDOUT))
				w.later(2 * time.Hour)
				s, ac := w.gateway(ctx)
				log := false
				ac.setBeforeRead(func(o *radosclient.ReadOp) {
					if log {
						ac.setBeforeRead(nil)
						w.c.FailNextRead(rookIndexPool, "", indexShardOID(w.rec, "k"), syscall.EIO)
					}
					log = callsMethod(o.Steps(), "bucket_read_olh_log")
				})
				Expect(s.Abort(ctx, w.up)).NotTo(Succeed())
				Expect(w.head("v1")).NotTo(BeNil())
				Expect(w.c.Object(extraPoolName, "", w.mOID)).NotTo(BeNil())
			})
			// The timed out link lands before each op of the abort in turn.
			It("links or removes the first version of a key whose link lands late", func(ctx SpecContext) {
				ends := map[bool]int{}
				for k := int64(1); ; k++ {
					var late sendFunc
					w := firstVersion(ctx, func(send sendFunc) (uint64, error) {
						late = send
						return failWith(syscall.ETIMEDOUT)(send)
					})
					w.later(2 * time.Hour)
					s, ac := w.gateway(ctx)
					var (
						ops  atomic.Int64
						once sync.Once
						lerr error
					)
					land := func() { once.Do(func() { _, lerr = late() }) }
					ac.setBeforeRead(func(*radosclient.ReadOp) {
						if ops.Add(1) == k {
							land()
						}
					})
					ac.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if ops.Add(1) == k {
							land()
						}
						return send()
					})
					_ = s.Abort(ctx, w.up) //nolint:errcheck // whatever it answers, the version is whole or gone
					settle(s)
					driver.WaitQuotaRefreshesForTest(s)
					tried := ops.Load()
					land()
					ends[lerr == nil]++
					if lerr == nil {
						w.whole(ctx, "v1")
					} else {
						Expect(lerr).To(MatchError(radosclient.ErrNotFound), "op %d", k)
						w.unlinkedGone()
					}
					Expect(strings.Contains(w.send(ctx, http.MethodGet, "/plain?versions", "").Body.String(), "<VersionId>v1<")).To(Equal(lerr == nil), "op %d", k)
					if tried < k {
						break
					}
				}
				Expect(ends[true]).To(BeNumerically(">", 5))
				Expect(ends[false]).To(BeNumerically(">", 2))
			})

			// A write of the key that pauses between its index prepare and its head
			// write until an abort of the upload has ended its op.
			Describe("beside a live write whose op it ended", func() {
				var (
					w      *unlinkedWorld
					s      *driver.Store
					ac     *aroundCluster
					key    meta.ObjKey
					put    op.PutParams
					paused func(during func()) func(*radosclient.WriteOp, sendFunc) (uint64, error)
				)
				BeforeEach(func(ctx SpecContext) {
					key = meta.ObjKey{Name: "k", Instance: "live"}
					put = op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1}
					w = newUnlinkedWorld(ctx, rel, "bucket_link_olh")
					s, ac = w.gateway(ctx)
					paused = func(during func()) func(*radosclient.WriteOp, sendFunc) (uint64, error) {
						return onFirstMatching(func(o *radosclient.WriteOp) bool {
							return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
								x, ok := st.(*radosclient.SetXattrStep)
								return ok && x.Name == meta.AttrIDTag
							})
						}, func(send sendFunc) (uint64, error) {
							driver.WaitQuotaRefreshesForTest(s)
							during()
							return send()
						})
					}
				})
				aborted := func(ctx context.Context) func() {
					return func() {
						w.later(old)
						Expect(w.s.Abort(ctx, w.up)).To(Succeed())
					}
				}
				refused := func(err error) {
					GinkgoHelper()
					settle(s)
					Expect(err).To(MatchError(op.ErrSlowDown))
					Expect(w.head("live")).To(BeNil())
					_, ok := w.entry("live")
					Expect(ok).To(BeFalse())
				}
				It("answers a PutObject 503 SlowDown, and the same request again succeeds", func(ctx SpecContext) {
					ac.set(paused(aborted(ctx)))
					_, err := s.PutObject(ctx, w.rec, key, strings.NewReader("x"), put)
					refused(err)
					_, err = s.PutObject(ctx, w.rec, key, strings.NewReader("x"), put)
					Expect(err).NotTo(HaveOccurred())
				})
				It("answers a CopyObject so", func(ctx SpecContext) {
					src, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "base"})
					Expect(err).NotTo(HaveOccurred())
					ac.set(paused(aborted(ctx)))
					_, err = s.CopyObject(ctx, src, w.rec, key, op.CopyParams{Attrs: attrsWithACL(aliceOwner)})
					refused(err)
					_, err = s.CopyObject(ctx, src, w.rec, key, op.CopyParams{Attrs: attrsWithACL(aliceOwner)})
					Expect(err).NotTo(HaveOccurred())
				})
				It("answers another upload's CompleteMultipartUpload so", func(ctx SpecContext) {
					u := *w.create(ctx)
					etag := w.put(ctx, &u, 1, 100)
					settle(w.s)
					u.Key.Instance = "live"
					ac.set(paused(aborted(ctx)))
					_, err := s.Complete(ctx, &u, []op.CompletePart{{Number: 1, ETag: etag}})
					refused(err)
				})
				It("keeps the answer of an index completion refused for another cause", func(ctx SpecContext) {
					ac.set(onFirst("bucket_complete_op", failWith(syscall.EINVAL)))
					_, err := s.PutObject(ctx, w.rec, key, strings.NewReader("x"), put)
					settle(s)
					Expect(err).To(MatchError(op.ErrInvalidArgument), "the same request again would meet it again")
				})
				It("answers 500 when it cannot tell the cause", func(ctx SpecContext) {
					ac.set(onFirst("bucket_complete_op", func(send sendFunc) (uint64, error) {
						w.c.FailNextRead(rookIndexPool, "", indexShardOID(w.rec, "k"), syscall.ETIMEDOUT)
						return failWith(syscall.EINVAL)(send)
					}))
					_, err := s.PutObject(ctx, w.rec, key, strings.NewReader("x"), put)
					settle(s)
					Expect(err).To(MatchError(op.ErrInternalError))
					Expect(err).NotTo(MatchError(radosclient.ErrTimedOut), "which would say the head may be unwritten")
				})
			})

			// The same completion's head landing in the middle of the abort, before
			// each of its reads and writes in turn: the abort frees the parts only
			// once it ended the version's index op.
			for _, stalled := range []struct {
				how   string
				pause time.Duration
			}{{"within the tag timeout", time.Minute}, {"past it", 11 * time.Minute}} {
				It("keeps the parts or ends the op of a version whose head lands at any point of the abort, its op "+stalled.how, func(ctx SpecContext) {
					ends := map[bool]int{}
					for k := int64(1); ; k++ {
						w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
						named, restore := w.stripes(ctx, "v1"), w.asRadosgw()
						late, _ := w.gateway(ctx)
						paused, resume, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
						w.c.BeforeWrite(testDataPool, "", w.headOID("v2"), func(*fakerados.Object) {
							w.c.BeforeWrite(testDataPool, "", w.headOID("v2"), nil)
							close(paused)
							<-resume
						})
						v2, parts := *w.up, w.parts
						v2.Key.Instance = "v2"
						go func() {
							_, err := late.Complete(ctx, &v2, parts)
							done <- err
						}()
						Eventually(ctx, paused).Should(BeClosed())
						restore()
						delete(w.c.Object(extraPoolName, "", w.mOID).Xattrs, "lock.RGWCompleteMultipart") // broken, or lapsed
						driver.WaitQuotaRefreshesForTest(late)
						w.clock.Advance(stalled.pause)

						s, ac := w.gateway(ctx)
						var (
							ops  atomic.Int64
							once sync.Once
							err2 error
						)
						goOn := func() { once.Do(func() { close(resume); err2 = <-done }) }
						ac.setBeforeRead(func(*radosclient.ReadOp) {
							if ops.Add(1) == k {
								goOn()
							}
						})
						ac.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
							if ops.Add(1) == k {
								goOn()
							}
							return send()
						})
						_ = s.Abort(ctx, w.up) //nolint:errcheck // whatever it answers, the op or the parts stand
						settle(s)
						tried := ops.Load()
						goOn()
						settle(late)
						Expect(err2).To(HaveOccurred(), "its upload is gone, or another's")
						en, _ := w.entry("v2")
						left := w.dataLeft(ctx)
						kept := !slices.ContainsFunc(named, func(oid string) bool { return !slices.Contains(left, oid) })
						Expect(kept || len(en.PendingMap) == 0).To(BeTrue(), "op %d: parts freed under a version's op", k)
						ends[kept]++
						if tried < k {
							break
						}
					}
					Expect(ends[true]).To(BeNumerically(">", 5))
					if stalled.pause > old {
						Expect(ends[false]).To(BeNumerically(">", 5))
					} else {
						Expect(ends[false]).To(BeZero())
					}
				})
			}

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
			It("ends an upload after one abort stopped before the head's removal and the next one after its prepare", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				stops := func(match func(*radosclient.WriteOp) bool, sent bool) {
					s, ac := w.gateway(ctx)
					stopped := false
					ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if stopped {
							return failWith(syscall.EIO)(send)
						}
						if stopped = match(o); stopped && !sent {
							return failWith(syscall.EIO)(send)
						}
						return send()
					})
					Expect(s.Abort(ctx, w.up)).NotTo(Succeed())
					settle(s)
					Expect(stopped).To(BeTrue())
					w.later(2 * time.Hour)
				}
				stops(func(o *radosclient.WriteOp) bool { return callsMethod(o.Steps(), "obj_remove") }, false)
				Expect(w.head("v1")).NotTo(BeNil())
				_, ok := w.entry("v1")
				Expect(ok).To(BeFalse())
				stops(func(o *radosclient.WriteOp) bool { return callsMethod(o.Steps(), "bucket_prepare_op") }, true)
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				w.unlinkedGone()
				Expect(w.dataLeft(ctx)).To(BeEmpty())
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
