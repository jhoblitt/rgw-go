package driver_test

import (
	"encoding/base64"
	"encoding/hex"
	"slices"
	"strconv"
	"strings"
	"unicode"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// checksumTypeAttr is the attr both gateways keep a creation's
// x-amz-checksum-type in.
const checksumTypeAttr = "user.rgw.x-amz-checksum-type"

// crcUpload is the matched parts of a CRC32 or CRC32C upload with the values
// a completion may supply for them. composite was computed without rgw-go, by
// a separate implementation of each CRC over the parts' CRCs, big-endian and
// concatenated; the first four are of the uploads whose records a v20.2.4
// radosgw wrote (internal/cksum/testdata/radosgw-v20.2.4.txt).
type crcUpload struct {
	name      string
	typ       cksum.Type
	numbers   []uint32
	bodies    [][]byte
	composite string
}

// crcPattern is n bytes counting to 250 and over again.
func crcPattern(n int) []byte {
	b := make([]byte, n)
	for i := range b {
		b[i] = byte(i % 251)
	}
	return b
}

func crcUploads() []crcUpload {
	one, two := [][]byte{crcPattern(102400)}, [][]byte{crcPattern(5 << 20), crcPattern(100000)}
	return []crcUpload{
		{"CRC32, one part", cksum.CRC32, []uint32{1}, one, "4TUobw=="},
		{"CRC32C, one part", cksum.CRC32C, []uint32{1}, one, "cGJ8XA=="},
		{"CRC32, two parts", cksum.CRC32, []uint32{1, 2}, two, "gb7YOQ=="},
		{"CRC32C, two parts", cksum.CRC32C, []uint32{1, 2}, two, "CUwKaA=="},
		{"CRC32, parts 2 and 7", cksum.CRC32, []uint32{2, 7}, two, "gb7YOQ=="},
		{"CRC32C, parts 2 and 7", cksum.CRC32C, []uint32{2, 7}, two, "CUwKaA=="},
		{"CRC32, both characters base64url spells otherwise", cksum.CRC32, []uint32{1, 2}, [][]byte{crcPattern(5), crcPattern(19)}, "3N+F/A=="},
		{"CRC32C, both characters base64url spells otherwise", cksum.CRC32C, []uint32{1, 2}, [][]byte{crcPattern(12), crcPattern(47)}, "Tkw/+Q=="},
	}
}

// checksumParts are the part records of bodies, each with t's record of its
// body at the upload's flags, as either gateway writes them.
func checksumParts(t cksum.Type, flags uint16, numbers []uint32, bodies [][]byte) []meta.UploadPartInfo {
	GinkgoHelper()
	parts := make([]meta.UploadPartInfo, len(bodies))
	for i, b := range bodies {
		parts[i] = meta.UploadPartInfo{
			Num: numbers[i], Size: uint64(len(b)), AccountedSize: uint64(len(b)),
			Cksum: slices.Concat([]byte{1}, cksumRecord(t, digestOf(t, b), flags)),
		}
	}
	return parts
}

// otherCRC is the one of CRC32 and CRC32C that t is not.
func otherCRC(t cksum.Type) cksum.Type {
	if t == cksum.CRC32 {
		return cksum.CRC32C
	}
	return cksum.CRC32
}

// decoded is the digest the armored value v holds.
func decoded(v string) []byte {
	GinkgoHelper()
	b, err := base64.StdEncoding.DecodeString(v)
	Expect(err).NotTo(HaveOccurred(), v)
	return b
}

// otherCase is v with its letters' case swapped, which spells other bytes.
func otherCase(v string) string {
	GinkgoHelper()
	swapped := strings.Map(func(r rune) rune {
		if unicode.IsUpper(r) {
			return unicode.ToLower(r)
		}
		return unicode.ToUpper(r)
	}, v)
	Expect(decoded(swapped)).NotTo(Equal(decoded(v)), v)
	return swapped
}

// compositeArmor is t's composite of bodies, bare.
func compositeArmor(t cksum.Type, bodies ...[]byte) string {
	GinkgoHelper()
	return armorOf(combinedOf(t, cksum.FlagComposite, bodies...))
}

// fullObjectUpload is the checksum both gateways give an upload of t whose
// creation named FULL_OBJECT or, for a CRC, no type.
func fullObjectUpload(t cksum.Type) op.UploadChecksum {
	return op.UploadChecksum{Type: t, Flags: cksum.FlagFullObject}
}

// untypedAttrs are attrs of the meta object of an upload created without a
// checksum type, metadata named like one among them.
func untypedAttrs() map[string][]byte {
	return map[string][]byte{"user.rgw.acl": {1}, "user.rgw.x-amz-meta-checksum-type": []byte("COMPOSITE\x00")}
}

var _ = Describe("the value a completion supplies for a CRC32 or CRC32C upload", func() {
	It("names the composites the expected values were computed for", func() {
		for _, u := range crcUploads() {
			Expect(compositeArmor(u.typ, u.bodies...)).To(Equal(u.composite), u.name)
		}
	})

	DescribeTable("is taken when it is either combination of an upload created without a checksum type, which stores the full-object CRC",
		func(value func(full, composite string, parts int) string) {
			for _, u := range crcUploads() {
				want := combinedOf(u.typ, cksum.FlagFullObject, u.bodies...)
				v := value(armorOf(want), u.composite, len(u.bodies))
				got, err := driver.CombineChecksums(fullObjectUpload(u.typ), untypedAttrs(), checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies), supplying(u.typ, v))
				Expect(err).NotTo(HaveOccurred(), "%s: %q", u.name, v)
				Expect(got).To(Equal(&want), "%s: %q", u.name, v)
			}
		},
		Entry("the full-object CRC", func(full, _ string, _ int) string { return full }),
		Entry("the composite with its part count", func(_, composite string, n int) string { return composite + "-" + strconv.Itoa(n) }),
		Entry("the composite bare", func(_, composite string, _ int) string { return composite }),
	)

	It("is not compared when there is none", func() {
		for _, u := range crcUploads() {
			want := combinedOf(u.typ, cksum.FlagFullObject, u.bodies...)
			got, err := driver.CombineChecksums(fullObjectUpload(u.typ), nil, checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies), nil)
			Expect(err).NotTo(HaveOccurred(), u.name)
			Expect(got).To(Equal(&want), u.name)
		}
	})

	DescribeTable("is BadDigest when it is anything else",
		func(value func(u crcUpload, full, count string) string) {
			for _, u := range crcUploads() {
				full := armorOf(combinedOf(u.typ, cksum.FlagFullObject, u.bodies...))
				v := value(u, full, "-"+strconv.Itoa(len(u.bodies)))
				_, err := driver.CombineChecksums(fullObjectUpload(u.typ), untypedAttrs(), checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies), supplying(u.typ, v))
				Expect(err).To(MatchError(op.ErrBadDigest), "%s: %q", u.name, v)
			}
		},
		Entry("empty", func(crcUpload, string, string) string { return "" }),
		Entry("the part count alone", func(_ crcUpload, _, count string) string { return count }),
		Entry("the composite with one part more", func(u crcUpload, _, _ string) string { return u.composite + "-" + strconv.Itoa(len(u.bodies)+1) }),
		Entry("the composite with one part less", func(u crcUpload, _, _ string) string { return u.composite + "-" + strconv.Itoa(len(u.bodies)-1) }),
		Entry("the composite with its count after a zero", func(u crcUpload, _, _ string) string { return u.composite + "-0" + strconv.Itoa(len(u.bodies)) }),
		Entry("the composite with its count after a plus sign", func(u crcUpload, _, _ string) string { return u.composite + "-+" + strconv.Itoa(len(u.bodies)) }),
		Entry("the composite with its count after a second dash", func(u crcUpload, _, count string) string { return u.composite + "-" + count }),
		Entry("the composite with its count after a space", func(u crcUpload, _, _ string) string { return u.composite + "- " + strconv.Itoa(len(u.bodies)) }),
		Entry("the composite with its count twice", func(u crcUpload, _, count string) string { return u.composite + count + count }),
		Entry("the composite with a dash and no count", func(u crcUpload, _, _ string) string { return u.composite + "-" }),
		Entry("the composite with its count and a byte more", func(u crcUpload, _, count string) string { return u.composite + count + "x" }),
		Entry("the composite with its count and a NUL", func(u crcUpload, _, count string) string { return u.composite + count + "\x00" }),
		Entry("the composite bare and a byte more", func(u crcUpload, _, _ string) string { return u.composite + "=" }),
		Entry("the composite bare after a space", func(u crcUpload, _, _ string) string { return " " + u.composite }),
		Entry("the composite in quotes", func(u crcUpload, _, count string) string { return `"` + u.composite + count + `"` }),
		Entry("the composite without its padding", func(u crcUpload, _, count string) string { return strings.TrimRight(u.composite, "=") + count }),
		Entry("the composite with bits set past its last byte", func(u crcUpload, _, _ string) string {
			v := []byte(u.composite)
			v[5]++
			Expect(decoded(string(v))).To(Equal(decoded(u.composite)), "the same bytes")
			return string(v)
		}),
		Entry("the composite with its letters' case swapped", func(u crcUpload, _, count string) string { return otherCase(u.composite) + count }),
		Entry("the composite bare with its letters' case swapped", func(u crcUpload, _, _ string) string { return otherCase(u.composite) }),
		Entry("the full-object CRC with its letters' case swapped", func(_ crcUpload, full, _ string) string { return otherCase(full) }),
		Entry("the composite's bytes in hex", func(u crcUpload, _, count string) string { return hex.EncodeToString(decoded(u.composite)) + count }),
		Entry("the composite's bytes little-endian", func(u crcUpload, _, count string) string {
			b := decoded(u.composite)
			slices.Reverse(b)
			return base64.StdEncoding.EncodeToString(b) + count
		}),
		Entry("the full-object CRC with the part count", func(_ crcUpload, full, count string) string { return full + count }),
		Entry("the full-object CRC and a byte more", func(_ crcUpload, full, _ string) string { return full + "=" }),
		Entry("both combinations", func(u crcUpload, full, count string) string { return full + "," + u.composite + count }),
		Entry("the other CRC's composite with its part count", func(u crcUpload, _, count string) string { return compositeArmor(otherCRC(u.typ), u.bodies...) + count }),
		Entry("the other CRC's composite bare", func(u crcUpload, _, _ string) string { return compositeArmor(otherCRC(u.typ), u.bodies...) }),
		Entry("the other CRC's full-object value", func(u crcUpload, _, _ string) string {
			return armorOf(combinedOf(otherCRC(u.typ), cksum.FlagFullObject, u.bodies...))
		}),
		Entry("the CRC of the parts' stored records", func(u crcUpload, _, count string) string {
			var records []byte
			for _, p := range checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies) {
				records = append(records, p.Cksum[1:]...)
			}
			return base64.StdEncoding.EncodeToString(digestOf(u.typ, records)) + count
		}),
	)

	It("is BadDigest when it is the composite in base64url", func() {
		tried := 0
		for _, u := range crcUploads() {
			v := base64.URLEncoding.EncodeToString(decoded(u.composite))
			if v == u.composite {
				continue
			}
			tried++
			for _, v := range []string{v, v + "-" + strconv.Itoa(len(u.bodies))} {
				_, err := driver.CombineChecksums(fullObjectUpload(u.typ), nil, checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies), supplying(u.typ, v))
				Expect(err).To(MatchError(op.ErrBadDigest), "%s: %q", u.name, v)
			}
		}
		Expect(tried).To(Equal(2), "the composites base64url spells otherwise")
	})

	It("is BadDigest when it is the composite of the parts in another order, or of some of them", func() {
		for _, u := range crcUploads() {
			if len(u.bodies) < 2 {
				continue
			}
			for _, v := range []string{
				compositeArmor(u.typ, u.bodies[1], u.bodies[0]) + "-2", compositeArmor(u.typ, u.bodies[1], u.bodies[0]),
				compositeArmor(u.typ, u.bodies[0]) + "-1", compositeArmor(u.typ, u.bodies[0]), armorOf(combinedOf(u.typ, cksum.FlagFullObject, u.bodies[0])),
			} {
				_, err := driver.CombineChecksums(fullObjectUpload(u.typ), nil, checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies), supplying(u.typ, v))
				Expect(err).To(MatchError(op.ErrBadDigest), "%s: %q", u.name, v)
			}
		}
	})

	It("is BadDigest when it is the composite with the last part's number for a count", func() {
		tried := 0
		for _, u := range crcUploads() {
			last := int(u.numbers[len(u.numbers)-1])
			if last == len(u.bodies) {
				continue
			}
			tried++
			_, err := driver.CombineChecksums(fullObjectUpload(u.typ), nil, checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies), supplying(u.typ, u.composite+"-"+strconv.Itoa(last)))
			Expect(err).To(MatchError(op.ErrBadDigest), u.name)
		}
		Expect(tried).To(Equal(2), "the uploads whose parts are numbered with a gap")
	})

	It("is BadDigest under another type's header", func() {
		for _, u := range crcUploads() {
			for _, under := range []cksum.Type{otherCRC(u.typ), cksum.CRC64NVME, cksum.SHA256, cksum.None} {
				for _, v := range []string{u.composite, u.composite + "-" + strconv.Itoa(len(u.bodies)), armorOf(combinedOf(u.typ, cksum.FlagFullObject, u.bodies...))} {
					_, err := driver.CombineChecksums(fullObjectUpload(u.typ), nil, checksumParts(u.typ, cksum.FlagFullObject, u.numbers, u.bodies), supplying(under, v))
					Expect(err).To(MatchError(op.ErrBadDigest), "%s: %q under %q", u.name, v, under.Info().Name)
				}
			}
		}
	})

	// Each upload takes one combination alone, and what it stores is the one it
	// takes.
	DescribeTable("is held to the one combination of an upload that",
		func(uc op.UploadChecksum, attrs map[string][]byte) {
			bodies := [][]byte{crcPattern(5 << 20), crcPattern(100000)}
			parts := checksumParts(uc.Type, uc.Flags, []uint32{1, 2}, bodies)
			want := combinedOf(uc.Type, uc.Flags, bodies...)
			other := combinedOf(uc.Type, uc.Flags^cksum.FlagComposite, bodies...)
			taken, refused := []string{armorOf(want)}, []string{armorOf(other), armorOf(other) + "-2"}
			if want.Composite() {
				taken = append(taken, armorOf(want)+"-2")
			}
			for _, v := range taken {
				got, err := driver.CombineChecksums(uc, attrs, parts, supplying(uc.Type, v))
				Expect(err).NotTo(HaveOccurred(), v)
				Expect(got).To(Equal(&want), v)
			}
			for _, v := range refused {
				_, err := driver.CombineChecksums(uc, attrs, parts, supplying(uc.Type, v))
				Expect(err).To(MatchError(op.ErrBadDigest), v)
			}
		},
		Entry("named FULL_OBJECT, CRC32", fullObjectUpload(cksum.CRC32), map[string][]byte{checksumTypeAttr: []byte("FULL_OBJECT\x00")}),
		Entry("named FULL_OBJECT, CRC32C", fullObjectUpload(cksum.CRC32C), map[string][]byte{checksumTypeAttr: []byte("FULL_OBJECT\x00")}),
		Entry("named full_object in lower case", fullObjectUpload(cksum.CRC32), map[string][]byte{checksumTypeAttr: []byte("full_object\x00")}),
		Entry("holds the attr with no bytes", fullObjectUpload(cksum.CRC32), map[string][]byte{checksumTypeAttr: nil}),
		Entry("sent an empty type, which gives it no flags", op.UploadChecksum{Type: cksum.CRC32}, map[string][]byte{checksumTypeAttr: {0}}),
		Entry("stored no flags and no attr, as its info's version 3 has none", op.UploadChecksum{Type: cksum.CRC32}, map[string][]byte(nil)),
		Entry("named COMPOSITE, CRC32", op.UploadChecksum{Type: cksum.CRC32, Flags: cksum.FlagComposite}, map[string][]byte{checksumTypeAttr: []byte("COMPOSITE\x00")}),
		Entry("named COMPOSITE, CRC32C", op.UploadChecksum{Type: cksum.CRC32C, Flags: cksum.FlagComposite}, map[string][]byte{checksumTypeAttr: []byte("COMPOSITE\x00")}),
		Entry("is COMPOSITE without the attr", op.UploadChecksum{Type: cksum.CRC32, Flags: cksum.FlagComposite}, map[string][]byte(nil)),
		Entry("is CRC64NVME, which has no composite", fullObjectUpload(cksum.CRC64NVME), map[string][]byte(nil)),
	)
})
