package driver

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
)

var _ = Describe("controlOIDs", func() {
	It("names rgw_num_control_oids objects", func() {
		Expect(controlOIDs(8)).To(Equal([]string{"notify.0", "notify.1", "notify.2", "notify.3", "notify.4", "notify.5", "notify.6", "notify.7"}))
	})
	It("uses the legacy single object for zero and one object for a negative count", func() {
		Expect(controlOIDs(0)).To(Equal([]string{"notify"}), "compat_oid, svc_notify.cc:203")
		Expect(controlOIDs(-3)).To(Equal([]string{"notify.0"}), "num_watchers <= 0 becomes 1, svc_notify.cc:205")
	})
	It("counts only the low 32 bits, as the int radosgw holds the count in does", func() {
		Expect(controlOIDs(1<<32 + 2)).To(Equal([]string{"notify.0", "notify.1"}))
		Expect(controlOIDs(1<<32)).To(Equal([]string{"notify"}), "0 as an int: the legacy object")
		Expect(controlOIDs(1<<31)).To(Equal([]string{"notify.0"}), "-2^31 as an int: one object")
	})
})

var _ = Describe("notifier", func() {
	It("picks the control object by ceph_str_hash_linux of the cache name", func() {
		n := newNotifier(nil, controlOIDs(8), denc.Squid, 10, nil, nil)
		Expect(meta.StrHashLinux("a")).To(BeEquivalentTo(17138), "(97<<4 + 97>>4) * 11")
		Expect(n.pick("a")).To(Equal("notify.2"), "17138 mod 8")
	})
})
