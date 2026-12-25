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
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// mortalCluster is a gateway's connection that ends at the n-th write, from
// 1, that counts counts: that write and every later op of any kind fail, so
// nothing the gateway does from then on reaches RADOS, as when its process
// dies. n 0 never ends it.
//
// Each write is counted and applied before the next is looked at. A purge sends
// index completions and a listing's repairs without waiting for them, and one
// counted while the bucket had its name could otherwise end the gateway once
// the bucket was gone, whose OLH heads no retry finds.
type mortalCluster struct {
	*fakerados.Cluster
	n      int
	counts func(pool, oid string) bool

	mu    sync.Mutex
	steps int
	dead  bool
}

func (m *mortalCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := m.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &mortalPool{Pool: p, m: m}, nil
}

// ended reports whether the connection has ended.
func (m *mortalCluster) ended() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.dead
}

type mortalPool struct {
	radosclient.Pool
	m *mortalCluster
}

func (p *mortalPool) WithLocator(loc string) radosclient.Pool {
	return &mortalPool{Pool: p.Pool.WithLocator(loc), m: p.m}
}

func (p *mortalPool) Read(ctx context.Context, oid string, rop *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	if p.m.ended() {
		return 0, radosclient.ErrClosed
	}
	return p.Pool.Read(ctx, oid, rop, flags)
}

func (p *mortalPool) Write(ctx context.Context, oid string, wop *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	p.m.mu.Lock()
	defer p.m.mu.Unlock()
	if !p.m.dead && p.m.counts(p.Name(), oid) {
		p.m.steps++
		p.m.dead = p.m.steps == p.m.n
	}
	if p.m.dead {
		return 0, radosclient.ErrClosed
	}
	return p.Pool.Write(ctx, oid, wop, flags)
}

// dieAt runs fn through a gateway of its own that dies at the n-th write to
// b's index or to the data pool before b's name goes, and reports whether it
// got that far.
func (f *removalFixture) dieAt(ctx context.Context, rel denc.Release, n int, fn func(st *driver.Store) error) bool {
	GinkgoHelper()
	m := &mortalCluster{Cluster: f.c, n: n, counts: func(pool, _ string) bool {
		return (pool == rookIndexPool || pool == testDataPool) && f.c.Object(rookMetaPool, rookRoot, "b") != nil
	}}
	st, err := driver.Open(ctx, m, conf(nil), driver.Options{Release: &rel})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(st.Close)
	err = fn(st)
	m.mu.Lock()
	defer m.mu.Unlock()
	if !m.dead {
		Expect(err).NotTo(HaveOccurred(), "a gateway that lived")
	}
	return m.dead
}

// purgeThrough is DELETE /admin/bucket of b through st.
func (f *removalFixture) purgeThrough(ctx context.Context, st *driver.Store, bypass bool) error {
	o := op.NewRemoveBucketAdmin()
	o.Bucket, o.PurgeObjects, o.BypassGC = "b", !bypass, bypass
	return f.run(ctx, st.Env(), o)
}

// shardOf is the name of rec's index shard that holds an entry whose key
// begins with prefix, and that key.
func (f *removalFixture) shardOf(rec *op.BucketRecord, prefix string) (shard, key string) {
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
func (f *removalFixture) setFlags(ctx context.Context, flags uint32) {
	GinkgoHelper()
	cur := f.record(ctx, f.s)
	cur.Info.Flags |= flags
	Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
}

// deleteCurrent deletes name in b naming no version.
func (f *removalFixture) deleteCurrent(ctx context.Context, name string) {
	GinkgoHelper()
	_, err := f.s.DeleteObject(ctx, f.record(ctx, f.s), meta.ObjKey{Name: name}, op.DeleteParams{})
	Expect(err).NotTo(HaveOccurred())
	settle(f.s)
}

// removalFills is what b holds when its purge dies.
var removalFills = map[string]func(ctx context.Context, f *removalFixture){
	"two versions": func(ctx context.Context, f *removalFixture) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.put(ctx, f.s, "k")
	},
	"a version under a delete marker": func(ctx context.Context, f *removalFixture) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.deleteCurrent(ctx, "k")
	},
	"a delete marker alone": func(ctx context.Context, f *removalFixture) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.deleteCurrent(ctx, "k")
	},
	"a version over a null version": func(ctx context.Context, f *removalFixture) {
		f.put(ctx, f.s, "k")
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
	},
	"a null version over a version": func(ctx context.Context, f *removalFixture) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.setFlags(ctx, meta.BucketVersionsSuspended)
		f.put(ctx, f.s, "k")
	},
	"a null delete marker over a version": func(ctx context.Context, f *removalFixture) {
		f.setFlags(ctx, meta.BucketVersioned)
		f.put(ctx, f.s, "k")
		f.setFlags(ctx, meta.BucketVersionsSuspended)
		f.deleteCurrent(ctx, "k")
	},
	// The OLH that a radosgw's write naming a version leaves on a bucket never
	// versioned, whose DELETE keeps it with no version (nullRemoval).
	"a key with no version left, on a bucket never versioned": func(ctx context.Context, f *removalFixture) {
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
var removalRetries = map[string]func(ctx context.Context, f *removalFixture) error{
	"by name": func(ctx context.Context, f *removalFixture) error { return f.removeBucket(ctx, false) },
	"by user": func(ctx context.Context, f *removalFixture) error { return f.removeUser(ctx, "alice") },
}

var _ = Describe("a purge retried after a gateway died in a version's removal", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var f *removalFixture
			BeforeEach(func(ctx SpecContext) { f = newRemovalFixture(ctx, rel) })

			for what, fill := range removalFills {
				for how, retry := range removalRetries {
					for _, bypass := range []bool{false, true} {
						It(fmt.Sprintf("leaves nothing of %s, retried %s, bypass-gc %t", what, how, bypass), func(ctx SpecContext) {
							var left []string
							n := 1
							for ; ; n++ {
								if n > 1 {
									f = newRemovalFixture(ctx, rel)
								}
								rec := f.create(ctx, 0)
								fill(ctx, f)
								if !f.dieAt(ctx, rel, n, func(st *driver.Store) error { return f.purgeThrough(ctx, st, bypass) }) {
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
		})
	}
})

// leave takes the list entries of name's versions, as the unlink of each
// does before its replay, so that only the rest of rec's index knows of them.
func (f *removalFixture) leave(rec *op.BucketRecord, name string) {
	GinkgoHelper()
	taken := 0
	for _, oid := range f.indexObjects(rec) {
		maps.DeleteFunc(f.c.Object(rookIndexPool, "", oid).Omap, func(k string, _ []byte) bool {
			if !strings.HasPrefix(k, name+"\x00v") {
				return false
			}
			taken++
			return true
		})
	}
	Expect(taken).To(BeNumerically(">", 0), "versions of %s listed", name)
}

// onEntriesRead runs change before every read of a shard's entries, whatever
// their name (rgw.BIList), and counts them by shard.
type onEntriesRead struct {
	*fakerados.Cluster
	change func(n int)
	rawCap uint64 // the most entries an omap read of the index answers, 0 for no cap
	rawErr error  // what an omap read of a shard's instance and OLH entries fails with
	long   string // an object whose name is longer than the OSD takes

	mu     sync.Mutex
	shards map[string]int
	reads  map[string]int // every read of the index and data pools, by object
}

func (t *onEntriesRead) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := t.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &entriesReadPool{Pool: p, t: t}, nil
}

type entriesReadPool struct {
	radosclient.Pool
	t *onEntriesRead
}

func (p *entriesReadPool) WithLocator(loc string) radosclient.Pool {
	return &entriesReadPool{Pool: p.Pool.WithLocator(loc), t: p.t}
}

func (p *entriesReadPool) Read(ctx context.Context, oid string, rop *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	list := slices.ContainsFunc(rop.Steps(), func(s radosclient.Step) bool {
		e, ok := s.(*radosclient.ExecStep)
		return ok && e.Method == "bi_list"
	})
	p.t.mu.Lock()
	if p.Name() == rookIndexPool || p.Name() == testDataPool {
		p.t.reads[oid]++
	}
	n := 0
	if list {
		p.t.shards[oid]++
		for _, c := range p.t.shards {
			n += c
		}
	}
	p.t.mu.Unlock()
	for _, step := range rop.Steps() {
		if g, ok := step.(*radosclient.OmapGetValsStep); ok && p.Name() == rookIndexPool && strings.HasPrefix(g.StartAfter, "\x80100") {
			if p.t.rawErr != nil {
				return 0, p.t.rawErr
			}
			if p.t.rawCap > 0 {
				g.Max = min(g.Max, p.t.rawCap)
			}
		}
	}
	if strings.Contains(oid, "\x00") {
		return 0, radosclient.ErrNULName // as goceph refuses it
	}
	if oid == p.t.long {
		return 0, &radosclient.Error{Errno: int32(syscall.ENAMETOOLONG)}
	}
	if list && p.t.change != nil {
		func() {
			defer GinkgoRecover() // the driver reads the shards on goroutines of its own
			p.t.change(n)
		}()
	}
	return p.Pool.Read(ctx, oid, rop, flags)
}

// watched is a gateway of its own on f's cluster that runs change before each
// read of a shard's entries, with the read's number from 1.
func (f *removalFixture) watched(ctx context.Context, rel denc.Release, change func(n int)) (*driver.Store, *onEntriesRead) {
	GinkgoHelper()
	t := &onEntriesRead{Cluster: f.c, change: change, shards: map[string]int{}, reads: map[string]int{}}
	st, err := driver.Open(ctx, t, conf(nil), driver.Options{Release: &rel})
	Expect(err).NotTo(HaveOccurred())
	DeferCleanup(st.Close)
	return st, t
}

var _ = Describe("a purge of a bucket whose index knows more than it lists", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Context(fmt.Sprintf("on %v", rel), func() {
			var (
				f   *removalFixture
				rec *op.BucketRecord
			)
			BeforeEach(func(ctx SpecContext) {
				f = newRemovalFixture(ctx, rel)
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
				queued := chainOIDs(allGCEntries(f.c))
				return slices.DeleteFunc(f.data(rec), func(oid string) bool { return slices.Contains(queued, oid) })
			}

			It("leaves nothing when it dies itself, at each of its writes, in what an earlier one left", func(ctx SpecContext) {
				n := 1
				for ; ; n++ {
					if n > 1 {
						f = newRemovalFixture(ctx, rel)
						rec = f.create(ctx, meta.BucketVersioned)
					}
					f.put(ctx, f.s, "k")
					f.put(ctx, f.s, "k")
					f.put(ctx, f.s, "other")
					f.leave(rec, "k")
					f.leave(rec, "other")
					if !f.dieAt(ctx, rel, n, func(st *driver.Store) error { return f.purgeThrough(ctx, st, false) }) {
						break
					}
					Expect(f.removeBucket(ctx, false)).To(Succeed(), "death at write %d", n)
					f.gone(ctx, rec)
				}
				Expect(n).To(Equal(6), "one write for each of three versions and two OLH entries")
				f.gone(ctx, rec)
			})

			It("leaves nothing when RemoveDamagedVersions died at each of its writes", func(ctx SpecContext) {
				for _, olh := range []bool{true, false} {
					n := 1
					for ; ; n++ {
						f = newRemovalFixture(ctx, rel)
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
							delete(f.c.Object(rookIndexPool, "", shard).Omap, key)
						}
						if !f.dieAt(ctx, rel, n, func(st *driver.Store) error {
							_, err := st.RemoveDamagedVersions(ctx, rec, keys[0])
							return err
						}) {
							break
						}
						Expect(f.removeBucket(ctx, false)).To(Succeed(), "death at write %d", n)
						f.gone(ctx, rec)
					}
					Expect(n).To(BeNumerically(">", 2), "the repair's writes")
				}
			})

			It("removes a version under a legal hold, its tails and a null version's queued, by a bypass-gc purge too", func(ctx SpecContext) {
				for _, bypass := range []bool{false, true} {
					held := putBig(ctx, "k")
					f.c.Object(testDataPool, "", versionOID(held)).Xattrs[meta.AttrObjectLegalHold] = encode(meta.ObjectLegalHold{Status: "ON"})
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
				gc := allGCEntries(f.c)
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
				omap := f.c.Object(rookIndexPool, "", shard).Omap
				delete(omap, instance)
				olh := rgwcls.DecodeOLHEntry(denc.NewDecoder(omap[rgwcls.OLHDataKey("k")]))
				olh.PendingLog = map[uint64][]rgwcls.OLHLogEntry{3: {{Epoch: 3, Op: rgwcls.OLHOpRemoveInstance, OpTag: "t", Key: rgwcls.ObjKey{Name: "k", Instance: key.Instance}}}}
				omap[rgwcls.OLHDataKey("k")] = encode(olh)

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
						f.c.Object(rookIndexPool, "", shard).Omap[key] = []byte("damaged")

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
				f.c.Object(testDataPool, "", versionOID(broken)).Xattrs[meta.AttrManifest] = []byte("damaged")
				shard, _ := f.shardOf(rec, "\x801000_k")
				omap := f.c.Object(rookIndexPool, "", shard).Omap
				for _, k := range []string{"\x801000_k", "\x801000_\x00i", "\x801001_", "\x801001__x", "\x801000__multipart_a.b.1\x00iv", "\x801000_k\x00iv\x00w"} {
					omap[k] = []byte("damaged")
				}

				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(f.data(rec)).To(ConsistOf(versionOID(broken)))
				Expect(f.logs.String()).To(ContainSubstring(versionOID(broken)))
				Expect(f.indexObjects(rec)).To(BeEmpty())
				Expect(f.c.Object(rookMetaPool, rookRoot, "b")).To(BeNil())
			})

			It("removes a bucket whose versions have names RADOS refuses, and logs them", func(ctx SpecContext) {
				long, whole := f.put(ctx, f.s, "long"), f.put(ctx, f.s, "whole")
				f.leave(rec, "long")
				f.leave(rec, "whole")
				shard, _ := f.shardOf(rec, "\x801000_long")
				f.c.Object(rookIndexPool, "", shard).Omap["\x801000_nul\x00inside\x00iv"] = []byte("damaged")
				st, t := f.watched(ctx, rel, nil)
				t.long = versionOID(long)
				Expect(f.purgeThrough(ctx, st, false)).To(Succeed())
				Expect(f.data(rec)).To(ConsistOf(versionOID(long)))
				Expect(f.c.Object(testDataPool, "", versionOID(whole))).To(BeNil())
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
				f.c.BeforeWrite(testDataPool, "", oid, func(o *fakerados.Object) {
					f.c.BeforeWrite(testDataPool, "", oid, nil)
					o.Xattrs[meta.AttrIDTag] = []byte("newer")
					o.Xattrs[meta.AttrTailTag] = []byte("newer")
				})
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(untailed()).To(BeEmpty())
				gc := allGCEntries(f.c)
				Expect(gc).To(HaveLen(1))
				Expect(gc[0].Tag).To(Equal("newer"))
			})

			It("removes nothing of what the index holds once another owner has the bucket", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.put(ctx, f.s, "other")
				f.leave(rec, "k")
				f.leave(rec, "other")
				st, _ := f.watched(ctx, rel, func(n int) {
					if n == 1 {
						f.ahead.Add(int64(op.RemovalClaimLife + time.Minute))
						Expect(f.other.ChangeBucketOwner(ctx, f.record(ctx, f.other), bobOwner, "Bob", nil)).To(Succeed())
					}
				})
				Expect(f.purgeThrough(ctx, st, false)).To(MatchError(op.ErrRemovalRaced))
				Expect(f.data(rec)).To(HaveLen(4), "both versions and both OLH heads")
				Expect(f.indexObjects(rec)).NotTo(BeEmpty())
				instance, ep, _ := f.owners(ctx)
				Expect([]string{instance, ep}).To(Equal([]string{"bob", "bob"}))
			})

			It("finishes an index a reshard made while it read the one before", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				st, _ := f.watched(ctx, rel, func(n int) {
					if n != 1 {
						return
					}
					cur := f.record(ctx, f.other)
					next := *cur
					next.Info.Layout.Current.Gen++
					for i, oid := range driver.ShardOIDsForTest(&cur.Info) {
						o := f.c.Object(rookIndexPool, "", oid)
						to := driver.ShardOIDsForTest(&next.Info)[i]
						f.c.Put(rookIndexPool, "", to, nil)
						moved := f.c.Object(rookIndexPool, "", to)
						moved.Omap, moved.OmapHdr = maps.Clone(o.Omap), slices.Clone(o.OmapHdr)
						f.c.Remove(rookIndexPool, "", oid)
					}
					Expect(f.other.PutBucketInfo(ctx, &next)).To(Succeed())
				})
				Expect(f.purgeThrough(ctx, st, false)).To(Succeed())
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
				omap := f.c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap
				e := rgwcls.DecodeOLHEntry(denc.NewDecoder(omap[rgwcls.OLHDataKey("k")]))
				edit(&e)
				omap[rgwcls.OLHDataKey("k")] = encode(e)
			}
			// strand makes k's OLH entry that of an OLH head since made again.
			strand := func() {
				GinkgoHelper()
				editOLH(func(e *rgwcls.OLHEntry) { e.Tag, e.Exists, e.PendingRemoval = "gone", false, true })
			}
			for what, during := range map[string]func(oid string, write func()){
				"before its head is read": func(oid string, write func()) { f.c.BeforeRead(testDataPool, "", oid, write) },
				"before its OLH entry is marked": func(_ string, write func()) {
					f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*fakerados.Object) { write() })
				},
				"before a head of another OLH than its entry's goes": func(oid string, write func()) {
					strand()
					f.c.BeforeWrite(testDataPool, "", oid, func(*fakerados.Object) { write() })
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
					f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*fakerados.Object) {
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
					Eventually(ctx, linking).Should(BeClosed())
					f.c.BeforeRead(testDataPool, "", olh, func() {
						if reads.Add(1) == 1 {
							close(link)
							Eventually(ctx, done).Should(Receive(BeNil()))
						}
					})
				})
				f.c.BeforeWrite(testDataPool, "", olh, func(*fakerados.Object) { started() })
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
			// unlinkOLH makes k's OLH head one no link followed.
			unlinkOLH := func() {
				GinkgoHelper()
				omap := f.c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap
				delete(omap, rgwcls.OLHDataKey("k"))
				delete(omap, "k")
				head := f.c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_k").Xattrs
				delete(head, meta.AttrOLHInfo)
				head[meta.AttrOLHVer] = []byte{}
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
					omap := f.c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap
					delete(omap, rgwcls.OLHDataKey("k"))
					delete(omap, "k")
					f.c.Object(testDataPool, "", rec.Info.Bucket.Marker+"_k").Xattrs[meta.AttrOLHVer] = []byte("9")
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
								f = newRemovalFixture(ctx, rel)
								rec = f.create(ctx, meta.BucketVersioned)
							}
							leave(ctx)
							cur := f.record(ctx, f.s)
							cur.Info.Flags = cur.Info.Flags&^meta.BucketVersionsSuspended | flags
							Expect(f.s.PutBucketInfo(ctx, cur)).To(Succeed())
							if !f.dieAt(ctx, rel, n, func(st *driver.Store) error { return f.purgeThrough(ctx, st, false) }) {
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
					f.c.FailNextWrite(testDataPool, "", versionOID(key), syscall.EIO)
					linked := make(chan error, 1)
					linking, link := make(chan struct{}), make(chan struct{})
					st, _ := f.watched(ctx, rel, nil)
					f.c.BeforeRead(testDataPool, "", rec.Info.Bucket.Marker+"_k", once(func() {
						f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*fakerados.Object) {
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
						Eventually(ctx, linking).Should(BeClosed())
					}))
					Expect(f.purgeThrough(ctx, st, false)).NotTo(Succeed())
					close(link)
					Eventually(ctx, linked).Should(Receive(BeNil()))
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
							f = newRemovalFixture(ctx, rel)
							rec = f.create(ctx, meta.BucketVersioned)
						}
						last := later()
						key := f.put(ctx, f.s, last)
						f.leave(rec, last)
						start(ctx)
						var writes atomic.Int64
						ran := false
						purge := func(*fakerados.Object) {
							if writes.Add(1) != int64(at) {
								return
							}
							defer GinkgoRecover()
							ran = true
							f.c.FailNextWrite(testDataPool, "", versionOID(key), syscall.EIO)
							err := f.removeBucket(ctx, false)
							Expect(err).To(HaveOccurred())
							if errors.Is(err, op.ErrBucketNotEmpty) {
								refused++
							}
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
							f = newRemovalFixture(ctx, rel)
							rec = f.create(ctx, meta.BucketVersioned)
						}
						start(ctx)
						key := meta.ObjKey{Name: "k"}
						if !c.suspended {
							key.Instance = meta.NewInstance()
						}
						if !f.dieAt(ctx, rel, n, func(st *driver.Store) error {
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
				omap := f.c.Object(rookIndexPool, "", shard).Omap
				en := rgwcls.DecodeDirEntry(denc.NewDecoder(omap[at]))
				en.VersionedEpoch, en.Meta.Mtime = 0, time.Now().Add(time.Hour)
				omap[at] = encode(en)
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
					info.Target.Key.Instance = instance
					head.Xattrs[meta.AttrOLHInfo] = encode(info)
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
				f.c.BeforeWrite(testDataPool, "", olh, func(o *fakerados.Object) {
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
						omap := f.c.Object(rookIndexPool, "", shard).Omap
						en := rgwcls.DecodeDirEntry(denc.NewDecoder(omap[from]))
						en.Exists = false
						en.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{Op: uint8(modify), Timestamp: time.Now().Add(time.Duration(f.ahead.Load()))}}}
						if at == "" { // prepared once the shard is read
							en.Key.Instance = ""
							f.c.BeforeRead(testDataPool, "", rec.Info.Bucket.Marker+"_k", once(func() { omap["\x801000_k\x00i"] = encode(en) }))
						} else {
							omap[from] = encode(en)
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
				omap := f.c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap
				delete(omap, rgwcls.OLHDataKey("k"))
				delete(omap, "k")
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
					f.c.BeforeWrite(rookIndexPool, "", indexShardOID(rec, "k"), func(*fakerados.Object) { write() })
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
				f.c.BeforeWrite(testDataPool, "", rec.Info.Bucket.Marker+"_k", func(*fakerados.Object) {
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
					f.c.BeforeWrite(testDataPool, "", olh, func(o *fakerados.Object) {
						f.c.BeforeWrite(testDataPool, "", olh, nil)
						o.Xattrs[meta.AttrIDTag] = []byte("newer")
						o.Xattrs[meta.AttrTailTag] = []byte("newer")
					})
					Expect(f.removeBucket(ctx, false)).To(Succeed())
					Expect(untailed()).To(BeEmpty())
					gc := allGCEntries(f.c)
					Expect(gc).To(HaveLen(1))
					Expect(gc[0].Tag).To(Equal("newer"))
				})
			}
			It("removes what a client writes to a key it finished before the bucket goes", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				f.c.BeforeWrite(rookMetaPool, rookRoot, "b", func(*fakerados.Object) {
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
				for i := range 20 {
					name := fmt.Sprintf("k%02d", i)
					f.put(ctx, f.s, name)
					f.leave(rec, name)
				}
				for _, oid := range f.indexObjects(rec) {
					omap := f.c.Object(rookIndexPool, "", oid).Omap
					for k := range omap {
						if strings.HasPrefix(k, "\x801000_") {
							omap[k] = []byte("damaged")
						}
					}
				}
				st, t := f.watched(ctx, rel, nil)
				t.rawCap = 2
				Expect(f.purgeThrough(ctx, st, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("removes the OLH head of a key whose OLH entry alone a damaged shard still holds", func(ctx SpecContext) {
				key := f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, instance := f.shardOf(rec, "\x801000_k")
				omap := f.c.Object(rookIndexPool, "", shard).Omap
				delete(omap, instance)
				omap["\x801001_z"] = []byte("damaged")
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
				f.c.Object(rookIndexPool, "", shard).Omap[key] = []byte("damaged")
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
				omap := f.c.Object(rookIndexPool, "", shardOID).Omap
				var instances []string
				for _, k := range slices.Sorted(maps.Keys(omap)) {
					if strings.HasPrefix(k, "\x801000_"+beside+"\x00") {
						instances = append(instances, k)
					}
				}
				omap[instances[1]] = []byte("damaged")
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
				omap := f.c.Object(rookIndexPool, "", shardOID).Omap
				var instances []string
				for _, k := range slices.Sorted(maps.Keys(omap)) {
					if strings.HasPrefix(k, "\x801000_k\x00") {
						instances = append(instances, k)
					}
				}
				omap[instances[4]] = []byte("damaged")
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(f.data(rec)).To(ConsistOf(oids[4:]))
				Expect(f.logs.String()).To(MatchRegexp(`"key":"k","versions_reached":4,`))
			})
			It("keeps the bucket when the omap of a damaged shard cannot be read for now", func(ctx SpecContext) {
				f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, key := f.shardOf(rec, "\x801000_k")
				f.c.Object(rookIndexPool, "", shard).Omap[key] = []byte("damaged")
				st, t := f.watched(ctx, rel, nil)
				t.rawErr = &radosclient.Error{Errno: 5}
				Expect(f.purgeThrough(ctx, st, false)).NotTo(Succeed())
				Expect(f.data(rec)).To(HaveLen(2))
				Expect(f.indexObjects(rec)).NotTo(BeEmpty())
				t.rawErr = nil
				Expect(f.purgeThrough(ctx, st, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("removes the head of a version whose id holds an underscore", func(ctx SpecContext) {
				key := f.put(ctx, f.s, "k")
				f.leave(rec, "k")
				shard, instance := f.shardOf(rec, "\x801000_k")
				omap := f.c.Object(rookIndexPool, "", shard).Omap
				omap["\x801000_k\x00ix_y"] = omap[instance]
				oid := versionOID(meta.ObjKey{Name: "k", Instance: "x_y"})
				f.c.Put(testDataPool, "", oid, nil)
				f.c.Object(testDataPool, "", oid).Xattrs = maps.Clone(f.c.Object(testDataPool, "", versionOID(key)).Xattrs)
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				f.gone(ctx, rec)
			})
			It("queues the tails of a head that goes between its read and its removal", func(ctx SpecContext) {
				key := putBig(ctx, "k")
				f.leave(rec, "k")
				oid := versionOID(key)
				f.c.BeforeWrite(testDataPool, "", oid, func(*fakerados.Object) { f.c.Remove(testDataPool, "", oid) })
				Expect(f.removeBucket(ctx, false)).To(Succeed())
				Expect(untailed()).To(BeEmpty())
				Expect(chainOIDs(allGCEntries(f.c))).NotTo(BeEmpty())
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
				t := &onEntriesRead{Cluster: f.c, shards: map[string]int{}, reads: map[string]int{}}
				t.change = func(n int) {
					if n == 3 {
						Expect(f.data(rec)).To(ConsistOf(rec.Info.Bucket.Marker+"_"+name), "the OLH head alone of the first shards' leftovers")
					}
				}
				st, err := driver.Open(ctx, t, conf(map[string]string{"rgw_bucket_index_max_aio": "2"}), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(st.Close)
				Expect(f.purgeThrough(ctx, st, false)).To(Succeed())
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
				st, t := f.watched(ctx, rel, nil)
				Expect(f.purgeThrough(ctx, st, false)).To(Succeed())
				f.gone(ctx, rec)
				total := 0
				for _, n := range t.reads {
					total += n
				}
				AddReportEntry("reads of the index and data pools", fmt.Sprintf("%d, of %d shards", total, len(shards)))
				Expect(t.shards).To(HaveLen(len(shards)))
				for _, oid := range shards {
					Expect(t.shards[oid]).To(Equal(1), oid)
				}
			})
		})
	}
})
