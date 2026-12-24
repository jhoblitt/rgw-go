package driver_test

import (
	"bytes"
	"context"
	"crypto/md5"
	"encoding/hex"
	"fmt"
	"maps"
	"net/http"
	"net/url"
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
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// dyingCluster is a gateway's view of a cluster, whose every op fails once
// left writes were made, as those of a gateway that dies then: none of them
// reaches the cluster.
type dyingCluster struct {
	*fakerados.Cluster
	left atomic.Int64
	died atomic.Bool
}

func (c *dyingCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	return dyingPool{p, c}, err
}

type dyingPool struct {
	radosclient.Pool
	c *dyingCluster
}

func (p dyingPool) WithLocator(loc string) radosclient.Pool {
	return dyingPool{p.Pool.WithLocator(loc), p.c}
}

func (p dyingPool) Read(ctx context.Context, oid string, rop *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	if p.c.died.Load() {
		return 0, radosclient.ErrClosed
	}
	return p.Pool.Read(ctx, oid, rop, flags)
}

func (p dyingPool) Write(ctx context.Context, oid string, w *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	if p.c.left.Add(-1) < 0 {
		p.c.died.Store(true)
		return 0, radosclient.ErrClosed
	}
	return p.Pool.Write(ctx, oid, w, flags)
}

// reshardedCluster is a gateway's view of a cluster in which a reshard has
// copied an index shard and not switched to it yet, and after which nothing of
// the lost-th op that writes the shard's omap raw stays but what the class
// wrote in it, all that the reshard log records.
type reshardedCluster struct {
	*fakerados.Cluster
	pool, shard string
	lost        int
	seen        atomic.Int64
}

func (c *reshardedCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if pool != c.pool {
		return p, err
	}
	return reshardedPool{p, c}, err
}

type reshardedPool struct {
	radosclient.Pool
	c *reshardedCluster
}

func (p reshardedPool) WithLocator(loc string) radosclient.Pool {
	return reshardedPool{p.Pool.WithLocator(loc), p.c}
}

func (p reshardedPool) Write(ctx context.Context, oid string, w *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	raw := false
	logged := radosclient.NewWriteOp()
	for _, st := range w.Steps() {
		switch st := st.(type) {
		case *radosclient.OmapSetStep, *radosclient.OmapRmKeysStep:
			raw = true
		case *radosclient.ExecStep:
			logged.Exec(st.Class, st.Method, st.In)
		}
	}
	if oid != p.c.shard || !raw || p.c.seen.Add(1) != int64(p.c.lost) {
		return p.Pool.Write(ctx, oid, w, flags)
	}
	o := p.c.Object(p.c.pool, "", oid)
	omap, hdr := maps.Clone(o.Omap), slices.Clone(o.OmapHdr)
	ver, err := p.Pool.Write(ctx, oid, w, flags)
	if err != nil {
		return ver, err
	}
	o = p.c.Object(p.c.pool, "", oid)
	o.Omap, o.OmapHdr = omap, hdr
	if len(logged.Steps()) == 0 {
		return ver, nil
	}
	return p.Pool.Write(ctx, oid, logged, flags)
}

// nullStarts are the instances a key is written at, in order, for each state a
// null version is removed from.
var nullStarts = [][]string{{""}, {"null"}, {"v1", ""}, {"v1", "null"}, {"", "v1"}, {"v1", "", "null"}, {"v1", "null", ""}}

var _ = Describe("the removal of the null version of a key with versions, on a bucket never versioned", func() {
	var (
		c     *fakerados.Cluster
		clk   *specClock
		s     *driver.Store
		rec   *op.BucketRecord
		rel   denc.Release
		shard string
	)
	// gateway is a store on cl, with write tags and tail names of its own.
	gateway := func(ctx context.Context, cl radosclient.Cluster) *driver.Store {
		GinkgoHelper()
		kv := map[string]string{"rgw_cache_enabled": "false", "rgw_max_chunk_size": "4096", "rgw_obj_stripe_size": "4096"}
		g, err := driver.Open(ctx, cl, conf(kv), driver.Options{Release: &rel})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(g, clk.Now)
		return g
	}
	open := func(ctx context.Context, r denc.Release) {
		rel, c, clk = r, newPutCluster(), &specClock{t: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)}
		c.SetClock(clk.Now)
		s = gateway(ctx, c)
		rec = testBucket(putBucketID, 11)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
	}
	// bury closes the store of a gateway that died, whose close may fail too.
	bury := func(dead *driver.Store) {
		settle(dead)
		if err := dead.Close(); err != nil {
			GinkgoWriter.Println("closing a dead gateway's store:", err)
		}
	}
	key := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
	body := func(what string) []byte { return bytes.Repeat([]byte(what), 10000/len(what)) }
	putAs := func(ctx context.Context, s *driver.Store, instance, what string) error {
		b := body(what)
		_, err := s.PutObject(ctx, rec, key(instance), bytes.NewReader(b), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(b))})
		settle(s)
		return err
	}
	// start writes k's versions in order.
	start := func(ctx context.Context, instances ...string) {
		GinkgoHelper()
		for _, in := range instances {
			Expect(putAs(ctx, s, in, "old "+in)).To(Succeed())
			clk.Advance(time.Second)
		}
	}
	del := func(ctx context.Context, instance string) error {
		_, err := s.DeleteObject(ctx, rec, key(instance), op.DeleteParams{})
		settle(s)
		return err
	}
	head := func() *fakerados.Object { return c.Object(testDataPool, "", olhHeadOID(plainKey)) }
	// listed is the versions listed, a delete marker's instance marked.
	listed := func() []string {
		out := []string{}
		for _, en := range c.ListEntries(rookIndexPool, "", shard, "k") {
			in := en.Key.Instance
			if en.Flags&rgwcls.FlagDeleteMarker != 0 {
				in += " (marker)"
			}
			out = append(out, in)
		}
		return out
	}
	count := func() uint64 { return c.Header(rookIndexPool, "", shard).Stats[1].NumEntries }
	// data is what a GET of k reads, tails and all, or "" for a 404.
	data := func(ctx context.Context) string {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, plainKey)
		Expect(err).NotTo(HaveOccurred())
		if !st.Exists {
			return ""
		}
		Expect(st.Manifest).NotTo(BeNil(), "k is served with no data")
		stripes, err := st.Manifest.Stripes()
		Expect(err).NotTo(HaveOccurred())
		queued := chainOIDs(allGCEntries(c))
		var b []byte
		for i := range stripes {
			oid := stripes[i].OID()
			Expect(queued).NotTo(ContainElement(oid), "its tail is queued to the GC")
			o := c.Object(testDataPool, "", oid)
			Expect(o).NotTo(BeNil())
			b = append(b, o.Data...)
		}
		return string(b)
	}
	// expectOLHWhole checks that k's head and OLH entry stand or go together,
	// whichever writer comes next finding both or neither, and that the head's
	// epoch is not past the entry's, which would refuse that writer's replay.
	expectOLHWhole := func() {
		GinkgoHelper()
		e, known := c.OLHEntry(rookIndexPool, "", shard, "k")
		o := head()
		if known {
			Expect(o).NotTo(BeNil(), "the index knows an OLH whose head is gone")
			Expect(string(o.Xattrs[meta.AttrOLHIDTag])).To(Equal(e.Tag))
			Expect(parseVer(o.Xattrs[meta.AttrOLHVer])).To(BeNumerically("<=", e.Epoch))
		} else if o != nil {
			Expect(parseVer(o.Xattrs[meta.AttrOLHVer])).To(BeZero(), "the head holds the epoch of an OLH the index lost")
		}
	}
	// expectDeleted checks what a delete of k that succeeded leaves: v1 alone,
	// current, if k had it, and if not nothing listed, and no more than the
	// OLH, which holds no version.
	expectDeleted := func(ctx context.Context, v1 bool) {
		GinkgoHelper()
		if v1 {
			Expect(listed()).To(Equal([]string{"v1"}))
			Expect(data(ctx)).To(Equal(string(body("old v1"))))
			Expect(count()).To(BeEquivalentTo(1))
			Expect(head().Data).To(BeEmpty())
			return
		}
		Expect(listed()).To(BeEmpty())
		Expect(data(ctx)).To(BeEmpty())
		Expect(count()).To(BeZero())
		expectOLHWhole()
		if o := head(); o != nil {
			Expect(o.Data).To(BeEmpty())
			Expect(slices.DeleteFunc(slices.Collect(maps.Keys(o.Xattrs)), func(name string) bool { return strings.HasPrefix(name, meta.AttrOLHPrefix) })).To(BeEmpty())
			Expect(meta.DecodeOLHInfo(denc.NewDecoder(o.Xattrs[meta.AttrOLHInfo])).Removed).To(BeTrue())
			e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
			Expect(e.Exists).To(BeFalse())
			Expect(e.PendingRemoval).To(BeFalse(), "no gateway may take the OLH for one being cleared")
			Expect(e.PendingLog).To(BeEmpty())
			Expect(slices.Collect(maps.Keys(c.Object(rookIndexPool, "", shard).Omap))).To(ContainElements("k", rgwcls.OLHDataKey("k")))
			return
		}
		Expect(c.Object(rookIndexPool, "", shard).Omap).To(BeEmpty())
	}
	// radosgwPut is a radosgw's PutObject of k at instance, of data with no
	// tail.
	radosgwPut := func(ctx context.Context, instance string) *rgwNullWriter {
		GinkgoHelper()
		scratch := newPutCluster()
		seedShards(scratch, rec)
		seedRecordInstance(scratch, rec)
		g := gateway(ctx, scratch)
		Expect(g.PutObject(ctx, rec, plainKey, strings.NewReader("radosgw's"), op.PutParams{Attrs: attrsWithACL(initiator), Size: 9})).Error().NotTo(HaveOccurred())
		settle(g)
		Expect(g.Close()).To(Succeed())
		w := newRGWWriter(c, s, rec, rel, instance)
		w.tag = "radosgws-put"
		return &rgwNullWriter{rgwWriter: w, o: storedOn(scratch, testDataPool, "", olhHeadOID(plainKey))}
	}
	// expectServed checks that w's write, acknowledged, is what both gateways
	// serve and list.
	expectServed := func(ctx context.Context, w *rgwNullWriter) {
		GinkgoHelper()
		Expect(readAsRadosgw(ctx, w.rgwWriter)).To(Equal("radosgw's"))
		Expect(data(ctx)).To(Equal("radosgw's"))
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(HaveLen(1))
		// The listing takes a pending entry's metadata from the head.
		fromHead := md5.Sum([]byte("radosgw's"))
		Expect(res.Entries[0].ETag).To(BeElementOf(versionMeta(w.key).ETag, hex.EncodeToString(fromHead[:])), "the write's own entry is the one listed")
	}
	// noRemovalLogged checks after every write of the index that k's OLH log
	// names no removal that takes the OLH head's data in whoever's replay. A
	// listing's suggestion may still write the shard once the spec has opened
	// the next cluster.
	noRemovalLogged := func() {
		cl, sh := c, shard
		cl.AfterWrite(rookIndexPool, "", sh, func() {
			defer GinkgoRecover()
			e, _ := cl.OLHEntry(rookIndexPool, "", sh, "k")
			for _, log := range e.PendingLog {
				for _, en := range log {
					Expect(en.Op).NotTo(Equal(rgwcls.OLHOpUnlinkOLH))
					Expect(en.Op == rgwcls.OLHOpRemoveInstance && en.Key.Instance != "v1").To(BeFalse())
				}
			}
		})
	}
	// ghost leaves k's null version as radosgw's delete does: the head
	// without its data, the version's entry gone and its list entry not.
	ghost := func(ctx context.Context) {
		GinkgoHelper()
		x := s.NewIndexOpForTest(rec, plainKey, "radosgws-delete")
		Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
		o := head()
		o.Data = nil
		maps.DeleteFunc(o.Xattrs, func(name string, _ []byte) bool { return !strings.HasPrefix(name, meta.AttrOLHPrefix) })
		o.Version++
		x.CompleteDel(rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: o.Version}, clk.Now())
		settle(s)
	}

	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+r.String(), func() {
			BeforeEach(func(ctx SpecContext) { open(ctx, r) })
			AfterEach(func() { settle(s) })

			for _, versions := range nullStarts {
				v1 := slices.Contains(versions, "v1")
				It(fmt.Sprintf("logs no removal of the null version, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					if len(versions) == 1 && versions[0] == "" {
						head().Xattrs[meta.AttrOLHVer] = []byte("1")
					}
					noRemovalLogged()
					Expect(del(ctx, "")).To(Succeed())
					expectDeleted(ctx, v1)
				})

				if len(versions) == 1 && versions[0] == "" {
					continue // a plain object, with no OLH
				}
				// Each next writer meets what a gateway that died at each write of
				// the delete left, first at once and then once the index takes
				// the dead gateway's pending ops for dead.
				DescribeTable(fmt.Sprintf("loses no write that follows a delete stopped at any of its writes, over %q", versions),
					func(ctx SpecContext, next string) {
						for n := int64(0); ; n++ {
							By(fmt.Sprintf("stopping after %d writes", n))
							open(ctx, r)
							start(ctx, versions...)
							noRemovalLogged()
							dc := &dyingCluster{Cluster: c}
							dc.left.Store(1 << 40)
							dying := gateway(ctx, dc)
							dc.left.Store(n)
							_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
							settle(dying)
							stopped := dc.died.Load()
							bury(dying)
							if !stopped {
								Expect(err).NotTo(HaveOccurred())
								Expect(n).To(BeNumerically(">=", 4))
								expectDeleted(ctx, v1)
								return
							}
							expectOLHWhole()
							// The null version's data is served whole or not at all.
							Expect(readAsRadosgw(ctx, newRGWWriter(c, s, rec, rel, ""))).NotTo(BeEmpty())
							if instance, ok := strings.CutPrefix(next, "radosgw "); ok {
								w := radosgwPut(ctx, instance)
								for _, step := range w.Steps() {
									step(ctx)
								}
								if instance == "" {
									Expect(w.acked).To(BeTrue())
								}
								if w.acked {
									expectServed(ctx, w)
									expectOLHWhole()
								}
								clk.Advance(5 * time.Minute)
							} else if instance, ok := strings.CutPrefix(next, "put "); ok {
								perr := putAs(ctx, s, instance, "new")
								if perr != nil {
									// It gave way to the dead gateway's removal, which the
									// pass over the versions such writes record cancels.
									Expect(perr).To(MatchError(op.ErrSlowDown), "no write is acknowledged and lost")
									clk.Advance(10 * time.Minute)
									Expect(s.RelistUnlisted(ctx, rec)).Error().NotTo(HaveOccurred())
									settle(s)
									perr = putAs(ctx, s, instance, "new")
								}
								Expect(perr).NotTo(HaveOccurred())
								Expect(data(ctx)).To(Equal(string(body("new"))))
								Expect(s.UpdateOLH(ctx, rec, plainKey)).To(Succeed())
								settle(s)
								Expect(data(ctx)).To(Equal(string(body("new"))))
								Expect(listed()).To(ContainElement(instance))
								clk.Advance(5 * time.Minute)
							}
							Expect(del(ctx, "")).To(Succeed())
							expectDeleted(ctx, v1)
						}
					},
					Entry("a PUT", "put "),
					Entry("a PUT at null", "put null"),
					Entry("a radosgw's PUT", "radosgw "),
					Entry("a radosgw's PUT naming null", "radosgw null"),
					Entry("another DELETE", "delete"),
				)
			}

			// The key has been linked past epoch 2, where the class starts the
			// OLH of a key it knows nothing of.
			for _, versions := range [][]string{{"null"}, {"null", "null"}, {"null", ""}, {"null", "null", "null", ""}, {"v1", ""}, {"v1", "null", ""}} {
				for _, instance := range []string{"", "null"} {
					It(fmt.Sprintf("loses no write a radosgw makes at %q at any point of the delete, over %q", instance, versions), func(ctx SpecContext) {
						for n := int64(1); ; n++ {
							By(fmt.Sprintf("writing before write %d of the delete", n))
							open(ctx, r)
							start(ctx, versions...)
							w := radosgwPut(ctx, instance)
							var seen atomic.Int64
							var wrote atomic.Bool
							write := func(*fakerados.Object) {
								if seen.Add(1) != n {
									return
								}
								wrote.Store(true)
								for _, step := range w.Steps() {
									step(ctx)
								}
							}
							c.BeforeWrite(rookIndexPool, "", shard, write)
							c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), write)
							derr := del(ctx, "")
							c.BeforeWrite(rookIndexPool, "", shard, nil)
							c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), nil)
							if !wrote.Load() {
								Expect(derr).NotTo(HaveOccurred())
								Expect(n).To(BeNumerically(">", 4))
								return
							}
							if derr != nil {
								Expect(derr).To(Or(MatchError(op.ErrConcurrentModification), MatchError(op.ErrSlowDown)))
							}
							expectOLHWhole()
							if w.acked {
								expectServed(ctx, w)
							}
							clk.Advance(5 * time.Minute)
							Expect(del(ctx, "")).To(Succeed())
							expectDeleted(ctx, slices.Contains(versions, "v1"))
						}
					})

					It(fmt.Sprintf("loses no write a radosgw at %q has begun, stopped at any of its writes, over %q", instance, versions), func(ctx SpecContext) {
						for m := range 8 {
							for n := int64(0); ; n++ {
								By(fmt.Sprintf("stopping after %d writes, at step %d of the PUT", n, m))
								open(ctx, r)
								start(ctx, versions...)
								w := radosgwPut(ctx, instance)
								steps := w.Steps()
								for _, step := range steps[:m] {
									step(ctx)
								}
								dc := &dyingCluster{Cluster: c}
								dc.left.Store(1 << 40)
								dying := gateway(ctx, dc)
								dc.left.Store(n)
								_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
								settle(dying)
								stopped := dc.died.Load()
								bury(dying)
								for _, step := range steps[m:] {
									step(ctx)
								}
								expectOLHWhole()
								// A delete that took the write's data came after it.
								if w.acked && len(head().Data) > 0 {
									expectServed(ctx, w)
								}
								clk.Advance(5 * time.Minute)
								Expect(del(ctx, "")).To(Succeed(), "after %v", err)
								expectDeleted(ctx, slices.Contains(versions, "v1"))
								if !stopped {
									break
								}
							}
						}
					})
				}
			}

			// A v20 shard's reshard copied the key before the op and logs none of
			// what a raw write changes.
			for _, versions := range nullStarts {
				if slices.Equal(versions, []string{""}) {
					continue
				}
				DescribeTable(fmt.Sprintf("leaves a key later writes list and the next removal clears when a reshard misses a write, over %q", versions),
					func(ctx SpecContext, purge bool) {
						for n := 1; ; n++ {
							By(fmt.Sprintf("missing index write %d", n))
							open(ctx, r)
							start(ctx, versions...)
							rc := &reshardedCluster{Cluster: c, pool: rookIndexPool, shard: shard, lost: n}
							g := gateway(ctx, rc)
							_, derr := g.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
							settle(g)
							Expect(g.Close()).To(Succeed())
							seen := int(rc.seen.Load())
							if seen < n {
								Expect(derr).NotTo(HaveOccurred())
								return
							}
							expectOLHWhole()
							clk.Advance(5 * time.Minute)
							for range 2 {
								w := radosgwPut(ctx, "")
								for _, step := range w.Steps() {
									step(ctx)
								}
								Expect(w.acked).To(BeTrue())
								expectServed(ctx, w)
							}
							if purge {
								Expect(op.PurgeObjects(ctx, s.Env(), heldAs(rec))).To(Succeed())
								settle(s)
								Expect(listed()).To(Or(BeEmpty(), Equal([]string{"v1"})))
								Expect(head().Data).To(BeEmpty())
								continue
							}
							Expect(del(ctx, "")).To(Succeed())
							expectDeleted(ctx, slices.Contains(versions, "v1"))
						}
					},
					Entry("a DELETE", false),
					Entry("a purge", true),
				)
			}

			for _, versions := range [][]string{{"v1", ""}, {"", "v1"}, {"v1", "", "null"}} {
				It(fmt.Sprintf("clears what radosgw's delete leaves listed, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					ghost(ctx)
					noRemovalLogged()
					Expect(listed()).To(HaveLen(len(versions)))
					Expect(del(ctx, "")).To(Succeed())
					expectDeleted(ctx, true)
				})
			}

			// lateRepair is what a radosgw's listing sent of k: an entry with flags,
			// none when k was a plain object and those of a version's list entry for
			// the null version's.
			lateRepair := func(flags uint16) rgwcls.DirEntry {
				en := rgwcls.NewDirEntry()
				en.Key.Name, en.Exists, en.Flags, en.Tag = "k", true, flags, "a-put"
				en.Ver = rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: 1}
				en.Meta = rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Size: 3, AccountedSize: 3, Mtime: clk.Now()}
				return en
			}
			// lateUpdate lands over k's version marker the update made while k was a
			// plain object.
			lateUpdate := func(ctx context.Context) {
				GinkgoHelper()
				landLateUpdate(ctx, c, shard, lateRepair(0), rel)
			}
			expectMarked := func() {
				GinkgoHelper()
				marker, ok := c.Entry(rookIndexPool, "", shard, "k")
				Expect(ok).To(BeTrue(), "the key has no version marker beside its OLH entry")
				Expect(marker.Flags).To(Equal(rgwcls.FlagVerMarker))
				Expect(marker.Exists).To(BeFalse())
			}
			for _, versions := range nullStarts {
				if slices.Equal(versions, []string{""}) {
					continue
				}
				DescribeTable(fmt.Sprintf("puts back the version marker a late repair of radosgw's took, over %q", versions),
					func(ctx SpecContext, deleted bool, flags uint16, repair byte) {
						start(ctx, versions...)
						if deleted {
							Expect(del(ctx, "")).To(Succeed())
						}
						if repair == rgwcls.SuggestUpdate {
							landLateUpdate(ctx, c, shard, lateRepair(flags), rel)
						} else {
							p, err := c.Pool(ctx, rookIndexPool, "")
							Expect(err).NotTo(HaveOccurred())
							w := radosclient.NewWriteOp()
							rgwcls.SuggestChanges(w, []rgwcls.Suggestion{{Op: repair, Entry: lateRepair(flags)}}, rel)
							Expect(p.Write(ctx, shard, w, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
							Expect(c.Object(rookIndexPool, "", shard).Omap).NotTo(HaveKey("k"))
						}
						noRemovalLogged()
						Expect(del(ctx, "")).To(Succeed())
						expectDeleted(ctx, slices.Contains(versions, "v1"))
						expectMarked()
						w := radosgwPut(ctx, "")
						for _, step := range w.Steps() {
							step(ctx)
						}
						Expect(w.acked).To(BeTrue(), "the key takes a null write as before")
						expectServed(ctx, w)
						Expect(del(ctx, "")).To(Succeed())
						expectDeleted(ctx, slices.Contains(versions, "v1"))
					},
					Entry("an update made from the plain object", false, uint16(0), rgwcls.SuggestUpdate),
					Entry("one that lands after a DELETE", true, uint16(0), rgwcls.SuggestUpdate),
					Entry("one made from the null version's list entry", false, rgwcls.FlagVer|rgwcls.FlagCurrent, rgwcls.SuggestUpdate),
					Entry("one made from it that lands after a DELETE", true, rgwcls.FlagVer|rgwcls.FlagCurrent, rgwcls.SuggestUpdate),
					Entry("a removal", false, uint16(0), rgwcls.SuggestRemove),
					Entry("a removal that lands after a DELETE", true, uint16(0), rgwcls.SuggestRemove),
				)
				It(fmt.Sprintf("finishes a delete that met a late update of radosgw's and stopped at any of its writes, over %q", versions), func(ctx SpecContext) {
					for n := int64(0); ; n++ {
						By(fmt.Sprintf("stopping after %d writes", n))
						open(ctx, r)
						start(ctx, versions...)
						lateUpdate(ctx)
						noRemovalLogged()
						dc := &dyingCluster{Cluster: c}
						dc.left.Store(1 << 40)
						dying := gateway(ctx, dc)
						dc.left.Store(n)
						_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
						settle(dying)
						stopped := dc.died.Load()
						bury(dying)
						if !stopped {
							Expect(err).NotTo(HaveOccurred())
							Expect(n).To(BeNumerically(">=", 4))
							return
						}
						expectOLHWhole()
						clk.Advance(5 * time.Minute)
						Expect(del(ctx, "")).To(Succeed())
						expectDeleted(ctx, slices.Contains(versions, "v1"))
						expectMarked()
					}
				})
			}

			for _, versions := range [][]string{{"v1"}, {"v1", ""}, {"v1", "null", ""}} {
				It(fmt.Sprintf("waits for a write on the entry a late update of radosgw's left, until the index takes it for dead, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					lateUpdate(ctx)
					noRemovalLogged()
					Expect(s.NewIndexOpForTest(rec, plainKey, "a-dead-put").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
					err := del(ctx, "")
					if len(versions) > 1 { // a null version to unlink
						Expect(err).To(MatchError(op.ErrSlowDown))
						Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
					}
					en, ok := c.Entry(rookIndexPool, "", shard, "k")
					Expect(ok).To(BeTrue())
					Expect(en.PendingMap).To(HaveLen(1), "the write can still complete")
					clk.Advance(5 * time.Minute)
					Expect(del(ctx, "")).To(Succeed())
					expectDeleted(ctx, true)
					expectMarked()
				})
			}
			It("logs the removal of a late update of radosgw's in a zone that logs data", func(ctx SpecContext) {
				start(ctx, "v1") // with null data, the removal of that takes the entry
				lateUpdate(ctx)
				logData(c)
				g := gateway(ctx, c)
				DeferCleanup(g.Close)
				Expect(g.Zone().LogData).To(BeTrue())
				Expect(g.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).Error().NotTo(HaveOccurred())
				settle(g)
				expectDeleted(ctx, true)
				sent := c.Suggestions(rookIndexPool, "", shard)
				Expect(sent[len(sent)-1]).To(And(HaveField("Op", rgwcls.SuggestRemove), HaveField("Log", true)))
			})

			// The PUT meets the key without its version marker, as the marker goes
			// back and with it there.
			for _, versions := range [][]string{{"null"}, {"v1", ""}, {"v1", "null", ""}} {
				It(fmt.Sprintf("loses no acknowledged write that meets a delete over a late update of radosgw's, over %q", versions), func(ctx SpecContext) {
					// meet runs the first n steps of a PUT before index write from of a
					// delete, and the others once it wrote the index upTo times more, or
					// is over. It reports whether the delete made write from.
					meet := func(from, upTo int64, n int) bool {
						By(fmt.Sprintf("%d steps of a PUT before index write %d of the delete, and the others %d writes on", n, from, upTo))
						open(ctx, r)
						driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
						start(ctx, versions...)
						lateUpdate(ctx)
						w := radosgwPut(ctx, "")
						steps := w.Steps()
						run := func(steps []func(context.Context)) {
							for _, step := range steps {
								step(ctx)
							}
						}
						var seen, since atomic.Int64
						met, finished := false, false
						c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
							if seen.Add(1) != from {
								return
							}
							met = true
							run(steps[:n])
							c.AfterWrite(rookIndexPool, "", shard, func() {
								if since.Add(1) == upTo {
									finished = true
									noRemovalLogged()
									run(steps[n:])
								}
							})
						})
						err := del(ctx, "")
						c.BeforeWrite(rookIndexPool, "", shard, nil)
						noRemovalLogged()
						if !met {
							Expect(err).NotTo(HaveOccurred())
							return false
						}
						if err != nil {
							Expect(err).To(Or(MatchError(op.ErrSlowDown), MatchError(op.ErrConcurrentModification)))
						}
						if !finished {
							run(steps[n:])
						}
						if w.acked && len(head().Data) > 0 {
							// The PUT leaves the version it wrote over listed, and counted,
							// when it found the entry the late update left.
							Expect(readAsRadosgw(ctx, w.rgwWriter)).To(Equal("radosgw's"))
							Expect(data(ctx)).To(Equal("radosgw's"))
							Expect(listed()).To(ContainElement(""))
							en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
							Expect(ok).To(BeTrue(), "the write's entry is gone")
							Expect(en.Tag).To(Equal(w.tag))
							Expect(en.Exists).To(BeTrue())
						}
						clk.Advance(5 * time.Minute)
						Expect(del(ctx, "")).To(Succeed())
						if slices.Contains(versions, "v1") {
							Expect(listed()).To(Equal([]string{"v1"}))
							Expect(data(ctx)).To(Equal(string(body("old v1"))))
						} else {
							Expect(listed()).To(BeEmpty())
							Expect(data(ctx)).To(BeEmpty())
						}
						expectMarked()
						return true
					}
					for from := int64(1); meet(from, 1, 0); from++ {
						for n := 1; n < 9; n++ {
							for _, upTo := range []int64{1, 2, 4, 100} {
								meet(from, upTo, n)
							}
						}
					}
				})
			}

			// clears removes k's head as a radosgw's clear_olh does, once a delete
			// has taken its data, and runs then.
			clears := func(ctx context.Context, then func()) {
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), nil)
					p, err := c.Pool(ctx, testDataPool, "")
					Expect(err).NotTo(HaveOccurred())
					w := radosclient.NewWriteOp()
					w.Remove()
					Expect(p.Write(ctx, olhHeadOID(plainKey), w, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
					then()
				})
			}

			It("leaves nothing in the index of a key whose head a radosgw clears before the entries go", func(ctx SpecContext) {
				start(ctx, "null", "null")
				clears(ctx, func() {})
				Expect(del(ctx, "")).To(Succeed())
				Expect(head()).To(BeNil())
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(BeEmpty())
				w := radosgwPut(ctx, "")
				for _, step := range w.Steps() {
					step(ctx)
				}
				Expect(w.acked).To(BeTrue())
				expectServed(ctx, w)
			})

			It("lists a write that found no head, once a radosgw cleared it, over a late update of radosgw's", func(ctx SpecContext) {
				for n := int64(1); ; n++ {
					By(fmt.Sprintf("the write going on after index write %d of the delete since the clear", n))
					open(ctx, r)
					start(ctx, "null", "null")
					lateUpdate(ctx)
					w := radosgwPut(ctx, "")
					steps := w.Steps()
					var writes atomic.Int64
					clears(ctx, func() {
						steps[0](ctx)
						c.AfterWrite(rookIndexPool, "", shard, func() {
							if writes.Add(1) == n {
								for _, step := range steps[1:] {
									step(ctx)
								}
							}
						})
					})
					Expect(del(ctx, "")).To(Succeed())
					if writes.Load() < n {
						Expect(n).To(BeNumerically(">", 2))
						return
					}
					Expect(w.acked).To(BeTrue())
					expectServed(ctx, w)
				}
			})

			It("lists a write that prepared its entry behind the version marker since a radosgw cleared the head", func(ctx SpecContext) {
				start(ctx, "null", "null")
				w := radosgwPut(ctx, "")
				steps := w.Steps()
				clears(ctx, func() {
					steps[0](ctx)
					steps[1](ctx)
				})
				Expect(del(ctx, "")).To(Succeed())
				omap := c.Object(rookIndexPool, "", shard).Omap
				Expect(slices.Collect(maps.Keys(omap))).To(Equal([]string{"k"}), "the write's pending entry, at the plain key")
				for _, step := range steps[2:] {
					step(ctx)
				}
				Expect(w.acked).To(BeTrue())
				expectServed(ctx, w)
				Expect(slices.Collect(maps.Keys(c.Object(rookIndexPool, "", shard).Omap))).To(Equal([]string{"k"}))
			})

			It("keeps the head of an OLH linked and emptied since the delete read the index", func(ctx SpecContext) {
				start(ctx, "")
				head().Xattrs[meta.AttrOLHVer] = []byte("1")
				var raced atomic.Bool
				c.BeforeRead(testDataPool, "", olhHeadOID(plainKey), func() {
					// The step that finds no entry is the last.
					if len(c.Object(rookIndexPool, "", shard).Omap) > 0 || !raced.CompareAndSwap(false, true) {
						return
					}
					Expect(putAs(ctx, s, "null", "new")).To(Succeed())
					Expect(del(ctx, "")).To(Succeed())
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(raced.Load()).To(BeTrue())
				Expect(head()).NotTo(BeNil())
				expectDeleted(ctx, false)
			})

			It("serves a write that lands as the head of a version radosgw's delete left is marked", func(ctx SpecContext) {
				start(ctx, "null", "null")
				ghost(ctx)
				w := radosgwPut(ctx, "")
				c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), func(*fakerados.Object) {
					c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), nil)
					for _, step := range w.Steps() {
						step(ctx)
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(w.acked).To(BeTrue())
				expectServed(ctx, w)
				expectOLHWhole()
			})

			// Another delete's cancel leaves the entry of a write at no version, where
			// the class takes any completion for newer.
			for _, versions := range [][]string{{"null"}, {"v1", ""}, {"v1", "null", ""}} {
				It(fmt.Sprintf("keeps the entry of a write that lands once the data is gone and another delete cancels on, over %q", versions), func(ctx SpecContext) {
					for n := range 9 {
						By(fmt.Sprintf("reading the entries after %d steps of the PUT", n))
						open(ctx, r)
						start(ctx, versions...)
						w := radosgwPut(ctx, "")
						steps := w.Steps()
						other := s.NewIndexOpForTest(rec, plainKey, "another-delete")
						var entries, landed atomic.Bool
						c.BeforeRead(rookIndexPool, "", shard, func() {
							if len(head().Data) > 0 || !entries.CompareAndSwap(false, true) {
								return
							}
							Expect(other.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
							for _, step := range steps[:n] {
								step(ctx)
							}
							c.BeforeRead(testDataPool, "", olhHeadOID(plainKey), func() {
								if !landed.CompareAndSwap(false, true) {
									return
								}
								for _, step := range steps[n:] {
									step(ctx)
								}
								other.Cancel()
								settle(s)
							})
						})
						Expect(del(ctx, "")).To(Succeed())
						c.BeforeRead(rookIndexPool, "", shard, nil)
						c.BeforeRead(testDataPool, "", olhHeadOID(plainKey), nil)
						Expect(landed.Load()).To(BeTrue())
						Expect(w.acked).To(BeTrue())
						expectServed(ctx, w)
						en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
						Expect(ok).To(BeTrue(), "the write's entry is gone")
						Expect(en.Exists).To(BeTrue())
						Expect(count()).To(BeEquivalentTo(len(listed())))
						rec.Info.Flags |= meta.BucketVersioned
						Expect(putAs(ctx, s, "v2", "new")).To(Succeed())
						Expect(data(ctx)).To(Equal(string(body("new"))))
					}
				})
			}

			// A delete takes the data of a PUT that links as the delete reads the
			// key, and a later PUT takes the head after the delete's next op there.
			for _, versions := range [][]string{{"null"}, {"v1", "null"}, {"v1", ""}} {
				It(fmt.Sprintf("leaves no list entry without its version when a link lands inside its read of the key, over %q", versions), func(ctx SpecContext) {
					for read := int64(1); read <= 10; read++ {
						By(fmt.Sprintf("the link landing before read %d of the index after the data is gone", read))
						open(ctx, r)
						start(ctx, versions...)
						first, second := radosgwPut(ctx, ""), radosgwPut(ctx, "")
						second.tag = "another-put"
						steps := first.Steps()
						for _, step := range steps[:3] {
							step(ctx)
						}
						var reads atomic.Int64
						c.BeforeRead(rookIndexPool, "", shard, func() {
							if len(head().Data) > 0 || reads.Add(1) != read {
								return
							}
							for _, step := range steps[3:] {
								step(ctx)
							}
							c.AfterWrite(rookIndexPool, "", shard, func() {
								c.AfterWrite(rookIndexPool, "", shard, nil)
								for _, step := range second.Steps() {
									step(ctx)
								}
							})
						})
						Expect(del(ctx, "")).To(Succeed())
						c.BeforeRead(rookIndexPool, "", shard, nil)
						c.AfterWrite(rookIndexPool, "", shard, nil)
						if len(head().Data) > 0 {
							Expect(second.acked).To(BeTrue())
							expectServed(ctx, second)
						}
						Expect(putAs(ctx, s, "v2", "new")).To(Succeed())
						Expect(slices.Compact(listed())).To(HaveLen(len(listed())))
						Expect(count()).To(BeEquivalentTo(len(listed())))
					}
				})
			}

			// The version is filed at null, where its marker's entry is the one the
			// second delete prepares on. The class drops an entry that does not
			// exist with the last op pending on it, a cancel's.
			for _, versions := range [][]string{{"null"}, {"v1", "null"}, {"v1", "null", ""}} {
				It(fmt.Sprintf("keeps the marker another delete made, which its own cancel would drop, over %q", versions), func(ctx SpecContext) {
					for read := range int64(4) { // 0 is before its prepare
						for _, left := range []int64{2, 5, 6, 7, 20} {
							for _, step := range []int{0, 3, 8} {
								By(fmt.Sprintf("another delete stopping after %d writes at read %d of the index, and a PUT after %d steps", left, read, step))
								open(ctx, r)
								start(ctx, versions...)
								driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
								dc := &dyingCluster{Cluster: c}
								dc.left.Store(1 << 40)
								dying := gateway(ctx, dc)
								dc.left.Store(left)
								w := radosgwPut(ctx, "")
								steps := w.Steps()
								var reads atomic.Int64
								var landed atomic.Bool
								rival := func() {
									_, rerr := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
									GinkgoWriter.Println("the other delete:", rerr)
									settle(dying)
									c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), func(*fakerados.Object) {
										if landed.CompareAndSwap(false, true) {
											for _, s := range steps[:step] {
												s(ctx)
											}
										}
									})
								}
								c.BeforeRead(rookIndexPool, "", shard, func() {
									if reads.Add(1) == read {
										rival()
									}
								})
								if read == 0 {
									c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
										c.BeforeWrite(rookIndexPool, "", shard, nil)
										rival()
									})
								}
								derr := del(ctx, "")
								settle(s) // its cancel lands before the PUT's link
								if derr != nil {
									Expect(derr).To(MatchError(op.ErrConcurrentModification))
								}
								c.BeforeRead(rookIndexPool, "", shard, nil)
								c.BeforeWrite(rookIndexPool, "", shard, nil)
								c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), nil)
								bury(dying)
								n := 0
								if landed.Load() {
									n = step
								}
								for _, s := range steps[n:] {
									s(ctx)
								}
								if len(head().Data) > 0 {
									Expect(w.acked).To(BeTrue(), "the PUT is refused with its data on the head")
									expectServed(ctx, w)
								}
								clk.Advance(5 * time.Minute)
								if perr := putAs(ctx, s, "", "new"); perr != nil {
									// The other delete stopped with its removal prepared.
									Expect(perr).To(MatchError(op.ErrSlowDown), "a later write")
									Expect(del(ctx, "")).To(Succeed())
									Expect(putAs(ctx, s, "", "new")).To(Succeed(), "a later write")
								}
								Expect(data(ctx)).To(Equal(string(body("new"))))
								Expect(putAs(ctx, s, "v2", "newer")).To(Succeed(), "a later named version")
								Expect(del(ctx, "")).To(Succeed())
								Expect(slices.DeleteFunc(listed(), func(in string) bool { return in == "v1" })).To(Equal([]string{"v2"}))
							}
						}
					}
				})
			}

			It("ends by a DELETE the refusals that a radosgw's canceled write at null leaves behind a marker", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				refused, w := radosgwPut(ctx, "null"), radosgwPut(ctx, "")
				w.tag = "another-put"
				nullKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
				steps := refused.Steps()
				steps[0](ctx) // it reads the head before the delete takes the data
				var raced atomic.Bool
				c.AfterWrite(rookIndexPool, "", shard, func() {
					if !slices.Contains(listed(), "null (marker)") || !raced.CompareAndSwap(false, true) {
						return
					}
					steps[1](ctx)
					for _, step := range w.Steps()[:3] {
						step(ctx)
					}
					for _, step := range steps[2:] {
						step(ctx)
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(raced.Load()).To(BeTrue())
				Expect(refused.acked).To(BeFalse())
				Expect(c.Object(rookIndexPool, "", shard).Omap).NotTo(HaveKey(nullKey), "the marker's entry")
				Expect(putAs(ctx, s, "", "new")).To(MatchError(op.ErrNoSuchKey))
				Expect(putAs(ctx, s, "v2", "new")).To(MatchError(op.ErrNoSuchKey))
				Expect(del(ctx, "")).To(Succeed())
				Expect(putAs(ctx, s, "", "new")).To(Succeed())
				Expect(data(ctx)).To(Equal(string(body("new"))))
				Expect(putAs(ctx, s, "v2", "newer")).To(Succeed())
			})

			It("keeps the marker's entry a write at null prepares, over a PUT not yet linked, just before the unlink", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				first, second := radosgwPut(ctx, ""), radosgwPut(ctx, "null")
				second.tag = "another-put"
				var raced atomic.Bool
				c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
					if !slices.Contains(listed(), "null (marker)") || !raced.CompareAndSwap(false, true) {
						return
					}
					for _, step := range first.Steps()[:3] {
						step(ctx)
					}
					for _, step := range second.Steps()[:2] {
						step(ctx)
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(raced.Load()).To(BeTrue())
				nullKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(nullKey), "the entry the write prepared on")
				for _, step := range second.Steps()[2:] {
					step(ctx)
				}
				Expect(second.acked).To(BeTrue())
				expectServed(ctx, second)
			})

			It("clears a removal that stopped after its prepare once the index takes it for dead, and not before", func(ctx SpecContext) {
				start(ctx, "v1", "")
				Expect(del(ctx, "")).To(Succeed())
				Expect(s.NewIndexOpForTest(rec, plainKey, "a-dead-delete").Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				dataKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)
				Expect(del(ctx, "")).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(dataKey), "a live delete's")
				clk.Advance(5 * time.Minute)
				Expect(del(ctx, "")).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard).Omap).NotTo(HaveKey(dataKey))
				Expect(putAs(ctx, s, "", "new")).To(Succeed())
				Expect(count()).To(BeEquivalentTo(2))
			})

			It("keeps a write's prepare beside a dead removal's", func(ctx SpecContext) {
				start(ctx, "v1", "")
				Expect(del(ctx, "")).To(Succeed())
				Expect(s.NewIndexOpForTest(rec, plainKey, "a-dead-delete").Prepare(ctx, rgwcls.OpDel)).To(Succeed())
				Expect(s.NewIndexOpForTest(rec, plainKey, "another-put").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				clk.Advance(5 * time.Minute)
				Expect(del(ctx, "")).To(Succeed())
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)))
			})

			It("is SlowDown, with the data kept, when the entry at null changes at every read of it", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				nullKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
				var n atomic.Int64
				c.BeforeWrite(rookIndexPool, "", shard, func(o *fakerados.Object) {
					en := rgwcls.DecodeDirEntry(denc.NewDecoder(o.Omap[nullKey]))
					en.IndexVer = uint64(n.Add(1)) + 1000
					o.Omap[nullKey] = encodeAt(en, rel)
				})
				Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
				Expect(n.Load()).To(BeNumerically("<=", 100))
				Expect(data(ctx)).To(Equal(string(body("old null"))))
			})

			// A first write at null stopped before its link leaves the version it
			// filed unlisted, and a PUT takes the head before the delete that took
			// the write's data completes its removal there.
			DescribeTable("ends its removal of an unlisted entry under another write's data",
				func(ctx SpecContext, meanwhile func(ctx context.Context, o *fakerados.Object, nullKey string)) {
					start(ctx, "v1", "")
					first := radosgwPut(ctx, "null")
					for _, step := range first.Steps()[:4] {
						step(ctx)
					}
					nullKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
					Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(nullKey))
					w := radosgwPut(ctx, "")
					w.tag = "another-put"
					var landed, met atomic.Bool
					c.BeforeRead(rookIndexPool, "", shard, func() {
						if len(head().Data) > 0 || !landed.CompareAndSwap(false, true) {
							return
						}
						for _, step := range w.Steps() {
							step(ctx)
						}
						c.BeforeWrite(rookIndexPool, "", shard, func(o *fakerados.Object) {
							en := rgwcls.DecodeDirEntry(denc.NewDecoder(o.Omap[nullKey]))
							if len(en.PendingMap) > 0 && met.CompareAndSwap(false, true) {
								meanwhile(ctx, o, nullKey)
							}
						})
					})
					Expect(del(ctx, "")).To(Succeed())
					Expect(met.Load()).To(BeTrue())
					Expect(w.acked).To(BeTrue())
					expectServed(ctx, w)
					if b := c.Object(rookIndexPool, "", shard).Omap[nullKey]; b != nil {
						Expect(rgwcls.DecodeDirEntry(denc.NewDecoder(b)).PendingMap).To(BeEmpty(), "no removal stays pending")
					}
					Expect(putAs(ctx, s, "null", "new")).To(Succeed(), "a link meets no pending removal")
				},
				Entry("again once its entries changed", func(_ context.Context, o *fakerados.Object, _ string) {
					olh := rgwcls.DecodeOLHEntry(denc.NewDecoder(o.Omap[rgwcls.OLHDataKey("k")]))
					olh.Epoch++
					o.Omap[rgwcls.OLHDataKey("k")] = encodeAt(olh, rel)
				}),
				Entry("with success when another writer dropped the pending removal", func(_ context.Context, o *fakerados.Object, nullKey string) {
					en := rgwcls.DecodeDirEntry(denc.NewDecoder(o.Omap[nullKey]))
					en.PendingMap = nil
					o.Omap[nullKey] = encodeAt(en, rel)
				}),
			)

			// radosgw's clear_olh takes the OLH entry and the version marker after a
			// head removal that failed.
			for _, versions := range nullStarts {
				if len(versions) == 1 && versions[0] == "" {
					continue // no OLH to lose
				}
				It(fmt.Sprintf("removes a null version whose olh entry a clear took, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					w := newRGWWriter(c, s, rec, rel, "")
					w.ReadHead(ctx)
					Expect(w.ClearIndex(ctx)).To(Succeed())
					Expect(c.Object(rookIndexPool, "", shard).Omap).NotTo(HaveKey(rgwcls.OLHDataKey("k")))
					Expect(del(ctx, "")).To(Succeed())
					v1 := slices.Contains(versions, "v1")
					if versions[len(versions)-1] != "v1" {
						Expect(data(ctx)).To(BeEmpty())
					}
					Expect(slices.DeleteFunc(listed(), func(in string) bool { return in == "v1" })).To(BeEmpty())
					if v1 {
						Expect(count()).To(BeEquivalentTo(1))
					} else {
						Expect(count()).To(BeZero())
						Expect(c.Object(rookIndexPool, "", shard).Omap).To(BeEmpty())
						Expect(head()).To(BeNil())
					}
					Expect(putAs(ctx, s, "", "new")).To(Succeed())
					Expect(data(ctx)).To(Equal(string(body("new"))))
					next := radosgwPut(ctx, "")
					for _, step := range next.Steps() {
						step(ctx)
					}
					Expect(next.acked).To(BeTrue())
					Expect(readAsRadosgw(ctx, next.rgwWriter)).To(Equal("radosgw's"))
					Expect(del(ctx, "")).To(Succeed())
					Expect(slices.DeleteFunc(listed(), func(in string) bool { return in == "v1" })).To(BeEmpty())
				})
			}

			// The removal that names the entry's own omap key, which the class
			// removes for a cancel too, gives way to the write that refused it.
			for _, versions := range [][]string{{"v1", ""}, {"null", ""}, {"v1", "null", ""}} {
				It(fmt.Sprintf("keeps the entry of a PUT it gives way to, once a clear took the olh entry, over %q", versions), func(ctx SpecContext) {
					for n := int64(1); n <= 4; n++ {
						By(fmt.Sprintf("a PUT before index write %d after the head's removal", n))
						open(ctx, r)
						start(ctx, versions...)
						cw := newRGWWriter(c, s, rec, rel, "")
						cw.ReadHead(ctx)
						Expect(cw.ClearIndex(ctx)).To(Succeed())
						w := radosgwPut(ctx, "")
						var writes atomic.Int64
						c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
							if len(head().Data) > 0 || writes.Add(1) != n {
								return
							}
							for _, step := range w.Steps() {
								step(ctx)
							}
						})
						Expect(del(ctx, "")).To(Succeed())
						c.BeforeWrite(rookIndexPool, "", shard, nil)
						if writes.Load() < n {
							Expect(n).To(BeNumerically(">", 1))
							break
						}
						Expect(w.acked).To(BeTrue())
						_, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
						Expect(ok).To(BeTrue(), "the entry of the PUT's version")
						Expect(data(ctx)).To(Equal("radosgw's"))
						Expect(putAs(ctx, s, "v2", "newer")).To(Succeed())
					}
				})
			}

			// ownRemovals is the tags of the DELs pending on the null version's
			// entries.
			ownRemovals := func() []string {
				tags := []string{}
				for _, in := range []string{"", meta.NullInstance} {
					en, _ := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k", Instance: in})
					for _, p := range en.PendingMap {
						if rgwcls.ModifyOp(p.Info.Op) == rgwcls.OpDel {
							tags = append(tags, p.Tag)
						}
					}
				}
				return tags
			}
			// moves has another write change the key's version marker before each
			// write of the index once the head's data is gone. It is a write of
			// its own: the delete's cancels run beside each other.
			moves := func(ctx context.Context) {
				GinkgoHelper()
				p, err := c.Pool(ctx, rookIndexPool, "")
				Expect(err).NotTo(HaveOccurred())
				var n atomic.Uint64
				var moving atomic.Bool
				c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
					defer GinkgoRecover()
					if len(head().Data) > 0 || !moving.CompareAndSwap(false, true) {
						return
					}
					defer moving.Store(false)
					en := rgwcls.DecodeDirEntry(denc.NewDecoder(c.Object(rookIndexPool, "", shard).Omap["k"]))
					en.IndexVer = 1000 + n.Add(1)
					w := radosclient.NewWriteOp()
					w.OmapSet(map[string][]byte{"k": encodeAt(en, rel)})
					Expect(p.Write(ctx, shard, w, radosclient.OpFlagNone)).Error().NotTo(HaveOccurred())
				})
			}
			// refuses has every write of the index fail once the head's data is
			// gone, the first of them alone if once is set.
			refuses := func(once bool) {
				var n atomic.Int64
				refuse := func() {
					if len(head().Data) == 0 && (n.Add(1) == 1 || !once) {
						c.FailNextWrite(rookIndexPool, "", shard, syscall.EIO)
					}
				}
				c.BeforeRead(rookIndexPool, "", shard, refuse)
				if !once {
					c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) { refuse() })
				}
			}
			for _, versions := range [][]string{{"null"}, {"v1", ""}, {"v1", "null", ""}} {
				DescribeTable(fmt.Sprintf("cancels its own removal when it gives up with the data gone, over %q", versions),
					func(ctx SpecContext, meet func(ctx context.Context), want error) {
						start(ctx, versions...)
						Expect(s.NewIndexOpForTest(rec, meta.ObjKey{Name: "k", Instance: versions[len(versions)-1]}, "another-delete").Prepare(ctx, rgwcls.OpDel)).To(Succeed())
						meet(ctx)
						Expect(del(ctx, "")).To(MatchError(want))
						c.BeforeWrite(rookIndexPool, "", shard, nil)
						c.BeforeRead(rookIndexPool, "", shard, nil)
						Expect(head().Data).To(BeEmpty())
						Expect(ownRemovals()).To(Equal([]string{"another-delete"}))
						Expect(del(ctx, "")).To(Succeed())
					},
					Entry("under other writes", moves, op.ErrSlowDown),
					Entry("on a failure of the index", func(context.Context) { refuses(true) }, op.ErrUnknown),
				)

				It(fmt.Sprintf("lets the next write of the null version through after it gives up, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					moves(ctx)
					Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
					c.BeforeWrite(rookIndexPool, "", shard, nil)
					Expect(ownRemovals()).To(BeEmpty())
					Expect(putAs(ctx, s, "", "new")).To(Succeed())
					Expect(data(ctx)).To(Equal(string(body("new"))))
					Expect(del(ctx, "")).To(Succeed())
					Expect(data(ctx)).NotTo(Equal(string(body("new"))))
				})

				It(fmt.Sprintf("leaves its removal to the first delete past the tag timeout when its cancel fails too, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					refuses(false)
					Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
					c.BeforeWrite(rookIndexPool, "", shard, nil)
					c.BeforeRead(rookIndexPool, "", shard, nil)
					Expect(ownRemovals()).NotTo(BeEmpty())
					clk.Advance(5 * time.Minute)
					Expect(del(ctx, "")).To(Succeed())
					Expect(ownRemovals()).To(BeEmpty())
					Expect(putAs(ctx, s, "", "new")).To(Succeed())
					Expect(data(ctx)).To(Equal(string(body("new"))))
				})
			}

			It("keeps the entry a write that stops after its head has prepared, and counts it", func(ctx SpecContext) {
				start(ctx, "v1", "")
				w := radosgwPut(ctx, "")
				var landed atomic.Bool
				c.BeforeRead(rookIndexPool, "", shard, func() {
					if len(head().Data) > 0 || !landed.CompareAndSwap(false, true) {
						return
					}
					for _, step := range w.Steps()[:3] {
						step(ctx)
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(landed.Load()).To(BeTrue())
				Expect(string(head().Data)).To(Equal("radosgw's"))
				Expect(listed()).To(Equal([]string{"", "v1"}))
				en, _ := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
				Expect(en.Exists).To(BeTrue())
				Expect(count()).To(BeEquivalentTo(2))
				clk.Advance(5 * time.Minute)
				Expect(del(ctx, "")).To(Succeed())
				expectDeleted(ctx, true)
			})

			It("serves a named version that becomes current as the null version's data goes", func(ctx SpecContext) {
				start(ctx, "v1", "")
				c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), func(*fakerados.Object) {
					c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), nil)
					Expect(putAs(ctx, s, "v2", "new")).To(Succeed())
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(data(ctx)).To(Equal(string(body("new"))))
				Expect(listed()).To(Equal([]string{"v2", "v1"}))
				Expect(head().Data).To(BeEmpty())
			})

			It("logs no removal when the key's other version goes before the marker's unlink", func(ctx SpecContext) {
				start(ctx, "v1", "")
				_, err := s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: "v1"}, op.DeleteParams{})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(listed()).To(ConsistOf("", "v1"), "a named version's own removal leaves it listed (plan task V37)")
				noRemovalLogged()
				var gone atomic.Bool
				c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
					if len(head().Data) > 0 || !gone.CompareAndSwap(false, true) {
						return
					}
					// The completion marks the version, and the unlink follows.
					c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
						c.BeforeWrite(rookIndexPool, "", shard, nil)
						n, err := s.RemoveDamagedVersions(ctx, rec, plainKey)
						Expect(err).NotTo(HaveOccurred())
						Expect(n).To(Equal(1))
					})
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(gone.Load()).To(BeTrue())
				Expect(listed()).To(BeEmpty())
				expectOLHWhole()
				Expect(head()).NotTo(BeNil())
			})

			It("clears the second entry a write over what radosgw's delete leaves gives the null version", func(ctx SpecContext) {
				start(ctx, "v1", "")
				ghost(ctx)
				Expect(putAs(ctx, s, "", "new")).To(Succeed())
				Expect(listed()).To(Equal([]string{"", "", "v1"}))
				noRemovalLogged()
				var marked []string
				c.AfterWrite(rookIndexPool, "", shard, func() {
					if now := listed(); marked == nil && slices.Contains(now, " (marker)") {
						marked = now
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				c.AfterWrite(rookIndexPool, "", shard, nil)
				Expect(marked).To(Equal([]string{" (marker)", "v1"}), "one op leaves one entry of the null version")
				expectDeleted(ctx, true)
			})

			It("makes the version below current past one whose own delete left it listed", func(ctx SpecContext) {
				start(ctx, "v1", "v2", "")
				Expect(del(ctx, "v2")).To(Succeed())
				Expect(listed()).To(Equal([]string{"", "v2", "v1"}))
				Expect(del(ctx, "")).To(Succeed())
				expectDeleted(ctx, true)
			})

			DescribeTable("leaves one entry, counted once, for a write landing while it runs",
				func(ctx SpecContext, versions []string, instance string) {
					// The write runs whole before the nth write of the index.
					for n := 1; ; n++ {
						By(fmt.Sprintf("writing at index write %d", n))
						open(ctx, r)
						start(ctx, versions...)
						seen, raced := 0, false
						c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
							if seen++; seen != n || raced {
								return
							}
							raced = true
						})
						var perr error
						c.AfterWrite(rookIndexPool, "", shard, func() {
							if raced && perr == nil {
								raced = false
								c.AfterWrite(rookIndexPool, "", shard, nil)
								c.BeforeWrite(rookIndexPool, "", shard, nil)
								perr = putAs(ctx, s, instance, "new")
								seen = -1
							}
						})
						_, derr := s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
						settle(s)
						if seen >= 0 {
							Expect(derr).NotTo(HaveOccurred())
							return
						}
						if derr != nil {
							Expect(derr).To(Or(MatchError(op.ErrConcurrentModification), MatchError(op.ErrSlowDown)))
						}
						if perr != nil {
							Expect(perr).To(MatchError(op.ErrSlowDown))
							continue
						}
						if head() == nil || len(head().Data) == 0 {
							// The delete took the write.
							Expect(derr).NotTo(HaveOccurred())
							expectDeleted(ctx, slices.Contains(versions, "v1"))
							continue
						}
						Expect(data(ctx)).To(Equal(string(body("new"))))
						if derr == nil {
							Expect(count()).To(BeEquivalentTo(len(listed())), "every entry counted is listed")
							Expect(slices.DeleteFunc(listed(), func(in string) bool { return in != instance })).To(HaveLen(1))
						}
					}
				},
				Entry("over the null version", []string{"v1", ""}, ""),
				Entry("over the entry at null", []string{"null"}, ""),
				Entry("over the entry at null, of a named version", []string{"v1", "null"}, ""),
				Entry("at null, over the entry there", []string{"v1", "null"}, "null"),
			)

			// The write's link fails on a key whose current version has no entry.
			It("waits for the link of a write at null whose data is on the head, and then leaves its version alone", func(ctx SpecContext) {
				start(ctx, "v1", "")
				rival := gateway(ctx, c)
				landed, linked, done := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				var started, atHead atomic.Bool
				var link sync.Once
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					if bytes.HasPrefix(head().Data, []byte("new")) && atHead.CompareAndSwap(false, true) {
						close(landed)
						<-linked
					}
				})
				c.BeforeRead(rookIndexPool, "", shard, func() {
					if len(head().Data) == 0 && started.CompareAndSwap(false, true) {
						go func() { done <- putAs(ctx, rival, "null", "new") }()
						<-landed
					}
				})
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					link.Do(func() { close(linked); done <- <-done })
					return nil
				})
				Expect(del(ctx, "")).To(Succeed())
				link.Do(func() { close(linked) })
				Eventually(ctx, done).WithTimeout(10 * time.Second).Should(Receive(BeNil()))
				Expect(data(ctx)).To(Equal(string(body("new"))))
				Expect(listed()).To(Equal([]string{"null", "v1"}))
				Expect(count()).To(BeEquivalentTo(2))
			}, SpecTimeout(time.Minute))

			// A radosgw's write naming versionId=null has written the head and
			// not yet completed its entry.
			It("leaves nothing listed of a first write at null whose data it removes", func(ctx SpecContext) {
				start(ctx, "v1")
				raced := false
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					if raced || len(head().Data) == 0 {
						return
					}
					raced = true
					_, err := s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				})
				Expect(putAs(ctx, s, "null", "new")).To(Succeed())
				Expect(raced).To(BeTrue())
				expectDeleted(ctx, true)
			})

			It("is SlowDown, writing nothing, while another write at null is under way over the entry there", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				Expect(s.NewIndexOpForTest(rec, key("null"), "another-put").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				c.ResetCounters()
				Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
				Expect(c.WriteOrder(testDataPool, "")).To(BeEmpty())
				Expect(c.WriteOrder(rookIndexPool, "")).To(BeEmpty())
				clk.Advance(5 * time.Minute)
				Expect(del(ctx, "")).To(Succeed(), "once the index takes the write for dead")
				expectDeleted(ctx, true)
			})

			// pendingAt is the tags of the writes pending on the entry at null.
			pendingAt := func() []string {
				GinkgoHelper()
				b := c.Object(rookIndexPool, "", shard).Omap[rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "null"}, false)]
				Expect(b).NotTo(BeNil())
				d := denc.NewDecoder(b)
				en := rgwcls.DecodeDirEntry(d)
				Expect(d.Err()).NotTo(HaveOccurred())
				var tags []string
				for _, p := range en.PendingMap {
					tags = append(tags, p.Tag)
				}
				return tags
			}
			prepareAtNull := func(ctx context.Context) {
				GinkgoHelper()
				Expect(s.NewIndexOpForTest(rec, key("null"), "another-put").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
			}

			It("is SlowDown, keeping the entry, when a write at null prepares it once the data is gone", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					if len(head().Data) == 0 {
						c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), nil)
						prepareAtNull(ctx)
					}
				})
				Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
				Expect(pendingAt()).To(Equal([]string{"another-put"}))
			})

			// clearOLH takes k's OLH entry and version marker, as a radosgw's
			// clear_olh does.
			clearOLH := func(ctx context.Context) {
				GinkgoHelper()
				cw := newRGWWriter(c, s, rec, rel, "")
				cw.ReadHead(ctx)
				Expect(cw.ClearIndex(ctx)).To(Succeed())
			}
			for _, cleared := range []bool{false, true} {
				It(fmt.Sprintf("is SlowDown, and refuses no write at null, when one prepares on the marker it made, olh entry cleared %t", cleared), func(ctx SpecContext) {
					start(ctx, "v1", "null")
					if cleared {
						clearOLH(ctx)
					}
					rival := gateway(ctx, c)
					var derr error
					var raced, met atomic.Bool
					// The write's prepare lands once the delete has made its marker, and
					// the rest of the write once the delete is over.
					c.AfterWrite(rookIndexPool, "", shard, func() {
						if !slices.Contains(listed(), "null (marker)") || !raced.CompareAndSwap(false, true) {
							return
						}
						prepareAtNull(ctx)
						met.Store(true)
					})
					derr = del(ctx, "")
					c.AfterWrite(rookIndexPool, "", shard, nil)
					Expect(met.Load()).To(BeTrue())
					Expect(derr).To(MatchError(op.ErrSlowDown))
					Expect(pendingAt()).To(Equal([]string{"another-put"}))
					Expect(putAs(ctx, rival, "null", "new")).To(Succeed())
					Expect(data(ctx)).To(Equal(string(body("new"))))
					clk.Advance(5 * time.Minute)
					Expect(del(ctx, "")).To(Succeed())
					Expect(listed()).To(Equal([]string{"v1"}))
				})
			}

			for _, versions := range [][]string{{"v1", "null"}, {"v1", "", "null"}} {
				It(fmt.Sprintf("lets the next write at either instance be read, over a cleared olh entry and %q", versions), func(ctx SpecContext) {
					for _, next := range []string{"null", ""} {
						open(ctx, r)
						start(ctx, versions...)
						clearOLH(ctx)
						Expect(del(ctx, "")).To(Succeed())
						Expect(putAs(ctx, s, next, "new")).To(Succeed())
						Expect(data(ctx)).To(Equal(string(body("new"))), "written at %q", next)
					}
				})
			}

			// plain is the entry the class files the null version at when the key
			// has no version marker.
			plain := func() rgwcls.DirEntry {
				b, ok := c.Object(rookIndexPool, "", shard).Omap["k"]
				if !ok {
					return rgwcls.DirEntry{}
				}
				return rgwcls.DecodeDirEntry(denc.NewDecoder(b))
			}
			It("keeps the entry of a PUT that began the key anew, over a cleared olh entry", func(ctx SpecContext) {
				start(ctx, "null", "")
				clearOLH(ctx)
				refuses(true)
				Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
				c.BeforeRead(rookIndexPool, "", shard, nil)
				Expect(head().Data).To(BeEmpty())
				// This delete finishes that one, and prepares its removal at no
				// version. A third ends the key before it goes on.
				rival := gateway(ctx, c)
				var raced atomic.Bool
				c.AfterWrite(rookIndexPool, "", shard, func() {
					defer GinkgoRecover()
					if raced.Swap(true) {
						return
					}
					Expect(plain().PendingMap).To(HaveLen(1))
					Expect(rival.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).Error().NotTo(HaveOccurred())
					settle(rival)
					Expect(head()).To(BeNil())
					Expect(putAs(ctx, rival, "", "new")).To(Succeed())
					settle(rival)
					Expect(plain().Exists).To(BeTrue())
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(raced.Load()).To(BeTrue())
				Expect(data(ctx)).To(Equal(string(body("new"))))
				Expect(plain().Exists).To(BeTrue(), "the PUT's entry")
				Expect(plain().PendingMap).To(BeEmpty())
				Expect(count()).To(BeEquivalentTo(1))
			})

			It("still removes the version at null when it gives way to a write filed at the plain key, over a cleared olh entry", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				clearOLH(ctx)
				w := radosgwPut(ctx, "")
				var raced atomic.Bool
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					if raced.Swap(true) {
						return
					}
					for _, step := range w.Steps()[:4] {
						step(ctx)
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(plain().Exists).To(BeTrue(), "the PUT's entry")
				Expect(string(head().Data)).To(Equal("radosgw's"))
				Expect(listed()).NotTo(ContainElement("null"))
			})

			It("takes the entry a write filed without linking it, once a delete that stopped has taken its data", func(ctx SpecContext) {
				start(ctx, "v1")
				clearOLH(ctx)
				for _, step := range radosgwPut(ctx, "").Steps()[:4] {
					step(ctx)
				}
				Expect(plain().Exists).To(BeTrue())
				Expect(string(head().Data)).To(Equal("radosgw's"))
				refuses(false)
				Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
				c.BeforeWrite(rookIndexPool, "", shard, nil)
				c.BeforeRead(rookIndexPool, "", shard, nil)
				Expect(plain().Exists).To(BeTrue())
				Expect(del(ctx, "")).To(Succeed())
				Expect(plain().Exists).To(BeFalse())
				Expect(listed()).To(Equal([]string{"v1"}))
				Expect(count()).To(BeEquivalentTo(1))
			})

			for _, versions := range [][]string{{"v1", ""}, {"v1", "null", ""}} {
				It(fmt.Sprintf("leaves its removal to the first delete past the tag timeout when its cancel fails too, over a cleared olh entry and %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					clearOLH(ctx)
					refuses(false)
					Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
					c.BeforeWrite(rookIndexPool, "", shard, nil)
					c.BeforeRead(rookIndexPool, "", shard, nil)
					Expect(plain().PendingMap).NotTo(BeEmpty())
					clk.Advance(5 * time.Minute)
					Expect(del(ctx, "")).To(Succeed())
					Expect(plain().PendingMap).To(BeEmpty())
					Expect(putAs(ctx, s, "", "new")).To(Succeed())
					Expect(data(ctx)).To(Equal(string(body("new"))))
				})
			}

			It("stays removed through a replay of a link the head already has", func(ctx SpecContext) {
				start(ctx, "null")
				w := radosgwPut(ctx, "null")
				for _, step := range w.Steps()[:7] { // all but the trim of the log
					step(ctx)
				}
				e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
				Expect(e.PendingLog).NotTo(BeEmpty())
				var writes atomic.Int64
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					defer GinkgoRecover()
					if o := head(); len(o.Data) == 0 {
						writes.Add(1)
						Expect(meta.DecodeOLHInfo(denc.NewDecoder(o.Xattrs[meta.AttrOLHInfo])).Removed).To(BeTrue())
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(writes.Load()).To(BeNumerically(">", 1), "the removal and the replay")
				expectDeleted(ctx, false)
			})

			It("keeps the entry a write at null has pending, unlisted, when it drops the marker of a key whose olh entry a clear took", func(ctx SpecContext) {
				start(ctx, "v1", "")
				clearOLH(ctx)
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					if len(head().Data) == 0 {
						c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), nil)
						prepareAtNull(ctx)
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(listed()).To(Equal([]string{"v1"}))
				Expect(pendingAt()).To(Equal([]string{"another-put"}))
				clk.Advance(5 * time.Minute)
			})

			It("keeps the list entry of a write it gives way to when it drops its own marker, over a cleared olh entry", func(ctx SpecContext) {
				start(ctx, "null", "")
				clearOLH(ctx)
				rival := gateway(ctx, c)
				var raced atomic.Bool
				c.AfterWrite(rookIndexPool, "", shard, func() {
					if !slices.Contains(listed(), " (marker)") || !raced.CompareAndSwap(false, true) {
						return
					}
					Expect(putAs(ctx, rival, "", "new")).To(Succeed())
					Expect(putAs(ctx, rival, "v9", "newer")).To(Succeed())
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(raced.Load()).To(BeTrue())
				Expect(listed()).To(ConsistOf("v9", ""))
				Expect(string(head().Data)).To(HavePrefix("new"))
			})

			It("keeps the marker it made while a write at null is pending on it", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				rival := gateway(ctx, c)
				c.AfterWrite(rookIndexPool, "", shard, func() {
					if slices.Contains(listed(), "null (marker)") {
						c.AfterWrite(rookIndexPool, "", shard, nil)
						Expect(putAs(ctx, rival, "", "new")).To(Succeed())
						prepareAtNull(ctx)
					}
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(data(ctx)).To(Equal(string(body("new"))))
				Expect(pendingAt()).To(Equal([]string{"another-put"}))
			})

			DescribeTable("succeeds when another delete finishes the removal it began",
				func(ctx SpecContext, instance string, marked bool) {
					start(ctx, "v1", instance)
					rival := gateway(ctx, c)
					finished := false
					c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
						if len(head().Data) > 0 || marked && !slices.Contains(listed(), instance+" (marker)") {
							return
						}
						c.BeforeWrite(rookIndexPool, "", shard, nil)
						Expect(rival.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).Error().NotTo(HaveOccurred())
						finished = true
					})
					Expect(del(ctx, "")).To(Succeed())
					Expect(finished).To(BeTrue())
					expectDeleted(ctx, true)
				},
				Entry("before its entries become a marker's", "", false),
				Entry("before the marker goes", "", true),
				Entry("before its entries at null become a marker's", "null", false),
				Entry("before the marker at null goes", "null", true),
			)

			It("removes a version whose own removal was logged and never replayed, with the last of the key", func(ctx SpecContext) {
				start(ctx, "v1", "")
				dc := &dyingCluster{Cluster: c}
				dc.left.Store(1 << 40)
				dying := gateway(ctx, dc)
				c.AfterWrite(rookIndexPool, "", shard, func() {
					if e, _ := c.OLHEntry(rookIndexPool, "", shard, "k"); len(e.PendingLog) > 0 {
						dc.died.Store(true)
					}
				})
				Expect(dying.UnlinkObjInstanceForTest(ctx, rec, key("v1"), driver.OLHUnlink{})).NotTo(Succeed())
				c.AfterWrite(rookIndexPool, "", shard, nil)
				bury(dying)
				Expect(listed()).To(Equal([]string{""}))
				Expect(c.Object(testDataPool, "", instanceHeadOID(key("v1")))).NotTo(BeNil())
				clk.Advance(5 * time.Minute)

				Expect(del(ctx, "")).To(Succeed())
				expectDeleted(ctx, false)
				Expect(c.Object(testDataPool, "", instanceHeadOID(key("v1")))).To(BeNil())
			})

			It("keeps the OLH and the entry of a write that prepares it just before the key's entries go", func(ctx SpecContext) {
				start(ctx, "null")
				c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
					if !slices.Equal(listed(), []string{"null (marker)"}) {
						return
					}
					c.BeforeWrite(rookIndexPool, "", shard, nil)
					Expect(s.NewIndexOpForTest(rec, plainKey, "another-put").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				})
				Expect(del(ctx, "")).To(Succeed())
				expectOLHWhole()
				Expect(listed()).To(BeEmpty())
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)))
			})

			It("is SlowDown, keeping the entry, when a write at null prepares one just before the key's entries go", func(ctx SpecContext) {
				start(ctx, "null")
				Expect(del(ctx, "")).To(Succeed())
				Expect(putAs(ctx, s, "", "new")).To(Succeed())
				nullKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
				Expect(c.Object(rookIndexPool, "", shard).Omap).NotTo(HaveKey(nullKey))
				var raced atomic.Bool
				c.BeforeWrite(rookIndexPool, "", shard, func(*fakerados.Object) {
					if l := listed(); len(l) != 1 || !strings.Contains(l[0], "(marker)") || !raced.CompareAndSwap(false, true) {
						return
					}
					Expect(s.NewIndexOpForTest(rec, meta.ObjKey{Name: "k", Instance: meta.NullInstance}, "another-put").Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				})
				Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
				Expect(raced.Load()).To(BeTrue())
				expectOLHWhole()
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(nullKey))
			})

			for _, versions := range [][]string{{"null"}, {"null", ""}, {"v1", ""}} {
				It(fmt.Sprintf("replays the link of a radosgw that stopped after it, over %q", versions), func(ctx SpecContext) {
					for m := 5; m < 8; m++ {
						By(fmt.Sprintf("stopping before step %d of the PUT", m))
						open(ctx, r)
						start(ctx, versions...)
						w := radosgwPut(ctx, "")
						for _, step := range w.Steps()[:m] {
							step(ctx)
						}
						Expect(del(ctx, "")).To(Succeed())
						expectDeleted(ctx, slices.Contains(versions, "v1"))
					}
				})
			}

			It("is SlowDown, writing nothing, while the shard's reshard logs its writes", func(ctx SpecContext) {
				start(ctx, "v1", "")
				setReshardStatus(ctx, c, shard, rgwcls.ReshardInLogRecord)
				c.ResetCounters()
				Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
				Expect(c.WriteOrder(testDataPool, "")).To(BeEmpty())
				Expect(c.WriteOrder(rookIndexPool, "")).To(BeEmpty())
				setReshardStatus(ctx, c, shard, rgwcls.ReshardNone)
				Expect(del(ctx, "")).To(Succeed())
				expectDeleted(ctx, true)
			})

			DescribeTable("takes the head for the null version's by either sign of its data",
				func(ctx SpecContext, attr string) {
					start(ctx, "v1", "")
					delete(head().Xattrs, attr)
					Expect(del(ctx, "")).To(Succeed())
					expectDeleted(ctx, true)
				},
				Entry("its manifest", meta.AttrETag),
				Entry("its ETag", meta.AttrManifest),
			)

			It("counts the removal in the quota's cached stats", func(ctx SpecContext) {
				start(ctx, "v1", "")
				rec.Info.Quota = meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true}
				Expect(s.CheckQuota(ctx, rec, rec.Info.Owner, 0, 0)).To(Succeed())
				before := driver.CachedBucketStatsForTest(s, rec)
				Expect(del(ctx, "")).To(Succeed())
				after := driver.CachedBucketStatsForTest(s, rec)
				Expect(before.NumObjects - after.NumObjects).To(BeEquivalentTo(1))
				Expect(before.Size - after.Size).To(BeEquivalentTo(len(body("old "))))
			})

			DescribeTable("checks the object lock of the null version, not of the version current",
				func(ctx SpecContext, held string) {
					start(ctx, "", "v1")
					oid := olhHeadOID(plainKey)
					if held == "v1" {
						oid = instanceHeadOID(key("v1"))
					}
					c.Object(testDataPool, "", oid).Xattrs[meta.AttrObjectLegalHold] = objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})
					// The two heads' RADOS versions, of two objects, may be equal.
					c.Object(testDataPool, "", instanceHeadOID(key("v1"))).Version = head().Version
					rec.Info.Flags |= meta.BucketObjLockEnabled
					seedRecordInstance(c, rec)
					env := s.Env()
					env.Authz = op.OwnerOnly{}
					u := meta.NewUserInfo()
					u.UserID = *rec.Info.Owner.User
					err := (&op.DeleteObject{}).Execute(ctx, &op.Request{
						Method: http.MethodDelete, Bucket: "plain", BucketRec: rec, Object: plainKey, Env: env,
						Identity: op.Identity{User: &u, Owner: rec.Info.Owner, OpMask: op.OpTypeAll}, Header: http.Header{}, Query: url.Values{},
					})
					settle(s)
					if held == "v1" {
						Expect(err).NotTo(HaveOccurred())
						expectDeleted(ctx, true)
						return
					}
					Expect(err).To(MatchError(op.ErrAccessDenied))
					Expect(listed()).To(Equal([]string{"v1", ""}))
					Expect(head().Data).NotTo(BeEmpty())
				},
				Entry("a hold on the null version refuses the delete", "null"),
				Entry("a hold on the version current does not", "v1"),
			)

			for _, versions := range nullStarts {
				DescribeTable(fmt.Sprintf("a purge leaves nothing of the null version, over %q", versions),
					func(ctx SpecContext, how string) {
						start(ctx, versions...)
						switch how {
						case "ghost":
							if len(versions) == 1 {
								Skip("radosgw's delete leaves no ghost of a plain object")
							}
							ghost(ctx)
						case "stopped":
							dc := &dyingCluster{Cluster: c}
							dc.left.Store(1 << 40)
							dying := gateway(ctx, dc)
							// Its head is the last write to land.
							dc.left.Store(3)
							if slices.Equal(versions, []string{""}) {
								dc.left.Store(2) // a plain object's delete
							}
							_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})
							settle(dying)
							Expect(dc.died.Load()).To(BeTrue(), "%v", err)
							Expect(head()).To(Or(BeNil(), HaveField("Data", BeEmpty())))
							bury(dying)
							clk.Advance(5 * time.Minute)
						}
						Expect(op.PurgeObjects(ctx, s.Env(), heldAs(rec))).To(Succeed())
						settle(s)
						// A named version's own removal leaves it listed (plan task V37).
						Expect(listed()).To(Or(BeEmpty(), Equal([]string{"v1"})))
						Expect(head() == nil || len(head().Data) == 0).To(BeTrue())
						if how != "" {
							return // the dead gateway queued no tails to the GC
						}
						queued := chainOIDs(allGCEntries(c))
						for oid, o := range c.Objects(testDataPool, "") {
							if len(o.Data) > 0 {
								Expect(queued).To(ContainElement(oid))
							}
						}
					},
					Entry("as written", ""),
					Entry("after radosgw's delete", "ghost"),
					Entry("after a delete that stopped", "stopped"),
				)
			}
		})
	}
})
