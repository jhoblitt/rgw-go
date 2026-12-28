//go:build integration

package driver_test

import (
	"context"
	"fmt"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// putsAgain is a PUT of the bytes of "old", the data the schedule finds.
func (e lateRemoval) putsAgain(gateway int, name string, p op.PutParams) *request {
	r := &request{stores: e.body("old"), may: []error{op.ErrSlowDown, op.ErrPreconditionFailed}}
	return e.joins(r, name, func(ctx context.Context) error {
		p.Tag = "tag-" + name
		return e.put(ctx, gateway, "", r.stores, p)
	})
}

// deleteKinds are the DELETEs of a schedule: a client's, which holds its removal to
// the write tag that it read, and one that has decided the lock, as an admin's and
// lifecycle's do, whose removal only the data tells from a later write.
var deleteKinds = map[string]op.DeleteParams{
	"a client's": {Again: permitted},
	"an admin's": {Unjudged: true, LockDecided: true},
}

// afterDeletes each have a PUT of the bytes that the DELETE d removes begin once
// another request has found d's effect, with d still under way. unlinks takes
// the op that logs d's removal.
var afterDeletes = map[string]func(e lateRemoval, d *request, unlinks cephtap.Match) *request{
	"a GET has carried the removal out": func(e lateRemoval, d *request, unlinks cephtap.Match) *request {
		e.past(d, "unlink", unlinks)
		e.whole(e.gets(1, "G"))
		return e.putsAgain(1, "P", op.PutParams{})
	},
	"another DELETE has answered": func(e lateRemoval, d *request, unlinks cephtap.Match) *request {
		e.past(d, "unlink", unlinks)
		instance := meta.NullInstance
		if d.marks {
			instance = ""
		}
		e.whole(e.deletes(1, "D2", instance))
		return e.putsAgain(1, "P", op.PutParams{})
	},
	"its own condition finds the object gone": func(e lateRemoval, d *request, unlinks cephtap.Match) *request {
		e.past(d, "unlink", unlinks)
		return e.putsAgain(1, "P", op.PutParams{IfNoneMatch: "*"})
	},
	"its own condition finds the object gone, and the DELETE has read the log": func(e lateRemoval, d *request, _ cephtap.Match) *request {
		e.past(d, "read of the log", cephtap.Calls("bucket_read_olh_log"))
		return e.putsAgain(1, "P", op.PutParams{IfNoneMatch: "*"})
	},
}

var _ = Describe("a PUT of the bytes that a DELETE under way has removed", cephtest.CheckCluster, func() {
	for name, order := range afterDeletes {
		for _, key := range []string{"suspended", "suspended, no other version", "suspended plain"} {
			for _, small := range []bool{false, true} {
				for _, marker := range []bool{false, true} {
					if key == "suspended" && !marker && name[:3] == "its" {
						continue // v1 is current, so the condition fails
					}
					for kind, params := range deleteKinds {
						It(fmt.Sprintf("stays: %s, the key %s, small %t, %s DELETE, a plain one %t", name, key, small, kind, marker), func() {
							var d, p *request
							st, _, _ := runOrder(false, func(e lateRemoval) {
								e.small = small
								e.gateways = append(e.gateways, e.gateways[0])
								switch key {
								case "suspended, no other version":
									e.suspended()
									e.onlyNull()
								default:
									e.keyOf(key)
								}
								e.settled()
								instance, unlinks := meta.NullInstance, cephtap.Calls("bucket_unlink_instance")
								if marker {
									instance, unlinks = "", beforeLink
								}
								d = e.deletesAs(0, "D", instance, params)
								p = order(e, d, unlinks)
								e.whole(p)
								e.whole(d)
							})
							Expect(p.Err).NotTo(HaveOccurred())
							Expect(answered204(d)).To(BeTrue(), "%v", d.Err)
							Expect(st.versions[""]).NotTo(BeNil(), "the data")
							Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
							Expect(currentOf(st).Key.Instance).To(BeEmpty(), "the null version is current")
						})
					}
				}
			}
		}
	}

	// A GET takes the data and stops before it records that. A read of
	// versionId=null finds the object gone from then on, before the PUT has a link.
	for kind, params := range deleteKinds {
		It("stays where the removal was carried out and not recorded, "+kind+" DELETE", func() {
			var d, p *request
			st, _, _ := runOrder(false, func(e lateRemoval) {
				e.suspended()
				e.settled()
				d = e.deletesAs(0, "D", meta.NullInstance, params)
				e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
				g := e.gets(0, "G")
				e.until(g, "head op", e.headOp())
				g.Dies = new(0)
				p = e.putsAgain(0, "P", op.PutParams{})
				e.past(p, "completion", beforeCompletion)
				e.whole(d)
				e.whole(p)
			})
			Expect(p.Err).NotTo(HaveOccurred())
			Expect(answered204(d)).To(BeTrue(), "%v", d.Err)
			Expect(st.versions[""]).NotTo(BeNil(), "the data")
			Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
		})
	}

	// The DELETE's first round takes the version off the list, and the rewrite that
	// refuses its removal has it begin again. The PUT refuses the second round, before
	// that takes anything. A tag write has the first round list the version again,
	// which reads the bucket's record too.
	for _, only := range []bool{false, true} {
		for _, tagged := range []bool{false, true} {
			It(fmt.Sprintf("stays where it refuses the second round of a DELETE, a rewrite the first: by a tag write %t, the only version %t", tagged, only), func() {
				var d, p *request
				st, _, _ := runOrder(false, func(e lateRemoval) {
					e.suspended()
					if only {
						e.onlyNull()
					}
					e.settled()
					var r *request
					if tagged {
						r = e.tagsKey(0, "T").request
					} else {
						r = e.copies(selfCopyKinds[0])
					}
					onHead := e.on(schedData, e.headOID(""))
					e.until(r, "head", cephtap.Writes, onHead)
					d = e.deletes(0, "D", "")
					e.past(d, "init", cephtap.Writes, onHead)
					e.past(d, "link", beforeLink)
					e.past(r, "head", cephtap.Writes, onHead)
					g := e.gets(0, "G")
					e.past(d, "trim", cephtap.Calls("bucket_trim_olh_log"))
					e.whole(g)
					e.whole(r)
					if tagged {
						e.past(d, "link of the version again", beforeLink)
					}
					e.past(d, "record of the bucket", cephtap.Object(".bucket.meta.plain:b"))
					p = e.putsAgain(0, "P", op.PutParams{})
					e.whole(p)
					e.whole(d)
				})
				Expect(p.Err).NotTo(HaveOccurred())
				Expect(answered204(d)).To(BeTrue(), "%v", d.Err)
				Expect(st.versions[""]).NotTo(BeNil(), "the data")
				Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
				Expect(currentOf(st).Key.Instance).To(BeEmpty(), "the null version is current")
			})
		}
	}

	// A PUT with If-None-Match: * that is answered 200 found the object gone, and
	// nothing but the DELETE removes it here.
	for _, copies := range []bool{false, true} {
		It(fmt.Sprintf("stays, in any order, a copy onto itself beside them %t", copies), func() {
			report := schedules("the same bytes beside a DELETE", 200, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				e := lateRemoval{l.open(s, 2)}
				key := []string{"suspended", "suspended plain", "only"}[s.Rand.IntN(3)]
				instance := []string{"", meta.NullInstance}[s.Rand.IntN(2)]
				e.small = s.Rand.IntN(2) == 0
				switch key {
				case "only":
					e.suspended()
					e.onlyNull()
				default:
					e.keyOf(key)
				}
				if key == "suspended" {
					instance = ""
				}
				e.settled()
				kind := []string{"a client's", "an admin's"}[s.Rand.IntN(2)]
				d := e.deletesAs(0, "D", instance, deleteKinds[kind])
				if copies {
					e.copies(selfCopyKinds[s.Rand.IntN(len(selfCopyKinds))])
				}
				p := e.putsAgain(1, "P", op.PutParams{IfNoneMatch: "*"})
				for i := range s.Rand.IntN(3) {
					e.gets(1, fmt.Sprint("G", i))
				}
				s.Rest()
				e.rest(3)
				st := e.state("v1")
				out := cephsched.Outcome{Line: fmt.Sprintf("the key %s, %s DELETE of %q: %s", key, kind, instance, e.answers())}
				if answered204(d) && p.Err == nil && (st.versions[""] == nil || !listsNull(st)) {
					out.Faults = append(out.Faults, cephsched.Fault{Kind: "PUT-LOST", What: "the PUT was answered 200 after the DELETE took effect, and is gone"})
				}
				return out
			})
			Expect(report.Kinds()).To(BeEmpty(), "%v", report)
		})
	}
})
