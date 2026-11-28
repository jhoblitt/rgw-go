package meta_test

import (
	"os"
	"path/filepath"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// legacyEntryPoint is an RGWBucketEntryPoint at struct version 8, the last
// version whose creation time is a u64 of whole seconds: an empty bucket, the
// empty owner id, not linked, and ctime seconds.
func legacyEntryPoint(ctime uint64) []byte {
	e := denc.NewEncoder()
	beginEnd(e, 8, 8, func() {
		meta.BucketID{}.Encode(e, denc.Squid)
		e.String("")
		e.Bool(false)
		e.U64(ctime)
	})
	return e.Bytes()
}

// legacyBucketInfo is an RGWBucketInfo at struct version 16, the last version
// whose creation time is a u64 of whole seconds: an empty bucket with every
// field versions 1 to 16 carry at its default, and ctime seconds.
func legacyBucketInfo(ctime uint64) []byte {
	e := denc.NewEncoder()
	beginEnd(e, 16, 4, func() {
		meta.BucketID{}.Encode(e, denc.Squid)
		e.String("") // owner id, v2
		e.U32(0)     // flags, v3
		e.String("") // zonegroup, v5
		e.U64(ctime) // creation time, v6
		meta.PlacementRule{}.Encode(e, denc.Squid)
		e.Bool(false) // has_instance_obj, v8
		meta.Quota{}.Encode(e, denc.Squid)
		e.U32(0)      // num_shards, v10
		e.U8(0)       // bucket_index_hash_type, v11
		e.Bool(false) // requester_pays, v12
		e.String("")  // tenant, v13
		e.Bool(false) // has_website, v14
		e.U32(0)      // index_type, v15
		e.Bool(false) // swift_versioning, v16
	})
	return e.Bytes()
}

// readCtimeFixture is testdata/ctime/name.
func readCtimeFixture(name string) []byte {
	GinkgoHelper()
	b, err := os.ReadFile(filepath.Join("testdata", "ctime", name))
	Expect(err).NotTo(HaveOccurred())
	return b
}

// ctimeFloors pairs each release with the dencoder image whose re-encoding the
// fixtures hold.
var ctimeFloors = []struct {
	tag string
	rel denc.Release
}{{"v19.2.7", denc.Squid}, {"v20.2.4", denc.Tentacle}}

// testdata/ctime holds, for each legacy creation time below, the stored
// encoding the spec builds — ep8-<case>.bin from legacyEntryPoint and
// bi16-<case>.bin from legacyBucketInfo — and what ceph-dencoder made of it in
// quay.io/ceph/ceph:v19.2.7 and :v20.2.4, as <name>.<tag>.reenc, <name> being
// the file's stem and <tag> the image's:
//
//	podman run --rm --network=none -v <in>:/in:ro -v <out>:/out \
//	  quay.io/ceph/ceph:<tag> ceph-dencoder type RGWBucketEntryPoint \
//	  import /in/<name>.bin decode encode export /out/<name>.<tag>.reenc
//
// and the same with type RGWBucketInfo. Each case's dumped creation time, the
// table's last argument, is the creation_time of the same run with dump_json
// in place of `encode export <file>`; the dumps are not committed, because
// dump_goldens_test.go already holds both types' whole dump to the corpus and
// the creation time is the only field that varies here. The corpus holds no
// object whose creation time is near real_time's limit, so there are no
// goldens for one.
var _ = Describe("a legacy bucket creation time against ceph-dencoder", func() {
	// real_clock::from_time_t multiplies the stored seconds by 10^9 and keeps
	// the product in timespan's u64 nanoseconds, so a count of 18446744074 or
	// more wraps. The instant each case expects is that product divided back
	// into seconds and nanoseconds, and the dump is utime_t::gmtime of it, with
	// the seconds truncated to 32 bits.
	DescribeTable("reads a count of whole seconds as real_clock::from_time_t does, and writes it back as each release's dencoder does",
		func(name string, stored uint64, want meta.Time, dumped string) {
			ep := legacyEntryPoint(stored)
			Expect(ep).To(Equal(readCtimeFixture("ep8-"+name+".bin")), "the entry point the dencoder was given")
			bi := legacyBucketInfo(stored)
			Expect(bi).To(Equal(readCtimeFixture("bi16-"+name+".bin")), "the bucket instance the dencoder was given")

			gotEP := decodeWhole(ep, meta.DecodeBucketEntryPoint)
			Expect(gotEP.CreationTime).To(Equal(want), "the entry point's creation time")
			gotBI := decodeWhole(bi, meta.DecodeBucketInfo)
			Expect(gotBI.CreationTime).To(Equal(want), "the bucket instance's creation time")
			Expect(gotEP.CreationTime.Gmtime()).To(Equal(dumped), "the dencoder's dump of the entry point's creation time")
			Expect(gotBI.CreationTime.Gmtime()).To(Equal(dumped), "the dencoder's dump of the bucket instance's creation time")

			for _, f := range ctimeFloors {
				Expect(encodeWith(f.rel, gotEP.Encode)).To(Equal(readCtimeFixture("ep8-"+name+"."+f.tag+".reenc")),
					"%s entry point re-encoding", f.tag)
				Expect(encodeWith(f.rel, gotBI.Encode)).To(Equal(readCtimeFixture("bi16-"+name+"."+f.tag+".reenc")),
					"%s bucket instance re-encoding", f.tag)
			}
		},
		// 18446744073 * 10^9 is the last product that fits, so the count reads
		// as itself; its real_time keeps the low 32 bits, 1266874889 s.
		Entry("18446744073 s, the last count that does not wrap", "18446744073",
			uint64(18446744073), meta.Time{Time: time.Unix(18446744073, 0).UTC()}, "2010-02-22T21:41:29.000000Z"),
		// 18446744074 * 10^9 - 2^64 = 290448384 ns, in 1970.
		Entry("18446744074 s, the first count that wraps", "18446744074",
			uint64(18446744074), meta.Time{Time: time.Unix(0, 290448384).UTC()}, "0.290448"),
		// 2^63 * 10^9 is a multiple of 2^64, so the product is 0: the epoch,
		// which rgw-go keeps as the zero Time.
		Entry("2^63 s, which C++ casts to the most negative time_t", "pow63",
			uint64(1)<<63, meta.Time{}, "0.000000"),
		// (2^64-1) * 10^9 mod 2^64 = 2^64 - 10^9, which is 18446744072 s and
		// 709551616 ns.
		Entry("2^64-1 s, the largest count a u64 holds", "max",
			^uint64(0), meta.Time{Time: time.Unix(18446744072, 709551616).UTC()}, "2010-02-22T21:41:28.709551Z"),
	)
})
