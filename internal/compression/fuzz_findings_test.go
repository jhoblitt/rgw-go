package compression_test

import (
	"bytes"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/compression"
	"github.com/jhoblitt/rgw-go/internal/denc/fuzztest"
)

// The findings of the 2026-11-21 fuzz sweep in this package. Each spec
// states what its fix must make true (fuzztest.Unfixed).
var _ = Describe("fuzz findings", func() {
	Describe("a zlib block of many empty deflate streams", func() {
		It("decodes to nothing within the allocation a block of its size may take", func() {
			fuzztest.Unfixed("zlibDecoder opens a new inflater for each stream of a block")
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
