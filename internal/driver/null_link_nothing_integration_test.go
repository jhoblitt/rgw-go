//go:build integration

package driver_test

import (
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// empties takes the null version's data from the key's head, as a removal does.
func (e lateRemoval) empties() {
	w := radosclient.NewWriteOp()
	rgwcls.ObjRemove(w, []string{meta.AttrOLHPrefix}, cephlink.Release())
	schedMust("removing the data", e.write(schedData, e.headOID(""), w))
}

const canceledRemoval = "the removal of the data is canceled in the index"

var readsEntry = cephtap.Calls("bi_get")

// takenBeforeLink are orders of a write and of a removal of its data.
var takenBeforeLink = map[string]func(e lateRemoval) *request{
	"a late replay's prepare lands just before its link": func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.past(w, "completion", beforeCompletion)
		e.whole(radosgwLogged(e))
		e.until(w, "link", beforeLink)
		complete := e.prepares(rgwcls.OpDel, "late")
		e.past(w, "link", beforeLink)
		e.whole(w)
		complete(rgwcls.OpDel)
		return w
	},
	"a late replay's prepare lands before it reads its entry": func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.past(w, "completion", beforeCompletion)
		e.whole(radosgwLogged(e))
		complete := e.prepares(rgwcls.OpDel, "late")
		e.past(w, "read of its entry", readsEntry)
		complete(rgwcls.OpDel)
		e.whole(w)
		return w
	},
	// The first removal takes the entry between the write's reads of the marker and
	// of the entry.
	"a late replay's prepare lands just before its link, after another removal took its entry": func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.past(w, "completion", beforeCompletion)
		first := e.prepares(rgwcls.OpDel, "first")
		e.past(w, "read of its entry", readsEntry)
		e.whole(radosgwLogged(e))
		first(rgwcls.OpDel)
		e.until(w, "link", beforeLink)
		complete := e.prepares(rgwcls.OpDel, "late")
		e.past(w, "link", beforeLink)
		e.whole(w)
		complete(rgwcls.OpDel)
		return w
	},
	"its own completion makes the entry again": func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.until(w, "completion", beforeCompletion)
		e.whole(radosgwLogged(e))
		e.whole(w)
		return w
	},
	"its own completion lands before the replay's tail": func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.until(w, "completion", beforeCompletion)
		g := radosgwLogged(e)
		e.until(g, "tail", e.tail())
		e.past(w, "completion", beforeCompletion)
		e.whole(g)
		e.whole(w)
		return w
	},
	"its own completion makes the entry again, and a second replay ends the removal": func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.until(w, "completion", beforeCompletion)
		g := radosgwLogged(e)
		e.until(g, "its completion", beforeCompletion)
		g2 := e.gets(0, "G2")
		e.whole(g2)
		e.whole(g)
		e.whole(w)
		return w
	},
	// The cancel puts the entry's epoch back, so the completion is no stale one.
	// Nothing is left in the log that would have a replay take the entry.
	"its own completion makes the entry again after an attribute write's cancel": func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.until(w, "completion", beforeCompletion)
		e.whole(radosgwLogged(e))
		e.prepares(rgwcls.OpAdd, "attrs")(rgwcls.OpCancel)
		e.whole(w)
		return w
	},
	// The remover's op took the data and timed out, so it cancels its index op.
	canceledRemoval: func(e lateRemoval) *request {
		w := e.writes(0, "W", op.PutParams{})
		e.past(w, "completion", beforeCompletion)
		e.radosgwUnlink(e.radosgwInit())
		complete := e.prepares(rgwcls.OpDel, "remover")
		e.empties()
		complete(rgwcls.OpCancel)
		e.whole(w)
		return w
	},
}

// The removal is a radosgw's, whose op tag does not tell what data it is for, so
// that a replay takes the write's own. The write's client is answered 200 all
// the same: the removal came after it.
var _ = Describe("a null write whose data a removal has taken links nothing", cephtest.CheckCluster, func() {
	for name, order := range takenBeforeLink {
		for _, only := range []bool{false, true} {
			key := ", the key has a version besides"
			if only {
				key = ", the key has none besides"
			}
			It(name+key, func() {
				var w *request
				st, holds, faults := runOrder(true, func(e lateRemoval) {
					e.suspended()
					if only {
						e.onlyNull()
					}
					e.settled()
					time.Sleep(time.Second)
					w = order(e)
				})
				Expect(w.Err).NotTo(HaveOccurred())
				if name == canceledRemoval {
					// The remover would have queued them.
					faults = slices.DeleteFunc(faults, func(f string) bool { return f == tailsLeft })
				}
				Expect(faults).To(BeEmpty())
				Expect(holds).To(Equal("nobody"))
				Expect(listsNull(st)).To(BeFalse(), "the null version is listed")
			})
		}
	}

	for name, other := range map[string]func(e lateRemoval) *request{
		"a named version's": func(e lateRemoval) *request { return e.versionPut("N") },
		"a plain DELETE's":  func(e lateRemoval) *request { return e.deletes(0, "N", "") },
	} {
		It("another writer's link lands between its reads of the marker and of the entry: "+name, func() {
			var w, n *request
			_, holds, faults := runOrder(true, func(e lateRemoval) {
				e.suspended()
				e.onlyNull()
				e.settled()
				time.Sleep(time.Second)
				w = e.writes(0, "W", op.PutParams{})
				e.past(w, "completion", beforeCompletion)
				e.whole(radosgwLogged(e))
				e.past(w, "read of the plain key", readsEntry)
				n = other(e)
				e.past(n, "link", beforeLink)
				e.whole(w)
				e.whole(n)
			})
			Expect(w.Err).NotTo(HaveOccurred())
			Expect(n.Err).NotTo(HaveOccurred())
			Expect(faults).To(BeEmpty())
			Expect(holds).To(Equal("nobody"))
		})
	}

	// The class finds no entry for its link, and by the time the write looks why,
	// another one's completion has made one.
	It("another null write's entry comes just after its refused link", func() {
		var w, w2 *request
		_, holds, faults := runOrder(true, func(e lateRemoval) {
			e.suspended()
			e.settled()
			time.Sleep(time.Second)
			w = e.writes(0, "W", op.PutParams{})
			e.past(w, "completion", beforeCompletion)
			e.until(w, "link", beforeLink)
			complete := e.prepares(rgwcls.OpDel, "late")
			e.past(w, "refused link", beforeLink)
			e.whole(radosgwLogged(e))
			complete(rgwcls.OpDel)
			e.past(w, "link again", beforeLink)
			w2 = e.writes(0, "W2", op.PutParams{})
			e.past(w2, "completion", beforeCompletion)
			e.whole(w)
			e.whole(w2)
		})
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(w2.Err).NotTo(HaveOccurred())
		Expect(faults).To(BeEmpty())
		Expect(holds).To(Equal("W2"))
	})

	// The write found no entry behind the version marker. A clear takes the marker
	// since, and a late removal's prepare lands at the plain key.
	It("a late replay's prepare lands without the marker just before its link", func() {
		var w *request
		st, _, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.settled()
			time.Sleep(time.Second)
			w = e.writes(0, "W", op.PutParams{})
			e.past(w, "completion", beforeCompletion)
			e.until(w, "link", beforeLink)
			complete := e.prepares(rgwcls.OpDel, "late")
			e.past(w, "refused link", beforeLink)
			e.whole(radosgwLogged(e))
			complete(rgwcls.OpDel)
			e.until(w, "link again", beforeLink)
			e.dropEntries("k")
			complete = e.prepares(rgwcls.OpDel, "later")
			e.past(w, "link again", beforeLink)
			complete(rgwcls.OpDel)
			e.whole(w)
		})
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(listsNull(st)).To(BeFalse(), "the null version is listed")
	})

	// The completion of an older data's removal comes last, so the head still holds
	// the write when its wait ends. Then a radosgw's replay prepares, which compares
	// no entry, and takes the data once the write has been answered.
	It("gives way with 503 to a late replay's prepare just before its link, after a removal of older data took its entry alone", func() {
		var w *request
		st, _, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.settled()
			time.Sleep(time.Second)
			w = e.writes(0, "W", op.PutParams{})
			e.past(w, "completion", beforeCompletion)
			older := e.prepares(rgwcls.OpDel, "older")
			e.past(w, "read of the marker", readsEntry)
			e.past(w, "read of its entry", readsEntry)
			e.radosgwUnlink(e.radosgwInit())
			older(rgwcls.OpDel)
			e.until(w, "link", beforeLink)
			late := e.prepares(rgwcls.OpDel, "late")
			e.whole(w)
			e.empties()
			late(rgwcls.OpDel)
		})
		Expect(w.Err).To(MatchError(op.ErrSlowDown))
		Expect(listsNull(st)).To(BeFalse(), "the null version is listed")
	})

	DescribeTable("gives way with 503 at a placeholder over data",
		func(over func(e lateRemoval)) {
			var w *request
			_, _, _ = runOrder(false, func(e lateRemoval) {
				e.suspended()
				w = e.writes(0, "W", op.PutParams{})
				e.past(w, "completion", beforeCompletion)
				e.dropEntries(rgwcls.InstanceIndexKey(rgwcls.ObjKey{Name: "k"}, false))
				e.prepares(rgwcls.OpAdd, "other")
				over(e)
				e.whole(w)
			})
			Expect(w.Err).To(MatchError(op.ErrSlowDown))
		},
		Entry("whose write tag a fence moved", func(e lateRemoval) {
			fence := radosclient.NewWriteOp()
			fence.SetXattr(meta.AttrIDTag, []byte("fence\x00"))
			schedMust("fencing the head", e.write(schedData, e.headOID(""), fence))
		}),
		Entry("of its own", func(lateRemoval) {}),
		Entry("of a later write", func(e lateRemoval) {
			w2 := e.writes(0, "W2", op.PutParams{})
			e.until(w2, "completion", beforeCompletion)
		}),
	)
})

// W0's link is refused, for a DELETE took its data, which then clears the key's
// OLH. W0 finds no entry. By the time it links again W1 has stored a plain object
// and has only prepared its entry, which holds no size or ETag. W1 links nothing
// that would mend a listing made from that.
var _ = Describe("the repeated link of a null write whose data a DELETE took", cephtest.CheckCluster, func() {
	for kind := range nullWriters {
		if kind == "PutObject If-None-Match" {
			continue // no other entry than a PutObject's
		}
		It("does not list the entry that a later write has only prepared: "+kind, func() {
			var w0, w1, d *request
			st, holds, faults := runOrder(true, func(e lateRemoval) {
				e.suspended()
				e.onlyNull()
				send := nullWriters[kind](e, "W1")
				e.settled()
				w0 = e.writes(0, "W0", op.PutParams{})
				e.past(w0, "completion", beforeCompletion)
				e.until(w0, "link", beforeLink)
				d = e.deletes(0, "D", meta.NullInstance)
				e.until(d, "clear", e.onHead(cephtap.Has[*radosclient.RemoveStep]))
				e.past(w0, "refused link", beforeLink)
				e.past(w0, "cancel", e.onHead(func(cephtap.Op) bool { return true }))
				e.whole(d)
				e.until(w0, "init", e.onHead(cephtap.Step(func(x *radosclient.SetXattrStep) bool {
					return strings.HasPrefix(x.Name, meta.AttrOLHPendingPrefix)
				})))
				w1 = send()
				e.until(w1, "completion", beforeCompletion)
				e.past(w0, "link again", beforeLink)
				e.whole(w1)
				e.whole(w0)
			})
			Expect(d.Err).NotTo(HaveOccurred())
			Expect(w1.Err).NotTo(HaveOccurred())
			Expect(w0.Err).To(Or(Not(HaveOccurred()), MatchError(op.ErrSlowDown)))
			Expect(faults).To(BeEmpty())
			Expect(holds).To(Equal("W1"))
			Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
		})
	}
})
