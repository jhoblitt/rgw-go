package compression_test

import (
	"bytes"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// The findings of the 2026-11-21 fuzz sweep in this package, each spec the
// input its finding was found with. One whose fix has not landed carries
// fuzztest.Unfixed, which states what the fix must make true and skips the
// spec until then; one whose fix has landed stands as that finding's
// regression.
var _ = Describe("fuzz findings", func() {
	Describe("a zlib block of many empty deflate streams", func() {
		// Fixed: a block is inflated by one reader of each wrapper its
		// streams use, reset at every later stream, so a stream costs the
		// bytes it holds rather than a reader's window and tables.
		It("decodes to nothing within the allocation a block of its size may take", func() {
			// 03 00 is a whole raw deflate stream: one final block of fixed
			// Huffman codes holding nothing.
			block := append([]byte{0}, bytes.Repeat([]byte{0x03, 0x00}, 16<<10)...)
			dec, err := compression.NewDecoder(compression.Zlib)
			Expect(err).NotTo(HaveOccurred())
			before := fuzztest.Allocated()
			out, err := dec.Decode(nil, block, 1<<20, nil)
			grew := fuzztest.Allocated() - before
			Expect(err).NotTo(HaveOccurred())
			Expect(out).To(BeEmpty())
			Expect(grew).To(BeNumerically("<=", fuzztest.AllocLimit(len(block))), "bytes allocated for a block of %d", len(block))
		})
	})
})
