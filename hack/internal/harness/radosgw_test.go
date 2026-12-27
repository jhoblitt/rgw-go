package harness_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing/fstest"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/hack/internal/harness"
)

var _ = Describe("RadosgwEntries", func() {
	DescribeTable("decodes Rook's radosgw, keeping its compacted text, and none of the rgw-gos listed beside it nor the summary",
		func(release string, gid int, started, id string) {
			dump := recorded(release, "service-dump.json")
			Expect(bytes.Count(dump, []byte(`"id":"rgw-go-check-`))).To(BeNumerically(">", 0), "the recorded map lists rgw-gos")
			got, err := harness.RadosgwEntries(dump)
			Expect(err).NotTo(HaveOccurred())
			Expect(got).To(HaveLen(1))
			Expect(got[0].GID).To(BeEquivalentTo(gid))
			Expect(got[0].StartStamp).To(Equal(started))
			Expect(got[0].Metadata).To(HaveKeyWithValue("id", id))
			Expect(got[0].Raw).To(HavePrefix("{"))
			Expect(string(dump)).To(ContainSubstring(got[0].Raw))

			realm, zonegroup, zone, err := got[0].Site()
			Expect(err).NotTo(HaveOccurred())
			Expect([]string{realm, zonegroup, zone}).To(HaveEach("ceph-objectstore"))
			Expect(got[0].Frontends()).To(Equal("beast port=80 tcp_nodelay=1"))
		},
		Entry("of Squid", "squid", 4662, "2026-12-25T21:21:59.650777+0000", "ceph.objectstore.a"),
		Entry("of Tentacle", "tentacle", 4596, "2026-12-25T21:21:45.111396+0000", "ceph.objectstore.a"),
	)

	It("lists none for a map without a radosgw's service", func() {
		without := bytes.Replace(recorded("squid", "service-dump.json"), []byte(`"rgw":`), []byte(`"other":`), 1)
		got, err := harness.RadosgwEntries(without)
		Expect(err).NotTo(HaveOccurred())
		Expect(got).To(BeEmpty())
	})

	It("refuses output that is cut short", func() {
		dump := recorded("squid", "service-dump.json")
		_, err := harness.RadosgwEntries(dump[:len(dump)/2])
		Expect(err).To(MatchError(ContainSubstring("decoding ceph service dump")))
	})
})

var _ = Describe("Radosgw", func() {
	It("refuses a site it does not name whole", func() {
		_, _, _, err := harness.Radosgw{Metadata: map[string]string{"realm_name": "r"}, Raw: "{raw}"}.Site()
		Expect(err).To(MatchError("the radosgw reports no realm, zonegroup or zone: {raw}"))
	})

	It("has no entity without an id", func(ctx SpecContext) {
		_, err := harness.Cluster{}.RadosgwEntity(ctx, harness.Radosgw{Raw: "{raw}"})
		Expect(err).To(MatchError("the radosgw reports no id: {raw}"))
	})
})

var _ = Describe("Poll", func() {
	var (
		clock  time.Time
		sleeps int
		poll   harness.Poll
	)

	BeforeEach(func() {
		clock, sleeps = time.Date(2026, 10, 22, 12, 0, 0, 0, time.UTC), 0
		poll = harness.Poll{
			Now: func() time.Time { return clock },
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps++
				clock = clock.Add(d)
				return nil
			},
			Wait: 3 * time.Minute, Every: 5 * time.Second,
		}
	})

	gaveUp := func(last error) error { return fmt.Errorf("gave up: %w", last) }

	It("tries at once, and again every Every until try is done", func(ctx SpecContext) {
		tries := 0
		Expect(poll.Until(ctx, func() (bool, error) { tries++; return tries == 3, errors.New("not yet") }, gaveUp)).To(MatchError("not yet"))
		Expect(sleeps).To(Equal(2))
	})

	It("gives up once Wait has passed, with try's last error", func(ctx SpecContext) {
		err := poll.Until(ctx, func() (bool, error) { return false, fmt.Errorf("try after %d sleeps", sleeps) }, gaveUp)
		Expect(err).To(MatchError("gave up: try after 36 sleeps"), "a try every 5 s from 0 to 180 s")
	})

	It("ends with the sleep that is cut short", func(ctx SpecContext) {
		poll.Sleep = func(context.Context, time.Duration) error { return context.Canceled }
		Expect(poll.Until(ctx, func() (bool, error) { return false, nil }, gaveUp)).To(MatchError(context.Canceled))
	})
})

var _ = Describe("a service map that does not settle to one radosgw", func() {
	It("is reported with the entries it last listed", func() {
		Expect(harness.Unsettled(3*time.Minute, []harness.Radosgw{{Raw: `{"gid":4100}`}, {Raw: `{"gid":4721}`}}, nil)).
			To(MatchError(`the service map did not settle to one radosgw in 180s (radosgw entries: [{"gid":4100},{"gid":4721}]); ` +
				"the manager drops a stopped radosgw within about a minute, so none is running or more than one is"))
		Expect(harness.Unsettled(3*time.Minute, nil, nil)).To(MatchError(ContainSubstring("(radosgw entries: []);")))
	})

	It("is reported with the reason when it could not be read", func() {
		Expect(harness.Unsettled(3*time.Minute, nil, errors.New("exit status 110: timed out"))).
			To(MatchError("the service map did not settle to one radosgw in 180s: " +
				"ceph service dump failed, so the service map could not be read: exit status 110: timed out"))
	})
})

var _ = Describe("RgwGoPID", func() {
	var pidFile string

	BeforeEach(func() { pidFile = filepath.Join(GinkgoT().TempDir(), "rgw-go.pid") })

	DescribeTable("counts only a pid whose process is rgw-go",
		func(text *string, comm, want string) {
			if text != nil {
				Expect(os.WriteFile(pidFile, []byte(*text), 0o600)).To(Succeed())
			}
			proc := fstest.MapFS{"777/comm": {Data: []byte(comm)}}
			Expect(harness.RgwGoPID(proc, pidFile)).To(Equal(want))
		},
		Entry("rgw-go's", new("777\n"), "rgw-go\n", "777"),
		Entry("a reused pid's", new("777\n"), "bash\n", ""),
		Entry("a pid with no process", new("778\n"), "rgw-go\n", ""),
		Entry("a file that is not a pid", new("seven\n"), "rgw-go\n", ""),
		Entry("no pid file", nil, "rgw-go\n", ""),
	)
})
