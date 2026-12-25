//go:build integration

package driver_test

import (
	"bytes"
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

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// dieAt runs fn through a gateway of its own that dies at the n-th write, from
// 1, to b's index or to the data pool before b's name goes, and reports whether
// it got that far. That write and every later op of any kind fail, so nothing
// the gateway does from then on reaches RADOS, as when its process dies.
//
// A purge sends index completions and a listing's repairs without waiting for
// them. So the gateway counts a write, and dies at it, before it sends the
// removal of the name or not at all: once the bucket is gone, no retry finds
// the OLH heads of its keys.
func (f *removalSite) dieAt(ctx context.Context, n int, fn func(st *driver.Store) error) bool {
	GinkgoHelper()
	g := f.c.gateway(ctx, nil)
	index, data := cephtap.In(f.c.Place(rookIndexPool, "")), cephtap.In(f.c.Place(testDataPool, ""))
	var (
		mu           sync.Mutex
		writes       int
		unnamed, end bool
	)
	g.Tap.Before(func(context.Context, cephtap.Op) {
		mu.Lock()
		defer mu.Unlock()
		unnamed = true
	}, cephtap.Has[*radosclient.RemoveStep], f.c.At(rookMetaPool, rookRoot, "b"))
	g.Tap.Before(func(context.Context, cephtap.Op) {
		mu.Lock()
		defer mu.Unlock()
		if unnamed || end {
			return
		}
		writes++
		if writes == n {
			end = true
			Expect(g.Tap.Direct.Close()).To(Succeed())
		}
	}, cephtap.Writes, func(o cephtap.Op) bool { return index(o) || data(o) })
	err := fn(g.Store.Store)
	mu.Lock()
	defer mu.Unlock()
	if !end {
		Expect(err).NotTo(HaveOccurred(), "a gateway that lived")
	}
	return end
}

// purgeThrough is DELETE /admin/bucket of b through st.
func (f *removalSite) purgeThrough(ctx context.Context, st *driver.Store, bypass bool) error {
	o := op.NewRemoveBucketAdmin()
	o.Bucket, o.PurgeObjects, o.BypassGC = "b", !bypass, bypass
	return f.run(ctx, st.Env(), o)
}

// shardOf is the name of rec's index shard that holds an entry whose key
// begins with prefix, and that key.
func (f *removalSite) shardOf(rec *op.BucketRecord, prefix string) (shard, key string) {
	GinkgoHelper()
	for _, oid := range f.indexObjects(rec) {
		for _, k := range slices.Sorted(maps.Keys(f.c.Object(rookIndexPool, "", oid).Omap)) {
			if strings.HasPrefix(k, prefix) {
				return oid, k
			}
		}
	}
	Fail(fmt.Sprintf("no index entry begins with %q", prefix))
	return "", ""
}

// setFlags sets flags on b's record.
func (f *removalSite) setFlags(ctx context.Context, flags uint32) {
	GinkgoHelper()
	cur := f.record(ctx, f.s)
	cur.Info.Flags |= flags
	Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
}

// deleteCurrent deletes name in b naming no version.
func (f *removalSite) deleteCurrent(ctx context.Context, name string) {
	GinkgoHelper()
	_, err := f.s.DeleteObject(ctx, f.record(ctx, f.s), meta.ObjKey{Name: name}, op.DeleteParams{})
	Expect(err).NotTo(HaveOccurred())
	settle(f.s)
}

// removalFills is what b holds when its purge dies.
var removalFills = map[string]func(ctx context.Context, f *removalSite){
	"two versions": func(ctx context.Context, f *removalSite) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.put(ctx, f.s, "k")
	},
	"a version under a delete marker": func(ctx context.Context, f *removalSite) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.deleteCurrent(ctx, "k")
	},
	"a delete marker alone": func(ctx context.Context, f *removalSite) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.deleteCurrent(ctx, "k")
	},
	"a version over a null version": func(ctx context.Context, f *removalSite) {
		f.put(ctx, f.s, "k")
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
	},
	"a null version over a version": func(ctx context.Context, f *removalSite) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.setFlags(ctx, meta.BucketVersionsSuspended)
		f.put(ctx, f.s, "k")
	},
	"a null delete marker over a version": func(ctx context.Context, f *removalSite) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.setFlags(ctx, meta.BucketVersionsSuspended)
		f.deleteCurrent(ctx, "k")
	},
	// The OLH that a radosgw's write naming a version leaves on a bucket never
	// versioned, whose DELETE keeps it with no version (nullRemoval).
	"a key with no version left, on a bucket never versioned": func(ctx context.Context, f *removalSite) {
		f.setFlags(ctx, meta.BucketVersioned)
		v := f.put(ctx, f.s, "k")
		f.setFlags(ctx, meta.BucketVersionsSuspended)
		f.put(ctx, f.s, "k")
		cur := f.record(ctx, f.s)
		Expect(f.s.DeleteObject(ctx, cur, v, op.DeleteParams{})).Error().NotTo(HaveOccurred())
		cur.Info.Flags &^= meta.BucketVersioned | meta.BucketVersionsSuspended
		Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
		f.deleteCurrent(ctx, "k")
		Expect(f.data(cur)).To(HaveLen(1), "the olh head")
		f.put(ctx, f.s, "plain")
		f.put(ctx, f.s, "plain2")
	},
}

// removalRetries is how that purge is asked for again.
var removalRetries = map[string]func(ctx context.Context, f *removalSite) error{
	"by name": func(ctx context.Context, f *removalSite) error { return f.removeBucket(ctx, false) },
	"by user": func(ctx context.Context, f *removalSite) error { return f.removeUser(ctx, "alice") },
}

var _ = Describe("a purge retried after a gateway died in a version's removal", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var f *removalSite
			BeforeEach(func(ctx SpecContext) { f = newRemovalSite(ctx) })

			for what, fill := range removalFills {
				for how, retry := range removalRetries {
					for _, bypass := range []bool{false, true} {
						for _, turn := range turns(2) {
							It(fmt.Sprintf("leaves nothing of %s, retried %s, bypass-gc %t", what, how, bypass)+turn.name, func(ctx SpecContext) {
								var left []string
								n := turn.first
								for ; ; n += turn.step {
									if n > turn.first {
										f = newRemovalSite(ctx)
									}
									rec := f.create(ctx, 0)
									fill(ctx, f)
									if !f.dieAt(ctx, n, func(st *driver.Store) error { return f.purgeThrough(ctx, st, bypass) }) {
										break
									}
									f.ahead.Add(int64(time.Second))
									Expect(retry(ctx, f)).To(Succeed(), "death at write %d", n)
									if d := f.data(rec); len(d) > 0 {
										left = append(left, fmt.Sprintf("write %d: %d objects", n, len(d)))
										continue
									}
									f.gone(ctx, rec)
								}
								Expect(n).To(BeNumerically(">", 5), "the purge's writes")
								Expect(left).To(BeEmpty(), "of %d writes", n-1)
							})
						}
					}
				}
			}
		})
	}
})

// editShard changes what the index shard oid stores, as only damage does.
func (f *removalSite) editShard(oid string, edit func(omap map[string][]byte)) {
	GinkgoHelper()
	f.c.Edit(rookIndexPool, "", oid, func(o *cephstate.Object) { edit(o.Omap) })
}

// leave takes the list entries of name's versions, as the unlink of each
// does before its replay, so that only the rest of rec's index knows of them.
func (f *removalSite) leave(rec *op.BucketRecord, name string) {
	GinkgoHelper()
	taken := 0
	lists := func(k string, _ []byte) bool { return strings.HasPrefix(k, name+"\x00v") }
	for _, oid := range f.indexObjects(rec) {
		listed := f.c.Object(rookIndexPool, "", oid).Clone().Omap
		before := len(listed)
		if maps.DeleteFunc(listed, lists); len(listed) < before {
			taken += before - len(listed)
			f.editShard(oid, func(omap map[string][]byte) { maps.DeleteFunc(omap, lists) })
		}
	}
	Expect(taken).To(BeNumerically(">", 0), "versions of %s listed", name)
}

// entriesReads are the reads of a gateway: how often it read each shard's
// entries, whatever their name (rgw.BIList).
type entriesReads struct {
	mu     sync.Mutex
	shards map[string]int
}

// watched is a gateway of its own on f's cluster that runs change before each
// read of a shard's entries, with the read's number from 1.
func (f *removalSite) watched(ctx context.Context, kv map[string]string, change func(n int)) (*cephsite.Gateway, *entriesReads) {
	GinkgoHelper()
	g, t := f.c.gateway(ctx, kv), &entriesReads{shards: map[string]int{}}
	g.Tap.Before(func(_ context.Context, o cephtap.Op) {
		t.mu.Lock()
		t.shards[o.OID]++
		n := 0
		for _, c := range t.shards {
			n += c
		}
		t.mu.Unlock()
		if change != nil {
			change(n)
		}
	}, cephtap.Reads, cephtap.Calls("bi_list"))
	return g, t
}

// readsRaw takes a read of the index past the plain entries by the omap's own
// call, which the finish of a damaged shard sends.
func readsRaw(o cephtap.Op) bool {
	return cephtap.Reads(o) && slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		g, ok := st.(*radosclient.OmapGetValsStep)
		return ok && strings.HasPrefix(g.StartAfter, "\x80100")
	})
}

var _ = Describe("a purge of a bucket whose index knows more than it lists", cephtest.CheckCluster, func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var (
				f   *removalSite
				rec *op.BucketRecord
			)
			BeforeEach(func(ctx SpecContext) {
				f = newRemovalSite(ctx)
				rec = f.create(ctx, meta.BucketVersioned)
				rec.Info.Quota = meta.Quota{Enabled: true, MaxSize: -1, MaxObjects: -1}
				Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
				rec = f.record(ctx, f.s)
			})
			versionOID := func(key meta.ObjKey) string {
				return rec.Info.Bucket.Marker + "__:" + key.Instance + "_" + key.Name
			}
			putBig := func(ctx context.Context, name string) meta.ObjKey {
				GinkgoHelper()
				key := meta.ObjKey{Name: name, Instance: meta.NewInstance()}
				_, err := f.s.PutObject(ctx, f.record(ctx, f.s), key, bytes.NewReader(bytes.Repeat([]byte("v"), 9<<20)), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 9 << 20})
				Expect(err).NotTo(HaveOccurred())
				settle(f.s)
				return key
			}
			// untailed is the bucket's data but the tails queued for the
			// garbage collector.
			untailed := func() []string {
				queued := chainOIDs(garbage(f.c))
				return slices.DeleteFunc(f.data(rec), func(oid string) bool { return slices.Contains(queued, oid) })
			}

			It("leaves nothing when it dies itself, at each of its writes, in what an earlier one left", func(ctx SpecContext) {
				n := 1
				for ; ; n++ {
					if n > 1 {
						f = newRemovalSite(ctx)
						rec = f.create(ctx, meta.BucketVersioned)
					}
					f.put(ctx, f.s, "k")
					f.put(ctx, f.s, "k")
					f.put(ctx, f.s, "other")
					f.leave(rec, "k")
					f.leave(rec, "other")
					if !f.dieAt(ctx, n, func(st *driver.Store) error { return f.purgeThrough(ctx, st, false) }) {
						break
					}
					Expect(f.removeBucket(ctx, false)).To(Succeed(), "death at write %d", n)
					f.gone(ctx, rec)
				}
				Expect(n).To(Equal(6), "one write for each of three versions and two OLH entries")
				f.gone(ctx, rec)
			})

			for what, olh := range map[string]bool{"": true, ", with the OLH entry gone": false} {
				It("leaves nothing when RemoveDamagedVersions died at each of its writes"+what, func(ctx SpecContext) {
					n := 1
					for ; ; n++ {
						f = newRemovalSite(ctx)
						rec = f.create(ctx, meta.BucketVersioned)
						keys := []meta.ObjKey{f.put(ctx, f.s, "k"), f.put(ctx, f.s, "k")}
						plain := f.record(ctx, f.s)
						plain.Info.Flags &^= meta.BucketVersioned
						for _, k := range keys {
							_, err := f.s.DeleteObject(ctx, plain, k, op.DeleteParams{})
							Expect(err).NotTo(HaveOccurred())
						}
						settle(f.s)
						if !olh {
							shard, key := f.shardOf(rec, "\x801001_k")
							f.c.RemoveEntry(rookIndexPool, "", shard, key)
						}
						if !f.dieAt(ctx, n, func(st *driver.Store) error {
							_, err := st.RemoveDamagedVersions(ctx, rec, keys[0])
							return err
						}) {
							break
						}
						Expect(f.removeBucket(ctx, false)).To(Succeed(), "death at write %d", n)
						f.gone(ctx, rec)
					}
					Expect(n).To(BeNumerically(">", 2), "the repair's writes")
				})
			}

			It("removes a version under a legal hold, its tails and a null version's queued, by a bypass-gc purge too", func(ctx SpecContext) {
				for _, bypass := range []bool{false, true} {
					held := putBig(ctx, "k")
					f.c.Edit(testDataPool, "", versionOID(held), func(o *cephstate.Object) {
						o.Xattrs[meta.AttrObjectLegalHold] = encode(meta.ObjectLegalHold{Status: "ON"})
					})
					f.setFlags(ctx, meta.BucketVersionsSuspended)
					_, err := f.s.PutObject(ctx, f.record(ctx, f.s), meta.ObjKey{Name: "k"}, bytes.NewReader(bytes.Repeat([]byte("n"), 9<<20)), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 9 << 20})
					Expect(err).NotTo(HaveOccurred())
					settle(f.s)
					f.leave(rec, "k")
					before := f.data(rec)
					Expect(len(before)).To(BeNumerically(">=", 6), "two heads and their tails")

					Expect(f.removeBucket(ctx, bypass)).To(Succeed())
					Expect(untailed()).To(BeEmpty())
					Expect(f.data(rec)).To(HaveLen(len(before)-2), "every tail stays until it is collected")
					Expect(f.indexObjects(rec)).To(BeEmpty())
					rec = f.create(ctx, meta.BucketVersioned)
				}
			})

			It("releases a copy's own reference to its tails, and leaves the object of the other bucket", func(ctx SpecContext) {
				other, err := f.s.CreateBucket(ctx, op.CreateBucketParams{
					Name: "c", Owner: bobOwner, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
					Attrs: attrsWithACL(bobOwner), Exclusive: true,
				})
				Expect(err).NotTo(HaveOccurred())
				body := bytes.Repeat([]byte("v"), 9<<20)
				_, err = f.s.PutObject(ctx, other, meta.ObjKey{Name: "k"}, bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(bobOwner), Size: 9 << 20})
				Expect(err).NotTo(HaveOccurred())
				settle(f.s)
				st, err := f.s.PrefetchObject(ctx, other, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				key := meta.ObjKey{Name: "k", Instance: meta.NewInstance()}
				_, err = f.s.CopyObject(ctx, st, rec, key, op.CopyParams{Attrs: attrsWithACL(aliceOwner)})
				Expect(err).NotTo(HaveOccurred())
				settle(f.s)
				tag := string(f.c.Object(testDataPool, "", versionOID(key)).Xattrs[meta.AttrIDTag])
				f.leave(rec, "k")
				writes := f.c.Writes(testDataPool, "", other.Info.Bucket.Marker+"_k")

				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
				Expect(f.c.Writes(testDataPool, "", other.Info.Bucket.Marker+"_k")).To(Equal(writes), "nothing written to the other bucket's head")
				gc := garbage(f.c)
				Expect(gc).To(HaveLen(1))
				Expect(gc[0].Tag).To(Equal(tag), "the copy's reference")
				st, err = f.s.PrefetchObject(ctx, other, meta.ObjKey{Name: "k"})
				Expect(err).NotTo(HaveOccurred())
				var out bytes.Buffer
				Expect(f.s.ReadObject(ctx, st, op.ByteRange{Length: st.Size}, &out)).To(Succeed())
				Expect(out.Bytes()).To(Equal(body))
			})

			It("removes a version only the key's OLH log still names", func(ctx SpecContext) {
				key := f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, instance := f.shardOf(rec, "\x801000_k")
				f.c.RemoveEntry(rookIndexPool, "", shard, instance)
				olh, _ := f.c.OLHEntry(rookIndexPool, "", shard, "k")
				olh.PendingLog = map[uint64][]rgwcls.OLHLogEntry{3: {{Epoch: 3, Op: rgwcls.OLHOpRemoveInstance, OpTag: "t", Key: rgwcls.ObjKey{Name: "k", Instance: key.Instance}}}}
				f.c.PutEntry(rookIndexPool, "", shard, rgwcls.OLHDataKey("k"), olh)

				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})

			for _, page := range []uint32{1, 2, 3} {
				It(fmt.Sprintf("goes through every page of a shard, at %d entries a page", page), func(ctx SpecContext) {
					DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(page))
					for i := range 6 {
						name := fmt.Sprintf("k%d", i)
						f.put(ctx, f.s, name)
						f.put(ctx, f.s, name)
						f.leave(rec, name)
					}
					Expect(f.removeBucket(ctx, false)).To(Succeed())
					f.gone(ctx, rec)
				})
			}
			It("goes through every page past the plain entries of names in another script", func(ctx SpecContext) {
				DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(2))
				for _, name := range []string{"é", "ü", "日本", "k", "語", "字"} {
					f.put(ctx, f.s, name)
					f.leave(rec, name)
				}
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})

			for what, prefix := range map[string]string{"an instance entry": "\x801000_k", "an OLH entry": "\x801001_k"} {
				for _, page := range []uint32{1000, 3} {
					It(fmt.Sprintf("removes the bucket and the objects past %s that does not decode, at %d entries a page", what, page), func(ctx SpecContext) {
						DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(page))
						for _, name := range []string{"k", "k", "other", "third"} {
							f.put(ctx, f.s, name)
						}
						for _, name := range []string{"k", "other", "third"} {
							f.leave(rec, name)
						}
						shard, key := f.shardOf(rec, prefix)
						f.editShard(shard, func(omap map[string][]byte) { omap[key] = []byte("damaged") })

						Expect(f.removeBucket(ctx, false)).To(Succeed())
						f.gone(ctx, rec)
						Expect(f.logs.String()).To(ContainSubstring("does not decode"))
					})
				}
			}
			It("removes a bucket whose entries name what no request can, and logs each object it leaves", func(ctx SpecContext) {
				DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(2))
				broken := f.put(ctx, f.s, "k")
				f.put(ctx, f.s, "whole")
				f.leave(rec, "k")
				f.leave(rec, "whole")
				f.c.Edit(testDataPool, "", versionOID(broken), func(o *cephstate.Object) { o.Xattrs[meta.AttrManifest] = []byte("damaged") })
				shard, _ := f.shardOf(rec, "\x801000_k")
				f.editShard(shard, func(omap map[string][]byte) {
					for _, k := range []string{"\x801000_k", "\x801000_\x00i", "\x801001_", "\x801001__x", "\x801000__multipart_a.b.1\x00iv", "\x801000_k\x00iv\x00w"} {
						omap[k] = []byte("damaged")
					}
				})

				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(f.data(rec)).To(ConsistOf(versionOID(broken)))
				Expect(f.logs.String()).To(ContainSubstring(versionOID(broken)))
				Expect(f.indexObjects(rec)).To(BeEmpty())
				Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil())
			})

			It("removes a bucket whose versions have names RADOS refuses, and logs them", func(ctx SpecContext) {
				whole := f.put(ctx, f.s, "whole")
				f.leave(rec, "whole")
				shard, entry := f.shardOf(rec, "\x801000_whole")
				// An OSD takes names of up to osd_max_object_name_len bytes, 2048.
				long := meta.ObjKey{Name: strings.Repeat("l", 2048), Instance: whole.Instance}
				en, _ := f.c.Entry(rookIndexPool, "", shard, entry)
				en.Key.Name = long.Name
				f.c.PutEntry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(en.Key, false), en)
				f.editShard(shard, func(omap map[string][]byte) { omap["\x801000_nul\x00inside\x00iv"] = []byte("damaged") })
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(f.data(rec)).To(BeEmpty())
				Expect(f.indexObjects(rec)).To(BeEmpty())
				Expect(f.logs.String()).To(And(ContainSubstring(versionOID(long)), ContainSubstring(`__:v_nul\u0000inside`)))
			})

			It("keeps the bucket when it cannot read or remove a head for now, and a retry leaves nothing", func(ctx SpecContext) {
				key := f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				olh, version := rec.Info.Bucket.Marker+"_k", versionOID(key)
				for _, c := range []struct {
					what string
					fail func(pool, ns, oid string, errno syscall.Errno)
					pool string
					oid  string
				}{
					{"the OLH head's read", f.c.FailNextRead, testDataPool, olh},
					{"the OLH entry's change", f.c.FailNextWrite, rookIndexPool, indexShardOID(rec, "k")},
					{"the version's read", f.c.FailNextRead, testDataPool, version},
					{"the version's removal", f.c.FailNextWrite, testDataPool, version},
				} {
					c.fail(c.pool, "", c.oid, syscall.EIO)
					Expect(f.removeBucket(ctx, false)).NotTo(Succeed(), c.what)
					Expect(f.data(rec)).To(ConsistOf(olh, version), c.what)
					Expect(f.indexObjects(rec)).NotTo(BeEmpty())
					Expect(f.record(ctx, f.other).Attrs).NotTo(HaveKey(op.RemovingAttr), "the claim released")
				}
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})

			It("queues the tails of the head it removes, when a write replaced the one it read", func(ctx SpecContext) {
				key := putBig(ctx, "k")
				f.leave(rec, "k")
				oid := versionOID(key)
				f.c.BeforeWrite(testDataPool, "", oid, func(o *cephstate.Object) {
					f.c.BeforeWrite(testDataPool, "", oid, nil)
					o.Xattrs[meta.AttrIDTag] = []byte("newer")
					o.Xattrs[meta.AttrTailTag] = []byte("newer")
				})
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(untailed()).To(BeEmpty())
				gc := garbage(f.c)
				Expect(gc).To(HaveLen(1))
				Expect(gc[0].Tag).To(Equal("newer"))
			})

			It("removes nothing of what the index holds once another owner has the bucket", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.put(ctx, f.s, "other")
				f.leave(rec, "k")
				f.leave(rec, "other")
				st, _ := f.watched(ctx, nil, func(n int) {
					if n == 1 {
						f.ahead.Add(int64(op.RemovalClaimLife + time.Minute))
						Expect(f.other.ChangeBucketOwner(ctx, f.record(ctx, f.other), bobOwner, "Bob", nil)).To(Succeed())
					}
				})
				Expect(f.purgeThrough(ctx, st.Store.Store, false)).To(MatchError(op.ErrRemovalRaced))
				Expect(f.data(rec)).To(HaveLen(4), "both versions and both OLH heads")
				Expect(f.indexObjects(rec)).NotTo(BeEmpty())
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
			})

			It("finishes an index a reshard made while it read the one before", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				st, _ := f.watched(ctx, nil, func(n int) {
					if n != 1 {
						return
					}
					cur := f.record(ctx, f.other)
					next := *cur
					next.Info.Layout.Current.Gen++
					for i, oid := range driver.ShardOIDsForTest(&cur.Info) {
						f.c.CopyShard(rookIndexPool, "", oid, driver.ShardOIDsForTest(&next.Info)[i])
						f.c.Remove(rookIndexPool, "", oid)
					}
					Expect(f.other.PutBucketInfo(ctx, &next)).To(Succeed())
				})
				Expect(f.purgeThrough(ctx, st.Store.Store, false)).To(Succeed())
				f.gone(ctx, rec)
			})

			// putNew writes k as owner through the other gateway.
			putNew := func(ctx context.Context, owner meta.Owner) error {
				_, err := f.other.PutObject(ctx, f.record(ctx, f.other), meta.ObjKey{Name: "k", Instance: meta.NewInstance()}, strings.NewReader("new"), op.PutParams{Attrs: attrsWithACL(owner), Size: 3})
				settle(f.other)
				return err
			}
			// kept checks that k, written during a purge that then stopped, is
			// whole, and that the bucket still takes writes of it.
			kept := func(ctx context.Context, owner meta.Owner) {
				GinkgoHelper()
				for range 2 {
					st, err := f.other.StatObject(ctx, f.record(ctx, f.other), meta.ObjKey{Name: "k"})
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeTrue())
					Expect(st.Size).To(Equal(uint64(3)))
					Expect(putNew(ctx, owner)).To(Succeed())
				}
			}
			once := func(change func()) func() {
				var ran atomic.Bool
				return func() {
					if ran.CompareAndSwap(false, true) {
						defer GinkgoRecover()
						change()
					}
				}
			}
			// editOLH changes k's OLH entry.
			editOLH := func(edit func(e *rgwcls.OLHEntry)) {
				GinkgoHelper()
				shard := indexShardOID(rec, "k")
				e, ok := f.c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue())
				edit(&e)
				f.c.PutEntry(rookIndexPool, "", shard, rgwcls.OLHDataKey("k"), e)
			}
			// strand makes k's OLH entry that of an OLH head since made again.
			strand := func() {
				GinkgoHelper()
				editOLH(func(e *rgwcls.OLHEntry) { e.Tag, e.Exists, e.PendingRemoval = "gone", false, true })
			}
			for what, during := range map[string]func(oid string, write func()){
				"before its head is read": func(oid string, write func()) { f.c.BeforeRead(testDataPool, "", oid, write) },
				"before its OLH entry is marked": func(_ string, write func()) {
					f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*cephstate.Object) { write() })
				},
				"before a head of another OLH than its entry's goes": func(oid string, write func()) {
					strand()
					f.c.BeforeWrite(testDataPool, "", oid, func(*cephstate.Object) { write() })
				},
			} {
				It("keeps a key a client writes "+what+", and the bucket with it", func(ctx SpecContext) {
					f.put(ctx, f.s, "k")
					f.leave(rec, "k")
					during(rec.Info.Bucket.Marker+"_k", once(func() { Expect(putNew(ctx, aliceOwner)).To(Succeed()) }))
					Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrBucketNotEmpty))
					Expect(f.record(ctx, f.other).Attrs).NotTo(HaveKey(op.RemovingAttr), "the claim released")
					kept(ctx, aliceOwner)
					Expect(f.removeBucket(ctx, false)).To(Succeed())
					f.gone(ctx, rec)
				})
				It("keeps a key its bucket's new owner writes "+what+", once the claim died in a page", func(ctx SpecContext) {
					f.put(ctx, f.s, "k")
					f.leave(rec, "k")
					during(rec.Info.Bucket.Marker+"_k", once(func() {
						f.ahead.Add(int64(op.RemovalClaimLife + time.Minute))
						Expect(f.other.ChangeBucketOwner(ctx, f.record(ctx, f.other), bobOwner, "Bob", nil)).To(Succeed())
						Expect(putNew(ctx, bobOwner)).To(Succeed())
					}))
					Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrRemovalRaced))
					kept(ctx, bobOwner)
				})
			}
			It("keeps a key whose write starts before a head of another OLH goes and is linked while the head is read again", SpecTimeout(time.Minute), func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				strand()
				olh := rec.Info.Bucket.Marker + "_k"
				linking, link, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				var reads atomic.Int64
				started := once(func() {
					f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*cephstate.Object) {
						if o := f.c.Object(testDataPool, "", olh); o != nil && slices.ContainsFunc(slices.Collect(maps.Keys(o.Xattrs)), func(attr string) bool {
							return strings.HasPrefix(attr, meta.AttrOLHPendingPrefix)
						}) {
							f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), nil)
							close(linking)
							select {
							case <-link:
							case <-ctx.Done():
							}
						}
					})
					go func() {
						defer GinkgoRecover()
						done <- putNew(ctx, aliceOwner)
					}()
					Eventually(linking).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(BeClosed())
					f.c.BeforeRead(testDataPool, "", olh, func() {
						if reads.Add(1) == 1 {
							close(link)
							Eventually(done).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
						}
					})
				})
				f.c.BeforeWrite(testDataPool, "", olh, func(*cephstate.Object) { started() })
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrBucketNotEmpty))
				f.c.BeforeRead(testDataPool, "", olh, nil)
				kept(ctx, aliceOwner)
			})
			It("stops in a page whose bucket another owner took, at the first head after a minute", func(ctx SpecContext) {
				keys := []meta.ObjKey{f.put(ctx, f.s, "k"), f.put(ctx, f.s, "k"), f.put(ctx, f.s, "k")}
				f.leave(rec, "k")
				for _, key := range keys {
					f.c.BeforeRead(testDataPool, "", versionOID(key), once(func() {
						if f.ahead.Load() == 0 {
							f.ahead.Add(int64(op.RemovalClaimLife + time.Minute))
							Expect(f.other.ChangeBucketOwner(ctx, f.record(ctx, f.other), bobOwner, "Bob", nil)).To(Succeed())
						}
					}))
					f.c.MayNotRun(testDataPool, "", versionOID(key)) // the purge ends at one of them
				}
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrRemovalRaced))
				Expect(f.data(rec)).To(HaveLen(3), "two versions and the OLH head")
			})
			putNull := func(ctx context.Context, size int) error {
				_, err := f.other.PutObject(ctx, f.record(ctx, f.other), meta.ObjKey{Name: "k"}, bytes.NewReader(bytes.Repeat([]byte("n"), size)), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: int64(size)})
				settle(f.other)
				return err
			}
			// removing makes k's OLH entry one whose last version an unlink took,
			// with that version's removal and the OLH's logged.
			removing := func(key meta.ObjKey) {
				GinkgoHelper()
				editOLH(func(e *rgwcls.OLHEntry) {
					e.Exists, e.PendingRemoval = false, true
					e.Epoch++
					e.PendingLog = map[uint64][]rgwcls.OLHLogEntry{e.Epoch: {
						{Epoch: e.Epoch, Op: rgwcls.OLHOpRemoveInstance, OpTag: "t", Key: rgwcls.ObjKey{Name: "k", Instance: key.Instance}},
						{Epoch: e.Epoch, Op: rgwcls.OLHOpUnlinkOLH, OpTag: "t", Key: rgwcls.ObjKey{Name: "k"}},
					}}
				})
			}
			// later is a name whose shard the finish reads after k's.
			later := func() string {
				oids := driver.ShardOIDsForTest(&rec.Info)
				for i := 0; ; i++ {
					name := fmt.Sprintf("later%d", i)
					if slices.Index(oids, indexShardOID(rec, name)) > slices.Index(oids, indexShardOID(rec, "k")) {
						return name
					}
				}
			}
			// dropOLH takes k's OLH entry and its version marker off the index.
			dropOLH := func() {
				GinkgoHelper()
				f.editShard(indexShardOID(rec, "k"), func(omap map[string][]byte) {
					delete(omap, rgwcls.OLHDataKey("k"))
					delete(omap, "k")
				})
			}
			// unlinkOLH makes k's OLH head one no link followed.
			unlinkOLH := func() {
				GinkgoHelper()
				dropOLH()
				f.c.Edit(testDataPool, "", rec.Info.Bucket.Marker+"_k", func(o *cephstate.Object) {
					delete(o.Xattrs, meta.AttrOLHInfo)
					o.Xattrs[meta.AttrOLHVer] = []byte{}
				})
			}
			const unwritable = "an OLH head whose entry is gone"
			// The states a finish finds k in, each with something to remove.
			for what, leave := range map[string]func(ctx context.Context){
				"a version its OLH names": func(ctx context.Context) {
					f.put(ctx, f.s, "k")
					f.leave(rec, "k")
				},
				"a version its OLH logs as removed": func(ctx context.Context) {
					key := f.put(ctx, f.s, "k")
					f.leave(rec, "k")
					removing(key)
				},
				"a null version its OLH names": func(ctx context.Context) {
					f.put(ctx, f.s, "k")
					f.setFlags(ctx, meta.BucketVersionsSuspended)
					Expect(putNull(ctx, 1)).To(Succeed())
					f.leave(rec, "k")
				},
				"a head no link followed": func(ctx context.Context) {
					f.put(ctx, f.s, "k")
					f.leave(rec, "k")
					unlinkOLH()
				},
				unwritable: func(ctx context.Context) {
					f.put(ctx, f.s, "k")
					f.leave(rec, "k")
					dropOLH()
					f.c.Edit(testDataPool, "", rec.Info.Bucket.Marker+"_k", func(o *cephstate.Object) { o.Xattrs[meta.AttrOLHVer] = []byte("9") })
				},
				"an OLH entry without its head": func(ctx context.Context) {
					f.put(ctx, f.s, "k")
					f.leave(rec, "k")
					editOLH(func(e *rgwcls.OLHEntry) { e.Exists, e.PendingRemoval = false, true })
					f.c.Remove(testDataPool, "", rec.Info.Bucket.Marker+"_k")
				},
			} {
				for mode, flags := range map[string]uint32{"a versioned": meta.BucketVersioned, "a suspended": meta.BucketVersioned | meta.BucketVersionsSuspended} {
					It("leaves a key it finished open to writes when another keeps the bucket, of "+what+" on "+mode+" bucket", func(ctx SpecContext) {
						last := later()
						leave(ctx)
						cur := f.record(ctx, f.s)
						cur.Info.Flags = cur.Info.Flags&^meta.BucketVersionsSuspended | meta.BucketVersioned
						Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
						key := f.put(ctx, f.s, last)
						f.leave(rec, last)
						f.setFlags(ctx, flags)
						f.c.FailNextWrite(testDataPool, "", versionOID(key), syscall.EIO)
						Expect(f.removeBucket(ctx, false)).NotTo(Succeed())
						if o := f.c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_k"); o != nil {
							if info := meta.DecodeOLHInfo(denc.NewDecoder(o.Xattrs[meta.AttrOLHInfo])); len(o.Xattrs[meta.AttrOLHInfo]) > 0 {
								Expect(info.Removed || info.Target.Key.Instance != "").To(BeTrue(), "no null version is read as current")
							}
							if f.c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap[rgwcls.OLHDataKey("k")] == nil {
								Expect(o.Xattrs[meta.AttrOLHVer]).To(BeEmpty(), "a new OLH entry's epochs start below a replayed head's")
							}
						}
						for range 2 {
							if flags&meta.BucketVersionsSuspended != 0 {
								Expect(putNull(ctx, 3)).To(Succeed())
							} else {
								Expect(putNew(ctx, aliceOwner)).To(Succeed())
							}
							Expect(f.listed(ctx)).NotTo(BeEmpty())
							for _, key := range f.listed(ctx) {
								st, err := f.other.StatObject(ctx, f.record(ctx, f.other), key)
								Expect(err).NotTo(HaveOccurred())
								Expect(st.Exists).To(BeTrue(), "version %q is listed", key.Instance)
							}
							st, err := f.other.StatObject(ctx, f.record(ctx, f.other), meta.ObjKey{Name: "k"})
							Expect(err).NotTo(HaveOccurred())
							Expect(st.Exists).To(BeTrue())
							Expect(st.Size).To(Equal(uint64(3)))
						}
						Expect(f.removeBucket(ctx, false)).To(Succeed())
						f.gone(ctx, rec)
					})
					if what == unwritable {
						continue // no write of the key was whole before the finish
					}
					It("takes, lists and serves writes of a key after a stop at any write of its finish, of "+what+" on "+mode+" bucket", func(ctx SpecContext) {
						n := 1
						for ; ; n++ {
							if n > 1 {
								f = newRemovalSite(ctx)
								rec = f.create(ctx, meta.BucketVersioned)
							}
							leave(ctx)
							cur := f.record(ctx, f.s)
							cur.Info.Flags = cur.Info.Flags&^meta.BucketVersionsSuspended | flags
							Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
							if !f.dieAt(ctx, n, func(st *driver.Store) error { return f.purgeThrough(ctx, st, false) }) {
								break
							}
							f.ahead.Add(int64(op.RemovalClaimLife + time.Minute))
							for i := range 2 {
								want := i + 1
								if flags&meta.BucketVersionsSuspended != 0 {
									Expect(putNull(ctx, 3)).To(Succeed(), "stop at write %d", n)
									want = 1
								} else {
									Expect(putNew(ctx, aliceOwner)).To(Succeed(), "stop at write %d", n)
								}
								written := 0
								keys := f.listed(ctx)
								for i := range keys {
									if keys[i].Instance == "" {
										keys[i].Instance = meta.NullInstance
									}
								}
								for _, key := range append(keys, meta.ObjKey{Name: "k"}) {
									st, err := f.other.StatObject(ctx, f.record(ctx, f.other), key)
									Expect(err).NotTo(HaveOccurred())
									Expect(st.Exists).To(BeTrue(), "stop at write %d: version %q is listed", n, key.Instance)
									if st.Size == 3 {
										written++
									}
								}
								Expect(written).To(Equal(want+1), "stop at write %d: the writes listed, and the current one", n)
							}
							Expect(f.removeBucket(ctx, false)).To(Succeed())
							f.gone(ctx, rec)
						}
						Expect(n).To(BeNumerically(">", 1), "the finish's writes")
						f.gone(ctx, rec)
					})
				}
			}
			for what, linkedBefore := range map[string]bool{"an OLH": true, "an OLH no link followed": false} {
				It("keeps a write whose pending attr was on the head it left of "+what+", when another keeps the bucket", SpecTimeout(time.Minute), func(ctx SpecContext) {
					last := later()
					f.put(ctx, f.s, "k")
					key := f.put(ctx, f.s, last)
					f.leave(rec, "k")
					if !linkedBefore {
						unlinkOLH()
					}
					f.leave(rec, last)
					linked := make(chan error, 1)
					linking, link := make(chan struct{}), make(chan struct{})
					st, _ := f.watched(ctx, nil, nil)
					st.Tap.On(cephtap.Writes, f.c.At(testDataPool, "", versionOID(key))).Refuse(cephtap.EIO)
					f.c.BeforeRead(testDataPool, "", rec.Info.Bucket.Marker+"_k", once(func() {
						f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*cephstate.Object) {
							for attr := range f.c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_k").Xattrs {
								if strings.HasPrefix(attr, meta.AttrOLHPendingPrefix) {
									f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), nil)
									close(linking)
									select {
									case <-link:
									case <-ctx.Done():
									}
									return
								}
							}
						})
						go func() {
							defer GinkgoRecover()
							linked <- putNew(ctx, aliceOwner)
						}()
						Eventually(linking).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(BeClosed())
					}))
					Expect(f.purgeThrough(ctx, st.Store.Store, false)).NotTo(Succeed())
					close(link)
					Eventually(linked).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Receive(BeNil()))
					kept(ctx, aliceOwner)
				})
			}

			// served checks that every version of k that a listing shows is there,
			// and k's current one with them.
			served := func(ctx context.Context, when string) {
				GinkgoHelper()
				keys := slices.DeleteFunc(f.listed(ctx), func(key meta.ObjKey) bool { return key.Name != "k" })
				if len(keys) == 0 {
					return
				}
				for i := range keys {
					if keys[i].Instance == "" {
						keys[i].Instance = meta.NullInstance
					}
				}
				for _, key := range append(keys, meta.ObjKey{Name: "k"}) {
					st, err := f.other.StatObject(ctx, f.record(ctx, f.other), key)
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeTrue(), "%s: version %q is listed", when, key.Instance)
				}
			}
			for what, c := range map[string]struct {
				suspended bool
				leave     func(ctx context.Context)
			}{
				"a new key on a versioned bucket":  {},
				"a new key on a suspended bucket":  {suspended: true},
				"a leftover on a versioned bucket": {leave: func(ctx context.Context) { f.put(ctx, f.s, "k"); f.leave(rec, "k") }},
				"a leftover on a suspended bucket": {suspended: true, leave: func(ctx context.Context) { f.put(ctx, f.s, "k"); f.leave(rec, "k") }},
				"a leftover null version": {suspended: true, leave: func(ctx context.Context) {
					f.put(ctx, f.s, "k")
					f.setFlags(ctx, meta.BucketVersionsSuspended)
					Expect(putNull(ctx, 1)).To(Succeed())
					f.leave(rec, "k")
				}},
			} {
				// A purge lists the plain entry of a new key and deletes the key,
				// so none is refused for the PUT under way.
				deletes := c.suspended && c.leave == nil
				start := func(ctx context.Context) {
					GinkgoHelper()
					if c.leave != nil {
						c.leave(ctx)
					}
					if c.suspended {
						f.setFlags(ctx, meta.BucketVersionsSuspended)
					}
				}
				put := func(ctx context.Context) error {
					if c.suspended {
						return putNull(ctx, 3)
					}
					return putNew(ctx, aliceOwner)
				}
				It("loses no listed version when it runs at any write of a PUT and the bucket stays, of "+what, func(ctx SpecContext) {
					refused := 0
					for at := 1; ; at++ {
						if at > 1 {
							f = newRemovalSite(ctx)
							rec = f.create(ctx, meta.BucketVersioned)
						}
						last := later()
						key := f.put(ctx, f.s, last)
						f.leave(rec, last)
						start(ctx)
						var writes atomic.Int64
						ran := false
						purge := func(*cephstate.Object) {
							if writes.Add(1) != int64(at) {
								return
							}
							defer GinkgoRecover()
							ran = true
							// A purge that meets the PUT does not come so far.
							removal := f.c.On(cephtap.Writes, f.c.At(testDataPool, "", versionOID(key))).MayTakeNone().Refuse(cephtap.EIO)
							err := f.removeBucket(ctx, false)
							Expect(err).To(HaveOccurred())
							if errors.Is(err, op.ErrBucketNotEmpty) {
								refused++
							} else {
								Expect(removal.Hits()).To(Equal(1), "what else keeps the bucket: %v", err)
							}
							removal.Hits()
						}
						f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), purge)
						f.c.BeforeWrite(testDataPool, "", rec.Info.Bucket.Marker+"_k", purge)
						Expect(put(ctx)).To(Succeed())
						if !ran {
							break
						}
						when := fmt.Sprintf("purge at write %d", at)
						served(ctx, when)
						Expect(put(ctx)).To(Succeed(), when)
						Expect(f.listed(ctx)).To(ContainElement(HaveField("Name", "k")), when)
						served(ctx, when)
					}
					if !deletes {
						Expect(refused).To(BeNumerically(">", 0), "purges that met the PUT under way")
					}
				})
				It("removes what a PUT that died at any of its writes left, once the tag timeout is over, of "+what, func(ctx SpecContext) {
					refused := 0
					for n := 1; ; n++ {
						if n > 1 {
							f = newRemovalSite(ctx)
							rec = f.create(ctx, meta.BucketVersioned)
						}
						start(ctx)
						key := meta.ObjKey{Name: "k"}
						if !c.suspended {
							key.Instance = meta.NewInstance()
						}
						if !f.dieAt(ctx, n, func(st *driver.Store) error {
							_, err := st.PutObject(ctx, f.record(ctx, st), key, strings.NewReader("new"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 3})
							settle(st)
							return err
						}) {
							break
						}
						if err := f.removeBucket(ctx, false); err != nil {
							refused++
							Expect(err).To(MatchError(op.ErrBucketNotEmpty), "death at write %d", n)
							f.ahead.Add(int64(121 * time.Second))
							Expect(f.removeBucket(ctx, false)).To(Succeed(), "death at write %d", n)
						}
						f.gone(ctx, rec)
					}
					if !deletes {
						Expect(refused).To(BeNumerically(">", 0))
					}
				})
			}
			It("does not wait for a version's entry whose time is far ahead of the clock", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, at := f.shardOf(rec, "\x801000_k")
				en, _ := f.c.Entry(rookIndexPool, "", shard, at)
				en.VersionedEpoch, en.Meta.Mtime = 0, time.Now().Add(time.Hour)
				f.c.PutEntry(rookIndexPool, "", shard, at, en)
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("leaves no olh.info that reads a null version it emptied as current, however it names it", func(ctx SpecContext) {
				for _, instance := range []string{"", meta.NullInstance} {
					last := later()
					key := f.put(ctx, f.s, last)
					f.leave(rec, last)
					f.put(ctx, f.s, "k")
					f.setFlags(ctx, meta.BucketVersionsSuspended)
					Expect(putNull(ctx, 1)).To(Succeed())
					f.leave(rec, "k")
					head := f.c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_k")
					info := meta.DecodeOLHInfo(denc.NewDecoder(head.Xattrs[meta.AttrOLHInfo]))
					if info.Target.Key.Instance != instance {
						info.Target.Key.Instance = instance
						f.c.Edit(testDataPool, "", rec.Info.Bucket.Marker+"_k", func(o *cephstate.Object) { o.Xattrs[meta.AttrOLHInfo] = encode(info) })
					}
					f.c.FailNextWrite(testDataPool, "", versionOID(key), syscall.EIO)
					Expect(f.removeBucket(ctx, false)).NotTo(Succeed())
					head = f.c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_k")
					Expect(meta.DecodeOLHInfo(denc.NewDecoder(head.Xattrs[meta.AttrOLHInfo])).Removed).To(BeTrue(), "instance %q", instance)
					Expect(f.removeBucket(ctx, false)).To(Succeed())
					f.gone(ctx, rec)
					rec = f.create(ctx, meta.BucketVersioned)
				}
			})
			It("removes an OLH head it kept that a write changed as it went", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				olh := rec.Info.Bucket.Marker + "_k"
				f.c.BeforeWrite(testDataPool, "", olh, func(o *cephstate.Object) {
					f.c.BeforeWrite(testDataPool, "", olh, nil)
					o.Xattrs[meta.AttrIDTag] = []byte("newer")
				})
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("answers 409 while a write prepared on an entry of the key may be under way", func(ctx SpecContext) {
				for _, at := range []string{"i", ""} { // a version's entry and the null version's
					for _, modify := range []rgwcls.ModifyOp{rgwcls.OpAdd, rgwcls.OpDel} {
						f.put(ctx, f.s, "k")
						f.leave(rec, "k")
						shard, from := f.shardOf(rec, "\x801000_k")
						en, _ := f.c.Entry(rookIndexPool, "", shard, from)
						en.Exists = false
						en.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{Op: uint8(modify), Timestamp: time.Now().Add(time.Duration(f.ahead.Load()))}}}
						if at == "" { // prepared once the shard is read
							en.Key.Instance = ""
							f.c.BeforeRead(testDataPool, "", rec.Info.Bucket.Marker+"_k", once(func() { f.c.PutEntry(rookIndexPool, "", shard, "\x801000_k\x00i", en) }))
						} else {
							f.c.PutEntry(rookIndexPool, "", shard, from, en)
						}
						if modify == rgwcls.OpAdd {
							Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrBucketNotEmpty))
							Expect(f.data(rec)).To(HaveLen(2))
							f.ahead.Add(int64(100 * time.Second))
							Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrBucketNotEmpty), "within the tag timeout yet")
							f.ahead.Add(int64(21 * time.Second))
						}
						Expect(f.removeBucket(ctx, false)).To(Succeed())
						f.gone(ctx, rec)
						rec = f.create(ctx, meta.BucketVersioned)
					}
				}
			})
			It("keeps a key written as an unversioned one before its head is read", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				f.setFlags(ctx, meta.BucketVersionsSuspended)
				olh := rec.Info.Bucket.Marker + "_k"
				dropOLH()
				f.c.Remove(testDataPool, "", olh)
				f.c.BeforeRead(testDataPool, "", olh, once(func() { Expect(putNull(ctx, 3)).To(Succeed()) }))
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrBucketNotEmpty))
				Expect(f.listed(ctx)).To(HaveLen(1))
				Expect(f.c.Object(testDataPool, "", olh)).NotTo(BeNil())
			})

			for what, when := range map[string]func(ctx context.Context, olh string, write func()){
				"after its missing head is read": func(_ context.Context, olh string, write func()) {
					f.c.BeforeRead(testDataPool, "", olh, once(func() {
						f.c.BeforeRead(rookIndexPool, "", indexShardOID(rec, "k"), write)
					}))
				},
				"before its OLH entry goes": func(_ context.Context, _ string, write func()) {
					f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*cephstate.Object) { write() })
				},
			} {
				for mode, c := range map[string]struct {
					flags uint32
					mtime time.Duration
				}{
					"on a versioned bucket":                            {},
					"on a suspended bucket":                            {flags: meta.BucketVersionsSuspended},
					"on a suspended bucket, at a time long before now": {flags: meta.BucketVersionsSuspended, mtime: -time.Hour},
				} {
					It("keeps what a client writes to a key without its OLH head "+what+", "+mode, func(ctx SpecContext) {
						key := f.put(ctx, f.s, "k")
						f.leave(rec, "k")
						removing(key)
						f.setFlags(ctx, c.flags)
						olh := rec.Info.Bucket.Marker + "_k"
						f.c.Remove(testDataPool, "", olh)
						when(ctx, olh, once(func() {
							if c.flags != 0 {
								_, err := f.other.PutObject(ctx, f.record(ctx, f.other), meta.ObjKey{Name: "k"}, strings.NewReader("new"),
									op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 3, Mtime: time.Now().Add(c.mtime)})
								settle(f.other)
								Expect(err).NotTo(HaveOccurred())
							} else {
								Expect(putNew(ctx, aliceOwner)).To(Succeed())
							}
						}))
						Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrBucketNotEmpty))
						st, err := f.other.StatObject(ctx, f.record(ctx, f.other), meta.ObjKey{Name: "k"})
						Expect(err).NotTo(HaveOccurred())
						Expect(st.Exists).To(BeTrue())
						Expect(st.Size).To(Equal(uint64(3)))
					})
				}
			}
			It("keeps the bucket when it cannot clear an OLH entry without its head for now", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				f.c.Remove(testDataPool, "", rec.Info.Bucket.Marker+"_k")
				f.c.FailNextWrite(rookIndexPool, "", indexShardOID(rec, "k"), syscall.EIO)
				Expect(f.removeBucket(ctx, false)).NotTo(Succeed())
				Expect(f.indexObjects(rec)).NotTo(BeEmpty())
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})

			It("keeps a version a client writes before the null version's data goes", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.setFlags(ctx, meta.BucketVersionsSuspended)
				Expect(putNull(ctx, 1)).To(Succeed())
				cur := f.record(ctx, f.s)
				cur.Info.Flags &^= meta.BucketVersionsSuspended
				Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
				f.leave(rec, "k")
				f.c.BeforeWrite(testDataPool, "", rec.Info.Bucket.Marker+"_k", func(*cephstate.Object) {
					f.c.BeforeWrite(testDataPool, "", rec.Info.Bucket.Marker+"_k", nil)
					defer GinkgoRecover()
					Expect(putNew(ctx, aliceOwner)).To(Succeed())
				})
				Expect(f.removeBucket(ctx, false)).To(MatchError(op.ErrBucketNotEmpty))
				kept(ctx, aliceOwner)
			})
			for what, stranded := range map[string]bool{"an OLH head it keeps": false, "an OLH head of another OLH than its entry's": true} {
				It("queues the tails of the null data it removes from "+what+", when a write replaced what it read", func(ctx SpecContext) {
					f.put(ctx, f.s, "k")
					f.setFlags(ctx, meta.BucketVersionsSuspended)
					Expect(putNull(ctx, 9<<20)).To(Succeed())
					f.leave(rec, "k")
					if stranded {
						strand()
					}
					olh := rec.Info.Bucket.Marker + "_k"
					f.c.BeforeWrite(testDataPool, "", olh, func(o *cephstate.Object) {
						f.c.BeforeWrite(testDataPool, "", olh, nil)
						o.Xattrs[meta.AttrIDTag] = []byte("newer")
						o.Xattrs[meta.AttrTailTag] = []byte("newer")
					})
					Expect(f.removeBucket(ctx, false)).To(Succeed())
					Expect(untailed()).To(BeEmpty())
					gc := garbage(f.c)
					Expect(gc).To(HaveLen(1))
					Expect(gc[0].Tag).To(Equal("newer"))
				})
			}
			It("removes what a client writes to a key it finished before the bucket goes", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				f.c.BeforeWrite(rookMetaPool, rookRoot, "b", func(*cephstate.Object) {
					f.c.BeforeWrite(rookMetaPool, rookRoot, "b", nil)
					defer GinkgoRecover()
					Expect(putNew(ctx, aliceOwner)).To(Succeed())
				})
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("removes the bucket when an OLH head it kept cannot be removed, and logs its key", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				f.c.FailNextWrite(testDataPool, "", rec.Info.Bucket.Marker+"_k", syscall.EIO)
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(f.data(rec)).To(ConsistOf(rec.Info.Bucket.Marker + "_k"))
				Expect(f.indexObjects(rec)).To(BeEmpty())
				Expect(f.logs.String()).To(MatchRegexp(`could not remove the objects of a key of a removed bucket.*"key":"k"`))
			})

			It("reads all of a damaged shard whose omap the OSD answers a few entries at a time", func(ctx SpecContext) {
				isInstance := func(k string) bool { return strings.HasPrefix(k, "\x801000_") }
				for i := range 20 {
					name := fmt.Sprintf("k%02d", i)
					f.put(ctx, f.s, name)
					f.leave(rec, name)
				}
				// The first key's shard gets more entries before the key's than an OSD
				// answers at once, 1024 (osd_max_omap_entries_per_request), and fewer than
				// the purge asks for.
				const before = 1100
				DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(2*before))
				first, _ := f.shardOf(rec, "\x801000_k00")
				for _, oid := range f.indexObjects(rec) {
					if !slices.ContainsFunc(slices.Collect(maps.Keys(f.c.Object(rookIndexPool, "", oid).Omap)), isInstance) {
						continue
					}
					f.editShard(oid, func(omap map[string][]byte) {
						for k := range omap {
							if isInstance(k) {
								omap[k] = []byte("damaged")
							}
						}
						if oid == first {
							for i := range before {
								omap[fmt.Sprintf("\x801000_a%04d\x00ii", i)] = []byte("damaged")
							}
						}
					})
				}
				st, _ := f.watched(ctx, nil, nil)
				raw := st.Tap.Record(readsRaw, f.c.At(rookIndexPool, "", first))
				Expect(f.purgeThrough(ctx, st.Store.Store, false)).To(Succeed())
				Expect(raw.Ops()).To(HaveLen(4), "the first key's shard, read for its versions and for the OLH heads kept: what the OSD answers at once, and the rest")
				f.gone(ctx, rec)
			})
			It("removes the OLH head of a key whose OLH entry alone a damaged shard still holds", func(ctx SpecContext) {
				key := f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, instance := f.shardOf(rec, "\x801000_k")
				f.editShard(shard, func(omap map[string][]byte) {
					delete(omap, instance)
					omap["\x801001_z"] = []byte("damaged")
				})
				f.c.Remove(testDataPool, "", versionOID(key))
				Expect(f.data(rec)).To(HaveLen(1))
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("reaches every version of a key with more of them than a read before a damaged OLH entry", func(ctx SpecContext) {
				DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(3))
				for range 7 {
					f.put(ctx, f.s, "k")
				}
				f.put(ctx, f.s, "other")
				f.leave(rec, "k")
				f.leave(rec, "other")
				shard, key := f.shardOf(rec, "\x801001_k")
				f.editShard(shard, func(omap map[string][]byte) { omap[key] = []byte("damaged") })
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("reaches the versions past a damaged one of the name after a key with more of them than a read", func(ctx SpecContext) {
				DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(3))
				shardOID, beside := indexShardOID(rec, "k"), ""
				for i := 0; beside == ""; i++ {
					if name := fmt.Sprintf("l%d", i); indexShardOID(rec, name) == shardOID {
						beside = name
					}
				}
				for range 4 {
					f.put(ctx, f.s, "k")
				}
				f.put(ctx, f.s, beside)
				f.put(ctx, f.s, beside)
				f.leave(rec, "k")
				f.leave(rec, beside)
				var instances []string
				for _, k := range slices.Sorted(maps.Keys(f.c.Object(rookIndexPool, "", shardOID).Omap)) {
					if strings.HasPrefix(k, "\x801000_"+beside+"\x00") {
						instances = append(instances, k)
					}
				}
				f.editShard(shardOID, func(omap map[string][]byte) { omap[instances[1]] = []byte("damaged") })
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("logs the key whose versions it cannot reach past a damaged one, and reads the shard's other names", func(ctx SpecContext) {
				DeferCleanup(driver.SetPurgeFinishPageForTest, driver.SetPurgeFinishPageForTest(3))
				shardOID, beside := indexShardOID(rec, "k"), ""
				for i := 0; beside == ""; i++ {
					if name := fmt.Sprintf("l%d", i); indexShardOID(rec, name) == shardOID {
						beside = name
					}
				}
				var oids []string
				for range 7 {
					oids = append(oids, versionOID(f.put(ctx, f.s, "k")))
				}
				f.put(ctx, f.s, beside)
				f.leave(rec, "k")
				f.leave(rec, beside)
				slices.Sort(oids) // as the index sorts them
				var instances []string
				for _, k := range slices.Sorted(maps.Keys(f.c.Object(rookIndexPool, "", shardOID).Omap)) {
					if strings.HasPrefix(k, "\x801000_k\x00") {
						instances = append(instances, k)
					}
				}
				f.editShard(shardOID, func(omap map[string][]byte) { omap[instances[4]] = []byte("damaged") })
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(f.data(rec)).To(ConsistOf(oids[4:]))
				Expect(f.logs.String()).To(MatchRegexp(`"key":"k","versions_reached":4,`))
			})
			It("keeps the bucket when the omap of a damaged shard cannot be read for now", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, key := f.shardOf(rec, "\x801000_k")
				f.editShard(shard, func(omap map[string][]byte) { omap[key] = []byte("damaged") })
				st, _ := f.watched(ctx, nil, nil)
				failed := st.Tap.On(readsRaw).Every().Refuse(cephtap.EIO)
				Expect(f.purgeThrough(ctx, st.Store.Store, false)).NotTo(Succeed())
				Expect(f.data(rec)).To(HaveLen(2))
				Expect(f.indexObjects(rec)).NotTo(BeEmpty())
				failed.Disarm()
				Expect(f.purgeThrough(ctx, st.Store.Store, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("removes the head of a version whose id holds an underscore", func(ctx SpecContext) {
				key := f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, instance := f.shardOf(rec, "\x801000_k")
				f.editShard(shard, func(omap map[string][]byte) { omap["\x801000_k\x00ix_y"] = omap[instance] })
				oid := versionOID(meta.ObjKey{Name: "k", Instance: "x_y"})
				f.c.Store(testDataPool, "", oid, &cephstate.Object{Xattrs: f.c.Object(testDataPool, "", versionOID(key)).Clone().Xattrs})
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("queues the tails of a head that goes between its read and its removal", func(ctx SpecContext) {
				key := putBig(ctx, "k")
				f.leave(rec, "k")
				oid := versionOID(key)
				f.c.BeforeWrite(testDataPool, "", oid, func(*cephstate.Object) { f.c.Remove(testDataPool, "", oid) })
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(untailed()).To(BeEmpty())
				Expect(chainOIDs(garbage(f.c))).NotTo(BeEmpty())
			})
			It("finishes the shards it has read before it reads more than rgw_bucket_index_max_aio of them", func(ctx SpecContext) {
				oids := driver.ShardOIDsForTest(&rec.Info)
				name := ""
				for i := 0; name == ""; i++ {
					if n := fmt.Sprintf("k%d", i); indexShardOID(rec, n) == oids[0] {
						name = n
					}
				}
				f.put(ctx, f.s, name)
				f.leave(rec, name)
				st, t := f.watched(ctx, map[string]string{"rgw_bucket_index_max_aio": "2"}, func(n int) {
					if n == 3 {
						Expect(f.data(rec)).To(ConsistOf(rec.Info.Bucket.Marker+"_"+name), "the OLH head alone of the first shards' leftovers")
					}
				})
				Expect(f.purgeThrough(ctx, st.Store.Store, false)).To(Succeed())
				Expect(t.shards).To(HaveLen(len(oids)))
				f.gone(ctx, rec)
			})

			It("reads each shard's entries once, and nothing else more, when every removal finished", func(ctx SpecContext) {
				for i := range 5 {
					name := fmt.Sprintf("k%d", i)
					f.put(ctx, f.s, name)
					f.put(ctx, f.s, name)
				}
				shards := f.indexObjects(rec)
				st, t := f.watched(ctx, nil, nil)
				reads := st.Tap.Record(cephtap.Reads, func(o cephtap.Op) bool {
					return cephtap.In(f.c.Place(rookIndexPool, ""))(o) || cephtap.In(f.c.Place(testDataPool, ""))(o)
				})
				Expect(f.purgeThrough(ctx, st.Store.Store, false)).To(Succeed())
				f.gone(ctx, rec)
				total := len(reads.Ops())
				AddReportEntry("reads of the index and data pools", fmt.Sprintf("%d, of %d shards", total, len(shards)))
				Expect(t.shards).To(HaveLen(len(shards)))
				for _, oid := range shards {
					Expect(t.shards[oid]).To(Equal(1), oid)
				}
			})
		})
	}
})
