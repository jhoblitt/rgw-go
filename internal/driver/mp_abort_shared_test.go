//go:build integration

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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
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
	// made is the instance radosgw gave each version that a spec names.
	made map[string]string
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
	w := &unlinkedWorld{partWorld: newPartWorld(ctx, rel, nil), rel: rel, made: map[string]string{}}
	w.rec.Info.Flags |= meta.BucketVersioned
	Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
	if stop == "bucket_link_olh" {
		w.putOver(ctx, "base")
	}
	w.start(ctx)
	before(w)

	gateway, tap := w.gateway(ctx)
	tap.On(cephtap.Calls(stop)).Refuse(cephtap.ETIMEDOUT)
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

// id is the instance of the version a spec names instance.
func (w *unlinkedWorld) id(instance string) string { return cmp.Or(w.made[instance], instance) }

func (w *unlinkedWorld) headOID(instance string) string {
	if instance == "" {
		return w.rec.Info.Bucket.Marker + "_k"
	}
	return w.rec.Info.Bucket.Marker + "__:" + w.id(instance) + "_k"
}

func (w *unlinkedWorld) head(instance string) *cephstate.Object {
	return w.c.Object(testDataPool, "", w.headOID(instance))
}

func (w *unlinkedWorld) entry(instance string) (rgwcls.DirEntry, bool) {
	return w.c.InstanceEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), rgwcls.ObjKey{Name: "k", Instance: w.id(instance)})
}

// radosgwCompletes has a radosgw complete the upload as the version that the
// spec names instance, and die before it removes the meta object.
func (w *unlinkedWorld) radosgwCompletes(ctx context.Context, instance string) {
	GinkgoHelper()
	w.made[instance] = w.radosgw(ctx).completesAndDies(ctx, w.up, w.parts...)
	w.later(time.Hour)
}

// radosgwStalls has a radosgw complete the upload as the version that the spec
// names instance, and returns with it held before it writes the head.
func (w *unlinkedWorld) radosgwStalls(ctx context.Context, instance string) *stall {
	GinkgoHelper()
	s := w.radosgw(ctx).stalls(ctx, w.up, w.parts...)
	w.made[instance] = s.instance
	return s
}

// whole expects the version instance to have every object its manifest names,
// once the GC has run.
func (w *unlinkedWorld) whole(ctx context.Context, instance string) {
	GinkgoHelper()
	w.later(3 * time.Hour)
	w.collect(ctx)
	st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: cmp.Or(w.id(instance), meta.NullInstance)})
	Expect(err).NotTo(HaveOccurred())
	Expect(st.Exists).To(BeTrue())
	Expect(slices.Collect(maps.Keys(w.c.Objects(testDataPool, "")))).To(ContainElements(w.stripes(ctx, instance)), "the objects %q names", instance)
}

// stripes is the objects the version instance's manifest names.
func (w *unlinkedWorld) stripes(ctx context.Context, instance string) []string {
	GinkgoHelper()
	st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: cmp.Or(w.id(instance), meta.NullInstance)})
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
		w.c.CopyShard(rookIndexPool, "", w.rec.Info.IndexShardOID(w.rec.Info.Layout.Current, i), next.Info.IndexShardOID(next.Info.Layout.Current, i))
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

// gateway is another store over the world's site, with a client of its own. The
// spec picks what it sends from the Tap; a pick of w.c's takes none of it.
func (w *unlinkedWorld) gateway(ctx context.Context) (*driver.Store, *cephtap.Tap) {
	GinkgoHelper()
	s, tap := w.own(ctx, nil)
	s.SetHoldWaitForTest(time.Microsecond)
	return s, tap
}

// requests matches the reads and the writes of objects.
var requests = cephtap.Is(cephtap.KindRead, cephtap.KindWrite)

// start starts the upload and sends its two parts.
func (w *unlinkedWorld) start(ctx context.Context) {
	GinkgoHelper()
	w.up = w.create(ctx)
	w.mOID = metaOID(w.rec, "k", w.up.ID)
	w.parts = []op.CompletePart{{Number: 1, ETag: w.put(ctx, w.up, 1, sharedPart)}, {Number: 2, ETag: w.put(ctx, w.up, 2, 100)}}
	settle(w.s)
}

// abortStopped aborts the upload on a gateway that stops at its k-th write,
// whatever it answers, and reports how many it tried, k at most. Two hours
// then pass.
func (w *unlinkedWorld) abortStopped(ctx context.Context, k int) int {
	GinkgoHelper()
	s, tap := w.gateway(ctx)
	failed := tap.On(cephtap.Writes).Skip(k - 1).Every().MayTakeNone().Refuse(cephtap.EIO)
	_ = s.Abort(ctx, w.up) //nolint:errcheck // the caller judges what it left
	settle(s)
	driver.WaitQuotaRefreshesForTest(s)
	w.later(2 * time.Hour)
	return min(k-1+failed.Hits(), k)
}

// cancels matches the write op that cancels the index op tag.
func cancels(tag string) cephtap.Match {
	return cephtap.Step(func(x *radosclient.ExecStep) bool {
		return x.Method == "bucket_complete_op" && rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)).Tag == tag
	})
}

var _ = Describe("an abort of an upload whose recorded version was never linked", cephtest.CheckCluster, func() {
	const old, young = 121 * time.Second, 120 * time.Second
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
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
					named := w.stripes(ctx, "v1")
					v2 := w.radosgwStalls(ctx, "v2")
					// its lock lapsed
					w.dropAttrs(w.mOID, uploadLock)
					if repeated {
						writes := 0
						w.c.BeforeWrite(extraPoolName, "", w.mOID, func(*cephstate.Object) {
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
					Expect(w.dataLeft(ctx)).To(ContainElements(named), "the parts v2 was to name")
					Expect(v2.ends(ctx)).To(Succeed(), "a radosgw does not look at its lock again")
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
			// A completion prepares its index op before it writes its head. One
			// that lands between the abort's two reads is seen in this order alone.
			It("reads the index entries of its key before the head of another version", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				w.putOver(ctx, "v0")
				s, tap := w.gateway(ctx)
				var mu sync.Mutex
				var reads []string
				tap.Before(func(_ context.Context, o cephtap.Op) {
					mu.Lock()
					defer mu.Unlock()
					switch o.OID {
					case w.headOID("v0"):
						reads = append(reads, "head")
					case indexShardOID(w.rec, "k"):
						reads = append(reads, "index")
					}
				}, cephtap.Reads)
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
				w.c.Edit(extraPoolName, "", w.mOID, func(o *cephstate.Object) { o.Omap["part.00000002"] = second })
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
						w.c.PutEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "crash"}, false), en)
						w.later(old)
						kept(ctx)
						Expect(entries("crash")).To(BeTrue())
					})
				}
				It("keeps the parts beside an old op on a version with a head, its entry not completed", func(ctx SpecContext) {
					w.putOver(ctx, "v0")
					w.putOver(ctx, "v3")
					w.c.RemoveEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v0"}, false))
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
					s, tap := w.gateway(ctx)
					tap.On(cancels("tx-1")).Before(func(context.Context, cephtap.Op) { w.prepared(ctx, "crash", "tx-2", rgwcls.OpAdd) }).Send()
					Expect(s.Abort(ctx, w.up)).To(Succeed())
					settle(s)
					Expect(w.dataLeft(ctx)).To(ContainElement(HaveSuffix(w.up.ID + ".1")))
				})
				It("keeps the parts when another write of the version begins between the ends of two", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.prepared(ctx, "crash", "tx-2", rgwcls.OpAdd)
					w.later(old)
					s, tap := w.gateway(ctx)
					tap.On(cancels("tx-1")).After(func(context.Context, cephtap.Op) { w.prepared(ctx, "crash", "tx-3", rgwcls.OpAdd) }).Send()
					Expect(s.Abort(ctx, w.up)).To(Succeed())
					settle(s)
					Expect(w.dataLeft(ctx)).To(ContainElement(HaveSuffix(w.up.ID + ".1")))
				})
				It("takes the tag timeout of the shard's header", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.c.Apply(rookIndexPool, "", indexShardOID(w.rec, "k"), func(o *radosclient.WriteOp, r denc.Release) { rgwcls.BucketSetTagTimeout(o, 600, r) })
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
							end, refused := func() error { return w.s.Abort(ctx, w.up) }, op.ErrServiceUnavailable
							if replay {
								end, refused = func() error { return w.complete(ctx, w.up, w.parts...) }, op.ErrCompletionInProgress
							}
							if age == young {
								Expect(end()).To(MatchError(refused))
							} else {
								Expect(end()).To(Succeed())
							}
							w.whole(ctx, "v1")
							Expect(slices.Contains(w.dataLeft(ctx), third[0])).To(Equal(age == young))
						}
					})
				}
				It("answers the error of a cancel that fails, with the upload whole", func(ctx SpecContext) {
					w.prepared(ctx, "crash", "tx-1", rgwcls.OpAdd)
					w.later(old)
					s, tap := w.gateway(ctx)
					tap.On(cancels("tx-1")).Refuse(cephtap.EIO)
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
				v2 := w.radosgwStalls(ctx, "v2")
				w.later(11 * time.Minute)
				en, ok := w.entry("v2")
				Expect(ok).To(BeTrue())
				Expect(en.PendingMap).To(HaveLen(1))
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				Expect(v2.ends(ctx)).To(HaveOccurred(), "it is not acknowledged")
				_, ok = w.entry("v2")
				Expect(ok).To(BeFalse())
				Expect(w.dataLeft(ctx)).NotTo(ContainElement(ContainSubstring(w.up.ID)))
				st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Key.Instance).To(Equal("base"))
				Expect(w.send(ctx, http.MethodGet, "/plain?versions", "").Body.String()).NotTo(ContainSubstring(w.id("v2")))
			})

			// v1 is the key's first version, its link timed out: no link of the key
			// landed, so its index has no OLH entry.
			firstVersion := func(ctx context.Context, link func(p cephtap.Pick)) *unlinkedWorld {
				GinkgoHelper()
				w := &unlinkedWorld{partWorld: newPartWorld(ctx, rel, nil), rel: rel, made: map[string]string{}}
				w.rec.Info.Flags |= meta.BucketVersioned
				Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
				w.start(ctx)
				s, tap := w.gateway(ctx)
				link(tap.On(cephtap.Calls("bucket_link_olh")))
				u := *w.up
				u.Key.Instance = "v1"
				Expect(s.Complete(ctx, &u, w.parts)).Error().To(MatchError(op.ErrRequestTimedOut))
				settle(s)
				driver.WaitQuotaRefreshesForTest(s)
				Expect(w.head("v1")).NotTo(BeNil())
				return w
			}
			It("frees everything when v1 is the first version of its key, once its link's modification expired", func(ctx SpecContext) {
				w := firstVersion(ctx, func(p cephtap.Pick) { p.Refuse(cephtap.ETIMEDOUT) })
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
				w.c.Edit(testDataPool, "", w.headOID(""), func(o *cephstate.Object) { o.Xattrs[meta.AttrOLHIDTag] = []byte("another") })
				Expect(w.s.Abort(ctx, w.up)).To(MatchError(op.ErrInternalError))
				Expect(w.head("v1")).NotTo(BeNil())
				Expect(w.c.Object(extraPoolName, "", w.mOID)).NotTo(BeNil())
			})
			It("keeps an upload whose first version's OLH entry cannot be read", func(ctx SpecContext) {
				w := firstVersion(ctx, func(p cephtap.Pick) { p.Refuse(cephtap.ETIMEDOUT) })
				w.later(2 * time.Hour)
				s, tap := w.gateway(ctx)
				tap.On(cephtap.Reads, cephtap.Calls("bucket_read_olh_log")).After(func(context.Context, cephtap.Op) {
					tap.On(cephtap.Reads, w.c.At(rookIndexPool, "", indexShardOID(w.rec, "k"))).Refuse(cephtap.EIO)
				}).Send()
				Expect(s.Abort(ctx, w.up)).NotTo(Succeed())
				Expect(w.head("v1")).NotTo(BeNil())
				Expect(w.c.Object(extraPoolName, "", w.mOID)).NotTo(BeNil())
			})
			// The timed out link lands before each op of the abort in turn.
			for _, turn := range turns(8) {
				It("links or removes the first version of a key whose link lands late"+turn.name, func(ctx SpecContext) {
					ends := map[bool]int{}
					for k := int64(turn.first); ; k += int64(turn.step) {
						var late *cephtap.Late
						w := firstVersion(ctx, func(p cephtap.Pick) { late = p.SendLate() })
						w.later(2 * time.Hour)
						s, tap := w.gateway(ctx)
						var (
							ops  atomic.Int64
							once sync.Once
							lerr error
						)
						land := func() { once.Do(func() { _, lerr = late.Send(ctx) }) }
						tap.Before(func(context.Context, cephtap.Op) {
							if ops.Add(1) == k {
								land()
							}
						}, requests)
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
					Expect(ends).To(HaveLen(2), "both ends")
				})
			}

			// A write of the key that pauses between its index prepare and its head
			// write until an abort of the upload has ended its op.
			Describe("beside a live write whose op it ended", func() {
				var (
					w      *unlinkedWorld
					s      *driver.Store
					tap    *cephtap.Tap
					key    meta.ObjKey
					put    op.PutParams
					paused func(during func())
				)
				BeforeEach(func(ctx SpecContext) {
					key = meta.ObjKey{Name: "k", Instance: "live"}
					put = op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1}
					w = newUnlinkedWorld(ctx, rel, "bucket_link_olh")
					s, tap = w.gateway(ctx)
					paused = func(during func()) {
						tap.On(cephtap.Writes, cephtap.Step(func(x *radosclient.SetXattrStep) bool { return x.Name == meta.AttrIDTag })).
							Before(func(context.Context, cephtap.Op) {
								driver.WaitQuotaRefreshesForTest(s)
								during()
							}).Send()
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
				// invalid has Ceph answer EINVAL to the write's index completion,
				// as it does to one whose tag is not on the entry: the tag is off
				// it as the completion arrives, and on it again when the gateway
				// hears. then runs with the answer on its way.
				invalid := func(then func()) {
					oid, name := indexShardOID(w.rec, "k"), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "live"}, false)
					var pending rgwcls.DirEntry
					tap.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
						var ok bool
						pending, ok = w.c.Entry(rookIndexPool, "", oid, name)
						Expect(ok).To(BeTrue())
						Expect(pending.PendingMap).To(HaveLen(1))
						ended := pending
						ended.PendingMap = nil
						w.c.PutEntry(rookIndexPool, "", oid, name, ended)
					}).After(func(_ context.Context, o cephtap.Op) {
						Expect(o.Err).To(MatchError(radosclient.ErrInvalid))
						w.c.PutEntry(rookIndexPool, "", oid, name, pending)
						then()
					}).Send()
				}
				It("answers a PutObject 503 SlowDown, and the same request again succeeds", func(ctx SpecContext) {
					paused(aborted(ctx))
					_, err := s.PutObject(ctx, w.rec, key, strings.NewReader("x"), put)
					refused(err)
					_, err = s.PutObject(ctx, w.rec, key, strings.NewReader("x"), put)
					Expect(err).NotTo(HaveOccurred())
				})
				It("answers a CopyObject so", func(ctx SpecContext) {
					src, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "base"})
					Expect(err).NotTo(HaveOccurred())
					paused(aborted(ctx))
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
					paused(aborted(ctx))
					_, err := s.Complete(ctx, &u, []op.CompletePart{{Number: 1, ETag: etag}})
					refused(err)
				})
				It("keeps the answer of an index completion refused for another cause", func(ctx SpecContext) {
					invalid(func() {})
					_, err := s.PutObject(ctx, w.rec, key, strings.NewReader("x"), put)
					settle(s)
					Expect(err).To(MatchError(op.ErrInvalidArgument), "the same request again would meet it again")
				})
				It("answers 500 when it cannot tell the cause", func(ctx SpecContext) {
					invalid(func() {
						tap.On(cephtap.Reads, w.c.At(rookIndexPool, "", indexShardOID(w.rec, "k"))).Refuse(cephtap.ETIMEDOUT)
					})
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
				for _, turn := range turns(10) {
					It("keeps the parts or ends the op of a version whose head lands at any point of the abort, its op "+stalled.how+turn.name, func(ctx SpecContext) {
						ends := map[bool]int{}
						for k := int64(turn.first); ; k += int64(turn.step) {
							w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
							named := w.stripes(ctx, "v1")
							v2 := w.radosgwStalls(ctx, "v2")
							// broken, or lapsed
							w.dropAttrs(w.mOID, uploadLock)
							w.passes(stalled.pause)

							s, tap := w.gateway(ctx)
							var ops atomic.Int64
							tap.Before(func(ctx context.Context, _ cephtap.Op) {
								if ops.Add(1) == k {
									_ = v2.ends(ctx) //nolint:errcheck // whatever it answers, the op or the parts stand
								}
							}, requests)
							_ = s.Abort(ctx, w.up) //nolint:errcheck // whatever it answers, the op or the parts stand
							settle(s)
							tried := ops.Load()
							answer := v2.ends(ctx)
							en, _ := w.entry("v2")
							left := w.dataLeft(ctx)
							kept := !slices.ContainsFunc(named, func(oid string) bool { return !slices.Contains(left, oid) })
							Expect(kept || len(en.PendingMap) == 0).To(BeTrue(), "op %d: parts freed under a version's op", k)
							if answer == nil {
								w.whole(ctx, "v2")
							}
							ends[kept]++
							if tried < k {
								break
							}
						}
						Expect(ends[true]).NotTo(BeZero())
						if stalled.pause > old {
							Expect(ends[false]).NotTo(BeZero())
						} else {
							Expect(ends[false]).To(BeZero())
						}
					})
				}
			}

			for _, turn := range turns(3) {
				It("leaves every version and the upload whole wherever it stops, and an abort repeated then ends"+turn.name, func(ctx SpecContext) {
					for k := turn.first; ; k += turn.step {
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
			}
			It("ends an upload after one abort stopped before the head's removal and the next one after its prepare", func(ctx SpecContext) {
				w := newUnlinkedWorld(ctx, rel, "bucket_link_olh")
				stops := func(method string, sent bool) {
					s, tap := w.gateway(ctx)
					var stopped atomic.Bool
					stop := func(context.Context, cephtap.Op) { stopped.Store(true) }
					if sent {
						tap.After(stop, cephtap.Writes, cephtap.Calls(method))
					} else {
						tap.Before(stop, cephtap.Writes, cephtap.Calls(method))
					}
					tap.On(cephtap.Writes, func(cephtap.Op) bool { return stopped.Load() }).Every().Refuse(cephtap.EIO)
					Expect(s.Abort(ctx, w.up)).NotTo(Succeed())
					settle(s)
					Expect(stopped.Load()).To(BeTrue())
					w.later(2 * time.Hour)
				}
				stops("obj_remove", false)
				Expect(w.head("v1")).NotTo(BeNil())
				_, ok := w.entry("v1")
				Expect(ok).To(BeFalse())
				stops("bucket_prepare_op", true)
				Expect(w.s.Abort(ctx, w.up)).To(Succeed())
				w.unlinkedGone()
				Expect(w.dataLeft(ctx)).To(BeEmpty())
			})
			for _, turn := range turns(6) {
				It("leaves an upload a radosgw can complete wherever it stops, and frees all when repeated"+turn.name, func(ctx SpecContext) {
					for k := turn.first; ; k += turn.step {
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
			}
		})
	}
})
