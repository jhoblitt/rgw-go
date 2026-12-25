package driver_test

import (
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/lifecycle"
	"github.com/jhoblitt/rgw-go/internal/lifecycle/lifecyclefakes"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/storeless"
)

// lcDay is the lifecycle day of the bucket pass specs, which run with
// rgw_lc_debug_interval at 10 s: an Expiration of one day is due for an
// object 10 s old, and a bucket completed is due again 10 s later.
const lcDay = 10 * time.Second

// lcShard is the one lifecycle shard of the specs, which run with
// rgw_lc_max_objs at 1.
const lcShard = "lc.0"

// lcAttr is the user.rgw.lc attr of a configuration of rules, as radosgw
// stores it on Squid.
func lcAttr(rules ...lifecycle.Rule) []byte {
	e := denc.NewEncoder()
	lifecycle.Configuration{Rules: rules}.Encode(e, denc.Squid)
	return e.Bytes()
}

// expireRule is the enabled rule id expiring the objects under prefix a day
// after their mtime.
func expireRule(id, prefix string) lifecycle.Rule {
	return lifecycle.Rule{ID: id, Status: "Enabled", Filter: lifecycle.Filter{Prefix: prefix}, Expiration: lifecycle.Expiration{Days: "1"}}
}

// lcNotified is the keys of the notifications n got, in order.
func lcNotified(n *lifecyclefakes.FakeNotifier) []string {
	var keys []string
	for i := range n.NotifyCallCount() {
		_, note := n.NotifyArgsForCall(i)
		keys = append(keys, note.Key.Name)
	}
	return keys
}

var _ = Describe("the lifecycle pager's lister states", func() {
	entry := func(name, instance string, epoch uint64, marker, latest bool) op.ObjectEntry {
		return op.ObjectEntry{Key: meta.ObjKey{Name: name, Instance: instance}, VersionedEpoch: epoch, DeleteMarker: marker, IsLatest: latest}
	}

	It("gives an entry the next entry of the page as listed, a dropped one included, so a current delete marker an older version follows has a next of its name", storeless.Spec, func() {
		marker := entry("k", "dm", 3, true, true)
		page := []op.ObjectEntry{marker, entry("k", "", 1, false, false), entry("z", "", 0, false, true)}
		states := driver.LCStatesForTest(page, []op.ObjectEntry{marker, page[2]}, []int{0, 2}, false)
		Expect(states[0].HasNext).To(BeTrue())
		Expect(states[0].Next).To(Equal("k"), "the null version fresh dropped")
		Expect(states[1].HasNext).To(BeFalse(), "the last entry of a page no other follows")
	})

	It("counts toward Earlier the kept entries alone, which the walk hands out once each", storeless.Spec, func() {
		page := []op.ObjectEntry{entry("k", "v3", 3, false, true), entry("k", "v2", 2, false, false), entry("k", "v1", 1, false, false)}
		states := driver.LCStatesForTest(page, page[2:], []int{2}, false)
		Expect(states[0].Earlier).To(BeZero(), "v3 and v2, handed out on an earlier page, counted there")
	})
})
