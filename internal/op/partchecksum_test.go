package op_test

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"runtime"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cksum"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// armoredBytes is the base64 of n bytes of b.
func armoredBytes(n int, b byte) string {
	return base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{b}, n))
}

// xmlPartWith is a Part of number num and ETag "x" with elements after them.
func xmlPartWith(num, elements string) string {
	return "<Part><PartNumber>" + num + "</PartNumber><ETag>x</ETag>" + elements + "</Part>"
}

var _ = Describe("a Part's checksum element", func() {
	const crc = "<ChecksumCRC32>NhCmhg==</ChecksumCRC32>"
	DescribeTable("is read as",
		func(elements string, want op.PartChecksum) {
			parts, err := op.ParseCompleteMultipart([]byte(completeDoc(xmlPartWith("1", elements))))
			Expect(err).NotTo(HaveOccurred())
			Expect(parts).To(Equal([]op.CompletePart{{Number: 1, ETag: "x", Checksum: want}}))
		},
		Entry("none, absent", "", op.PartChecksum{}),
		Entry("its name and its text", crc, op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCmhg=="}),
		Entry("its text as written, white space kept", "<ChecksumCRC32> NhCmhg==\n</ChecksumCRC32>", op.PartChecksum{Element: "ChecksumCRC32", Value: " NhCmhg==\n"}),
		Entry("none, empty", "<ChecksumCRC32/>", op.PartChecksum{}),
		Entry("the one with text beside empty ones", "<ChecksumSHA1/>"+crc+"<ChecksumCRC32></ChecksumCRC32>", op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCmhg=="}),
		Entry("several, of two algorithms", crc+"<ChecksumSHA1>x</ChecksumSHA1>", op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCmhg==", Several: true}),
		Entry("several, of one algorithm", crc+crc, op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCmhg==", Several: true}),
		Entry("none under a name in another case", "<checksumcrc32>NhCmhg==</checksumcrc32>", op.PartChecksum{}),
		Entry("none under a prefixed name", "<s3:ChecksumCRC32>NhCmhg==</s3:ChecksumCRC32>", op.PartChecksum{}),
		Entry("none inside another element", "<X>"+crc+"</X>", op.PartChecksum{}),
		Entry("none under an algorithm S3 does not name", "<ChecksumADLER32>NhCmhg==</ChecksumADLER32>", op.PartChecksum{}),
	)

	DescribeTable("reads every algorithm's, and holds its value to its digest's length",
		func(element string, size int) {
			read := func(value string) error {
				parts, err := op.ParseCompleteMultipart([]byte(completeDoc(xmlPartWith("1", "<"+element+">"+value+"</"+element+">"))))
				Expect(err).NotTo(HaveOccurred())
				Expect(parts[0].Checksum.Element).To(Equal(element))
				return op.CheckPartChecksums(parts)
			}
			Expect(read(armoredBytes(size, 7))).To(Succeed())
			Expect(read(armoredBytes(size-1, 7))).To(MatchError(op.ErrInvalidArgument), "a byte short")
			Expect(read(armoredBytes(size+1, 7))).To(MatchError(op.ErrInvalidArgument), "a byte long")
		},
		Entry(nil, "ChecksumCRC32", 4), Entry(nil, "ChecksumCRC32C", 4), Entry(nil, "ChecksumCRC64NVME", 8),
		Entry(nil, "ChecksumSHA1", 20), Entry(nil, "ChecksumSHA256", 32), Entry(nil, "ChecksumSHA512", 64),
		Entry(nil, "ChecksumMD5", 16), Entry(nil, "ChecksumXXHASH64", 8), Entry(nil, "ChecksumXXHASH3", 8), Entry(nil, "ChecksumXXHASH128", 16),
		Entry("radosgw's own", "ChecksumBLAKE3", 32), Entry("a v20.2.4 radosgw's name for xxhash3", "ChecksumXXH3", 8),
	)

	It("is the kept Part's of a repeated number, with its ETag", func() {
		sum := func(b byte) string { return "<ChecksumCRC32>" + armoredBytes(4, b) + "</ChecksumCRC32>" }
		part := func(etag, elements string) string {
			return "<Part><PartNumber>1</PartNumber><ETag>" + etag + "</ETag>" + elements + "</Part>"
		}
		parts, err := op.ParseCompleteMultipart([]byte(completeDoc(part("a", sum(1)), part("b", sum(2)))))
		Expect(err).NotTo(HaveOccurred())
		Expect(parts).To(Equal([]op.CompletePart{{Number: 1, ETag: "b", Checksum: op.PartChecksum{Element: "ChecksumCRC32", Value: armoredBytes(4, 2)}}}))

		parts, err = op.ParseCompleteMultipart([]byte(completeDoc(part("a", sum(1)+sum(1)), part("b", ""))))
		Expect(err).NotTo(HaveOccurred())
		Expect(parts).To(Equal([]op.CompletePart{{Number: 1, ETag: "b"}}), "one left out leaves its checksums out")
	})

	DescribeTable("is refused with InvalidArgument where it could be no part's",
		func(c op.PartChecksum) {
			err := op.CheckPartChecksums([]op.CompletePart{{Number: 1}, {Number: 2, Checksum: c}})
			Expect(err).To(MatchError(op.ErrInvalidArgument))
			Expect(err).To(MatchError(ContainSubstring("part 2")))
		},
		Entry("several", op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCmhg==", Several: true}),
		Entry("not base64", op.PartChecksum{Element: "ChecksumCRC32", Value: "????????"}),
		Entry("the URL alphabet", op.PartChecksum{Element: "ChecksumCRC32", Value: "__-_AA=="}),
		Entry("base64 without its padding", op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCmhg"}),
		Entry("spaces round it", op.PartChecksum{Element: "ChecksumCRC32", Value: " NhCmhg== "}),
		Entry("a line break in it, which base64's decoder reads past", op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCm\nhg=="}),
		Entry("a part count behind it", op.PartChecksum{Element: "ChecksumCRC32", Value: "NhCmhg==-1"}),
	)

	DescribeTable("is held to the part's stored checksum",
		func(element, value string, typ cksum.Type, stored *cksum.Cksum, want error) {
			err := op.CompletePart{Number: 3, Checksum: op.PartChecksum{Element: element, Value: value}}.MatchChecksum(typ, stored)
			if want == nil {
				Expect(err).NotTo(HaveOccurred())
				return
			}
			Expect(err).To(MatchError(want))
			Expect(err).NotTo(MatchError(ContainSubstring(armoredBytes(4, 1))), "the refusal does not tell the stored value")
		},
		Entry("the same", "ChecksumCRC32", armoredBytes(4, 1), cksum.CRC32, &cksum.Cksum{Type: cksum.CRC32, Digest: bytes.Repeat([]byte{1}, 4)}, nil),
		Entry("another", "ChecksumCRC32", armoredBytes(4, 2), cksum.CRC32, &cksum.Cksum{Type: cksum.CRC32, Digest: bytes.Repeat([]byte{1}, 4)}, op.ErrInvalidPart),
		Entry("the same digest under another algorithm of its size", "ChecksumCRC32C", armoredBytes(4, 1), cksum.CRC32,
			&cksum.Cksum{Type: cksum.CRC32, Digest: bytes.Repeat([]byte{1}, 4)}, op.ErrBadDigest),
		Entry("another algorithm's, whatever the part stores", "ChecksumMD5", armoredBytes(16, 1), cksum.CRC32, nil, op.ErrBadDigest),
		Entry("none named", "", "", cksum.CRC32, &cksum.Cksum{Type: cksum.CRC32, Digest: bytes.Repeat([]byte{1}, 4)}, nil),
		Entry("no stored one, which the combination refuses", "ChecksumCRC32", armoredBytes(4, 2), cksum.CRC32, nil, nil),
		Entry("a stored one of another type, which the combination refuses", "ChecksumCRC32", armoredBytes(4, 2), cksum.CRC32,
			&cksum.Cksum{Type: cksum.SHA1, Digest: bytes.Repeat([]byte{1}, 20)}, nil),
		Entry("the same, in an upload of no type", "ChecksumCRC32", armoredBytes(4, 1), cksum.None, &cksum.Cksum{Type: cksum.CRC32, Digest: bytes.Repeat([]byte{1}, 4)}, nil),
		Entry("another, in an upload of no type", "ChecksumCRC32", armoredBytes(4, 2), cksum.None, &cksum.Cksum{Type: cksum.CRC32, Digest: bytes.Repeat([]byte{1}, 4)}, op.ErrInvalidPart),
		Entry("the same digest under another algorithm, in an upload of no type", "ChecksumCRC32C", armoredBytes(4, 1), cksum.None,
			&cksum.Cksum{Type: cksum.CRC32, Digest: bytes.Repeat([]byte{1}, 4)}, op.ErrInvalidPart),
		Entry("no stored one, in an upload of no type", "ChecksumCRC32", armoredBytes(4, 2), cksum.None, nil, op.ErrInvalidPart),
		Entry("none named, in an upload of no type", "", "", cksum.None, nil, nil),
	)

	It("fits a completion's bound and the reader's, ten a Part in 10,000 Parts", func() {
		var every strings.Builder
		for _, e := range []struct {
			element string
			size    int
		}{
			{"ChecksumCRC32", 4},
			{"ChecksumCRC32C", 4},
			{"ChecksumCRC64NVME", 8},
			{"ChecksumSHA1", 20},
			{"ChecksumSHA256", 32},
			{"ChecksumSHA512", 64},
			{"ChecksumMD5", 16},
			{"ChecksumXXHASH64", 8},
			{"ChecksumXXHASH3", 8},
			{"ChecksumXXHASH128", 16},
		} {
			every.WriteString("<" + e.element + ">" + armoredBytes(e.size, 1) + "</" + e.element + ">")
		}
		var doc strings.Builder
		doc.WriteString(`<?xml version="1.0" encoding="UTF-8"?><CompleteMultipartUpload xmlns="http://s3.amazonaws.com/doc/2006-03-01/">`)
		for n := 1; n <= 10_000; n++ {
			fmt.Fprintf(&doc, "<Part><PartNumber>%05d</PartNumber><ETag>&quot;%032x&quot;</ETag>%s</Part>", n, n, every.String())
		}
		doc.WriteString("</CompleteMultipartUpload>")
		Expect(doc.Len()).To(Equal(6_960_137), "the length maxCompletionBody's doc derives")
		parts, err := op.ParseCompleteMultipart([]byte(doc.String()))
		Expect(err).NotTo(HaveOccurred())
		Expect(parts).To(HaveLen(10_000))
		Expect(parts[9_999].Checksum).To(Equal(op.PartChecksum{Element: "ChecksumCRC32", Value: armoredBytes(4, 1), Several: true}))
	})

	It("costs one pass over a Part, however many it repeats", func() {
		// As many elements as a body of the default rgw_max_put_param_size and
		// the reader's bound leave room for, in one Part.
		doc := []byte(completeDoc(xmlPartWith("1", strings.Repeat("<ChecksumMD5>x</ChecksumMD5>", 37_000))))
		Expect(len(doc)).To(BeNumerically("<", 1<<20+1<<10))
		var before, after runtime.MemStats
		runtime.ReadMemStats(&before)
		start := time.Now()
		parts, err := op.ParseCompleteMultipart(doc)
		runtime.ReadMemStats(&after)
		Expect(err).NotTo(HaveOccurred())
		Expect(parts).To(HaveLen(1))
		Expect(parts[0].Checksum.Several).To(BeTrue())
		Expect(time.Since(start)).To(BeNumerically("<", 5*time.Second))
		Expect((after.TotalAlloc-before.TotalAlloc)/uint64(len(doc))).To(BeNumerically("<", 64), fmt.Sprintf("bytes allocated per byte of a %d byte document", len(doc)))
	})
})
