//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle/lifecyclefakes"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// A radosgw's write naming a versionId on a bucket whose versioning was never
// enabled gives the key an OLH head
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_op.cc#L4278-L4285 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_op.cc#L4491-L4498 at v20.2.4),
// and a delete naming no version of it removes the null version
// (docs/differences.md, "A DELETE of a key with versions on a bucket never
// versioned removes the null version").
var _ = Describe("a delete naming no version of a key with versions, on a bucket never versioned", cephtest.CheckCluster, func() {
	const (
		day      = 10 * time.Second // rgw_lc_debug_interval
		nullBody = 6 << 20
	)
	var (
		c     *site
		clk   *specClock
		s     *driver.Store
		rec   *op.BucketRecord
		alice op.Identity
		// written is when the null version was written, and etag what it carries.
		written time.Time
		etag    string
	)
	open := func(ctx context.Context, cache string) {
		GinkgoHelper()
		DeferCleanup(driver.CaptureDebugLog(GinkgoWriter))
		c = newPutSite(ctx)
		clk = &specClock{t: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)}
		etag = md5hex(bytes.Repeat([]byte("n"), nullBody))
		var err error
		s, err = openOn(ctx, c, map[string]string{"rgw_lc_debug_interval": "10", "rgw_lc_max_objs": "1", "rgw_lc_max_wp_worker": "1", "rgw_cache_enabled": cache}, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, clk.Now)
		rec, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "b", Owner: initiator, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: attrsWithACL(initiator), Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		alice = storedIdentity(ctx, s, u)
	}
	put := func(ctx context.Context, rec *op.BucketRecord, instance string, body []byte) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, meta.ObjKey{Name: "k", Instance: instance}, bytes.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
	}
	// seed leaves k with the version radosgw's write named, and over it, when
	// null is set, the null version, each with a tail.
	seed := func(ctx context.Context, null, aliased bool) keptVersion {
		GinkgoHelper()
		put(ctx, rec, writableInstance, bytes.Repeat([]byte("d"), 6<<20))
		v := keep(ctx, s, rec)
		Expect(len(v.oids)).To(BeNumerically(">", 1), "it has a tail")
		if null {
			clk.Advance(time.Second)
			written = clk.Now()
			put(ctx, rec, "", bytes.Repeat([]byte("n"), nullBody))
		}
		if aliased {
			aliasVersions(c)
		} else {
			v = v.ordinary()
		}
		Expect(allGCEntries(c)).To(BeEmpty())
		c.ResetCounters()
		return v
	}
	headOID := func() string { return rec.Info.Bucket.Marker + "_k" }
	head := func() *cephstate.Object { return c.Object(testDataPool, "", headOID()) }
	// nullTails is the null version's tail objects.
	nullTails := func(ctx context.Context) []string {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, meta.ObjKey{Name: "k", Instance: meta.NullInstance})
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Manifest).NotTo(BeNil())
		stripes, err := st.Manifest.Stripes()
		Expect(err).NotTo(HaveOccurred())
		var out []string
		for i := range stripes {
			if oid := stripes[i].OID(); oid != headOID() {
				out = append(out, oid)
			}
		}
		Expect(out).NotTo(BeEmpty())
		return out
	}
	listed := func(ctx context.Context, versions bool) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: versions, MaxKeys: 100})
		Expect(err).NotTo(HaveOccurred())
		out := []string{}
		for i := range res.Entries {
			Expect(res.Entries[i].DeleteMarker).To(BeFalse(), "no delete marker is written")
			out = append(out, res.Entries[i].Key.Instance)
		}
		return out
	}
	// writesMade is the write ops made in the pools a delete writes.
	writesMade := func() []string {
		return slices.Concat(c.WriteOrder(testDataPool, ""), c.WriteOrder(rookIndexPool, ""), c.WriteOrder(gcPoolName, gcNS))
	}
	// expectNullGone checks that k holds v alone, current: the null version's
	// data, tails and entries removed and the head's OLH kept.
	expectNullGone := func(ctx context.Context, v keptVersion, tails []string) {
		GinkgoHelper()
		settle(s)
		Expect(head()).NotTo(BeNil(), "the OLH head stays")
		Expect(head().Data).To(BeEmpty(), "without the null version's data")
		Expect(slices.Collect(maps.Keys(head().Xattrs))).To(HaveEach(HavePrefix(meta.AttrOLHPrefix)))
		Expect(chainOIDs(allGCEntries(c))).To(ConsistOf(tails), "the null version's tails are queued, and nothing else")
		v.expectWhole(c)
		Expect(listed(ctx, true)).To(Equal([]string{v.instance}))
		Expect(listed(ctx, false)).To(Equal([]string{v.instance}), "it is current")
		Expect(c.Header(rookIndexPool, "", v.shard).Stats[1].NumEntries).To(BeEquivalentTo(1), "the bucket counts it alone")
	}
	// expectServed checks what a GET of k reads once v is current.
	expectServed := func(ctx context.Context, v keptVersion) {
		GinkgoHelper()
		st, err := s.StatObject(ctx, rec, plainKey)
		if meta.AliasedInstance(v.instance) {
			Expect(err).To(MatchError(op.ErrNoSuchKey), "an id that names no version is served to no request")
			return
		}
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue())
		Expect(st.Key.Instance).To(Equal(v.instance))
	}
	// abortsUpload checks that an upload of k still aborts, taking nothing of v.
	abortsUpload := func(ctx context.Context, v keptVersion) {
		GinkgoHelper()
		up, err := s.CreateUpload(ctx, rec, plainKey, op.UploadParams{Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator)})
		Expect(err).NotTo(HaveOccurred())
		_, err = s.PutPart(ctx, up, 1, strings.NewReader("part"), op.PutParams{Attrs: attrsWithACL(initiator), Size: 4})
		Expect(err).NotTo(HaveOccurred())
		Expect(s.Abort(ctx, up)).To(Succeed())
		settle(s)
		v.expectWhole(c)
	}
	// request is a request of alice's on b.
	request := func(key meta.ObjKey) *op.Request {
		env := s.Env()
		env.Authz = op.OwnerOnly{}
		return &op.Request{Method: http.MethodDelete, Bucket: "b", Object: key, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
	}
	deleteObject := func(ctx context.Context, key meta.ObjKey) (*op.DeleteObject, error) {
		o := &op.DeleteObject{}
		return o, op.Run(ctx, o, request(key))
	}
	deleteObjects := func(ctx context.Context, es ...op.DeleteObjectsEntry) []op.DeleteResult {
		GinkgoHelper()
		var (
			mu      sync.Mutex
			results []op.DeleteResult
		)
		o := &op.DeleteObjects{
			Parse:  func([]byte) ([]op.DeleteObjectsEntry, error) { return es, nil },
			Status: func(error) {},
			Begin:  func() error { return nil },
			Result: func(res op.DeleteResult) {
				mu.Lock()
				defer mu.Unlock()
				results = append(results, res)
			},
		}
		r := request(meta.ObjKey{})
		r.Method, r.Body, r.ContentLength = http.MethodPost, strings.NewReader("x"), 1
		r.Header.Set("Content-Length", "1")
		Expect(op.Run(ctx, o, r)).To(Succeed())
		return results
	}
	// makeIndexless makes b, still empty, a bucket without an index.
	makeIndexless := func(ctx context.Context) {
		GinkgoHelper()
		cur, err := s.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		cur.Info.Layout.Current.Layout.Type = meta.IndexIndexless
		Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())
		rec, err = s.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
	}
	// giveOLHAttrs gives the object at oid what a write naming a versionId
	// gives a key's head before it links the version.
	giveOLHAttrs := func(oid string) {
		c.Edit(testDataPool, "", oid, func(o *cephstate.Object) {
			o.Xattrs[meta.AttrOLHVer], o.Xattrs[meta.AttrOLHIDTag] = []byte("1"), []byte("an-olh-tag")
		})
	}
	// setVersioning sets the bucket's flags as another gateway's
	// PutBucketVersioning does, and returns its record.
	setVersioning := func(ctx context.Context, flags uint32) *op.BucketRecord {
		GinkgoHelper()
		cur, err := s.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		cur.Info.Flags |= flags
		Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())
		cur, err = s.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		return cur
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe("on "+rel.String(), cephtest.On(rel), func() {
			BeforeEach(func(ctx SpecContext) { open(ctx, "false") })
			AfterEach(func() { settle(s) })

			for _, aliased := range []bool{false, true} {
				id := "an ordinary id"
				if aliased {
					id = "an id holding an underscore"
				}
				Describe("the version at "+id, func() {
					DescribeTable("removes the null version alone, and the version below it is current",
						func(ctx SpecContext, instance string) {
							v := seed(ctx, true, aliased)
							tails := nullTails(ctx)
							c.ResetCounters()
							Expect(s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: instance}, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}),
								"neither a version id nor a delete marker")
							settle(s)
							Expect(c.Reads(testDataPool, "", rec.Info.Bucket.Marker+"_"+meta.ObjKey{Name: "k", Instance: v.instance}.OID())).To(BeZero(),
								"the version's head is not read")
							expectNullGone(ctx, v, tails)
							expectServed(ctx, v)
							abortsUpload(ctx, v)
							Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}), "and again")
							settle(s)
							v.expectWhole(c)
						},
						Entry("named by the key", ""),
						Entry("named null", meta.NullInstance),
					)

					It("succeeds and writes nothing when there is no null version", func(ctx SpecContext) {
						v := seed(ctx, false, aliased)
						Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
						settle(s)
						Expect(writesMade()).To(BeEmpty())
						v.expectWhole(c)
						Expect(listed(ctx, true)).To(Equal([]string{v.instance}))
						Expect(listed(ctx, false)).To(Equal([]string{v.instance}))
						expectServed(ctx, v)
						abortsUpload(ctx, v)
					})

					DescribeTable("checks conditions on the null version, whose failure removes nothing",
						func(ctx SpecContext, p func() op.DeleteParams, want error) {
							v := seed(ctx, true, aliased)
							tails := nullTails(ctx)
							c.ResetCounters()
							_, err := s.DeleteObject(ctx, rec, plainKey, p())
							settle(s)
							if want == nil {
								Expect(err).NotTo(HaveOccurred())
								expectNullGone(ctx, v, tails)
								return
							}
							Expect(err).To(MatchError(want))
							Expect(writesMade()).To(BeEmpty())
							Expect(listed(ctx, true)).To(Equal([]string{"", v.instance}))
						},
						Entry("its ETag", func() op.DeleteParams { return op.DeleteParams{IfMatch: etag} }, nil),
						Entry("any ETag", func() op.DeleteParams { return op.DeleteParams{IfMatch: "*"} }, nil),
						Entry("its size", func() op.DeleteParams { return op.DeleteParams{IfMatchSize: new(uint64(nullBody))} }, nil),
						Entry("its mtime", func() op.DeleteParams { return op.DeleteParams{IfMatchLastModified: written} }, nil),
						Entry("unmodified since its mtime", func() op.DeleteParams { return op.DeleteParams{UnmodifiedSince: written} }, nil),
						Entry("the RADOS version its head is at", func() op.DeleteParams { return op.DeleteParams{AssertEpoch: head().Version} }, nil),
						Entry("the ETag of the version below", func() op.DeleteParams {
							return op.DeleteParams{IfMatch: md5hex(bytes.Repeat([]byte("d"), 6<<20))}
						}, op.ErrPreconditionFailed),
						Entry("another size", func() op.DeleteParams { return op.DeleteParams{IfMatchSize: new(uint64(1))} }, op.ErrPreconditionFailed),
						Entry("another mtime", func() op.DeleteParams { return op.DeleteParams{IfMatchLastModified: written.Add(-time.Second)} }, op.ErrPreconditionFailed),
						Entry("unmodified since before it", func() op.DeleteParams { return op.DeleteParams{UnmodifiedSince: written.Add(-time.Second)} }, op.ErrPreconditionFailed),
						Entry("another RADOS version", func() op.DeleteParams { return op.DeleteParams{AssertEpoch: head().Version + 1} }, op.ErrConcurrentModification),
						Entry("no version", func() op.DeleteParams { return op.DeleteParams{Expect: &op.ObjectState{}} }, op.ErrConcurrentModification),
					)

					DescribeTable("checks conditions on the head when there is no null version, as radosgw does",
						func(ctx SpecContext, p op.DeleteParams, want error) {
							v := seed(ctx, false, aliased)
							_, err := s.DeleteObject(ctx, rec, plainKey, p)
							if want == nil {
								Expect(err).NotTo(HaveOccurred())
							} else {
								Expect(err).To(MatchError(want))
							}
							settle(s)
							Expect(writesMade()).To(BeEmpty())
							v.expectWhole(c)
						},
						Entry("the ETag of the version current", op.DeleteParams{IfMatch: md5hex(bytes.Repeat([]byte("d"), 6<<20))}, op.ErrPreconditionFailed),
						Entry("its size", op.DeleteParams{IfMatchSize: new(uint64(6 << 20))}, op.ErrPreconditionFailed),
						Entry("any ETag", op.DeleteParams{IfMatch: "*"}, nil),
						Entry("no version", op.DeleteParams{Expect: &op.ObjectState{}}, nil),
					)

					// Lifecycle names a version it expires, so only a current null
					// version is a delete naming none.
					It("lifecycle's expiration of the current object removes the null version", func(ctx SpecContext) {
						Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(expireRule("expire", "k"))}, nil)).To(Succeed())
						var err error
						rec, err = s.GetBucket(ctx, "", "b")
						Expect(err).NotTo(HaveOccurred())
						Expect(s.SetEntry(ctx, rec)).To(Succeed())
						h, notes := s.LCHarnessForTest(clk.Now), &lifecyclefakes.FakeNotifier{}
						h.SetNotifier(notes)
						v := seed(ctx, true, aliased)
						tails := nullTails(ctx)
						clk.Advance(2 * day)
						h.Pass(ctx)
						settle(s)
						Expect(lcNotified(notes)).To(Equal([]string{"k"}))
						expectNullGone(ctx, v, tails)
						expectServed(ctx, v)
					})

					It("the S3 deletes and the admin object removal succeed, reporting no version", func(ctx SpecContext) {
						v := seed(ctx, true, aliased)
						tails := nullTails(ctx)
						o, err := deleteObject(ctx, plainKey)
						Expect(err).NotTo(HaveOccurred())
						Expect(o.VersionID).To(BeEmpty())
						Expect(o.DeleteMarker).To(BeFalse())
						expectNullGone(ctx, v, tails)
						for _, remove := range []func(){
							func() {
								Expect(deleteObjects(ctx, op.DeleteObjectsEntry{Key: plainKey})).To(Equal([]op.DeleteResult{{Key: plainKey}}))
							},
							func() {
								admin := meta.NewUserInfo()
								admin.UserID = meta.UserID{ID: "admin"}
								rm := op.NewRemoveObjectAdmin()
								rm.Bucket, rm.Object = "b", "k"
								Expect(op.Run(ctx, rm, &op.Request{Env: s.Env(), Identity: op.Identity{
									User: &admin, Owner: meta.UserOwner(admin.UserID), OpMask: op.OpTypeAll, Caps: meta.Caps{"buckets": meta.CapAll},
								}})).To(Succeed())
							},
						} {
							remove()
							settle(s)
							v.expectWhole(c)
							put(ctx, rec, "", []byte("null"))
							Expect(listed(ctx, true)).To(Equal([]string{"", v.instance}))
							remove()
							settle(s)
							Expect(listed(ctx, true)).To(Equal([]string{v.instance}))
							Expect(head().Data).To(BeEmpty())
							v.expectWhole(c)
						}
					})
				})
			}

			It("removes only the null version it read: one written since stays", func(ctx SpecContext) {
				v := seed(ctx, true, false)
				// The delete reads the bucket's record between the head and the removal.
				instance := rec.Info.Bucket.InstanceOID()
				c.BeforeRead(rookMetaPool, rookRoot, instance, func() {
					c.BeforeRead(rookMetaPool, rookRoot, instance, nil)
					put(ctx, rec, "", []byte("newer"))
				})
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).Error().To(MatchError(op.ErrConcurrentModification))
				settle(s)
				Expect(string(head().Data)).To(Equal("newer"))
				Expect(listed(ctx, true)).To(Equal([]string{"", v.instance}))
				v.expectWhole(c)
			})

			// An attr write keeps the write tag.
			It("removes the null version only at the RADOS version asked for, whatever writes its head since", func(ctx SpecContext) {
				v := seed(ctx, true, false)
				p, err := c.Pool(ctx, testDataPool, "")
				Expect(err).NotTo(HaveOccurred())
				at := head().Version
				instance := rec.Info.Bucket.InstanceOID()
				c.BeforeRead(rookMetaPool, rookRoot, instance, func() {
					c.BeforeRead(rookMetaPool, rookRoot, instance, nil)
					w := radosclient.NewWriteOp()
					w.SetXattr("user.rgw.x-amz-meta-new", []byte("x"))
					Expect(p.Write(ctx, headOID(), w, 0)).Error().NotTo(HaveOccurred())
				})
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{AssertEpoch: at})).Error().To(MatchError(op.ErrConcurrentModification))
				settle(s)
				Expect(head().Data).NotTo(BeEmpty())
				Expect(listed(ctx, true)).To(Equal([]string{"", v.instance}))
				v.expectWhole(c)
			})

			It("succeeds when another delete removes the null version it read", func(ctx SpecContext) {
				v := seed(ctx, true, false)
				tails := nullTails(ctx)
				c.ResetCounters()
				c.BeforeRead(testDataPool, "", headOID(), func() {
					if c.Reads(testDataPool, "", headOID()) == 0 {
						return
					}
					c.BeforeRead(testDataPool, "", headOID(), nil)
					Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).Error().NotTo(HaveOccurred())
					settle(s)
				})
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
				expectNullGone(ctx, v, tails)
			})

			// A radosgw's write naming a versionId gives the head its OLH attrs
			// before it links the version, and one on an indexless bucket never
			// links it.
			DescribeTable("removes an object whose head a write gave OLH attrs and no version",
				func(ctx SpecContext, indexless bool) {
					if indexless {
						makeIndexless(ctx)
					}
					put(ctx, rec, "", bytes.Repeat([]byte("n"), nullBody))
					tails := nullTails(ctx)
					giveOLHAttrs(headOID())
					Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
					settle(s)
					if head() != nil {
						Expect(head().Data).To(BeEmpty())
						Expect(slices.Collect(maps.Keys(head().Xattrs))).To(HaveEach(HavePrefix(meta.AttrOLHPrefix)))
					}
					Expect(chainOIDs(allGCEntries(c))).To(ConsistOf(tails))
					st, err := s.StatObject(ctx, rec, plainKey)
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeFalse())
					if !indexless {
						Expect(listed(ctx, true)).To(BeEmpty())
					}
				},
				Entry("on an indexed bucket", false),
				Entry("on an indexless bucket", true),
			)

			// A radosgw's write naming versionId=null files the null version at
			// that instance, beside any entry the null version has.
			DescribeTable("removes a null version indexed at the instance null",
				func(ctx SpecContext, before []string, named string) {
					for _, instance := range before {
						put(ctx, rec, instance, []byte("version "+instance))
						clk.Advance(time.Second)
					}
					Expect(listed(ctx, true)).To(ContainElement(meta.NullInstance))
					Expect(s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: named}, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
					settle(s)
					st, err := s.StatObject(ctx, rec, plainKey)
					Expect(err).NotTo(HaveOccurred())
					stats := c.Header(rookIndexPool, "", indexShardOID(rec, "k")).Stats[1]
					if before[0] != "v1" {
						Expect(listed(ctx, true)).To(BeEmpty())
						Expect(st.Exists).To(BeFalse())
						Expect(head().Data).To(BeEmpty())
						e, _ := c.OLHEntry(rookIndexPool, "", indexShardOID(rec, "k"), "k")
						Expect(e.Exists).To(BeFalse(), "the OLH stays, with no version")
						Expect(stats.NumEntries).To(BeZero())
						return
					}
					Expect(listed(ctx, true)).To(Equal([]string{"v1"}))
					Expect(st.Key.Instance).To(Equal("v1"), "the version below is current")
					Expect(st.Exists).To(BeTrue())
					Expect(stats.NumEntries).To(BeEquivalentTo(1))
				},
				Entry("alone", []string{"null"}, ""),
				Entry("alone, named null", []string{"null"}, "null"),
				Entry("over a plain object", []string{"", "null"}, ""),
				Entry("under a null version", []string{"null", ""}, ""),
				Entry("over a named version", []string{"v1", "null"}, ""),
				Entry("over both", []string{"v1", "", "null"}, ""),
			)

			It("removes the head of an OLH no version was linked in, with the null version", func(ctx SpecContext) {
				put(ctx, rec, "", []byte("first"))
				giveOLHAttrs(headOID())
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
				settle(s)
				Expect(head()).To(BeNil())
				Expect(c.Object(rookIndexPool, "", indexShardOID(rec, "k")).Omap).To(BeEmpty())
			})

			It("leaves the head of an OLH no version was linked in to a write that has begun to link one", func(ctx SpecContext) {
				put(ctx, rec, "", []byte("first"))
				giveOLHAttrs(headOID())
				pending := meta.AttrOLHPendingPrefix + meta.NewOLHOpTag(clk.Now())
				c.Edit(testDataPool, "", headOID(), func(o *cephstate.Object) { o.Xattrs[pending] = encode(meta.OLHPendingInfo{Time: clk.Now()}) })
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
				settle(s)
				Expect(head()).NotTo(BeNil(), "the write's link needs the head")
				Expect(head().Data).To(BeEmpty())
				Expect(head().Xattrs).To(HaveKey(pending))
			})

			DescribeTable("leaves the head of an OLH no version was linked in to a write that has reached it", func(ctx SpecContext, write func(o *cephstate.Object)) {
				put(ctx, rec, "", []byte("first"))
				giveOLHAttrs(headOID())
				raced := false
				c.BeforeWrite(testDataPool, "", headOID(), func(o *cephstate.Object) {
					if raced || len(o.Data) > 0 {
						return
					}
					raced = true
					write(o)
				})
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
				settle(s)
				Expect(raced).To(BeTrue())
				Expect(head()).NotTo(BeNil())
				Expect(listed(ctx, true)).To(BeEmpty(), "the write has not linked its version yet")
			},
				Entry("with its data", func(o *cephstate.Object) {
					o.Data, o.Xattrs[meta.AttrIDTag] = []byte("newer"), []byte("another-write")
				}),
				Entry("with its ETag", func(o *cephstate.Object) { o.Xattrs[meta.AttrETag] = []byte("newer") }),
				Entry("with its pending modification", func(o *cephstate.Object) {
					o.Xattrs[meta.AttrOLHPendingPrefix+meta.NewOLHOpTag(time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC))] = encode(meta.OLHPendingInfo{Time: time.Date(2026, 12, 22, 12, 0, 0, 0, time.UTC)})
				}),
				Entry("with another OLH", func(o *cephstate.Object) { o.Xattrs[meta.AttrOLHIDTag] = []byte("another-olh") }),
			)

			It("removes an unindexed object only while it is the one read", func(ctx SpecContext) {
				makeIndexless(ctx)
				put(ctx, rec, "", []byte("null"))
				giveOLHAttrs(headOID())
				c.BeforeWrite(testDataPool, "", headOID(), func(o *cephstate.Object) {
					o.Data, o.Xattrs[meta.AttrIDTag], o.Xattrs[meta.AttrETag] = []byte("newer"), []byte("another-write"), []byte(md5hex("newer"))
					o.Mtime = o.Mtime.Add(time.Second)
				})
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).Error().To(MatchError(op.ErrConcurrentModification))
				Expect(string(head().Data)).To(Equal("newer"))
			})

			It("leaves the index entry of a null version being written, whose data is not there yet", func(ctx SpecContext) {
				v := seed(ctx, false, false)
				x := s.NewIndexOpForTest(rec, plainKey, "a-put")
				Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
				c.ResetCounters()
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
				settle(s)
				Expect(writesMade()).To(BeEmpty())
				v.expectWhole(c)
			})

			// A copy of a null version leaves its OLH attrs on the head of the
			// version it writes, which no OLH lives on.
			It("removes a version it names whose head carries OLH attrs", func(ctx SpecContext) {
				v := seed(ctx, true, false)
				oid := rec.Info.Bucket.Marker + "_" + meta.ObjKey{Name: "k", Instance: v.instance}.OID()
				giveOLHAttrs(oid)
				Expect(s.DeleteObject(ctx, rec, meta.ObjKey{Name: "k", Instance: v.instance}, op.DeleteParams{})).Error().NotTo(HaveOccurred())
				settle(s)
				Expect(c.Object(testDataPool, "", oid)).To(BeNil())
				Expect(head().Data).NotTo(BeEmpty(), "the null version stays")
			})

			Describe("racing the bucket's first PutBucketVersioning", func() {
				// race enables versioning, with the flags given besides, and
				// writes a version of k, once a delete has loaded the bucket and
				// before it reads k's head.
				race := func(ctx context.Context, more uint32) {
					put(ctx, rec, "", []byte("null"))
					c.BeforeRead(testDataPool, "", headOID(), func() {
						c.BeforeRead(testDataPool, "", headOID(), nil)
						put(ctx, setVersioning(ctx, meta.BucketVersioned|more), "v1", []byte("version one"))
					})
				}
				// expectHidden checks that the delete wrote a marker over both.
				expectHidden := func(ctx context.Context, marker string) {
					GinkgoHelper()
					cur, err := s.GetBucketUncached(ctx, "", "b")
					Expect(err).NotTo(HaveOccurred())
					res, err := s.ListObjects(ctx, cur, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
					Expect(err).NotTo(HaveOccurred())
					Expect(res.Entries).To(HaveLen(3))
					Expect(res.Entries[0].DeleteMarker).To(BeTrue())
					Expect(res.Entries[0].Key.Instance).To(Equal(marker))
					Expect(res.Entries[1].Key.Instance).To(Equal("v1"))
					Expect(res.Entries[2].Key.Instance).To(BeEmpty())
					Expect(string(head().Data)).To(Equal("null"), "the null version is kept")
				}
				It("writes a delete marker, as DeleteObject", func(ctx SpecContext) {
					race(ctx, 0)
					o, err := deleteObject(ctx, plainKey)
					Expect(err).NotTo(HaveOccurred())
					Expect(o.DeleteMarker).To(BeTrue())
					expectHidden(ctx, o.VersionID)
				})
				It("writes a delete marker, as a DeleteObjects key", func(ctx SpecContext) {
					race(ctx, 0)
					res := deleteObjects(ctx, op.DeleteObjectsEntry{Key: plainKey})
					Expect(res).To(HaveLen(1))
					Expect(res[0].Err).NotTo(HaveOccurred())
					Expect(res[0].DeleteMarker).To(BeTrue())
					expectHidden(ctx, res[0].MarkerVersionID)
				})
				It("is refused to a caller of the store, which writes nothing", func(ctx SpecContext) {
					put(ctx, rec, "", []byte("null"))
					put(ctx, setVersioning(ctx, meta.BucketVersioned), "v1", []byte("version one"))
					c.ResetCounters()
					for _, p := range []op.DeleteParams{{}, {IfMatch: "other"}, {AssertEpoch: 1}} {
						_, err := s.DeleteObject(ctx, rec, plainKey, p)
						Expect(err).To(MatchError(op.ErrVersioningSet))
						Expect(err).To(MatchError(op.ErrConcurrentModification))
					}
					Expect(writesMade()).To(BeEmpty())
				})
			})

			It("finds the versioning another gateway set in the stored record, not the one it has cached", func(ctx SpecContext) {
				open(ctx, "true")
				driver.EnableCacheForTest(s)
				seed(ctx, true, false)
				stale, err := s.GetBucket(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				set := stale.Info
				set.Flags |= meta.BucketVersioned
				c.Edit(rookMetaPool, rookRoot, set.Bucket.InstanceOID(), func(o *cephstate.Object) { o.Data = encode(set) })
				cached, err := s.GetBucket(ctx, "", "b")
				Expect(err).NotTo(HaveOccurred())
				Expect(cached.Info.Versioned()).To(BeFalse(), "the gateway missed the change")
				Expect(s.DeleteObject(ctx, cached, plainKey, op.DeleteParams{})).Error().To(MatchError(op.ErrVersioningSet))
				Expect(head().Data).NotTo(BeEmpty())
			})

			It("reads and writes what it did for a key without versions, the bucket's record not among it", func(ctx SpecContext) {
				put(ctx, rec, "", bytes.Repeat([]byte("n"), nullBody))
				c.ResetCounters()
				Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{})).To(Equal(&op.DeleteObjectResult{}))
				settle(s)
				Expect(c.Reads(testDataPool, "", headOID())).To(Equal(1))
				Expect(c.Writes(testDataPool, "", headOID())).To(Equal(1))
				Expect(c.Reads(rookIndexPool, "", indexShardOID(rec, "k"))).To(BeZero())
				Expect(c.Writes(rookIndexPool, "", indexShardOID(rec, "k"))).To(Equal(2), "the prepare and the completion")
				Expect(c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(BeZero())
				Expect(head()).To(BeNil())
			})
		})
	}
})
