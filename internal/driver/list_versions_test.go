package driver_test

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/driver/driverfakes"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// versionIDs is the listed entries as name@instance, "null" for an empty
// instance, in listing order.
func versionIDs(entries []op.ObjectEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Key.Name+"@"+orNull(e.Key.Instance))
	}
	return out
}

// orNull is instance, or "null" for the null version's empty one, as S3
// names it.
func orNull(instance string) string {
	if instance == "" {
		return "null"
	}
	return instance
}

var _ = Describe("ListObjects with versions", func() {
	const (
		bucketID = "zone-ceph-objectstore.4158.1"
		olhTag   = "olhtag-olhtag-olhtag-olhtag-0001"
	)
	var (
		c      *fakerados.Cluster
		s      *driver.Store
		rec    *op.BucketRecord
		stater *driverfakes.FakeHeadStater
	)
	open := func(ctx context.Context, kv map[string]string) *driver.Store {
		GinkgoHelper()
		st, err := driver.Open(ctx, c, conf(kv), driver.Options{})
		Expect(err).NotTo(HaveOccurred())
		st.SetReshardWaitForTest(time.Millisecond)
		driver.SetHeadStaterForTest(st, stater)
		return st
	}
	useBucket := func(shards uint32) {
		rec = testBucket(bucketID, shards)
		seedShards(c, rec)
		seedRecordInstance(c, rec)
	}
	BeforeEach(func(ctx SpecContext) {
		c = newIndexCluster()
		stater = &driverfakes.FakeHeadStater{}
		s = open(ctx, nil)
		useBucket(1)
	})
	head := func(name string) *op.ObjectState {
		return &op.ObjectState{Bucket: rec, Key: meta.ObjKey{Name: name}, Exists: true, Attrs: map[string][]byte{meta.AttrOLHIDTag: []byte(olhTag)}}
	}
	// version gives name a version, instance "" for the null one, as a
	// versioned write leaves it: the prepare and the awaited completion of its
	// instance entry, then its link, which makes it current.
	version := func(ctx context.Context, name, instance string) {
		GinkgoHelper()
		key := meta.ObjKey{Name: name, Instance: instance}
		x := s.NewIndexOpForTest(rec, key, "write-"+name+"-"+instance)
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: 7, Epoch: 1},
			rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Size: 5, AccountedSize: 5, ETag: "e-" + name + "-" + instance})).To(Succeed())
		Expect(s.NewOLHIndexForTest(rec, meta.ObjKey{Name: name}).LinkOLH(ctx, head(name), key, "link-"+name+"-"+instance, driver.OLHLinkFields{})).To(Succeed())
	}
	// marker gives name a delete marker, instance "" for the null one.
	marker := func(ctx context.Context, name, instance string) {
		GinkgoHelper()
		f := driver.OLHLinkFields{DeleteMarker: true, Meta: rgwcls.DirEntryMeta{Owner: "alice", OwnerDisplayName: "Alice", Mtime: indexMtime}}
		Expect(s.NewOLHIndexForTest(rec, meta.ObjKey{Name: name}).LinkOLH(ctx, head(name), meta.ObjKey{Name: name, Instance: instance}, "dm-"+name+"-"+instance, f)).To(Succeed())
	}
	list := func(ctx context.Context, st *driver.Store, p op.ListObjectsParams) op.ListObjectsResult {
		GinkgoHelper()
		res, err := st.ListObjects(ctx, rec, p)
		Expect(err).NotTo(HaveOccurred())
		return res
	}
	// pageAll lists every page of p as a client pages a listing, each next
	// page from NextMarker and NextMarkerInstance copied back unchanged.
	pageAll := func(ctx context.Context, st *driver.Store, p op.ListObjectsParams) (ids []string, pages int) {
		GinkgoHelper()
		for pages = 1; ; pages++ {
			Expect(pages).To(BeNumerically("<", 100), "the listing ends")
			res := list(ctx, st, p)
			prefixes := res.CommonPrefixes
			for i, e := range res.Entries {
				for len(prefixes) > 0 && prefixes[0] < e.Key.Name {
					ids, prefixes = append(ids, prefixes[0]), prefixes[1:]
				}
				ids = append(ids, versionIDs(res.Entries[i:i+1])...)
			}
			ids = append(ids, prefixes...)
			if !res.Truncated {
				return ids, pages
			}
			p.Marker, p.MarkerInstance = res.NextMarker, res.NextMarkerInstance
		}
	}
	shardOID := func(name string) string {
		sh, _ := meta.IndexShard(name, rec.Info.Layout.Current.Layout.Normal.NumShards)
		return rec.Info.IndexShardOID(rec.Info.Layout.Current, sh)
	}

	Describe("the marker", func() {
		// k holds v1 at epoch 2, the null version at 3 and v3 at 4, current,
		// and z one version.
		BeforeEach(func(ctx SpecContext) {
			for _, id := range []string{"v1", "", "v3"} {
				version(ctx, "k", id)
			}
			version(ctx, "z", "z1")
		})
		// The class resolves the start key through encode_list_index_key
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L358-L390 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L408-L440 at v20.2.4).
		DescribeTable("reaches the class's start key, ordered and unordered",
			func(ctx SpecContext, instance string, relist bool, want []string) {
				for _, unordered := range []bool{false, true} {
					res := list(ctx, s, op.ListObjectsParams{
						MaxKeys: 10, ListVersions: true, AllowUnordered: unordered, Marker: "k", MarkerInstance: instance, RelistMarker: relist,
					})
					Expect(versionIDs(res.Entries)).To(Equal(want), "unordered %v", unordered)
					Expect(res.Truncated).To(BeFalse())
				}
			},
			// radosgw starts after the plain key and lists them again
			// (docs/differences.md, "A versions listing starts after every
			// version of a key-marker given alone").
			Entry("without an instance it starts after every version of the key, as S3 does", "", false, []string{"z@z1"}),
			Entry("without an instance but relisting it starts at the key's first version, as the class does", "", true,
				[]string{"k@v3", "k@null", "k@v1", "z@z1"}),
			Entry("null starts after the null version", "null", false, []string{"k@v1", "z@z1"}),
			Entry("an existing instance starts after that version", "v3", false, []string{"k@null", "k@v1", "z@z1"}),
			Entry("an existing instance starts after that version, relisting or not", "v3", true, []string{"k@null", "k@v1", "z@z1"}),
			Entry("a stale instance skips the rest of its key", "gone", false, []string{"z@z1"}),
		)

		It("names the last entry visited, name and instance, as the next marker, null for the null version", func(ctx SpecContext) {
			for _, unordered := range []bool{false, true} {
				p := op.ListObjectsParams{MaxKeys: 2, ListVersions: true, AllowUnordered: unordered}
				res := list(ctx, s, p)
				Expect(versionIDs(res.Entries)).To(Equal([]string{"k@v3", "k@null"}), "unordered %v", unordered)
				Expect(res.Truncated).To(BeTrue())
				Expect([]string{res.NextMarker, res.NextMarkerInstance}).To(Equal([]string{"k", "null"}),
					"as NextVersionIdMarker names it, rgw_rest_s3.cc:1817-1825 at v19.2.7")
				p.Marker, p.MarkerInstance = res.NextMarker, res.NextMarkerInstance
				Expect(versionIDs(list(ctx, s, p).Entries)).To(Equal([]string{"k@v1", "z@z1"}),
					"copied back unchanged, the marker resumes after the null version, unordered %v", unordered)
				p = op.ListObjectsParams{MaxKeys: 1, ListVersions: true, AllowUnordered: unordered}
				res = list(ctx, s, p)
				Expect([]string{res.NextMarker, res.NextMarkerInstance}).To(Equal([]string{"k", "v3"}), "unordered %v", unordered)
			}
		})

		It("starts after every version of a key-marker given alone, and before an object named like it and 0x01", func(ctx SpecContext) {
			seedIndexEntry(c, rookIndexPool, shardOID("k\x01"), entry("k\x01", 1))
			for _, unordered := range []bool{false, true} {
				res := list(ctx, s, op.ListObjectsParams{MaxKeys: 10, ListVersions: true, AllowUnordered: unordered, Marker: "k"})
				Expect(versionIDs(res.Entries)).To(Equal([]string{"k\x01@null", "z@z1"}), "unordered %v", unordered)
			}
		})

		It("copies the versioned epoch and category of each entry", func(ctx SpecContext) {
			res := list(ctx, s, op.ListObjectsParams{MaxKeys: 10, ListVersions: true})
			epochs := map[string]uint64{}
			for _, e := range res.Entries {
				epochs[e.Key.Name+"@"+orNull(e.Key.Instance)] = e.VersionedEpoch
				Expect(e.Category).To(Equal(rgwcls.CategoryMain), e.Key.Name)
			}
			Expect(epochs).To(Equal(map[string]uint64{"k@v1": 2, "k@null": 3, "k@v3": 4, "z@z1": 2}))
		})
	})

	It("names a delete marker's instance as the next marker and resumes after it", func(ctx SpecContext) {
		version(ctx, "k", "v1")
		marker(ctx, "k", "dm2")
		version(ctx, "k", "v3")
		for _, unordered := range []bool{false, true} {
			p := op.ListObjectsParams{MaxKeys: 2, ListVersions: true, AllowUnordered: unordered}
			res := list(ctx, s, p)
			Expect(versionIDs(res.Entries)).To(Equal([]string{"k@v3", "k@dm2"}), "unordered %v", unordered)
			Expect(res.Entries[1].DeleteMarker).To(BeTrue())
			Expect(res.Entries[1].IsLatest).To(BeFalse())
			Expect([]string{res.NextMarker, res.NextMarkerInstance}).To(Equal([]string{"k", "dm2"}))
			p.Marker, p.MarkerInstance = res.NextMarker, res.NextMarkerInstance
			res = list(ctx, s, p)
			Expect(versionIDs(res.Entries)).To(Equal([]string{"k@v1"}), "unordered %v", unordered)
		}
	})

	// The class resolves null to the null data key alone
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L366-L381 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L416-L431 at v20.2.4),
	// which a null delete marker does not have: it starts past every version
	// of the key, or after the old null version a marker's link left behind
	// (docs/differences.md, "A versions listing resumes after the null delete
	// marker its version-id-marker names").
	DescribeTable("resumes a page that ended on a null delete marker at the key's next version",
		func(ctx SpecContext, setup func(context.Context), page1, rest []string) {
			setup(ctx)
			for _, unordered := range []bool{false, true} {
				p := op.ListObjectsParams{MaxKeys: len(page1), ListVersions: true, AllowUnordered: unordered}
				res := list(ctx, s, p)
				Expect(versionIDs(res.Entries)).To(Equal(page1), "unordered %v", unordered)
				Expect(res.Entries[len(page1)-1].DeleteMarker).To(BeTrue())
				Expect([]string{res.NextMarker, res.NextMarkerInstance}).To(Equal([]string{"k", "null"}))
				p.MaxKeys, p.Marker, p.MarkerInstance = 10, res.NextMarker, res.NextMarkerInstance
				Expect(versionIDs(list(ctx, s, p).Entries)).To(Equal(rest), "unordered %v", unordered)
			}
		},
		Entry("with no null version before it: radosgw starts past the key",
			func(ctx context.Context) {
				version(ctx, "k", "v1")
				marker(ctx, "k", "")
				version(ctx, "k", "v3")
				version(ctx, "z", "z1")
			},
			[]string{"k@v3", "k@null"}, []string{"k@v1", "z@z1"}),
		Entry("over the null version its link replaced: radosgw starts after that version's old list key",
			func(ctx context.Context) {
				version(ctx, "k", "")
				version(ctx, "k", "v2")
				marker(ctx, "k", "")
				version(ctx, "z", "z1")
			},
			[]string{"k@null"}, []string{"k@v2", "z@z1"}),
	)

	// A round that ends on the null version resumes after it: radosgw's
	// marker, the entry's key, names no instance, so the class would start
	// after the plain key and list the key's newer versions again
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L10130-L10133 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10856-L10859 at v20.2.4).
	It("resumes a round that ended on the null version after it, listing each version once", func(ctx SpecContext) {
		useBucket(4)
		small := open(ctx, map[string]string{"rgw_list_bucket_min_readahead": "1"})
		var want []string
		for i := 1; i <= 20; i++ {
			id := fmt.Sprintf("v%02d", i)
			if i == 5 {
				id = ""
			}
			version(ctx, "a", id)
			want = append([]string{"a@" + orNull(id)}, want...)
		}
		Expect(want[15]).To(Equal("a@null"), "the null version is the sixteenth newest")
		for i := range 10 {
			name := "b" + strconv.Itoa(i)
			version(ctx, name, "x")
			want = append(want, name+"@x")
		}
		before := c.Reads(rookIndexPool, "", shardOID("a"))
		res := list(ctx, small, op.ListObjectsParams{MaxKeys: 40, ListVersions: true})
		Expect(versionIDs(res.Entries)).To(Equal(want))
		Expect(res.Truncated).To(BeFalse())
		Expect(c.Reads(rookIndexPool, "", shardOID("a"))-before).To(Equal(2),
			"each shard is asked for 16 of 41 (calcPerShard), so a's shard runs out truncated on the null version and a second round reads it again")
		l := lastListOp(c, shardOID("a"))
		Expect(l.StartObj).To(Equal(rgwcls.ObjKey{Name: rgwcls.ListIndexKey(rgwcls.ObjKey{Name: "a"}, 6) + "\x00"}),
			"the second round starts right after the null version's list key, which the class takes whole for a key with no instance")
	})

	Describe("over a run of delete markers and noncurrent versions", func() {
		// Forty names each hold a version and, current, a delete marker, before
		// one visible version. Each bucket_list call makes eight omap reads
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L492 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L542 at v20.2.4);
		// reading eight keys or two at a time, they list nothing and the class
		// answers RGWBIAdvanceAndRetryError with the marker to go on from.
		BeforeEach(func(ctx SpecContext) {
			for i := range 40 {
				name := fmt.Sprintf("d%02d", i)
				version(ctx, name, "v1")
				marker(ctx, name, "dm2")
			}
			version(ctx, "zz", "v1")
		})
		DescribeTable("completes a listing without versions by listing the shard again from the marker",
			func(ctx SpecContext, unordered bool) {
				small := open(ctx, map[string]string{"rgw_list_bucket_min_readahead": "1"})
				oid := shardOID("zz")
				before := c.Reads(rookIndexPool, "", oid)
				res := list(ctx, small, op.ListObjectsParams{MaxKeys: 1, AllowUnordered: unordered})
				Expect(versionIDs(res.Entries)).To(Equal([]string{"zz@v1"}))
				Expect(res.Truncated).To(BeFalse())
				Expect(c.Reads(rookIndexPool, "", oid)-before).To(BeNumerically(">", 1), "the shard answered advance-and-retry and was listed again")
			},
			// https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw_client.cc#L161-L166 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L948-L968 at v20.2.4
			Entry("ordered, as radosgw lists the shard again", false),
			// radosgw's unordered listing fails with the class's -EFBIG
			// (docs/differences.md, "An unordered listing lists a shard that
			// answers advance-and-retry again from its marker").
			Entry("unordered", true),
		)
		DescribeTable("fails a listing whose shard answers advance-and-retry with no marker past its start",
			func(ctx SpecContext, marker string) {
				rgw := fakerados.RGWClass()
				c.RegisterClassMethods("rgw", func(call *fakerados.ClassCall) ([]byte, int32) {
					if call.Method != "bucket_list" {
						return rgw(call)
					}
					d := denc.NewDecoder(call.In)
					l := rgwcls.DecodeListOp(d)
					if d.Err() != nil {
						return nil, -int32(syscall.EINVAL)
					}
					return encode(rgwcls.ListRet{IsTruncated: true, Marker: l.StartObj}), -int32(syscall.EFBIG)
				}, fakerados.RGWMethods, fakerados.RGWWriteMethods)
				for _, unordered := range []bool{false, true} {
					_, err := s.ListObjects(ctx, rec, op.ListObjectsParams{MaxKeys: 10, Marker: marker, AllowUnordered: unordered})
					Expect(err).To(MatchError(op.ErrUnknown), "unordered %v", unordered)
					Expect(err).To(MatchError(ContainSubstring("advance-and-retry with no marker past")), "unordered %v", unordered)
				}
			},
			// ListReader lists such a shard again from its start key without
			// end
			// (https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/services/svc_bi_rados.cc#L954-L956 at v20.2.4);
			// the timeout fails a listing that does so here in seconds.
			Entry("an empty marker", "", SpecTimeout(5*time.Second)),
			Entry("the start key again", "d05", SpecTimeout(5*time.Second)),
		)
		// The reply's marker past a name's versions is the name and 0x01,
		// cls_rgw_after_versions
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L617-L618 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L667-L668 at v20.2.4),
		// which an omap read starting there leaves out.
		DescribeTable("lists again from a run's end past an object named like the last name and 0x01",
			func(ctx SpecContext, unordered bool, numEntries uint32) {
				pool, err := c.Pool(ctx, rookIndexPool, "")
				Expect(err).NotTo(HaveOccurred())
				rop := radosclient.NewReadOp()
				r := rgwcls.BucketList(rop, rgwcls.ListOp{NumEntries: numEntries}, denc.Squid)
				_, err = pool.Read(ctx, shardOID("zz"), rop, radosclient.OpFlagNone)
				Expect(err).To(MatchError(radosclient.ErrTooBig), "the class answers advance-and-retry with -EFBIG")
				ret, retry, err := r.Reply()
				Expect(err).NotTo(HaveOccurred())
				Expect(retry).To(BeTrue(), "the listing's first read of the shard answers advance-and-retry")
				Expect(ret.Marker.Name).To(MatchRegexp(`^d[0-9]{2}\x01$`))
				seedIndexEntry(c, rookIndexPool, shardOID("zz"), entry(ret.Marker.Name, 1))
				small := open(ctx, map[string]string{"rgw_list_bucket_min_readahead": "1"})
				res := list(ctx, small, op.ListObjectsParams{MaxKeys: 1, AllowUnordered: unordered})
				Expect(versionIDs(res.Entries)).To(Equal([]string{ret.Marker.Name + "@null"}))
			},
			Entry("ordered, each shard asked for 8", false, uint32(8)),
			Entry("unordered, each read asked for 2", true, uint32(2)),
		)
		It("lists the versions of the run with a page of each", func(ctx SpecContext) {
			small := open(ctx, map[string]string{"rgw_list_bucket_min_readahead": "1"})
			var want []string
			for i := range 40 {
				want = append(want, fmt.Sprintf("d%02d@dm2", i), fmt.Sprintf("d%02d@v1", i))
			}
			ids, _ := pageAll(ctx, small, op.ListObjectsParams{MaxKeys: 7, ListVersions: true})
			Expect(ids).To(Equal(append(want, "zz@v1")))
		})
	})

	It("pages an unordered listing with versions inside one key without a gap or a repeat", func(ctx SpecContext) {
		for _, id := range []string{"v1", "v2", "", "v4", "v5"} {
			version(ctx, "k", id)
		}
		marker(ctx, "k", "dm6")
		version(ctx, "k", "v7")
		for _, maxKeys := range []int{1, 2, 3} {
			ids, pages := pageAll(ctx, s, op.ListObjectsParams{MaxKeys: maxKeys, ListVersions: true, AllowUnordered: true})
			Expect(ids).To(Equal([]string{"k@v7", "k@dm6", "k@v5", "k@v4", "k@null", "k@v2", "k@v1"}), "max-keys %d", maxKeys)
			Expect(pages).To(Equal((7+maxKeys-1)/maxKeys), "every page is full, max-keys %d", maxKeys)
		}
	})

	// A page that ends on a null version or a null delete marker resumes from
	// that version's list key, on the shard its name, before the NUL, hashes
	// to.
	It("pages an unordered listing with versions across shards without a gap or a repeat", func(ctx SpecContext) {
		useBucket(4)
		var want []string
		for _, n := range []string{"a", "b", "c", "d", "e", "f", "g", "h"} {
			version(ctx, n, "")
			version(ctx, n, n+"2")
			marker(ctx, n, "")
			version(ctx, n, n+"4")
			want = append(want, n+"@"+n+"4", n+"@null", n+"@"+n+"2")
		}
		for _, maxKeys := range []int{1, 2, 3, 5} {
			ids, _ := pageAll(ctx, s, op.ListObjectsParams{MaxKeys: maxKeys, ListVersions: true, AllowUnordered: true})
			Expect(ids).To(ConsistOf(want), "max-keys %d", maxKeys)
		}
	})

	// radosgw hashes the whole name of the marker's object to choose the
	// shard to start on
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L10215-L10246 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10941-L10972 at v20.2.4);
	// object names may hold U+0000.
	It("pages an unordered listing across an object whose name holds a NUL", func(ctx SpecContext) {
		useBucket(4)
		// The name with a NUL hashes to a later shard than the part before
		// the NUL, and that earlier shard holds another name, which a page
		// resumed on it would list again.
		nul, other := "", ""
		for i := 0; nul == ""; i++ {
			if n := fmt.Sprintf("a\x00%d", i); shardOf(rec, "a") < shardOf(rec, n) {
				nul = n
			}
		}
		for i := 0; other == ""; i++ {
			if n := fmt.Sprintf("b%d", i); shardOf(rec, n) == shardOf(rec, "a") {
				other = n
			}
		}
		names := []string{nul, other, "c", "d", "e", "f", "g", "h"}
		var want []string
		for _, n := range names {
			seedIndexEntry(c, rookIndexPool, shardOID(n), entry(n, 1))
			want = append(want, n+"@null")
		}
		for _, maxKeys := range []int{1, 2, 3} {
			for _, versions := range []bool{false, true} {
				ids, _ := pageAll(ctx, s, op.ListObjectsParams{MaxKeys: maxKeys, ListVersions: versions, AllowUnordered: true})
				Expect(ids).To(ConsistOf(want), "max-keys %d, versions %v", maxKeys, versions)
			}
		}
	})

	// A start key that ends in the delimiter moves past the subdirectory it
	// names (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L548-L554 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L598-L604 at v20.2.4),
	// and the null version's list key ends in "i".
	It("resumes after the null version under a delimiter its list key ends with, keeping a version of its epoch", func(ctx SpecContext) {
		version(ctx, "k", "v1")
		version(ctx, "k", "")
		key := meta.ObjKey{Name: "k", Instance: "x3"}
		x := s.NewIndexOpForTest(rec, key, "write-k-x3")
		Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
		Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: 7, Epoch: 1}, rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Size: 5, AccountedSize: 5})).To(Succeed())
		Expect(s.NewOLHIndexForTest(rec, meta.ObjKey{Name: "k"}).LinkOLH(ctx, head("k"), key, "link-k-x3", driver.OLHLinkFields{Epoch: 3})).To(Succeed())
		for _, maxKeys := range []int{1, 2, 10} {
			ids, _ := pageAll(ctx, s, op.ListObjectsParams{MaxKeys: maxKeys, ListVersions: true, Delimiter: "i"})
			Expect(ids).To(Equal([]string{"k@null", "k@x3", "k@v1"}), "x3 shares the null version's epoch, max-keys %d", maxKeys)
		}
	})

	It("pages a delimited versions listing through a common prefix and the versions around it", func(ctx SpecContext) {
		version(ctx, "a", "a1")
		version(ctx, "a", "a2")
		version(ctx, "d/x", "x1")
		version(ctx, "d/y", "")
		version(ctx, "e", "")
		version(ctx, "e", "e2")
		version(ctx, "e", "e3")
		for _, maxKeys := range []int{1, 2, 3, 10} {
			ids, _ := pageAll(ctx, s, op.ListObjectsParams{MaxKeys: maxKeys, ListVersions: true, Delimiter: "/"})
			Expect(ids).To(Equal([]string{"a@a2", "a@a1", "d/", "e@e3", "e@e2", "e@null"}), "max-keys %d", maxKeys)
		}
		res := list(ctx, s, op.ListObjectsParams{MaxKeys: 3, ListVersions: true, Delimiter: "/"})
		Expect(res.CommonPrefixes).To(Equal([]string{"d/"}))
		Expect([]string{res.NextMarker, res.NextMarkerInstance}).To(Equal([]string{"d/", ""}), "a common prefix's next marker has no instance, rgw_rados.cc:2088 at v19.2.7")
	})

	It("pages a versions listing under a prefix through a nested common prefix", func(ctx SpecContext) {
		version(ctx, "c", "c1")
		version(ctx, "d/a", "")
		version(ctx, "d/a", "a2")
		marker(ctx, "d/a", "")
		version(ctx, "d/e/x", "x1")
		version(ctx, "d/e/y", "y1")
		version(ctx, "d/f", "f1")
		version(ctx, "d/f", "")
		version(ctx, "e", "e1")
		for _, maxKeys := range []int{1, 2, 3, 10} {
			ids, _ := pageAll(ctx, s, op.ListObjectsParams{MaxKeys: maxKeys, ListVersions: true, Prefix: "d/", Delimiter: "/"})
			Expect(ids).To(Equal([]string{"d/a@null", "d/a@a2", "d/e/", "d/f@null", "d/f@f1"}), "max-keys %d", maxKeys)
		}
	})

	Describe("across a reshard", func() {
		// reshardTo commits a reshard of rec to n shards in the next index
		// generation, as commit_reshard leaves it in a zone that logs no data:
		// every entry moves to the shard its object name hashes to there, the
		// instance names the new generation, and the old shards go. It runs
		// while no read is in flight.
		reshardTo := func(n uint32) {
			next := testBucket(bucketID, n)
			next.Info.Layout.Current.Gen = rec.Info.Layout.Current.Gen + 1
			seedShards(c, next)
			old := rec.Info.Layout.Current
			for i := range max(old.Layout.Normal.NumShards, 1) {
				oid := rec.Info.IndexShardOID(old, i)
				for k, v := range c.Object(rookIndexPool, "", oid).Omap {
					sh, _ := meta.IndexShard(indexKeyObjectName(k), n)
					c.Object(rookIndexPool, "", next.Info.IndexShardOID(next.Info.Layout.Current, sh)).Omap[k] = v
				}
				c.Remove(rookIndexPool, "", oid)
			}
			seedRecordInstance(c, next)
			rec = next
		}
		Context("over six names of two versions each", func() {
			var want []string
			BeforeEach(func(ctx SpecContext) {
				want = []string{"a@a2", "a@null", "b@b2", "b@null", "c@c2", "c@null", "d@d2", "d@null", "e@e2", "e@null", "f@f2", "f@null"}
				useBucket(2)
				for _, n := range []string{"a", "b", "c", "d", "e", "f"} {
					version(ctx, n, "")
					version(ctx, n, n+"2")
				}
			})
			It("resumes an ordered versions listing on the new shards from the old page's marker", func(ctx SpecContext) {
				for _, maxKeys := range []int{1, 3, 5} {
					p := op.ListObjectsParams{MaxKeys: maxKeys, ListVersions: true}
					res := list(ctx, s, p)
					Expect(res.Truncated).To(BeTrue())
					ids := versionIDs(res.Entries)
					reshardTo(rec.Info.Layout.Current.Layout.Normal.NumShards + 1)
					p.Marker, p.MarkerInstance = res.NextMarker, res.NextMarkerInstance
					rest, _ := pageAll(ctx, s, p)
					Expect(append(ids, rest...)).To(Equal(want), "max-keys %d", maxKeys)
				}
			})
			// radosgw lists through the bucket info its request read and fails
			// with the removed shard's ENOENT
			// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L9906-L9915 at v19.2.7,
			// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L10631-L10639 at v20.2.4).
			It("lists the shards the bucket now names when its record predates a reshard", func(ctx SpecContext) {
				stale := rec
				reshardTo(3)
				res, err := s.ListObjects(ctx, stale, op.ListObjectsParams{MaxKeys: 20, ListVersions: true})
				Expect(err).NotTo(HaveOccurred(), "docs/differences.md, \"An ordered listing reads the shards the bucket names after a reshard removes its own\"")
				Expect(versionIDs(res.Entries)).To(Equal(want))
			})
			// The unordered listing's marker names a shard of the layout it was
			// read under, so it fails, as radosgw's does, rather than resume on
			// shards that hold other names.
			It("fails an unordered listing whose shard a reshard removed", func(ctx SpecContext) {
				stale := rec
				reshardTo(3)
				_, err := s.ListObjects(ctx, stale, op.ListObjectsParams{MaxKeys: 20, ListVersions: true, AllowUnordered: true})
				Expect(err).To(MatchError(op.ErrNoSuchKey), "radosgw's ENOENT, rgw_rados.cc:10267-10272 at v19.2.7")
			})
		})

		It("lists the rest from the new shards when a reshard commits between two rounds", func(ctx SpecContext) {
			for i := range 10 {
				e := entry("x", 1)
				e.Key.Name = meta.ObjKey{Name: fmt.Sprintf("up%02d.2~x.meta", i), NS: meta.NSMultipart}.IndexKeyName()
				seedIndexEntry(c, rookIndexPool, shardOID("x"), e)
			}
			for _, n := range []string{"z1", "z2", "z3"} {
				version(ctx, n, n)
			}
			small := open(ctx, map[string]string{"rgw_list_bucket_min_readahead": "1"})
			stale, oid := rec, shardOID("z1")
			reads := 0
			c.BeforeRead(rookIndexPool, "", oid, func() {
				if reads++; reads == 2 {
					c.BeforeRead(rookIndexPool, "", oid, nil)
					reshardTo(2)
				}
			})
			res, err := small.ListObjects(ctx, stale, op.ListObjectsParams{MaxKeys: 4})
			Expect(err).NotTo(HaveOccurred())
			Expect(versionIDs(res.Entries)).To(Equal([]string{"z1@z1", "z2@z2", "z3@z3"}),
				"the first round met the multipart names and moved its marker past them, rgw_rados.cc:1972-1993 at v19.2.7")
			Expect(res.Truncated).To(BeFalse())
		})
	})

	Describe("the head check of a version's list entry", func() {
		// pendingListEntry gives the stored list entry of name's version at
		// epoch a pending op, as a link that copied a pending instance entry
		// leaves it.
		pendingListEntry := func(name, instance string, epoch uint64) string {
			GinkgoHelper()
			oid := shardOID(name)
			k := rgwcls.ListIndexKey(rgwcls.ObjKey{Name: name, Instance: instance}, epoch)
			d := denc.NewDecoder(c.Object(rookIndexPool, "", oid).Omap[k])
			en := rgwcls.DecodeDirEntry(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			en.PendingMap = []rgwcls.PendingEntry{{Tag: "t", Info: rgwcls.PendingInfo{State: rgwcls.PendingModify, Timestamp: indexMtime, Op: uint8(rgwcls.OpAdd)}}}
			c.Object(rookIndexPool, "", oid).Omap[k] = encode(en)
			return oid
		}
		BeforeEach(func() {
			stater.StatObjectReturns(&op.ObjectState{Exists: true, Size: 9, Mtime: indexMtime, Epoch: 3}, nil)
		})
		// rgw_dir_suggest_changes applies a change under encode_obj_index_key
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/cls/rgw/cls_rgw.cc#L2249-L2250 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/cls/rgw/cls_rgw.cc#L2419-L2420 at v20.2.4):
		// the null version's is the plain key, which on a versioned name is
		// the version marker.
		It("suggests nothing for the null version's, whose change would land on the version marker", func(ctx SpecContext) {
			version(ctx, "k", "v1")
			version(ctx, "k", "")
			oid := pendingListEntry("k", "", 3)
			writes := c.Writes(rookIndexPool, "", oid)
			res := list(ctx, s, op.ListObjectsParams{MaxKeys: 10, ListVersions: true})
			Expect(versionIDs(res.Entries)).To(Equal([]string{"k@null", "k@v1"}))
			Expect(res.Entries[0].Size).To(BeEquivalentTo(9), "the page shows the head's state, rgw_rados.cc:10581-10583 at v19.2.7")
			Expect(stater.StatObjectCallCount()).To(Equal(1))
			_, _, key := stater.StatObjectArgsForCall(0)
			Expect(key).To(Equal(meta.ObjKey{Name: "k"}), "check_disk_state reads the null version's head, its key without an instance")
			Consistently(func() int { return c.Writes(rookIndexPool, "", oid) }).
				WithTimeout(50*time.Millisecond).WithPolling(5*time.Millisecond).Should(Equal(writes),
				"docs/differences.md, \"A listing sends no repair for the null version's list entry\"")
			Expect(c.Object(rookIndexPool, "", oid).Omap).To(HaveKey("k"), "the version marker stays")
		})
		// The null version's head is the name's plain object, the OLH head,
		// which check_disk_state reads without following
		// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L10552 at v19.2.7,
		// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_rados.cc#L11280 at v20.2.4);
		// read through the OLH it would be the current delete marker, which has
		// no head, and the null version would drop out of the listing.
		It("keeps the null version listed under a current delete marker with the store's own head read", func(ctx SpecContext) {
			version(ctx, "k", "")
			marker(ctx, "k", "dm3")
			pendingListEntry("k", "", 2)
			c.Put("ceph-objectstore.rgw.buckets.data", "", bucketID+"_k", nil)
			maps.Copy(c.Object("ceph-objectstore.rgw.buckets.data", "", bucketID+"_k").Xattrs, map[string][]byte{
				meta.AttrIDTag:    []byte("headtagheadtagheadtagheadtaghead"),
				meta.AttrOLHIDTag: []byte(olhTag),
				meta.AttrOLHVer:   []byte("3"),
				meta.AttrOLHInfo: encode(meta.OLHInfo{
					Target: meta.Obj{Bucket: rec.Info.Bucket, Key: meta.ObjKey{Name: "k", Instance: "dm3"}}, Removed: true,
				}),
			})
			real, err := driver.Open(ctx, c, conf(nil), driver.Options{})
			Expect(err).NotTo(HaveOccurred())
			res := list(ctx, real, op.ListObjectsParams{MaxKeys: 10, ListVersions: true})
			Expect(versionIDs(res.Entries)).To(Equal([]string{"k@dm3", "k@null"}),
				"the listing's head check must read the OLH head itself, not the version it names")
		})
		It("suggests a named version's repair under its key, which the class applies to its instance entry", func(ctx SpecContext) {
			version(ctx, "k", "v1")
			oid := pendingListEntry("k", "v1", 2)
			list(ctx, s, op.ListObjectsParams{MaxKeys: 10, ListVersions: true})
			Eventually(func() []rgwcls.Suggestion { return c.Suggestions(rookIndexPool, "", oid) }).
				WithTimeout(time.Second).WithPolling(time.Millisecond).Should(ContainElement(And(
				HaveField("Op", rgwcls.SuggestUpdate),
				HaveField("Entry.Key", rgwcls.ObjKey{Name: "k", Instance: "v1"}),
				HaveField("Entry.Meta.Size", BeEquivalentTo(9)),
			)), "rgw_rados.cc:10519-10671 at v19.2.7 suggests under the listed entry's own key")
		})
	})
})

var _ = Describe("the null version's data and its plain entry, as a delete judges them", func() {
	olh := func(more ...string) map[string][]byte {
		attrs := map[string][]byte{meta.AttrOLHIDTag: []byte("tag")}
		for _, name := range more {
			attrs[name] = nil
		}
		return attrs
	}
	DescribeTable("a head stores null data",
		func(st *op.ObjectState, stores bool) { Expect(driver.StoresNullForTest(st)).To(Equal(stores)) },
		Entry("none", &op.ObjectState{}, false),
		Entry("an OLH alone", &op.ObjectState{Exists: true, Attrs: olh()}, false),
		Entry("an OLH without its tag", &op.ObjectState{Exists: true, Attrs: map[string][]byte{meta.AttrOLHVer: []byte("1")}}, false),
		Entry("one with no OLH, empty and without an ETag", &op.ObjectState{Exists: true}, true),
		Entry("an OLH with a manifest", &op.ObjectState{Exists: true, Attrs: olh(), Manifest: &meta.Manifest{}}, true),
		Entry("an OLH with bytes", &op.ObjectState{Exists: true, Attrs: olh(), Size: 1}, true),
		Entry("an OLH with an ETag", &op.ObjectState{Exists: true, Attrs: olh(meta.AttrETag)}, true),
	)
	plain := func(change func(en *rgwcls.DirEntry)) rgwcls.DirEntry {
		en := rgwcls.NewDirEntry()
		en.Key.Name, en.Exists = "k", true
		change(&en)
		return en
	}
	DescribeTable("a plain entry's write has ended",
		func(en rgwcls.DirEntry, idx string, settled bool) {
			Expect(driver.SettledPlainForTest(en, rgwcls.BIEntry{Idx: idx})).To(Equal(settled))
		},
		Entry("of a key that is there", plain(func(*rgwcls.DirEntry) {}), "k", true),
		Entry("of a key that is not there", plain(func(en *rgwcls.DirEntry) { en.Exists = false }), "k", false),
		Entry("with a pending op", plain(func(en *rgwcls.DirEntry) { en.PendingMap = []rgwcls.PendingEntry{{}} }), "k", false),
		Entry("of a version", plain(func(en *rgwcls.DirEntry) { en.Flags = rgwcls.FlagVer }), "k", false),
		Entry("of a version marker", plain(func(en *rgwcls.DirEntry) { en.Flags = rgwcls.FlagVerMarker }), "k", false),
		Entry("stored behind the version marker", plain(func(*rgwcls.DirEntry) {}), rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false), false),
	)
})

// landLateUpdate lands on the index shard oid the update a radosgw's listing sent
// while en was its key's plain entry: a dir_suggest_changes with no compare, whose
// entry goes over the version marker the key has by now.
func landLateUpdate(ctx context.Context, c *fakerados.Cluster, oid string, en rgwcls.DirEntry, rel denc.Release) {
	GinkgoHelper()
	p, err := c.Pool(ctx, rookIndexPool, "")
	Expect(err).NotTo(HaveOccurred())
	w := radosclient.NewWriteOp()
	rgwcls.SuggestChanges(w, []rgwcls.Suggestion{{Op: rgwcls.SuggestUpdate, Entry: en}}, rel)
	_, err = p.Write(ctx, oid, w, radosclient.OpFlagNone)
	Expect(err).NotTo(HaveOccurred())
	got, ok := c.Entry(rookIndexPool, "", oid, en.Key.Name)
	Expect(ok).To(BeTrue())
	Expect(got.Flags&rgwcls.FlagVerMarker).To(BeZero(), "the late update is over the marker")
	Expect(got.Exists).To(BeTrue())
}

// logData has the zone log its data changes, which a store opened after this
// follows.
func logData(c *fakerados.Cluster) {
	GinkgoHelper()
	editRoot(c, meta.PeriodOID("period-ceph-objectstore", 1), meta.DecodePeriod, func(p *meta.Period) {
		zg := p.PeriodMap.ZoneGroups["zg-ceph-objectstore"]
		z := zg.Zones[putZoneID]
		z.LogData = true
		zg.Zones[putZoneID] = z
		p.PeriodMap.ZoneGroups["zg-ceph-objectstore"] = zg
	})
}

// A listing repairs a key's plain index entry in the background, so its
// suggestion can land once the key has been deleted, where the class writes it
// over, or removes with it, the version marker the delete left there
// (docs/ceph-upstream-bugs.md, "radosgw's listing repair of a key's plain entry
// lands after a delete and overwrites the version marker").
var _ = Describe("a listing's repair of a plain entry", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("at %v", rel), func() {
			var (
				f    *removalFixture
				gw   *driver.Store // the gateway whose ops c sees
				c    *aroundCluster
				rec  *op.BucketRecord
				oid  string
				null meta.ObjKey
			)
			BeforeEach(func(ctx SpecContext) {
				null = meta.ObjKey{Name: "k", Instance: meta.NullInstance}
				f = newRemovalFixture(ctx, rel)
				rec = f.create(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
				oid = indexShardOID(rec, "k")
				c = &aroundCluster{Cluster: f.c}
				var err error
				gw, err = driver.Open(ctx, c, conf(nil), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(gw.Close)
			})
			put := func(ctx context.Context, st *driver.Store, name, body string) {
				GinkgoHelper()
				_, err := st.PutObject(ctx, rec, meta.ObjKey{Name: name}, strings.NewReader(body), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: int64(len(body))})
				Expect(err).NotTo(HaveOccurred())
				settle(st)
			}
			remove := func(ctx context.Context, st *driver.Store, key meta.ObjKey, p op.DeleteParams) *op.DeleteObjectResult {
				GinkgoHelper()
				res, err := st.DeleteObject(ctx, rec, key, p)
				Expect(err).NotTo(HaveOccurred())
				settle(st)
				return res
			}
			// shard is the omap and the stats of k's index shard.
			shard := func() (map[string][]byte, map[uint8]rgwcls.CategoryStats) {
				stats := map[uint8]rgwcls.CategoryStats{}
				for category, s := range f.c.Header(rookIndexPool, "", oid).Stats {
					if s != (rgwcls.CategoryStats{}) {
						stats[category] = s
					}
				}
				return maps.Clone(f.c.Object(rookIndexPool, "", oid).Omap), stats
			}
			unchanged := func(omap map[string][]byte, stats map[uint8]rgwcls.CategoryStats) {
				GinkgoHelper()
				nowOmap, nowStats := shard()
				Expect(slices.Sorted(maps.Keys(nowOmap))).To(Equal(slices.Sorted(maps.Keys(omap))), "the index keys")
				Expect(nowOmap).To(Equal(omap))
				Expect(nowStats).To(Equal(stats))
			}
			calls := func(method string) func(*radosclient.WriteOp) bool {
				return func(w *radosclient.WriteOp) bool { return callsMethod(w.Steps(), method) }
			}
			// before runs do once, ahead of the first write of gw's that match
			// takes.
			before := func(match func(*radosclient.WriteOp) bool, do func()) {
				c.set(onFirstMatching(match, func(send sendFunc) (uint64, error) {
					defer GinkgoRecover()
					do()
					return send()
				}))
			}
			// heldSuggestion lists b through gw and holds the suggestion that
			// sends until let is called, which returns its answer once gw is done
			// with it.
			heldSuggestion := func(ctx context.Context) (let func() error) {
				GinkgoHelper()
				arrived, release, answer := make(chan struct{}), make(chan struct{}), make(chan error, 1)
				hc := &aroundCluster{Cluster: f.c}
				hc.set(onFirstMatching(calls("dir_suggest_changes"), func(send sendFunc) (uint64, error) {
					close(arrived)
					<-release
					ver, err := send()
					answer <- err
					return ver, err
				}))
				st, err := driver.Open(ctx, hc, conf(nil), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(st.Close)
				_, err = st.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
				Expect(err).NotTo(HaveOccurred())
				Eventually(ctx, arrived).WithTimeout(5*time.Second).Should(BeClosed(), "the listing's suggestion")
				return func() error {
					GinkgoHelper()
					close(release)
					var err error
					Eventually(ctx, answer).WithTimeout(5 * time.Second).Should(Receive(&err))
					Eventually(func() bool { return driver.SuggestionsDoneForTest(st) }).WithTimeout(5*time.Second).WithPolling(time.Millisecond).Should(BeTrue(), "the listing's suggestions end")
					return err
				}
			}

			for what, at := range map[string]func(*radosclient.WriteOp) bool{
				"an update suggested once the key's first PUT had written its head": calls("bucket_complete_op"),
				"a removal suggested before the key's first PUT wrote its head":     writesData,
			} {
				// suggested is k written with a suggestion of its entry held.
				suggested := func(ctx context.Context) (let func() error) {
					GinkgoHelper()
					before(at, func() { let = heldSuggestion(ctx) })
					put(ctx, gw, "k", "new")
					Expect(let).NotTo(BeNil(), "a listing met the PUT")
					return let
				}
				It("changes nothing when "+what+" lands after a DELETE without a version", func(ctx SpecContext) {
					let := suggested(ctx)
					remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
					omap, stats := shard()
					Expect(omap).To(HaveKey("k"), "the version marker")
					err := let()
					unchanged(omap, stats)
					Expect(err).To(MatchError(radosclient.ErrCanceled))
				})
				It("changes nothing when "+what+" lands after a DELETE of the null version", func(ctx SpecContext) {
					let := suggested(ctx)
					remove(ctx, gw, null, op.DeleteParams{})
					err := let()
					Expect(f.listed(ctx)).To(BeEmpty())
					omap, stats := shard()
					Expect(omap).To(BeEmpty())
					Expect(stats).To(BeEmpty())
					Expect(err).To(MatchError(radosclient.ErrCanceled))
				})
				It("changes nothing when "+what+" lands between the unlink of the null version and the clear of its OLH", func(ctx SpecContext) {
					let := suggested(ctx)
					cleared := false
					before(calls("bucket_clear_olh"), func() {
						cleared = true
						omap, stats := shard()
						err := let()
						unchanged(omap, stats)
						Expect(err).To(MatchError(radosclient.ErrCanceled))
					})
					remove(ctx, gw, null, op.DeleteParams{})
					Expect(cleared).To(BeTrue())
					Expect(f.listed(ctx)).To(BeEmpty())
				})
			}
			It("sends nothing for an entry a DELETE took between the listing's reply and its head check", func(ctx SpecContext) {
				var listed atomic.Bool
				before(calls("bucket_complete_op"), func() {
					hc := &aroundCluster{Cluster: f.c}
					st, err := driver.Open(ctx, hc, conf(nil), driver.Options{Release: &rel})
					Expect(err).NotTo(HaveOccurred())
					DeferCleanup(st.Close)
					var once atomic.Bool
					hc.setBeforeRead(func(r *radosclient.ReadOp) {
						if callsMethod(r.Steps(), "bucket_list") {
							listed.Store(true)
						} else if listed.Load() && once.CompareAndSwap(false, true) {
							defer GinkgoRecover()
							remove(ctx, f.other, meta.ObjKey{Name: "k"}, op.DeleteParams{})
						}
					})
					_, err = st.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
					Expect(err).NotTo(HaveOccurred())
					Expect(once.Load()).To(BeTrue())
					Eventually(func() bool { return driver.SuggestionsDoneForTest(st) }).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeTrue())
					Expect(f.c.Suggestions(rookIndexPool, "", oid)).To(BeEmpty())
				})
				put(ctx, gw, "k", "new")
				Expect(listed.Load()).To(BeTrue())
			})
			It("reads the entry it compares before the head", func(ctx SpecContext) {
				var reads []string
				before(calls("bucket_complete_op"), func() {
					hc := &aroundCluster{Cluster: f.c}
					st, err := driver.Open(ctx, hc, conf(nil), driver.Options{Release: &rel})
					Expect(err).NotTo(HaveOccurred())
					DeferCleanup(st.Close)
					hc.setBeforeRead(func(r *radosclient.ReadOp) {
						for _, step := range r.Steps() {
							switch step := step.(type) {
							case *radosclient.OmapGetValsByKeysStep:
								reads = append(reads, "entry "+strings.Join(step.Keys, ","))
							case *radosclient.GetXattrsStep:
								reads = append(reads, "head")
							}
						}
					})
					_, err = st.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
					Expect(err).NotTo(HaveOccurred())
					Eventually(func() bool { return driver.SuggestionsDoneForTest(st) }).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeTrue())
				})
				put(ctx, gw, "k", "new")
				Expect(reads).To(Equal([]string{"entry k", "head"}))
			})

			// abandon leaves name with the pending op of a gateway that died after
			// it prepared a PUT and, with head, had written its head.
			abandon := func(ctx context.Context, name string, head bool) {
				GinkgoHelper()
				at := writesData
				if head {
					at = calls("bucket_complete_op")
				}
				hc := &aroundCluster{Cluster: f.c}
				dead := false
				hc.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if dead = dead || at(w); dead {
						return 0, radosclient.ErrClosed
					}
					return send()
				})
				st, err := driver.Open(ctx, hc, conf(nil), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(st.Close)
				_, err = st.PutObject(ctx, rec, meta.ObjKey{Name: name}, strings.NewReader("dead"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 4})
				Expect(err == nil).To(Equal(head), "the PUT's answer: %v", err)
				settle(st)
				en, ok := f.c.Entry(rookIndexPool, "", oid, name)
				Expect(ok).To(BeTrue())
				Expect(en.PendingMap).NotTo(BeEmpty())
			}
			// sameShard is n names on k's shard, k first.
			sameShard := func(n int) []string {
				names := []string{"k"}
				for i := 0; len(names) < n; i++ {
					if name := fmt.Sprintf("n%03d", i); indexShardOID(rec, name) == oid {
						names = append(names, name)
					}
				}
				return names
			}
			later := func() {
				f.c.SetClock(func() time.Time { return time.Now().Add(3 * time.Minute) })
			}
			for what, head := range map[string]bool{"once its head was written": true, "before its head was written": false} {
				It("repairs an entry a gateway that died left pending "+what+", once the tag timeout is over", func(ctx SpecContext) {
					abandon(ctx, "k", head)
					later()
					_, err := gw.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
					Expect(err).NotTo(HaveOccurred())
					Eventually(func(g Gomega) {
						en, ok := f.c.Entry(rookIndexPool, "", oid, "k")
						g.Expect(ok).To(Equal(head))
						g.Expect(en.Exists).To(Equal(head))
						g.Expect(en.PendingMap).To(BeEmpty())
					}).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(Succeed())
					_, stats := shard()
					want := map[uint8]rgwcls.CategoryStats{}
					if head {
						want[rgwcls.CategoryMain] = rgwcls.CategoryStats{NumEntries: 1, TotalSize: 4, TotalSizeRounded: 4096, ActualSize: 4}
					}
					Expect(stats).To(Equal(want))
				})
			}
			It("repairs a shard's other entries when one changed, and sends that one no more", func(ctx SpecContext) {
				names := sameShard(3)
				for _, name := range names {
					abandon(ctx, name, true)
				}
				later()
				let := heldSuggestion(ctx)
				remove(ctx, f.other, meta.ObjKey{Name: names[1]}, op.DeleteParams{})
				Expect(let()).To(MatchError(radosclient.ErrCanceled))
				for i, name := range names {
					en, ok := f.c.Entry(rookIndexPool, "", oid, name)
					Expect(ok).To(BeTrue(), name)
					Expect(en.PendingMap).To(BeEmpty(), name)
					Expect(en.Exists).To(Equal(i != 1), name)
					wantFlag := uint16(0)
					if i == 1 {
						wantFlag = rgwcls.FlagVerMarker
					}
					Expect(en.Flags&rgwcls.FlagVerMarker).To(BeEquivalentTo(wantFlag), name)
				}
				var sent []string
				for _, s := range f.c.Suggestions(rookIndexPool, "", oid) {
					sent = append(sent, s.Entry.Key.Name)
				}
				Expect(sent).To(ConsistOf(names[0], names[1], names[2], names[0], names[2]), "both writes' suggestions")
			})
			It("sends a refused write once more alone", func(ctx SpecContext) {
				names := sameShard(3)
				for _, name := range names {
					abandon(ctx, name, true)
				}
				later()
				sends := 0
				c.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if callsMethod(w.Steps(), "dir_suggest_changes") {
						if sends < len(names) {
							remove(ctx, f.other, meta.ObjKey{Name: names[sends]}, op.DeleteParams{})
						}
						sends++
					}
					return send()
				})
				_, err := gw.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10})
				Expect(err).NotTo(HaveOccurred())
				Eventually(func() bool { return driver.SuggestionsDoneForTest(gw) }).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeTrue())
				Expect(sends).To(Equal(2))
			})

			// Only a radosgw's write naming a versionId gives a key of such a bucket
			// versions, and with them a version marker.
			Describe("on a bucket never versioned", func() {
				BeforeEach(func(ctx SpecContext) {
					rec.Info.Flags = 0
					Expect(f.s.PutBucketInfo(ctx, rec)).To(Succeed())
					rec = f.record(ctx, f.s)
				})
				version := func(ctx context.Context, name, instance string) {
					GinkgoHelper()
					_, err := f.other.PutObject(ctx, rec, meta.ObjKey{Name: name, Instance: instance}, strings.NewReader("version"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 7})
					Expect(err).NotTo(HaveOccurred())
					settle(f.other)
				}
				for what, at := range map[string]func(*radosclient.WriteOp) bool{
					"an update suggested once the key's first PUT had written its head": calls("bucket_complete_op"),
					"a removal suggested before the key's first PUT wrote its head":     writesData,
				} {
					for _, tc := range []struct {
						after string
						write []string // the instances written in order, "" being a DELETE without a version
						left  []string
					}{
						{"a write of a version", []string{"v1"}, []string{"", "v1"}},
						{"a write of a version and a DELETE without one", []string{"v1", ""}, []string{"v1"}},
						{"a write of the version null and a DELETE without one", []string{meta.NullInstance, ""}, nil},
						{"a DELETE without a version and a write of one", []string{"", "v1"}, []string{"v1"}},
					} {
						It("changes nothing when "+what+" lands after "+tc.after, func(ctx SpecContext) {
							var let func() error
							before(at, func() { let = heldSuggestion(ctx) })
							put(ctx, gw, "k", "new")
							Expect(let).NotTo(BeNil(), "a listing met the PUT")
							for _, instance := range tc.write {
								if instance != "" {
									version(ctx, "k", instance)
									continue
								}
								remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
							}
							omap, stats := shard()
							err := let()
							unchanged(omap, stats)
							if _, versions := omap[rgwcls.OLHDataKey("k")]; versions {
								Expect(err).To(MatchError(radosclient.ErrCanceled))
							}
							listed := func() (instances []string) {
								for _, key := range f.listed(ctx) {
									instances = append(instances, key.Instance)
								}
								slices.Sort(instances)
								return instances
							}
							Expect(listed()).To(Equal(tc.left))
							put(ctx, gw, "k", "newer")
							remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
							Expect(listed()).To(Equal(slices.DeleteFunc(slices.Clone(tc.left), func(in string) bool { return in == "" })))
						})
					}
				}
				It("changes nothing when it lands before a DELETE without a version unlinks the null version's marker", func(ctx SpecContext) {
					var let func() error
					before(calls("bucket_complete_op"), func() { let = heldSuggestion(ctx) })
					put(ctx, gw, "k", "new")
					version(ctx, "k", "v1")
					landed := false
					before(calls("bucket_unlink_instance"), func() {
						landed = true
						omap, stats := shard()
						err := let()
						unchanged(omap, stats)
						Expect(err).To(MatchError(radosclient.ErrCanceled))
					})
					remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
					Expect(landed).To(BeTrue())
					Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{{Name: "k", Instance: "v1"}}))
				})
				It("changes nothing when its listing read the bucket before versioning was set on it", func(ctx SpecContext) {
					var let func() error
					before(calls("bucket_complete_op"), func() { let = heldSuggestion(ctx) })
					put(ctx, gw, "k", "new")
					f.setFlags(ctx, meta.BucketVersioned|meta.BucketVersionsSuspended)
					rec = f.record(ctx, f.s)
					remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
					omap, stats := shard()
					Expect(omap).To(HaveKey("k"), "the version marker")
					err := let()
					unchanged(omap, stats)
					Expect(err).To(MatchError(radosclient.ErrCanceled))
				})
				It("repairs a shard's other entries when a key got a version, and sends that one no more", func(ctx SpecContext) {
					names := sameShard(3)
					for _, name := range names {
						abandon(ctx, name, true)
					}
					later()
					let := heldSuggestion(ctx)
					version(ctx, names[1], "v1")
					Expect(let()).To(MatchError(radosclient.ErrCanceled))
					for i, name := range names {
						en, ok := f.c.Entry(rookIndexPool, "", oid, name)
						Expect(ok).To(BeTrue(), name)
						Expect(en.Exists).To(Equal(i != 1), name)
						Expect(en.PendingMap).To(BeEmpty(), name)
						if i == 1 {
							Expect(en.Flags).To(Equal(rgwcls.FlagVerMarker), name)
						}
					}
					var sent []string
					for _, s := range f.c.Suggestions(rookIndexPool, "", oid) {
						sent = append(sent, s.Entry.Key.Name)
					}
					Expect(sent).To(ConsistOf(names[0], names[1], names[2], names[0], names[2]), "both writes' suggestions")
				})
			})

			It("costs a listing with nothing to repair, one of a bucket never versioned, and a delete of a key with its head no op", func(ctx SpecContext) {
				var reads, writes atomic.Int64
				cost := func(do func()) string {
					reads.Store(0)
					writes.Store(0)
					do()
					Eventually(func() bool { return driver.SuggestionsDoneForTest(gw) }).WithTimeout(5 * time.Second).WithPolling(time.Millisecond).Should(BeTrue())
					settle(gw)
					return fmt.Sprintf("%d reads, %d writes", reads.Load(), writes.Load())
				}
				c.setBeforeRead(func(*radosclient.ReadOp) { reads.Add(1) })
				c.set(func(_ *radosclient.WriteOp, send sendFunc) (uint64, error) {
					writes.Add(1)
					return send()
				})
				list := func(rec *op.BucketRecord, unordered ...bool) func() {
					return func() {
						for _, unordered := range unordered {
							res, err := gw.ListObjects(ctx, rec, op.ListObjectsParams{ListVersions: true, MaxKeys: 10, AllowUnordered: unordered})
							Expect(err).NotTo(HaveOccurred())
							Expect(res.Entries).To(HaveLen(1))
						}
					}
				}
				put(ctx, gw, "k", "new")
				Expect(cost(list(rec, false, true))).To(Equal("22 reads, 0 writes"), "a listing with nothing to repair")
				Expect(cost(func() { remove(ctx, gw, null, op.DeleteParams{}) })).To(Equal("7 reads, 8 writes"), "a DELETE of the null version")
				put(ctx, gw, "k", "new")
				Expect(cost(func() { remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{}) })).To(Equal("6 reads, 7 writes"), "a DELETE without a version")
				remove(ctx, gw, null, op.DeleteParams{})
				abandon(ctx, "k", true)
				later()
				never := *rec
				never.Info.Flags = 0
				Expect(cost(list(&never, false))).To(Equal("12 reads, 1 writes"), "a listing that repairs an entry of a bucket never versioned")
				Expect(f.c.Suggestions(rookIndexPool, "", oid)).NotTo(BeEmpty())
			})

			written := func(ctx context.Context) rgwcls.DirEntry {
				GinkgoHelper()
				put(ctx, gw, "k", "new")
				en, ok := f.c.Entry(rookIndexPool, "", oid, "k")
				Expect(ok).To(BeTrue())
				return en
			}
			// overMarker leaves k listed with no data by a late update over the
			// marker of a DELETE without a version, and beforeClear by one over
			// the marker a DELETE of the null version is about to clear.
			overMarker := func(ctx context.Context) {
				GinkgoHelper()
				en := written(ctx)
				remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
				landLateUpdate(ctx, f.c, oid, en, rel)
			}
			beforeClear := func(ctx context.Context) {
				GinkgoHelper()
				en := written(ctx)
				before(calls("bucket_clear_olh"), func() { landLateUpdate(ctx, f.c, oid, en, rel) })
				remove(ctx, gw, null, op.DeleteParams{})
			}
			for where, dataless := range map[string]func(ctx context.Context){
				"over the marker of a DELETE without a version":                   overMarker,
				"over the marker a DELETE of the null version was about to clear": beforeClear,
			} {
				It("leaves nothing of a key a late update of radosgw's listed "+where+" after one DELETE of its null version", func(ctx SpecContext) {
					dataless(ctx)
					Expect(f.listed(ctx)).To(ContainElement(meta.ObjKey{Name: "k"}))
					Expect(remove(ctx, f.s, null, op.DeleteParams{}).VersionID).To(Equal(meta.NullInstance))
					Expect(f.listed(ctx)).To(BeEmpty())
					omap, stats := shard()
					Expect(omap).To(BeEmpty())
					Expect(stats).To(BeEmpty())
					Expect(f.data(rec)).To(BeEmpty())
				})
				It("removes the bucket of a key a late update of radosgw's listed "+where+" in one purge", func(ctx SpecContext) {
					dataless(ctx)
					Expect(f.removeBucket(ctx, false)).To(Succeed())
					f.gone(ctx, rec)
				})
				It("removes the bucket of a key a late update of radosgw's listed "+where+" in one bypass-gc purge", func(ctx SpecContext) {
					dataless(ctx)
					Expect(f.removeBucket(ctx, true)).To(Succeed())
					f.gone(ctx, rec)
				})
			}
			It("takes a late update of radosgw's with the OLH entry that waits for its clear", func(ctx SpecContext) {
				en := written(ctx)
				held := false
				before(calls("bucket_clear_olh"), func() {
					held = true
					landLateUpdate(ctx, f.c, oid, en, rel)
					remove(ctx, f.other, null, op.DeleteParams{})
					omap, stats := shard()
					Expect(omap).To(BeEmpty(), "no marker, and no OLH entry it would stand for")
					Expect(stats).To(BeEmpty())
				})
				remove(ctx, gw, null, op.DeleteParams{})
				Expect(held).To(BeTrue())
				omap, stats := shard()
				Expect(omap).To(BeEmpty())
				Expect(stats).To(BeEmpty())
			})
			for how, dies := range map[string]bool{"goes on": false, "never comes": true} {
				It("lists a PUT that a DELETE of the null version overtook over a late update, when the clear of the key's OLH "+how, func(ctx SpecContext) {
					en := written(ctx)
					raced := false
					c.set(onFirstMatching(calls("bucket_clear_olh"), func(send sendFunc) (uint64, error) {
						defer GinkgoRecover()
						landLateUpdate(ctx, f.c, oid, en, rel)
						hc := &aroundCluster{Cluster: f.c}
						st, err := driver.Open(ctx, hc, conf(nil), driver.Options{Release: &rel})
						Expect(err).NotTo(HaveOccurred())
						DeferCleanup(st.Close)
						hc.set(onFirstMatching(calls("bucket_prepare_op"), func(prepare sendFunc) (uint64, error) {
							raced = true
							remove(ctx, f.other, null, op.DeleteParams{})
							return prepare()
						}))
						put(ctx, st, "k", "newer")
						if dies {
							return 0, radosclient.ErrCanceled
						}
						return send()
					}))
					remove(ctx, gw, null, op.DeleteParams{})
					Expect(raced).To(BeTrue(), "the DELETE ran after the PUT read the key and before its prepare")
					Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{{Name: "k"}}))
					st, err := f.s.StatObject(ctx, rec, null)
					Expect(err).NotTo(HaveOccurred())
					Expect(st.Exists).To(BeTrue())
					_, stats := shard()
					Expect(stats[rgwcls.CategoryMain].NumEntries).To(BeEquivalentTo(1))
				})
			}
			It("leaves the OLH entry that waits for its clear when the null version's data entry turns up behind it", func(ctx SpecContext) {
				beforeClear(ctx)
				en, ok := f.c.Entry(rookIndexPool, "", oid, "k")
				Expect(ok).To(BeTrue())
				olh := rgwcls.OLHEntry{Key: rgwcls.ObjKey{Name: "k"}, PendingRemoval: true, Epoch: 3, Tag: "tag"}
				data := rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false)
				set := func(key string, val []byte) {
					GinkgoHelper()
					p, err := f.c.Pool(ctx, rookIndexPool, "")
					Expect(err).NotTo(HaveOccurred())
					w := radosclient.NewWriteOp()
					w.OmapSet(map[string][]byte{key: val})
					_, err = p.Write(ctx, oid, w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())
				}
				set(rgwcls.OLHDataKey("k"), encodeAt(olh, rel))
				removals := 0
				c.set(func(w *radosclient.WriteOp, send sendFunc) (uint64, error) {
					if !callsMethod(w.Steps(), "dir_suggest_changes") {
						return send()
					}
					defer GinkgoRecover()
					if removals++; removals == 1 {
						set(data, encodeAt(en, rel))
						omap, stats := shard()
						ver, err := send()
						unchanged(omap, stats)
						Expect(err).To(MatchError(radosclient.ErrCanceled))
						return ver, err
					}
					ver, err := send()
					Expect(err).NotTo(HaveOccurred())
					Expect(f.c.Object(rookIndexPool, "", oid).Omap).To(HaveKey(rgwcls.OLHDataKey("k")))
					marker, ok := f.c.Entry(rookIndexPool, "", oid, "k")
					Expect(ok).To(BeTrue())
					Expect(marker.Flags).To(Equal(rgwcls.FlagVerMarker), "the data entry is reached through the marker alone")
					return ver, err
				})
				remove(ctx, gw, null, op.DeleteParams{})
				Expect(removals).To(Equal(2))
			})
			It("reads the key again when its OLH entry changes before the version marker goes back", func(ctx SpecContext) {
				overMarker(ctx)
				raced := false
				c.set(onFirstMatching(calls("dir_suggest_changes"), func(send sendFunc) (uint64, error) {
					defer GinkgoRecover()
					raced = true
					olh, ok := f.c.OLHEntry(rookIndexPool, "", oid, "k")
					Expect(ok).To(BeTrue())
					olh.Epoch++
					p, err := f.c.Pool(ctx, rookIndexPool, "")
					Expect(err).NotTo(HaveOccurred())
					w := radosclient.NewWriteOp()
					w.OmapSet(map[string][]byte{rgwcls.OLHDataKey("k"): encodeAt(olh, rel)})
					_, err = p.Write(ctx, oid, w, radosclient.OpFlagNone)
					Expect(err).NotTo(HaveOccurred())
					omap, stats := shard()
					ver, err := send()
					unchanged(omap, stats)
					Expect(err).To(MatchError(radosclient.ErrCanceled))
					return ver, err
				}))
				remove(ctx, gw, null, op.DeleteParams{})
				Expect(raced).To(BeTrue())
				omap, stats := shard()
				Expect(omap).To(BeEmpty())
				Expect(stats).To(BeEmpty())
			})
			if rel == denc.Tentacle {
				for where, dataless := range map[string]func(ctx context.Context) error{
					"beside an OLH entry with a version": func(ctx context.Context) error { overMarker(ctx); return nil },
					"beside an OLH entry that waits for its clear": func(ctx context.Context) error {
						en := written(ctx)
						refused := failWith(syscall.ECANCELED)
						c.set(func(o *radosclient.WriteOp, send sendFunc) (uint64, error) {
							if calls("bucket_clear_olh")(o) {
								return refused(send)
							}
							return send()
						})
						_, err := gw.DeleteObject(ctx, rec, null, op.DeleteParams{})
						Expect(err).To(MatchError(op.ErrUnknown), "each clear it sent was refused")
						c.set(nil)
						landLateUpdate(ctx, f.c, oid, en, rel)
						return nil
					},
				} {
					It("changes nothing on a shard whose reshard logs its writes, "+where, SpecTimeout(time.Minute), func(ctx SpecContext) {
						Expect(dataless(ctx)).To(Succeed())
						Expect(f.c.Object(rookIndexPool, "", oid).Omap).To(HaveKey(rgwcls.OLHDataKey("k")))
						omap, stats := shard()
						setReshardStatus(ctx, f.c, oid, rgwcls.ReshardInLogRecord)
						_, err := f.s.DeleteObject(ctx, rec, null, op.DeleteParams{})
						Expect(err).To(MatchError(op.ErrSlowDown))
						unchanged(omap, stats)
						setReshardStatus(ctx, f.c, oid, rgwcls.ReshardNone)
						remove(ctx, f.s, null, op.DeleteParams{})
						omap, stats = shard()
						Expect(omap).To(BeEmpty())
						Expect(stats).To(BeEmpty())
					})
				}
			}
			It("logs the removal of a late update in a zone that logs data", func(ctx SpecContext) {
				overMarker(ctx)
				logData(f.c)
				st, err := driver.Open(ctx, f.c, conf(nil), driver.Options{Release: &rel})
				Expect(err).NotTo(HaveOccurred())
				DeferCleanup(st.Close)
				Expect(st.Zone().LogData).To(BeTrue())
				remove(ctx, st, null, op.DeleteParams{})
				sent := f.c.Suggestions(rookIndexPool, "", oid)
				Expect(sent).NotTo(BeEmpty())
				Expect(sent[len(sent)-1]).To(And(HaveField("Op", rgwcls.SuggestRemove), HaveField("Log", true)))
			})
			It("removes the data of a null version whose head has no ETag", func(ctx SpecContext) {
				put(ctx, gw, "k", "new")
				p, err := f.c.Pool(ctx, testDataPool, "")
				Expect(err).NotTo(HaveOccurred())
				w := radosclient.NewWriteOp()
				w.RmXattr(meta.AttrETag)
				_, err = p.Write(ctx, f.data(rec)[0], w, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				sent := len(f.c.Suggestions(rookIndexPool, "", oid))
				remove(ctx, gw, null, op.DeleteParams{})
				Expect(f.c.Suggestions(rookIndexPool, "", oid)).To(HaveLen(sent), "its entry is not one without data")
				Expect(f.data(rec)).To(BeEmpty())
				omap, stats := shard()
				Expect(omap).To(BeEmpty())
				Expect(stats).To(BeEmpty())
			})
			It("answers a DELETE of the null version whose condition only the entry without data met 412, with the entry gone", func(ctx SpecContext) {
				overMarker(ctx)
				_, err := f.s.DeleteObject(ctx, rec, null, op.DeleteParams{IfMatch: `"` + md5hex("new") + `"`})
				Expect(err).To(MatchError(op.ErrPreconditionFailed))
				Expect(f.listed(ctx)).To(HaveLen(1), "the null delete marker is what is left")
				_, stats := shard()
				Expect(stats).To(BeEmpty())
			})
			It("puts no version marker back once the OLH it stood for is cleared", func(ctx SpecContext) {
				en := written(ctx)
				raced := false
				c.set(onFirstMatching(calls("bucket_clear_olh"), func(send sendFunc) (ver uint64, err error) {
					defer GinkgoRecover()
					landLateUpdate(ctx, f.c, oid, en, rel)
					hc := &aroundCluster{Cluster: f.c}
					st, oerr := driver.Open(ctx, hc, conf(nil), driver.Options{Release: &rel})
					Expect(oerr).NotTo(HaveOccurred())
					DeferCleanup(st.Close)
					hc.set(onFirstMatching(calls("dir_suggest_changes"), func(remove sendFunc) (uint64, error) {
						raced = true
						ver, err = send()
						return remove()
					}))
					remove(ctx, st, null, op.DeleteParams{})
					return ver, err
				}))
				remove(ctx, gw, null, op.DeleteParams{})
				Expect(raced).To(BeTrue(), "the clear met the removal")
				omap, stats := shard()
				Expect(omap).To(BeEmpty())
				Expect(stats).To(BeEmpty())
			})
			It("keeps a PUT that lands before the version marker would go back", func(ctx SpecContext) {
				en := written(ctx)
				raced := false
				before(calls("bucket_clear_olh"), func() {
					landLateUpdate(ctx, f.c, oid, en, rel)
					hc := &aroundCluster{Cluster: f.c}
					st, err := driver.Open(ctx, hc, conf(nil), driver.Options{Release: &rel})
					Expect(err).NotTo(HaveOccurred())
					DeferCleanup(st.Close)
					hc.set(onFirstMatching(calls("dir_suggest_changes"), func(send sendFunc) (uint64, error) {
						defer GinkgoRecover()
						raced = true
						put(ctx, f.other, "k", "newer")
						omap, stats := shard()
						ver, err := send()
						unchanged(omap, stats)
						Expect(err).To(MatchError(radosclient.ErrCanceled))
						return ver, err
					}))
					remove(ctx, st, null, op.DeleteParams{})
				})
				remove(ctx, gw, null, op.DeleteParams{})
				Expect(raced).To(BeTrue(), "the PUT met the removal")
			})
			It("takes a late update of radosgw's for a caller that read no null version", func(ctx SpecContext) {
				overMarker(ctx)
				st, err := f.s.StatObject(ctx, rec, null)
				Expect(err).NotTo(HaveOccurred())
				Expect(st.Exists).To(BeFalse())
				remove(ctx, f.s, null, op.DeleteParams{Expect: st})
				omap, stats := shard()
				Expect(omap).To(BeEmpty())
				Expect(stats).To(BeEmpty())
			})
			It("takes a late update of radosgw's and the null delete marker below it, and keeps the key's named version", func(ctx SpecContext) {
				en := written(ctx)
				remove(ctx, gw, meta.ObjKey{Name: "k"}, op.DeleteParams{})
				on := *rec
				on.Info.Flags &^= meta.BucketVersionsSuspended
				v1 := meta.ObjKey{Name: "k", Instance: meta.NewInstance()}
				_, err := gw.PutObject(ctx, &on, v1, strings.NewReader("v1"), op.PutParams{Attrs: attrsWithACL(aliceOwner), Size: 2})
				Expect(err).NotTo(HaveOccurred())
				settle(gw)
				_, was := shard()
				landLateUpdate(ctx, f.c, oid, en, rel)
				Expect(remove(ctx, f.s, null, op.DeleteParams{}).DeleteMarker).To(BeTrue(), "the null version is the delete marker")
				Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{v1}))
				_, stats := shard()
				Expect(stats).To(Equal(was))
				marker, ok := f.c.Entry(rookIndexPool, "", oid, "k")
				Expect(ok).To(BeTrue())
				Expect(marker.Flags).To(Equal(rgwcls.FlagVerMarker))
				Expect(marker.Exists).To(BeFalse())
				put(ctx, gw, "k", "after")
				Expect(f.listed(ctx)).To(Equal([]meta.ObjKey{{Name: "k"}, v1}), "the key takes a null write as before")
			})
			It("takes a late update of radosgw's whose ETag a DELETE of the null version names", func(ctx SpecContext) {
				beforeClear(ctx)
				_, err := f.s.DeleteObject(ctx, rec, null, op.DeleteParams{IfMatch: `"` + md5hex("other") + `"`})
				Expect(err).To(MatchError(op.ErrPreconditionFailed))
				Expect(f.listed(ctx)).NotTo(BeEmpty())
				remove(ctx, f.s, null, op.DeleteParams{IfMatch: `"` + md5hex("new") + `"`})
				omap, stats := shard()
				Expect(omap).To(BeEmpty())
				Expect(stats).To(BeEmpty())
			})
			It("keeps a PUT under way on a key listed without data from being taken for one", func(ctx SpecContext) {
				beforeClear(ctx)
				sent := len(f.c.Suggestions(rookIndexPool, "", oid))
				met := false
				before(writesData, func() {
					met = true
					_, err := f.other.DeleteObject(ctx, rec, null, op.DeleteParams{})
					Expect(err).NotTo(HaveOccurred())
				})
				put(ctx, gw, "k", "newer")
				Expect(met).To(BeTrue())
				Expect(f.c.Suggestions(rookIndexPool, "", oid)).To(HaveLen(sent), "no removal of the entry the PUT prepared")
			})
			It("starts a DELETE of the null version again when the entry it found without data changed", func(ctx SpecContext) {
				beforeClear(ctx)
				raced := false
				before(calls("dir_suggest_changes"), func() {
					raced = true
					put(ctx, f.other, "k", "newer")
				})
				remove(ctx, gw, null, op.DeleteParams{})
				Expect(raced).To(BeTrue(), "the DELETE took the entry")
				Expect(f.listed(ctx)).To(BeEmpty())
				Expect(f.data(rec)).To(BeEmpty())
				omap, stats := shard()
				Expect(omap).To(BeEmpty())
				Expect(stats).To(BeEmpty())
			})
		})
	}
})

// indexKeyObjectName is the object name an index shard key belongs to, the
// name every key of it is hashed by: a list key's name before its NUL, an
// instance key's between its prefix and NUL, an OLH key's after its prefix.
func indexKeyObjectName(k string) string {
	if rest, ok := strings.CutPrefix(k, "\x801000_"); ok {
		name, _, _ := strings.Cut(rest, "\x00")
		return name
	}
	if rest, ok := strings.CutPrefix(k, "\x801001_"); ok {
		return rest
	}
	name, _, _ := strings.Cut(k, "\x00")
	if key, ok := meta.ParseIndexKeyName(name); ok {
		return key.Name
	}
	return name
}

// lastListOp decodes the bucket_list request of the last read op run on the
// index shard oid.
func lastListOp(c *fakerados.Cluster, oid string) rgwcls.ListOp {
	GinkgoHelper()
	steps := c.LastRead(rookIndexPool, "", oid).Steps()
	Expect(steps).To(HaveLen(1))
	x, ok := steps[0].(*radosclient.ExecStep)
	Expect(ok).To(BeTrue())
	Expect(x.Method).To(Equal("bucket_list"))
	d := denc.NewDecoder(x.In)
	l := rgwcls.DecodeListOp(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return l
}
