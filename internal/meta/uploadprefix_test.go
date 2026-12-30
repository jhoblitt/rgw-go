package meta_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
)

var _ = Describe("the names of a part's stripes in a manifest with a tail instance", func() {
	names := func(prefix, instance string, part uint32) []string {
		target := meta.Obj{Bucket: meta.BucketID{Name: "b", Marker: "m", ID: "m"}, Key: meta.ObjKey{Name: "a.b", Instance: instance}}
		m := meta.NewPartManifest(target, meta.PlacementRule{}, meta.PlacementRule{}, prefix, part, 4<<20)
		return []string{m.StripeObj(part, 0).Key.OID(), m.StripeObj(part, 1).Key.OID()}
	}
	DescribeTable("are those a radosgw wrote",
		func(prefix, instance string, want ...string) { Expect(names(prefix, instance, 2)).To(Equal(want)) },
		Entry("under the upload's own prefix, the first without the instance", "a.b.2~AkTb", "v",
			"_multipart_a.b.2~AkTb.2", "_shadow:v_a.b.2~AkTb.2_1"),
		Entry("under another prefix, both with it", "a.b.AkTb0123", "v",
			"_multipart:v_a.b.AkTb0123.2", "_shadow:v_a.b.AkTb0123.2_1"),
		Entry("both without null", "a.b.AkTb0123", "null", "_multipart_a.b.AkTb0123.2", "_shadow_a.b.AkTb0123.2_1"),
	)
	DescribeTable("IsUploadPrefix", func(prefix string, is bool) { Expect(meta.IsUploadPrefix(prefix)).To(Equal(is)) },
		Entry("an upload's own", "a.b.2~AkTb", true),
		Entry("a random one", "a.b.AkTb0123", false),
		Entry("a random one of a key that looks like an upload's", "a.2~AkTb.AkTb0123", false),
		Entry("no key", "2~AkTb", true),
		Entry("none", "", false),
	)
})
