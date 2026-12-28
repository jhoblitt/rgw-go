//go:build integration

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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsite"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// nullStarts are the instances a key is written at, in order, for each state a
// null version is removed from.
var nullStarts = [][]string{{""}, {"null"}, {"v1", ""}, {"v1", "null"}, {"", "v1"}, {"v1", "", "null"}, {"v1", "null", ""}}

// level writes the older of two heads again until RADOS counts one version for
// both, as it may for two objects of two placement groups. It reports false
// once it takes them for objects of one group, which never have one version.
func level(ctx context.Context, c *site, oids [2]string) bool {
	GinkgoHelper()
	p, err := c.Pool(ctx, testDataPool, "")
	Expect(err).NotTo(HaveOccurred())
	vers := [2]uint64{c.Object(testDataPool, "", oids[0]).Version, c.Object(testDataPool, "", oids[1]).Version}
	last := -1
	for passes := 0; vers[0] != vers[1]; {
		older := 0
		if vers[1] < vers[0] {
			older = 1
		}
		if older != last {
			if passes++; passes > 20 {
				return false
			}
		}
		last = older
		w := radosclient.NewWriteOp()
		w.SetXattr("level", []byte("1"))
		vers[older], err = p.Write(ctx, oids[older], w, radosclient.OpFlagNone)
		Expect(err).NotTo(HaveOccurred())
	}
	return true
}

// losesRaw has a reshard lose the n-th op of g that writes the index shard's
// omap raw: it has copied the shard and not switched to it yet, so nothing of
// the op stays but what the class wrote in it, all that the reshard log
// records.
func losesRaw(g *cephsite.Gateway, c *site, shard string, n int) *cephtap.Arm {
	raw := func(o cephtap.Op) bool {
		return cephtap.Has[*radosclient.OmapSetStep](o) || cephtap.Has[*radosclient.OmapRmKeysStep](o)
	}
	var was *cephstate.Object
	var hdr rgwcls.DirHeader
	return g.Tap.On(cephtap.Writes, c.At(rookIndexPool, "", shard), raw).Skip(n - 1).MayTakeNone().
		Before(func(context.Context, cephtap.Op) {
			was, hdr = c.Object(rookIndexPool, "", shard), c.Header(rookIndexPool, "", shard)
		}).
		After(func(_ context.Context, o cephtap.Op) {
			if o.Err != nil {
				return
			}
			c.Edit(rookIndexPool, "", shard, func(o *cephstate.Object) { o.Omap = was.Omap })
			c.PutHeader(rookIndexPool, "", shard, rgwcls.DirHeader{Ver: c.Header(rookIndexPool, "", shard).Ver, Stats: hdr.Stats})
			var calls []*radosclient.ExecStep
			for _, st := range o.Steps() {
				if x, ok := st.(*radosclient.ExecStep); ok {
					calls = append(calls, x)
				}
			}
			if len(calls) == 0 {
				return
			}
			c.Apply(rookIndexPool, "", shard, func(w *radosclient.WriteOp, _ denc.Release) {
				for _, x := range calls {
					w.Exec(x.Class, x.Method, x.In)
				}
			})
		}).Send()
}

var _ = Describe("the removal of the null version of a key with versions, on a bucket never versioned", cephtest.CheckCluster, func() {
	var (
		c     *site
		clk   *specClock
		s     *driver.Store
		rec   *op.BucketRecord
		rel   denc.Release
		shard string
		small *stored // the head of a plain PutObject of "radosgw's"
		puts  int     // of radosgw's
		peer  *kRadosgw
		ends  []func() // what ends the last site
	)
	kv := func() map[string]string {
		return map[string]string{"rgw_cache_enabled": "false", "rgw_max_chunk_size": "4096", "rgw_obj_stripe_size": "4096"}
	}
	// mortal is a gateway with a connection of its own, which it dies by, and
	// write tags and tail names of its own. gateway is its store.
	mortal := func(ctx context.Context) *cephsite.Gateway {
		GinkgoHelper()
		g := c.gateway(ctx, kv())
		driver.SetClock(g.Store.Store, clk.Now)
		return g
	}
	gateway := func(ctx context.Context) *driver.Store {
		GinkgoHelper()
		return mortal(ctx).Store.Store
	}
	// diesAfter has g die at the write that follows its next n: neither that
	// one nor any op after it reaches the cluster.
	diesAfter := func(g *cephsite.Gateway, n int) *cephtap.Arm {
		return g.Tap.On(cephtap.Writes).Skip(n).MayTakeNone().
			Before(func(context.Context, cephtap.Op) { Expect(g.Tap.Direct.Close()).To(Succeed()) }).Send()
	}
	// leave ends the site there is, with its gateways and their connections.
	leave := func() {
		GinkgoHelper()
		if len(ends) == 0 {
			return
		}
		for _, end := range ends {
			defer end() // the last first, each though another fails
		}
		ends, peer = nil, nil
		settle(s)
	}
	// open makes a new site, or wipes the one there is when it has a radosgw.
	open := func(ctx context.Context, r denc.Release) {
		GinkgoHelper()
		if peer != nil {
			settle(s)
			if peer.wipe() {
				rec, puts = kBucket(), 0
				clk.Advance(time.Since(clk.Now()))
				return
			}
		}
		leave()
		// The OSD stamps a pending op with its own time.
		rel, clk, puts = r, &specClock{t: time.Now().UTC()}, 0
		c = &site{cephsite.Empty(ctx, cephsite.Config{Release: &rel, Cleanup: func(end func()) { ends = append(ends, end) }})}
		seedRookZone(c, "ceph-objectstore", true)
		stagePut(c)
		var err error
		s, err = openOn(ctx, c, kv(), driver.Options{Release: &rel})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, clk.Now)
		rec = kBucket()
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
		// The write leaves nothing but the head radosgwPut takes.
		Expect(s.PutObject(ctx, rec, plainKey, strings.NewReader("radosgw's"), op.PutParams{Attrs: attrsWithACL(initiator), Size: 9})).Error().NotTo(HaveOccurred())
		settle(s)
		small = c.stored(testDataPool, "", olhHeadOID(plainKey))
		c.Remove(testDataPool, "", olhHeadOID(plainKey))
		c.Remove(rookIndexPool, "", shard)
		seedShardHeader(c, rookIndexPool, shard, rgwcls.DirHeader{Stats: map[uint8]rgwcls.CategoryStats{}})
	}
	// radosgw is the site's radosgw, one a site, which the first call starts.
	radosgw := func(ctx context.Context) *kRadosgw {
		GinkgoHelper()
		if peer == nil {
			peer = startKRadosgw(ctx, c, rec)
			ends = append(ends, peer.Kill)
		}
		return peer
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
		_, err := s.DeleteObject(ctx, rec, key(instance), op.DeleteParams{Again: permitted})
		settle(s)
		return err
	}
	// editHead changes k's head as stored.
	editHead := func(fn func(o *cephstate.Object)) {
		GinkgoHelper()
		c.Edit(testDataPool, "", olhHeadOID(plainKey), fn)
	}
	// queued is the objects queued to the GC, whose queue is one shard here.
	queued := func() []string { return chainOIDs(c.GCEntries(gcPoolName, gcNS, "gc.0")) }
	head := func() *cephstate.Object { return c.Object(testDataPool, "", olhHeadOID(plainKey)) }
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
		gone := queued()
		var b []byte
		for i := range stripes {
			oid := stripes[i].OID()
			Expect(gone).NotTo(ContainElement(oid), "its tail is queued to the GC")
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
	// radosgwPut is the steps of a radosgw's PutObject of k at instance, of
	// data with no tail, for the state it leaves when it stops between two. Its
	// head is the one rgw-go writes for that data, under a tag of the write's
	// own.
	radosgwPut := func(ctx context.Context, instance string) *rgwNullWriter {
		GinkgoHelper()
		puts++
		o := *small
		o.Xattrs = maps.Clone(small.Xattrs)
		for _, name := range []string{meta.AttrIDTag, meta.AttrTailTag} {
			o.Xattrs[name] = append([]byte(strconv.Itoa(puts)), o.Xattrs[name]...)
		}
		w := newRGWWriter(c, s, rec, rel, instance)
		w.tag = "radosgws-put"
		return &rgwNullWriter{rgwWriter: w, o: &o}
	}
	// expectServed checks that radosgw's write, acknowledged, is what both
	// gateways serve and list.
	expectServed := func(ctx context.Context) {
		GinkgoHelper()
		Expect(radosgw(ctx).get(ctx)).To(Equal(radosgwBody))
		Expect(data(ctx)).To(Equal(radosgwBody))
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10})
		Expect(err).NotTo(HaveOccurred())
		Expect(res.Entries).To(HaveLen(1))
		sum := md5.Sum([]byte(radosgwBody))
		Expect(res.Entries[0].ETag).To(Equal(hex.EncodeToString(sum[:])), "the write's own entry is the one listed")
	}
	// noRemovalLogged checks after every write of the index that k's OLH log
	// names no removal that takes the OLH head's data in whoever's replay.
	noRemovalLogged := func() {
		c.After(func(_ context.Context, o cephtap.Op) {
			if o.Err != nil {
				return
			}
			e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
			for _, log := range e.PendingLog {
				for _, en := range log {
					Expect(en.Op).NotTo(Equal(rgwcls.OLHOpUnlinkOLH))
					Expect(en.Op == rgwcls.OLHOpRemoveInstance && en.Key.Instance != "v1").To(BeFalse())
				}
			}
		}, cephtap.Writes, c.At(rookIndexPool, "", shard))
	}
	// ghost leaves k's null version as radosgw's delete does: the head
	// without its data, the version's entry gone and its list entry not.
	ghost := func(ctx context.Context) {
		GinkgoHelper()
		x := s.NewIndexOpForTest(rec, plainKey, "radosgws-delete")
		Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
		editHead(func(o *cephstate.Object) {
			o.Data = nil
			maps.DeleteFunc(o.Xattrs, func(name string, _ []byte) bool { return !strings.HasPrefix(name, meta.AttrOLHPrefix) })
		})
		x.CompleteDel(rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: head().Version}, clk.Now())
		settle(s)
	}

	for _, r := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+r.String(), cephtest.On(r), func() {
			BeforeEach(func(ctx SpecContext) { open(ctx, r) })
			AfterEach(func() { leave() })

			for _, versions := range nullStarts {
				v1 := slices.Contains(versions, "v1")
				It(fmt.Sprintf("logs no removal of the null version, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					if len(versions) == 1 && versions[0] == "" {
						editHead(func(o *cephstate.Object) { o.Xattrs[meta.AttrOLHVer] = []byte("1") })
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
				for _, sh := range shares(3) {
					DescribeTable(fmt.Sprintf("loses no write that follows a delete stopped at any of its writes, over %q, %s", versions, sh),
						func(ctx SpecContext, next string) {
							for n := sh.first; ; n += sh.of {
								By(fmt.Sprintf("stopping after %d writes", n))
								open(ctx, r)
								start(ctx, versions...)
								noRemovalLogged()
								dying := mortal(ctx)
								death := diesAfter(dying, n)
								_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
								settle(dying.Store.Store)
								if death.Hits() == 0 {
									Expect(err).NotTo(HaveOccurred())
									Expect(n).To(BeNumerically(">=", 4))
									expectDeleted(ctx, v1)
									return
								}
								expectOLHWhole()
								// The null version's data is served whole or not at all.
								Expect(radosgw(ctx).get(ctx)).NotTo(BeEmpty())
								if instance, ok := strings.CutPrefix(next, "radosgw "); ok {
									_, werr := radosgw(ctx).put(ctx, instance)
									if instance == "" {
										Expect(werr).NotTo(HaveOccurred())
									}
									if werr == nil {
										expectServed(ctx)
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
			}

			// The key has been linked past epoch 2, where the class starts the
			// OLH of a key it knows nothing of.
			for _, versions := range [][]string{{"null"}, {"null", "null"}, {"null", ""}, {"null", "null", "null", ""}, {"v1", ""}, {"v1", "null", ""}} {
				for _, instance := range []string{"", "null"} {
					for _, sh := range shares(3) {
						It(fmt.Sprintf("loses no write a radosgw makes at %q at any point of the delete, over %q, %s", instance, versions, sh), func(ctx SpecContext) {
							for n := int64(sh.first) + 1; ; n += int64(sh.of) {
								By(fmt.Sprintf("writing before write %d of the delete", n))
								open(ctx, r)
								start(ctx, versions...)
								theirs := radosgw(ctx)
								var seen atomic.Int64
								var wrote atomic.Bool
								var werr error
								write := func(*cephstate.Object) {
									if seen.Add(1) != n {
										return
									}
									wrote.Store(true)
									_, werr = theirs.put(ctx, instance)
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
								if werr == nil {
									expectServed(ctx)
								}
								clk.Advance(5 * time.Minute)
								Expect(del(ctx, "")).To(Succeed())
								expectDeleted(ctx, slices.Contains(versions, "v1"))
							}
						})
					}
				}
			}

			for _, versions := range [][]string{{"null"}, {"null", "null"}, {"null", ""}, {"null", "null", "null", ""}, {"v1", ""}, {"v1", "null", ""}} {
				for _, instance := range []string{"", "null"} {
					var held []TableEntry
					for _, step := range kNullPutSteps[:len(kNullPutSteps)-1] {
						for _, sh := range shares(2) {
							held = append(held, Entry(fmt.Sprintf("held before %s, %s", step, sh), step, sh))
						}
					}
					DescribeTable(fmt.Sprintf("loses no write a radosgw at %q has begun, stopped at any of its writes, over %q", instance, versions),
						func(ctx SpecContext, step kStep, sh share) {
							for n := sh.first; ; n += sh.of {
								By(fmt.Sprintf("stopping after %d writes", n))
								open(ctx, r)
								start(ctx, versions...)
								theirs := radosgw(ctx)
								w := theirs.begin(ctx, theirs.aPut(instance), step)
								dying := mortal(ctx)
								death := diesAfter(dying, n)
								_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
								settle(dying.Store.Store)
								_, werr := w.end(ctx)
								expectOLHWhole()
								// A delete that took the write's data came after it.
								if werr == nil && len(head().Data) > 0 {
									expectServed(ctx)
								}
								clk.Advance(5 * time.Minute)
								Expect(del(ctx, "")).To(Succeed(), "after %v", err)
								expectDeleted(ctx, slices.Contains(versions, "v1"))
								if death.Hits() == 0 {
									return
								}
							}
						},
						held,
					)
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
							g := mortal(ctx)
							lost := losesRaw(g, c, shard, n)
							_, derr := g.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
							settle(g.Store.Store)
							if lost.Hits() == 0 {
								Expect(derr).NotTo(HaveOccurred())
								Expect(n).To(BeNumerically(">=", 2), "a write was missed")
								return
							}
							expectOLHWhole()
							clk.Advance(5 * time.Minute)
							for range 2 {
								radosgw(ctx).mustPut(ctx)
								expectServed(ctx)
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
			lateUpdate := func() {
				GinkgoHelper()
				landUpdateOn(c, shard, lateRepair(0))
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
							landUpdateOn(c, shard, lateRepair(flags))
						} else {
							c.Apply(rookIndexPool, "", shard, func(w *radosclient.WriteOp, r denc.Release) {
								rgwcls.SuggestChanges(w, []rgwcls.Suggestion{{Op: repair, Entry: lateRepair(flags)}}, r)
							})
							Expect(c.Object(rookIndexPool, "", shard).Omap).NotTo(HaveKey("k"))
						}
						noRemovalLogged()
						Expect(del(ctx, "")).To(Succeed())
						expectDeleted(ctx, slices.Contains(versions, "v1"))
						expectMarked()
						radosgw(ctx).mustPut(ctx) // the key takes a null write as before
						expectServed(ctx)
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
					for n := 0; ; n++ {
						By(fmt.Sprintf("stopping after %d writes", n))
						open(ctx, r)
						start(ctx, versions...)
						lateUpdate()
						noRemovalLogged()
						dying := mortal(ctx)
						death := diesAfter(dying, n)
						_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
						settle(dying.Store.Store)
						if death.Hits() == 0 {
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
					lateUpdate()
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
					datePendingBack(c, shard, "k")
					Expect(del(ctx, "")).To(Succeed())
					expectDeleted(ctx, true)
					expectMarked()
				})
			}
			It("logs the removal of a late update of radosgw's in a zone that logs data", func(ctx SpecContext) {
				start(ctx, "v1") // with null data, the removal of that takes the entry
				lateUpdate()
				logDataOn(c)
				g := gateway(ctx)
				Expect(g.Zone().LogData).To(BeTrue())
				Expect(g.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
				settle(g)
				expectDeleted(ctx, true)
				sent := suggestionsTo(c, shard)
				Expect(sent[len(sent)-1]).To(And(HaveField("Op", rgwcls.SuggestRemove), HaveField("Log", true)))
			})

			// The PUT meets the key without its version marker, as the marker goes
			// back and with it there.
			for _, versions := range [][]string{{"null"}, {"v1", ""}, {"v1", "null", ""}} {
				v1 := slices.Contains(versions, "v1")
				// meet has a radosgw's PUT come as far as step before index write from
				// of a delete, and end once the delete wrote the index upTo times
				// more, or is over. It reports whether the delete made write from, and
				// whether it wrote as often after it.
				meet := func(ctx context.Context, step kStep, from, upTo int64) (met, ended bool) {
					By(fmt.Sprintf("the PUT meeting index write %d of the delete, and ending %d writes on", from, upTo))
					open(ctx, r)
					driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
					start(ctx, versions...)
					lateUpdate()
					noRemovalLogged()
					theirs := radosgw(ctx)
					var w *kBegun
					var werr error
					end := func() { _, werr = w.end(ctx) }
					var seen, since atomic.Int64
					c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
						if seen.Add(1) != from {
							return
						}
						met = true
						w = theirs.begin(ctx, theirs.aPut(""), step)
						c.AfterWrite(rookIndexPool, "", shard, func() {
							if since.Add(1) == upTo {
								ended = true
								end()
							}
						})
						c.MayNotRun(rookIndexPool, "", shard) // after the delete's last write there
					})
					err := del(ctx, "")
					c.BeforeWrite(rookIndexPool, "", shard, nil)
					c.AfterWrite(rookIndexPool, "", shard, nil)
					if !met {
						Expect(err).NotTo(HaveOccurred())
						return met, ended
					}
					if err != nil {
						Expect(err).To(Or(MatchError(op.ErrSlowDown), MatchError(op.ErrConcurrentModification)))
					}
					if !ended {
						end()
					}
					// A delete that took the write's data came after it.
					if werr == nil && len(head().Data) > 0 {
						// The PUT leaves the version it wrote over listed, and counted,
						// when it found the entry the late update left.
						Expect(theirs.get(ctx)).To(Equal(radosgwBody))
						Expect(data(ctx)).To(Equal(radosgwBody))
						Expect(listed()).To(ContainElement(""))
						en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
						Expect(ok).To(BeTrue(), "the write's entry is gone")
						Expect(en.Meta.ETag).To(Equal(md5hex(radosgwBody)))
						Expect(en.Exists).To(BeTrue())
					}
					clk.Advance(5 * time.Minute)
					Expect(del(ctx, "")).To(Succeed())
					if v1 {
						Expect(listed()).To(Equal([]string{"v1"}))
						Expect(data(ctx)).To(Equal(string(body("old v1"))))
					} else {
						Expect(listed()).To(BeEmpty())
						Expect(data(ctx)).To(BeEmpty())
					}
					expectMarked()
					return met, ended
				}
				var at []TableEntry
				for _, step := range kNullPutSteps {
					for _, sh := range shares(5) {
						at = append(at, Entry(fmt.Sprintf("held before %s, %s", step, sh), step, sh))
					}
				}
				DescribeTable(fmt.Sprintf("loses no acknowledged write that meets a delete over a late update of radosgw's, over %q", versions),
					func(ctx SpecContext, step kStep, sh share) {
						for from := int64(sh.first) + 1; ; from += int64(sh.of) {
							for _, upTo := range []int64{1, 2, 4, 100} {
								met, ended := meet(ctx, step, from, upTo)
								if !met {
									Expect(from).To(BeNumerically(">", 2))
									return
								}
								if !ended || step == kStepAnswer {
									break // the later cases are this one
								}
							}
						}
					},
					at,
				)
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
				radosgw(ctx).mustPut(ctx)
				expectServed(ctx)
			})

			It("lists a write that found no head, once a radosgw cleared it, over a late update of radosgw's", func(ctx SpecContext) {
				for n := int64(1); ; n++ {
					By(fmt.Sprintf("the write going on after index write %d of the delete since the clear", n))
					open(ctx, r)
					start(ctx, "null", "null")
					lateUpdate()
					theirs := radosgw(ctx)
					var w *kBegun
					var writes atomic.Int64
					clears(ctx, func() {
						w = theirs.begin(ctx, theirs.aPut(""), kStepPrepare)
						c.AfterWrite(rookIndexPool, "", shard, func() {
							if writes.Add(1) == n {
								w.mustEnd(ctx)
							}
						})
					})
					Expect(del(ctx, "")).To(Succeed())
					if writes.Load() < n {
						Expect(n).To(BeNumerically(">", 2))
						return
					}
					expectServed(ctx)
				}
			})

			It("lists a write that prepared its entry behind the version marker since a radosgw cleared the head", func(ctx SpecContext) {
				start(ctx, "null", "null")
				theirs := radosgw(ctx)
				var w *kBegun
				clears(ctx, func() { w = theirs.begin(ctx, theirs.aPut(""), kStepCreate) })
				Expect(del(ctx, "")).To(Succeed())
				omap := c.Object(rookIndexPool, "", shard).Omap
				Expect(slices.Collect(maps.Keys(omap))).To(Equal([]string{"k"}), "the write's pending entry, at the plain key")
				w.mustEnd(ctx)
				expectServed(ctx)
				Expect(slices.Collect(maps.Keys(c.Object(rookIndexPool, "", shard).Omap))).To(Equal([]string{"k"}))
			})

			It("keeps the head of an OLH linked and emptied since the delete read the index", func(ctx SpecContext) {
				start(ctx, "")
				editHead(func(o *cephstate.Object) { o.Xattrs[meta.AttrOLHVer] = []byte("1") })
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
				theirs, wrote := radosgw(ctx), false
				c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), func(*cephstate.Object) {
					c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), nil)
					theirs.mustPut(ctx)
					wrote = true
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(wrote).To(BeTrue())
				expectServed(ctx)
				expectOLHWhole()
			})

			// A radosgw's cancel leaves the entry of a write at no version, where the
			// class takes any completion for newer.
			for _, versions := range [][]string{{"null"}, {"v1", ""}, {"v1", "null", ""}} {
				It(fmt.Sprintf("keeps the entry of a write that lands once the data is gone and a radosgw cancels on, over %q", versions), func(ctx SpecContext) {
					for _, step := range kNullPutSteps {
						By("reading the entries before " + string(step))
						open(ctx, r)
						start(ctx, versions...)
						theirs := radosgw(ctx)
						var w *kBegun
						other := s.NewIndexOpForTest(rec, plainKey, "another-delete")
						var entries, landed atomic.Bool
						c.BeforeRead(rookIndexPool, "", shard, func() {
							if len(head().Data) > 0 || !entries.CompareAndSwap(false, true) {
								return
							}
							Expect(other.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
							w = theirs.begin(ctx, theirs.aPut(""), step)
							c.BeforeRead(testDataPool, "", olhHeadOID(plainKey), func() {
								if !landed.CompareAndSwap(false, true) {
									return
								}
								w.mustEnd(ctx)
								Expect(other.CancelAsRadosgwForTest(ctx)).To(Succeed())
							})
						})
						Expect(del(ctx, "")).To(Succeed())
						c.BeforeRead(rookIndexPool, "", shard, nil)
						c.BeforeRead(testDataPool, "", olhHeadOID(plainKey), nil)
						Expect(landed.Load()).To(BeTrue())
						expectServed(ctx)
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
					for read := int64(1); ; read++ {
						By(fmt.Sprintf("the link landing before read %d of the index after the data is gone", read))
						open(ctx, r)
						start(ctx, versions...)
						theirs := radosgw(ctx)
						first := theirs.begin(ctx, theirs.aPut(""), kStepComplete)
						var reads atomic.Int64
						var second bool
						c.BeforeRead(rookIndexPool, "", shard, func() {
							if len(head().Data) > 0 || reads.Add(1) != read {
								return
							}
							_, err := first.end(ctx)
							GinkgoWriter.Println("the PUT whose data the delete took:", err)
							c.AfterWrite(rookIndexPool, "", shard, func() {
								c.AfterWrite(rookIndexPool, "", shard, nil)
								theirs.mustPut(ctx)
								second = true
							})
							c.MayNotRun(rookIndexPool, "", shard) // after the delete's last write there
						})
						Expect(del(ctx, "")).To(Succeed())
						c.BeforeRead(rookIndexPool, "", shard, nil)
						c.AfterWrite(rookIndexPool, "", shard, nil)
						if reads.Load() < read {
							Expect(read).To(BeNumerically(">", 2), "the delete reads the index again once the data is gone")
							return
						}
						if len(head().Data) > 0 {
							Expect(second).To(BeTrue())
							expectServed(ctx)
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
				for _, sh := range shares(8) {
					It(fmt.Sprintf("keeps the marker another delete made, which its own cancel would drop, over %q, %s", versions, sh), func(ctx SpecContext) {
						mine := sh.cases()
						for read := range int64(4) { // 0 is before its prepare
							for _, left := range []int{2, 5, 6, 7, 20} {
								for _, step := range []kStep{kStepPrepare, kStepComplete, kStepAnswer} {
									if !mine() {
										continue
									}
									By(fmt.Sprintf("another delete stopping after %d writes at read %d of the index, and a PUT before %s", left, read, step))
									open(ctx, r)
									start(ctx, versions...)
									driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
									theirs, dying := radosgw(ctx), mortal(ctx)
									death := diesAfter(dying, left)
									var w *kBegun
									var reads atomic.Int64
									rival := func() {
										_, rerr := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
										settle(dying.Store.Store)
										GinkgoWriter.Println("the other delete:", rerr, "stopped:", death.Hits() > 0)
										c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), func(*cephstate.Object) {
											if w == nil {
												w = theirs.begin(ctx, theirs.aPut(""), step)
											}
										})
									}
									c.BeforeRead(rookIndexPool, "", shard, func() {
										if reads.Add(1) == read {
											rival()
										}
									})
									if read == 0 {
										c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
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
									if w == nil {
										w = theirs.begin(ctx, theirs.aPut(""), kStepAnswer)
									}
									_, werr := w.end(ctx)
									if len(head().Data) > 0 {
										Expect(werr).NotTo(HaveOccurred(), "the PUT is refused with its data on the head")
										expectServed(ctx)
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
			}

			// Only rgw-go cancels such a write, whose write at null compares the
			// head's tag, which radosgw's does not. A cancel at -1:0, as radosgw
			// sends them, takes the marker's entry with it, and rgw-go's leaves it.
			raceCanceled := func(ctx context.Context, cancel func(ctx context.Context, other *driver.Store, refused *driver.IndexOp)) (nullKey string) {
				GinkgoHelper()
				start(ctx, "v1", "null")
				theirs, other := radosgw(ctx), gateway(ctx)
				nullKey = rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
				refused := other.NewIndexOpForTest(rec, meta.ObjKey{Name: "k", Instance: meta.NullInstance}, "another-put")
				var raced atomic.Bool
				var w *kBegun
				c.AfterWrite(rookIndexPool, "", shard, func() {
					if !slices.Contains(listed(), "null (marker)") || !raced.CompareAndSwap(false, true) {
						return
					}
					Expect(refused.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
					w = theirs.begin(ctx, theirs.aPut(""), kStepComplete)
					cancel(ctx, other, refused)
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(w).NotTo(BeNil())
				return nullKey
			}
			It("ends by a DELETE the refusals that a cancel at null leaves behind a marker", func(ctx SpecContext) {
				nullKey := raceCanceled(ctx, func(ctx context.Context, _ *driver.Store, refused *driver.IndexOp) {
					Expect(refused.CancelAsRadosgwForTest(ctx)).To(Succeed())
				})
				Expect(c.Object(rookIndexPool, "", shard).Omap).NotTo(HaveKey(nullKey), "the marker's entry")
				Expect(putAs(ctx, s, "", "new")).To(MatchError(op.ErrNoSuchKey))
				Expect(putAs(ctx, s, "v2", "new")).To(MatchError(op.ErrNoSuchKey))
				Expect(del(ctx, "")).To(Succeed())
				Expect(putAs(ctx, s, "", "new")).To(Succeed())
				Expect(data(ctx)).To(Equal(string(body("new"))))
				Expect(putAs(ctx, s, "v2", "newer")).To(Succeed())
			})

			It("refuses no write behind a marker for a canceled write at null", func(ctx SpecContext) {
				nullKey := raceCanceled(ctx, func(_ context.Context, other *driver.Store, refused *driver.IndexOp) {
					refused.Cancel()
					settle(other)
				})
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(nullKey), "the marker's entry")
				Expect(putAs(ctx, s, "", "new")).To(Succeed())
				Expect(data(ctx)).To(Equal(string(body("new"))))
				Expect(putAs(ctx, s, "v2", "newer")).To(Succeed())
			})

			It("keeps the marker's entry a write at null prepares, over a PUT not yet linked, just before the unlink", func(ctx SpecContext) {
				start(ctx, "v1", "null")
				theirs := radosgw(ctx)
				var first, second *kBegun
				c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
					if !slices.Contains(listed(), "null (marker)") || second != nil {
						return
					}
					first = theirs.begin(ctx, theirs.aPut(""), kStepComplete)
					second = theirs.begin(ctx, theirs.aPut("null"), kStepCreate)
				})
				Expect(del(ctx, "")).To(Succeed())
				Expect(second).NotTo(BeNil())
				nullKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
				Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(nullKey), "the entry the write prepared on")
				second.mustEnd(ctx)
				expectServed(ctx)
				first.mustEnd(ctx)
				expectServed(ctx)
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
				c.BeforeWrite(rookIndexPool, "", shard, func(o *cephstate.Object) {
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
				func(ctx SpecContext, meanwhile func(ctx context.Context, o *cephstate.Object, nullKey string)) {
					start(ctx, "v1", "")
					first := radosgwPut(ctx, "null")
					for _, step := range first.Steps()[:4] {
						step(ctx)
					}
					nullKey := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: meta.NullInstance}, false)
					Expect(c.Object(rookIndexPool, "", shard).Omap).To(HaveKey(nullKey))
					theirs := radosgw(ctx)
					var landed, met atomic.Bool
					c.BeforeRead(rookIndexPool, "", shard, func() {
						if len(head().Data) > 0 || !landed.CompareAndSwap(false, true) {
							return
						}
						theirs.mustPut(ctx)
						c.BeforeWrite(rookIndexPool, "", shard, func(o *cephstate.Object) {
							en := rgwcls.DecodeDirEntry(denc.NewDecoder(o.Omap[nullKey]))
							if len(en.PendingMap) > 0 && met.CompareAndSwap(false, true) {
								meanwhile(ctx, o, nullKey)
							}
						})
					})
					Expect(del(ctx, "")).To(Succeed())
					Expect(met.Load()).To(BeTrue())
					expectServed(ctx)
					if b := c.Object(rookIndexPool, "", shard).Omap[nullKey]; b != nil {
						Expect(rgwcls.DecodeDirEntry(denc.NewDecoder(b)).PendingMap).To(BeEmpty(), "no removal stays pending")
					}
					Expect(putAs(ctx, s, "null", "new")).To(Succeed(), "a link meets no pending removal")
				},
				Entry("again once its entries changed", func(_ context.Context, o *cephstate.Object, _ string) {
					olh := rgwcls.DecodeOLHEntry(denc.NewDecoder(o.Omap[rgwcls.OLHDataKey("k")]))
					olh.Epoch++
					o.Omap[rgwcls.OLHDataKey("k")] = encodeAt(olh, rel)
				}),
				Entry("with success when another writer dropped the pending removal", func(_ context.Context, o *cephstate.Object, nullKey string) {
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
					if o := head(); o != nil {
						Expect(meta.DecodeOLHInfo(denc.NewDecoder(o.Xattrs[meta.AttrOLHInfo])).Target.Key.Instance).
							NotTo(Equal(meta.NullInstance), "a replay leaves out a link of \"null\" over it at no newer epoch")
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
					radosgw(ctx).mustPut(ctx)
					Expect(radosgw(ctx).get(ctx)).To(Equal(radosgwBody))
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
						theirs := radosgw(ctx)
						var writes atomic.Int64
						c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
							if len(head().Data) > 0 || writes.Add(1) != n {
								return
							}
							theirs.mustPut(ctx)
						})
						Expect(del(ctx, "")).To(Succeed())
						c.BeforeWrite(rookIndexPool, "", shard, nil)
						if writes.Load() < n {
							Expect(n).To(BeNumerically(">", 1))
							break
						}
						_, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
						Expect(ok).To(BeTrue(), "the entry of the PUT's version")
						Expect(data(ctx)).To(Equal(radosgwBody))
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
			// atIndex takes the key's index shard's ops once the head's data is
			// gone.
			atIndex := func() []cephtap.Match {
				return []cephtap.Match{c.At(rookIndexPool, "", shard), func(cephtap.Op) bool { return len(head().Data) == 0 }}
			}
			// moves has another write change the key's version marker before each
			// write of the index once the head's data is gone.
			moves := func() (stop func()) {
				var n atomic.Uint64
				return c.Before(func(context.Context, cephtap.Op) {
					en, ok := c.Entry(rookIndexPool, "", shard, "k")
					Expect(ok).To(BeTrue())
					en.IndexVer = 1000 + n.Add(1)
					c.PutEntry(rookIndexPool, "", shard, "k", en)
				}, append(atIndex(), cephtap.Writes)...)
			}
			// refuses has every write of the index fail once the head's data is
			// gone, the first of them alone if once is set.
			refuses := func(once bool) (stop func()) {
				p := c.On(append(atIndex(), cephtap.Writes)...)
				if !once {
					p = p.Every()
				}
				return p.Refuse(cephtap.EIO).Disarm
			}
			// A delete's completion leaves the null data's entry no version below the
			// one it has while a write is pending on it: an older one would land.
			entryOfNull := func() rgwcls.DirEntry {
				GinkgoHelper()
				en, ok := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
				Expect(ok).To(BeTrue())
				return en
			}
			lateAt := func(ctx context.Context, x *driver.IndexOp, ver rgwcls.EntryVer) {
				GinkgoHelper()
				Expect(x.CompleteSync(ctx, ver, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, ETag: "late"})).To(Succeed())
				en, _ := c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k"})
				Expect(en.Exists).To(BeFalse(), "an entry of data that is gone")
			}
			It("lets no older write in over the removal of another that it finishes", func(ctx SpecContext) {
				start(ctx, "v1", "")
				had := entryOfNull().Ver
				late := s.NewIndexOpForTest(rec, plainKey, "late")
				Expect(late.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				stop := refuses(false)
				Expect(del(ctx, "")).To(HaveOccurred())
				stop()
				Expect(head().Data).To(BeEmpty())
				Expect(entryOfNull().Exists).To(BeTrue())
				Expect(del(ctx, "")).To(Succeed())
				en := entryOfNull()
				Expect([]any{en.Exists, en.Ver}).To(Equal([]any{false, rgwcls.EntryVer{Pool: had.Pool, Epoch: had.Epoch + 1}}))
				lateAt(ctx, late, had)
			})
			It("lets no older write in over a newer removal that completed first", func(ctx SpecContext) {
				start(ctx, "v1", "")
				late, newer := s.NewIndexOpForTest(rec, plainKey, "late"), gateway(ctx)
				Expect(late.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				var last rgwcls.EntryVer
				c.AfterWrite(testDataPool, "", olhHeadOID(plainKey), func() {
					if len(head().Data) > 0 || last.Epoch > 0 {
						return
					}
					last = rgwcls.EntryVer{Pool: c.PoolID(testDataPool), Epoch: head().Version + 100}
					x := newer.NewIndexOpForTest(rec, plainKey, "newer")
					Expect(x.Prepare(ctx, rgwcls.OpDel)).To(Succeed())
					Expect(x.CompleteDelSyncForTest(ctx, last)).To(Succeed())
				})
				Expect(del(ctx, "")).To(Succeed())
				en := entryOfNull()
				Expect([]any{en.Exists, en.Ver}).To(Equal([]any{false, last}))
				lateAt(ctx, late, rgwcls.EntryVer{Pool: last.Pool, Epoch: last.Epoch - 1})
			})

			for _, versions := range [][]string{{"null"}, {"v1", ""}, {"v1", "null", ""}} {
				DescribeTable(fmt.Sprintf("cancels its own removal when it gives up with the data gone, over %q", versions),
					func(ctx SpecContext, meet func() (stop func()), want error) {
						start(ctx, versions...)
						Expect(s.NewIndexOpForTest(rec, meta.ObjKey{Name: "k", Instance: versions[len(versions)-1]}, "another-delete").Prepare(ctx, rgwcls.OpDel)).To(Succeed())
						stop := meet()
						Expect(del(ctx, "")).To(MatchError(want))
						stop()
						Expect(head().Data).To(BeEmpty())
						Expect(ownRemovals()).To(Equal([]string{"another-delete"}))
						Expect(del(ctx, "")).To(Succeed())
					},
					Entry("under other writes", moves, op.ErrSlowDown),
					Entry("on a failure of the index", func() func() { return refuses(true) }, op.ErrUnknown),
				)

				It(fmt.Sprintf("lets the next write of the null version through after it gives up, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					stop := moves()
					Expect(del(ctx, "")).To(MatchError(op.ErrSlowDown))
					stop()
					Expect(ownRemovals()).To(BeEmpty())
					Expect(putAs(ctx, s, "", "new")).To(Succeed())
					Expect(data(ctx)).To(Equal(string(body("new"))))
					Expect(del(ctx, "")).To(Succeed())
					Expect(data(ctx)).NotTo(Equal(string(body("new"))))
				})

				It(fmt.Sprintf("leaves its removal to the first delete past the tag timeout when its cancel fails too, over %q", versions), func(ctx SpecContext) {
					start(ctx, versions...)
					stop := refuses(false)
					Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
					stop()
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
				c.BeforeWrite(testDataPool, "", olhHeadOID(plainKey), func(*cephstate.Object) {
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
				_, err := s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: "v1"}, op.DeleteParams{Again: permitted})
				Expect(err).NotTo(HaveOccurred())
				settle(s)
				Expect(listed()).To(ConsistOf("", "v1"), "a named version's own removal leaves it listed (plan task V37)")
				noRemovalLogged()
				var gone atomic.Bool
				c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
					if len(head().Data) > 0 || !gone.CompareAndSwap(false, true) {
						return
					}
					// The completion marks the version, and the unlink follows.
					c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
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
					// The write runs whole after the nth write of the index.
					for n := 1; ; n++ {
						By(fmt.Sprintf("writing at index write %d", n))
						open(ctx, r)
						start(ctx, versions...)
						var perr error
						raced := c.On(cephtap.Writes, c.At(rookIndexPool, "", shard)).Skip(n - 1).MayTakeNone().
							After(func(context.Context, cephtap.Op) { perr = putAs(ctx, s, instance, "new") }).Send()
						_, derr := s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
						settle(s)
						if raced.Hits() == 0 {
							Expect(derr).NotTo(HaveOccurred())
							Expect(n).To(BeNumerically(">=", 5), "the index writes raced")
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
				rival := gateway(ctx)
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
					_, err := s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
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
					rival := gateway(ctx)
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
				stop := refuses(true)
				Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
				stop()
				Expect(head().Data).To(BeEmpty())
				// This delete finishes that one, and prepares its removal at no
				// version. A third ends the key before it goes on.
				rival := gateway(ctx)
				var raced atomic.Bool
				c.AfterWrite(rookIndexPool, "", shard, func() {
					defer GinkgoRecover()
					if raced.Swap(true) {
						return
					}
					Expect(plain().PendingMap).To(HaveLen(1))
					Expect(rival.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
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
				stop := refuses(false)
				Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
				stop()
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
					stop := refuses(false)
					Expect(del(ctx, "")).To(MatchError(op.ErrUnknown))
					stop()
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
				rival := gateway(ctx)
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
				rival := gateway(ctx)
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
					rival := gateway(ctx)
					finished := false
					c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
						if len(head().Data) > 0 || marked && !slices.Contains(listed(), instance+" (marker)") {
							return
						}
						c.BeforeWrite(rookIndexPool, "", shard, nil)
						Expect(rival.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})).Error().NotTo(HaveOccurred())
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
				dying := mortal(ctx)
				dying.Tap.On(cephtap.Writes, c.At(rookIndexPool, "", shard), cephtap.Calls("bucket_unlink_instance")).
					After(func(context.Context, cephtap.Op) {
						e, _ := c.OLHEntry(rookIndexPool, "", shard, "k")
						Expect(e.PendingLog).NotTo(BeEmpty())
						Expect(dying.Tap.Direct.Close()).To(Succeed())
					}).Send()
				Expect(dying.UnlinkObjInstanceForTest(ctx, rec, key("v1"), driver.OLHUnlink{})).NotTo(Succeed())
				settle(dying.Store.Store)
				Expect(listed()).To(Equal([]string{""}))
				Expect(c.Object(testDataPool, "", instanceHeadOID(key("v1")))).NotTo(BeNil())
				clk.Advance(5 * time.Minute)

				Expect(del(ctx, "")).To(Succeed())
				expectDeleted(ctx, false)
				Expect(c.Object(testDataPool, "", instanceHeadOID(key("v1")))).To(BeNil())
			})

			It("keeps the OLH and the entry of a write that prepares it just before the key's entries go", func(ctx SpecContext) {
				start(ctx, "null")
				c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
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
				c.BeforeWrite(rookIndexPool, "", shard, func(*cephstate.Object) {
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
					editHead(func(o *cephstate.Object) { delete(o.Xattrs, attr) })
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
					oid := olhHeadOID(plainKey)
					if held == "v1" {
						oid = instanceHeadOID(key("v1"))
					}
					for tries := 1; ; tries++ {
						start(ctx, "", "v1")
						c.Edit(testDataPool, "", oid, func(o *cephstate.Object) {
							o.Xattrs[meta.AttrObjectLegalHold] = objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})
						})
						// The two heads' RADOS versions, of two objects, may be equal.
						if level(ctx, c, [2]string{olhHeadOID(plainKey), instanceHeadOID(key("v1"))}) {
							break
						}
						Expect(tries).To(BeNumerically("<", 10))
						open(ctx, r)
					}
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
				var ghosts []TableEntry
				if len(versions) > 1 { // radosgw's delete leaves no ghost of a plain object
					ghosts = append(ghosts, Entry("after radosgw's delete", "ghost"))
				}
				DescribeTable(fmt.Sprintf("a purge leaves nothing of the null version, over %q", versions),
					func(ctx SpecContext, how string) {
						start(ctx, versions...)
						switch how {
						case "ghost":
							ghost(ctx)
						case "stopped":
							dying := mortal(ctx)
							// Its head is the last write to land.
							writes := 3
							if slices.Equal(versions, []string{""}) {
								writes = 2 // a plain object's delete
							}
							death := diesAfter(dying, writes)
							_, err := dying.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Again: permitted})
							settle(dying.Store.Store)
							Expect(death.Hits()).To(Equal(1), "%v", err)
							Expect(head()).To(Or(BeNil(), HaveField("Data", BeEmpty())))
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
						gone := queued()
						for oid, o := range c.Objects(testDataPool, "") {
							if len(o.Data) > 0 {
								Expect(gone).To(ContainElement(oid))
							}
						}
					},
					ghosts,
					Entry("as written", ""),
					Entry("after a delete that stopped", "stopped"),
				)
			}
		})
	}
})
