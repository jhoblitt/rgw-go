//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle/lifecyclefakes"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// deleteRounds is olhAttempts, the rounds a delete has.
const deleteRounds = 100

// The head's write tag, which guards a delete's removal, moves with every write
// of the object's attributes, so a refused removal alone does not say that
// another write of the data won.
var _ = Describe("a delete whose removal is refused", cephtest.CheckCluster, func() {
	const (
		day     = 10 * time.Second // rgw_lc_debug_interval
		short   = "short"
		pending = time.Hour // rgw_olh_pending_timeout_sec
	)
	var (
		c     *site
		clk   *specClock
		s     *driver.Store
		rec   *op.BucketRecord
		alice op.Identity
	)
	null := meta.ObjKey{Name: "k", Instance: meta.NullInstance} //nolint:ginkgolinter // the specs are generated from it
	v1 := meta.ObjKey{Name: "k", Instance: "v1"}                //nolint:ginkgolinter // a fixed key

	BeforeEach(func(ctx SpecContext) {
		DeferCleanup(driver.CaptureDebugLog(GinkgoWriter))
		c = newPutSite(ctx)
		clk = &specClock{t: time.Now().UTC().Truncate(time.Second)}
		var err error
		s, err = openOn(ctx, c, map[string]string{
			"rgw_max_chunk_size": overwriteStripe, "rgw_obj_stripe_size": overwriteStripe, "rgw_cache_enabled": "false",
			"rgw_lc_debug_interval": "10", "rgw_lc_max_objs": "1", "rgw_lc_max_wp_worker": "1",
		}, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { settle(s) })
		driver.SetClock(s, clk.Now)
		s.SetReshardWaitForTest(0)
		s.SetRandForTest(uniqueRand())
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
		rec, err = s.CreateBucket(ctx, op.CreateBucketParams{
			Name: "b", Owner: initiator, Zonegroup: "zg-ceph-objectstore", Placement: meta.PlacementRule{Name: "default-placement"},
			Attrs: attrsWithACL(initiator), Exclusive: true,
		})
		Expect(err).NotTo(HaveOccurred())
		u := meta.NewUserInfo()
		u.UserID, u.DisplayName = meta.UserID{ID: "alice"}, "Alice"
		alice = storedIdentity(ctx, s, u)
	})

	setFlags := func(ctx context.Context, flags uint32) *op.BucketRecord {
		GinkgoHelper()
		cur, err := s.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		cur.Info.Flags |= flags
		Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())
		cur, err = s.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		return cur
	}
	store := func(ctx context.Context, k meta.ObjKey, body string) {
		GinkgoHelper()
		_, err := s.PutObject(ctx, rec, k, strings.NewReader(body), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(body))})
		Expect(err).NotTo(HaveOccurred(), "the put of %s", k.Instance)
	}
	put := func(ctx context.Context, k meta.ObjKey, body string) {
		GinkgoHelper()
		store(ctx, k, body)
		settle(s)
	}

	// kind is a state of the key: below is whether the version v1 is under the
	// data to delete.
	type kind struct {
		name  string
		below bool
		seed  func(ctx context.Context, body string)
	}
	unversioned := kind{"on a bucket never versioned", false, func(ctx context.Context, body string) { put(ctx, plainKey, body) }} //nolint:ginkgolinter // the specs are generated from it
	// A radosgw's write naming a versionId leaves it.
	underOLH := kind{"over an OLH head on a bucket never versioned", true, func(ctx context.Context, body string) { //nolint:ginkgolinter // the specs are generated from it
		put(ctx, v1, "one")
		clk.Advance(time.Second)
		put(ctx, plainKey, body)
	}}
	suspended := kind{"on a suspended bucket", true, func(ctx context.Context, body string) { //nolint:ginkgolinter // the specs are generated from it
		rec = setFlags(ctx, meta.BucketVersioned)
		put(ctx, v1, "one")
		clk.Advance(time.Second)
		rec = setFlags(ctx, meta.BucketVersionsSuspended)
		put(ctx, plainKey, body)
	}}

	headOID := func() string { return rec.Info.Bucket.Marker + "_k" }
	// removals are the operations that remove the null version's data, a write
	// that replaces it left out.
	removals := func() cephtap.Match {
		oid := headOID()
		return func(o cephtap.Op) bool {
			return o.Kind == cephtap.KindWrite && o.OID == oid && cephtap.Calls("obj_remove")(o) && !storesHead(o.Write)
		}
	}
	// beforeRemoval runs fn once, before the delete's next removal.
	beforeRemoval := func(fn func()) {
		GinkgoHelper()
		c.On(removals()).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			fn()
		}).Send()
	}
	// between runs fn once, after the delete's read of the head and before its
	// removal: over an OLH head before its prepare, after which a write of the
	// null version by this gateway or by radosgw gives way to the delete.
	between := func(k kind, fn func()) {
		GinkgoHelper()
		if k.name != underOLH.name {
			beforeRemoval(fn)
			return
		}
		c.On(cephtap.Writes, cephtap.Object(indexShardOID(rec, "k")), cephtap.Calls("bucket_prepare_op")).Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			fn()
		}).Send()
	}
	// write writes attrs to the null version as SetObjectAttrs does for a
	// request that read it now, without a follow of its OLH.
	write := func(ctx context.Context, set map[string][]byte, rm []string) {
		GinkgoHelper()
		st, err := s.ReadOLHHeadForTest(ctx, rec, plainKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(s.SetObjectAttrs(ctx, st, set, rm)).To(Succeed())
	}
	tagged := func(v string) map[string][]byte {
		return map[string][]byte{tags.Attr: encode(tags.Set{Tags: []tags.Tag{{Key: "project", Value: v}}})}
	}
	tag := func(ctx context.Context) {
		GinkgoHelper()
		write(ctx, tagged("x"), nil)
	}
	selfCopy := func(ctx context.Context) {
		GinkgoHelper()
		st, err := s.PrefetchObject(ctx, rec, plainKey)
		Expect(err).NotTo(HaveOccurred())
		_, err = s.CopyObject(ctx, st, rec, plainKey, op.CopyParams{Attrs: attrsWithACL(initiator), ReplaceAttrs: true, Tag: "tx-self"})
		Expect(err).NotTo(HaveOccurred())
	}
	type toucher struct {
		name, body string
		do         func(ctx context.Context)
	}
	touchers := []toucher{ //nolint:ginkgolinter // the specs are generated from it
		{"PutObjectTagging", oldBody, tag},
		{"PutObjectAcl", oldBody, func(ctx context.Context) { write(ctx, attrsWithACL(meta.UserOwner(meta.UserID{ID: "mallory"})), nil) }},
		{"a copy onto itself that keeps its tails", oldBody, selfCopy},
		{"a copy onto itself of a short object", short, selfCopy},
		{"a transition", oldBody, func(ctx context.Context) {
			st, err := s.StatObject(ctx, rec, plainKey)
			Expect(err).NotTo(HaveOccurred())
			own, err := driver.TransitionAttrsForTest(st)
			Expect(err).NotTo(HaveOccurred())
			Expect(s.CopyDataForTest(ctx, st, rec, plainKey, "COLD", own, true)).Error().NotTo(HaveOccurred())
		}},
	}

	request := func(key meta.ObjKey) *op.Request {
		env := s.Env()
		env.Authz = op.OwnerOnly{}
		return &op.Request{Method: http.MethodDelete, Bucket: "b", Object: key, Identity: alice, Env: env, Header: http.Header{}, Query: url.Values{}}
	}
	admin := func() *op.Request {
		u := meta.NewUserInfo()
		u.UserID = meta.UserID{ID: "admin"}
		return &op.Request{Env: s.Env(), Identity: op.Identity{
			User: &u, Owner: meta.UserOwner(u.UserID), OpMask: op.OpTypeAll, Caps: meta.Caps{"buckets": meta.CapAll},
		}}
	}
	deleteObject := func(ctx context.Context, key meta.ObjKey) error { return op.Run(ctx, &op.DeleteObject{}, request(key)) }
	deleteObjects := func(ctx context.Context, key meta.ObjKey) error {
		GinkgoHelper()
		var (
			mu      sync.Mutex
			results []op.DeleteResult
		)
		o := &op.DeleteObjects{
			Parse:  func([]byte) ([]op.DeleteObjectsEntry, error) { return []op.DeleteObjectsEntry{{Key: key}}, nil },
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
		Expect(results).To(HaveLen(1))
		return results[0].Err
	}
	// A way is a request that deletes k. purges says that the bucket goes too.
	type way struct {
		name   string
		purges bool
		run    func(ctx context.Context) error
	}
	ways := []way{ //nolint:ginkgolinter // the specs are generated from it
		{"DeleteObject", false, func(ctx context.Context) error { return deleteObject(ctx, plainKey) }},
		{"DeleteObjects", false, func(ctx context.Context) error { return deleteObjects(ctx, plainKey) }},
		{"the admin API's removal", false, func(ctx context.Context) error {
			rm := op.NewRemoveObjectAdmin()
			rm.Bucket, rm.Object = "b", "k"
			return op.Run(ctx, rm, admin())
		}},
		{"a purge", true, func(ctx context.Context) error {
			rm := op.NewRemoveBucketAdmin()
			rm.Bucket, rm.PurgeObjects = "b", true
			return op.Run(ctx, rm, admin())
		}},
	}

	shard := func() string { return indexShardOID(rec, "k") }
	listed := func(ctx context.Context) []string {
		GinkgoHelper()
		res, err := s.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 100})
		Expect(err).NotTo(HaveOccurred())
		out := []string{}
		for _, e := range res.Entries {
			name := orNull(e.Key.Instance)
			if e.DeleteMarker {
				name += " marker"
			}
			if e.IsLatest {
				name += ", current"
			}
			out = append(out, name)
		}
		return out
	}
	// counted is the objects and bytes the bucket's stats have on k's shard.
	counted := func() (n, size uint64) {
		GinkgoHelper()
		for _, st := range c.Header(rookIndexPool, "", shard()).Stats {
			n, size = n+st.NumEntries, size+st.TotalSize
		}
		return n, size
	}
	// expectDataGone checks that nothing of the null version's data is left but
	// the tails that the garbage collector has, each once.
	expectDataGone := func(ctx context.Context, body string, purged bool) {
		GinkgoHelper()
		if h := c.Object(testDataPool, "", headOID()); h != nil {
			Expect(h.Data).To(BeEmpty(), "the head's data")
			Expect(h.Xattrs).NotTo(HaveKey(meta.AttrManifest))
		}
		queued := chainOIDs(allGCEntries(c))
		Expect(queued).To(HaveLen(len(slices.Compact(slices.Sorted(slices.Values(queued))))), "each tail is queued once")
		if body != short {
			Expect(queued).NotTo(BeEmpty())
		}
		var left []string
		for _, oid := range slices.Concat(poolObjects(ctx, c, testDataPool, ""), poolObjects(ctx, c, coldPool, "")) {
			if oid != headOID() && (purged || oid != rec.Info.Bucket.Marker+"_"+v1.OID()) && !slices.Contains(queued, oid) {
				left = append(left, oid)
			}
		}
		Expect(left).To(BeEmpty(), "data that nothing names")
	}
	// expectRemoved checks that k has the entries want, and v1 alone in the stats
	// when it is below.
	expectRemoved := func(ctx context.Context, k kind, body string, want ...string) {
		GinkgoHelper()
		settle(s)
		expectDataGone(ctx, body, false)
		Expect(listed(ctx)).To(Equal(want))
		n, size := counted()
		if k.below {
			Expect([]uint64{n, size}).To(Equal([]uint64{1, 3}), "the bucket's stats")
			e, _ := c.OLHEntry(rookIndexPool, "", shard(), "k")
			Expect(e.PendingLog).To(BeEmpty(), "the key's log")
			return
		}
		Expect(c.Object(testDataPool, "", headOID())).To(BeNil(), "the head")
		Expect([]uint64{n, size}).To(Equal([]uint64{0, 0}), "the bucket's stats")
	}
	// expectWhole checks that k's null version is stored with body, listed and
	// counted.
	expectWhole := func(ctx context.Context, k kind, body string) {
		GinkgoHelper()
		settle(s)
		st, err := s.StatObject(ctx, rec, plainKey)
		Expect(err).NotTo(HaveOccurred())
		Expect(st.Exists).To(BeTrue(), "it is served")
		var b bytes.Buffer
		Expect(s.ReadStoredForTest(ctx, st, 0, st.Size, &b)).To(Succeed())
		Expect(b.String()).To(Equal(body), "its data")
		queued := chainOIDs(allGCEntries(c))
		for _, oid := range manifestOIDs(st) {
			Expect(queued).NotTo(ContainElement(oid), "a stripe of its queued for the GC")
		}
		want, size := []string{"null, current"}, uint64(len(body))
		if k.below {
			want, size = append(want, "v1"), size+3
		}
		Expect(listed(ctx)).To(Equal(want))
		n, got := counted()
		Expect([]uint64{n, got}).To(Equal([]uint64{uint64(len(want)), size}), "the bucket's stats") //nolint:gosec // a length
	}
	belowOf := func(k kind) []string {
		if k.below {
			return []string{"v1, current"}
		}
		return []string{}
	}

	for _, k := range []kind{unversioned, underOLH} {
		for _, w := range ways {
			if w.purges && k.below {
				continue // a purge of a bucket never versioned stops at a named version
			}
			for _, t := range touchers {
				It(fmt.Sprintf("removes the object that %s wrote meanwhile: %s %s", t.name, w.name, k.name), func(ctx SpecContext) {
					k.seed(ctx, t.body)
					clk.Advance(time.Minute)
					between(k, func() { t.do(ctx) })
					Expect(w.run(ctx)).To(Succeed())
					settle(s)
					if w.purges {
						expectDataGone(ctx, t.body, true)
						Expect(c.Object(testDataPool, "", headOID())).To(BeNil(), "the head")
						return
					}
					expectRemoved(ctx, k, t.body, belowOf(k)...)
				})
			}
		}

		for _, w := range ways[:2] {
			It(fmt.Sprintf("leaves the object that another PUT replaced it by: %s %s", w.name, k.name), func(ctx SpecContext) {
				k.seed(ctx, oldBody)
				clk.Advance(time.Minute)
				sent := c.Record(removals())
				between(k, func() { store(ctx, plainKey, newBody) })
				err := w.run(ctx)
				if w.name == "DeleteObjects" {
					Expect(err).To(MatchError(op.ErrConcurrentModification), "the key's error")
				} else {
					Expect(err).NotTo(HaveOccurred())
				}
				expectWhole(ctx, k, newBody)
				Expect(sent.Ops()).To(HaveLen(1), "it is not tried again")
			})

			It(fmt.Sprintf("answers SlowDown once a tag write came before every round, and keeps the object: %s %s", w.name, k.name), func(ctx SpecContext) {
				k.seed(ctx, oldBody)
				arm := c.On(removals()).Every().Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					tag(ctx)
				}).Send()
				err := w.run(ctx)
				arm.Disarm()
				Expect(err).To(MatchError(op.ErrSlowDown))
				Expect(arm.Hits()).To(Equal(deleteRounds))
				expectWhole(ctx, k, oldBody)
			})
		}

		It("removes the object that a cloud restore wrote back meanwhile under the remote's ETag: "+k.name, func(ctx SpecContext) {
			k.seed(ctx, oldBody)
			beforeRemoval(func() {
				c.Edit(testDataPool, "", headOID(), func(o *cephstate.Object) {
					o.Xattrs[meta.AttrIDTag], o.Xattrs[meta.AttrETag] = []byte("restore"), []byte("the remote's")
					o.Xattrs[meta.AttrRestoreStatus] = []byte{byte(meta.CloudRestored)}
				})
			})
			Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Unjudged: true})).Error().NotTo(HaveOccurred())
			expectRemoved(ctx, k, oldBody, belowOf(k)...)
		})

		It("tries a delete whose caller read no version once: "+k.name, func(ctx SpecContext) {
			k.seed(ctx, oldBody)
			sent := c.Record(cephtap.Writes)
			p := op.DeleteParams{Unjudged: true, Expect: &op.ObjectState{Bucket: rec, Key: plainKey}}
			Expect(s.DeleteObject(ctx, rec, plainKey, p)).Error().To(MatchError(op.ErrConcurrentModification))
			Expect(sent.Ops()).To(BeEmpty())
			expectWhole(ctx, k, oldBody)
		})

		It("tries a delete held to a state once, which its caller judges again: "+k.name, func(ctx SpecContext) {
			k.seed(ctx, oldBody)
			sent := c.Record(removals())
			beforeRemoval(func() { tag(ctx) })
			p := op.DeleteParams{AssertEpoch: c.Object(testDataPool, "", headOID()).Version}
			Expect(s.DeleteObject(ctx, rec, plainKey, p)).Error().To(MatchError(op.ErrConcurrentModification))
			Expect(sent.Ops()).To(HaveLen(1))
			expectWhole(ctx, k, oldBody)
		})

		DescribeTable("judges its conditions again on the head as it is then: "+k.name,
			func(ctx SpecContext, p func(st *op.ObjectState) op.DeleteParams, touch func(ctx context.Context), want error) {
				k.seed(ctx, oldBody)
				st, err := s.StatObject(ctx, rec, plainKey)
				Expect(err).NotTo(HaveOccurred())
				clk.Advance(time.Minute)
				between(k, func() { touch(ctx) })
				_, err = s.DeleteObject(ctx, rec, plainKey, p(st))
				if want != nil {
					Expect(err).To(MatchError(want))
					expectWhole(ctx, k, oldBody)
					return
				}
				Expect(err).NotTo(HaveOccurred())
				expectRemoved(ctx, k, oldBody, belowOf(k)...)
			},
			Entry("the ETag beside a tag write", func(st *op.ObjectState) op.DeleteParams { return op.DeleteParams{Unjudged: true, IfMatch: st.ETag} }, tag, nil),
			Entry("any ETag beside a tag write", func(*op.ObjectState) op.DeleteParams { return op.DeleteParams{Unjudged: true, IfMatch: "*"} }, tag, nil),
			Entry("the size beside a tag write", func(*op.ObjectState) op.DeleteParams {
				return op.DeleteParams{Unjudged: true, IfMatchSize: new(uint64(len(oldBody)))}
			}, tag, nil),
			Entry("the last-modified time beside a tag write", func(st *op.ObjectState) op.DeleteParams {
				return op.DeleteParams{Unjudged: true, IfMatchLastModified: st.Mtime}
			}, tag, nil),
			Entry("the last-modified time beside a copy onto itself", func(st *op.ObjectState) op.DeleteParams {
				return op.DeleteParams{Unjudged: true, IfMatchLastModified: st.Mtime}
			}, selfCopy, op.ErrPreconditionFailed),
			Entry("unmodified since beside a copy onto itself", func(st *op.ObjectState) op.DeleteParams {
				return op.DeleteParams{Unjudged: true, UnmodifiedSince: st.Mtime}
			}, selfCopy, op.ErrPreconditionFailed),
		)
	}

	It("sends one read of the head, one removal and no read of the bucket's record for a delete that nothing races", func(ctx SpecContext) {
		unversioned.seed(ctx, short)
		c.ResetCounters()
		sent := c.Record(func(o cephtap.Op) bool { return o.OID == headOID() || o.OID == shard() })
		Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Unjudged: true})).Error().NotTo(HaveOccurred())
		settle(s)
		Expect(c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(BeZero())
		Expect(sent.Ops()).To(HaveExactElements(
			HaveField("Kind", cephtap.KindRead),
			Satisfy(cephtap.Calls("bucket_prepare_op")),
			Satisfy(cephtap.Calls("obj_remove")),
			Satisfy(cephtap.Calls("bucket_complete_op")),
		))
	})

	// A hold on data that the delete read as a bucket's without versioning or
	// object lock is not among the checks it made.
	DescribeTable("keeps the data on which a hold lands with the bucket's versioning and object lock, set since the delete read its record",
		func(ctx SpecContext, key meta.ObjKey, run func(ctx context.Context, key meta.ObjKey) error, want error, entries []string) {
			unversioned.seed(ctx, oldBody)
			clk.Advance(time.Minute)
			beforeRemoval(func() {
				setFlags(ctx, meta.BucketVersioned|meta.BucketObjLockEnabled)
				write(ctx, map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}, nil)
			})
			err := run(ctx, key)
			if want == nil {
				Expect(err).NotTo(HaveOccurred())
			} else {
				Expect(err).To(MatchError(want))
			}
			settle(s)
			st, err := s.StatObject(ctx, setFlags(ctx, 0), null)
			Expect(err).NotTo(HaveOccurred())
			Expect(st.Exists).To(BeTrue(), "the held version")
			var b bytes.Buffer
			Expect(s.ReadStoredForTest(ctx, st, 0, st.Size, &b)).To(Succeed())
			Expect(b.String()).To(Equal(oldBody), "its data")
			Expect(allGCEntries(c)).To(BeEmpty())
			rec = setFlags(ctx, 0)
			Expect(listed(ctx)).To(HaveLen(len(entries)))
			Expect(listed(ctx)[len(entries)-1]).To(Equal(entries[len(entries)-1]))
		},
		Entry("DeleteObject naming no version writes a delete marker", plainKey, deleteObject, nil, []string{"marker", "null"}),
		Entry("DeleteObjects naming no version does", plainKey, deleteObjects, nil, []string{"marker", "null"}),
		Entry("DeleteObject naming the null version is refused", null, deleteObject, op.ErrAccessDenied, []string{"null, current"}),
		Entry("DeleteObjects naming it is", null, deleteObjects, op.ErrAccessDenied, []string{"null, current"}),
	)

	It("answers SlowDown, and never as if it had removed the object, when the bucket's versioning changes under every round of a delete", func(ctx SpecContext) {
		unversioned.seed(ctx, oldBody)
		flipping, n := false, uint32(0)
		flip := func(ctx context.Context) {
			GinkgoHelper()
			if flipping {
				return // its own reads
			}
			flipping = true
			defer func() { flipping = false }()
			cur, err := s.GetBucketUncached(ctx, "", "b")
			Expect(err).NotTo(HaveOccurred())
			cur.Info.Flags = meta.BucketVersioned | n&1*meta.BucketVersionsSuspended | n>>1&1*meta.BucketMFAEnabled
			n++
			Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())
		}
		records := c.On(cephtap.Reads, cephtap.Object(rec.Info.Bucket.InstanceOID())).Every().Before(func(context.Context, cephtap.Op) {
			defer GinkgoRecover()
			flip(ctx)
		}).Send()
		beforeRemoval(func() { tag(ctx) })
		etag := md5hex(oldBody)
		Expect(op.Run(ctx, &op.DeleteObject{IfMatch: &etag}, request(null))).To(MatchError(op.ErrSlowDown))
		records.Disarm()
		cur, err := s.GetBucketUncached(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		cur.Info.Flags = meta.BucketVersioned
		Expect(s.PutBucketInfo(ctx, cur)).To(Succeed())
		rec = setFlags(ctx, 0)
		expectWhole(ctx, unversioned, oldBody)
	})

	// PutObjectLockConfiguration turns object lock on for a bucket that has
	// versioning already.
	It("keeps a null version on which a hold lands with the object lock of a bucket already versioned", func(ctx SpecContext) {
		unversioned.seed(ctx, oldBody)
		rec = setFlags(ctx, meta.BucketVersioned)
		etag := md5hex(oldBody)
		beforeRemoval(func() {
			setFlags(ctx, meta.BucketObjLockEnabled)
			write(ctx, map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}, nil)
		})
		Expect(op.Run(ctx, &op.DeleteObject{IfMatch: &etag}, request(null))).To(MatchError(op.ErrAccessDenied))
		rec = setFlags(ctx, 0)
		expectWhole(ctx, unversioned, oldBody)
	})

	Describe("on a suspended bucket", func() {
		for _, key := range []meta.ObjKey{plainKey, null} {
			for _, cond := range []string{"no condition", "*", "the ETag"} {
				params := func() op.DeleteParams {
					switch cond {
					case "*":
						return op.DeleteParams{Unjudged: true, IfMatch: "*"}
					case "the ETag":
						return op.DeleteParams{Unjudged: true, IfMatch: md5hex(oldBody)}
					}
					return op.DeleteParams{Unjudged: true}
				}
				what := fmt.Sprintf("a DELETE of %q with %s", orNull(key.Instance), cond)
				if key == plainKey {
					what = "a DELETE naming no version with " + cond
				}
				It("removes the null version beside a tag write that had read it: "+what, func(ctx SpecContext) {
					suspended.seed(ctx, oldBody)
					clk.Advance(time.Minute)
					st, err := s.ReadOLHHeadForTest(ctx, rec, plainKey)
					Expect(err).NotTo(HaveOccurred())
					beforeRemoval(func() { Expect(s.SetObjectAttrs(ctx, st, tagged("x"), nil)).To(Succeed()) })
					Expect(s.DeleteObject(ctx, rec, key, params())).Error().NotTo(HaveOccurred())
					if key == null {
						expectRemoved(ctx, suspended, oldBody, "v1, current")
						return
					}
					expectRemoved(ctx, suspended, oldBody, "null marker, current", "v1")
				})
			}
		}

		for _, key := range []meta.ObjKey{plainKey, null} {
			It(fmt.Sprintf("answers SlowDown once a tag write came before every round of a DELETE of %q with a condition, and keeps the version", key.Instance), func(ctx SpecContext) {
				suspended.seed(ctx, oldBody)
				arm := c.On(removals()).Every().Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					tag(ctx)
				}).Send()
				_, err := s.DeleteObject(ctx, rec, key, op.DeleteParams{Unjudged: true, IfMatch: md5hex(oldBody)})
				arm.Disarm()
				Expect(err).To(MatchError(op.ErrSlowDown))
				Expect(arm.Hits()).To(Equal(deleteRounds))
				expectWhole(ctx, suspended, oldBody)
			})
		}

		for _, key := range []meta.ObjKey{plainKey, null} {
			It(fmt.Sprintf("leaves the data of another PUT that lands before the unlink of a DELETE of %q with a condition", key.Instance), func(ctx SpecContext) {
				suspended.seed(ctx, oldBody)
				clk.Advance(time.Minute)
				method := "bucket_unlink_instance"
				if key == plainKey {
					method = "bucket_link_olh"
				}
				c.On(cephtap.Writes, cephtap.Object(shard()), cephtap.Calls(method)).Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					store(ctx, plainKey, newBody)
				}).Send()
				// The size is a condition that the other PUT's data meets too.
				Expect(newBody).To(HaveLen(len(oldBody)))
				Expect(s.DeleteObject(ctx, rec, key, op.DeleteParams{Unjudged: true, IfMatchSize: new(uint64(len(oldBody)))})).Error().To(MatchError(op.ErrConcurrentModification))
				expectWhole(ctx, suspended, newBody)
			})
		}

		// The delete reads the version's index entry, then the head it judges, and
		// then the head its unlink is prepared on.
		headRead := func(n int, fn func()) {
			GinkgoHelper()
			c.On(cephtap.Reads, cephtap.Object(headOID())).Skip(n).Before(func(context.Context, cephtap.Op) {
				defer GinkgoRecover()
				fn()
			}).Send()
		}
		It(`leaves the data of another PUT that lands between a DELETE of "null" with a condition reading the version's entry and its head`, func(ctx SpecContext) {
			suspended.seed(ctx, oldBody)
			clk.Advance(time.Minute)
			headRead(0, func() { store(ctx, plainKey, newBody) })
			Expect(s.DeleteObject(ctx, rec, null, op.DeleteParams{Unjudged: true, IfMatch: md5hex(oldBody)})).Error().To(MatchError(op.ErrConcurrentModification))
			expectWhole(ctx, suspended, newBody)
		})

		It(`removes the null version beside a tag write that lands once a DELETE of "null" with a condition judged its head`, func(ctx SpecContext) {
			suspended.seed(ctx, oldBody)
			clk.Advance(time.Minute)
			headRead(1, func() { tag(ctx) })
			Expect(s.DeleteObject(ctx, rec, null, op.DeleteParams{Unjudged: true, IfMatch: md5hex(oldBody)})).Error().NotTo(HaveOccurred())
			expectRemoved(ctx, suspended, oldBody, "v1, current")
		})

		// The write has one mtime for its head and its index entry, and its ETag
		// is the version's.
		It(`is overtaken by a PUT of the same bytes that takes the version's entry once a DELETE of "null" by its time judged the head`, func(ctx SpecContext) {
			suspended.seed(ctx, oldBody)
			st, err := s.StatObject(ctx, rec, null)
			Expect(err).NotTo(HaveOccurred())
			clk.Advance(time.Minute)
			links := c.On(cephtap.Writes, cephtap.Object(shard()), cephtap.Calls("bucket_link_olh")).Hold()
			done := make(chan struct{})
			headRead(0, func() {
				go func() {
					defer GinkgoRecover()
					defer close(done)
					store(ctx, plainKey, oldBody)
				}()
				link := links.Next(ctx)
				c.On(cephtap.Reads, cephtap.Object(shard())).Before(func(context.Context, cephtap.Op) {
					link.Send()
					<-done
				}).Send()
			})
			Expect(s.DeleteObject(ctx, rec, null, op.DeleteParams{Unjudged: true, IfMatchLastModified: st.Mtime})).Error().To(MatchError(op.ErrConcurrentModification))
			links.Open()
			<-done
			expectWhole(ctx, suspended, oldBody)
		})

		It(`is overtaken by a delete that took the head's data and not yet the version's entry, before a DELETE of "null" with a condition judged its head`, func(ctx SpecContext) {
			suspended.seed(ctx, oldBody)
			ends := c.On(cephtap.Writes, cephtap.Object(shard()), cephtap.Calls("bucket_complete_op")).Hold()
			done := make(chan struct{})
			headRead(0, func() {
				go func() {
					defer GinkgoRecover()
					defer close(done)
					Expect(s.DeleteObject(ctx, rec, null, op.DeleteParams{Unjudged: true})).Error().NotTo(HaveOccurred())
				}()
				ends.Next(ctx)
			})
			Expect(s.DeleteObject(ctx, rec, null, op.DeleteParams{Unjudged: true, IfMatch: md5hex(oldBody)})).Error().To(MatchError(op.ErrConcurrentModification))
			ends.Open()
			<-done
			expectRemoved(ctx, suspended, oldBody, "v1, current")
		})

		mark := func(ctx context.Context) {
			GinkgoHelper()
			clk.Advance(time.Second)
			Expect(s.DeleteObject(ctx, rec, plainKey, op.DeleteParams{Unjudged: true})).Error().NotTo(HaveOccurred())
		}
		for _, way := range []struct {
			name string
			run  func(ctx context.Context) error
		}{
			{"a request's delete", func(ctx context.Context) error { return deleteObject(ctx, null) }},
			{"a delete that nothing judges", func(ctx context.Context) error {
				_, err := s.DeleteObject(ctx, rec, null, op.DeleteParams{Unjudged: true})
				return err
			}},
		} {
			It("answers SlowDown when another null delete marker takes the place of the one read before every unlink: "+way.name, func(ctx SpecContext) {
				suspended.seed(ctx, short)
				mark(ctx)
				arm := c.On(cephtap.Writes, cephtap.Object(shard()), cephtap.Calls("bucket_unlink_instance")).Every().Before(func(context.Context, cephtap.Op) {
					defer GinkgoRecover()
					mark(ctx)
				}).Send()
				err := way.run(ctx)
				arm.Disarm()
				Expect(err).To(MatchError(op.ErrSlowDown))
				Expect(arm.Hits()).To(Equal(deleteRounds))
				settle(s)
				Expect(listed(ctx)).To(Equal([]string{"null marker, current", "v1"}))
			})
		}

		It("tries a delete held to a state once, which its caller judges again", func(ctx SpecContext) {
			suspended.seed(ctx, oldBody)
			st, err := s.ReadOLHHeadForTest(ctx, rec, plainKey)
			Expect(err).NotTo(HaveOccurred())
			sent := c.Record(removals())
			beforeRemoval(func() { tag(ctx) })
			c.ResetCounters()
			Expect(s.DeleteObject(ctx, rec, null, op.DeleteParams{Expect: st})).Error().To(MatchError(op.ErrConcurrentModification))
			Expect(sent.Ops()).To(HaveLen(1))
			Expect(c.Reads(rookMetaPool, rookRoot, rec.Info.Bucket.InstanceOID())).To(Equal(1), "no second round")
			expectWhole(ctx, suspended, oldBody)
		})

		It("answers SlowDown after a null PUT that stopped, with the version its condition passed on current, and goes through once the PUT's pending attr expired", func(ctx SpecContext) {
			rec = setFlags(ctx, meta.BucketVersioned)
			put(ctx, v1, "one")
			clk.Advance(time.Second)
			rec = setFlags(ctx, meta.BucketVersionsSuspended)
			links := c.On(cephtap.Writes, cephtap.Calls("bucket_link_olh")).Every().Refuse(cephtap.ETIMEDOUT)
			Expect(s.PutObject(ctx, rec, plainKey, strings.NewReader(short), op.PutParams{Attrs: attrsWithACL(initiator), Size: int64(len(short))})).Error().To(HaveOccurred())
			links.Disarm()
			Expect(links.Hits()).To(BeNumerically(">", 0))
			settle(s)
			etag := md5hex("one")
			del := func() error { return op.Run(ctx, &op.DeleteObject{IfMatch: &etag}, request(plainKey)) }
			Expect(del()).To(MatchError(op.ErrSlowDown))
			settle(s)
			Expect(listed(ctx)).To(ContainElement("v1, current"))
			clk.Advance(2 * pending)
			Expect(del()).To(Succeed())
			settle(s)
			Expect(listed(ctx)).To(Equal([]string{"null marker, current", "v1"}))
		})
	})

	It("is not tried again for lifecycle, whose rule chose the object by a tag it no longer has", func(ctx SpecContext) {
		rule := expireRule("tagged", "")
		rule.Filter.Tags = tags.Set{Tags: []tags.Tag{{Key: "project", Value: "x"}}}
		Expect(s.PutBucketAttrs(ctx, rec, map[string][]byte{op.AttrLC: lcAttr(rule)}, nil)).To(Succeed())
		var err error
		rec, err = s.GetBucket(ctx, "", "b")
		Expect(err).NotTo(HaveOccurred())
		Expect(s.SetEntry(ctx, rec)).To(Succeed())
		unversioned.seed(ctx, oldBody)
		tag(ctx)
		settle(s)
		clk.Advance(2 * day)
		h, notes := s.LCHarnessForTest(clk.Now), &lifecyclefakes.FakeNotifier{}
		h.SetNotifier(notes)
		sent := c.Record(removals())
		beforeRemoval(func() { write(ctx, nil, []string{tags.Attr}) })
		h.Pass(ctx)
		Expect(sent.Ops()).To(HaveLen(1))
		Expect(notes.NotifyCallCount()).To(BeZero())
		expectWhole(ctx, unversioned, oldBody)
	})
})
