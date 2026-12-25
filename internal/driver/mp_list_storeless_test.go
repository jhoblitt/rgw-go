package driver_test

import (
	. "github.com/onsi/ginkgo/v2"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// partNumbers is the numbers of the listed parts, in listing order.
func partNumbers(parts []op.Part) []int {
	out := make([]int, 0, len(parts))
	for _, p := range parts {
		out = append(out, p.Number)
	}
	return out
}

// partInfo is part n's info as the meta object holds it.
func partInfo(n uint32, etag string) []byte {
	return encode(meta.UploadPartInfo{
		Num: n, Size: uint64(n), AccountedSize: uint64(n), ETag: etag, Modified: indexMtime,
		Manifest: meta.NewManifest(), Compression: meta.NewCompressionInfo(),
	})
}

// seedPartInfo stores part n's info under omap key k of the meta object oid.
func seedPartInfo(c cluster, oid, k string, n uint32, etag string) {
	GinkgoHelper()
	editOn(c, extraPoolName, "", oid, func(o *stored) { o.Omap[k] = partInfo(n, etag) })
}
