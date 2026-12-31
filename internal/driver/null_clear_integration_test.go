//go:build integration

package driver_test

import (
	"context"
	"slices"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// nullRemovers each begin a replay that takes the null data.
var nullRemovers = map[string]func(e lateRemoval) *request{
	"a DELETE": func(e lateRemoval) *request { return e.deletes(0, "D", meta.NullInstance) },
	"a GET's replay": func(e lateRemoval) *request {
		e.logged()
		return e.gets(0, "G")
	},
}

// A removal of the key's only version ends in the clear of its OLH, which
// removes the head whose data it took a moment before.
var _ = Describe("a null write's data stored before the clear of its key's OLH", cephtest.CheckCluster, func() {
	const answered, waiting, stopping = "answered", "still waiting", "stopped before its link"
	// landing takes a write's head op over the OLH head it read. A completion
	// carries the removal out first, and creates the head anew.
	landing := func(e lateRemoval, kind string) cephtap.Match {
		return e.onHead(func(o cephtap.Op) bool {
			over := kind == "CompleteMultipartUpload" || cephtap.Calls("obj_remove")(o)
			return over && cephtap.Step(func(x *radosclient.SetXattrStep) bool { return x.Name == meta.AttrManifest })(o)
		})
	}
	for remover, sent := range nullRemovers {
		for kind := range nullWriters {
			if kind == "PutObject If-None-Match" {
				continue // no other step than a PutObject's
			}
			for _, end := range []string{answered, waiting, stopping} {
				It("is kept, or its tails are queued: "+kind+", "+end+", beside "+remover, func() {
					var w *request
					_, holds, faults := runOrder(true, func(e lateRemoval) {
						e.suspended()
						e.onlyNull()
						e.settled()
						send := nullWriters[kind](e, "W")
						e.settled()
						r := sent(e)
						e.past(r, "removal", cephtap.Calls("obj_remove"))
						w = send()
						switch end {
						case answered:
							e.whole(w)
						case waiting:
							e.past(w, "head", landing(e, kind))
						default:
							e.past(w, "head", landing(e, kind))
							w.Dies = new(0)
						}
						e.whole(r)
						if end != stopping {
							e.whole(w)
						}
					})
					if end == stopping {
						Expect(holds).To(Equal("W"))
						// What any write leaves whose gateway stops before its link.
						Expect(slices.DeleteFunc(faults, func(f string) bool {
							return slices.Contains([]string{logLeft, storedNotListed, storedNoEntry, entryOther, keyServes}, f)
						})).To(BeEmpty())
						return
					}
					Expect(faults).To(BeEmpty())
					Expect(w.Err).To(Or(Not(HaveOccurred()), MatchError(op.ErrSlowDown)))
					Expect(holds).To(Equal("W"))
				})
			}
		}
	}

	// A GET keeps the version under its hold, which a purge's DELETE takes itself.
	// It then clears the OLH that the GET left, whatever write tag a radosgw's
	// attribute write, which compares none, has given the emptied head.
	It("removes the head that a radosgw tagged once a purge's DELETE had taken the data another replay kept", func() {
		var d *request
		st, _, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.onlyNull()
			e.settled()
			e.holds()
			d = e.deletesWith(false, op.DeleteParams{Unjudged: true, LockDecided: true})
			e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
			e.whole(e.gets(0, "G"))
			Expect(e.state().versions[""]).NotTo(BeNil(), "the GET has kept the version")
			e.past(d, "removal", e.takesData())
			e.fences()
			e.whole(d)
		})
		Expect(d.Err).NotTo(HaveOccurred())
		Expect(st.olhAttrs).To(BeEmpty(), "the head")
		Expect(st.olh).To(BeNil(), "the OLH entry")
	})

	// The DELETE makes a head for its removal, with a write tag, and finds no
	// data to take. The entry it met is a placeholder of another replay's.
	It("is not kept from a DELETE that found no data, whose clear removes the head it made", func() {
		var d *request
		left := true
		runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.onlyNull()
			schedMust("removing the null version", e.remove(context.Background(), 0, meta.NullInstance))
			e.settled()
			complete := e.prepares(rgwcls.OpDel, "late")
			d = e.deletes(0, "D", meta.NullInstance)
			e.past(d, "removal", cephtap.Calls("bucket_unlink_instance"))
			e.whole(d)
			o := radosclient.NewReadOp()
			o.Stat()
			left = e.get(schedData, e.headOID(""), o)
			complete(rgwcls.OpDel)
		})
		Expect(d.Err).NotTo(HaveOccurred())
		Expect(left).To(BeFalse(), "the head is there")
	})
})
