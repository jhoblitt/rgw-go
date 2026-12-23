package driver_test

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"strings"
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

// Every lost state here is built by the calls that cause it: a delete of k's
// last version, v1, whose OLH head removal answers EIO, and radosgw's clear
// of the index after it, over a write that linked on that head before.
var _ = Describe("a key whose olh entry a failed clear took", func() {
	const headGone = "none"
	var (
		c     *fakerados.Cluster
		ac    *aroundCluster // s's
		oc    *aroundCluster // other's
		s     *driver.Store
		other *driver.Store
		rec   *op.BucketRecord
		rel   denc.Release
		clock atomic.Int64
		shard string
		olh   string
	)
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
	fresh := func(ctx context.Context, r denc.Release, flags uint32) {
		GinkgoHelper()
		rel = r
		clock.Store(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC).UnixNano())
		c = newPutCluster()
		c.SetClock(now)
		open := func() (*aroundCluster, *driver.Store) {
			a := &aroundCluster{Cluster: c}
			st, err := driver.Open(ctx, a, conf(nil), driver.Options{Release: &r})
			Expect(err).NotTo(HaveOccurred())
			driver.SetClock(st, now)
			st.SetReshardWaitForTest(0)
			driver.SetCondSleepForTest(st, func(context.Context, time.Duration) error { return nil })
			return a, st
		}
		ac, s = open()
		oc, other = open()
		rec = testBucket(putBucketID, 11)
		rec.Info.Flags |= flags
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
		olh = olhHeadOID(version(""))
	}
	AfterEach(func() {
		ac.set(nil)
		oc.set(nil)
		settle(s)
		settle(other)
	})

	put := func(ctx context.Context, st *driver.Store, instance string) {
		GinkgoHelper()
		body := "body-" + instance
		_, err := st.PutObject(ctx, rec, version(instance), strings.NewReader(body), op.PutParams{
			Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: int64(len(body)), Tag: "tag-" + instance,
		})
		Expect(err).NotTo(HaveOccurred())
		settle(st)
	}
	del := func(ctx context.Context, st *driver.Store, instance string) {
		GinkgoHelper()
		_, err := st.DeleteObject(ctx, rec, version(instance), op.DeleteParams{MarkerOwner: alice})
		Expect(err).NotTo(HaveOccurred())
		settle(st)
	}
	removesOLHHead := func(o *radosclient.WriteOp) bool {
		return callsMethod(o.Steps(), "obj_check_attrs_prefix") && slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
			_, ok := st.(*radosclient.RemoveStep)
			return ok
		})
	}
	// radosgwClear sends clear_olh's clear of the index, under k's OLH tag.
	radosgwClear := func(ctx context.Context) {
		GinkgoHelper()
		w := newRGWWriter(c, s, rec, rel, "")
		w.ReadHead(ctx)
		Expect(w.ClearIndex(ctx)).To(Succeed())
		_, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeFalse(), "the clear took the olh entry")
	}
	// failClear deletes v1, the key's last version, through s. The removal of
	// the OLH head answers EIO, before runs in its place, and radosgw's clear
	// follows it.
	failClear := func(ctx context.Context, before func()) {
		GinkgoHelper()
		cleared := 0
		ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
			if removesOLHHead(o) && cleared == 0 {
				cleared++
				before()
				radosgwClear(ctx)
				return 0, &radosclient.Error{Errno: int32(syscall.EIO)}
			}
			return send()
		})
		del(ctx, s, "v1")
		ac.set(nil)
		Expect(cleared).To(Equal(1))
	}
	nothing := func() {}
	// writer is radosgw's writer of instance, at the clock's time.
	writer := func(instance string) *rgwWriter {
		w := newRGWWriter(c, s, rec, rel, instance)
		w.mtime = now()
		return w
	}
	// lostLink is the state a radosgw-shaped write of instance leaves when the
	// clear lands between its link and its read of the log.
	lostLink := func(ctx context.Context, instance string) *rgwWriter {
		GinkgoHelper()
		put(ctx, s, "v1")
		w := writer(instance)
		for _, step := range w.Steps()[:5] {
			step(ctx)
		}
		failClear(ctx, func() { w.Link(ctx) })
		w.ReadLog(ctx)
		w.Apply(ctx)
		w.Trim(ctx)
		return w
	}
	// lostAfter is the state left when a whole write, by other, lands between
	// the failed removal and the clear.
	lostAfter := func(ctx context.Context, write func()) {
		GinkgoHelper()
		put(ctx, s, "v1")
		failClear(ctx, write)
	}

	// current is the version a read of the key answers.
	current := func(ctx context.Context, st *driver.Store) string {
		GinkgoHelper()
		got, err := st.StatObject(ctx, rec, version(""))
		Expect(err).NotTo(HaveOccurred())
		switch {
		case got.DeleteMarker:
			return "DM"
		case !got.Exists:
			return headGone
		case got.Key.Instance == "":
			return "null"
		}
		return got.Key.Instance
	}
	name := func(en rgwcls.DirEntry) string {
		switch {
		case en.Flags&rgwcls.FlagDeleteMarker != 0:
			return "DM"
		case en.Key.Instance == "":
			return "null"
		}
		return en.Key.Instance
	}
	listed := func() []string {
		out := []string{}
		for _, en := range c.ListEntries(rookIndexPool, "", shard, "k") {
			out = append(out, name(en))
		}
		return out
	}
	pending := func() int {
		n := 0
		if o := c.Object(testDataPool, "", olh); o != nil {
			for a := range o.Xattrs {
				if strings.HasPrefix(a, meta.AttrOLHPendingPrefix) {
					n++
				}
			}
		}
		return n
	}
	// whole checks what a key every write of which has settled looks like,
	// listing versions, the first current.
	whole := func(versions ...string) {
		GinkgoHelper()
		settle(s)
		settle(other)
		list := c.ListEntries(rookIndexPool, "", shard, "k")
		Expect(listed()).To(Equal(versions))
		for i, en := range list {
			if i == 0 {
				Expect(en.Flags&rgwcls.FlagCurrent).NotTo(BeZero(), "the current flag of %s", name(en))
			} else {
				Expect(en.Flags&rgwcls.FlagCurrent).To(BeZero(), "the current flag of %s", name(en))
				Expect(en.VersionedEpoch).To(BeNumerically("<", list[i-1].VersionedEpoch))
			}
		}
		e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue(), "the olh entry")
		Expect([]any{e.Exists, e.Key, e.DeleteMarker, len(e.PendingLog)}).To(Equal([]any{true, list[0].Key, list[0].Flags&rgwcls.FlagDeleteMarker != 0, 0}))
		Expect(e.Epoch).To(BeNumerically(">=", list[0].VersionedEpoch))
		plain, ok := c.Entry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue())
		Expect(plain.Flags&rgwcls.FlagVerMarker).NotTo(BeZero(), "the version marker")
		head := c.Object(testDataPool, "", olh)
		Expect(head).NotTo(BeNil(), "the olh head")
		info := meta.DecodeOLHInfo(denc.NewDecoder(head.Xattrs[meta.AttrOLHInfo]))
		Expect([]any{info.Target.Key.Instance, info.Removed}).To(Equal([]any{list[0].Key.Instance, e.DeleteMarker}), "olh.info")
		Expect(string(head.Xattrs[meta.AttrOLHVer])).To(Equal(strconv.FormatUint(e.Epoch, 10)), "olh.ver")
	}
	heal := func(ctx context.Context, st *driver.Store) bool {
		_, healed := st.HealOLHForTest(ctx, rec, version(""))
		return healed
	}
	indexKey := func(instance string) rgwcls.ObjKey { return rgwcls.ObjKey{Name: "k", Instance: instance} }
	// index is every omap key of the shard and its value.
	index := func() map[string][]byte { return maps.Clone(c.Object(rookIndexPool, "", shard).Omap) }

	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %s", r), func() {
			const (
				versioned = uint32(meta.BucketVersioned)
				suspended = uint32(meta.BucketVersioned | meta.BucketVersionsSuspended)
			)
			// gone checks that nothing of the key is left.
			gone := func(ctx context.Context) {
				GinkgoHelper()
				Expect(listed()).To(BeEmpty())
				Expect(c.Object(testDataPool, "", olh)).To(BeNil(), "the olh head")
				_, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeFalse(), "the olh entry")
				Expect(current(ctx, other)).To(Equal(headGone))
			}

			It("reads the version whose write answered success, its link taken, and leaves no head once it is deleted", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				lostLink(ctx, "v2")
				Expect(listed()).To(Equal([]string{"v2"}))
				Expect(pending()).To(Equal(1), "the attr the version's writer left")

				Expect(current(ctx, other)).To(Equal("v2"))
				whole("v2")
				Expect(pending()).To(BeZero(), "the repair's replay takes the attr of the link it stands for")
				del(ctx, other, "v2")
				gone(ctx)
			})

			It("repairs the key from the write whose link the clear took", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				linked, cleared, done := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var landed atomic.Bool
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					ver, err := send()
					if callsMethod(o.Steps(), "bucket_link_olh") && landed.CompareAndSwap(false, true) {
						close(linked)
						<-cleared
					}
					return ver, err
				})
				failClear(ctx, func() {
					go func() {
						defer GinkgoRecover()
						defer close(done)
						put(ctx, other, "v2")
					}()
					Eventually(ctx, linked).Should(BeClosed())
				})
				close(cleared)
				Eventually(ctx, done).Should(BeClosed())
				whole("v2")
				Expect(pending()).To(BeZero())
			})

			It("removes a version deleted by its id before any repair, a delete marker's too", func(ctx SpecContext) {
				for _, marker := range []bool{false, true} {
					for _, linkTaken := range []bool{false, true} {
						fresh(ctx, r, versioned)
						switch {
						case marker:
							lostAfter(ctx, func() { del(ctx, other, "") })
						case linkTaken:
							lostLink(ctx, "v2")
						default:
							lostAfter(ctx, func() { put(ctx, other, "v2") })
						}
						id := c.ListEntries(rookIndexPool, "", shard, "k")[0].Key.Instance
						del(ctx, other, id)
						Expect(c.Object(testDataPool, "", instanceHeadOID(version(id)))).To(BeNil())
						gone(ctx)
					}
				}
			})

			DescribeTable("lists the next write above the version the clear left without an entry",
				func(ctx SpecContext, lost func(ctx context.Context), was string) {
					for _, next := range []string{"v0", "v3", "DM"} {
						fresh(ctx, r, versioned)
						lost(ctx)
						if next == "DM" {
							del(ctx, other, "")
						} else {
							put(ctx, other, next)
						}
						whole(next, was)
						Expect(pending()).To(BeZero())
						Expect(current(ctx, other)).To(Equal(next))
					}
				},
				Entry("its link taken", func(ctx context.Context) { lostLink(ctx, "v2") }, "v2"),
				Entry("its replay done", func(ctx context.Context) { lostAfter(ctx, func() { put(ctx, other, "v2") }) }, "v2"),
				Entry("a delete marker", func(ctx context.Context) { lostAfter(ctx, func() { del(ctx, other, "") }) }, "DM"),
			)

			It("links above an olh.ver that later deletes raised, and keeps a delete marker's entry as it was", func(ctx SpecContext) {
				for _, marker := range []bool{false, true} {
					fresh(ctx, r, versioned)
					for _, v := range []string{"a", "b", "c"} {
						put(ctx, s, v)
					}
					if marker {
						del(ctx, s, "")
					} else {
						put(ctx, s, "v2")
					}
					for _, v := range []string{"a", "b", "c"} {
						del(ctx, s, v)
					}
					ver := parseVer(c.Object(testDataPool, "", olh).Xattrs[meta.AttrOLHVer])
					was := c.ListEntries(rookIndexPool, "", shard, "k")[0]
					Expect(ver).To(BeNumerically(">", was.VersionedEpoch+1))
					radosgwClear(ctx) // a clear that was slow to arrive
					clock.Add(int64(time.Minute))
					put(ctx, other, "v3")
					whole("v3", name(was))
					now := c.ListEntries(rookIndexPool, "", shard, "k")[1]
					Expect(now.VersionedEpoch).To(BeNumerically(">", ver))
					Expect(now.Meta).To(Equal(was.Meta))
				}
			})

			It("leaves a write under way at every one of its steps, on a new key, a plain object's and a versioned one's", func(ctx SpecContext) {
				for _, before := range []string{"new", "plain", "versioned"} {
					for n := range 10 {
						fresh(ctx, r, 0)
						if before == "plain" {
							put(ctx, s, "")
						}
						rec.Info.Flags |= meta.BucketVersioned
						if before == "versioned" {
							put(ctx, s, "v1")
						}
						w := writer("v2")
						for i, step := range w.Steps() {
							if i == n {
								Expect(heal(ctx, other)).To(BeFalse(), "%s, before step %d", before, n)
							}
							step(ctx)
						}
						whole(map[string][]string{"new": {"v2"}, "plain": {"v2", "null"}, "versioned": {"v2", "v1"}}[before]...)
						Expect(pending()).To(BeZero())
					}
				}
			})

			It("leaves a write that linked on the head of a deleted version to its own replay", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				w := writer("v2")
				for _, step := range w.Steps()[:5] {
					step(ctx)
				}
				del(ctx, s, "v1")
				w.Link(ctx)
				before := index()
				Expect(heal(ctx, other)).To(BeFalse())
				Expect(index()).To(Equal(before))
				Expect(current(ctx, other)).To(Equal("v2"))
				whole("v2")
			})

			It("leaves a key that has its olh entry and not its version marker", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				w := writer("v2")
				for _, step := range w.Steps()[:5] {
					step(ctx)
				}
				del(ctx, s, "v1")
				w.Link(ctx)
				delete(c.Object(rookIndexPool, "", shard).Omap, "k")
				Expect(heal(ctx, other)).To(BeFalse())
			})

			It("carries out radosgw's delete of the version though its next PUT made the entry name another", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				for _, v := range []string{"a", "b", "c", "v2"} {
					put(ctx, s, v)
				}
				for _, v := range []string{"a", "b", "c"} {
					del(ctx, s, v)
				}
				radosgwClear(ctx)
				for _, step := range writer("v2").DeleteSteps()[:3] {
					step(ctx)
				}
				w := writer("v3")
				for _, step := range w.Steps()[:6] {
					step(ctx)
				}
				current(ctx, other)
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil())
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).NotTo(BeNil())
			})

			// passedOver is a whole radosgw write of instance whose link the head's
			// olh.ver passed over, its pending attr expired since.
			passedOver := func(ctx context.Context, instance string) {
				GinkgoHelper()
				w := writer(instance)
				w.Run(ctx)
				delete(c.Object(testDataPool, "", olh).Xattrs, meta.AttrOLHPendingPrefix+w.opTag)
				Expect(c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch).To(BeEquivalentTo(2))
			}
			It("deletes a version lost at the epoch the class starts the delete's entry at", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				failClear(ctx, nothing)
				passedOver(ctx, "v2")
				radosgwClear(ctx)
				del(ctx, other, "v2")
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil())
				Expect(current(ctx, other)).To(Equal(headGone))
			})

			It("carries out radosgw's delete of a version lost at the epoch the class starts the delete's entry at", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				failClear(ctx, nothing)
				passedOver(ctx, "v2")
				radosgwClear(ctx)
				for _, step := range writer("v2").DeleteSteps()[:3] {
					step(ctx)
				}
				Expect(current(ctx, other)).To(Equal(headGone))
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil())
			})

			It("answers a delete ConcurrentModification where it left the version stored, one listed beside another", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				lostLink(ctx, "v2")
				writer("v1a").Run(ctx)
				radosgwClear(ctx)
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					ver, err := send()
					if err == nil && callsMethod(o.Steps(), "bucket_unlink_instance") {
						oc.set(nil)
						w := writer("v2")
						w.epoch = 9
						w.ReadHead(ctx)
						w.InitRetrying(ctx)
						w.Link(ctx)
					}
					return ver, err
				})
				_, err := other.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{MarkerOwner: alice})
				settle(other)
				Expect(err).To(MatchError(op.ErrConcurrentModification), "which S3 answers 204")
				Expect(current(ctx, other)).To(Equal("v2"))
				del(ctx, other, "v2")
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil())
			})

			// atOp runs fn before the n-th op st's cluster a sends from now on,
			// and reports how many it sent. A negative n runs none.
			atOp := func(a *aroundCluster, n int, fn func()) *atomic.Int64 {
				seen := new(atomic.Int64)
				tick := func() {
					if seen.Add(1)-1 == int64(n) {
						fn()
					}
				}
				a.setBeforeRead(func(*radosclient.ReadOp) { tick() })
				a.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
					tick()
					return send()
				})
				return seen
			}
			clearHooks := func(a *aroundCluster) {
				a.setBeforeRead(nil)
				a.set(nil)
			}
			// Each leaves v2 lost and past any repair.
			unrepairable := func() map[string]func(ctx context.Context) {
				return map[string]func(ctx context.Context){
					"old": func(ctx context.Context) {
						lostLink(ctx, "v2")
						clock.Add(int64(16 * time.Minute))
					},
					"old, a delete marker": func(ctx context.Context) {
						lostAfter(ctx, func() { del(ctx, other, "") })
						clock.Add(int64(16 * time.Minute))
					},
					"another op begun": func(ctx context.Context) {
						lostLink(ctx, "v2")
						w := writer("v3")
						w.ReadHead(ctx)
						w.InitRetrying(ctx)
					},
					"no head": func(ctx context.Context) {
						lostLink(ctx, "v2")
						c.Remove(testDataPool, "", instanceHeadOID(version("v2")))
					},
				}
			}

			lostID := func() string { return c.ListEntries(rookIndexPool, "", shard, "k")[0].Key.Instance }
			// deleted checks that version id is gone, and stays gone whatever
			// reads the key and however much later.
			deleted := func(ctx context.Context, id, what string) {
				GinkgoHelper()
				for range 2 {
					heal(ctx, other)
					Expect(current(ctx, other)).NotTo(Equal(id), what)
					Expect(c.Object(testDataPool, "", instanceHeadOID(version(id)))).To(BeNil(), what)
					Expect(slices.ContainsFunc(c.ListEntries(rookIndexPool, "", shard, "k"), func(en rgwcls.DirEntry) bool { return en.Key.Instance == id })).
						To(BeFalse(), "%s: the list entry", what)
					clock.Add(int64(2 * time.Hour))
				}
			}

			// emptied checks that the key lists nothing and reads as absent. Its
			// head may stay, naming what was deleted, a delete marker too: any
			// other op's attr on it refuses the clear of a last delete.
			emptied := func(ctx context.Context, what string) {
				GinkgoHelper()
				Expect(listed()).To(BeEmpty(), what)
				Expect(current(ctx, other)).To(Or(Equal(headGone), Equal("DM")), what)
			}

			It("deletes a version it cannot repair, off the list too, and every later version after it", func(ctx SpecContext) {
				for state, build := range unrepairable() {
					fresh(ctx, r, versioned)
					build(ctx)
					Expect(heal(ctx, other)).To(BeFalse(), state)
					id := lostID()
					del(ctx, other, id)
					deleted(ctx, id, state)
					if state != "no head" { // as a delete of a whole key's version whose head is gone
						_, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(indexKey(id), false))
						Expect(ok).To(BeFalse(), "%s: the instance entry", state)
					}
					for _, v := range []string{"w0", "w1", "w2"} {
						put(ctx, other, v)
					}
					for _, v := range []string{"w2", "w1", "w0"} {
						Expect(current(ctx, other)).To(Equal(v), state)
						del(ctx, other, v)
						Expect(c.Object(testDataPool, "", instanceHeadOID(version(v)))).To(BeNil(), "%s: %s", state, v)
					}
					emptied(ctx, state)
				}
			})

			It("deletes a version it cannot repair whatever writes land before its replay", func(ctx SpecContext) {
				for n := range 4 {
					fresh(ctx, r, versioned)
					unrepairable()["old"](ctx)
					oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						ver, err := send()
						if err == nil && callsMethod(o.Steps(), "bucket_unlink_instance") {
							oc.set(nil)
							for i := range n {
								for _, step := range writer(fmt.Sprintf("w%d", i)).Steps()[:6] {
									step(ctx)
								}
							}
						}
						return ver, err
					})
					del(ctx, other, "v2")
					deleted(ctx, "v2", strconv.Itoa(n))
					Expect(listed()).To(HaveLen(n))
				}
			})

			It("deletes a version it cannot repair on a shard others keep writing", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				unrepairable()["old"](ctx)
				oc.setBeforeRead(func(*radosclient.ReadOp) {
					Expect(writer("").shardWrite(ctx, func(o *radosclient.WriteOp) { o.OmapSet(map[string][]byte{"other": []byte("x")}) })).To(Succeed())
				})
				del(ctx, other, "v2")
				oc.setBeforeRead(nil)
				deleted(ctx, "v2", "")
				emptied(ctx, "")
			})

			// A gateway that stops sends nothing more; the write it stopped at
			// landed or did not.
			It("deletes the version once the client deletes it again, a first delete having stopped at any write", func(ctx SpecContext) {
				for state, build := range unrepairable() {
					for _, landed := range []bool{false, true} {
						for _, between := range []string{"nothing", "a read", "a PUT", "two hours"} {
							for n := 0; ; n++ {
								fresh(ctx, r, versioned)
								build(ctx)
								id := lostID()
								sent := 0
								oc.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
									sent++
									if sent <= n {
										return send()
									}
									if sent == n+1 && landed {
										_, serr := send()
										GinkgoWriter.Println("the last write:", serr)
									}
									return 0, &radosclient.Error{Errno: int32(syscall.ETIMEDOUT)}
								})
								_, err := other.DeleteObject(ctx, rec, version(id), op.DeleteParams{MarkerOwner: alice})
								settle(other)
								oc.set(nil)
								if sent <= n {
									Expect(err).NotTo(HaveOccurred())
									Expect(n).To(BeNumerically(">", 6))
									break
								}
								what := fmt.Sprintf("%s, stopped at write %d, landed=%t, then %s", state, n, landed, between)
								want := []string{}
								switch between {
								case "a read":
									current(ctx, s)
								case "a PUT":
									put(ctx, s, "w1")
									want = []string{"w1"}
								case "two hours":
									clock.Add(int64(2 * time.Hour))
									current(ctx, s)
								}
								_, err = s.DeleteObject(ctx, rec, version(id), op.DeleteParams{MarkerOwner: alice})
								settle(s)
								if err != nil {
									Expect(err).To(MatchError(op.ErrNoSuchKey), what)
								}
								deleted(ctx, id, what)
								Expect(listed()).To(Equal(want), what)
								for _, v := range want {
									Expect(c.Object(testDataPool, "", instanceHeadOID(version(v)))).NotTo(BeNil(), what)
									Expect(current(ctx, other)).To(Equal(v), what)
									del(ctx, other, v)
								}
								emptied(ctx, what)
							}
						}
					}
				}
			})

			It("keeps another gateway's write at every step of a delete of a version it cannot repair", func(ctx SpecContext) {
				for state, build := range unrepairable() {
					for act, want := range map[string]string{"PUT": "w1", "DELETE": "DM", "radosgw's PUT": "w1", "delete of the same version": ""} {
						for n := 0; ; n++ {
							fresh(ctx, r, versioned)
							build(ctx)
							id := lostID()
							ran, whole := false, false
							atOp(oc, n, func() {
								ran = true
								_, whole = c.OLHEntry(rookIndexPool, "", shard, "k")
								switch act {
								case "PUT":
									put(ctx, s, "w1")
								case "DELETE":
									del(ctx, s, "")
								case "radosgw's PUT":
									for _, step := range writer("w1").Steps()[:6] { // its replay left to the next one
										step(ctx)
									}
								default:
									_, derr := s.DeleteObject(ctx, rec, version(id), op.DeleteParams{MarkerOwner: alice})
									GinkgoWriter.Println("the other delete:", derr)
									settle(s)
								}
							})
							_, err := other.DeleteObject(ctx, rec, version(id), op.DeleteParams{MarkerOwner: alice})
							settle(other)
							clearHooks(oc)
							if !ran {
								Expect(n).To(BeNumerically(">", 12))
								break
							}
							what := fmt.Sprintf("%s, a %s before op %d", state, act, n)
							if err != nil {
								Expect(err).To(MatchError(op.ErrNoSuchKey), what)
							}
							if want == "" {
								emptied(ctx, what)
								continue
							}
							Expect(listed()).To(Equal([]string{want}), what)
							if want != "DM" {
								Expect(c.Object(testDataPool, "", instanceHeadOID(version(want)))).NotTo(BeNil(), what)
							}
							if whole || act != "radosgw's PUT" { // which is unreadable where it found no entry
								Expect(current(ctx, other)).To(Equal(want), what)
							}
						}
					}
				}
			})

			// stopAtLink deletes version id through other, whose gateway stops
			// after the link that stands ahead of the unlink, before run just
			// ahead of that link.
			stopAtLink := func(ctx context.Context, id string, before func()) {
				GinkgoHelper()
				stopped := false
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					switch {
					case stopped:
						return 0, &radosclient.Error{Errno: int32(syscall.ETIMEDOUT)}
					case callsMethod(o.Steps(), "bucket_link_olh"):
						stopped = true
						before()
					}
					return send()
				})
				_, err := other.DeleteObject(ctx, rec, version(id), op.DeleteParams{MarkerOwner: alice})
				settle(other)
				oc.set(nil)
				Expect(stopped).To(BeTrue())
				Expect(err).To(HaveOccurred())
			}

			It("links the version it deletes over no write that landed since it looked", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				unrepairable()["old"](ctx)
				stopAtLink(ctx, "v2", func() { put(ctx, s, "w1") })
				e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue())
				Expect(e.Key.Instance).To(Equal("w1"))
			})

			It("links no delete marker again that another delete removed since it looked", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				unrepairable()["old, a delete marker"](ctx)
				id := lostID()
				stopAtLink(ctx, id, func() {
					for _, step := range writer(id).DeleteSteps()[:3] {
						step(ctx)
					}
					radosgwClear(ctx)
				})
				_, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(indexKey(id), false))
				Expect(ok).To(BeFalse())
			})

			It("needs its proof to link the listed version when another one is deleted", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				unrepairable()["old"](ctx)
				before := c.ListEntries(rookIndexPool, "", shard, "k")
				for _, step := range writer("v1a").Steps()[:3] { // stored, and never linked
					step(ctx)
				}
				links := 0
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_link_olh") {
						links++
					}
					return send()
				})
				del(ctx, other, "v1a")
				Expect(links).To(BeZero())
				Expect(c.ListEntries(rookIndexPool, "", shard, "k")).To(Equal(before))
			})

			It("takes a pending attr for the version's writer's only when it was set right after the version's mtime", func(ctx SpecContext) {
				for _, lead := range []struct {
					after time.Duration
					want  bool
				}{{-time.Millisecond, false}, {0, true}, {2 * time.Second, true}, {2*time.Second + time.Millisecond, false}} {
					fresh(ctx, r, versioned)
					put(ctx, s, "v1")
					w := writer("v2")
					for _, step := range w.Steps()[:4] {
						step(ctx)
					}
					clock.Add(int64(lead.after))
					w.InitRetrying(ctx)
					failClear(ctx, func() { w.Link(ctx) })
					Expect(heal(ctx, other)).To(Equal(lead.want), "%s after", lead.after)
				}
			})

			It("repairs a version dated just under a quarter of the pending timeout away", func(ctx SpecContext) {
				for _, away := range []time.Duration{15*time.Minute - time.Nanosecond, time.Nanosecond - 15*time.Minute} {
					fresh(ctx, r, versioned)
					lostLink(ctx, "v2")
					clock.Add(int64(away))
					Expect(heal(ctx, other)).To(BeTrue(), "%s", away)
					whole("v2")
				}
			})

			It("deletes a version whose writer's pending attr does not decode, and repairs none for it", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				w := lostLink(ctx, "v2")
				c.Object(testDataPool, "", olh).Xattrs[meta.AttrOLHPendingPrefix+w.opTag] = []byte("x")
				Expect(heal(ctx, other)).To(BeFalse())
				del(ctx, other, "v2")
				deleted(ctx, "v2", "")
				emptied(ctx, "")
			})

			It("never brings back a deleted version whose writer canceled its own attr, the delete's left", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				w := writer("v2")
				for _, step := range w.Steps()[:5] {
					step(ctx)
				}
				// The link lands, its answer an error: set_olh cancels.
				failClear(ctx, func() { w.Link(ctx) })
				delete(c.Object(testDataPool, "", olh).Xattrs, meta.AttrOLHPendingPrefix+w.opTag)
				clock.Add(int64(5 * time.Second))
				for _, step := range writer("v2").DeleteSteps()[:3] {
					step(ctx)
				}
				radosgwClear(ctx)
				Expect(pending()).To(Equal(1), "the delete's")
				Expect(heal(ctx, other)).To(BeFalse())
				Expect(current(ctx, other)).To(Equal(headGone))
			})

			It("never brings back a deleted version, the gateways' clocks up to three eighths of the pending timeout apart", func(ctx SpecContext) {
				for _, skew := range []time.Duration{16 * time.Minute, 22 * time.Minute} {
					for later := time.Duration(0); later < 90*time.Minute; later += 5 * time.Minute {
						fresh(ctx, r, versioned)
						clock.Add(int64(skew)) // the writer's gateway runs ahead
						lostLink(ctx, "v2")
						clock.Add(-int64(skew))
						for _, step := range writer("v2").DeleteSteps()[:3] {
							step(ctx)
						}
						radosgwClear(ctx)
						clock.Add(int64(later + skew)) // a read ahead, which expires the delete's attr first
						Expect(current(ctx, other)).To(Equal(headGone), "%s ahead, %s on", skew, later)
						clock.Add(-int64(skew))
						Expect(current(ctx, other)).To(Equal(headGone), "%s behind, %s on", skew, later)
					}
				}
			})

			It("looks for no loss in a bucket without an index", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				lostLink(ctx, "v2")
				rec.Info.Layout.Current.Layout.Type = meta.IndexIndexless
				lost, healed := other.HealOLHForTest(ctx, rec, version(""))
				Expect([]bool{lost, healed}).To(Equal([]bool{false, false}))
			})

			It("never brings back a version whose link the head passed over, deleted since", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				failClear(ctx, nothing)
				passedOver(ctx, "v2")
				Expect(current(ctx, other)).To(Equal(headGone), "the class starts the entry again at an epoch olh.ver has passed")
				Expect(pending()).To(BeZero())
				radosgwClear(ctx)
				w := writer("v2")
				for _, step := range w.DeleteSteps()[:3] {
					step(ctx)
				}
				radosgwClear(ctx)
				Expect(pending()).To(Equal(1), "radosgw's delete's, not v2's writer's")
				Expect(heal(ctx, other)).To(BeFalse())
				Expect(current(ctx, other)).To(Equal(headGone))
			})

			// Each request of another gateway, whole, before the n-th op of a read
			// that repairs v2, for every n.
			for _, act := range []struct {
				name string
				run  func(ctx context.Context)
				want []string
			}{
				{"a PUT", func(ctx context.Context) { put(ctx, other, "v3") }, []string{"v3", "v2"}},
				{"a delete marker", func(ctx context.Context) { del(ctx, other, "") }, []string{"DM", "v2"}},
				{"a delete of the version", func(ctx context.Context) { del(ctx, other, "v2") }, nil},
				{"a second gateway's read", func(ctx context.Context) { Expect(current(ctx, other)).To(Equal("v2")) }, []string{"v2"}},
			} {
				It("keeps "+act.name+" at every step of a read that repairs the key", func(ctx SpecContext) {
					for n := 0; ; n++ {
						fresh(ctx, r, versioned)
						lostLink(ctx, "v2")
						ran := false
						atOp(ac, n, func() { ran = true; act.run(ctx) })
						current(ctx, s)
						clearHooks(ac)
						if !ran {
							Expect(n).To(BeNumerically(">", 6))
							break
						}
						if len(act.want) == 0 {
							gone(ctx)
							continue
						}
						Expect(current(ctx, other)).To(Equal(act.want[0]), "at op %d", n)
						whole(act.want...)
					}
				})
			}

			DescribeTable("leaves radosgw's PUT as it would be without a repair, or shows it, whatever step a repair runs before",
				func(ctx SpecContext, flags uint32, instance string) {
					run := func(n int) string {
						fresh(ctx, r, flags)
						lostLink(ctx, "v2")
						w := writer(instance)
						for i, step := range w.Steps() {
							if i == n {
								heal(ctx, other)
							}
							step(ctx)
						}
						Expect(listed()).To(ConsistOf("v2", cmp.Or(instance, "null")))
						Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).NotTo(BeNil())
						return current(ctx, other)
					}
					without := run(-1)
					for n := range 9 {
						Expect(run(n)).To(Or(Equal(cmp.Or(instance, "null")), Equal(without)), "before step %d", n)
					}
					Expect(run(0)).To(Equal(cmp.Or(instance, "null")), "the key repaired before the PUT")
				},
				Entry("of a version", versioned, "v3"),
				Entry("of the null version", suspended, ""),
			)

			It("never brings back a version radosgw deletes, its delete whole or dead at any step", func(ctx SpecContext) {
				const unlink = 2
				for _, lostBy := range []string{"link", "replayed"} {
					for _, dead := range []bool{false, true} {
						for _, later := range []time.Duration{0, 2 * time.Hour} {
							for n := range 9 {
								fresh(ctx, r, versioned)
								if lostBy == "link" {
									lostLink(ctx, "v2")
								} else {
									lostAfter(ctx, func() { put(ctx, other, "v2") })
								}
								w := writer("v2")
								for i, step := range w.DeleteSteps() {
									if i == n {
										clock.Add(int64(later))
										heal(ctx, other)
										current(ctx, other)
										if dead {
											break
										}
									}
									step(ctx)
								}
								if dead && n <= unlink {
									continue
								}
								for range 3 {
									Expect(heal(ctx, other)).To(BeFalse(), "lost %s, dead=%t, %s later, before step %d", lostBy, dead, later, n)
									cur := current(ctx, other)
									st, err := other.StatObject(ctx, rec, version("v2"))
									Expect(err).NotTo(HaveOccurred())
									if !st.Exists {
										Expect(cur).To(Equal(headGone))
										continue
									}
									// The delete died before its replay, and its attr expired
									// before anyone met it: the log still names the removal.
									Expect(dead && later > 0).To(BeTrue())
									e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
									Expect(e.PendingLog).NotTo(BeEmpty())
								}
							}
						}
					}
				}
			})

			It("never brings back a version radosgw deleted when a second clear took the log that named it", func(ctx SpecContext) {
				for n := 3; n <= 7; n++ {
					fresh(ctx, r, versioned)
					lostLink(ctx, "v2")
					w := writer("v2")
					for _, step := range w.DeleteSteps()[:n] {
						step(ctx)
					}
					radosgwClear(ctx)
					Expect(heal(ctx, other)).To(BeFalse(), "after step %d", n)
					Expect(current(ctx, other)).To(Equal(headGone), "after step %d", n)
				}
			})

			It("carries out radosgw's delete of the version from its log, and does not call the version listed again", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				lostLink(ctx, "v2")
				w := writer("v2")
				for _, step := range w.DeleteSteps()[:3] {
					step(ctx)
				}
				Expect(current(ctx, other)).To(Equal(headGone))
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil())
				_, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v2"}, false))
				Expect(ok).To(BeFalse())
				Expect(listed()).To(Equal([]string{"v2"}), "as radosgw's own removal leaves it")
			})

			It("keeps a version linked again after its removal was logged", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				lostLink(ctx, "v2")
				w := writer("v2")
				for _, step := range w.DeleteSteps()[:3] {
					step(ctx)
				}
				again := writer("v2")
				again.ReadHead(ctx)
				again.InitRetrying(ctx)
				again.epoch = 9
				again.Link(ctx)
				Expect(current(ctx, other)).To(Equal("v2"))
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).NotTo(BeNil())
			})

			// A radosgw's link after the prepare lands in the window removalCmps
			// describes.
			It("keeps a version linked again at any op of the replay of its logged removal up to the prepare", func(ctx SpecContext) {
				relink := func(ctx context.Context, epoch uint64) {
					w := writer("v2")
					w.epoch = epoch
					w.ReadHead(ctx)
					w.InitRetrying(ctx)
					w.Link(ctx)
				}
				listedAt := func() uint64 {
					en, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(indexKey("v2"), false))
					Expect(ok).To(BeTrue())
					return en.VersionedEpoch
				}
				for _, scene := range []struct {
					name           string
					unlinked       bool
					before, replay func(ctx context.Context)
				}{
					{"radosgw's unlink, a read's replay", true, func(ctx context.Context) {
						for _, step := range writer("v2").DeleteSteps()[:3] {
							step(ctx)
						}
					}, func(ctx context.Context) { current(ctx, other) }},
					{"rgw-go's delete", false, func(ctx context.Context) {
						writer("v1a").Run(ctx)
						radosgwClear(ctx)
					}, func(ctx context.Context) {
						_, err := other.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{MarkerOwner: alice})
						GinkgoWriter.Println("delete:", err)
					}},
				} {
					for _, again := range []struct {
						name string
						link func(ctx context.Context)
					}{
						{"radosgw's link", func(ctx context.Context) { relink(ctx, 0) }},
						{"a link at a later epoch", func(ctx context.Context) { relink(ctx, 9) }},
						{"a transition's link, at the epoch listed", func(ctx context.Context) { relink(ctx, listedAt()) }},
						{"rgw-go's PUT", func(ctx context.Context) { put(ctx, s, "v2") }},
					} {
						for n := 0; ; n++ {
							what := fmt.Sprintf("%s, %s before op %d", scene.name, again.name, n)
							fresh(ctx, r, versioned)
							lostLink(ctx, "v2")
							scene.before(ctx)
							seen, ran, prepared, unlinked := 0, false, false, scene.unlinked
							tick := func() {
								if !unlinked || prepared || ran {
									return
								}
								if seen == n {
									ran = true
									again.link(ctx)
								}
								seen++
							}
							oc.setBeforeRead(func(*radosclient.ReadOp) { tick() })
							oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
								tick()
								ver, err := send()
								prepared = prepared || err == nil && callsMethod(o.Steps(), "bucket_prepare_op")
								unlinked = unlinked || err == nil && callsMethod(o.Steps(), "bucket_unlink_instance")
								return ver, err
							})
							scene.replay(ctx)
							settle(other)
							clearHooks(oc)
							if !ran {
								Expect(prepared).To(BeTrue(), what)
								Expect(n).To(BeNumerically(">", 5), what)
								break
							}
							Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).NotTo(BeNil(), "%s: the head", what)
							Expect(listedAt()).NotTo(BeZero(), "%s: the instance entry", what)
							Expect(listed()).To(ContainElement("v2"), what)
						}
					}
				}
			})

			It("removes a version linked and unlinked again as the removal over its stale listing lands", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				lostLink(ctx, "v2")
				for _, step := range writer("v2").DeleteSteps()[:3] {
					step(ctx)
				}
				prepares := 0
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_prepare_op") {
						if prepares++; prepares == 2 {
							w := writer("v2")
							w.ReadHead(ctx)
							w.InitRetrying(ctx)
							w.Link(ctx)
							for _, step := range writer("v2").DeleteSteps()[:3] {
								step(ctx)
							}
							Expect(listed()).To(BeEmpty())
						}
					}
					return send()
				})
				Expect(current(ctx, other)).To(Equal(headGone))
				settle(other)
				Expect(prepares).To(Equal(3), "the first refused for the stale listing, the second for the link")
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil())
			})

			It("keeps a version linked below the olh entry's epoch, which leaves that entry as it was, as its removal lands", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				lostLink(ctx, "v2")
				for _, step := range slices.Concat(writer("v2").DeleteSteps()[:3], writer("v1a").Steps()[:6]) {
					step(ctx)
				}
				prepares := 0
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_prepare_op") {
						if prepares++; prepares == 2 {
							before, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
							w := writer("v2")
							w.epoch = 1
							w.ReadHead(ctx)
							w.InitRetrying(ctx)
							w.Link(ctx)
							after, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
							Expect(after).To(Equal(before))
						}
					}
					return send()
				})
				current(ctx, other)
				settle(other)
				Expect(prepares).To(Equal(2))
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).NotTo(BeNil())
				Expect(listed()).To(Equal([]string{"v1a", "v2"}))
			})

			It("links nothing once the shard was written after the repair read it", func(ctx SpecContext) {
				for _, st := range []struct {
					name  string
					write func(ctx context.Context)
				}{
					{"a write put back", func(ctx context.Context) {
						key := rgwcls.OLHDataKey("k")
						Expect(writer("v2").shardWrite(ctx, func(op *radosclient.WriteOp) { op.OmapSet(map[string][]byte{key: []byte("x")}) })).To(Succeed())
						Expect(writer("v2").shardWrite(ctx, func(op *radosclient.WriteOp) { op.OmapRmKeys([]string{key}) })).To(Succeed())
					}},
					{"a reshard begun and ended", func(ctx context.Context) {
						setReshardStatus(ctx, c, shard, rgwcls.ReshardInProgress)
						setReshardStatus(ctx, c, shard, rgwcls.ReshardNone)
					}},
					{"a reshard to shards of its own", func(ctx context.Context) {
						entries := index()
						next := nextGeneration(c, rec)
						maps.Copy(c.Object(rookIndexPool, "", indexShardOID(next, "k")).Omap, entries)
						setReshardStatus(ctx, c, shard, rgwcls.ReshardDone)
					}},
				} {
					fresh(ctx, r, versioned)
					lostLink(ctx, "v2")
					links := 0
					var before map[string][]byte
					ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if callsMethod(o.Steps(), "bucket_link_olh") {
							links++
							st.write(ctx)
							before = index()
						}
						return send()
					})
					Expect(heal(ctx, s)).To(BeFalse(), st.name)
					ac.set(nil)
					Expect(links).To(Equal(1), "%s: one attempt", st.name)
					Expect(index()).To(Equal(before), st.name)
					Expect(pending()).To(Equal(1), "%s: the version's writer's alone", st.name)
				}
			})

			type cost struct{ Reads, Writes int }
			spent := func(fn func()) cost {
				var reads, writes atomic.Int64 // a PUT reads its index shards at once
				oc.setBeforeRead(func(*radosclient.ReadOp) { reads.Add(1) })
				oc.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) { writes.Add(1); return send() })
				fn()
				clearHooks(oc)
				return cost{int(reads.Load()), int(writes.Load())}
			}
			omapEntry := func(key string, edit func(en *rgwcls.DirEntry)) {
				GinkgoHelper()
				o := c.Object(rookIndexPool, "", shard).Omap
				en := rgwcls.DecodeDirEntry(denc.NewDecoder(o[key]))
				edit(&en)
				o[key] = encodeAt(en, rel)
			}
			DescribeTable("leaves a key it cannot prove the current version of, writing nothing",
				func(ctx SpecContext, flags uint32, build func(ctx context.Context), get, put3, del2 cost) {
					fresh(ctx, r, flags)
					build(ctx)
					before := index()
					attrs := maps.Clone(c.Object(testDataPool, "", olh).Xattrs)
					Expect(heal(ctx, other)).To(BeFalse())
					Expect(index()).To(Equal(before))
					Expect(c.Object(testDataPool, "", olh).Xattrs).To(Equal(attrs))

					request := func(fn func()) cost {
						GinkgoHelper()
						fresh(ctx, r, flags)
						build(ctx)
						return spent(fn)
					}
					Expect([]cost{
						request(func() { current(ctx, other) }),
						request(func() { put(ctx, other, "v3") }),
						request(func() {
							_, err := other.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{MarkerOwner: alice})
							settle(other)
							GinkgoWriter.Println("delete:", err)
						}),
					}).To(Equal([]cost{get, put3, del2}), "a GET, a PUT and a DELETE by version id")
				},
				Entry("a null version", suspended, func(ctx context.Context) { lostAfter(ctx, func() { put(ctx, other, "") }) }, cost{1, 0}, cost{6, 8}, cost{2, 0}),
				Entry("a null delete marker", suspended, func(ctx context.Context) { lostAfter(ctx, func() { del(ctx, other, "") }) }, cost{1, 0}, cost{18, 8}, cost{2, 0}),
				Entry("two versions, radosgw's PUT after the loss", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					writer("v1a").Run(ctx)
				}, cost{4, 2}, cost{15, 7}, cost{5, 7}),
				Entry("two versions and no entry", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					writer("v1a").Run(ctx)
					radosgwClear(ctx)
				}, cost{2, 0}, cost{18, 8}, cost{13, 9}),
				Entry("a null PUT begun", suspended, func(ctx context.Context) {
					lostLink(ctx, "v2")
					for _, step := range writer("").Steps()[:3] {
						step(ctx)
					}
				}, cost{3, 0}, cost{18, 8}, cost{15, 9}),
				Entry("another op begun on the head", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					w := writer("v3")
					w.ReadHead(ctx)
					w.InitRetrying(ctx)
				}, cost{2, 0}, cost{20, 8}, cost{10, 13}),
				Entry("another op begun on a head that names the version", versioned, func(ctx context.Context) {
					lostAfter(ctx, func() { put(ctx, other, "v2") })
					w := writer("v3")
					w.ReadHead(ctx)
					w.InitRetrying(ctx)
				}, cost{5, 0}, cost{8, 8}, cost{10, 13}),
				Entry("a version older than a quarter of the pending timeout", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					clock.Add(int64(15 * time.Minute))
				}, cost{5, 0}, cost{20, 8}, cost{10, 13}),
				Entry("a version dated past a quarter of the pending timeout ahead", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					clock.Add(-int64(15 * time.Minute))
				}, cost{5, 0}, cost{20, 8}, cost{10, 13}),
				Entry("a version whose head's pending attr is another op's", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					h := c.Object(testDataPool, "", olh).Xattrs
					maps.DeleteFunc(h, func(a string, _ []byte) bool { return strings.HasPrefix(a, meta.AttrOLHPendingPrefix) })
					clock.Add(int64(3 * time.Second))
					w := writer("v3")
					w.ReadHead(ctx)
					w.InitRetrying(ctx)
				}, cost{5, 0}, cost{20, 8}, cost{10, 13}),
				Entry("a version with no head", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					c.Remove(testDataPool, "", instanceHeadOID(version("v2")))
				}, cost{6, 0}, cost{21, 8}, cost{9, 11}),
				Entry("a version with no instance entry", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					delete(c.Object(rookIndexPool, "", shard).Omap, rgwcls.InstanceIndexKey(indexKey("v2"), false))
				}, cost{4, 0}, cost{20, 8}, cost{2, 0}),
				Entry("a version whose removal is prepared", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					Expect(s.NewIndexOpForTest(rec, version("v2"), "removal").Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				}, cost{4, 0}, cost{19, 8}, cost{14, 9}),
				Entry("a version whose data was removed from the index", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					omapEntry(rgwcls.InstanceIndexKey(indexKey("v2"), false), func(en *rgwcls.DirEntry) { en.Exists = false })
				}, cost{4, 0}, cost{19, 8}, cost{14, 9}),
				Entry("a version listed at another epoch", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					omapEntry(rgwcls.InstanceIndexKey(indexKey("v2"), false), func(en *rgwcls.DirEntry) { en.VersionedEpoch++ })
				}, cost{4, 0}, cost{19, 8}, cost{8, 8}),
				Entry("a version not flagged current", versioned, func(ctx context.Context) {
					lostLink(ctx, "v2")
					k := rgwcls.ListIndexKey(indexKey("v2"), c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch)
					omapEntry(k, func(en *rgwcls.DirEntry) { en.Flags &^= rgwcls.FlagCurrent })
				}, cost{3, 0}, cost{18, 8}, cost{13, 9}),
			)

			// goneStates leave k without an OLH entry, its head's olh.ver above
			// where the class starts the next one, listing the versions named.
			type goneState struct {
				name   string
				build  func(ctx context.Context)
				listed []string
			}
			goneStates := func() []goneState {
				return []goneState{
					{"no version left", func(ctx context.Context) {
						put(ctx, s, "v1")
						failClear(ctx, nothing)
					}, nil},
					{"no version left of many", func(ctx context.Context) {
						for _, v := range []string{"a", "b", "c", "v1"} {
							put(ctx, s, v)
						}
						for _, v := range []string{"a", "b", "c"} {
							del(ctx, s, v)
						}
						failClear(ctx, nothing)
					}, nil},
					{"a version past any repair", func(ctx context.Context) {
						lostLink(ctx, "v2")
						clock.Add(int64(16 * time.Minute))
					}, []string{"v2"}},
					{"two versions", func(ctx context.Context) {
						put(ctx, s, "v1")
						put(ctx, s, "v2")
						radosgwClear(ctx)
					}, []string{"v2", "v1"}},
				}
			}
			// write is a client's write by st of version id, or of a delete marker.
			write := func(ctx context.Context, st *driver.Store, id string) {
				GinkgoHelper()
				if id == "DM" {
					del(ctx, st, "")
				} else {
					put(ctx, st, id)
				}
			}
			// reads checks that k reads as id, listed first, above every other
			// version, with nothing left in the log.
			reads := func(ctx context.Context, id, what string) {
				GinkgoHelper()
				settle(s)
				settle(other)
				Expect(current(ctx, other)).To(Equal(id), what)
				list := c.ListEntries(rookIndexPool, "", shard, "k")
				Expect(name(list[0])).To(Equal(id), "%s: listed first", what)
				Expect(list[0].Flags&rgwcls.FlagCurrent).NotTo(BeZero(), what)
				for _, en := range list[1:] {
					Expect(en.VersionedEpoch).To(BeNumerically("<", list[0].VersionedEpoch), what)
				}
				e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue(), what)
				Expect([]any{e.Key, len(e.PendingLog)}).To(Equal([]any{list[0].Key, 0}), what)
				Expect(string(c.Object(testDataPool, "", olh).Xattrs[meta.AttrOLHVer])).To(Equal(strconv.FormatUint(e.Epoch, 10)), what)
			}

			It("reads each write as written once the olh entry is gone, its id before or after the old one's", func(ctx SpecContext) {
				for _, st := range goneStates() {
					for _, next := range []string{"v0", "v3", "DM"} {
						what := st.name + ", then " + next
						fresh(ctx, r, versioned)
						st.build(ctx)
						_, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
						Expect(ok).To(BeFalse(), what)
						Expect(listed()).To(ConsistOf(st.listed), what)
						write(ctx, other, next)
						reads(ctx, next, what)
						Expect(listed()).To(Equal(append([]string{next}, st.listed...)), what)
						write(ctx, s, "v4")
						reads(ctx, "v4", what+", then v4")
					}
				}
			})

			// interleave writes version id by other with act whole before its n-th
			// op, for every n, and gives check whether act ran before id's link.
			interleave := func(ctx context.Context, build func(ctx context.Context), id string, act func(ctx context.Context), check func(n int, before bool)) {
				GinkgoHelper()
				for n := 0; ; n++ {
					fresh(ctx, r, versioned)
					build(ctx)
					ran, before := false, false
					atOp(oc, n, func() {
						ran, before = true, !slices.Contains(listed(), id)
						act(ctx)
					})
					write(ctx, other, id)
					clearHooks(oc)
					if !ran {
						Expect(n).To(BeNumerically(">", 8))
						return
					}
					check(n, before)
				}
			}

			It("reads the last of two writes that meet the missing olh entry at once, at every step", func(ctx SpecContext) {
				for _, st := range goneStates() {
					for _, id := range [][2]string{{"v3", "v4"}, {"v4", "v3"}, {"v00", "v0"}, {"v3", "DM"}, {"DM", "v3"}} {
						interleave(ctx, st.build, id[0],
							func(ctx context.Context) { write(ctx, s, id[1]) },
							func(n int, before bool) {
								what := fmt.Sprintf("%s, %s before op %d of %s", st.name, id[1], n, id[0])
								last := id[1]
								if before {
									last = id[0]
								}
								reads(ctx, last, what)
								Expect(listed()).To(ConsistOf(append([]string{id[0], id[1]}, st.listed...)), what)
							})
					}
				}
			})

			// afterRefusal runs act before the n-th op other sends once the class or
			// a compare has refused its link, the first sign of the entry gone, and
			// reports whether it ran.
			afterRefusal := func(n int, act func()) *bool {
				ran, refused, seen := new(bool), false, 0
				tick := func() {
					if refused && !*ran {
						if seen == n {
							*ran = true
							act()
						}
						seen++
					}
				}
				oc.setBeforeRead(func(*radosclient.ReadOp) { tick() })
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					tick()
					ver, err := send()
					refused = refused || errors.Is(err, radosclient.ErrCanceled) && callsMethod(o.Steps(), "bucket_link_olh")
					return ver, err
				})
				return ran
			}

			It("reads as written though a radosgw makes the entry at any step after the look, its write begun before or not", func(ctx SpecContext) {
				const linkStep = 5
				for _, st := range goneStates() {
					for _, id := range [][2]string{{"v3", "v4"}, {"v4", "v3"}, {"v00", "v0"}, {"DM", "v3"}} {
						for _, begun := range []int{0, linkStep} {
							for _, until := range []int{linkStep + 1, linkStep + 4} {
								for n := 0; ; n++ {
									what := fmt.Sprintf("%s, radosgw's %s, steps %d to %d, before op %d of %s", st.name, id[1], begun, until, n, id[0])
									fresh(ctx, r, versioned)
									st.build(ctx)
									w, before := writer(id[1]), false
									for _, step := range w.Steps()[:begun] {
										step(ctx)
									}
									ran := afterRefusal(n, func() {
										before = !slices.Contains(listed(), id[0])
										for _, step := range w.Steps()[begun:until] {
											step(ctx)
										}
									})
									write(ctx, other, id[0])
									clearHooks(oc)
									if !*ran {
										Expect(n).To(BeNumerically(">", 4), what)
										break
									}
									for _, step := range w.Steps()[until:] {
										step(ctx)
									}
									last := id[1]
									if before {
										last = id[0]
									}
									reads(ctx, last, what)
								}
							}
						}
					}
				}
			})

			It("starts a link again as often as a radosgw writes the key under it", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				goneStates()[0].build(ctx)
				links := 0
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_link_olh") {
						if links++; links == 2 || links == 3 {
							for _, step := range writer(fmt.Sprintf("w%d", links)).Steps()[:6] {
								step(ctx)
							}
						}
					}
					return send()
				})
				put(ctx, other, "v3")
				clearHooks(oc)
				Expect(links).To(Equal(4))
				reads(ctx, "v3", "")
			})

			It("looks again when the entry radosgw made high enough goes too", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				goneStates()[0].build(ctx)
				links := 0
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if !callsMethod(o.Steps(), "bucket_link_olh") {
						return send()
					}
					if links++; links == 3 {
						e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
						Expect(ok).To(BeTrue())
						Expect(e.Epoch).To(Equal(parseVer(c.Object(testDataPool, "", olh).Xattrs[meta.AttrOLHVer])))
						radosgwClear(ctx)
					}
					if links == 2 {
						for _, id := range []string{"v4", "v5"} {
							for _, step := range writer(id).Steps()[:6] {
								step(ctx)
							}
						}
					}
					return send()
				})
				put(ctx, other, "v6")
				clearHooks(oc)
				Expect(links).To(Equal(4))
				reads(ctx, "v6", "")
			})

			It("makes an entry radosgw's next writes count on from, and rgw-go's", func(ctx SpecContext) {
				for _, st := range goneStates() {
					fresh(ctx, r, versioned)
					st.build(ctx)
					put(ctx, other, "v3")
					at := c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch
					for i, id := range []string{"v5", "v4"} {
						writer(id).Run(ctx)
						reads(ctx, id, st.name)
						Expect(c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch).To(Equal(at+uint64(i)+1), st.name)
					}
					put(ctx, other, "v1b")
					reads(ctx, "v1b", st.name)
					for _, id := range []string{"v1b", "v4", "v5"} {
						del(ctx, other, id)
					}
					reads(ctx, "v3", st.name)
				}
			})

			It("links above every version listed, epochs past 2^32 among them, whatever order they sort in", func(ctx SpecContext) {
				page := driver.SetVersionInstancesPageForTest(4)
				DeferCleanup(func() { driver.SetVersionInstancesPageForTest(page) })
				for _, st := range []struct {
					what   string
					epochs []uint64 // the last one's writer died after its link
					many   int
				}{
					{"below 2^32", []uint64{5, 9}, 0},
					{"either side of 2^32", []uint64{7, 1<<32 - 1, 1 << 32}, 0},
					{"above 2^32", []uint64{7, 1 << 33, 1 << 34}, 0},
					{"above 2^32, on several pages", []uint64{1 << 40}, 9},
					{"above 2^63", []uint64{1 << 34, 1<<63 + 5, 1<<63 + 9}, 0},
				} {
					fresh(ctx, r, versioned)
					rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
					epochs := slices.Clone(st.epochs)
					for i := range st.many {
						epochs = append(epochs, epochs[0]+uint64(i)+1)
					}
					for i, epoch := range epochs {
						w := writer(fmt.Sprintf("a%02d", i))
						w.epoch = epoch
						steps := w.Steps()
						if i == len(epochs)-1 {
							steps = steps[:6]
						}
						for _, step := range steps {
							step(ctx)
						}
					}
					radosgwClear(ctx)
					Expect(parseVer(c.Object(testDataPool, "", olh).Xattrs[meta.AttrOLHVer])).To(BeNumerically("<", slices.Max(epochs)), st.what)
					put(ctx, other, "v3")
					e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
					Expect(ok).To(BeTrue())
					Expect([]any{e.Key.Instance, e.Epoch}).To(Equal([]any{"v3", slices.Max(epochs) + 1}), st.what)
					Expect(current(ctx, other)).To(Equal("v3"), st.what)
				}
			})

			It("reads past a list entry that does not decode, and fails a write no epoch is left for", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				goneStates()[2].build(ctx)
				at := c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch
				Expect(at).To(BeNumerically(">", parseVer(c.Object(testDataPool, "", olh).Xattrs[meta.AttrOLHVer])))
				c.Object(rookIndexPool, "", shard).Omap[rgwcls.ListIndexKey(indexKey("v2"), at)] = []byte("x")
				put(ctx, other, "v3")
				Expect(current(ctx, other)).To(Equal("v3"))
				e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(e.Epoch).To(Equal(at + 1))

				fresh(ctx, r, versioned)
				goneStates()[0].build(ctx)
				c.Object(testDataPool, "", olh).Xattrs[meta.AttrOLHVer] = []byte(strconv.FormatUint(math.MaxUint64, 10))
				_, err := other.PutObject(ctx, rec, version("v3"), strings.NewReader("body"), op.PutParams{
					Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 4,
				})
				settle(other)
				Expect(err).To(MatchError(ContainSubstring("no epoch is left")))
				Expect(listed()).To(BeEmpty())
			})

			It("fails a write whose reads of the shard fail, leaving nothing of it", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				goneStates()[0].build(ctx)
				before, left := index(), pending()
				failing := false
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					ver, err := send()
					failing = failing || errors.Is(err, radosclient.ErrCanceled) && callsMethod(o.Steps(), "bucket_link_olh")
					return ver, err
				})
				oc.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
					if failing && slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool { _, ok := st.(*radosclient.OmapGetValsStep); return ok }) {
						return &radosclient.Error{Errno: int32(syscall.EIO)}
					}
					return nil
				})
				_, err := other.PutObject(ctx, rec, version("v3"), strings.NewReader("body"), op.PutParams{
					Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 4,
				})
				settle(other)
				oc.setReadCtx(nil)
				clearHooks(oc)
				Expect(err).To(HaveOccurred())
				Expect(index()).To(Equal(before))
				Expect(pending()).To(Equal(left))
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).To(BeNil())
				put(ctx, other, "v3")
				reads(ctx, "v3", "the client's retry")
			})

			// write3 is a client's write of v3 by other, conditional with star.
			write3 := func(ctx context.Context, star bool) error {
				p := op.PutParams{Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 4}
				if star {
					p.IfNoneMatch = "*"
				}
				_, err := other.PutObject(ctx, rec, version("v3"), strings.NewReader("body"), p)
				settle(other)
				return err
			}
			// answered checks what a PUT of v3 left by its answer err: a refused
			// one nothing, and any other v3, current until its delete, which
			// removes it.
			answered := func(ctx context.Context, err error, what string) {
				GinkgoHelper()
				if errors.Is(err, op.ErrPreconditionFailed) {
					Expect(listed()).NotTo(ContainElement("v3"), what)
					Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).To(BeNil(), what)
					return
				}
				Expect(err).NotTo(HaveOccurred(), what)
				reads(ctx, "v3", what)
				del(ctx, other, "v3")
				Expect(listed()).NotTo(ContainElement("v3"), what)
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).To(BeNil(), what)
				Expect(current(ctx, other)).NotTo(Equal("v3"), what)
			}

			It("leaves a version whose write succeeded deletable, and none of one it refused, though a radosgw deletes the listed one at any step", func(ctx SpecContext) {
				for _, st := range goneStates()[2:] {
					for _, star := range []bool{false, true} {
						if star && len(st.listed) > 1 {
							continue // the head names v2, which refuses it before any link
						}
						for _, whole := range []bool{false, true} {
							for n := 0; ; n++ {
								what := fmt.Sprintf("%s, if-none-match %t, v2's delete with its clear %t before op %d", st.name, star, whole, n)
								fresh(ctx, r, versioned)
								st.build(ctx)
								w := writer("v2")
								ran := afterRefusal(n, func() {
									linked := slices.Contains(listed(), "v3")
									for _, step := range w.DeleteSteps()[:6] {
										step(ctx)
									}
									if whole && !linked {
										radosgwClear(ctx)
									}
								})
								err := write3(ctx, star)
								clearHooks(oc)
								if !*ran {
									Expect(n).To(BeNumerically(">", 4), what)
									break
								}
								answered(ctx, err, what)
							}
						}
					}
				}
			})

			// dead lists version id at epoch with nothing behind it, as a radosgw's
			// delete of a version whose olh entry is gone leaves it.
			dead := func(id string, epoch uint64) {
				en := rgwcls.DirEntry{Key: indexKey(id), Exists: true, VersionedEpoch: epoch, Flags: rgwcls.FlagVer | rgwcls.FlagCurrent}
				c.Object(rookIndexPool, "", shard).Omap[rgwcls.ListIndexKey(en.Key, epoch)] = encodeAt(en, rel)
			}

			It("takes off the list the versions deleted before the write that nothing is behind", func(ctx SpecContext) {
				for _, st := range []struct {
					name  string
					build func(ctx context.Context)
					left  []string
				}{
					{"radosgw's delete of the lost version", func(ctx context.Context) {
						lostLink(ctx, "v2")
						clock.Add(int64(16 * time.Minute))
						for _, step := range writer("v2").DeleteSteps()[:7] {
							step(ctx)
						}
						radosgwClear(ctx)
					}, nil},
					{"above a version", func(ctx context.Context) {
						goneStates()[2].build(ctx)
						dead("a", 9)
						dead("w", 9)
					}, []string{"v2"}},
					{"as many as it looks for", func(ctx context.Context) {
						goneStates()[0].build(ctx)
						for i := range 16 {
							dead(fmt.Sprintf("d%02d", i), uint64(i)+2)
						}
					}, nil},
					{"a delete marker", func(ctx context.Context) {
						goneStates()[0].build(ctx)
						dead("m", 9)
						omapEntry(rgwcls.ListIndexKey(indexKey("m"), 9), func(en *rgwcls.DirEntry) { en.Flags |= rgwcls.FlagDeleteMarker })
					}, nil},
					{"above 2^32", func(ctx context.Context) {
						goneStates()[2].build(ctx)
						dead("a", 1<<33)
					}, []string{"v2"}},
				} {
					for _, star := range []bool{false, true} {
						what := fmt.Sprintf("%s, if-none-match %t", st.name, star)
						fresh(ctx, r, versioned)
						st.build(ctx)
						err := write3(ctx, star)
						if star && st.left != nil {
							Expect(err).To(MatchError(op.ErrPreconditionFailed), what)
						} else {
							Expect(err).NotTo(HaveOccurred(), what)
							Expect(listed()).To(Equal(append([]string{"v3"}, st.left...)), what)
						}
						answered(ctx, err, what)
						Expect(listed()).To(ConsistOf(st.left), what)
					}
				}
			})

			It("keeps a dead version listed once its data lands before the link, or its list entry has changed", func(ctx SpecContext) {
				for _, landed := range []int{1, 2, 0} { // the steps of a write of a, its index prepare first
					fresh(ctx, r, versioned)
					goneStates()[0].build(ctx)
					dead("a", 9)
					links := 0
					oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if callsMethod(o.Steps(), "bucket_link_olh") {
							if links++; links == 2 {
								for _, step := range writer("a").Steps()[:landed] {
									step(ctx)
								}
								if landed == 0 {
									omapEntry(rgwcls.ListIndexKey(indexKey("a"), 9), func(en *rgwcls.DirEntry) { en.Tag = "changed" })
								}
							}
						}
						return send()
					})
					put(ctx, other, "v3")
					clearHooks(oc)
					Expect(links).To(Equal(3), "the link refused, and sent again")
					reads(ctx, "v3", "")
					if landed > 0 {
						Expect(listed()).To(Equal([]string{"v3", "a"}))
					} else {
						Expect(listed()).To(Equal([]string{"v3"}), "still dead as read again")
					}
				}
			})

			instanceStored := func(id string) bool {
				_, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(indexKey(id), false))
				return ok
			}
			failHead := func(id string, looks *atomic.Int64) {
				oc.setReadOID(func(oid string) error {
					if oid == instanceHeadOID(version(id)) {
						looks.Add(1)
						return &radosclient.Error{Errno: int32(syscall.EIO)}
					}
					return nil
				})
			}

			It("keeps a version whose data is stored, or could not be looked for, and the new one above it deletable", func(ctx SpecContext) {
				for _, unread := range []bool{false, true} {
					for _, next := range []string{"v0", "v3", "DM"} {
						what := fmt.Sprintf("its head unread %t, then %s", unread, next)
						fresh(ctx, r, versioned)
						goneStates()[2].build(ctx)
						delete(c.Object(rookIndexPool, "", shard).Omap, rgwcls.InstanceIndexKey(indexKey("v2"), false))
						entry := c.ListEntries(rookIndexPool, "", shard, "k")[0]
						var looks atomic.Int64
						if unread {
							failHead("v2", &looks)
						}
						write(ctx, other, next)
						oc.setReadOID(nil)
						if unread {
							Expect(looks.Load()).To(BeNumerically(">", 0), what)
						}
						reads(ctx, next, what)
						Expect(listed()).To(Equal([]string{next, "v2"}), what)
						Expect(c.ListEntries(rookIndexPool, "", shard, "k")[1]).To(Equal(entry), what)
						Expect(c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch).To(Equal(entry.VersionedEpoch+1), what)
						Expect(instanceStored("v2")).To(BeTrue(), "%s: the entry the class needs to make it current", what)

						del(ctx, other, c.ListEntries(rookIndexPool, "", shard, "k")[0].Key.Instance)
						reads(ctx, "v2", what)
						Expect(listed()).To(Equal([]string{"v2"}), what)
						del(ctx, other, "v2")
						Expect(listed()).To(BeEmpty(), what)
						Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil(), what)
					}
				}
			})

			It("keeps the null version where it was listed, and the new one above it deletable, though a null write overlaps", func(ctx SpecContext) {
				for _, prep := range []int{1, 3} { // the null write's index prepare, and its whole head write
					for _, st := range []struct {
						name string
						left []string
						lose bool // the null version's instance entry
						late bool // the null write begins after the look
						edit bool // the null version's list entry changes after the look
					}{
						{"on top", []string{"null", "v1"}, false, false, false},
						{"under a named one", []string{"v2", "null", "v1"}, false, false, false},
						{"without its instance entry", []string{"null", "v1"}, true, false, false},
						{"on top, the null write begun after the look", []string{"null", "v1"}, false, true, false},
						{"under a named one, its list entry changed after the look", []string{"v2", "null", "v1"}, false, false, true},
					} {
						for _, ends := range []bool{true, false} {
							what := fmt.Sprintf("the null version %s, %d steps of a null write, the rest sent %t", st.name, prep, ends)
							fresh(ctx, r, suspended)
							put(ctx, s, "v1")
							put(ctx, s, "")
							if len(st.left) == 3 {
								put(ctx, s, "v2")
							}
							radosgwClear(ctx)
							if st.lose {
								delete(c.Object(rookIndexPool, "", shard).Omap, rgwcls.InstanceIndexKey(indexKey(""), false))
							}
							w := writer("")
							begin := func() {
								for _, step := range w.Steps()[:prep] {
									step(ctx)
								}
							}
							links := 0
							if !st.late {
								begin()
							}
							oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
								if callsMethod(o.Steps(), "bucket_link_olh") {
									links++
									if links == 2 && st.late {
										begin()
									}
									if links == 2 && st.edit {
										omapEntry(rgwcls.ListIndexKey(indexKey(""), 3), func(en *rgwcls.DirEntry) { en.Tag = "changed" })
									}
								}
								return send()
							})
							rec.Info.Flags = versioned
							put(ctx, other, "v3")
							clearHooks(oc)
							Expect(links).To(Equal(map[bool]int{false: 2, true: 3}[st.late || st.edit]), what)
							reads(ctx, "v3", what)
							Expect(listed()).To(Equal(append([]string{"v3"}, st.left...)), what)
							null := c.ListEntries(rookIndexPool, "", shard, "k")[len(st.left)-1]
							Expect([]any{null.Key.Instance, null.Flags}).To(Equal([]any{"", rgwcls.FlagVer}), "%s: no longer the current version", what)
							Expect([]any{null.Exists, null.Tag == w.tag}).To(Equal([]any{true, prep == 3}), "%s: the entry of the last null write that completed", what)
							inst := rgwcls.DecodeDirEntry(denc.NewDecoder(index()[rgwcls.InstanceIndexKey(indexKey(""), false)]))
							inst.PendingMap = nil // no op pending there would clear one from the list entry
							Expect(inst).To(Equal(null), what)
							left := st.left
							if ends {
								for _, step := range w.Steps()[prep:] {
									step(ctx)
								}
								left = slices.DeleteFunc(slices.Clone(left), func(id string) bool { return id == "null" })
								reads(ctx, "null", what)
								Expect(listed()).To(Equal(append([]string{"null", "v3"}, left...)), what)
								del(ctx, other, meta.NullInstance)
								reads(ctx, "v3", what)
							}
							for i, id := range append([]string{"v3"}, left...) {
								Expect(listed()).To(Equal(append([]string{"v3"}, left...)[i:]), what)
								reads(ctx, id, what)
								if id == "null" {
									id = meta.NullInstance
								}
								del(ctx, other, id)
							}
							Expect(listed()).To(BeEmpty(), what)
							Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).To(BeNil(), what)
						}
					}
				}
			})

			// lostOverNull lists a null version over v1, or under v2 too, and takes
			// the OLH entry, with before run ahead of the loss.
			lostOverNull := func(ctx context.Context, under bool, before func()) []string {
				GinkgoHelper()
				fresh(ctx, r, suspended)
				put(ctx, s, "v1")
				put(ctx, s, "")
				left := []string{"null", "v1"}
				if under {
					put(ctx, s, "v2")
					left = []string{"v2", "null", "v1"}
				}
				before()
				radosgwClear(ctx)
				return left
			}
			nullEntry := func() rgwcls.DirEntry {
				GinkgoHelper()
				en, ok := c.InstanceEntry(rookIndexPool, "", shard, indexKey(""))
				Expect(ok).To(BeTrue(), "the null version's instance entry")
				return en
			}
			// counted checks that the shard's header counts the key's data entries.
			counted := func(what string) {
				GinkgoHelper()
				entries := uint64(0)
				for k, v := range index() {
					if k != "k" && !strings.HasPrefix(k, rgwcls.InstanceIndexKey(indexKey(""), false)) {
						continue
					}
					if en := rgwcls.DecodeDirEntry(denc.NewDecoder(v)); en.Exists && en.Flags&(rgwcls.FlagVerMarker|rgwcls.FlagDeleteMarker) == 0 {
						entries++
					}
				}
				Expect(c.Header(rookIndexPool, "", shard).Stats[rgwcls.CategoryMain].NumEntries).To(Equal(entries), "%s: the bucket's count", what)
			}
			// drains deletes each of versions, those listed, by its id from the top.
			drains := func(ctx context.Context, versions []string, what string) {
				GinkgoHelper()
				for i, id := range versions {
					Expect(listed()).To(Equal(versions[i:]), what)
					reads(ctx, id, what)
					if id == "null" {
						id = meta.NullInstance
					}
					del(ctx, other, id)
					counted(what)
				}
				Expect(listed()).To(BeEmpty(), what)
			}

			It("keeps the null version as it was stored though a null write that only prepared since the loss cancels, stops or lands late", func(ctx SpecContext) {
				for _, under := range []bool{false, true} {
					for _, lose := range []bool{false, true} {
						if under && lose {
							continue
						}
						for _, ends := range []string{"cancels", "stops", "lands after another write", "cancels after another write"} {
							what := fmt.Sprintf("under a named one %t, its instance entry lost %t, the null write %s", under, lose, ends)
							left := lostOverNull(ctx, under, nothing)
							own := nullEntry()
							if lose {
								delete(c.Object(rookIndexPool, "", shard).Omap, rgwcls.InstanceIndexKey(indexKey(""), false))
							}
							w := writer("")
							w.Prepare(ctx)
							rec.Info.Flags = versioned
							put(ctx, other, "v3")
							reads(ctx, "v3", what)
							en := nullEntry()
							Expect(en.PendingMap).To(HaveLen(1), what)
							Expect(en.PendingMap[0].Tag).To(Equal(w.tag), what)
							own.Flags, en.PendingMap = rgwcls.FlagVer, nil
							Expect(en).To(Equal(own), what)
							counted(what)
							versions := append([]string{"v3"}, left...)
							if strings.HasSuffix(ends, "after another write") {
								put(ctx, other, "v4")
								versions = append([]string{"v4"}, versions...)
							}
							switch {
							case strings.HasPrefix(ends, "cancels"):
								w.Cancel(ctx)
								Expect(nullEntry().PendingMap).To(BeEmpty(), what)
							case strings.HasPrefix(ends, "lands"):
								for _, step := range w.Steps()[1:] {
									step(ctx)
								}
								versions = append([]string{"null"}, slices.DeleteFunc(versions, func(id string) bool { return id == "null" })...)
							}
							counted(what)
							drains(ctx, versions, what)
						}
					}
				}
			})

			It("keeps a null write prepared before the loss able to complete, another prepared since", func(ctx SpecContext) {
				for _, ends := range []string{"cancels", "stops", "stops, its head written", "completes"} {
					what := "the null write since the loss " + ends
					var first *rgwWriter
					left := lostOverNull(ctx, false, func() {
						first = writer("")
						first.tag = "rgw-first"
						first.Prepare(ctx)
					})
					w := writer("")
					w.Prepare(ctx)
					switch ends {
					case "stops, its head written":
						w.HeadWrite(ctx)
					case "completes":
						w.HeadWrite(ctx)
						w.Complete(ctx)
					}
					rec.Info.Flags = versioned
					put(ctx, other, "v3")
					reads(ctx, "v3", what)
					if ends == "cancels" {
						w.Cancel(ctx)
					}
					for _, step := range first.Steps()[1:] {
						step(ctx)
					}
					reads(ctx, "null", what)
					Expect(listed()).To(Equal([]string{"null", "v3", left[1]}), what)
					del(ctx, other, meta.NullInstance)
					del(ctx, other, "v3")
					reads(ctx, "v1", what)
					Expect(listed()).To(Equal([]string{"v1"}), what)
				}
			})

			It("keeps the null version and the new one deletable though rgw-go's own null write cancels", func(ctx SpecContext) {
				left := lostOverNull(ctx, false, nothing)
				own := nullEntry()
				enabled := *rec
				enabled.Info.Flags = versioned
				failed := 0
				ac.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if !writesHead(o) {
						return send()
					}
					failed++
					_, err := other.PutObject(ctx, &enabled, version("v3"), strings.NewReader("body-v3"), op.PutParams{
						Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 7, Tag: "tag-v3",
					})
					Expect(err).NotTo(HaveOccurred())
					settle(other)
					Expect(nullEntry().PendingMap).To(HaveLen(1))
					return 0, &radosclient.Error{Errno: int32(syscall.EIO)}
				})
				_, err := s.PutObject(ctx, rec, version(""), strings.NewReader("never"), op.PutParams{
					Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 5, Tag: "tag-never",
				})
				Expect(err).To(HaveOccurred())
				settle(s)
				clearHooks(ac)
				Expect(failed).To(Equal(1))
				rec.Info.Flags = versioned
				reads(ctx, "v3", "")
				en := nullEntry()
				Expect([]any{en.Exists, en.PendingMap, en.Meta}).To(Equal([]any{true, own.PendingMap, own.Meta}))
				counted("")
				drains(ctx, append([]string{"v3"}, left...), "")
			})

			It("keeps a null delete marker listed at the epoch an entry left of the null version names, though a null write overlaps", func(ctx SpecContext) {
				fresh(ctx, r, suspended)
				put(ctx, s, "v1")
				put(ctx, s, "")
				ik := rgwcls.InstanceIndexKey(indexKey(""), false)
				left := index()[ik]
				del(ctx, s, "")
				Expect(listed()).To(Equal([]string{"DM", "v1"}))
				// Two losses in a row have the class count from 2 twice, so a marker and
				// a null version whose removal was never carried out can share an epoch,
				// and with it the key of a list entry.
				marker := c.ListEntries(rookIndexPool, "", shard, "k")[0]
				c.Object(rookIndexPool, "", shard).Omap[ik] = left
				omapEntry(ik, func(en *rgwcls.DirEntry) { en.VersionedEpoch = marker.VersionedEpoch })
				radosgwClear(ctx)
				writer("").Prepare(ctx)
				rec.Info.Flags = versioned
				put(ctx, other, "v3")
				reads(ctx, "v3", "")
				Expect(listed()[:3]).To(Equal([]string{"v3", "DM", "v1"}))
				del(ctx, other, "v3")
				reads(ctx, "DM", "")
			})

			It("takes the null version's older list entry off once a null write linked first, and keeps the null version listed", func(ctx SpecContext) {
				for _, changed := range []uint64{0, 2, 3} { // the epoch of the null's list entry changed after the look
					what := fmt.Sprintf("the null's list entry at %d changed", changed)
					fresh(ctx, r, suspended)
					put(ctx, s, "v1")
					put(ctx, s, "")
					radosgwClear(ctx)
					links := 0
					oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if !callsMethod(o.Steps(), "bucket_link_olh") {
							return send()
						}
						if links++; links == 2 && changed != 0 {
							omapEntry(rgwcls.ListIndexKey(indexKey(""), changed), func(en *rgwcls.DirEntry) { en.Tag = "changed" })
						}
						ver, err := send()
						if links == 1 { // refused, and radosgw's null write then runs whole
							writer("").Run(ctx)
						}
						return ver, err
					})
					rec.Info.Flags = versioned
					put(ctx, other, "v3")
					clearHooks(oc)
					Expect(links).To(Equal(map[bool]int{true: 2, false: 3}[changed == 0]), what)
					reads(ctx, "v3", what)
					Expect(listed()).To(Equal([]string{"v3", "null", "v1"}), what)
					null := c.ListEntries(rookIndexPool, "", shard, "k")[1]
					Expect(null.VersionedEpoch).To(Equal(uint64(2)), what)
					del(ctx, other, meta.NullInstance)
					del(ctx, other, "v3")
					Expect(listed()).To(Equal([]string{"v1"}), what)
					reads(ctx, "v1", what)
					Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).To(BeNil(), what)
				}
			})

			It("keeps a null version listed whose instance entry names an epoch it is not listed at", func(ctx SpecContext) {
				fresh(ctx, r, suspended)
				put(ctx, s, "v1")
				put(ctx, s, "")
				radosgwClear(ctx)
				omapEntry(rgwcls.InstanceIndexKey(indexKey(""), false), func(en *rgwcls.DirEntry) { en.VersionedEpoch = 2 })
				rec.Info.Flags = versioned
				put(ctx, other, "v3")
				reads(ctx, "v3", "")
				Expect(listed()).To(Equal([]string{"v3", "null", "v1"}))
			})

			It("leaves the null version's entries as they are where the name has an OLH entry", func(ctx SpecContext) {
				fresh(ctx, r, suspended)
				put(ctx, s, "v1")
				put(ctx, s, "")
				radosgwClear(ctx)
				null := []string{rgwcls.InstanceIndexKey(indexKey(""), false), rgwcls.ListIndexKey(indexKey(""), 3)}
				var before map[string][]byte
				links := 0
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					ver, err := send()
					if callsMethod(o.Steps(), "bucket_link_olh") {
						links++
					}
					if links == 1 && before == nil {
						// A plain entry beside an OLH entry is damage: the class makes
						// that entry with a version marker, and converts nothing under one.
						writer("v2").Run(ctx)
						before = index()
						c.Object(rookIndexPool, "", shard).Omap["k"] = before[null[0]]
						omapEntry("k", func(en *rgwcls.DirEntry) { en.Flags, en.VersionedEpoch, en.Tag = 0, 0, "plain" })
					}
					return ver, err
				})
				rec.Info.Flags = versioned
				put(ctx, other, "v3")
				clearHooks(oc)
				Expect(links).To(Equal(2))
				reads(ctx, "v3", "")
				for _, k := range null {
					Expect(before).To(HaveKey(k))
					Expect(index()[k]).To(Equal(before[k]), "%q", k)
				}
			})

			It("sends no link for a client that goes away while it looks for a version's data", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				goneStates()[2].build(ctx)
				delete(c.Object(rookIndexPool, "", shard).Omap, rgwcls.InstanceIndexKey(indexKey("v2"), false))
				for _, step := range writer("v3").Steps()[:3] {
					step(ctx)
				}
				client, goes := context.WithCancel(ctx)
				defer goes()
				oc.setReadOID(func(oid string) error {
					if oid == instanceHeadOID(version("v2")) {
						goes()
						return context.Canceled
					}
					return nil
				})
				var links atomic.Int64
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_link_olh") {
						links.Add(1)
					}
					return send()
				})
				err := other.SetOLHForTest(client, rec, version("v3"), driver.OLHLink{})
				settle(other)
				oc.setReadOID(nil)
				clearHooks(oc)
				Expect(err).To(MatchError(context.Canceled))
				Expect(links.Load()).To(Equal(int64(1)), "the one refused before the look")
				Expect(listed()).To(Equal([]string{"v2"}))
			})

			It("looks for the data of 16 versions, and takes none it did not look for off the list", func(ctx SpecContext) {
				fresh(ctx, r, versioned)
				goneStates()[0].build(ctx)
				for i := range 20 {
					dead(fmt.Sprintf("d%02d", i), uint64(i)+2)
				}
				put(ctx, other, "v3")
				reads(ctx, "v3", "")
				Expect(listed()).To(Equal([]string{"v3", "d03", "d02", "d01", "d00"}))
				Expect([]bool{instanceStored("d03"), instanceStored("d02")}).To(Equal([]bool{true, false}))
				del(ctx, other, "v3")
				Expect(listed()).To(Equal([]string{"d03", "d02", "d01", "d00"}))
				Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).To(BeNil())
				st, err := other.StatObject(ctx, rec, version(""))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeFalse())
				_, err = other.DeleteObject(ctx, rec, version("d03"), op.DeleteParams{MarkerOwner: alice})
				Expect(err).To(MatchError(op.ErrNoSuchKey), "which S3 answers 204")
				settle(other)
				Expect(listed()).To(Equal([]string{"d03", "d02", "d01", "d00"}))
			})

			It("removes and restores index entries before the class's link, whose own writes then stand", func(ctx SpecContext) {
				fresh(ctx, r, suspended)
				goneStates()[0].build(ctx)
				for _, step := range writer("").Steps()[:3] {
					step(ctx)
				}
				tag := func(key string) string {
					return rgwcls.DecodeDirEntry(denc.NewDecoder(index()[key])).Tag
				}
				plain := tag("k")
				Expect(plain).NotTo(BeEmpty())
				dead("", 1)
				dead("a", 9)
				rec.Info.Flags = versioned
				var order []string
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(o.Steps(), "bucket_link_olh") {
						order = nil
						for _, st := range o.Steps() {
							switch st := st.(type) {
							case *radosclient.OmapRmKeysStep:
								order = append(order, "remove")
							case *radosclient.OmapSetStep:
								order = append(order, "restore")
							case *radosclient.ExecStep:
								if st.Method == "bucket_link_olh" {
									order = append(order, "link")
								}
							}
						}
					}
					return send()
				})
				put(ctx, other, "v3")
				clearHooks(oc)
				Expect(order).To(Equal([]string{"remove", "restore", "link"}))
				reads(ctx, "v3", "")
				Expect(listed()).To(Equal([]string{"v3", "null"}))
				Expect(tag(rgwcls.InstanceIndexKey(indexKey(""), false))).To(Equal(plain), "the null version's, from the plain entry the class converts")
			})

			It("keeps a null version and a null delete marker listed, their instance entries under keys of their own", func(ctx SpecContext) {
				for _, id := range []string{"null", "DM"} {
					fresh(ctx, r, suspended)
					lostAfter(ctx, func() {
						if id == "DM" {
							del(ctx, other, "")
						} else {
							put(ctx, other, "")
						}
					})
					rec.Info.Flags = versioned
					own, others := rgwcls.InstanceIndexKey(indexKey(""), id == "DM"), rgwcls.InstanceIndexKey(indexKey(""), id != "DM")
					entry := index()[own]
					Expect(entry).NotTo(BeEmpty())
					put(ctx, other, "v3")
					reads(ctx, "v3", id)
					Expect(listed()).To(Equal([]string{"v3", id}))
					Expect(index()).To(HaveKeyWithValue(own, entry))
					Expect(index()).NotTo(HaveKey(others), "nothing restored under the other's key")
				}
			})

			It("keeps a null version, a null delete marker and an id that names no head listed, though nothing of them is stored", func(ctx SpecContext) {
				for _, st := range []struct {
					id   string
					flag uint16
					want string
				}{{"", 0, "null"}, {"", rgwcls.FlagDeleteMarker, "DM"}, {"x_y", 0, "x_y"}} {
					fresh(ctx, r, versioned)
					goneStates()[0].build(ctx)
					dead(st.id, 9)
					omapEntry(rgwcls.ListIndexKey(indexKey(st.id), 9), func(en *rgwcls.DirEntry) { en.Flags |= st.flag })
					put(ctx, other, "v3")
					reads(ctx, "v3", st.want)
					Expect(listed()).To(Equal([]string{"v3", st.want}))
					del(ctx, other, "v3")
					Expect(listed()).To(Equal([]string{st.want}))
				}
			})

			// afterLink runs act once v3's link of other's has landed, before its
			// check, over radosgw's write of w linked since the condition's.
			afterLink := func(ctx context.Context, act func(own uint64)) {
				acted := false
				oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
					link := callsMethod(o.Steps(), "bucket_link_olh")
					if link && !acted {
						for _, step := range writer("w").Steps()[:6] {
							step(ctx)
						}
					}
					ver, err := send()
					if link && !acted {
						acted = true
						act(c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch)
					}
					return ver, err
				})
			}

			It("counts a listed version against a conditional write unless nothing of it is found stored", func(ctx SpecContext) {
				for _, stored := range []string{"nothing", "its data", "unread", "more than it looks for"} {
					fresh(ctx, r, versioned)
					var looks atomic.Int64
					afterLink(ctx, func(own uint64) {
						delete(c.Object(rookIndexPool, "", shard).Omap, rgwcls.InstanceIndexKey(indexKey("w"), false))
						if stored == "nothing" || stored == "more than it looks for" {
							c.Remove(testDataPool, "", instanceHeadOID(version("w")))
						}
						for i := range 16 {
							if stored == "more than it looks for" {
								dead(fmt.Sprintf("a%02d", i), own-1)
							}
						}
						if stored == "unread" {
							failHead("w", &looks)
						}
					})
					err := write3(ctx, true)
					oc.setReadOID(nil)
					clearHooks(oc)
					if stored == "nothing" {
						Expect(err).NotTo(HaveOccurred())
						Expect(listed()).To(Equal([]string{"v3", "w"}))
						reads(ctx, "v3", "")
						continue
					}
					Expect(err).To(HaveOccurred(), stored)
					Expect(err).NotTo(MatchError(op.ErrPreconditionFailed), "%s: v3 stays, as the class cannot unlink it", stored)
					Expect(listed()).To(ContainElements("v3", "w"), stored)
					if stored == "unread" {
						Expect(looks.Load()).To(BeNumerically(">", 0))
						Expect(err).To(MatchError(ContainSubstring("input/output error")), "the look's own error")
					}
				}
			})

			It("never answers a conditional write refused while its version stays listed", func(ctx SpecContext) {
				for _, unread := range []bool{false, true} { // the listing after the unlink
					fresh(ctx, r, versioned)
					afterLink(ctx, func(own uint64) { dead("a", own-1) })
					var lists atomic.Int64
					oc.setReadCtx(func(_ context.Context, o *radosclient.ReadOp) error {
						if callsMethod(o.Steps(), "bucket_list") && slices.Contains(listed(), "v3") && lists.Add(1) > 1 && unread {
							return &radosclient.Error{Errno: int32(syscall.EIO)}
						}
						return nil
					})
					err := write3(ctx, true)
					oc.setReadCtx(nil)
					clearHooks(oc)
					Expect(lists.Load()).To(BeEquivalentTo(2))
					Expect(err).To(MatchError(op.ErrInternalError))
					Expect(err).NotTo(MatchError(op.ErrPreconditionFailed))
					Expect(listed()).To(Equal([]string{"v3", "a", "w"}))
					reads(ctx, "v3", "")
				}
			})

			It("never names epoch 1, which the class gives a converted plain entry", func(ctx SpecContext) {
				epochs, ran := map[uint64]bool{}, 0
				for n := range 7 {
					fresh(ctx, r, versioned)
					goneStates()[0].build(ctx)
					links, seen, armed, removed := 0, 0, false, false
					oc.setBeforeRead(func(*radosclient.ReadOp) {
						if armed && !removed {
							if seen == n {
								removed = true
								del(ctx, s, "w2")
							}
							seen++
						}
					})
					oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if !callsMethod(o.Steps(), "bucket_link_olh") {
							return send()
						}
						if links++; links == 2 {
							put(ctx, s, "w2")
						}
						ver, err := send()
						armed = armed || links == 2
						return ver, err
					})
					Expect(write3(ctx, false)).To(Succeed())
					clearHooks(oc)
					if removed {
						ran++
					}
					reads(ctx, "v3", fmt.Sprintf("n=%d", n))
					epochs[c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch] = true
				}
				Expect(ran).To(BeNumerically(">", 2))
				Expect(epochs).To(HaveKey(uint64(2)), "the head and the entry replaced whole")
				Expect(epochs).NotTo(HaveKey(uint64(1)))
			})

			It("leaves nothing of a write whose client goes away during the look", func(ctx SpecContext) {
				failed := 0
				for n := 0; ; n++ {
					what := fmt.Sprintf("gone at read %d of the shard after the refusal", n)
					fresh(ctx, r, versioned)
					goneStates()[2].build(ctx)
					for _, step := range writer("v3").Steps()[:3] {
						step(ctx)
					}
					left := pending()
					client, goes := context.WithCancel(ctx)
					looks, seen, went := false, 0, false
					oc.setWriteCtx(func(wctx context.Context, o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						if wctx.Err() != nil {
							return 0, wctx.Err()
						}
						ver, err := send()
						looks = looks || errors.Is(err, radosclient.ErrCanceled) && callsMethod(o.Steps(), "bucket_link_olh")
						return ver, err
					})
					oc.setReadCtx(func(rctx context.Context, o *radosclient.ReadOp) error {
						if looks && slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
							_, vals := st.(*radosclient.OmapGetValsStep)
							_, keys := st.(*radosclient.OmapGetValsByKeysStep)
							return vals || keys
						}) {
							if seen == n {
								went = true
								goes()
							}
							seen++
						}
						return rctx.Err()
					})
					err := other.SetOLHForTest(client, rec, version("v3"), driver.OLHLink{})
					settle(other)
					oc.setReadCtx(nil)
					oc.setWriteCtx(nil)
					goes()
					if !went {
						Expect(err).NotTo(HaveOccurred(), what)
						reads(ctx, "v3", what)
						break
					}
					if err == nil {
						reads(ctx, "v3", what)
						continue
					}
					failed++
					Expect(err).To(MatchError(context.Canceled), what)
					Expect(listed()).To(Equal([]string{"v2"}), what)
					Expect(pending()).To(Equal(left), what)
					Expect(c.Object(testDataPool, "", instanceHeadOID(version("v3")))).To(BeNil(), what)
				}
				Expect(failed).To(BeNumerically(">=", 2), "the look's reads")
			})

			It("keeps an epoch its caller gave", func(ctx SpecContext) {
				for _, epoch := range []uint64{2, 9} {
					fresh(ctx, r, versioned)
					goneStates()[0].build(ctx)
					for _, step := range writer("v3").Steps()[:3] {
						step(ctx)
					}
					Expect(other.SetOLHForTest(ctx, rec, version("v3"), driver.OLHLink{Epoch: epoch})).To(Succeed())
					Expect(c.ListEntries(rookIndexPool, "", shard, "k")[0].VersionedEpoch).To(Equal(epoch))
				}
			})

			It("tells a link given an index entry to compare from one an entry of radosgw's refused", func(ctx SpecContext) {
				for _, moved := range []bool{false, true} {
					fresh(ctx, r, versioned)
					goneStates()[0].build(ctx)
					for _, step := range writer("v3").Steps()[:3] {
						step(ctx)
					}
					k := rgwcls.InstanceIndexKey(indexKey("v3"), false)
					entry := rgwcls.BIEntry{Type: rgwcls.BIIndexInstance, Idx: k, Data: slices.Clone(index()[k])}
					afterRefusal(2, func() {
						if moved {
							omapEntry(k, func(en *rgwcls.DirEntry) { en.Tag = "moved" })
							return
						}
						for _, step := range writer("v2").Steps()[:6] {
							step(ctx)
						}
					})
					err := other.SetOLHForTest(ctx, rec, version("v3"), driver.OLHLink{KeepVersion: true, Entry: &entry})
					clearHooks(oc)
					if moved {
						Expect(err).To(MatchError(driver.ErrRelinkMoved))
						Expect(listed()).To(BeEmpty())
						continue
					}
					Expect(err).NotTo(HaveOccurred())
					reads(ctx, "v3", "")
				}
			})

			It("answers a conditional write by the versions listed, and shows the one that refuses it", func(ctx SpecContext) {
				for i, want := range []string{"", "", "v2"} {
					fresh(ctx, r, versioned)
					goneStates()[i].build(ctx)
					_, err := other.PutObject(ctx, rec, version("v3"), strings.NewReader("body"), op.PutParams{
						Attrs: map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}, Size: 4, IfNoneMatch: "*",
					})
					settle(other)
					if want == "" {
						Expect(err).NotTo(HaveOccurred())
						reads(ctx, "v3", goneStates()[i].name)
						continue
					}
					Expect(err).To(MatchError(op.ErrPreconditionFailed))
					reads(ctx, want, goneStates()[i].name)
					Expect(listed()).To(Equal([]string{"v2"}))
				}
			})

			// The review's findings, each a way the first repair broke a key the
			// gateway without one answers.
			It("deletes the null version for good though a null write followed the loss", func(ctx SpecContext) {
				for _, by := range []string{"radosgw", "rgw-go", "rgw-go marker"} {
					fresh(ctx, r, suspended)
					lostAfter(ctx, func() { put(ctx, other, "") })
					switch by {
					case "radosgw":
						writer("").Run(ctx)
					case "rgw-go":
						put(ctx, other, "")
					default:
						del(ctx, other, "")
					}
					current(ctx, other)
					del(ctx, other, meta.NullInstance)
					for range 2 {
						Expect(current(ctx, other)).NotTo(Equal("null"), by)
					}
				}
			})

			It("answers a delete of the lost null version as before there was a repair, and never makes it current", func(ctx SpecContext) {
				fresh(ctx, r, suspended)
				lostAfter(ctx, func() { put(ctx, other, "") })
				_, err := other.DeleteObject(ctx, rec, version(meta.NullInstance), op.DeleteParams{MarkerOwner: alice})
				settle(other)
				Expect(err).To(MatchError(op.ErrNoSuchKey), "which S3 answers 204")
				before := current(ctx, other)
				heal(ctx, other)
				Expect(current(ctx, other)).To(Equal(before))
			})

			It("never answers a delete by version id with success and keeps the version, a null write under way", func(ctx SpecContext) {
				for n := range 7 {
					fresh(ctx, r, suspended)
					lostLink(ctx, "v2")
					w := writer("")
					for _, step := range w.Steps()[:n] {
						step(ctx)
					}
					_, err := other.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{MarkerOwner: alice})
					settle(other)
					if err != nil {
						continue
					}
					Expect(c.Object(testDataPool, "", instanceHeadOID(version("v2")))).To(BeNil(), "after step %d", n)
					for _, step := range w.Steps()[min(n, 6):6] { // through its link, for the read to replay
						step(ctx)
					}
					Expect(current(ctx, other)).To(Equal("null"), "after step %d", n)
				}
			})

			It("completes a write whose look for the loss failed, and fails a delete, whose client deletes again", func(ctx SpecContext) {
				for _, remove := range []bool{false, true} {
					fresh(ctx, r, versioned)
					lostLink(ctx, "v2")
					failed := false
					oc.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
						ver, err := send()
						if errors.Is(err, radosclient.ErrCanceled) && !failed {
							failed = true
							c.FailNextRead(rookIndexPool, "", shard, syscall.EIO)
						}
						return ver, err
					})
					if remove {
						_, err := other.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{MarkerOwner: alice})
						settle(other)
						Expect(err).To(HaveOccurred())
						Expect(err).NotTo(Or(MatchError(op.ErrNoSuchKey), MatchError(op.ErrConcurrentModification)), "which S3 answers 204")
						del(ctx, other, "v2")
						gone(ctx)
						continue
					}
					put(ctx, other, "v3")
					Expect(listed()).To(ConsistOf("v2", "v3"))
				}
			})

			It("sends nothing more for a request on a whole key, or for one whose head has no op pending", func(ctx SpecContext) {
				ops := func(fn func()) int {
					n := atOp(ac, -1, nil)
					fn()
					clearHooks(ac)
					return int(n.Load())
				}
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				Expect([]int{
					ops(func() { Expect(current(ctx, s)).To(Equal("v1")) }),
					ops(func() { put(ctx, s, "v2") }),
					ops(func() { del(ctx, s, "") }),
					ops(func() { Expect(current(ctx, s)).To(Equal("DM")) }),
					ops(func() { del(ctx, s, "v2") }),
					ops(func() { del(ctx, s, "v1") }),
				}).To(Equal([]int{2, 10, 6, 1, 12, 12}), "the ops each sent before there was a repair")

				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				c.Remove(testDataPool, "", instanceHeadOID(version("v1")))
				Expect(ops(func() { Expect(current(ctx, s)).To(Equal(headGone)) })).To(Equal(2), "the current version's head gone")
				fresh(ctx, r, versioned)
				put(ctx, s, "v1")
				failClear(ctx, nothing)
				Expect(ops(func() { Expect(current(ctx, s)).To(Equal(headGone)) })).To(Equal(2), "a deleted key's head left behind")
			})
		})
	}
})
