//go:build integration

package driver_test

import (
	"bytes"
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephstate"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// linkOpTag is the op tag of the bucket_link_olh w sends.
func linkOpTag(w written) string {
	GinkgoHelper()
	for _, st := range w.Steps() {
		if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_link_olh" {
			d := denc.NewDecoder(x.In)
			l := rgwcls.DecodeLinkOLHOp(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			return l.OpTag
		}
	}
	Fail("the write sends no bucket_link_olh")
	return ""
}

// writesDataOp matches the write of an object's data, as a head write is and no
// OLH step.
func writesDataOp(o cephtap.Op) bool { return o.Write != nil && writesData(o.Write) }

var _ = Describe("a versioned PutObject", cephtest.CheckCluster, func() {
	var (
		c      *site
		s      *driver.Store
		rec    *op.BucketRecord
		clock  atomic.Int64
		shard  string
		olhOID string
		attrs  map[string][]byte
	)
	now := func() time.Time { return time.Unix(0, clock.Load()).UTC() }
	version := func(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }
	open := func(ctx context.Context) {
		GinkgoHelper()
		var err error
		s, err = openOn(ctx, c, nil, driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		driver.SetClock(s, now)
		s.SetReshardWaitForTest(0)
		driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error { return nil })
	}
	BeforeEach(func(ctx SpecContext) {
		clock.Store(time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC).UnixNano())
		c = newPutSite(ctx)
		open(ctx)
		rec = testBucket(putBucketID, 11)
		rec.Info.Flags |= meta.BucketVersioned
		seedShards(c, rec)
		seedRecordInstance(c, rec)
		shard = indexShardOID(rec, "k")
		olhOID = olhHeadOID(version(""))
		attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	})
	AfterEach(func() { settle(s) })

	// radosgw starts one on the site, with rgw-go's clock at the real time.
	radosgw := func(ctx context.Context) *kRadosgw {
		GinkgoHelper()
		clock.Store(time.Now().UnixNano())
		return startKRadosgw(ctx, c, rec)
	}

	putBytes := func(ctx context.Context, instance string, body []byte, p op.PutParams) (*op.PutResult, error) {
		if p.Attrs == nil {
			p.Attrs = attrs
		}
		p.Size = int64(len(body))
		if p.Tag == "" {
			p.Tag = "tag-" + instance
		}
		return s.PutObject(ctx, rec, version(instance), bytes.NewReader(body), p)
	}
	put := func(ctx context.Context, instance, body string, p op.PutParams) (*op.PutResult, error) {
		return putBytes(ctx, instance, []byte(body), p)
	}
	mustPut := func(ctx context.Context, instance, body string) {
		GinkgoHelper()
		_, err := put(ctx, instance, body, op.PutParams{})
		Expect(err).NotTo(HaveOccurred(), "the put of version %q", instance)
	}
	marker := func(ctx context.Context, instance string) {
		GinkgoHelper()
		link := driver.OLHLink{DeleteMarker: true, Meta: rgwcls.DirEntryMeta{Owner: "alice", Mtime: now()}}
		Expect(s.SetOLHForTest(ctx, rec, version(instance), link)).To(Succeed())
	}
	suspend := func() { rec.Info.Flags |= meta.BucketVersionsSuspended }

	olhHead := func() *cephstate.Object { return c.Object(testDataPool, "", olhOID) }
	versionHead := func(instance string) *cephstate.Object {
		return c.Object(testDataPool, "", instanceHeadOID(version(instance)))
	}
	target := func() meta.OLHInfo {
		GinkgoHelper()
		o := olhHead()
		Expect(o).NotTo(BeNil(), "the OLH head")
		d := denc.NewDecoder(o.Xattrs[meta.AttrOLHInfo])
		info := meta.DecodeOLHInfo(d)
		Expect(d.Err()).NotTo(HaveOccurred(), "the OLH head's olh.info")
		return info
	}
	pending := func() []string {
		var out []string
		for name := range olhHead().Xattrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
				out = append(out, name)
			}
		}
		return out
	}
	listed := func() []string {
		var out []string
		for _, en := range c.ListEntries(rookIndexPool, "", shard, "k") {
			out = append(out, en.Key.Instance)
		}
		return out
	}
	instanceEntry := func(instance string) (rgwcls.DirEntry, bool) {
		return c.InstanceEntry(rookIndexPool, "", shard, rgwcls.ObjKey{Name: "k", Instance: instance})
	}
	olhEntry := func() rgwcls.OLHEntry {
		GinkgoHelper()
		e, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
		Expect(ok).To(BeTrue(), "the OLH entry of k")
		return e
	}
	// shardWrites are the write ops on k's shard that call method.
	shardWrites := func(method string) []cephstate.Sent {
		var out []cephstate.Sent
		for _, w := range c.WritesTo(rookIndexPool, "", shard) {
			if callsMethod(w.Steps(), method) {
				out = append(out, w)
			}
		}
		return out
	}
	links := func() int { return len(shardWrites("bucket_link_olh")) }
	completion := func(i int) rgwcls.CompleteOp {
		GinkgoHelper()
		ws := shardWrites("bucket_complete_op")
		Expect(len(ws)).To(BeNumerically(">", i), "completion %d", i)
		at := slices.IndexFunc(ws[i].Steps(), func(st radosclient.Step) bool { // behind what the op compares
			x, ok := st.(*radosclient.ExecStep)
			return ok && x.Method == "bucket_complete_op"
		})
		return execIn(ws[i], at, "bucket_complete_op", rgwcls.DecodeCompleteOp)
	}
	// gone checks that version instance has no head and is not listed.
	gone := func(instance string) {
		GinkgoHelper()
		settle(s)
		Expect(versionHead(instance)).To(BeNil(), "the head of version %q", instance)
		Expect(listed()).NotTo(ContainElement(instance), "the list entry of version %q", instance)
	}

	// refuseLink has the class answer the next link of version instance ENOENT
	// with the version's entry in place when rgw-go looks for it: the entry is
	// gone as the link runs, and there again before the answer.
	refuseLink := func(instance string) {
		key := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: instance}, false)
		var en rgwcls.DirEntry
		c.On(cephtap.Calls("bucket_link_olh")).
			Before(func(context.Context, cephtap.Op) {
				var ok bool
				en, ok = instanceEntry(instance)
				Expect(ok).To(BeTrue())
				c.RemoveEntry(rookIndexPool, "", shard, key)
			}).
			After(func(_ context.Context, o cephtap.Op) {
				Expect(o.Err).To(MatchError(radosclient.ErrNotFound))
				c.PutEntry(rookIndexPool, "", shard, key, en)
			}).Send()
	}

	noVersion := func(context.Context) {}
	current := func(ctx context.Context) { mustPut(ctx, "v1", "one") }
	currentMarker := func(ctx context.Context) {
		mustPut(ctx, "v1", "one")
		marker(ctx, "dm")
	}
	overAnother := func(ctx context.Context) {
		mustPut(ctx, "v1", "one")
		mustPut(ctx, "v2", "two")
	}
	suspendedCurrent := func(ctx context.Context) {
		current(ctx)
		suspend()
	}
	suspendedMarker := func(ctx context.Context) {
		currentMarker(ctx)
		suspend()
	}

	Describe("on a bucket whose versioning is enabled", func() {
		It("writes a new key's version at its instance and links it at epoch 2 under a new OLH", func(ctx SpecContext) {
			res, err := put(ctx, "v1", "one", op.PutParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(s.PendingCompletionsForTest()).To(BeZero(), "the completion was awaited, not queued")

			head := versionHead("v1")
			Expect(head).NotTo(BeNil(), "the version's head at its instance's oid")
			Expect(head.Data).To(Equal([]byte("one")))
			Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrIDTag, []byte("tag-v1\x00")))
			Expect(head.Xattrs).NotTo(HaveKey(meta.AttrOLHVer))
			Expect(res.Epoch).To(Equal(head.Version))

			en, ok := instanceEntry("v1")
			Expect(ok).To(BeTrue(), "the instance entry")
			Expect([]any{en.Exists, en.Flags, en.VersionedEpoch, en.Meta.ETag, en.Tag}).
				To(Equal([]any{true, rgwcls.FlagVer | rgwcls.FlagCurrent, uint64(2), md5hex("one"), "tag-v1"}))
			Expect(listed()).To(Equal([]string{"v1"}), "the list entry")
			plain, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeTrue())
			Expect(plain.Flags).To(Equal(rgwcls.FlagVerMarker), "a version marker at the plain name")
			oe := olhEntry()
			Expect([]any{oe.Key, oe.Epoch, oe.Exists, oe.DeleteMarker}).To(Equal([]any{rgwcls.ObjKey{Name: "k", Instance: "v1"}, uint64(2), true, false}))
			Expect(oe.PendingLog).To(BeEmpty(), "the log is trimmed")

			olh := olhHead()
			Expect(olh.Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("2")))
			Expect(olh.Xattrs).To(HaveKeyWithValue(meta.AttrOLHIDTag, []byte(oe.Tag)))
			Expect(olh.Xattrs).To(HaveKey(meta.AttrIDTag))
			Expect(target()).To(Equal(meta.OLHInfo{Target: meta.Obj{Bucket: rec.Info.Bucket, Key: version("v1")}}))
			Expect(pending()).To(BeEmpty())

			prep := execIn(shardWrites("bucket_prepare_op")[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
			Expect([]any{prep.Key, prep.BILogFlags}).To(Equal([]any{rgwcls.ObjKey{Name: "k", Instance: "v1"}, prepareFlags(rgwcls.BILogFlagVersionedOp)}))
			comp := completion(0)
			Expect([]any{comp.Key, comp.BILogFlags}).To(Equal([]any{rgwcls.ObjKey{Name: "k", Instance: "v1"}, rgwcls.BILogFlagVersionedOp}))
		})

		It("links an overwrite at epoch 3 and demotes the version it replaces", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			mustPut(ctx, "v2", "two")
			first, _ := instanceEntry("v1")
			second, _ := instanceEntry("v2")
			Expect([]any{first.Flags, first.VersionedEpoch}).To(Equal([]any{rgwcls.FlagVer, uint64(2)}), "the first demoted")
			Expect([]any{second.Flags, second.VersionedEpoch}).To(Equal([]any{rgwcls.FlagVer | rgwcls.FlagCurrent, uint64(3)}))
			Expect(listed()).To(Equal([]string{"v2", "v1"}))
			Expect(olhHead().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
			Expect(target().Target.Key).To(Equal(version("v2")))
			Expect(versionHead("v1").Data).To(Equal([]byte("one")), "an overwrite keeps the version it replaces")
		})

		It("makes a pre-versioning object the null version at epoch 1, its head keeping its data", func(ctx SpecContext) {
			plain := testBucket(putBucketID, 11)
			_, err := s.PutObject(ctx, plain, version(""), strings.NewReader("old"), op.PutParams{Attrs: attrs, Size: 3, Tag: "tag-old"})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			mustPut(ctx, "v1", "one")

			null, ok := instanceEntry("")
			Expect(ok).To(BeTrue(), "the null version's instance entry")
			Expect([]any{null.Flags, null.VersionedEpoch, null.Meta.ETag}).To(Equal([]any{rgwcls.FlagVer, uint64(1), md5hex("old")}))
			Expect(listed()).To(Equal([]string{"v1", ""}))
			marker, _ := c.Entry(rookIndexPool, "", shard, "k")
			Expect(marker.Flags).To(Equal(rgwcls.FlagVerMarker), "a version marker at the plain name")
			head := olhHead()
			Expect(head.Data).To(Equal([]byte("old")), "the head keeps the null version's data")
			Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrETag, []byte(md5hex("old"))))
			Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("2")))
			Expect(head.Xattrs).To(HaveKey(meta.AttrOLHIDTag))
			Expect(target().Target.Key).To(Equal(version("v1")))
		})

		It("links an explicit epoch below the current one as a noncurrent version", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			mustPut(ctx, "v2", "two")
			_, err := s.PutObjectAtEpochForTest(ctx, rec, version("v0"), strings.NewReader("zero"),
				op.PutParams{Attrs: attrs, Size: 4, Tag: "tag-v0"}, 2)
			Expect(err).NotTo(HaveOccurred())
			en, ok := instanceEntry("v0")
			Expect(ok).To(BeTrue())
			Expect([]any{en.Flags, en.VersionedEpoch}).To(Equal([]any{rgwcls.FlagVer, uint64(2)}))
			Expect(listed()).To(ConsistOf("v2", "v1", "v0"))
			Expect(target().Target.Key).To(Equal(version("v2")), "the current version stays")
			Expect(olhHead().Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
			Expect(olhEntry().Epoch).To(BeEquivalentTo(3))
			Expect(pending()).To(BeEmpty(), "a link that logs nothing leaves no pending attr")
		})

		It("rewrites a version's head without OLH attrs a radosgw copy of a null version left on it", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			for _, n := range []string{meta.AttrOLHIDTag, meta.AttrOLHInfo, meta.AttrOLHVer} {
				c.Edit(testDataPool, "", instanceHeadOID(version("v1")), func(o *cephstate.Object) { o.Xattrs[n] = []byte("copied") })
			}
			_, err := put(ctx, "v1", "two", op.PutParams{Tag: "tag-again"})
			Expect(err).NotTo(HaveOccurred())
			head := versionHead("v1")
			Expect(head.Data).To(Equal([]byte("two")))
			for name := range head.Xattrs {
				Expect(name).NotTo(HavePrefix(meta.AttrOLHPrefix), "only a reset of the OLH head keeps its OLH attrs")
			}
			Expect(target().Target.Key).To(Equal(version("v1")))
		})

		It("links a write without an instance as the null version", func(ctx SpecContext) {
			_, err := put(ctx, "", "null", op.PutParams{})
			Expect(err).NotTo(HaveOccurred())
			Expect(links()).To(Equal(1), "versioning_enabled makes it a versioned op")
			Expect(olhHead().Data).To(Equal([]byte("null")))
			Expect(olhHead().Xattrs).To(HaveKey(meta.AttrOLHVer))
			Expect(target().Target.Key).To(Equal(version("")))
			Expect(listed()).To(Equal([]string{""}))
		})

		It("answers an If-Match write 412 when the version it matched is removed between its init and its link", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			c.AfterWrite(testDataPool, "", olhOID, func() {
				c.AfterWrite(testDataPool, "", olhOID, nil)
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v1"), driver.OLHUnlink{})).To(Succeed())
			})
			_, err := put(ctx, "v2", "two", op.PutParams{IfMatch: md5hex("one")})
			Expect(err).To(MatchError(op.ErrPreconditionFailed))
			gone("v2")
			Expect(listed()).To(BeEmpty())
		})

		It("answers an If-None-Match write of an ETag 412 when the version it passed is removed between its init and its link, and shows one with that ETag", func(ctx SpecContext) {
			overAnother(ctx)
			c.AfterWrite(testDataPool, "", olhOID, func() {
				c.AfterWrite(testDataPool, "", olhOID, nil)
				Expect(s.UnlinkObjInstanceForTest(ctx, rec, version("v2"), driver.OLHUnlink{})).To(Succeed())
			})
			_, err := put(ctx, "v3", "three", op.PutParams{IfNoneMatch: md5hex("one")})
			Expect(err).To(MatchError(op.ErrPreconditionFailed))
			gone("v3")
			Expect(listed()).To(Equal([]string{"v1"}))
		})

		// The class's link_olh refuses a version whose instance entry is gone
		// with ENOENT
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L1668-L1688 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L1809-L1829 at v20.2.4).
		Describe("when the class refuses its link for a version whose entry is gone", func() {
			big := func() []byte { return bytes.Repeat([]byte("t"), 6<<20) }
			// v2Tail is the tail stripe of v2's 6 MiB body, in the shadow
			// namespace under v2's instance.
			const v2Tail = putBucketID + "__shadow:v2_." + secondPrefix + "_1"

			It("answers success when a delete of its version took it first, the version gone and its tails queued once, by the delete", func(ctx SpecContext) {
				mustPut(ctx, "v1", "one")
				s.SetRandForTest(fixedRand(secondPrefix))
				afterOLHInit(c, olhOID, func() {
					_, err := s.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred(), "the delete of v2, completed and not yet linked")
				})
				res, err := putBytes(ctx, "v2", big(), op.PutParams{})
				Expect(err).NotTo(HaveOccurred())
				// PutObject's op names the version from the key it wrote
				// (ResponseVersionID), v2 here.
				Expect([]any{res.ETag, res.Version}).To(Equal([]any{md5hex(big()), ""}), "the write's answer")
				settle(s)
				Expect(versionHead("v2")).To(BeNil())
				_, ok := instanceEntry("v2")
				Expect(ok).To(BeFalse(), "v2's instance entry")
				st, err := s.StatObject(ctx, rec, version("v2"))
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeFalse(), "a read of v2 by its id")
				Expect(listed()).To(Equal([]string{"v1"}))
				Expect(target().Target.Key).To(Equal(version("v1")), "the OLH names v1, current again")
				Expect(pending()).To(BeEmpty())
				Expect(chainOIDs(allGCEntries(c))).To(ConsistOf(v2Tail), "v2's tail, queued by the delete's removal and by nothing else")
			})

			It("answers NoSuchKey when the class's ENOENT comes with the version's entry in place, though its head is gone", func(ctx SpecContext) {
				mustPut(ctx, "v1", "one")
				afterOLHInit(c, olhOID, func() {
					c.Remove(testDataPool, "", instanceHeadOID(version("v2")))
					refuseLink("v2")
				})
				_, err := put(ctx, "v2", "two", op.PutParams{})
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				settle(s)
				Expect(listed()).To(Equal([]string{"v1"}))
				Expect(target().Target.Key).To(Equal(version("v1")))
			})

			It("answers NoSuchKey and removes the version when its entry is gone but its head still holds the write", func(ctx SpecContext) {
				mustPut(ctx, "v1", "one")
				s.SetRandForTest(fixedRand(secondPrefix))
				afterOLHInit(c, olhOID, func() {
					c.RemoveEntry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k", Instance: "v2"}, false))
				})
				_, err := putBytes(ctx, "v2", big(), op.PutParams{})
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				settle(s)
				Expect(versionHead("v2")).To(BeNil(), "removed as any version whose link the class refused")
				Expect(chainOIDs(allGCEntries(c))).To(ConsistOf(v2Tail), "its tail, queued by that removal")
				Expect(target().Target.Key).To(Equal(version("v1")))
			})

			It("answers a conditional write's link NoSuchKey when a delete took its version first, as its condition holds only for a link that lands", func(ctx SpecContext) {
				mustPut(ctx, "v1", "one")
				afterOLHInit(c, olhOID, func() {
					_, err := s.DeleteObject(ctx, rec, version("v2"), op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				})
				_, err := put(ctx, "v2", "two", op.PutParams{IfMatch: md5hex("one")})
				Expect(err).To(MatchError(op.ErrNoSuchKey))
				gone("v2")
				Expect(target().Target.Key).To(Equal(version("v1")))
			})
		})

		It("never links before its completion's reply", func(ctx SpecContext) {
			arrived, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			releaseAll := func() { once.Do(func() { close(release) }) }
			DeferCleanup(releaseAll)
			c.On(cephtap.Calls("bucket_complete_op")).After(func(context.Context, cephtap.Op) {
				close(arrived)
				<-release
			}).Send()
			done := make(chan error, 1)
			go func() {
				_, err := put(ctx, "v1", "one", op.PutParams{})
				done <- err
			}()
			Eventually(arrived).WithTimeout(30 * time.Second).Should(BeClosed())
			en, ok := instanceEntry("v1")
			Expect([]any{ok, en.Exists}).To(Equal([]any{true, true}), "the completion landed")
			Consistently(links).WithTimeout(100*time.Millisecond).WithPolling(5*time.Millisecond).Should(BeZero(),
				"no link reaches the shard while the completion's reply is held")
			releaseAll()
			Eventually(done).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
			Expect(links()).To(Equal(1))
			Expect(target().Target.Key).To(Equal(version("v1")))
		})
	})

	Describe("on a bucket whose versioning is suspended", func() {
		It("writes the null version over the key's OLH head, its old data's tails to the GC", func(ctx SpecContext) {
			s.SetRandForTest(fixedRand(putPrefix))
			plain := testBucket(putBucketID, 11)
			old := bytes.Repeat([]byte("n"), 6<<20)
			_, err := s.PutObject(ctx, plain, version(""), bytes.NewReader(old), op.PutParams{Attrs: attrs, Size: int64(len(old)), Tag: "tag-old"})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			mustPut(ctx, "v1", "one")
			suspend()
			idTag, olhTag := olhHead().Xattrs[meta.AttrIDTag], olhHead().Xattrs[meta.AttrOLHIDTag]
			s.SetRandForTest(fixedRand(secondPrefix))
			c.ResetCounters()

			_, err = put(ctx, "", "new", op.PutParams{Tag: "tag-null"})
			Expect(err).NotTo(HaveOccurred())

			head := olhHead()
			Expect(head.Data).To(Equal([]byte("new")))
			Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrIDTag, []byte("tag-null\x00")))
			Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrOLHIDTag, olhTag), "the reset keeps the OLH attrs")
			Expect(head.Xattrs).To(HaveKeyWithValue(meta.AttrOLHVer, []byte("3")))
			Expect(target().Target.Key).To(Equal(version("")), "the null version is current")
			Expect(pending()).To(BeEmpty())
			var headWrite cephstate.Sent
			for _, w := range c.WritesTo(testDataPool, "", olhOID) {
				if slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool { _, ok := st.(*radosclient.WriteFullStep); return ok }) {
					headWrite = w
				}
			}
			Expect(headWrite.Steps()).To(ContainElement(&radosclient.CmpXattrStep{Name: meta.AttrIDTag, Op: radosclient.CmpEQ, Value: idTag}),
				"an instance-less write is guarded on the tag it read")
			Expect(headWrite.Steps()).To(ContainElement(&radosclient.SetXattrStep{Name: meta.AttrOLHIDTag, Value: olhTag}),
				"the OLH tag it read is set again")

			null, _ := instanceEntry("")
			v1, _ := instanceEntry("v1")
			Expect([]any{null.Flags, null.VersionedEpoch, null.Meta.ETag}).To(Equal([]any{rgwcls.FlagVer | rgwcls.FlagCurrent, uint64(3), md5hex("new")}))
			Expect([]any{v1.Flags, v1.VersionedEpoch}).To(Equal([]any{rgwcls.FlagVer, uint64(2)}))
			Expect(listed()).To(Equal([]string{"", "v1"}))

			entries := c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", driver.GCShardForTest(s, "tag-old\x00")))
			Expect(entries).To(HaveLen(1), "the old null data's tails")
			Expect(entries[0].Chain).To(Equal([]rgwcls.GCObj{{Pool: c.Place(testDataPool, "").String(), Key: rgwcls.ObjKey{Name: tailOID(putPrefix, 1)}}}))

			prep := execIn(shardWrites("bucket_prepare_op")[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
			Expect(prep.BILogFlags).To(BeZero(), "prepared on the assume-no-entry pass, which reads no head")
			Expect(completion(0).BILogFlags).To(Equal(rgwcls.BILogFlagVersionedOp), "the guarded pass read an OLH head")
		})

		// Each interlopes and returns the version its link makes current.
		rgwLinks := func(ctx context.Context, theirs *kRadosgw) string { return theirs.mustPut(ctx) }
		rgwLinksUnreplayed := func(ctx context.Context, _ *kRadosgw) string {
			rw := newRGWWriter(c, s, rec, cephlink.Release(), "rgw")
			for _, step := range []func(context.Context){rw.Prepare, rw.HeadWrite, rw.Complete, rw.ReadHead, rw.InitRetrying, rw.Link} {
				step(ctx)
			}
			return "rgw"
		}
		anotherMarker := func(ctx context.Context, _ *kRadosgw) string {
			marker(ctx, "dm2")
			return "dm2"
		}
		DescribeTable("checks a conditional null write again when another writer changes the key before its head write, which carries its init",
			func(ctx SpecContext, interlope func(context.Context, *kRadosgw) string, want error) {
				theirs, current := radosgw(ctx), ""
				mustPut(ctx, "v1", "one")
				marker(ctx, "dm")
				suspend()
				c.On(writesDataOp).Before(func(context.Context, cephtap.Op) {
					current = interlope(ctx, theirs)
				}).Send()
				_, err := put(ctx, "", "new", op.PutParams{Tag: "tag-null", IfNoneMatch: "*"})
				settle(s)
				if want == nil {
					current = ""
				}
				Expect(target().Target.Key).To(Equal(version(current)))
				Expect(pending()).To(BeEmpty(), "no modification is left pending")
				if want == nil {
					Expect(err).NotTo(HaveOccurred())
					Expect(olhHead().Data).To(Equal([]byte("new")))
					return
				}
				Expect(err).To(MatchError(want))
				Expect(olhHead().Data).To(BeEmpty(), "the head keeps its data")
				_, ok := instanceEntry("")
				Expect(ok).To(BeFalse(), "the null version's prepared entry is canceled")
			},
			Entry("412 after a radosgw writer's link it replayed", rgwLinks, op.ErrPreconditionFailed),
			Entry("412 after a radosgw writer's link it has not replayed, whose pending attr refuses the head write and which the next check's follow replays",
				rgwLinksUnreplayed, op.ErrPreconditionFailed),
			Entry("success after another delete marker's link, which leaves the condition holding", anotherMarker, nil),
		)

		DescribeTable("serializes two conditional null writes: the second waits out the first's modification and answers 412",
			func(ctx SpecContext, setup func(context.Context), ifMatch, ifNoneMatch string) {
				setup(ctx)
				suspend()
				bWaiting, aDone, bDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var waiting, finished sync.Once
				finishA := func() { finished.Do(func() { close(aDone) }) }
				DeferCleanup(finishA)
				var backoffs atomic.Int32
				driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
					backoffs.Add(1)
					waiting.Do(func() { close(bWaiting) })
					<-aDone
					return nil
				})
				params := func(tag string) op.PutParams {
					return op.PutParams{Tag: tag, IfMatch: ifMatch, IfNoneMatch: ifNoneMatch}
				}
				var bErr error
				c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
					go func() {
						defer close(bDone)
						_, bErr = put(ctx, "", "bbb", params("tag-b"))
					}()
					select {
					case <-bWaiting:
					case <-bDone:
					}
				}).Send()
				_, aErr := put(ctx, "", "aaa", params("tag-a"))
				finishA()
				Eventually(bDone).WithTimeout(30 * time.Second).Should(BeClosed())
				Expect([]error{aErr, bErr}).NotTo(Equal([]error{nil, nil}), "at most one of the two writes succeeds")
				Expect(aErr).NotTo(HaveOccurred(), "the write whose head write came first")
				Expect(bErr).To(MatchError(op.ErrPreconditionFailed), "the write that met the first's pending modification")
				Expect(backoffs.Load()).To(BeEquivalentTo(1), "the second waited once, for the first's link")
				settle(s)
				Expect(olhHead().Data).To(Equal([]byte("aaa")))
				Expect(target().Target.Key).To(Equal(version("")))
				Expect(pending()).To(BeEmpty())
			},
			Entry("If-None-Match * over a current delete marker", currentMarker, "", "*"),
			Entry("If-Match the current version's ETag", current, md5hex("one"), ""),
		)

		DescribeTable("sends its init in its head write's op, the guards first, and links the null version under the init's op tag",
			func(ctx SpecContext, setup func(context.Context), ifMatch, ifNoneMatch string, tagGuard bool) {
				setup(ctx)
				before := olhHead().Xattrs
				c.ResetCounters()
				_, err := put(ctx, "", "new", op.PutParams{Tag: "tag-null", IfMatch: ifMatch, IfNoneMatch: ifNoneMatch})
				Expect(err).NotTo(HaveOccurred())
				writes := c.WritesTo(testDataPool, "", olhOID)
				Expect(writes).To(HaveLen(2), "the head write carrying the init, then the replay's apply")
				steps := writes[0].Steps()
				Expect(initsOLHSteps(steps)).To(BeTrue(), "the head write records the pending modification")
				Expect(writesDataSteps(steps)).To(BeTrue())
				Expect(initsOLHSteps(writes[1].Steps()) || writesDataSteps(writes[1].Steps())).To(BeFalse())

				guards := []radosclient.Step{
					&radosclient.CmpXattrStep{Name: meta.AttrOLHIDTag, Op: radosclient.CmpEQ, Value: before[meta.AttrOLHIDTag]},
					&radosclient.CmpXattrStep{Name: meta.AttrOLHInfo, Op: radosclient.CmpEQ, Value: before[meta.AttrOLHInfo]},
				}
				Expect(len(steps)).To(BeNumerically(">", len(guards)+2))
				Expect(steps[:len(guards)]).To(Equal(guards), "the init's guards on the OLH head as the check read it come first")
				Expect(execIn(writes[0], len(guards), "obj_check_attrs_prefix", rgwcls.DecodeCheckAttrsPrefixOp)).
					To(Equal(rgwcls.CheckAttrsPrefixOp{CheckPrefix: meta.AttrOLHPendingPrefix, FailIfExist: true}), "then no other writer's pending attr")
				next := len(guards) + 1
				if tagGuard {
					Expect(steps[next]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrIDTag, Op: radosclient.CmpEQ, Value: before[meta.AttrIDTag]}),
						"then radosgw's guard on the write tag it read")
					next++
				}
				Expect(steps[next]).To(Equal(&radosclient.CreateStep{Exclusive: false}), "the head write's own steps follow the guards")
				for _, st := range steps[next:] {
					_, cmp := st.(*radosclient.CmpXattrStep)
					Expect(cmp).To(BeFalse(), "no guard after the head write's first step")
				}
				var initTag string
				for _, st := range steps {
					if x, ok := st.(*radosclient.SetXattrStep); ok && strings.HasPrefix(x.Name, meta.AttrOLHPendingPrefix) {
						initTag = strings.TrimPrefix(x.Name, meta.AttrOLHPendingPrefix)
					}
				}
				linked := shardWrites("bucket_link_olh")
				Expect(linked).To(HaveLen(1))
				Expect(linkOpTag(linked[0])).To(Equal(initTag), "the link is made under the init's op tag")
				Expect(pending()).To(BeEmpty())
				Expect(olhHead().Data).To(Equal([]byte("new")))
				Expect(target().Target.Key).To(Equal(version("")))
				prep := execIn(shardWrites("bucket_prepare_op")[0], 2, "bucket_prepare_op", rgwcls.DecodePrepareOp)
				Expect(prep.BILogFlags).To(Equal(prepareFlags(rgwcls.BILogFlagVersionedOp)), "the guarded pass read an OLH head")
			},
			Entry("If-None-Match * over a current delete marker, with no write-tag guard", suspendedMarker, "", "*", false),
			Entry("If-Match the current version's ETag, with radosgw's write-tag guard", suspendedCurrent, md5hex("one"), "", true),
		)

		It("sends an unconditional write's init in its head write's op too, guarded on the OLH tag alone, and links under its op tag", func(ctx SpecContext) {
			suspendedCurrent(ctx)
			before := olhHead().Xattrs
			c.ResetCounters()
			_, err := put(ctx, "", "new", op.PutParams{Tag: "tag-null"})
			Expect(err).NotTo(HaveOccurred())
			writes := c.WritesTo(testDataPool, "", olhOID)
			Expect(writes).To(HaveLen(3), "the assume-no-entry pass's exclusive create, the head write carrying the init, then the replay's apply")
			Expect(writes[0].Steps()[0]).To(Equal(&radosclient.CreateStep{Exclusive: true}))
			Expect(initsOLHSteps(writes[2].Steps()) || writesDataSteps(writes[2].Steps())).To(BeFalse())
			steps := writes[1].Steps()
			Expect(initsOLHSteps(steps)).To(BeTrue(), "the head write records the pending modification")
			Expect(writesDataSteps(steps)).To(BeTrue())
			Expect(steps[:3]).To(Equal([]radosclient.Step{
				&radosclient.CmpXattrStep{Name: meta.AttrOLHIDTag, Op: radosclient.CmpEQ, Value: before[meta.AttrOLHIDTag]},
				&radosclient.CmpXattrStep{Name: meta.AttrIDTag, Op: radosclient.CmpEQ, Value: before[meta.AttrIDTag]},
				&radosclient.CreateStep{Exclusive: false},
			}), "the init's guard on the OLH tag, as radosgw's init's, then radosgw's write-tag guard and the head write")
			var initTag string
			for _, st := range steps {
				if x, ok := st.(*radosclient.SetXattrStep); ok && strings.HasPrefix(x.Name, meta.AttrOLHPendingPrefix) {
					initTag = strings.TrimPrefix(x.Name, meta.AttrOLHPendingPrefix)
				}
			}
			linked := shardWrites("bucket_link_olh")
			Expect(linked).To(HaveLen(1))
			Expect(linkOpTag(linked[0])).To(Equal(initTag), "the link is made under the init's op tag")
			Expect(pending()).To(BeEmpty())
			Expect(target().Target.Key).To(Equal(version("")))
		})

		It("folds the init of an OLH head without an OLH tag too, guarded on its having none, as olh_init_modification inits one", func(ctx SpecContext) {
			plain := testBucket(putBucketID, 11)
			_, err := s.PutObject(ctx, plain, version(""), strings.NewReader("old"), op.PutParams{Attrs: attrs, Size: 3, Tag: "tag-old"})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			pool, err := c.Pool(ctx, testDataPool, "")
			Expect(err).NotTo(HaveOccurred())
			w := radosclient.NewWriteOp()
			w.SetXattr(meta.AttrOLHVer, []byte{})
			w.SetXattr(meta.AttrOLHInfo, encode(meta.OLHInfo{Target: meta.Obj{Bucket: rec.Info.Bucket, Key: version("")}}))
			_, err = pool.Write(ctx, olhOID, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
			Expect(olhHead().Xattrs).NotTo(HaveKey(meta.AttrOLHIDTag))
			suspend()
			c.ResetCounters()

			_, err = put(ctx, "", "new", op.PutParams{Tag: "tag-null", IfMatch: md5hex("old")})
			Expect(err).NotTo(HaveOccurred())
			writes := c.WritesTo(testDataPool, "", olhOID)
			Expect(writes).NotTo(BeEmpty())
			steps := writes[0].Steps()
			Expect(initsOLHSteps(steps) && writesDataSteps(steps)).To(BeTrue(), "one op inits and writes the head")
			Expect(steps[0]).To(Equal(&radosclient.CmpXattrStep{Name: meta.AttrOLHIDTag, Op: radosclient.CmpEQ, Value: nil}),
				"guarded on the head having no OLH tag")
			head := olhHead()
			Expect(head.Data).To(Equal([]byte("new")))
			Expect(head.Xattrs[meta.AttrOLHIDTag]).NotTo(BeEmpty(), "the init gave the head an OLH tag")
			Expect(head.Xattrs[meta.AttrOLHIDTag]).To(Equal([]byte(olhEntry().Tag)), "the one the link used")
			Expect(target().Target.Key).To(Equal(version("")))
			Expect(pending()).To(BeEmpty())
		})

		It("cancels its modification when the link cannot read the OLH head, which takes no link under it", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			suspend()
			linked := links()
			c.On(cephtap.Calls("bucket_complete_op")).After(func(context.Context, cephtap.Op) {
				c.On(cephtap.Reads, c.At(testDataPool, "", olhOID)).Refuse(cephtap.EIO)
			}).Send()
			_, err := put(ctx, "", "new", op.PutParams{Tag: "tag-null", IfMatch: md5hex("one")})
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(links()).To(Equal(linked), "no link is sent")
			Expect(pending()).To(BeEmpty(), "the modification its head write inited is canceled")
		})

		It("has the link cancel an inited modification it refuses for carrying a condition too", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			suspend()
			head, err := s.ReadOLHHeadForTest(ctx, rec, version(""))
			Expect(err).NotTo(HaveOccurred())
			opTag, _, err := s.OLHInitModificationForTest(ctx, head, nil)
			Expect(err).NotTo(HaveOccurred())
			Expect(pending()).To(HaveLen(1))
			cond := func(context.Context, *op.ObjectState) (driver.OLHPass, error) {
				return driver.OLHPass{Current: true}, nil
			}
			err = s.SetOLHInitedForTest(ctx, rec, version(""), driver.OLHLink{Cond: cond}, head, opTag)
			Expect(err).To(MatchError(op.ErrInternalError))
			Expect(links()).To(Equal(1), "only v1's")
			Expect(pending()).To(BeEmpty(), "the refused link cancels the modification it was handed")
		})

		It("cancels its modification after a failed completion under a context its caller has ended", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			suspend()
			cctx, cancel := context.WithCancel(ctx)
			defer cancel()
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) { cancel() }).Refuse(cephtap.EIO)
			epoch := uint64(0)
			hw := driver.HeadWriteForTest{
				Key: version(""), Tag: "tag-null", IfMatch: md5hex("one"), Data: []byte("new"), Attrs: attrs,
				Create: true, Size: 3, AccountedSize: 3, OLHEpoch: &epoch,
			}
			_, err := s.WriteMetaForTest(cctx, rec, hw, s.NewIndexOpForTest(rec, version(""), "tag-null"))
			Expect(err).To(MatchError(op.ErrUnknown))
			Expect(pending()).To(BeEmpty(), "the cancel is sent past the context's end")
			Expect(target().Target.Key).To(Equal(version("v1")))
		})

		It("reads the head again when it is gone at the head write, as an init that finds it gone does", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			marker(ctx, "dm")
			suspend()
			c.On(writesDataOp).Before(func(context.Context, cephtap.Op) {
				pool, err := c.Pool(ctx, testDataPool, "")
				Expect(err).NotTo(HaveOccurred())
				rm := radosclient.NewWriteOp()
				rm.Remove()
				_, err = pool.Write(ctx, olhOID, rm, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
			}).Send()
			_, err := put(ctx, "", "new", op.PutParams{Tag: "tag-null", IfNoneMatch: "*"})
			Expect(err).NotTo(HaveOccurred())
			head := olhHead()
			Expect(head).NotTo(BeNil(), "the next attempt, finding no head, writes one")
			Expect(head.Data).To(Equal([]byte("new")))
			Expect(head.Xattrs).NotTo(HaveKey(meta.AttrOLHVer), "a plain write, the key no longer having an OLH head")
		})

		It("answers a conditional null write whose head another null write replaced since its check as radosgw answers a lost race", func(ctx SpecContext) {
			mustPut(ctx, "v1", "one")
			suspend()
			mustPut(ctx, "", "mid")
			c.On(writesDataOp).Before(func(context.Context, cephtap.Op) {
				clock.Add(1)
				_, err := put(ctx, "", "other", op.PutParams{Tag: "tag-other"})
				Expect(err).NotTo(HaveOccurred())
			}).Send()
			_, err := put(ctx, "", "new", op.PutParams{Tag: "tag-new", IfMatch: md5hex("mid")})
			Expect(err).To(MatchError(op.ErrConcurrentModification), "the head's write tag changed: radosgw's ECANCELED, not a check again")
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("other")))
			Expect(target().Target.Key).To(Equal(version("")))
		})

		It("writes a key without an OLH as an unversioned object, with no link", func(ctx SpecContext) {
			suspend()
			_, err := put(ctx, "", "plain", op.PutParams{})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			head := olhHead()
			Expect(head.Data).To(Equal([]byte("plain")))
			for _, name := range []string{meta.AttrOLHVer, meta.AttrOLHInfo, meta.AttrOLHIDTag} {
				Expect(head.Xattrs).NotTo(HaveKey(name))
			}
			_, ok := c.OLHEntry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeFalse(), "no OLH entry")
			en, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect([]any{ok, en.Exists, en.Flags}).To(Equal([]any{true, true, uint16(0)}), "the plain entry")
			Expect(links()).To(BeZero())
			Expect(completion(0).BILogFlags).To(BeZero())
		})

		It("answers a key's plain write once its completion has landed, so the null delete marker of the DELETE after it takes no pending op from it", func(ctx SpecContext) {
			suspend()
			arrived, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			releaseAll := func() { once.Do(func() { close(release) }) }
			DeferCleanup(releaseAll)
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				close(arrived)
				<-release
			}).Send()
			client := make(chan error, 1)
			go func() {
				if _, err := put(ctx, "", "plain", op.PutParams{}); err != nil {
					client <- err
					return
				}
				_, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
				client <- err
			}()
			Eventually(arrived).WithTimeout(30 * time.Second).Should(BeClosed())
			select {
			case <-time.After(200 * time.Millisecond):
			case err := <-client:
				client <- err
			}
			releaseAll()
			Eventually(client).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
			settle(s)
			dm, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true))
			Expect(ok).To(BeTrue(), "the null delete marker's instance entry")
			Expect(dm.Flags & rgwcls.FlagDeleteMarker).NotTo(BeZero())
			Expect(dm.PendingMap).To(BeEmpty(), "bucket_link_olh's marker keeps the pending op of the null entry it replaces, which the PUT's completion, landing on the null data key, never clears")
			Expect(listed()).To(Equal([]string{""}), "the marker alone, its data replaced")
		})

		// plainPut writes k through plain, a record of the bucket before its
		// versioning was ever set.
		plainPut := func(ctx context.Context, plain *op.BucketRecord) error {
			_, err := s.PutObject(ctx, plain, version(""), strings.NewReader("plain"), op.PutParams{Attrs: attrs, Size: 5, Tag: "tag-plain"})
			return err
		}
		// heldBeforeSuspend runs change, a write or delete of k through a
		// record of the bucket before its versioning was ever set, after
		// prep, when not nil, through the same record. The index completion
		// change sends unawaited is held back. It then suspends the bucket and
		// starts a DELETE of k, which links the null delete marker, and
		// returns the DELETE's answer and the release of the completion.
		heldBeforeSuspend := func(ctx context.Context, prep, change func(context.Context, *op.BucketRecord) error) (client chan error, release func()) {
			GinkgoHelper()
			plain := testBucket(putBucketID, 11)
			if prep != nil {
				Expect(prep(ctx, plain)).To(Succeed())
				settle(s)
			}
			arrived, held := make(chan struct{}), make(chan struct{})
			release = sync.OnceFunc(func() { close(held) })
			DeferCleanup(release)
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				close(arrived)
				<-held
			}).Send()
			Expect(change(ctx, plain)).To(Succeed(), "answered with its completion held")
			Eventually(arrived).WithTimeout(30 * time.Second).Should(BeClosed())
			suspend()
			client = make(chan error, 1)
			go func() {
				_, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
				client <- err
			}()
			return client, release
		}
		// noPendingMarker checks that the null delete marker the DELETE linked
		// took no pending op from the entry it replaced.
		noPendingMarker := func(client chan error, release func()) {
			GinkgoHelper()
			defer release()
			Consistently(links).WithTimeout(200*time.Millisecond).Should(BeZero(), "the marker's link waits for the completion sent to its shard before it")
			release()
			Eventually(client).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
			settle(s)
			dm, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true))
			Expect(ok).To(BeTrue(), "the null delete marker's instance entry")
			Expect(dm.Flags & rgwcls.FlagDeleteMarker).NotTo(BeZero())
			Expect(dm.PendingMap).To(BeEmpty(), "bucket_link_olh's marker keeps the pending op of the plain entry it replaces, which the completion, landing on the null data key, never clears")
		}

		It("links the null delete marker only once the DEL completion of the key's delete before the bucket's versioning was set has landed", func(ctx SpecContext) {
			client, release := heldBeforeSuspend(ctx, plainPut, func(ctx context.Context, plain *op.BucketRecord) error {
				_, err := s.DeleteObject(ctx, plain, version(""), op.DeleteParams{})
				return err
			})
			noPendingMarker(client, release)
			Expect(listed()).To(Equal([]string{""}), "the marker alone")
		})

		It("links the null delete marker only once the ADD completion of the key's write before the bucket's versioning was set has landed", func(ctx SpecContext) {
			client, release := heldBeforeSuspend(ctx, nil, plainPut)
			noPendingMarker(client, release)
			Expect(listed()).To(Equal([]string{""}), "the marker alone, the plain object's data replaced")
		})

		It("reads the null version's entry for a delete of versionId=null only once the ADD completion of the key's write before the bucket's versioning was set has landed", func(ctx SpecContext) {
			arrived, held := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			defer release()
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				close(arrived)
				<-held
			}).Send()
			Expect(plainPut(ctx, testBucket(putBucketID, 11))).To(Succeed(), "answered with its completion held")
			Eventually(arrived).WithTimeout(30 * time.Second).Should(BeClosed())
			suspend()
			client := make(chan error, 1)
			go func() {
				_, err := s.DeleteObject(ctx, rec, version(meta.NullInstance), op.DeleteParams{IfMatch: md5hex("plain")})
				client <- err
			}()
			Consistently(client).WithTimeout(200*time.Millisecond).ShouldNot(Receive(), "the read of the null version's entry waits for the completion sent to its shard before it")
			release()
			Eventually(client).WithTimeout(30*time.Second).Should(Receive(Succeed()), "If-Match compared with the ETag the completion wrote")
			settle(s)
			Expect(olhHead()).To(BeNil(), "the null version's head is removed")
			Expect(listed()).To(BeEmpty())
		})

		// deleteKey starts a DELETE of k on rec, which links the null delete
		// marker, and returns its answer.
		deleteKey := func(ctx context.Context) chan error {
			client := make(chan error, 1)
			go func() {
				_, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
				client <- err
			}()
			return client
		}

		// runWorkers runs the Store's workers, the completion manager's retry
		// worker among them, until the spec ends.
		runWorkers := func(ctx context.Context) {
			runCtx, stop := context.WithCancel(ctx)
			ran := make(chan error, 1)
			go func() { ran <- s.Run(runCtx) }()
			DeferCleanup(func() {
				stop()
				Eventually(ran).WithTimeout(30 * time.Second).Should(Receive())
			})
		}

		// refuseCompletion has the class refuse the next completion, which it
		// answers after hold, for a reshard of the shard, which is over by the
		// time the completion is sent again.
		refuseCompletion := func(ctx context.Context, hold func()) {
			c.On(cephtap.Calls("bucket_complete_op")).
				Before(func(context.Context, cephtap.Op) {
					hold()
					setReshardStatus(ctx, c, shard, rgwcls.ReshardInProgress)
				}).
				After(func(_ context.Context, o cephtap.Op) {
					Expect(o.Err).To(MatchError(radosclient.ErrBusyResharding))
					setReshardStatus(ctx, c, shard, rgwcls.ReshardNone)
				}).Send()
		}

		It("links the null delete marker only once the retry of a completion a reshard refused has landed", func(ctx SpecContext) {
			runWorkers(ctx)
			arrived, held := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			defer release()
			refuseCompletion(ctx, func() {})
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				close(arrived)
				<-held
			}).Send()
			Expect(plainPut(ctx, testBucket(putBucketID, 11))).To(Succeed(), "answered with its completion refused, queued for the worker")
			Eventually(arrived).WithTimeout(30*time.Second).Should(BeClosed(), "the worker's retry, held")
			suspend()
			noPendingMarker(deleteKey(ctx), release)
		})

		It("follows a completion the marker's link waits for into its retry when a reshard refuses it meanwhile", func(ctx SpecContext) {
			runWorkers(ctx)
			first, refuse := make(chan struct{}), make(chan struct{})
			retried, held := make(chan struct{}), make(chan struct{})
			refuseNow, release := sync.OnceFunc(func() { close(refuse) }), sync.OnceFunc(func() { close(held) })
			defer refuseNow()
			defer release()
			refuseCompletion(ctx, func() {
				close(first)
				<-refuse
			})
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				close(retried)
				<-held
			}).Send()
			Expect(plainPut(ctx, testBucket(putBucketID, 11))).To(Succeed(), "answered with its completion in flight")
			Eventually(first).WithTimeout(30 * time.Second).Should(BeClosed())
			suspend()
			client := deleteKey(ctx)
			Consistently(links).WithTimeout(200*time.Millisecond).Should(BeZero(), "the link waits for the completion's first send")
			refuseNow()
			Eventually(retried).WithTimeout(30*time.Second).Should(BeClosed(), "the worker's retry, held")
			noPendingMarker(client, release)
		})

		It("links the null delete marker only once the cancel of a null write that failed before it has landed", func(ctx SpecContext) {
			suspend()
			arrived, held := make(chan struct{}), make(chan struct{})
			release := sync.OnceFunc(func() { close(held) })
			defer release()
			c.On(writesDataOp).Refuse(cephtap.EIO)
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				close(arrived)
				<-held
			}).Send()
			_, err := put(ctx, "", "plain", op.PutParams{})
			Expect(err).To(HaveOccurred(), "the head write failed, and its prepare is canceled unawaited")
			Eventually(arrived).WithTimeout(30*time.Second).Should(BeClosed(), "the cancel, held")
			noPendingMarker(deleteKey(ctx), release)
		})

		It("answers a namespaced write before its completion lands, as no OLH links a namespaced key", func(ctx SpecContext) {
			suspend()
			release := make(chan struct{})
			var once sync.Once
			releaseAll := func() { once.Do(func() { close(release) }) }
			DeferCleanup(releaseAll)
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				<-release
			}).Send()
			k := meta.ObjKey{Name: "k.2~id.meta", NS: meta.NSMultipart}
			hw := driver.HeadWriteForTest{Key: k, Data: []byte("m"), Attrs: attrs, Create: true, Size: 1}
			done := make(chan error, 1)
			go func() {
				_, err := s.WriteMetaForTest(ctx, rec, hw, s.NewIndexOpForTest(rec, k, ""))
				done <- err
			}()
			Eventually(done).WithTimeout(30*time.Second).Should(Receive(Succeed()), "answered while its completion is held")
			Expect(s.PendingCompletionsForTest()).To(Equal(1), "the completion is queued")
			releaseAll()
		})

		// note is an attr-only write's attrs, as PutObjectTagging's or
		// PutObjectAcl's would be.
		note := func() map[string][]byte { return map[string][]byte{meta.AttrMetaPrefix + "note": []byte("n\x00")} }
		// writesNote matches the head write of note.
		writesNote := func(w cephtap.Op) bool {
			return slices.ContainsFunc(w.Steps(), func(st radosclient.Step) bool {
				x, ok := st.(*radosclient.SetXattrStep)
				return ok && x.Name == meta.AttrMetaPrefix+"note"
			})
		}
		// markerPending deletes k on the suspended bucket, which links the
		// null delete marker, and returns the pending ops the marker's
		// instance entry carries.
		markerPending := func(ctx context.Context) []rgwcls.PendingEntry {
			GinkgoHelper()
			_, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			dm, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true))
			Expect(ok).To(BeTrue(), "the null delete marker's instance entry")
			return dm.PendingMap
		}
		// plainHead is k's plain head on the suspended bucket, put and settled.
		plainHead := func(ctx context.Context) *op.ObjectState {
			GinkgoHelper()
			suspend()
			_, err := put(ctx, "", "plain", op.PutParams{})
			Expect(err).NotTo(HaveOccurred())
			settle(s)
			st, err := s.StatObject(ctx, rec, version(""))
			Expect(err).NotTo(HaveOccurred())
			return st
		}

		It("answers an attr write on a key's plain entry once its completion has landed, so the null delete marker of the DELETE after it takes no pending op from it", func(ctx SpecContext) {
			st := plainHead(ctx)
			arrived, release := make(chan struct{}), make(chan struct{})
			var once sync.Once
			releaseAll := func() { once.Do(func() { close(release) }) }
			DeferCleanup(releaseAll)
			c.On(cephtap.Calls("bucket_complete_op")).Before(func(context.Context, cephtap.Op) {
				close(arrived)
				<-release
			}).Send()
			client := make(chan error, 1)
			go func() {
				if err := s.SetObjectAttrs(ctx, st, note(), nil); err != nil {
					client <- err
					return
				}
				clock.Add(int64(10 * time.Second))
				_, err := s.DeleteObject(ctx, rec, version(""), op.DeleteParams{})
				client <- err
			}()
			Eventually(arrived).WithTimeout(30 * time.Second).Should(BeClosed())
			select {
			case <-time.After(200 * time.Millisecond):
			case err := <-client:
				client <- err
			}
			releaseAll()
			Eventually(client).WithTimeout(30 * time.Second).Should(Receive(Succeed()))
			settle(s)
			dm, ok := c.Entry(rookIndexPool, "", shard, rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, true))
			Expect(ok).To(BeTrue(), "the null delete marker's instance entry")
			Expect(dm.PendingMap).To(BeEmpty(), "the marker takes no pending op from the attr write")
		})

		It("lands a PutObject's completion on a key's plain entry though its request ends once its head write lands, as a PUT finishes past its client", func(ctx SpecContext) {
			suspend()
			pctx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			c.On(writesDataOp).After(func(context.Context, cephtap.Op) {
				cancel()
			}).Send()
			_, err := put(pctx, "", "plain", op.PutParams{})
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("plain")), "the head write landed (%v)", err)
			en, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeTrue())
			Expect(en.PendingMap).To(BeEmpty(), "the plain entry's pending op, which a completion dropped with the request would leave")
			Expect(markerPending(ctx)).To(BeEmpty(), "a completion dropped with the request would leave its pending op to the marker")
		})

		It("lands a head write's completion on a key's plain entry though the context it is given ends once the head lands", func(ctx SpecContext) {
			suspend()
			hctx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			c.On(writesDataOp).After(func(context.Context, cephtap.Op) {
				cancel()
			}).Send()
			k := version("")
			hw := driver.HeadWriteForTest{Key: k, Data: []byte("plain"), Attrs: attrs, Create: true, Size: 5}
			_, err := s.WriteMetaForTest(hctx, rec, hw, s.NewIndexOpForTest(rec, k, "tag-plain"))
			settle(s)
			Expect(olhHead().Data).To(Equal([]byte("plain")), "the head write landed (%v)", err)
			en, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeTrue())
			Expect(en.PendingMap).To(BeEmpty(), "the plain entry's pending op, which a completion dropped with the context would leave")
			Expect(markerPending(ctx)).To(BeEmpty())
		})

		It("lands an attr write's completion on a key's plain entry though its request ends once its head write lands", func(ctx SpecContext) {
			st := plainHead(ctx)
			actx, cancel := context.WithCancel(ctx)
			DeferCleanup(cancel)
			c.On(writesNote).After(func(context.Context, cephtap.Op) {
				cancel()
			}).Send()
			err := s.SetObjectAttrs(actx, st, note(), nil)
			settle(s)
			Expect(olhHead().Xattrs).To(HaveKey(meta.AttrMetaPrefix+"note"), "the attr write landed (%v)", err)
			en, ok := c.Entry(rookIndexPool, "", shard, "k")
			Expect(ok).To(BeTrue())
			Expect(en.PendingMap).To(BeEmpty(), "the plain entry's pending op, which a completion dropped with the request would leave")
			Expect(markerPending(ctx)).To(BeEmpty())
		})
	})

	Describe("racing another conditional write", func() {
		It("links one of two interleaved If-None-Match: * writes and answers the other 412, its version removed", func(ctx SpecContext) {
			arrivedA, releaseA, aDone := make(chan struct{}), make(chan struct{}), make(chan struct{})
			var once sync.Once
			release := func() { once.Do(func() { close(releaseA) }) }
			DeferCleanup(release)
			c.On(cephtap.Calls("bucket_link_olh")).Before(func(context.Context, cephtap.Op) {
				close(arrivedA)
				<-releaseA
			}).Send()
			var aErr error
			go func() {
				defer close(aDone)
				_, aErr = put(ctx, "a", "a", op.PutParams{IfNoneMatch: "*"})
			}()
			Eventually(arrivedA).WithTimeout(30*time.Second).Should(BeClosed(), "a's init has landed and its link is held")
			backoffs := 0
			driver.SetCondSleepForTest(s, func(context.Context, time.Duration) error {
				backoffs++
				release()
				<-aDone
				return nil
			})

			_, bErr := put(ctx, "b", "b", op.PutParams{IfNoneMatch: "*"})
			release()
			Eventually(aDone).WithTimeout(30 * time.Second).Should(BeClosed())
			Expect(aErr).NotTo(HaveOccurred(), "the write whose link came first")
			Expect(bErr).To(MatchError(op.ErrPreconditionFailed), "the write that met a's pending attr")
			Expect(backoffs).To(Equal(1), "b waited once for a's modification")
			gone("b")
			Expect(listed()).To(Equal([]string{"a"}))
			Expect(target().Target.Key).To(Equal(version("a")))
		})

		DescribeTable("answers by whether a radosgw writer that inits between its init and its link links first, on both releases",
			func(ctx SpecContext) {
				theirs, rgw := radosgw(ctx), ""
				c.AfterWrite(testDataPool, "", olhOID, func() {
					c.AfterWrite(testDataPool, "", olhOID, nil)
					rgw = theirs.mustPut(ctx)
				})

				_, err := put(ctx, "go", "go", op.PutParams{IfNoneMatch: "*"})
				settle(s)
				Expect(err).To(MatchError(op.ErrPreconditionFailed))
				gone("go")
				Expect(listed()).To(Equal([]string{rgw}))
				Expect(target().Target.Key).To(Equal(version(rgw)))
			},
			Entry("412, its version removed, when the radosgw writer links first"),
		)

		DescribeTable("answers by whether a radosgw writer that inits between its init and its link links first, on both releases",
			func(ctx SpecContext) {
				theirs, rgw := radosgw(ctx), ""
				w := theirs.begin(ctx, theirs.aPut(""), kStepInit)
				c.AfterWrite(testDataPool, "", olhOID, func() {
					c.AfterWrite(testDataPool, "", olhOID, nil)
					w.on(ctx, kStepLink)
					c.AfterWrite(rookIndexPool, "", shard, func() {
						c.AfterWrite(rookIndexPool, "", shard, nil)
						rgw = w.mustEnd(ctx)
					})
				})

				_, err := put(ctx, "go", "go", op.PutParams{IfNoneMatch: "*"})
				settle(s)
				Expect(err).NotTo(HaveOccurred())
				Expect(rgw).NotTo(BeEmpty())
				Expect(listed()).To(Equal([]string{rgw, "go"}))
				Expect(target().Target.Key).To(Equal(version(rgw)))
			},
			Entry("success, the radosgw writer's version current over it, when that writer links second"),
		)
	})

	It("finalizes its attrs once per head write, with the bucket, the mtime it stamps and whether it is PUT_OBJ_CREATE", func(ctx SpecContext) {
		type call struct {
			rec    *op.BucketRecord
			mtime  time.Time
			create bool
		}
		var calls []call
		DeferCleanup(driver.ObserveHeadAttrsForTest(s, func(r *op.BucketRecord, mtime time.Time, create bool) {
			calls = append(calls, call{r, mtime, create})
		}))
		plain := testBucket(putBucketID, 11)
		m1, m2 := now().Add(-time.Hour), now().Add(-time.Minute)
		_, err := s.PutObject(ctx, plain, version(""), strings.NewReader("a"), op.PutParams{Attrs: attrs, Size: 1, Tag: "t1", Mtime: m1})
		Expect(err).NotTo(HaveOccurred())
		settle(s)
		c.ResetCounters()
		_, err = s.PutObject(ctx, plain, version(""), strings.NewReader("b"), op.PutParams{Attrs: attrs, Size: 1, Tag: "t2", Mtime: m2})
		Expect(err).NotTo(HaveOccurred())
		Expect(c.Writes(testDataPool, "", olhOID)).To(Equal(2), "an overwrite's two passes")
		mustPut(ctx, "v1", "one")
		_, err = s.CreateUpload(ctx, plain, meta.ObjKey{Name: "mp"}, op.UploadParams{Owner: alice, Attrs: attrs})
		Expect(err).NotTo(HaveOccurred())
		Expect(calls).To(Equal([]call{
			{plain, m1, true},
			{plain, m2, true},
			{rec, now(), true},
			{plain, now(), false},
		}), "the multipart meta object's PUT_OBJ_CREATE_EXCL is no PUT_OBJ_CREATE")
	})

	Describe("when a step after its prepare fails", func() {
		It("cancels its index entry and links nothing when its head write fails", func(ctx SpecContext) {
			c.FailNextWrite(testDataPool, "", instanceHeadOID(version("v1")), syscall.EIO)
			_, err := put(ctx, "v1", "one", op.PutParams{})
			Expect(err).To(HaveOccurred())
			settle(s)
			cancel := completion(0)
			Expect([]any{cancel.Op, cancel.BILogFlags}).To(Equal([]any{rgwcls.OpCancel, rgwcls.BILogFlagVersionedOp}))
			Expect(links()).To(BeZero())
			Expect(olhHead()).To(BeNil(), "no OLH is made")
		})

		DescribeTable("links nothing when its completion fails",
			func(ctx SpecContext, refusal cephtap.Refusal, want error, removed bool) {
				mustPut(ctx, "v0", "zero")
				objects := func() uint64 { return driver.CachedBucketStatsForTest(s, rec).NumObjects }
				Expect(objects()).To(BeEquivalentTo(1))
				linked := links()
				c.On(cephtap.Calls("bucket_complete_op")).Refuse(refusal)
				_, err := put(ctx, "v1", "one", op.PutParams{})
				Expect(err).To(MatchError(want))
				settle(s)
				Expect(links()).To(Equal(linked), "no link is sent")
				Expect(target().Target.Key).To(Equal(version("v0")))
				if removed {
					Expect(versionHead("v1")).To(BeNil(), "the version is removed")
					Expect(objects()).To(BeEquivalentTo(1), "the removal takes back what the write added")
				} else {
					Expect(versionHead("v1")).NotTo(BeNil(), "the version stays")
					Expect(objects()).To(BeEquivalentTo(2), "the version stays counted, as its index entry may")
				}
			},
			Entry("removing the version on an answer that proves the completion did not land", cephtap.EIO, op.ErrUnknown, true),
			Entry("leaving the version on a timeout, after which the completion may yet land", cephtap.ETIMEDOUT, op.ErrRequestTimedOut, false),
		)

		DescribeTable("cancels its index prepare when its completion fails with a definite answer, so the version's removal leaves no index entry",
			func(ctx SpecContext, refusal cephtap.Refusal, want error, canceled bool) {
				c.On(cephtap.Calls("bucket_complete_op")).Refuse(refusal)
				_, err := put(ctx, "v1", "one", op.PutParams{})
				Expect(err).To(MatchError(want))
				settle(s)
				var cancels int
				for i := range shardWrites("bucket_complete_op") {
					if c := completion(i); c.Op == rgwcls.OpCancel && c.Tag == "tag-v1" {
						cancels++
					}
				}
				en, ok := instanceEntry("v1")
				if canceled {
					Expect(ok).To(BeFalse(), "no entry with exists=false and a stale pending tag outlives the removal, %+v", en)
					Expect(cancels).To(Equal(1), "the prepare's tag is canceled, as done_cancel cancels it")
					return
				}
				Expect(cancels).To(BeZero(), "a completion that may yet land is not canceled, as done_cancel skips a timeout")
				Expect(ok).To(BeTrue())
				Expect(en.PendingMap).To(HaveLen(1), "the prepare stays pending for the completion that may land")
			},
			Entry("canceling it on an answer that proves the completion did not land", cephtap.EIO, op.ErrUnknown, true),
			Entry("leaving it on a timeout", cephtap.ETIMEDOUT, op.ErrRequestTimedOut, false),
		)

		DescribeTable("leaves no pending modification when a conditional null write's head write, which carries its init, or its completion fails",
			func(ctx SpecContext, method string, refusal cephtap.Refusal, want error) {
				mustPut(ctx, "v1", "one")
				suspend()
				linked := links()
				if method == "" {
					c.On(writesDataOp).Refuse(refusal)
				} else {
					c.On(cephtap.Calls(method)).Refuse(refusal)
				}
				_, err := put(ctx, "", "new", op.PutParams{Tag: "tag-null", IfMatch: md5hex("one")})
				Expect(err).To(MatchError(want))
				settle(s)
				Expect(links()).To(Equal(linked), "no link is sent")
				Expect(pending()).To(BeEmpty(), "a refused head write records nothing, and a failed completion's modification is canceled")
				Expect(target().Target.Key).To(Equal(version("v1")))
			},
			Entry("a head write the OSD refuses", "", cephtap.EIO, op.ErrUnknown),
			Entry("a completion the class refuses", "bucket_complete_op", cephtap.EIO, op.ErrUnknown),
			Entry("a completion that times out", "bucket_complete_op", cephtap.ETIMEDOUT, op.ErrRequestTimedOut),
		)

		DescribeTable("keeps the tails its head names when its link fails",
			func(ctx SpecContext, fail func(), want error, removed bool) {
				fail()
				_, err := putBytes(ctx, "v1", bytes.Repeat([]byte("t"), 6<<20), op.PutParams{})
				Expect(err).To(MatchError(want))
				settle(s)
				Expect(shardWrites("bucket_link_olh")).To(HaveEach(Or(HaveField("Op.Sent", BeZero()), HaveField("Op.Err", HaveOccurred()))), "the failed link landed nothing")
				var tails []string
				for _, oid := range poolObjects(ctx, c, testDataPool, "") {
					if oid != instanceHeadOID(version("v1")) && oid != olhOID {
						tails = append(tails, oid)
					}
				}
				Expect(tails).NotTo(BeEmpty(), "the version's tails are not deleted")
				if !removed {
					Expect(versionHead("v1")).NotTo(BeNil(), "the version stays, its link's outcome unknown")
					return
				}
				Expect(versionHead("v1")).To(BeNil(), "the version is removed, its link refused")
				entries := c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", driver.GCShardForTest(s, "tag-v1\x00")))
				Expect(entries).To(HaveLen(1))
				var chain []string
				for _, o := range entries[0].Chain {
					chain = append(chain, o.Key.Name)
				}
				Expect(chain).To(ConsistOf(tails), "the removal sends the tails to the GC")
			},
			Entry("on a refusal, which removes the version", func() { c.On(cephtap.Calls("bucket_link_olh")).Refuse(cephtap.EIO) }, op.ErrUnknown, true),
			Entry("on an ENOENT while the version's entry stays, which removes it as any refusal does", func() { refuseLink("v1") }, op.ErrNoSuchKey, true),
			Entry("on a timeout, which leaves it", func() { c.On(cephtap.Calls("bucket_link_olh")).Refuse(cephtap.ETIMEDOUT) }, op.ErrRequestTimedOut, false),
		)
	})

	DescribeTable("checks its conditions on the current version, a delete marker counting as none, on both releases",
		func(ctx SpecContext, setup func(context.Context), instance, ifMatch, ifNoneMatch string, want error) {
			r := cephlink.Release()
			setup(ctx)
			var before []byte
			if o := olhHead(); o != nil {
				before = slices.Clone(o.Data)
			}
			writes := c.Writes(rookIndexPool, "", shard)
			_, err := put(ctx, instance, "new", op.PutParams{Tag: "tag-new", IfMatch: ifMatch, IfNoneMatch: ifNoneMatch})
			settle(s)
			if want == nil {
				Expect(err).NotTo(HaveOccurred(), "at %v", r)
				Expect(target().Target.Key).To(Equal(version(instance)), "the new version is current at %v", r)
				return
			}
			Expect(err).To(MatchError(want), "at %v", r)
			Expect(c.Writes(rookIndexPool, "", shard)).To(Equal(writes), "nothing reaches the index at %v", r)
			if instance == "" {
				Expect(olhHead().Data).To(Equal(before), "the head keeps its data at %v", r)
			} else {
				Expect(c.Writes(testDataPool, "", instanceHeadOID(version(instance)))).To(BeZero(), "no head is written at %v", r)
			}
		},
		Entry("If-Match * with no version: 404", noVersion, "c", "*", "", op.ErrNoSuchKey),
		Entry("If-Match an ETag with no version: 404", noVersion, "c", md5hex("one"), "", op.ErrNoSuchKey),
		Entry("If-None-Match * with no version", noVersion, "c", "", "*", nil),
		Entry("If-Match the current version's ETag", current, "c", md5hex("one"), "", nil),
		Entry("If-Match another ETag: 412", current, "c", md5hex("other"), "", op.ErrPreconditionFailed),
		Entry("If-None-Match * over a current version: 412", current, "c", "", "*", op.ErrPreconditionFailed),
		Entry("If-None-Match the current version's ETag: 412", current, "c", "", md5hex("one"), op.ErrPreconditionFailed),
		Entry("If-None-Match another ETag over a current version", current, "c", "", md5hex("other"), nil),
		Entry("If-Match * over a current delete marker: 404", currentMarker, "c", "*", "", op.ErrNoSuchKey),
		Entry("If-Match an ETag over a current delete marker: 404", currentMarker, "c", md5hex("one"), "", op.ErrNoSuchKey),
		Entry("If-None-Match * over a current delete marker", currentMarker, "c", "", "*", nil),
		Entry("If-None-Match the ETag of the version a current delete marker hides", currentMarker, "c", "", md5hex("one"), nil),
		Entry("If-Match a noncurrent version's ETag: 412", overAnother, "c", md5hex("one"), "", op.ErrPreconditionFailed),
		Entry("If-Match the ETag of the version current over another", overAnother, "c", md5hex("two"), "", nil),
		Entry("a suspended bucket's null write If-Match the current version's ETag, which the OLH head does not hold",
			suspendedCurrent, "", md5hex("one"), "", nil),
		Entry("a suspended bucket's null write If-None-Match * over a current version: 412",
			suspendedCurrent, "", "", "*", op.ErrPreconditionFailed),
		Entry("a suspended bucket's null write If-None-Match * over a current delete marker, though its OLH head exists",
			suspendedMarker, "", "", "*", nil),
		Entry("a suspended bucket's null write If-Match * over a current delete marker: 404",
			suspendedMarker, "", "*", "", op.ErrNoSuchKey),
		Entry("a suspended bucket's null write If-Match an ETag over a current delete marker: 404",
			suspendedMarker, "", md5hex("one"), "", op.ErrNoSuchKey),
	)
})
