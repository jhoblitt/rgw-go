//go:build integration

package driver_test

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// selfCopy is a copy of the null version onto itself: small ones store the data
// anew in the head, one into another class streams it into new tails, and any
// other shares the tails. One with conditional has If-Match: * on its destination.
type selfCopy struct {
	name        string
	small       bool
	class       string
	conditional bool
}

var selfCopyKinds = []selfCopy{{name: "that shares the tails"}, {name: "of a short object", small: true}, {name: "into another class", class: coldClass}}

// copies has the copy c in the schedule, which reads the version by its name.
func (e lateRemoval) copies(c selfCopy) *request {
	r := rewrite()
	r.may = append(r.may, op.ErrSlowDown)
	name := "C"
	if slices.ContainsFunc(e.requests, func(r *request) bool { return r.Name == name }) {
		name = "C2"
	}
	if c.conditional {
		r.may = append(r.may, op.ErrConditionalRequestConflict, op.ErrPreconditionFailed)
	}
	return e.joins(r, name, func(ctx context.Context) error {
		st, err := existing(e.gateways[0].PrefetchObject(ctx, e.rec, schedKey(meta.NullInstance)))
		if err != nil {
			return err
		}
		p := op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: "tag-C", StorageClass: c.class}
		if c.conditional {
			p.Dest = op.DestConditions{IfMatch: "*"}.Holding(st)
		}
		_, err = e.gateways[0].CopyObject(ctx, st, e.rec, schedKey(""), p)
		return err
	})
}

// storesHead takes a write that stores an object's head.
func (e lateRemoval) storesHead() cephtap.Match {
	return e.onHead(cephtap.Has[*radosclient.WriteFullStep])
}

// takesData takes a removal's op on the key's head.
func (e lateRemoval) takesData() cephtap.Match { return e.onHead(cephtap.Calls("obj_remove")) }

// toReplay runs r until its replay, or to its end where it gives way and links
// nothing.
func (e lateRemoval) toReplay(r *request) {
	e.Until(r.Actor, cephsched.Sends(cephtap.Calls("bucket_read_olh_log")))
}

// copiesBeside are orders of a copy c beside the DELETE d, which logs removes.
var copiesBeside = map[string]func(e lateRemoval, c, d func() *request, unlinks cephtap.Match){
	"between the DELETE's read of the head and its removal": func(e lateRemoval, c, d func() *request, _ cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.until(del, "removal", e.takesData())
		e.whole(copied)
		e.whole(del)
	},
	"between the DELETE's read of the head and its removal, linking after it": func(e lateRemoval, c, d func() *request, _ cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.until(del, "removal", e.takesData())
		e.past(copied, "head", e.storesHead())
		e.whole(del)
		e.whole(copied)
	},
	// The init gives a key without an OLH one, and its head a new write tag.
	"between the DELETE's init and its unlink": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.until(del, "unlink", unlinks)
		e.whole(copied)
		e.whole(del)
	},
	"between the DELETE's init and its unlink, linking after it": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.until(del, "unlink", unlinks)
		e.past(copied, "head", e.storesHead())
		e.whole(del)
		e.whole(copied)
	},
	"before the DELETE's unlink": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		del := d()
		e.until(del, "unlink", unlinks)
		e.whole(c())
		e.whole(del)
	},
	"twice before the DELETE's unlink, the second of what the first stored": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		del := d()
		e.until(del, "unlink", unlinks)
		e.whole(c())
		e.whole(c())
		e.whole(del)
	},
	"before the DELETE's unlink, and a GET carries the removal out": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		del := d()
		e.until(del, "unlink", unlinks)
		e.whole(c())
		e.past(del, "unlink", unlinks)
		e.whole(e.gets(0, "G"))
		e.whole(del)
	},
	"under a GET that carries the removal out": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.past(del, "unlink", unlinks)
		g := e.gets(0, "G")
		e.until(g, "removal", e.takesData())
		e.past(copied, "head", e.storesHead())
		e.whole(g)
		e.whole(copied)
		e.whole(del)
	},
	"before a GET carries the removal out": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.past(del, "unlink", unlinks)
		e.past(copied, "head", e.storesHead())
		e.whole(e.gets(0, "G"))
		e.whole(copied)
		e.whole(del)
	},
	// The DELETE has read its removal in the log, and finds on the head that the
	// copy's replay is done with the log.
	"whole, under a DELETE that has read the log": func(e lateRemoval, c, d func() *request, _ cephtap.Match) {
		del := d()
		e.past(del, "read of the log", cephtap.Calls("bucket_read_olh_log"))
		e.whole(c())
		e.whole(del)
	},
	"held after its head": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.past(copied, "head", e.storesHead())
		del := d()
		e.past(del, "unlink", unlinks)
		e.whole(copied)
		e.whole(del)
	},
	"linked after the DELETE's unlink, and replayed after the whole DELETE": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.past(copied, "head", e.storesHead())
		del := d()
		e.past(del, "unlink", unlinks)
		e.toReplay(copied)
		e.whole(del)
		e.whole(copied)
	},
	"stored and linked after the DELETE's unlink, and replayed after the whole DELETE": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.past(del, "unlink", unlinks)
		e.toReplay(copied)
		e.whole(del)
		e.whole(copied)
	},
	"linked between the DELETE's read of the log and its prepare": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.until(del, "unlink", unlinks)
		e.Until(copied.Actor, cephsched.Sends(beforeLink))
		e.until(del, "prepare", cephtap.Calls("bucket_prepare_op"))
		e.toReplay(copied)
		e.whole(del)
		e.whole(copied)
	},
	"stored after the DELETE's unlink, linked before its prepare": func(e lateRemoval, c, d func() *request, unlinks cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		del := d()
		e.past(del, "unlink", unlinks)
		e.Until(copied.Actor, cephsched.Sends(beforeLink))
		e.Until(del.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))) // the copy may have carried the removal out
		e.toReplay(copied)
		e.whole(del)
		e.whole(copied)
	},
	"held after its head for the whole DELETE": func(e lateRemoval, c, d func() *request, _ cephtap.Match) {
		copied := c()
		e.past(copied, "head", e.storesHead())
		e.whole(d())
		e.whole(copied)
	},
	"held at its head for the whole DELETE": func(e lateRemoval, c, d func() *request, _ cephtap.Match) {
		copied := c()
		e.until(copied, "head", e.storesHead())
		e.whole(d())
		e.whole(copied)
	},
}

// A copy that reads the version before a DELETE of it has ended cannot have been
// made after that DELETE, so whatever the two are answered, the DELETE's client
// finds the version gone.
var _ = Describe("a copy of the null version onto itself beside a DELETE of it", cephtest.CheckCluster, func() {
	for name, order := range copiesBeside {
		for _, c := range selfCopyKinds {
			for _, key := range []string{"suspended", "suspended, no other version", "suspended plain"} {
				for _, marker := range []bool{false, true} {
					for kind, params := range deleteKinds {
						if kind != "a client's" && key != "suspended" {
							continue
						}
						what := "DELETE by id"
						if marker {
							what = "plain DELETE"
						}
						It("leaves nothing: "+kind+" "+what+", a copy "+c.name+" "+name+", the key "+key, func() {
							var copied, del *request
							st, holds, faults := runOrder(true, func(e lateRemoval) {
								e.small = c.small
								switch key {
								case "suspended, no other version":
									e.suspended()
									e.onlyNull()
								default:
									e.keyOf(key)
								}
								e.settled()
								unlinks := cephtap.Calls("bucket_unlink_instance")
								instance := meta.NullInstance
								if marker {
									unlinks, instance = beforeLink, ""
								}
								order(e, func() *request {
									copied = e.copies(c)
									return copied
								}, func() *request {
									del = e.deletesAs(0, "D", instance, params)
									return del
								}, unlinks)
							})
							Expect(del.Err).NotTo(HaveOccurred(), "the DELETE")
							Expect(faults).To(BeEmpty())
							Expect(holds).To(Equal("nobody"))
							Expect(listsNull(st)).To(BeFalse(), "the copy is listed")
							if marker {
								Expect(currentOf(st)).NotTo(BeNil())
								Expect(currentOf(st).Flags&rgwcls.FlagDeleteMarker).NotTo(BeZero(), "the marker is current")
							}
						})
					}
				}
			}
		}
	}

	// A replay that left the copy would have the DELETE begin again, as a client's
	// does, whose removal is held to the write tag that it read.
	for _, c := range selfCopyKinds {
		It("is taken by the removal that the DELETE has logged: a copy "+c.name, func() {
			_, holds, faults := runOrder(true, func(e lateRemoval) {
				e.small = c.small
				e.suspended()
				e.settled()
				order := copiesBeside["between the DELETE's read of the head and its removal, linking after it"]
				order(e, func() *request { return e.copies(c) }, func() *request { return e.deletesAs(0, "D", meta.NullInstance, deleteKinds["an admin's"]) }, nil)
				Expect(e.calls("bucket_unlink_instance")).To(HaveLen(1), "removals logged")
			})
			Expect(faults).To(BeEmpty())
			Expect(holds).To(Equal("nobody"))
		})
	}

	// A radosgw's DELETE does not look at the head again after its replay.
	for _, c := range selfCopyKinds {
		It("gives way with 503 to a radosgw's DELETE that logged its removal before the link of a copy "+c.name, func() {
			var copied *request
			st, holds, faults := runOrder(true, func(e lateRemoval) {
				e.small = c.small
				e.suspended()
				e.settled()
				copied = e.copies(c)
				e.past(copied, "completion", beforeCompletion)
				e.radosgwUnlink(e.radosgwInit())
				e.whole(copied)
				Expect(e.state().versions[""]).To(BeNil(), "the copy has carried the removal out")
			})
			Expect(copied.Err).To(MatchError(op.ErrSlowDown))
			Expect(faults).To(BeEmpty())
			Expect(holds).To(Equal("nobody"))
			Expect(listsNull(st)).To(BeFalse(), "the copy is listed")
		})
	}

	It("is linked over a removal that a later link in the log has dropped", func() {
		var copied *request
		st, holds, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.settled()
			copied = e.copies(selfCopyKinds[0])
			e.past(copied, "completion", beforeCompletion)
			e.radosgwUnlink(e.radosgwInit())
			e.radosgwLink(copied, e.radosgwInit())
			e.whole(copied)
		})
		Expect(copied.Err).NotTo(HaveOccurred())
		Expect(holds).To(Equal("old"), "whose bytes the copy holds")
		Expect(listsNull(st)).To(BeTrue())
	})

	// The write that stored the data is still to answer, so the DELETE counts as the
	// earlier of the two, whoever links the data.
	It("links the data of a write that replaced it and has not answered over a radosgw's removal", func() {
		var copied, w *request
		st, holds, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.settled()
			copied = e.copies(selfCopyKinds[0])
			e.past(copied, "completion", beforeCompletion)
			w = e.writes(0, "W1", op.PutParams{})
			e.past(w, "completion", beforeCompletion)
			e.radosgwUnlink(e.radosgwInit())
			e.whole(copied)
			e.whole(w)
		})
		Expect(copied.Err).NotTo(HaveOccurred())
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(holds).To(Equal("W1"))
		Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
	})

	// The transition draws a new tail tag, and the copy of what it stored takes a new
	// mtime, so only the root that both tags carry still names the data.
	for _, instance := range []string{"", meta.NullInstance} {
		It(fmt.Sprintf("leaves nothing of a copy of what a transition stored since the init of a DELETE of %q", instance), func() {
			var moved, copied, del *request
			_, holds, faults := runOrder(true, func(e lateRemoval) {
				e.suspended()
				e.settled()
				del = e.deletes(0, "D", instance)
				unlinks := cephtap.Calls("bucket_unlink_instance")
				if instance == "" {
					unlinks = beforeLink
				}
				e.until(del, "unlink", unlinks)
				moved = e.transitions(0, "T")
				e.whole(moved)
				time.Sleep(time.Second)
				copied = e.copies(selfCopyKinds[0])
				e.whole(copied)
				e.whole(del)
			})
			for _, r := range []*request{moved, copied, del} {
				Expect(r.Err).NotTo(HaveOccurred(), r.Name)
			}
			Expect(faults).To(BeEmpty())
			Expect(holds).To(Equal("nobody"))
		})
	}

	// The class links no marker over a version as new as the time and answers
	// success, so the data that stays is no copy that came meanwhile.
	It("begins no DELETE again whose x-amz-delete-if-unmodified-since keeps the version", func() {
		var del *request
		links := 0
		_, holds, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.settled()
			before := len(e.calls("bucket_link_olh"))
			del = e.deletesAs(0, "D", "", op.DeleteParams{Again: permitted, UnmodifiedSince: time.Now().Add(-time.Hour)})
			e.whole(del)
			links = len(e.calls("bucket_link_olh")) - before
		})
		Expect(del.Err).NotTo(HaveOccurred())
		Expect(links).To(Equal(1), "the DELETE's links")
		Expect(holds).To(Equal("old"))
	})

	// A radosgw's link compares no OLH entry, so it lands after the DELETE has read
	// the log.
	It("leaves nothing where a radosgw links the copy under the DELETE's replay", func() {
		var del *request
		st, holds, _ := runOrder(false, func(e lateRemoval) {
			e.suspended()
			e.settled()
			copied := e.copies(selfCopyKinds[0])
			e.past(copied, "completion", beforeCompletion)
			copied.Dies = new(0)
			tag := e.radosgwInit()
			del = e.deletes(0, "D", meta.NullInstance)
			e.until(del, "prepare", cephtap.Calls("bucket_prepare_op"))
			e.radosgwLink(copied, tag)
			e.whole(del)
		})
		Expect(del.Err).NotTo(HaveOccurred())
		Expect(holds).To(Equal("nobody"))
		Expect(listsNull(st)).To(BeFalse(), "the copy is listed")
	})

	// The removal is over but for the log, so it came after the copy.
	It("is answered 200 where a GET has carried a radosgw's removal out and not trimmed it", func() {
		var copied *request
		_, holds, faults := runOrder(true, func(e lateRemoval) {
			e.suspended()
			e.settled()
			copied = e.copies(selfCopyKinds[0])
			e.past(copied, "completion", beforeCompletion)
			e.radosgwUnlink(e.radosgwInit())
			g := e.gets(0, "G")
			e.until(g, "tail", e.tail())
			e.whole(copied)
			e.whole(g)
		})
		Expect(copied.Err).NotTo(HaveOccurred())
		Expect(faults).To(BeEmpty())
		Expect(holds).To(Equal("nobody"))
	})

	// A radosgw's copy compares nothing, so it lands on a head that a GET has
	// taken the data from. One that shares the tails keeps the tail tag, by which
	// the DELETE knows the data for what it removed.
	for _, logRead := range []bool{false, true} {
		for kind, params := range deleteKinds {
			It(fmt.Sprintf("leaves nothing where a radosgw's copy lands on the head that a GET emptied for %s DELETE, which has read the log %t", kind, logRead), func() {
				var del *request
				st, _, _ := runOrder(false, func(e lateRemoval) {
					e.small = true
					e.suspended()
					e.settled()
					copied := radosclient.NewWriteOp()
					copied.WriteFull([]byte("old."))
					for name, v := range e.state().versions[""].attrs {
						if !strings.HasPrefix(name, "user.rgw.olh.") {
							copied.SetXattr(name, v)
						}
					}
					copied.SetXattr(meta.AttrIDTag, []byte("radosgw\x00"))
					del = e.deletesAs(0, "D", meta.NullInstance, params)
					e.past(del, "unlink", cephtap.Calls("bucket_unlink_instance"))
					if logRead {
						e.past(del, "read of the log", cephtap.Calls("bucket_read_olh_log"))
					}
					e.whole(e.gets(0, "G"))
					Expect(e.state().versions[""]).To(BeNil(), "the GET has carried the removal out")
					complete := e.prepares(rgwcls.OpAdd, "radosgw")
					schedMust("a radosgw's copy", e.write(schedData, e.headOID(""), copied))
					complete(rgwcls.OpAdd)
					e.radosgwLink(&request{Actor: &cephsched.Actor{Name: "old"}}, e.radosgwInit())
					e.whole(del)
				})
				Expect(del.Err).NotTo(HaveOccurred())
				Expect(st.versions[""]).To(BeNil(), "the copy")
				Expect(listsNull(st)).To(BeFalse(), "the copy is listed")
			})
		}
	}

	// The copy names versionId=null in its source, so it can read the version
	// after the DELETE has taken it off the list too.
	for _, conditional := range []bool{false, true} {
		It(fmt.Sprintf("leaves nothing, in any order, the copy conditional %t", conditional), func() {
			report := schedules("self copy beside a DELETE", 120, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				e := lateRemoval{l.open(s, 1)}
				c := selfCopyKinds[s.Rand.IntN(len(selfCopyKinds))]
				c.conditional = conditional
				e.small = c.small
				e.keyOf([]string{"suspended", "suspended plain"}[s.Rand.IntN(2)])
				if s.Rand.IntN(3) == 0 && e.keeps {
					e.onlyNull()
				}
				instance := []string{"", meta.NullInstance}[s.Rand.IntN(2)]
				kind := []string{"a client's", "an admin's"}[s.Rand.IntN(2)]
				d := e.deletesAs(0, "D", instance, deleteKinds[kind])
				copied := e.copies(c)
				s.Rest()
				e.rest(3)
				st := e.state("v1")
				out := e.judge(st, nil)
				out.Line = fmt.Sprintf("a copy %s, %s DELETE of %q: %s", c.name, kind, instance, out.Line)
				if copied.Began < d.Ended && answered204(d) && (e.holder(st) != nil || listsNull(st)) {
					out.Faults = append(out.Faults, cephsched.Fault{Kind: "DELETE-UNDONE", What: "the DELETE was answered 204, and a copy that began before that is there"})
				}
				return out
			})
			Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		})
	}
})
