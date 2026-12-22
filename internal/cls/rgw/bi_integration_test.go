//go:build integration

package rgw_test

import (
	"context"
	"errors"
	"fmt"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/radosclient/goceph"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// The driver's specs of an abort's search rest on fakerados's bi_list, so
// every call here is made on an OSD and on the emulator, over the same omap,
// and the two answers must be one.
var _ = Describe("bi_list on an OSD and on the emulator", Label("integration"), func() {
	// nonASCII is a name whose plain keys sort past the class's prefix.
	const nonASCII = "é"
	var (
		osd, emulator radosclient.Pool
		oid           string
	)

	BeforeEach(func(ctx SpecContext) {
		cluster, err := goceph.Connect(ctx, goceph.Config{ConfigFile: cephtest.Conf()})
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(cluster.Close()).To(Succeed()) })
		osd, err = cluster.Pool(ctx, cephtest.TestPool, "")
		Expect(err).NotTo(HaveOccurred())
		DeferCleanup(func() { Expect(osd.Close()).To(Succeed()) })

		fake := fakerados.New()
		fake.RegisterClassMethods(rgw.Class, fakerados.RGWClass(), fakerados.RGWMethods, fakerados.RGWWriteMethods)
		emulator, err = fake.Pool(ctx, cephtest.TestPool, "")
		Expect(err).NotTo(HaveOccurred())

		oid = fmt.Sprintf("cls-rgw-bi-list-%d", time.Now().UnixNano())
		DeferCleanup(func(ctx SpecContext) {
			w := radosclient.NewWriteOp()
			w.Remove()
			_, err := osd.Write(ctx, oid, w, radosclient.OpFlagNone)
			Expect(err).To(Or(Succeed(), MatchError(radosclient.ErrNotFound)))
		})
	})

	dir := func(name, instance string) []byte {
		en := rgw.NewDirEntry()
		en.Key = rgw.ObjKey{Name: name, Instance: instance}
		en.Exists, en.Tag = true, "write-"+instance
		return encodeAt(en, denc.Squid)
	}
	// versions adds to omap the entries of versions first to last of name: an
	// instance entry each, a list entry for the first listed, and the OLH
	// entry and the plain key's marker that go with a list entry.
	versions := func(omap map[string][]byte, name string, n, listed int) {
		for i := range n {
			key := rgw.ObjKey{Name: name, Instance: fmt.Sprintf("v%04d", i)}
			omap[rgw.InstanceIndexKey(key, false)] = dir(name, key.Instance)
			if i < listed {
				omap[rgw.ListIndexKey(key, uint64(i+2))] = dir(name, key.Instance) //nolint:gosec // a handful
			}
		}
		if listed > 0 {
			omap[name] = dir(name, "")
			omap[rgw.OLHDataKey(name)] = encodeAt(rgw.OLHEntry{Key: rgw.ObjKey{Name: name, Instance: "v0000"}, Exists: true, Tag: "olh"}, denc.Squid)
		}
	}
	store := func(ctx context.Context, omap map[string][]byte) {
		GinkgoHelper()
		for _, p := range []radosclient.Pool{osd, emulator} {
			w := radosclient.NewWriteOp()
			w.Create(false)
			w.OmapSet(omap)
			_, err := p.Write(ctx, oid, w, radosclient.OpFlagNone)
			Expect(err).NotTo(HaveOccurred())
		}
	}
	// call sends one bi_list to p and returns its reply and its error.
	call := func(ctx context.Context, p radosclient.Pool, in []byte) (rgw.BIListRet, error) {
		r := radosclient.NewReadOp()
		res := r.Exec(rgw.Class, "bi_list", in)
		if _, err := p.Read(ctx, oid, r, radosclient.OpFlagNone); err != nil {
			return rgw.BIListRet{}, err
		}
		b, err := res.Bytes()
		if err != nil {
			return rgw.BIListRet{}, err
		}
		d := denc.NewDecoder(b)
		ret := rgw.DecodeBIListRet(d)
		return ret, d.Err()
	}
	shape := func(ret rgw.BIListRet) []string {
		out := make([]string, 0, len(ret.Entries)+1)
		for _, e := range ret.Entries {
			out = append(out, fmt.Sprintf("%d %q", e.Type, e.Idx))
		}
		return append(out, fmt.Sprintf("truncated %t", ret.IsTruncated))
	}
	// both sends l to the OSD and to the emulator, at both releases'
	// encodings, requires one answer of the four, and returns it.
	both := func(ctx context.Context, l rgw.BIListOp) (rgw.BIListRet, error) {
		GinkgoHelper()
		var want rgw.BIListRet
		var wantErr error
		for i, r := range releases {
			ret, err := call(ctx, osd, encodeAt(l, r))
			if i == 0 {
				want, wantErr = ret, err
			}
			for who, got := range map[string]func() (rgw.BIListRet, error){
				"the OSD":      func() (rgw.BIListRet, error) { return ret, err },
				"the emulator": func() (rgw.BIListRet, error) { return call(ctx, emulator, encodeAt(l, r)) },
			} {
				ret, err := got()
				if wantErr != nil {
					Expect(err).To(HaveOccurred(), "%s's answer to %+v at %s, where the OSD's is %v", who, l, r, wantErr)
					Expect(errnoOf(err)).To(Equal(errnoOf(wantErr)), "%s's answer to %+v at %s", who, l, r)
					continue
				}
				Expect(err).NotTo(HaveOccurred(), "%s's answer to %+v at %s", who, l, r)
				Expect(shape(ret)).To(Equal(shape(want)), "%s's answer to %+v at %s, against the OSD's", who, l, r)
				Expect(ret).To(Equal(want), "%s's entries' data for %+v at %s", who, l, r)
			}
		}
		return want, wantErr
	}

	// Every key a listing can stop at is a marker, with every page size from
	// none to more than the shard holds, so that each range's end meets each
	// page's end.
	It("answers every marker and page size alike", func(ctx SpecContext) {
		omap := map[string][]byte{"j": dir("j", ""), "ka": dir("ka", ""), nonASCII + "a": dir(nonASCII+"a", "")}
		versions(omap, "k", 3, 2)
		versions(omap, "kb", 1, 1)
		versions(omap, "unlinked", 2, 0)
		versions(omap, nonASCII, 2, 2)
		omap["unlinked"] = dir("unlinked", "")
		// n is versioned over a null version, whose instance entry is the
		// first key of the name's range.
		versions(omap, "n", 1, 1)
		omap[rgw.InstanceIndexKey(rgw.ObjKey{Name: "n"}, false)] = dir("n", "")
		store(ctx, omap)

		markers := []string{"", "\x80", "\x801000_", "\x801001_", "\x809999_", "z", "\xff"}
		for k := range omap {
			markers = append(markers, k)
		}
		for _, name := range []string{"", "k", "ka", "n", "unlinked", nonASCII, "absent"} {
			for _, marker := range markers {
				for limit := range uint32(len(omap) + 2) { //nolint:gosec // a handful
					_, err := both(ctx, rgw.BIListOp{Max: limit, NameFilter: name, Marker: marker})
					Expect(err).NotTo(HaveOccurred())
				}
			}
		}
	}, NodeTimeout(5*time.Minute))

	It("pages through more instance entries of a name than one reply holds", func(ctx SpecContext) {
		const n = 1200
		omap := map[string][]byte{}
		versions(omap, "k", n, 3)
		versions(omap, "kb", 2, 2)
		store(ctx, omap)
		for _, size := range []uint32{7, 600, 1000, 5000} {
			var got []string
			pages := 0
			for after, more := "", true; more; pages++ {
				Expect(pages).To(BeNumerically("<", n), "the listing ends")
				r := radosclient.NewReadOp()
				res := rgw.BIListInstances(r, "k", after, size, denc.Squid)
				_, err := osd.Read(ctx, oid, r, radosclient.OpFlagNone)
				Expect(err).NotTo(HaveOccurred())
				ret, err := res.Result()
				Expect(err).NotTo(HaveOccurred())
				same, err := both(ctx, rgw.BIListOp{Max: size, NameFilter: "k", Marker: max(after, "\x801000_")})
				Expect(err).NotTo(HaveOccurred())
				Expect(shape(ret)).To(Equal(shape(same)), "BIListInstances' call after %q", after)
				Expect(ret.Entries).NotTo(BeEmpty())
				Expect(len(ret.Entries)).To(BeNumerically("<=", min(size, 1000)), "one reply's entries")
				for _, e := range ret.Entries {
					after = e.Idx
					got = append(got, fmt.Sprintf("%d %q", e.Type, e.Idx))
				}
				more = ret.IsTruncated
			}
			want := make([]string, 0, n+1)
			for i := range n {
				want = append(want, fmt.Sprintf("%d %q", rgw.BIIndexInstance, rgw.InstanceIndexKey(rgw.ObjKey{Name: "k", Instance: fmt.Sprintf("v%04d", i)}, false)))
			}
			Expect(got).To(Equal(append(want, fmt.Sprintf("%d %q", rgw.BIIndexOLH, rgw.OLHDataKey("k")))), "every instance entry once, in pages of %d", size)
		}
	}, NodeTimeout(5*time.Minute))

	// The upstream defect of docs/ceph-upstream-bugs.md, "cls_rgw's bi_list
	// goes back to the instance entries from a non-ASCII marker", which a
	// release with its fix no longer shows. rgw-go sends no such marker.
	DescribeTable("goes back to the first instance entry from a marker past the special entries",
		func(ctx SpecContext, instances int, ends bool) {
			const page, pages = 1000, 10
			omap := map[string][]byte{}
			versions(omap, "k", instances, 1)
			for i := range 1500 {
				name := fmt.Sprintf("%s%04d", nonASCII, i)
				omap[name] = dir(name, "")
			}
			store(ctx, omap)

			seen, sent := map[string]int{}, 0
			marker, more := "", true
			for ; more && sent < pages; sent++ {
				ret, err := both(ctx, rgw.BIListOp{Max: page, Marker: marker})
				Expect(err).NotTo(HaveOccurred())
				for _, e := range ret.Entries {
					seen[e.Idx]++
					marker = e.Idx
				}
				more = ret.IsTruncated
			}
			const entry = "; an answer that changed changes the entry \"cls_rgw's bi_list goes back to the instance entries " +
				"from a non-ASCII marker\" in docs/ceph-upstream-bugs.md"
			first := rgw.InstanceIndexKey(rgw.ObjKey{Name: "k", Instance: "v0000"}, false)
			Expect(seen[first]).To(BeNumerically(">", 1), "the times the first instance entry is listed"+entry)
			Expect(more).To(Equal(!ends), "still truncated after %d pages of %d for %d entries"+entry, sent, page, len(omap))
			if ends {
				Expect(seen).To(HaveLen(len(omap)), "every entry is listed")
			} else {
				Expect(seen).NotTo(HaveKey(nonASCII+"1499"), "the last entry is never reached")
			}
		},
		Entry("and lists them twice when they do not fill a page", 5, true),
		Entry("and never ends when they do", 1200, false),
	)

	It("refuses a shard that is missing and an entry that does not decode", func(ctx SpecContext) {
		_, err := both(ctx, rgw.BIListOp{Max: 10, NameFilter: "k"})
		Expect(err).To(MatchError(radosclient.ErrNotFound))

		omap := map[string][]byte{}
		versions(omap, "k", 3, 1)
		omap[rgw.InstanceIndexKey(rgw.ObjKey{Name: "k", Instance: "v0001"}, false)] = []byte{1}
		store(ctx, omap)
		_, err = both(ctx, rgw.BIListOp{Max: 1, NameFilter: "k", Marker: "\x801000_"})
		Expect(err).NotTo(HaveOccurred(), "a page that ends before it")
		_, err = both(ctx, rgw.BIListOp{Max: 2, NameFilter: "k", Marker: "\x801000_"})
		Expect(err).To(HaveOccurred())
	})
})

// errnoOf is the errno an op or a class call failed with, 0 for another
// error.
func errnoOf(err error) int32 {
	if e, ok := errors.AsType[*radosclient.Error](err); ok {
		return e.Errno
	}
	return 0
}
