//go:build integration

package driver_test

import (
	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// putsLater are the PUTs that a client sends once the key has read as gone.
var putsLater = map[string]func(e lateRemoval) *request{
	"other bytes":    func(e lateRemoval) *request { return e.writes(0, "W", op.PutParams{}) },
	"the same bytes": func(e lateRemoval) *request { return e.putsAgain(0, "W", op.PutParams{}) },
}

// readsGone each have the DELETE d, past its init, come to where the PUT is sent.
var readsGone = map[string]func(e lateRemoval, d *request){
	"its init has landed": func(lateRemoval, *request) {},
	"a plain DELETE has put its marker over the data, which refused its unlink": func(e lateRemoval, d *request) {
		e.whole(e.deletes(0, "D2", ""))
		e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
		onHead := e.on(schedData, e.headOID(""))
		e.until(d, "read of the head for its next round", func(o cephtap.Op) bool { return onHead(o) && !cephtap.Writes(o) })
	},
}

// The init of a DELETE gives an object written before its bucket was versioned an OLH
// without a version, so a GET finds the key gone while its data is still there. A PUT
// that a client sends then comes after the DELETE.
var _ = Describe("a DELETE of versionId=null of an object written before versioning", cephtest.CheckCluster, func() {
	for when, order := range readsGone {
		for bytes, put := range putsLater {
			It("removes no PUT of "+bytes+" sent once "+when, func() {
				var d, w *request
				st, _, _ := runOrder(false, func(e lateRemoval) {
					e.keyOf("suspended plain")
					e.settled()
					d = e.deletes(0, "D", meta.NullInstance)
					e.past(d, "init", cephtap.Writes, e.on(schedData, e.headOID("")))
					order(e, d)
					w = put(e)
					e.whole(w)
					e.whole(d)
				})
				Expect(w.Err).NotTo(HaveOccurred())
				Expect(answered204(d)).To(BeTrue(), "%v", d.Err)
				Expect(st.versions[""]).NotTo(BeNil(), "the data")
				Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
				Expect(currentOf(st).Key.Instance).To(BeEmpty(), "the null version is current")
			})
		}
	}

	// The marker's link comes after the PUT's, and a GET, which goes by the log, would
	// take the PUT's data for what the marker replaced.
	for bytes, put := range putsLater {
		It("removes no PUT of "+bytes+" under its delete marker, though a GET carries its log out", func() {
			var d, w *request
			st, _, _ := runOrder(false, func(e lateRemoval) {
				e.keyOf("suspended plain")
				e.settled()
				d = e.deletes(0, "D", "")
				e.past(d, "init", cephtap.Writes, e.on(schedData, e.headOID("")))
				w = put(e)
				e.past(w, "link", beforeLink)
				e.past(d, "link", beforeLink)
				e.whole(e.gets(0, "G"))
				e.whole(w)
				e.whole(d)
			})
			Expect(w.Err).NotTo(HaveOccurred())
			Expect(answered204(d)).To(BeTrue(), "%v", d.Err)
			Expect(st.versions[""]).NotTo(BeNil(), "the data")
			Expect(currentOf(st).Key.Instance).To(BeEmpty())
			Expect(currentOf(st).Flags&rgwcls.FlagDeleteMarker).To(BeZero(), "the null version is current")
		})
	}
})

var _ = Describe("a PUT of the bytes that a DELETE under way has removed twice", cephtest.CheckCluster, func() {
	// A GET has taken the data that the first round kept, so the second one's init
	// lands on a head without any, and the marker's link comes after the PUT's.
	It("stays under the marker of a DELETE's second round, which a GET carries out", func() {
		var d, p *request
		st, _, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.settled()
			onHead := e.on(schedData, e.headOID(""))
			t := e.tagsKey(0, "T").request
			e.until(t, "head", cephtap.Writes, onHead)
			d = e.deletes(0, "D", "")
			e.past(d, "init", cephtap.Writes, onHead)
			e.past(d, "link", beforeLink)
			e.past(t, "head", cephtap.Writes, onHead)
			g := e.gets(0, "G")
			e.until(g, "removal", e.takesData())
			e.past(d, "trim", cephtap.Calls("bucket_trim_olh_log"))
			e.whole(g)
			e.whole(t)
			e.past(d, "second init", cephtap.Writes, onHead)
			p = e.putsAgain(0, "P", op.PutParams{})
			e.past(p, "link", beforeLink)
			e.past(d, "second link", beforeLink)
			e.whole(e.gets(0, "G2"))
			e.whole(p)
			e.whole(d)
		})
		Expect(p.Err).NotTo(HaveOccurred())
		Expect(answered204(d)).To(BeTrue(), "%v", d.Err)
		Expect(st.versions[""]).NotTo(BeNil(), "the data")
		Expect(currentOf(st).Key.Instance).To(BeEmpty())
		Expect(currentOf(st).Flags&rgwcls.FlagDeleteMarker).To(BeZero(), "the null version is current")
	})
})
