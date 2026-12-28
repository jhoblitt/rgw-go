//go:build integration

package driver_test

import (
	"fmt"
	"slices"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// readsOLH takes a read of the key's OLH entry in the index.
var readsOLH = cephtap.Step(func(x *radosclient.ExecStep) bool {
	return x.Method == "bi_get" && rgwcls.DecodeBIGetOp(denc.NewDecoder(x.In)).Type == rgwcls.BIIndexOLH
})

// overwritten has W0 store its data and come to its link, and W1 replace that
// data. W1 answers, or stops before its own link when dies is set.
func (e lateRemoval) overwritten(dies bool) (w0, w1 *request) {
	w0 = e.writes(0, "W0", op.PutParams{})
	e.past(w0, "completion", beforeCompletion)
	w1 = e.writes(0, "W1", op.PutParams{})
	if dies {
		e.past(w1, "completion", beforeCompletion)
		w1.Dies = new(0)
		return w0, w1
	}
	e.whole(w1)
	return w0, w1
}

func currentOf(st *keyState) *rgwcls.DirEntry {
	if i := slices.IndexFunc(st.listed, func(en rgwcls.DirEntry) bool { return isCurrent(&en) }); i >= 0 {
		return &st.listed[i]
	}
	return nil
}

var _ = Describe("the late link of a null write whose data another write replaced", cephtest.CheckCluster, func() {
	setUp := func(e lateRemoval, only bool) {
		e.suspended()
		if only {
			e.onlyNull()
		}
	}

	DescribeTable("leaves the DELETE of the write that replaced it as it was answered",
		func(only bool, del string, refused bool, late func(e lateRemoval, d func() *request) *request) {
			marker := del == plainDelete
			var w0 *request
			st, holds, faults := runOrder(true, func(e lateRemoval) {
				setUp(e, only)
				w0 = late(e, func() *request {
					switch del {
					case plainDelete:
						d := slowMarker(e)
						e.past(d, "link of a marker", beforeLink)
						return d
					case radosgwDelete:
						e.radosgwUnlink(e.radosgwInit())
						return e.gets(0, "G") // carries it out in the radosgw's place
					default:
						d := slowDelete(e)
						e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
						return d
					}
				})
			})
			if refused {
				Expect(w0.Err).To(MatchError(op.ErrSlowDown), "it cannot tell which data goes")
			} else {
				Expect(w0.Err).NotTo(HaveOccurred())
			}
			Expect(faults).To(BeEmpty())
			Expect(holds).To(Equal("nobody"))
			Expect(listsNull(st)).To(BeFalse(), "the null version's data is listed")
			switch cur := currentOf(st); {
			case marker:
				Expect(cur).NotTo(BeNil())
				Expect(cur.Flags&rgwcls.FlagDeleteMarker).NotTo(BeZero(), "the marker is current")
			case only:
				Expect(st.listed).To(BeEmpty())
				Expect(st.header.Stats[rgwcls.CategoryMain].NumEntries).To(BeZero())
			default:
				Expect(cur).NotTo(BeNil())
				Expect(cur.Key.Instance).To(Equal("v1"), "current")
			}
		},
		lateLinks(),
	)

	It("lists the data of the write that replaced it, which stopped before its own link", func() {
		st, holds, faults := runOrder(true, func(e lateRemoval) {
			setUp(e, false)
			w0, _ := e.overwritten(true)
			e.whole(w0)
			schedMust("W0", w0.Err)
		})
		Expect(faults).To(HaveExactElements(logLeft), "the pending attribute of W1, which stopped")
		Expect(holds).To(Equal("W1"))
		Expect(listsNull(st)).To(BeTrue())
	})

	// A radosgw's removal, since the op tag of rgw-go's tells that it is for
	// older data, and over data tagged since, whose writer nothing tells to be
	// under way, so that nothing else is asked.
	DescribeTable("lists the data over a removal that is over",
		func(order func(e lateRemoval) *request) {
			st, holds, faults := runOrder(true, func(e lateRemoval) {
				setUp(e, false)
				w0 := order(e)
				e.whole(w0)
				schedMust("W0", w0.Err)
			})
			Expect(faults).To(HaveExactElements(logLeft), "the pending attribute of W1, which stopped")
			Expect(holds).To(Equal("W1"))
			Expect(listsNull(st)).To(BeTrue())
		},
		Entry("its replay stopped before the trim", func(e lateRemoval) *request {
			g := radosgwLogged(e)
			e.until(g, "tail", e.tail())
			g.Dies = new(0)
			w0, _ := e.overwritten(true)
			e.fences()
			return w0
		}),
		Entry("recorded between the read of the log and that of the head", func(e lateRemoval) *request {
			w0 := e.writes(0, "W0", op.PutParams{})
			e.past(w0, "completion", beforeCompletion)
			g := radosgwLogged(e)
			e.until(g, "head op", e.headOp()) // W0's data is gone
			w1 := e.writes(0, "W1", op.PutParams{})
			e.past(w1, "completion", beforeCompletion)
			w1.Dies = new(0)
			e.fences()
			e.past(w0, "read of the log", readsOLH)
			e.past(g, "head op", e.headOp())
			g.Dies = new(0)
			return w0
		}),
	)

	// A radosgw that stops there leaves its DELETE to whoever reads the key next,
	// and nothing tells the write that it has stopped.
	for _, only := range []bool{false, true} {
		for _, ahead := range []time.Duration{-3 * time.Second, 0, 3 * time.Second} {
			for name, order := range stoppedDeletes {
				key := ", over v1"
				if only {
					key = ", over no other version"
				}
				It(fmt.Sprintf("is made where a radosgw's DELETE has logged a removal and stopped: %s, its clock %v ahead%s", name, ahead, key), func() {
					var w0, w1 *request
					st, holds, _ := runOrder(false, func(e lateRemoval) {
						setUp(e, only)
						e.settled()
						w0, w1 = order(e, func() { e.radosgwUnlink(e.radosgwInitAt(time.Now().Add(ahead))) })
						e.whole(e.gets(0, "G"))
						if w1.Dies == nil {
							e.whole(w1)
							schedMust("W1", w1.Err)
						}
					})
					Expect(w0.Err).NotTo(HaveOccurred())
					Expect(holds).To(Equal("W1"))
					Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
					Expect(currentOf(st).Key.Instance).To(BeEmpty(), "the null version is current")
				})
			}
		}
	}

	// The answer says nothing of the DELETE, whose radosgw may have stopped.
	It("answers 503 to a radosgw's removal once it has carried that out", func() {
		var w0 *request
		_, holds, faults := runOrder(true, func(e lateRemoval) {
			setUp(e, false)
			w0, _ = e.overwritten(false)
			e.radosgwUnlink(e.radosgwInit())
			e.whole(w0)
			Expect(e.state().versions[""]).To(BeNil(), "the data")
		})
		Expect(w0.Err).To(MatchError(op.ErrSlowDown))
		Expect(faults).To(BeEmpty())
		Expect(holds).To(Equal("nobody"))
	})

	It("gives way to nothing where the data stored is the write's own", func() {
		_, _, faults := runOrder(true, func(e lateRemoval) {
			setUp(e, false)
			w := e.writes(0, "W", op.PutParams{})
			e.past(w, "completion", beforeCompletion)
			d := e.deletes(0, "D", meta.NullInstance)
			e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
			reads := len(e.did(cephsched.Sends(readsOLH)))
			e.past(w, "link", beforeLink)
			Expect(e.did(cephsched.Sends(readsOLH))).To(HaveLen(reads), "reads of the log")
			e.whole(d)
			e.whole(w)
			schedMust("W", w.Err)
		})
		Expect(faults).To(BeEmpty())
	})
})

// stoppedDeletes each have a radosgw log a removal and stop, and W1 replace W0's
// data and come between its completion and its link, before W0 links.
var stoppedDeletes = map[string]func(e lateRemoval, logs func()) (w0, w1 *request){
	"before both writes, the second stops": func(e lateRemoval, logs func()) (w0, w1 *request) {
		logs()
		time.Sleep(time.Second)
		w0, w1 = e.overwritten(true)
		e.whole(w0)
		return w0, w1
	},
	"before both writes, the second is slow": func(e lateRemoval, logs func()) (w0, w1 *request) {
		logs()
		time.Sleep(time.Second)
		w0, w1 = e.slowlyOverwritten()
		e.whole(w0)
		return w0, w1
	},
	"between the two writes, the second stops": func(e lateRemoval, logs func()) (w0, w1 *request) {
		w0 = e.writes(0, "W0", op.PutParams{})
		e.past(w0, "completion", beforeCompletion)
		logs()
		time.Sleep(time.Second)
		w1 = e.writes(0, "W1", op.PutParams{})
		e.past(w1, "completion", beforeCompletion)
		w1.Dies = new(0)
		e.whole(w0)
		return w0, w1
	},
	"between the two writes, the second is slow": func(e lateRemoval, logs func()) (w0, w1 *request) {
		w0 = e.writes(0, "W0", op.PutParams{})
		e.past(w0, "completion", beforeCompletion)
		logs()
		time.Sleep(time.Second)
		w1 = e.writes(0, "W1", op.PutParams{})
		e.past(w1, "completion", beforeCompletion)
		e.whole(w0)
		return w0, w1
	},
	// An attribute write takes W1's write tag off the head, by which its pending
	// attr is told.
	"before both writes, the data tagged since": func(e lateRemoval, logs func()) (w0, w1 *request) {
		logs()
		time.Sleep(time.Second)
		w0, w1 = e.slowlyOverwritten()
		e.fences()
		e.whole(w0)
		return w0, w1
	},
}

// slowlyOverwritten is overwritten with W1 held at its link.
func (e lateRemoval) slowlyOverwritten() (w0, w1 *request) {
	w0 = e.writes(0, "W0", op.PutParams{})
	e.past(w0, "completion", beforeCompletion)
	w1 = e.writes(0, "W1", op.PutParams{})
	e.past(w1, "completion", beforeCompletion)
	return w0, w1
}

// fences gives the key's head another write tag, as an attribute write does.
func (e lateRemoval) fences() {
	w := radosclient.NewWriteOp()
	w.SetXattr(meta.AttrIDTag, []byte("fence\x00"))
	schedMust("tagging the head", e.write(schedData, e.headOID(""), w))
}

// The DELETEs of lateLinks. rgw-go's looks at the head again after its replay and
// removes what a late link has listed since; a radosgw's answers 204 over it.
const (
	nullDelete    = "a DELETE of the null version"
	plainDelete   = "a plain DELETE"
	radosgwDelete = "a radosgw's DELETE of the null version"
)

// lateLinks each have W0's link come late, once d has begun a DELETE and logged
// its removal of W1's data.
func lateLinks() []TableEntry {
	orders := []struct {
		name string
		over bool // the removal is over before the link
		run  func(e lateRemoval, d func() *request) (w0 *request)
	}{
		{"its first link", false, func(e lateRemoval, d func() *request) *request {
			w0, _ := e.overwritten(false)
			del := d()
			e.whole(w0)
			e.whole(del)
			return w0
		}},
		{"its first link, the removal carried out first", true, func(e lateRemoval, d func() *request) *request {
			w0, _ := e.overwritten(false)
			e.whole(d())
			e.whole(w0)
			return w0
		}},
		{"its second link, the first refused", false, func(e lateRemoval, d func() *request) *request {
			w0 := e.writes(0, "W0", op.PutParams{})
			e.until(w0, "first link", beforeLink)
			e.whole(e.tagsKey(0, "T").request) // changes the entry that the link compares
			e.past(w0, "first link", beforeLink)
			e.until(w0, "second link", beforeLink)
			e.whole(e.writes(0, "W1", op.PutParams{}))
			del := d()
			e.whole(w0)
			e.whole(del)
			return w0
		}},
		{"a link that had read the log before the unlink", false, func(e lateRemoval, d func() *request) *request {
			w0, _ := e.overwritten(false)
			e.until(w0, "link", beforeLink)
			del := d()
			e.whole(w0)
			e.whole(del)
			return w0
		}},
	}
	var out []TableEntry
	for _, o := range orders {
		for _, only := range []bool{false, true} {
			for _, del := range []string{nullDelete, plainDelete, radosgwDelete} {
				name := o.name + ", " + del
				if only {
					name += ", over no other version"
				}
				out = append(out, Entry(name, only, del, del == radosgwDelete && !o.over, o.run))
			}
		}
	}
	return out
}
