package clusterconf_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/s3tests/internal/clusterconf"
)

const (
	radosgwEntity = "client.rgw.ceph.objectstore.a"
	rgwGoEntity   = "client.rgw.rgw-go"
	lcOption      = "rgw_enable_lc_threads"
)

// recorded is a file of testdata, which has what a cluster of the release
// answered.
func recorded(release, name string) string {
	GinkgoHelper()
	data, err := os.ReadFile(filepath.Join("testdata", release+"-"+name))
	Expect(err).NotTo(HaveOccurred())
	return string(data)
}

var _ = Describe("Reads", func() {
	DescribeTable("tells whether a config key sets the option for the entity",
		func(key string, want bool) {
			Expect(clusterconf.Reads(key, lcOption, radosgwEntity)).To(Equal(want), "key %s", key)
		},
		Entry("global, as a bare option", lcOption, true),
		Entry("global, named", "global/"+lcOption, true),
		Entry("the entity's type", "client/"+lcOption, true),
		Entry("a dotted prefix of the entity", "client.rgw/"+lcOption, true),
		Entry("the entity", radosgwEntity+"/"+lcOption, true),
		Entry("a masked key, whatever its mask", "client.rgw/host:node1/"+lcOption, true),
		Entry("another entity", rgwGoEntity+"/"+lcOption, false),
		Entry("a name the entity's only starts with, not a dotted prefix", "client.rgw.ceph.objectstore.ab/"+lcOption, false),
		Entry("another option", radosgwEntity+"/rgw_lc_debug_interval", false),
	)
})

var _ = Describe("StampTime", func() {
	DescribeTable("reads a utime_t as the mons and the manager print one",
		func(text string, want time.Time) {
			got, err := clusterconf.StampTime(text)
			Expect(err).NotTo(HaveOccurred())
			Expect(got.Equal(want)).To(BeTrue(), "%s read as %s, not %s", text, got, want)
		},
		Entry("the local time with its offset", "2026-12-25T21:21:57.813646+0000",
			time.Date(2026, 12, 25, 21, 21, 57, 813646000, time.UTC)),
		Entry("with another offset", "2026-10-08T23:58:20.402329+0200", time.Date(2026, 10, 8, 21, 58, 20, 402329000, time.UTC)),
		Entry("seconds, within ten years of the epoch", "12.000500", time.Unix(12, 500000).UTC()),
	)

	DescribeTable("refuses any other form", func(text string) {
		_, err := clusterconf.StampTime(text)
		Expect(err).To(MatchError(ContainSubstring("unparsed timestamp")))
	},
		Entry("a date alone", "2026-10-08"),
		Entry("a time without an offset", "2026-10-08T21:58:20.402329"),
		Entry("seconds without a fraction", "12"),
		Entry("nothing", ""),
	)
})

var _ = Describe("ChangedSince, of a recorded config log", func() {
	// Rook set the options of the radosgw's entity in the last of the log's six
	// changesets. The one before it, of the monitors' own options, is over a
	// minute older, and the first, which changes nothing, is the epoch's.
	var log string
	var set, before time.Time

	at := func(n int) time.Time {
		GinkgoHelper()
		stamps := regexp.MustCompile(`"timestamp":"([^"]+)"`).FindAllStringSubmatch(log, -1)
		Expect(stamps).To(HaveLen(6))
		t, err := clusterconf.StampTime(stamps[n][1])
		Expect(err).NotTo(HaveOccurred())
		return t
	}
	changed := func(window int, option, entity string, start time.Time) bool {
		GinkgoHelper()
		got, err := clusterconf.ChangedSince([]byte(log), window, option, entity, start)
		Expect(err).NotTo(HaveOccurred())
		return got
	}

	for _, release := range []string{"squid", "tentacle"} {
		Context("of "+release, func() {
			BeforeEach(func() {
				log = recorded(release, "config-log.json")
				set, before = at(0), at(1)
				Expect(set.Sub(before)).To(BeNumerically(">", time.Minute))
				Expect(at(5)).To(Equal(time.Unix(0, 0).UTC()))
			})

			It("counts a change of the option for the entity after the start, and none before it", func() {
				Expect(changed(10, lcOption, radosgwEntity, set.Add(-time.Microsecond))).To(BeTrue())
				Expect(changed(10, lcOption, radosgwEntity, set)).To(BeFalse())
			})

			It("counts no change of another option or another entity", func() {
				Expect(changed(10, "rgw_no_such_option", radosgwEntity, before)).To(BeFalse())
				Expect(changed(10, lcOption, rgwGoEntity, before)).To(BeFalse())
				Expect(changed(10, "mon_allow_pool_delete", rgwGoEntity, time.Unix(1, 0))).To(BeTrue(), "global is every entity's")
			})

			It("counts a log as full as the window, every entry after the start, as a change older than it reaches", func() {
				old := time.Unix(-1, 0)
				Expect(changed(6, "rgw_no_such_option", radosgwEntity, old)).To(BeTrue())
				Expect(changed(7, "rgw_no_such_option", radosgwEntity, old)).To(BeFalse(), "a log short of the window reaches back to its first change")
				Expect(changed(6, "rgw_no_such_option", radosgwEntity, before)).To(BeFalse(), "it reaches back past the start")
			})

			It("fails on a timestamp it cannot read rather than skipping the entry", func() {
				torn := strings.Replace(log, "+0000", "", 1)
				_, err := clusterconf.ChangedSince([]byte(torn), 10, lcOption, radosgwEntity, set)
				Expect(err).To(MatchError(MatchRegexp(`^the config log: unparsed timestamp "[^"]+"$`)))
			})
		})
	}
})

var _ = Describe("a recorded object store that Rook has reconciled", func() {
	for _, release := range []string{"squid", "tentacle"} {
		It("is reconciled with the option it holds, until its options change again, on "+release, func() {
			store := recorded(release, "objectstore.json")
			Expect(clusterconf.Reconciled([]byte(store), "false")).To(BeTrue())
			Expect(clusterconf.Reconciled([]byte(store), "true")).To(BeFalse(), "it holds another value")

			// The API server counts a change of the spec in the generation, and Rook
			// has yet to observe it.
			generation := regexp.MustCompile(`"generation": (\d+)`)
			Expect(generation.FindAllString(store, -1)).To(HaveLen(1))
			changed := generation.ReplaceAllString(store, `"generation": ${1}0`)
			Expect(clusterconf.Reconciled([]byte(changed), "false")).To(BeFalse())
		})
	}
})
