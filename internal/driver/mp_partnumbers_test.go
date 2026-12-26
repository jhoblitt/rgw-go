//go:build integration

package driver_test

import (
	"bytes"
	"cmp"
	"context"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/s3"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// partWorld is alice's bucket "plain" over the PUT fixture, reached through
// the store and through the S3 handler. Every random string the store draws
// is another, so that each upload of a part has a prefix of its own.
type partWorld struct {
	c     *site
	s     *driver.Store
	clock *specClock
	rec   *op.BucketRecord
	env   *op.Env
	h     http.Handler
}

func newPartWorld(ctx context.Context, rel denc.Release, kv map[string]string) *partWorld {
	GinkgoHelper()
	return newPartWorldOver(ctx, newPutSite(ctx), rel, kv)
}

// newPartWorldOver is newPartWorld over c.
func newPartWorldOver(ctx context.Context, c *site, rel denc.Release, kv map[string]string) *partWorld {
	GinkgoHelper()
	w := &partWorld{c: c, clock: &specClock{t: time.Now().UTC()}}
	// The class stamps an op as it prepares it, by the OSD's clock. Once the spec
	// has put the gateways' clock on, the world gives the op their time, so that
	// it is as old as the spec says.
	w.c.After(func(_ context.Context, o cephtap.Op) {
		if time.Until(w.clock.Now()) < time.Minute {
			return
		}
		for _, st := range o.Steps() {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_prepare_op" && o.Err == nil {
				tag := rgwcls.DecodePrepareOp(denc.NewDecoder(x.In)).Tag
				w.editPending(o.OID, func(p *rgwcls.PendingEntry, _ time.Duration) bool {
					if p.Tag != tag {
						return false
					}
					p.Info.Timestamp = w.clock.Now()
					return true
				})
			}
		}
	}, cephtap.Writes, cephtap.Calls("bucket_prepare_op"))
	// The class judges an op's age as it takes a listing's suggestion.
	w.c.Before(func(_ context.Context, o cephtap.Op) { w.agePending(o.OID) }, cephtap.Writes, cephtap.Calls("dir_suggest_changes"))
	w.s = openPutStore(ctx, w.c, rel, kv, w.clock.Now())
	driver.SetClock(w.s, w.clock.Now)
	DeferCleanup(func() {
		settle(w.s)
		settleSuggestions(w.s)
	})
	var n atomic.Int64
	w.s.SetRandForTest(func(size int) string { return fmt.Sprintf("R%0*d", size-1, n.Add(1)) })
	rec, err := w.s.CreateBucket(ctx, op.CreateBucketParams{
		Name: "plain", Owner: initiator, Zonegroup: "zg-ceph-objectstore",
		Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator), Exclusive: true,
		Quota: meta.Quota{MaxSize: -1, MaxObjects: -1, Enabled: true},
	})
	Expect(err).NotTo(HaveOccurred())
	w.rec = rec
	env := &op.Env{
		Zone: w.s, Users: w.s, Accounts: w.s, Buckets: w.s, Objects: w.s, Multipart: w.s, Stats: w.s, Usage: w.s, Metadata: w.s,
		Authz: op.OwnerOnly{}, Metrics: op.NopMetrics{}, Now: w.clock.Now, HostID: "4155-z-zg", Conf: conf(kv),
	}
	auth := s3.AuthenticatorFunc(func(context.Context, *http.Request, op.PayloadForms) (*op.AuthResult, error) {
		return &op.AuthResult{Identity: op.Identity{
			User: &meta.UserInfo{UserID: meta.UserID{ID: "alice"}, DisplayName: "Alice", OpMask: op.OpTypeAll}, Owner: initiator, OpMask: op.OpTypeAll,
		}}, nil
	})
	w.env = env
	w.h = s3.NewHandler(env, auth, s3.Config{TransIDSuffix: "-4155-z", ServerHeader: "Ceph Object Gateway"})
	return w
}

// send serves one request; hdr alternates header names and values.
func (w *partWorld) send(ctx context.Context, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	var b io.Reader
	if body != "" {
		b = strings.NewReader(body)
	}
	req := httptest.NewRequestWithContext(ctx, method, target, b)
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	w.h.ServeHTTP(rec, req)
	return rec
}

func (w *partWorld) create(ctx context.Context) *op.Upload {
	GinkgoHelper()
	up, err := w.s.CreateUpload(ctx, w.rec, meta.ObjKey{Name: "k"}, op.UploadParams{
		Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
	})
	Expect(err).NotTo(HaveOccurred())
	return up
}

// put stores part n through the store, which takes any number, as a radosgw
// stores it.
func (w *partWorld) put(ctx context.Context, up *op.Upload, n, size int) string {
	GinkgoHelper()
	res, err := w.s.PutPart(ctx, up, n, bytes.NewReader(bytes.Repeat([]byte("p"), size)), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(size)})
	Expect(err).NotTo(HaveOccurred())
	return res.ETag
}

// bucketState is what a bucket holds: its data pool's objects, its index's
// keys and the stats its index headers count.
type bucketState struct {
	data, index []string
	stats       map[uint8]rgwcls.CategoryStats
}

func (w *partWorld) state() bucketState {
	settle(w.s)
	st := bucketState{data: slices.Sorted(maps.Keys(w.c.Objects(testDataPool, ""))), stats: map[uint8]rgwcls.CategoryStats{}}
	for oid, o := range w.c.Objects(rookIndexPool, "") {
		st.index = append(st.index, slices.Collect(maps.Keys(o.Omap))...)
		for cat, n := range w.c.Header(rookIndexPool, "", oid).Stats {
			sum := st.stats[cat]
			sum.NumEntries += n.NumEntries
			sum.TotalSize += n.TotalSize
			sum.TotalSizeRounded += n.TotalSizeRounded
			sum.ActualSize += n.ActualSize
			if sum != (rgwcls.CategoryStats{}) {
				st.stats[cat] = sum
			}
		}
	}
	slices.Sort(st.index)
	return st
}

// collect runs the garbage collector over every chain queued.
func (w *partWorld) collect(ctx context.Context) {
	GinkgoHelper()
	settle(w.s)
	Expect(w.s.GCWorkerForTest().Process(ctx, false)).To(Succeed())
}

// later lets d pass, once what reads the clock in the background, the index
// completions, the listings' suggestions and the quota cache's refreshes, is
// done.
func (w *partWorld) later(d time.Duration) {
	GinkgoHelper()
	settle(w.s)
	settleSuggestions(w.s)
	driver.WaitQuotaRefreshesForTest(w.s)
	w.passes(d)
}

const uploadLock = "lock.RGWCompleteMultipart"

// passes moves the gateways' clock on by d, and with it the lock of every
// upload, whose end the OSD judges by its own clock: it has d less to run.
func (w *partWorld) passes(d time.Duration) {
	GinkgoHelper()
	w.clock.Advance(d)
	if d == 0 {
		return
	}
	for oid, o := range w.c.Objects(extraPoolName, "") {
		b, ok := o.Xattrs[uploadLock]
		if !ok || len(lock.DecodeInfo(denc.NewDecoder(b)).Lockers) == 0 {
			continue
		}
		info := lock.DecodeInfo(denc.NewDecoder(b))
		for id, li := range info.Lockers {
			li.Expiration = li.Expiration.Add(-d)
			info.Lockers[id] = li
		}
		// No Edit: a gateway may end the upload, or give the lock back, meanwhile.
		at := w.c.Place(extraPoolName, "")
		p, err := w.c.Direct.Pool(context.Background(), at.Name, at.NS)
		Expect(err).NotTo(HaveOccurred())
		term := radosclient.NewWriteOp()
		term.CmpXattr(uploadLock, radosclient.CmpEQ, b)
		term.SetXattr(uploadLock, encode(info))
		_, err = p.Write(context.Background(), oid, term, radosclient.OpFlagNone)
		Expect(err).To(Or(BeNil(), MatchError(radosclient.ErrNotFound), MatchError(radosclient.ErrCanceled)))
	}
}

// agePending puts each op pending in the index shard oid that is past the
// shard's tag timeout for the gateways past it for the class. It rewrites the
// op's entry, which time alone does not, and rgw-go compares an entry with what
// it read of it: so it runs when the class is about to look at an op's age.
func (w *partWorld) agePending(oid string) {
	GinkgoHelper()
	w.editPending(oid, func(p *rgwcls.PendingEntry, timeout time.Duration) bool {
		if w.clock.Now().Sub(p.Info.Timestamp) <= timeout || time.Since(p.Info.Timestamp) > timeout {
			return false
		}
		p.Info.Timestamp = time.Now().Add(-timeout - time.Minute)
		return true
	})
}

// editPending changes the ops pending in the index shard oid that edit takes,
// telling it the shard's tag timeout. It is an Edit, as PutEntry would undo what
// a gateway writes to the entry meanwhile.
func (w *partWorld) editPending(oid string, edit func(p *rgwcls.PendingEntry, timeout time.Duration) bool) {
	GinkgoHelper()
	if len(w.c.PendingEntries(rookIndexPool, "", oid)) == 0 {
		return
	}
	timeout := time.Duration(cmp.Or(w.c.Header(rookIndexPool, "", oid).TagTimeout, 120)) * time.Second //nolint:gosec // the specs' are minutes
	change := func(o *cephstate.Object) (changed bool) {
		for k, v := range o.Omap {
			if strings.HasPrefix(k, "\x80") && !strings.HasPrefix(k, rgwcls.SpecialIndexStart) {
				continue // an OLH entry, or the index log's
			}
			en := rgwcls.DecodeDirEntry(denc.NewDecoder(v))
			hit := false
			for i := range en.PendingMap {
				hit = edit(&en.PendingMap[i], timeout) || hit
			}
			if hit {
				o.Omap[k] = encodeAt(en, w.c.Release())
			}
			changed = changed || hit
		}
		return changed
	}
	if o := w.c.Object(rookIndexPool, "", oid); o != nil && change(o.Clone()) {
		w.c.Edit(rookIndexPool, "", oid, func(o *cephstate.Object) { change(o) })
	}
}

func (w *partWorld) complete(ctx context.Context, up *op.Upload, parts ...op.CompletePart) error {
	_, err := w.s.Complete(ctx, up, parts)
	settle(w.s)
	return err
}

// dying runs fn, a completion of up, with its meta object's removal failing,
// as a gateway that stops after the head write leaves it.
func (w *partWorld) dying(up *op.Upload, fn func()) {
	GinkgoHelper()
	c, oid, head := w.c, metaOID(w.rec, "k", up.ID), w.rec.Info.Bucket.Marker+"_k"
	armed := false
	c.BeforeWrite(extraPoolName, "", oid, func(*cephstate.Object) {
		if !armed && c.Object(testDataPool, "", head) != nil {
			armed = true
			c.FailNextWrite(extraPoolName, "", oid, syscall.EIO)
		}
	})
	fn()
	c.BeforeWrite(extraPoolName, "", oid, nil)
	Expect(c.Object(extraPoolName, "", oid)).NotTo(BeNil(), "the failed removal left the meta object")
}

// stopped runs fn with its k-th write to the upload, its key's head, the index
// or the garbage collector, and every later one, failing, as a gateway that
// stops there leaves RADOS, and returns how many of them fn tried, k at most.
// fn must succeed when none failed. Two hours then pass, so that its lock and
// the refcounts' grace lapse.
func (w *partWorld) stopped(up *op.Upload, k int, fn func() error) int {
	GinkgoHelper()
	meta, head := w.c.At(extraPoolName, "", metaOID(w.rec, "k", up.ID)), w.c.At(testDataPool, "", w.rec.Info.Bucket.Marker+"_k")
	index, queue := cephtap.In(w.c.Place(rookIndexPool, "")), cephtap.In(w.c.Place(gcPoolName, gcNS))
	failed := w.c.On(cephtap.Writes, func(o cephtap.Op) bool { return meta(o) || head(o) || index(o) || queue(o) }).
		Skip(k - 1).Every().MayTakeNone().Refuse(cephtap.EIO)
	err := fn()
	settle(w.s)
	failed.Disarm()
	tried := min(k-1+failed.Hits(), k)
	if tried < k {
		Expect(err).NotTo(HaveOccurred())
	}
	w.later(2 * time.Hour)
	return tried
}

// own is another store over the world's site, on a connection of its own, with
// the options kv. The spec picks what it sends from the Tap.
func (w *partWorld) own(ctx context.Context, kv map[string]string) (*driver.Store, *cephtap.Tap) {
	GinkgoHelper()
	g := w.c.gateway(ctx, kv)
	s := g.Store.Store
	driver.SetClock(s, w.clock.Now)
	DeferCleanup(func() { settle(s); driver.WaitQuotaRefreshesForTest(s) })
	return s, g.Tap
}

// size is the length of the body a GET of key answers, and -1 for none.
func (w *partWorld) size(ctx context.Context, key string) int {
	rec := w.send(ctx, http.MethodGet, "/plain/"+key, "")
	if rec.Code != http.StatusOK {
		return -1
	}
	return rec.Body.Len()
}

// legacy is an upload without a v2 id whose part 1 a radosgw registered under
// both "part.01", first, of 5 MiB, and "part.1", second, one byte shorter.
// between runs while "part.01" stands alone.
func (w *partWorld) legacy(ctx context.Context, between func(up *op.Upload, first op.CompletePart)) (up *op.Upload, first, second op.CompletePart) {
	GinkgoHelper()
	donor := w.create(ctx)
	oid := metaOID(w.rec, "k", donor.ID)
	first = op.CompletePart{Number: 1, ETag: w.put(ctx, donor, 1, 5<<20)}
	settle(w.s)
	old := w.c.Object(extraPoolName, "", oid).Omap["part.00000001"]
	second = op.CompletePart{Number: 1, ETag: w.put(ctx, donor, 1, 5<<20-1)}
	settle(w.s)
	// Two keys of one number name no past prefix of each other's.
	info := storedPart(w.c, oid, "part.00000001")
	info.PastPrefixes = nil
	w.c.Edit(extraPoolName, "", oid, func(o *cephstate.Object) { delete(o.Omap, "part.00000001") })
	Expect(w.s.Abort(ctx, donor)).To(Succeed(), "the donor upload, now without parts")

	up = &op.Upload{ID: "legacyid", Bucket: w.rec, Key: meta.ObjKey{Name: "k"}}
	seedMeta(ctx, w.c, w.rec, "k", up.ID, meta.PlacementRule{Name: "default-placement"}, attrsWithACL(initiator), nil)
	w.c.Edit(extraPoolName, "", metaOID(w.rec, "k", up.ID), func(o *cephstate.Object) { o.Omap["part.01"] = old })
	if between != nil {
		between(up, first)
	}
	w.c.Edit(extraPoolName, "", metaOID(w.rec, "k", up.ID), func(o *cephstate.Object) { o.Omap["part.1"] = encodeAt(info, w.c.Release()) })
	return up, first, second
}

// dropRecord makes up's meta object one a floor radosgw's completion left,
// which has no completion record.
func (w *partWorld) dropRecord(up *op.Upload) {
	GinkgoHelper()
	w.dropAttrs(metaOID(w.rec, "k", up.ID), "user.rgw.mp_completion_tag", "user.rgw.mp_completion_instance")
}

// dropAttrs takes the attrs names off the meta object oid, those it has.
func (w *partWorld) dropAttrs(oid string, names ...string) {
	GinkgoHelper()
	has := w.c.Object(extraPoolName, "", oid).Xattrs
	if slices.ContainsFunc(names, func(name string) bool { _, ok := has[name]; return ok }) {
		w.c.Edit(extraPoolName, "", oid, func(o *cephstate.Object) {
			maps.DeleteFunc(o.Xattrs, func(name string, _ []byte) bool { return slices.Contains(names, name) })
		})
	}
}

var _ = Describe("a part's number", cephtest.CheckCluster, func() {
	const limit = 10000

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %v", rel), cephtest.On(rel), func() {
			var w *partWorld
			BeforeEach(func(ctx SpecContext) { w = newPartWorld(ctx, rel, nil) })

			target := func(up *op.Upload, n string) string { return "/plain/k?uploadId=" + up.ID + "&partNumber=" + n }

			DescribeTable("is refused with InvalidArgument and nothing stored when it is not from 1 to the limit",
				func(ctx SpecContext, n string) {
					Expect(w.send(ctx, http.MethodPut, "/plain/src", "hello").Code).To(Equal(http.StatusOK))
					up := w.create(ctx)
					before := w.state()
					for name, rec := range map[string]*httptest.ResponseRecorder{
						"UploadPart":     w.send(ctx, http.MethodPut, target(up, n), "hello"),
						"UploadPartCopy": w.send(ctx, http.MethodPut, target(up, n), "", "Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"),
					} {
						Expect(rec.Code).To(Equal(http.StatusBadRequest), "%s: %s", name, rec.Body)
						Expect(rec.Body.String()).To(ContainSubstring("<Code>InvalidArgument</Code>"), name)
					}
					Expect(w.state()).To(Equal(before))
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Omap).To(BeEmpty(), "nothing is registered")
				},
				Entry("0", "0"),
				Entry("-1", "-1"),
				Entry("0 with a sign", "-0"),
				Entry("0 with a plus sign", "%2B0"),
				Entry("0 padded", "0000"),
				Entry("a padded negative number", "-01"),
				Entry("int's smallest", strconv.Itoa(math.MinInt32)),
				Entry("the limit plus one", strconv.Itoa(limit+1)),
				Entry("the limit plus one, padded", "00010001"),
				Entry("int's largest", strconv.Itoa(math.MaxInt32)),
				Entry("2^32, whose low 32 bits are 0", "4294967296"),
				Entry("2^32 + 1, whose low 32 bits are 1", "4294967297"),
				Entry("2^64 + 1", "18446744073709551617"),
				Entry("a hexadecimal number", "0x1"),
				Entry("none, the value ending at a NUL", "%001"),
			)
			DescribeTable("names the part whatever its spelling, from 1 to the limit",
				func(ctx SpecContext, spelled string, n int) {
					Expect(w.send(ctx, http.MethodPut, "/plain/src", "hello").Code).To(Equal(http.StatusOK))
					up := w.create(ctx)
					for _, hdr := range [][]string{nil, {"Content-Length", "0", "X-Amz-Copy-Source", "/plain/src"}} {
						body := "hello"
						if hdr != nil {
							body = ""
						}
						rec := w.send(ctx, http.MethodPut, target(up, spelled), body, hdr...)
						Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
					}
					settle(w.s)
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Omap).To(HaveLen(1))
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID)).Omap).To(HaveKey(fmt.Sprintf("part.%08d", n)))
				},
				Entry("1", "1", 1),
				Entry("the limit", strconv.Itoa(limit), limit),
				Entry("white space, a sign and padding", "%20%2B007", 7),
			)
			It("is bounded by rgw_multipart_part_upload_limit as configured", func(ctx SpecContext) {
				w = newPartWorld(ctx, rel, map[string]string{"rgw_multipart_part_upload_limit": "3"})
				up := w.create(ctx)
				Expect(w.send(ctx, http.MethodPut, target(up, "3"), "hello").Code).To(Equal(http.StatusOK))
				Expect(w.send(ctx, http.MethodPut, target(up, "4"), "hello").Code).To(Equal(http.StatusBadRequest))
			})
			It("is InvalidPart below 1 on a GET and a HEAD, of a multipart object and of another", func(ctx SpecContext) {
				Expect(w.send(ctx, http.MethodPut, "/plain/src", "hello").Code).To(Equal(http.StatusOK))
				up := w.create(ctx)
				Expect(w.complete(ctx, up, op.CompletePart{Number: 1, ETag: w.put(ctx, up, 1, 10)})).To(Succeed())
				for _, key := range []string{"src", "k"} {
					for _, n := range []string{"0", "-1", "-0", strconv.Itoa(math.MinInt32), "4294967297"} {
						for _, method := range []string{http.MethodGet, http.MethodHead} {
							Expect(w.send(ctx, method, "/plain/"+key+"?partNumber="+n, "").Code).To(Equal(http.StatusBadRequest), "%s %s %s", method, key, n)
						}
					}
				}
			})

			Describe("below 1, on a part a radosgw stored", func() {
				var (
					empty bucketState
					up    *op.Upload
					one   op.CompletePart
				)
				// The upload holds part 1, sent twice, beside parts a radosgw
				// stores: of one stripe, of two and of none, 0 and -1 sent twice.
				BeforeEach(func(ctx SpecContext) {
					empty = w.state()
					up = w.create(ctx)
					w.put(ctx, up, 1, 5<<20)
					one = op.CompletePart{Number: 1, ETag: w.put(ctx, up, 1, 5<<20)}
					for range 2 {
						w.put(ctx, up, 0, 5<<20)
						w.put(ctx, up, -1, 5<<20)
					}
					w.put(ctx, up, -2, 0)
					w.put(ctx, up, math.MinInt32, 1)
					settle(w.s)
				})
				// objectWhole checks that k reads whole after a collection, and
				// that the bucket holds nothing but it.
				objectWhole := func(ctx context.Context) {
					GinkgoHelper()
					w.collect(ctx)
					rec := w.send(ctx, http.MethodGet, "/plain/k", "")
					Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
					Expect(rec.Body.Len()).To(Equal(5 << 20))
					st := w.state()
					Expect(st.data).To(HaveLen(3), "the head and part 1's two stripes")
					Expect(st.index).To(Equal([]string{"k"}))
					Expect(st.stats).To(HaveLen(1))
					Expect(st.stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(1))
					Expect(st.stats[rgwcls.CategoryMain].TotalSize).To(BeEquivalentTo(5 << 20))
					Expect(w.c.Object(extraPoolName, "", metaOID(w.rec, "k", up.ID))).To(BeNil())
				}
				// bucketGoes deletes k, if it stands, and then the bucket.
				bucketGoes := func(ctx context.Context) {
					GinkgoHelper()
					Expect(w.send(ctx, http.MethodDelete, "/plain/k", "").Code).To(Equal(http.StatusNoContent))
					w.collect(ctx)
					Expect(w.state()).To(Equal(empty))
					rec := w.send(ctx, http.MethodDelete, "/plain", "")
					Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
				}

				It("is stored under the keys and names a radosgw gives it", func() {
					oid, marker := metaOID(w.rec, "k", up.ID), w.rec.Info.Bucket.Marker
					Expect(slices.Collect(maps.Keys(w.c.Object(extraPoolName, "", oid).Omap))).To(ConsistOf(
						"part.00000001", "part.00000000", "part.-0000001", "part.-0000002", "part.-2147483648"))
					Expect(w.state().data).To(ContainElements(
						marker+"__shadow_k."+up.ID+"0", marker+"__shadow_k."+up.ID+"1",
						marker+"__multipart_k."+up.ID+".-1", marker+"__shadow_k."+up.ID+".-1_1",
						marker+"__multipart_k."+up.ID+".-2", marker+"__multipart_k."+up.ID+".-2147483648"),
						"part 0's stripes are <prefix><stripe>, its head among them (get_implicit_location)")
					Expect(w.state().index).To(ContainElements("_shadow_k."+up.ID+"0", "_multipart_k."+up.ID+".-1"))
				})
				It("is retired by an abort", func(ctx SpecContext) {
					Expect(w.send(ctx, http.MethodDelete, "/plain/k?uploadId="+up.ID, "").Code).To(Equal(http.StatusNoContent))
					w.collect(ctx)
					Expect(w.state()).To(Equal(empty))
					bucketGoes(ctx)
				})
				It("is retired by a completion, which never assembles it", func(ctx SpecContext) {
					Expect(w.complete(ctx, up, one)).To(Succeed())
					objectWhole(ctx)
					bucketGoes(ctx)
				})
				It("is retired by the bucket's delete", func(ctx SpecContext) {
					rec := w.send(ctx, http.MethodDelete, "/plain", "")
					Expect(rec.Code).To(Equal(http.StatusNoContent), rec.Body.String())
					w.collect(ctx)
					Expect(w.state().data).To(BeEmpty())
				})
				DescribeTable("is InvalidPart in a completion, which leaves the upload whole",
					func(ctx SpecContext, numbers ...int) {
						before := w.state()
						parts := []op.CompletePart{one}
						for _, n := range numbers {
							parts = append(parts, op.CompletePart{Number: n, ETag: one.ETag})
						}
						Expect(w.complete(ctx, up, parts...)).To(MatchError(op.ErrInvalidPart))
						w.collect(ctx)
						Expect(w.state()).To(Equal(before))
						Expect(w.complete(ctx, up, one)).To(Succeed(), "naming part 1 alone")
						objectWhole(ctx)
					},
					Entry("part 0", 0),
					Entry("part -1", -1),
					Entry("every part", 0, -1, -2, math.MinInt32),
				)
				It("is InvalidPart in a completion that names it alone", func(ctx SpecContext) {
					before := w.state()
					Expect(w.complete(ctx, up, op.CompletePart{Number: 0, ETag: one.ETag})).To(MatchError(op.ErrInvalidPart))
					Expect(w.state()).To(Equal(before))
				})
				It("is not listed by ListParts, as on radosgw", func(ctx SpecContext) {
					res, err := w.s.ListParts(ctx, up, 0, 1000)
					Expect(err).NotTo(HaveOccurred())
					Expect(partNumbers(res.Parts)).To(Equal([]int{1}))
				})
				It("is retired by the retry of a completion that stopped before it removed the upload, with the object kept", func(ctx SpecContext) {
					w.dying(up, func() { Expect(w.complete(ctx, up, one)).To(Succeed()) })
					By("storing parts that only the retry can retire")
					w.put(ctx, up, 0, 5<<20)
					w.put(ctx, up, -9, 5<<20)
					w.collect(ctx)
					Expect(w.complete(ctx, up, one)).To(Succeed())
					objectWhole(ctx)
					bucketGoes(ctx)
				})
				It("is retired by the retry of a radosgw's completion, which queued none of it", func(ctx SpecContext) {
					w.dying(up, func() { Expect(w.complete(ctx, up, one)).To(Succeed()) })
					w.dropRecord(up)
					Expect(w.complete(ctx, up, one)).To(Succeed())
					objectWhole(ctx)
					bucketGoes(ctx)
				})
				It("is retired by the abort of an upload a completion that stopped had completed, with the object kept", func(ctx SpecContext) {
					w.dying(up, func() { Expect(w.complete(ctx, up, one)).To(Succeed()) })
					By("storing parts that only the abort can retire")
					w.put(ctx, up, 0, 5<<20)
					w.put(ctx, up, -9, 5<<20)
					Expect(w.s.Abort(ctx, up)).To(Succeed())
					objectWhole(ctx)
					bucketGoes(ctx)
				})
				It("is kept with the upload while a version names the upload's parts and no record says so", func(ctx SpecContext) {
					w.dying(up, func() { Expect(w.complete(ctx, up, one)).To(Succeed()) })
					w.dropRecord(up)
					w.collect(ctx)
					before := w.state()
					Expect(w.s.Abort(ctx, up)).To(MatchError(op.ErrNoSuchUpload))
					w.collect(ctx)
					Expect(w.state()).To(Equal(before))
				})
				It("is retired by an abort that follows one that stopped before its removal", func(ctx SpecContext) {
					oid, writes := metaOID(w.rec, "k", up.ID), 0
					w.c.BeforeWrite(extraPoolName, "", oid, func(*cephstate.Object) {
						if writes++; writes == 2 {
							w.c.FailNextWrite(extraPoolName, "", oid, syscall.EIO)
						}
					})
					before := w.state()
					Expect(w.s.Abort(ctx, up)).NotTo(Succeed())
					w.collect(ctx)
					Expect(w.state()).To(Equal(before))
					Expect(w.s.Abort(ctx, up)).To(Succeed())
					w.collect(ctx)
					Expect(w.state()).To(Equal(empty))
				})
				It("is retired when it lands while a completion removes the upload", func(ctx SpecContext) {
					oid, head, raced := metaOID(w.rec, "k", up.ID), w.rec.Info.Bucket.Marker+"_k", false
					w.c.BeforeWrite(extraPoolName, "", oid, func(*cephstate.Object) {
						if !raced && w.c.Object(testDataPool, "", head) != nil {
							raced = true
							w.put(ctx, up, 0, 5<<20)
							w.put(ctx, up, -7, 5<<20)
						}
					})
					Expect(w.complete(ctx, up, one)).To(Succeed())
					Expect(raced).To(BeTrue())
					objectWhole(ctx)
					bucketGoes(ctx)
				})
				It("is retired in any count, whatever pages of the omap hold it", func(ctx SpecContext) {
					sideBySide(1100, func(n int) { w.put(ctx, up, -100-n, 0) })
					Expect(w.complete(ctx, up, one)).To(Succeed())
					objectWhole(ctx)
					bucketGoes(ctx)
				})
				It("is retired beside parts whose numbers have a gap, which the unsorted listing reads", func(ctx SpecContext) {
					three := op.CompletePart{Number: 3, ETag: w.put(ctx, up, 3, 1)}
					Expect(w.complete(ctx, up, one, three)).To(Succeed())
					w.collect(ctx)
					Expect(w.send(ctx, http.MethodGet, "/plain/k", "").Body.Len()).To(Equal(5<<20 + 1))
					Expect(w.state().data).To(HaveLen(4))
					bucketGoes(ctx)
				})
			})

			It("retires a part below 1 that shares its prefix with the parts of the object a retry keeps", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				one := op.CompletePart{Number: 1, ETag: w.put(ctx, up, 1, 5<<20)}
				w.dying(up, func() { Expect(w.complete(ctx, up, one)).To(Succeed()) })
				w.put(ctx, up, 0, 5<<20)
				w.put(ctx, up, -1, 5<<20)
				settle(w.s)
				oid := metaOID(w.rec, "k", up.ID)
				for _, key := range []string{"part.00000000", "part.-0000001"} {
					Expect(storedPart(w.c, oid, key).Manifest.Prefix).To(Equal(storedPart(w.c, oid, "part.00000001").Manifest.Prefix))
				}
				Expect(w.complete(ctx, up, one)).To(Succeed())
				w.collect(ctx)
				Expect(w.send(ctx, http.MethodGet, "/plain/k", "").Body.Len()).To(Equal(5 << 20))
				Expect(w.state().data).To(HaveLen(3), "the head and part 1's two stripes")
				Expect(w.send(ctx, http.MethodDelete, "/plain/k", "").Code).To(Equal(http.StatusNoContent))
				w.collect(ctx)
				Expect(w.state()).To(Equal(empty))
			})
			Describe("spelled twice by a radosgw, on an upload without a v2 id", func() {
				It("names the later key's part to a completion, and both are retired", func(ctx SpecContext) {
					empty := w.state()
					up, first, second := w.legacy(ctx, nil)
					Expect(w.complete(ctx, up, first)).To(MatchError(op.ErrInvalidPart), "part.01 sorts before part.1")
					Expect(w.complete(ctx, up, second)).To(Succeed())
					w.collect(ctx)
					Expect(w.size(ctx, "k")).To(Equal(5<<20 - 1))
					Expect(w.state().data).To(HaveLen(3), "the head and the two stripes of the part the listing keeps")
					Expect(w.send(ctx, http.MethodDelete, "/plain/k", "").Code).To(Equal(http.StatusNoContent))
					w.collect(ctx)
					Expect(w.state()).To(Equal(empty))
				})
				// The object names the part the listing leaves out.
				stop := func(ctx context.Context, record bool) func(*op.Upload, op.CompletePart) {
					return func(up *op.Upload, first op.CompletePart) {
						w.dying(up, func() { Expect(w.complete(ctx, up, first)).To(Succeed()) })
						if !record {
							w.dropRecord(up)
						}
					}
				}
				It("keeps the object completed from the earlier key when the upload is aborted", func(ctx SpecContext) {
					up, _, _ := w.legacy(ctx, stop(ctx, false))
					Expect(w.s.Abort(ctx, up)).To(MatchError(op.ErrNoSuchUpload))
					w.collect(ctx)
					Expect(w.size(ctx, "k")).To(Equal(5 << 20))
				})
				It("keeps the object completed from the earlier key when the upload is completed again", func(ctx SpecContext) {
					up, _, second := w.legacy(ctx, stop(ctx, false))
					Expect(w.complete(ctx, up, second)).NotTo(Succeed())
					w.collect(ctx)
					Expect(w.size(ctx, "k")).To(Equal(5 << 20))
				})
				It("keeps the object a recorded completion made from the earlier key when the upload is aborted, and retires the other", func(ctx SpecContext) {
					empty := w.state()
					up, _, _ := w.legacy(ctx, stop(ctx, true))
					Expect(w.s.Abort(ctx, up)).To(Succeed())
					w.collect(ctx)
					Expect(w.size(ctx, "k")).To(Equal(5 << 20))
					Expect(w.state().data).To(HaveLen(3), "the head and the two stripes of part.01")
					Expect(w.send(ctx, http.MethodDelete, "/plain/k", "").Code).To(Equal(http.StatusNoContent))
					w.collect(ctx)
					Expect(w.state()).To(Equal(empty))
				})
			})

			Describe("an upload its completion stopped in", func() {
				const size = 5<<20 + 100
				// Part 1 is sent twice and part 2 once, so the object names the
				// upload's own prefix for part 2, and part 1's first upload is
				// under it too.
				seed := func(ctx context.Context) (*op.Upload, []op.CompletePart) {
					up := w.create(ctx)
					w.put(ctx, up, 1, 5<<20)
					parts := []op.CompletePart{{Number: 1, ETag: w.put(ctx, up, 1, 5<<20)}, {Number: 2, ETag: w.put(ctx, up, 2, 100)}}
					for range 2 {
						w.put(ctx, up, 0, 5<<20)
						w.put(ctx, up, -1, 5<<20)
					}
					settle(w.s)
					return up, parts
				}
				copied := func(ctx context.Context) bool {
					rec := w.send(ctx, http.MethodPut, "/plain/copy", "", "Content-Length", "0", "X-Amz-Copy-Source", "/plain/k")
					return rec.Code == http.StatusOK
				}
				for _, turn := range turns(3) {
					It("is aborted, at whatever write it stopped, with the object and a copy of it whole and the bucket deletable after them"+turn.name, func(ctx SpecContext) {
						stood := 0
						for k := turn.first; ; k += turn.step {
							w = newPartWorld(ctx, rel, nil)
							up, parts := seed(ctx)
							mOID := metaOID(w.rec, "k", up.ID)
							if w.stopped(up, k, func() error { return w.complete(ctx, up, parts...) }) < k {
								break
							}
							if w.c.Object(extraPoolName, "", mOID) == nil {
								// No upload is left to abort. A stop before the
								// removal's index op keeps the parts' entries, as
								// radosgw's does.
								continue
							}
							stands := w.size(ctx, "k") == size
							Expect(copied(ctx)).To(Equal(stands), "write %d", k)
							Expect(w.s.Abort(ctx, up)).To(Succeed(), "write %d", k)
							w.collect(ctx)
							if stands {
								stood++
								Expect(w.size(ctx, "k")).To(Equal(size), "write %d", k)
								Expect(w.send(ctx, http.MethodDelete, "/plain/k", "").Code).To(Equal(http.StatusNoContent))
								w.collect(ctx)
								Expect(w.size(ctx, "copy")).To(Equal(size), "write %d", k)
								Expect(w.send(ctx, http.MethodDelete, "/plain/copy", "").Code).To(Equal(http.StatusNoContent))
								w.collect(ctx)
							}
							rec := w.send(ctx, http.MethodDelete, "/plain", "")
							Expect(rec.Code).To(Equal(http.StatusNoContent), "write %d: index %q", k, w.state().index)
							w.collect(ctx)
							Expect(w.state().data).To(BeEmpty(), "write %d", k)
						}
						Expect(stood).NotTo(BeZero(), "stops past the head write")
					})
				}
				for _, turn := range turns(3) {
					It("is aborted again after an abort that stopped at whatever write, with the object whole"+turn.name, func(ctx SpecContext) {
						for k := turn.first; ; k += turn.step {
							w = newPartWorld(ctx, rel, nil)
							up, parts := seed(ctx)
							w.dying(up, func() { Expect(w.complete(ctx, up, parts...)).To(Succeed()) })
							w.put(ctx, up, 0, 5<<20)
							writes := w.stopped(up, k, func() error { return w.s.Abort(ctx, up) })
							w.collect(ctx)
							Expect(w.size(ctx, "k")).To(Equal(size), "write %d", k)
							if err := w.s.Abort(ctx, up); err != nil {
								Expect(err).To(MatchError(op.ErrNoSuchUpload), "write %d", k)
							}
							w.collect(ctx)
							Expect(w.size(ctx, "k")).To(Equal(size), "write %d", k)
							if writes < k {
								break
							}
						}
					})
				}
				It("is not aborted once the lock's term is nearly spent", func(ctx SpecContext) {
					up, parts := seed(ctx)
					w.dying(up, func() { Expect(w.complete(ctx, up, parts...)).To(Succeed()) })
					w.collect(ctx)
					before, spent := w.state(), false
					w.c.BeforeRead(testDataPool, "", w.rec.Info.Bucket.Marker+"_k", func() {
						if !spent {
							spent = true
							w.later(9*time.Minute + 30*time.Second)
						}
					})
					Expect(w.s.Abort(ctx, up)).To(MatchError(op.ErrServiceUnavailable))
					w.collect(ctx)
					Expect(spent).To(BeTrue())
					Expect(w.state()).To(Equal(before))
				})
			})

			// An abort, or the completion's replay, of an upload a radosgw,
			// which knows no completion record, completed again.
			Describe("an upload completed twice", func() {
				const first, second = 5 << 20, 5<<20 - 1
				var (
					up   *op.Upload
					mOID string
					// one is what the recorded version is made of, two what
					// the later one is.
					one, two []op.CompletePart
					// made is the instance radosgw gave each version that a
					// spec names.
					made map[string]string
				)
				start := func(ctx context.Context, flags uint32) {
					w.rec.Info.Flags |= flags
					Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
					up, made = w.create(ctx), map[string]string{}
					mOID = metaOID(w.rec, "k", up.ID)
					one = []op.CompletePart{{Number: 1, ETag: w.put(ctx, up, 1, first)}}
				}
				// more sends part 2 twice, so that the later version names a
				// prefix the recorded one does not.
				more := func(ctx context.Context) {
					w.put(ctx, up, 2, 100)
					two = append(slices.Clone(one), op.CompletePart{Number: 2, ETag: w.put(ctx, up, 2, second)})
					settle(w.s)
				}
				// instead sends part 1 again. The completion that takes it
				// frees the part 1 it replaces, as cleanup_part_history does,
				// the recorded version's data with it: only the later version
				// is left to keep.
				instead := func(ctx context.Context) {
					two = []op.CompletePart{{Number: 1, ETag: w.put(ctx, up, 1, second)}}
					settle(w.s)
				}
				// completeAs completes the upload as the version instance, and
				// stops at the meta object's removal, its lock lapsing.
				completeAs := func(ctx context.Context, instance string, parts []op.CompletePart) {
					GinkgoHelper()
					u, writes := *up, 0
					u.Key.Instance = instance
					w.c.BeforeWrite(extraPoolName, "", mOID, func(*cephstate.Object) {
						if writes++; writes == 3 { // the lock, the record, the removal
							w.c.FailNextWrite(extraPoolName, "", mOID, syscall.EIO)
						}
					})
					Expect(w.complete(ctx, &u, parts...)).To(Succeed())
					w.c.BeforeWrite(extraPoolName, "", mOID, nil)
					Expect(w.c.Object(extraPoolName, "", mOID)).NotTo(BeNil(), "the failed removal left the meta object")
					w.later(time.Hour)
				}
				// radosgwCompletes has a radosgw complete the upload again,
				// as the version that the spec names instance, and die before
				// it removes the meta object.
				radosgwCompletes := func(ctx context.Context, instance string) {
					GinkgoHelper()
					made[instance] = w.radosgw(ctx).completesAndDies(ctx, up, two...)
					w.later(time.Hour)
				}
				// whole expects the version instance to have size bytes and
				// every object its manifest names, once the GC has run.
				whole := func(ctx context.Context, instance string, size uint64) {
					GinkgoHelper()
					w.later(3 * time.Hour)
					w.collect(ctx)
					st, err := w.s.StatObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: cmp.Or(made[instance], instance)})
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Size).To(Equal(size))
					stripes, err := st.Manifest.Stripes()
					Expect(err).NotTo(HaveOccurred())
					for i := range stripes {
						Expect(w.c.Object(testDataPool, "", stripes[i].OID())).NotTo(BeNil(), "%s of %q", stripes[i].OID(), instance)
					}
				}
				// putOver puts another version of the key, which becomes its
				// current one.
				putOver := func(ctx context.Context, instance string) {
					GinkgoHelper()
					_, err := w.s.PutObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: instance}, strings.NewReader("x"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 1})
					Expect(err).NotTo(HaveOccurred())
				}
				for _, ender := range []struct {
					name string
					end  func(context.Context) error
				}{
					{"abort", func(ctx context.Context) error { return w.s.Abort(ctx, up) }},
					{"replay", func(ctx context.Context) error { return w.complete(ctx, up, one...) }},
				} {
					name, end := ender.name, ender.end
					It("keeps both versions in its "+name+", and frees the part neither names", func(ctx SpecContext) {
						DeferCleanup(driver.SetVersionInstancesPageForTest, driver.SetVersionInstancesPageForTest(1))
						start(ctx, meta.BucketVersioned)
						completeAs(ctx, "v1", one)
						more(ctx)
						radosgwCompletes(ctx, "v2")
						w.collect(ctx)
						before := w.state().data
						w.put(ctx, up, 1, second)
						w.later(0)
						counted, size := driver.CachedBucketStatsForTest(w.s, w.rec), len(w.c.Object(extraPoolName, "", mOID).Data)
						Expect(end(ctx)).To(Succeed())
						Expect(w.c.Object(extraPoolName, "", mOID)).To(BeNil())
						settle(w.s)
						now := driver.CachedBucketStatsForTest(w.s, w.rec)
						Expect(size).NotTo(BeZero())
						Expect(counted.Size-now.Size).To(BeEquivalentTo(size), "the meta object's own size")
						whole(ctx, "v1", first)
						whole(ctx, "v2", first+second)
						Expect(w.state().data).To(Equal(before))
					})
					It("keeps the later version in its "+name+" when it replaced the recorded one's part", func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						completeAs(ctx, "v1", one)
						instead(ctx)
						radosgwCompletes(ctx, "v2")
						Expect(end(ctx)).To(Succeed())
						whole(ctx, "v2", second)
					})
					for _, state := range []string{"current", "noncurrent"} {
						It("changes nothing in its "+name+" when a "+state+" version cannot be read", func(ctx SpecContext) {
							start(ctx, meta.BucketVersioned)
							completeAs(ctx, "v1", one)
							more(ctx)
							radosgwCompletes(ctx, "v2")
							if state == "noncurrent" {
								putOver(ctx, "v3")
							}
							w.collect(ctx)
							before := w.state()
							w.c.FailNextRead(testDataPool, "", w.rec.Info.Bucket.Marker+"__:"+made["v2"]+"_k", syscall.EIO)
							Expect(end(ctx)).NotTo(Succeed())
							Expect(w.state().data).To(Equal(before.data))
							Expect(w.c.Object(extraPoolName, "", mOID)).NotTo(BeNil())
							Expect(end(ctx)).To(Succeed())
							whole(ctx, "v2", first+second)
						})
					}
					for _, unlinked := range []struct {
						where string
						page  uint32
					}{{"", 1000}, {" past the first page of instance entries", 1}} {
						It("keeps in its "+name+" a version not linked yet"+unlinked.where, func(ctx SpecContext) {
							DeferCleanup(driver.SetVersionInstancesPageForTest, driver.SetVersionInstancesPageForTest(unlinked.page))
							start(ctx, meta.BucketVersioned)
							completeAs(ctx, "v1", one)
							more(ctx)
							made["v2"] = w.radosgw(ctx).diesUnlinked(ctx, up, two...)
							w.later(time.Hour)
							Eventually(func(g Gomega) {
								en, ok := w.c.InstanceEntry(rookIndexPool, "", indexShardOID(w.rec, "k"), rgwcls.ObjKey{Name: "k", Instance: made["v2"]})
								g.Expect(ok).To(BeTrue())
								g.Expect(en.PendingMap).To(BeEmpty(), "its index op completed: the version alone tells of it")
							}).WithContext(ctx).WithTimeout(soon).WithPolling(10 * time.Millisecond).Should(Succeed())
							Expect(end(ctx)).To(Succeed())
							Expect(w.c.Object(extraPoolName, "", mOID)).To(BeNil())
							whole(ctx, "v2", first+second)
						})
					}
					It("reads another version once in its "+name+" when the recorded one names every part a version can", func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						w.put(ctx, up, 0, 100)
						w.put(ctx, up, 0, 100)
						putOver(ctx, "v0")
						completeAs(ctx, "v1", one)
						w.c.ResetCounters()
						Expect(end(ctx)).To(Succeed())
						Expect(w.c.Reads(testDataPool, "", w.rec.Info.Bucket.Marker+"__:v0_k")).To(Equal(1), "it may be another completion's of the upload")
						whole(ctx, "v1", first)
					})
					It("reads the other versions in its "+name+" when the recorded one does not name an earlier upload of its part", func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						putOver(ctx, "v0")
						one = []op.CompletePart{{Number: 1, ETag: w.put(ctx, up, 1, first)}}
						completeAs(ctx, "v1", one)
						w.c.ResetCounters()
						Expect(end(ctx)).To(Succeed())
						Expect(w.c.Reads(testDataPool, "", w.rec.Info.Bucket.Marker+"__:v0_k")).NotTo(BeZero())
						whole(ctx, "v1", first)
					})
					It("reads the other versions in its "+name+" when the recorded one names the prefix of an earlier upload of its part for another", func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						putOver(ctx, "v0")
						one = []op.CompletePart{{Number: 1, ETag: w.put(ctx, up, 1, first)}, {Number: 2, ETag: w.put(ctx, up, 2, 100)}}
						completeAs(ctx, "v1", one)
						w.c.ResetCounters()
						Expect(end(ctx)).To(Succeed())
						Expect(w.c.Reads(testDataPool, "", w.rec.Info.Bucket.Marker+"__:v0_k")).NotTo(BeZero())
						whole(ctx, "v1", first+100)
					})
					It("keeps a noncurrent version in its "+name, func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						completeAs(ctx, "v1", one)
						more(ctx)
						radosgwCompletes(ctx, "v2")
						putOver(ctx, "v3")
						Expect(end(ctx)).To(Succeed())
						whole(ctx, "v1", first)
						whole(ctx, "v2", first+second)
					})
					It("frees in its "+name+" a part sent after a completion that stopped before its index op", func(ctx SpecContext) {
						start(ctx, 0)
						completeAs(ctx, "", one)
						tag := w.c.Object(extraPoolName, "", mOID).Xattrs["user.rgw.mp_completion_tag"]
						Expect(w.s.NewIndexOpForTest(w.rec, meta.ObjKey{Name: "k"}, strings.TrimSuffix(string(tag), "\x00")).Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
						before := w.state().data
						instead(ctx)
						Expect(end(ctx)).To(Succeed())
						whole(ctx, "", first)
						Expect(w.state().data).To(Equal(before))
					})
					It("retires in its "+name+" a part sent again during it", func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						completeAs(ctx, "v1", one)
						before, writes := w.state().data, 0
						w.c.BeforeWrite(extraPoolName, "", mOID, func(*cephstate.Object) {
							if writes++; writes == 3 {
								w.c.BeforeWrite(extraPoolName, "", mOID, nil)
								instead(ctx)
							}
						})
						Expect(end(ctx)).To(Succeed())
						Expect(w.c.Object(extraPoolName, "", mOID)).To(BeNil())
						whole(ctx, "v1", first)
						Expect(w.state().data).To(Equal(before))
						Expect(w.s.DeleteObject(ctx, w.rec, meta.ObjKey{Name: "k", Instance: "v1"}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
						Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusNoContent), "no entry is left")
					})
					It("keeps a null version written after the recorded one in its "+name, func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						completeAs(ctx, "v1", one)
						instead(ctx)
						w.rec.Info.Flags |= meta.BucketVersionsSuspended
						Expect(w.s.PutBucketInfo(ctx, w.rec)).To(Succeed())
						radosgwCompletes(ctx, "")
						Expect(end(ctx)).To(Succeed())
						whole(ctx, meta.NullInstance, second)
					})
					It("keeps the version a completion writes that takes its "+name+"'s lock over", func(ctx SpecContext) {
						start(ctx, meta.BucketVersioned)
						completeAs(ctx, "v1", one)
						more(ctx)
						writes := 0
						w.c.BeforeWrite(extraPoolName, "", mOID, func(*cephstate.Object) {
							if writes++; writes == 3 { // the first completion's lock refused, the lock, the removal
								w.c.BeforeWrite(extraPoolName, "", mOID, nil)
								w.later(time.Hour)
								radosgwCompletes(ctx, "v2")
							}
						})
						_ = end(ctx) //nolint:errcheck // an abort is refused and a replay answers for v1
						Expect(writes).To(Equal(3))
						Expect(w.c.Object(extraPoolName, "", mOID)).NotTo(BeNil(), "the removal lost the lock")
						whole(ctx, "v1", first)
						whole(ctx, "v2", first+second)
						Expect(end(ctx)).To(Succeed())
						whole(ctx, "v1", first)
						whole(ctx, "v2", first+second)
					})
					for _, late := range []struct {
						what, recorded, instance string
						flags                    uint32
					}{
						{"a version", "v1", "v2", meta.BucketVersioned},
						{"a null version", "v1", meta.NullInstance, meta.BucketVersioned | meta.BucketVersionsSuspended},
						{"an unversioned object", "", "", 0},
					} {
						It("keeps the parts "+late.what+" not written yet is to name in its "+name, func(ctx SpecContext) {
							start(ctx, late.flags)
							completeAs(ctx, late.recorded, one)
							before := w.state().data
							instead(ctx)
							sent := slices.DeleteFunc(w.state().data, func(oid string) bool { return slices.Contains(before, oid) })
							Expect(sent).NotTo(BeEmpty())
							radosgw := w.radosgw(ctx).stalls(ctx, up, two...)
							made[late.instance] = radosgw.instance
							w.dropAttrs(mOID, uploadLock)
							if late.recorded != "" {
								refused := map[string]error{"abort": op.ErrServiceUnavailable, "replay": op.ErrCompletionInProgress}[name]
								Expect(end(ctx)).To(MatchError(refused), "beside the radosgw's write")
								Expect(w.c.Object(extraPoolName, "", mOID)).NotTo(BeNil(), "the upload stands")
							} else {
								Expect(end(ctx)).To(Succeed(), "the radosgw's lock lapsed")
								Expect(w.c.Object(extraPoolName, "", mOID)).To(BeNil())
							}
							Expect(radosgw.ends(ctx)).To(Succeed(), "a radosgw does not look at its lock again")
							whole(ctx, late.instance, second)
							Expect(w.state().data).To(ContainElements(sent), "the parts it was to name")
						})
					}
					It("keeps every part of an indexless bucket's upload in its "+name, func(ctx SpecContext) {
						w.rec.Info.Layout.Current.Layout.Type = meta.IndexIndexless
						start(ctx, 0)
						completeAs(ctx, "", one)
						instead(ctx)
						before := w.state().data
						Expect(end(ctx)).To(Succeed())
						whole(ctx, "", first)
						Expect(w.state().data).To(Equal(before))
					})
				}
			})

			It("retires an empty part numbered from 1 with its aborted upload", func(ctx SpecContext) {
				empty := w.state()
				up := w.create(ctx)
				w.put(ctx, up, 1, 0)
				w.put(ctx, up, 2, 0)
				Expect(w.s.Abort(ctx, up)).To(Succeed())
				w.collect(ctx)
				Expect(w.state()).To(Equal(empty))
			})

			It("frees the head of an empty part its completion assembles, which nothing reads once the object is written", func(ctx SpecContext) {
				empty := w.state()
				for _, size := range []int{5 << 20, 0} {
					up := w.create(ctx)
					parts := []op.CompletePart{{Number: 1, ETag: w.put(ctx, up, 1, size)}}
					if size > 0 {
						parts = append(parts, op.CompletePart{Number: 2, ETag: w.put(ctx, up, 2, 0)})
						wrong := []op.CompletePart{parts[0], {Number: 2, ETag: strings.Repeat("0", 32)}}
						Expect(w.complete(ctx, up, wrong...)).To(MatchError(op.ErrInvalidPart))
						w.collect(ctx)
					}
					Expect(w.complete(ctx, up, parts...)).To(Succeed(), "a refused completion frees no head")
					reads := func() (answers []string) {
						for _, target := range []string{"/plain/k", "/plain/k?partNumber=1", "/plain/k?partNumber=2", "/plain/k?partNumber=3"} {
							for _, method := range []string{http.MethodGet, http.MethodHead} {
								rec := w.send(ctx, method, target, "")
								answers = append(answers, fmt.Sprintf("%s %s: %d, %d bytes of %s", method, target, rec.Code, rec.Body.Len(), rec.Header().Get("Content-Length")))
							}
						}
						rec := w.send(ctx, http.MethodPut, "/plain/copy", "", "Content-Length", "0", "X-Amz-Copy-Source", "/plain/k")
						Expect(rec.Code).To(Equal(http.StatusOK), rec.Body.String())
						return append(answers, strconv.Itoa(w.size(ctx, "copy")))
					}
					before := reads()
					w.collect(ctx)
					Expect(reads()).To(Equal(before))
					Expect(w.state().data).To(HaveLen(2+(size+4<<20-1)/(4<<20)), "the two heads, and the stripes both name")
					for _, key := range []string{"k", "copy"} {
						Expect(w.send(ctx, http.MethodDelete, "/plain/"+key, "").Code).To(Equal(http.StatusNoContent))
					}
					w.collect(ctx)
					Expect(w.state()).To(Equal(empty))
				}
			})

			It("completes an upload whose part 0 lost its head", func(ctx SpecContext) {
				up := w.create(ctx)
				one := op.CompletePart{Number: 1, ETag: w.put(ctx, up, 1, 10)}
				w.put(ctx, up, 0, 10)
				settle(w.s)
				w.c.Remove(testDataPool, "", w.rec.Info.Bucket.Marker+"__shadow_k."+up.ID+"0")
				Expect(w.complete(ctx, up, one)).To(Succeed(), "only the parts it assembles are checked")
				Expect(w.size(ctx, "k")).To(Equal(10))
			})
			It("completes from a part whose key sorts with those below 1 but whose number does not", func(ctx SpecContext) {
				up := w.create(ctx)
				one := op.CompletePart{Number: 1, ETag: w.put(ctx, up, 1, 10)}
				settle(w.s)
				w.c.Edit(extraPoolName, "", metaOID(w.rec, "k", up.ID), func(o *cephstate.Object) {
					o.Omap["part.+1"] = o.Omap["part.00000001"]
					delete(o.Omap, "part.00000001")
				})
				Expect(w.complete(ctx, up, one)).To(Succeed())
				w.collect(ctx)
				Expect(w.size(ctx, "k")).To(Equal(10))
			})
			It("frees no object an explicit manifest of no byte names, as radosgw's abort does not", func(ctx SpecContext) {
				up := w.create(ctx)
				w.put(ctx, up, 1, 10)
				settle(w.s)
				oid := metaOID(w.rec, "k", up.ID)
				info := storedPart(w.c, oid, "part.00000001")
				info.Manifest.ExplicitObjs, info.Manifest.ObjSize, info.Manifest.Rules = true, 0, nil
				loc := info.Manifest.Obj
				loc.Key = meta.ObjKey{Name: meta.MultipartPartName(info.Manifest.Prefix, 1), NS: meta.NSMultipart}
				info.Manifest.Objs = map[uint64]meta.ManifestPart{0: {Loc: loc}}
				w.c.Edit(extraPoolName, "", oid, func(o *cephstate.Object) { o.Omap["part.00000001"] = encodeAt(info, rel) })
				Expect(w.s.Abort(ctx, up)).To(Succeed())
				w.collect(ctx)
				Expect(w.state().data).To(HaveLen(1))
			})
			It("lists an upload with part 0 in pages, reading its first page twice", func(ctx SpecContext) {
				up := w.create(ctx)
				w.put(ctx, up, 1, 1)
				w.put(ctx, up, 0, 1)
				settle(w.s)
				oid := metaOID(w.rec, "k", up.ID)
				info := storedPart(w.c, oid, "part.00000001")
				w.c.Edit(extraPoolName, "", oid, func(o *cephstate.Object) {
					for n := uint32(2); n <= 2500; n++ {
						info.Num, info.Manifest.Rules = n, map[uint64]meta.ManifestRule{0: {StartPartNum: n, StripeMaxSize: 4 << 20}}
						o.Omap[meta.MultipartPartKey(n)] = encodeAt(info, rel)
					}
				})
				w.c.ResetCounters()
				Expect(w.s.Abort(ctx, up)).To(Succeed())
				Expect(w.c.Reads(extraPoolName, "", oid)).To(Equal(1+2+2), "the attrs, the first page twice and two more")
			})
			It("left by a radosgw that ended its upload keeps the bucket until an admin purge", func(ctx SpecContext) {
				up := w.create(ctx)
				w.put(ctx, up, 0, 10)
				settle(w.s)
				w.c.Edit(extraPoolName, "", metaOID(w.rec, "k", up.ID), func(o *cephstate.Object) { delete(o.Omap, "part.00000000") })
				Expect(w.s.Abort(ctx, up)).To(Succeed(), "as a floor radosgw's abort, which lists no part 0")
				w.collect(ctx)
				Expect(w.send(ctx, http.MethodDelete, "/plain", "").Code).To(Equal(http.StatusConflict))
				purge := op.NewRemoveBucketAdmin()
				purge.Bucket, purge.PurgeObjects = "plain", true
				Expect(purge.Execute(ctx, &op.Request{Env: w.env})).To(Succeed())
				_, err := w.s.GetBucketUncached(ctx, "", "plain")
				Expect(err).To(MatchError(op.ErrNoSuchBucket))
				Expect(w.state().data).To(HaveLen(1), "part 0's head, which nothing names")
			})

			// The counts are those of the listing before it read the parts
			// numbered below 1: one read of the attrs, then a page of the omap
			// for each 1000 parts, or for parts with gaps a page and the whole
			// omap, by 1024 values, each time. A completion looks at its lock once
			// more.
			for _, end := range []string{"abort", "complete"} {
				DescribeTable("costs an upload without parts below 1 no read, "+end+",",
					func(ctx SpecContext, parts, step, want int) {
						up := w.create(ctx)
						named := make([]op.CompletePart, parts)
						tmpl := w.put(ctx, up, 1, 5<<20)
						settle(w.s)
						oid := metaOID(w.rec, "k", up.ID)
						info, infos := storedPart(w.c, oid, "part.00000001"), map[string][]byte{}
						reads := want
						if end == "complete" {
							reads++
						}
						for i := range parts {
							n := uint32(1 + i*step) //nolint:gosec // a small part number
							p := info
							p.Num, p.Manifest.Rules = n, map[uint64]meta.ManifestRule{0: {StartPartNum: n, StripeMaxSize: 4 << 20}}
							infos[meta.MultipartPartKey(n)] = encodeAt(p, rel)
							named[i] = op.CompletePart{Number: int(n), ETag: tmpl}
						}
						sideBySide(parts, func(i int) {
							w.c.Put(testDataPool, "", w.rec.Info.Bucket.Marker+"__multipart_k."+up.ID+"."+strconv.Itoa(named[i].Number), nil)
						})
						w.c.Edit(extraPoolName, "", oid, func(o *cephstate.Object) { maps.Copy(o.Omap, infos) })
						w.c.ResetCounters()
						if end == "abort" {
							Expect(w.s.Abort(ctx, up)).To(Succeed())
						} else {
							Expect(w.complete(ctx, up, named...)).To(Succeed())
						}
						Expect(w.c.Reads(extraPoolName, "", oid)).To(Equal(reads))
					},
					Entry("3 parts", 3, 1, 2),
					Entry("1000 parts", 1000, 1, 2),
					Entry("1001 parts", 1001, 1, 3),
					Entry("2500 parts", 2500, 1, 4),
					Entry("2500 parts with gaps", 2500, 2, 1+3*(1+3)),
				)
			}
		})
	}
})
