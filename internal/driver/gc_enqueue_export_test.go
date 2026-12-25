package driver

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cephconf"
)

// GCShardUnder is gcShard for a store with the options conf, which it opens
// none of.
func GCShardUnder(conf *cephconf.Options, tag string) int {
	GinkgoHelper()
	o, err := readWriteOptions(conf)
	Expect(err).NotTo(HaveOccurred())
	return (&writer{opts: o}).gcShard(tag)
}
