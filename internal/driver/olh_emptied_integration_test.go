//go:build integration

package driver_test

import (
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// trimmedFirst has a DELETE of the key's only version trim the log of its removal,
// which a rewrite of the data has refused, before a GET that had read the log takes the
// data that the rewrite stored. rewrites is run once the removal is logged. The GET is
// held behind its removal.
func (e lateRemoval) trimmedFirst(rewrites func()) (d, g *request) {
	d = e.deletes(0, "D", meta.NullInstance)
	e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
	rewrites()
	g = e.gets(0, "G")
	e.until(g, "removal", e.takesData())
	e.past(d, "trim", cephtap.Calls("bucket_trim_olh_log"))
	e.past(g, "removal", e.takesData())
	return d, g
}

var _ = Describe("a key whose last version a replay takes once another has trimmed the log", cephtest.CheckCluster, func() {
	// The state is read before the passes over the bucket's record, which a bucket
	// without a lifecycle configuration does not have.
	gone := func(e lateRemoval) {
		GinkgoHelper()
		st := e.state()
		Expect(st.olhAttrs).To(BeEmpty(), "the head, by which a read finds an empty object")
		Expect(st.olh).To(BeNil(), "the OLH entry")
	}

	for _, first := range []string{"the DELETE", "the copy", "the GET"} {
		It(fmt.Sprintf("has no head left beside a copy onto itself, %s ending first", first), func() {
			var d, copied *request
			runOrder(false, func(e lateRemoval) {
				e.suspended()
				e.onlyNull()
				e.settled()
				copied = e.copies(selfCopyKinds[0])
				e.until(copied, "head", e.storesHead())
				var g *request
				d, g = e.trimmedFirst(func() { e.past(copied, "head", e.storesHead()) })
				ends := map[string]*request{"the DELETE": d, "the copy": copied, "the GET": g}
				e.whole(ends[first])
				for _, r := range []*request{g, copied, d} {
					e.whole(r)
				}
				gone(e)
			})
			Expect(answered204(d)).To(BeTrue(), "%v", d.Err)
		})
	}

	// Each alone is left to clear it.
	for _, last := range []string{"the GET", "the copy", "the next DELETE"} {
		It("has no head left once the DELETE has stopped and "+last+" has ended", func() {
			runOrder(false, func(e lateRemoval) {
				e.suspended()
				e.onlyNull()
				e.settled()
				rewrites := e.fences
				var copied *request
				if last == "the copy" {
					copied = e.copies(selfCopyKinds[0])
					e.until(copied, "head", e.storesHead())
					rewrites = func() { e.past(copied, "head", e.storesHead()) }
				}
				d, g := e.trimmedFirst(rewrites)
				d.Dies = new(0)
				switch last {
				case "the GET":
					e.whole(g)
				case "the copy":
					g.Dies = new(0)
					Expect(e.state().olhAttrs).NotTo(BeEmpty(), "the head, which the copy's pending attribute keeps")
					e.whole(copied)
				default:
					e.past(g, "completion", beforeCompletion)
					g.Dies = new(0)
					Expect(e.state().olhAttrs).NotTo(BeEmpty(), "the head")
					again := e.deletes(0, "D2", meta.NullInstance)
					e.whole(again)
					Expect(answered204(again)).To(BeTrue(), "%v", again.Err)
				}
				gone(e)
			})
		})
	}
})
