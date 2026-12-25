package driver_test

import (
	"crypto/md5"
	"strconv"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

// The part fixture is the PUT fixture with an upload of "k" created through
// CreateUpload, whose id is "2~" and putPrefix.
const reprefix = "RANDOMRANDOMRANDOMRANDOMRANDOM12"

// partHeadOID is the RADOS name of part n's head under prefix.
func partHeadOID(prefix string, n int) string {
	return putBucketID + "__multipart_" + prefix + "." + strconv.Itoa(n)
}

// partShadowOID is the RADOS name of stripe s of part n under prefix.
func partShadowOID(prefix string, n, s int) string {
	return putBucketID + "__shadow_" + prefix + "." + strconv.Itoa(n) + "_" + strconv.Itoa(s)
}

// partIndexKey is the index key of part n's head under prefix.
func partIndexKey(prefix string, n int) string { return "_multipart_" + prefix + "." + strconv.Itoa(n) }

// storedPart decodes the part info the meta object holds under key.
func storedPart(c cluster, oid, key string) meta.UploadPartInfo {
	GinkgoHelper()
	obj := storedOn(c, extraPoolName, "", oid)
	Expect(obj).NotTo(BeNil())
	b, ok := obj.Omap[key]
	Expect(ok).To(BeTrue(), "the meta object holds %s", key)
	d := denc.NewDecoder(b)
	info := meta.DecodeUploadPartInfo(d)
	Expect(d.Err()).NotTo(HaveOccurred())
	return info
}

func md5sumOf(s string) []byte {
	sum := md5.Sum([]byte(s))
	return sum[:]
}
