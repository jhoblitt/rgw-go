package op_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

var _ = Describe("what the ops report for the lifecycle headers", func() {
	Describe("ObjectState.OrigSize", storeless.Spec, func() {
		It("is a compressed object's uncompressed size, as the worker's size filter reads it", func() {
			st := &op.ObjectState{Size: 10, Compression: &meta.CompressionInfo{Type: "zlib", OrigSize: 4096}}
			Expect(st.OrigSize()).To(Equal(uint64(4096)))
		})
		It("is any other object's size", func() {
			Expect((&op.ObjectState{Size: 10}).OrigSize()).To(Equal(uint64(10)))
		})
	})
})
