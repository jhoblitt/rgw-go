package meta_test

import (
	"encoding/hex"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// The findings of the 2026-11-21 fuzz sweep in this package. Each spec
// states what its fix must make true (fuzztest.Unfixed).
var _ = Describe("fuzz findings", func() {
	// bucket_log_layout's decode reads a payload for InIndex alone at both
	// floors
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_bucket_layout.cc#L243-L253 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_bucket_layout.cc#L259-L271 at v20.2.4),
	// so radosgw reads a log layout of any other type from its type alone,
	// which is also all its encode, and LogLayout.Encode, write of one.
	Describe("a log layout of main's FIFO type without a payload", func() {
		var typeOnly []byte

		BeforeEach(func() {
			typeOnly = []byte{1, 1, 1, 0, 0, 0, byte(meta.LogFIFO)}
		})

		It("is what LogLayout.Encode writes for a FIFO log", func() {
			e := denc.NewEncoder()
			meta.LogLayout{Type: meta.LogFIFO}.Encode(e, denc.Tentacle)
			Expect(e.Bytes()).To(Equal(typeOnly))
		})

		It("decodes, as radosgw decodes it", func() {
			fuzztest.Unfixed("DecodeLogLayout reads a FIFO payload radosgw's encoding of the type does not carry")
			d := denc.NewDecoder(typeOnly)
			l := meta.DecodeLogLayout(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			Expect(l.Type).To(Equal(meta.LogFIFO))
			Expect(d.Remaining()).To(BeZero())
		})

		It("decodes inside the bucket instance LogLayout.Encode wrote it into", func() {
			fuzztest.Unfixed("a bucket instance holding a FIFO log does not decode once it is written back")
			info := meta.NewBucketInfo()
			info.Layout.Logs = []meta.LogLayoutGen{{Gen: 1, Layout: meta.LogLayout{Type: meta.LogFIFO}}}
			e := denc.NewEncoder()
			info.Encode(e, denc.Tentacle)
			d := denc.NewDecoder(e.Bytes())
			back := meta.DecodeBucketInfo(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			Expect(back.Layout.Logs).To(HaveLen(1))
			Expect(back.Layout.Logs[0].Layout.Type).To(Equal(meta.LogFIFO))
		})
	})

	// real_clock counts nanoseconds in a uint64
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/ceph_time.h#L66-L74 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/common/ceph_time.h#L63-L71 at v20.2.4),
	// so from_time_t wraps a time_t of 2^64/1e9 seconds, in the year 2554, or
	// more. RGWBucketEntryPoint::decode reads a creation time stored as whole
	// seconds through it below version 10
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_common.h#L1151 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_common.h#L1194 at v20.2.4),
	// as RGWBucketInfo::decode does below version 17 and RGWBucketEnt's
	// below 6.
	Describe("a creation time stored as whole seconds past the range of ceph's clock", func() {
		// An RGWBucketEntryPoint at version 8 for bucket "b" owned by "u",
		// linked, created 18446744074 seconds after the epoch, the first
		// second whose nanoseconds do not fit 64 bits.
		const stored = "0808260000000a0a120000000100000062000000000000000000000000000100000075010afa824b04000000"
		// ceph-dencoder v19.2.7's re-encoding of it: the wrapped time, 0
		// seconds and 290448384 nanoseconds.
		const cephWrites = "0a08410000000a0a12000000010000006200000000000000000000000000010000007501000000000000000002010d000000000000000100000075000000000000000000e44f11"

		It("is written back as radosgw writes it", func() {
			fuzztest.Unfixed("fromUnixSeconds keeps the seconds real_clock::from_time_t wraps")
			in, err := hex.DecodeString(stored)
			Expect(err).NotTo(HaveOccurred())
			want, err := hex.DecodeString(cephWrites)
			Expect(err).NotTo(HaveOccurred())
			d := denc.NewDecoder(in)
			ep := meta.DecodeBucketEntryPoint(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			e := denc.NewEncoder()
			ep.Encode(e, denc.Squid)
			Expect(e.Bytes()).To(Equal(want))
		})
	})

	// rgw_raw_obj::decode reads a whole DECODE_START(6) header before it
	// decides from the version that the bytes are a legacy rgw_obj and seeks
	// back
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_obj_types.h#L444-L460 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_obj_types.h#L444-L460 at v20.2.4),
	// and that header refuses a length past the buffer before the seek
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/include/encoding.h#L1519-L1520 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/include/encoding.h#L1521-L1522 at v20.2.4).
	// DecodeRawObj reads the legacy header alone, so for a version below 3,
	// which carries neither compat nor length, that check never runs.
	Describe("a pre-version-3 rgw_raw_obj whose later bytes read as a length past the buffer", func() {
		// A legacy rgw_obj at version 0: an empty bucket name, a one-byte
		// locator, an empty namespace and an empty name. Read as a modern
		// header, its length is 0x01000000 where twelve bytes remain, so
		// ceph-dencoder refuses it at both floors with "decode past end of
		// struct encoding".
		const stored = "000000000001000000300000000000000000"

		It("is refused, as radosgw refuses it", func() {
			fuzztest.Unfixed("DecodeRawObj reads the legacy header alone, so DECODE_START's length check never runs")
			in, err := hex.DecodeString(stored)
			Expect(err).NotTo(HaveOccurred())
			d := denc.NewDecoder(in)
			meta.DecodeRawObj(d)
			Expect(d.Err()).To(HaveOccurred())
		})
	})

	// RGWAccessKey's active flag is initialized true
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl_types.h#L44-L49 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/rgw_acl_types.h#L44-L49 at v20.2.4)
	// and its encode writes it
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/rgw_acl_types.h#L55-L63),
	// while RGWZoneParams::decode reads the system key only from version 3
	// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_zone.h#L206-L207 at v19.2.7,
	// https://github.com/ceph/ceph/blob/v20.2.4/src/rgw/driver/rados/rgw_zone.h#L213-L214 at v20.2.4).
	// So radosgw loads a zone stored below version 3 with the member
	// initializer's active key, and writes it back active.
	Describe("a zone params stored below the version that carries a system key", func() {
		// An RGWZoneParams at version 2 whose ten pools and name are empty.
		// ceph-dencoder at both floors accepts it and writes its system key
		// back with active set; rgw-go writes the same bytes but for that one.
		const stored = "02013700000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000000030"

		It("holds the active system key radosgw holds", func() {
			fuzztest.Unfixed("DecodeZoneParams leaves an absent system key Go's zero value, which is inactive")
			in, err := hex.DecodeString(stored)
			Expect(err).NotTo(HaveOccurred())
			d := denc.NewDecoder(in)
			z := meta.DecodeZoneParams(d)
			Expect(d.Err()).NotTo(HaveOccurred())
			Expect(z.SystemKey).To(Equal(meta.NewAccessKey()))
		})
	})
})
