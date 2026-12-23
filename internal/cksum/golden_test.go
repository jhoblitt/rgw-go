package cksum_test

import (
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/denc"
)

// radosgwRecord is a line of testdata/radosgw-v20.2.4.txt, whose header says
// how the records were captured and what each object is.
type radosgwRecord struct {
	typ cksum.Type
	// uploadType is the x-amz-checksum-type the upload was created with, "-"
	// when none was sent.
	uploadType string
	object     string
	attr       []byte
}

// key names r in a failure.
func (r radosgwRecord) key() string {
	return strings.ToUpper(r.typ.Info().Name) + " " + r.uploadType + " " + r.object
}

// uploadFlags are the flags CreateMultipartUpload gives r's upload.
func (r radosgwRecord) uploadFlags() uint16 {
	if r.uploadType == cksum.CompositeType {
		return cksum.FlagComposite
	}
	return cksum.FlagsOf(r.typ)
}

func readRadosgwRecords() []radosgwRecord {
	GinkgoHelper()
	b, err := os.ReadFile(filepath.Join("testdata", "radosgw-v20.2.4.txt"))
	Expect(err).NotTo(HaveOccurred())
	var records []radosgwRecord
	for line := range strings.Lines(string(b)) {
		if strings.HasPrefix(line, "#") {
			continue
		}
		f := strings.Fields(line)
		Expect(f).To(HaveLen(4), "%q", line)
		t, ok := cksum.ParseName(f[0])
		Expect(ok).To(BeTrue(), "algorithm %q", f[0])
		attr, err := hex.DecodeString(f[3])
		Expect(err).NotTo(HaveOccurred(), "%q", line)
		records = append(records, radosgwRecord{typ: t, uploadType: f[1], object: f[2], attr: attr})
	}
	return records
}

// pattern is the n bytes of body testdata/radosgw-v20.2.4.txt names
// pattern(n).
func pattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

// radosgwBodies are the bodies behind an object of
// testdata/radosgw-v20.2.4.txt: one, or a combined object's parts.
func radosgwBodies(object string) [][]byte {
	switch object {
	case "whole", "part-1-of-1", "combined-from-1":
		return [][]byte{pattern(102400)}
	case "part-1-of-2":
		return [][]byte{pattern(5 << 20)}
	case "part-2-of-2":
		return [][]byte{pattern(100000)}
	case "combined-from-2":
		return [][]byte{pattern(5 << 20), pattern(100000)}
	}
	Fail("no object " + object)
	return nil
}

// crcComposites are the composites of the CRC uploads created COMPOSITE, in
// place of which radosgw stored another checksum (docs/ceph-upstream-bugs.md,
// "radosgw stores a COMPOSITE CRC upload's checksum as a full-object CRC").
// They were computed without rgw-go, by a separate implementation of each CRC
// over the parts' CRCs, big-endian and concatenated.
var crcComposites = map[string]string{
	"CRC32 COMPOSITE combined-from-2":  "81bed839",
	"CRC32 COMPOSITE combined-from-1":  "e135286f",
	"CRC32C COMPOSITE combined-from-2": "094c0a68",
	"CRC32C COMPOSITE combined-from-1": "70627c5c",
}

var _ = Describe("the records a v20.2.4 radosgw wrote", func() {
	It("cover every type, as a whole object, as parts and combined", func() {
		uploaded := []string{"part-1-of-2", "part-2-of-2", "combined-from-2", "part-1-of-1", "combined-from-1"}
		var want []string
		for t := cksum.CRC32; t <= cksum.CRC64NVME; t++ {
			want = append(want, radosgwRecord{typ: t, uploadType: "-", object: "whole"}.key())
			for _, o := range uploaded {
				want = append(want, radosgwRecord{typ: t, uploadType: "-", object: o}.key())
				// The CRCs an upload may ask for as a composite; a digest is one
				// whether it asks or not.
				if t == cksum.CRC32 || t == cksum.CRC32C {
					want = append(want, radosgwRecord{typ: t, uploadType: "COMPOSITE", object: o}.key())
				}
			}
		}
		var got []string
		for _, r := range readRadosgwRecords() {
			got = append(got, r.key())
		}
		Expect(got).To(ConsistOf(want))
	})

	It("decode whole, under radosgw's id, digest size and flags, and encode back to the bytes radosgw wrote", func() {
		for _, r := range readRadosgwRecords() {
			c, err := cksum.DecodeAttr(r.attr)
			Expect(err).NotTo(HaveOccurred(), r.key())
			Expect(c.Type).To(Equal(r.typ), r.key())
			Expect(c.Digest).To(HaveLen(r.typ.Info().DigestSize), r.key())

			flags := uint16(0)
			switch {
			case strings.HasPrefix(r.object, "part-"):
				flags = r.uploadFlags()
			case strings.HasPrefix(r.object, "combined-") && !r.typ.Info().CRC:
				flags = composite
			case r.object == "combined-from-2":
				flags = fullObject
			case r.object == "combined-from-1":
				// The part's own flags, which lack V2 (docs/ceph-upstream-bugs.md,
				// "radosgw reports a single-part CRC upload's full-object checksum as
				// COMPOSITE").
				flags = r.uploadFlags() | cksum.FlagFullObject | cksum.FlagCombined
			}
			Expect(c.Flags).To(Equal(flags), "%s: flags", r.key())

			for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
				Expect(encode(c, rel)).To(Equal(r.attr), "%s encoded for %v", r.key(), rel)
			}
		}
	})

	It("are the records rgw-go computes of the same bodies, but for the CRC combinations it corrects", func() {
		for _, r := range readRadosgwRecords() {
			if !r.typ.Writable() {
				continue
			}
			bodies := radosgwBodies(r.object)
			finish := func(body []byte, flags uint16) cksum.Cksum {
				h, err := cksum.NewHash(r.typ)
				Expect(err).NotTo(HaveOccurred())
				h.Write(body)
				return cksum.Finish(r.typ, h, flags)
			}
			var ours cksum.Cksum
			switch {
			case r.object == "whole":
				ours = finish(bodies[0], 0)
			case strings.HasPrefix(r.object, "part-"):
				ours = finish(bodies[0], r.uploadFlags())
			default:
				combiner := cksum.NewCombiner(r.typ, r.uploadFlags())
				for _, b := range bodies {
					Expect(combiner.Append(finish(b, r.uploadFlags()), uint64(len(b)))).To(Succeed(), r.key())
				}
				ours = combiner.Final()
			}

			// docs/differences.md, "A multipart upload's combined CRC follows its
			// checksum type".
			if r.typ.Info().CRC && strings.HasPrefix(r.object, "combined-") {
				theirs, err := cksum.DecodeAttr(r.attr)
				Expect(err).NotTo(HaveOccurred(), r.key())
				if r.uploadType == cksum.CompositeType {
					Expect(ours.Flags).To(Equal(composite), r.key())
					Expect(hex.EncodeToString(ours.Digest)).To(Equal(crcComposites[r.key()]), r.key())
					continue
				}
				theirs.Flags |= cksum.FlagV2
				Expect(ours).To(Equal(theirs), r.key())
				continue
			}
			Expect(encode(ours, denc.Tentacle)).To(Equal(r.attr), r.key())
		}
	})
})
