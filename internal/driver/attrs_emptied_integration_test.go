//go:build integration

package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The key is a plain object of a suspended bucket. A DELETE has taken its data
// and is still to clear the key's OLH.
var _ = Describe("a write of the tags of a head that a DELETE has emptied", cephtest.CheckCluster, func() {
	for kind := range nullWriters {
		if kind == "PutObject If-None-Match" {
			continue // no other entry than a PutObject's
		}
		It("is refused, and leaves no entry beside that of a later write: "+kind, func() {
			var w, t *request
			var entries []string
			report := runSchedules("held order", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				e := lateRemoval{l.open(s, 1)}
				e.keyOf("suspended plain")
				send := nullWriters[kind](e, "W")
				e.settled()
				d := e.deletes(0, "D", meta.NullInstance)
				e.until(d, "clear", e.onHead(cephtap.Has[*radosclient.RemoveStep]))
				t = e.tagsKey(0, "T").request
				e.whole(t)
				e.whole(d)
				w = send()
				e.whole(w)
				s.Rest()
				e.settled()
				e.rest(3)
				entries = nil
				st := e.state()
				for key := range st.entries {
					entries = append(entries, key)
				}
				return e.judge(st, nil)
			})
			AddReportEntry("schedule", report.Last.String(), ReportEntryVisibilityFailureOrVerbose)
			Expect(report.Found).To(BeEmpty())
			Expect(report.Err()).NotTo(HaveOccurred())
			Expect(t.Err).To(MatchError(op.ErrNoSuchKey))
			Expect(w.Err).NotTo(HaveOccurred())
			Expect(entries).To(ConsistOf("k"))
		})
	}

	// The tag write would land on the PUT's head, whose entry its completion then
	// replaces: it has read no write tag to compare.
	It("is refused, and takes nothing from a PUT that lands before its write", func() {
		var w, t *request
		_, holds, faults := runOrder(true, func(e lateRemoval) {
			e.suspended()
			e.onlyNull()
			e.settled()
			d := e.deletes(0, "D", meta.NullInstance)
			e.until(d, "clear", e.onHead(cephtap.Has[*radosclient.RemoveStep]))
			t = e.tagsKey(0, "T").request
			e.Past(t.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op")))
			w = e.writes(0, "W", op.PutParams{})
			e.until(w, "completion", beforeCompletion)
			e.whole(t)
			e.whole(d)
			e.whole(w)
		})
		Expect(t.Err).To(MatchError(op.ErrNoSuchKey))
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(faults).To(BeEmpty())
		Expect(holds).To(Equal("W"))
	})
})
