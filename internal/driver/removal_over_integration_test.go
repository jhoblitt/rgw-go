//go:build integration

package driver_test

import (
	"context"
	"errors"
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
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// enabled is the bucket as a request has it in hand that began before its
// versioning was suspended.
func (e lateRemoval) enabled() *op.BucketRecord {
	rec := *e.rec
	rec.Info.Flags &^= meta.BucketVersionsSuspended
	return &rec
}

// versionPut is a PUT of the version v2 that began before the suspension.
func (e lateRemoval) versionPut(name string) *request {
	rec := e.enabled()
	return e.joins(&request{}, name, func(ctx context.Context) error {
		data := e.body("two")
		_, err := e.gateways[0].PutObject(ctx, rec, schedKey("v2"), strings.NewReader(data), op.PutParams{Attrs: e.attrs, Size: int64(len(data)), Tag: "tag-" + name})
		return err
	})
}

// headLost takes the key's OLH head away, as a radosgw's cancel does.
func (e lateRemoval) headLost() {
	w := radosclient.NewWriteOp()
	w.Remove()
	schedMust("removing the head", e.write(schedData, e.headOID(""), w))
}

// radosgwInit is a radosgw's init of a modification on the key's OLH head, which
// is one, and radosgwUnlink its unlink of the null version under that.
func (e lateRemoval) radosgwInit() string { return e.radosgwInitAt(time.Now()) }

// radosgwInitAt is radosgwInit by a radosgw whose clock says at.
func (e lateRemoval) radosgwInitAt(at time.Time) string {
	e.inits++
	tag := fmt.Sprintf("%016xradosgwradosgw%02d", at.Unix(), e.inits)
	w := radosclient.NewWriteOp()
	w.SetXattr(meta.AttrOLHPendingPrefix+tag, encodeAt(meta.OLHPendingInfo{Time: at}, cephlink.Release()))
	schedMust("a radosgw's init", e.write(schedData, e.headOID(""), w))
	return tag
}

func (e lateRemoval) radosgwUnlink(tag string) {
	w := radosclient.NewWriteOp()
	rgwcls.UnlinkInstance(w, rgwcls.UnlinkInstanceOp{
		Key: rgwcls.ObjKey{Name: "k"}, OpTag: tag, OLHTag: string(e.state().olhAttrs[meta.AttrOLHIDTag]),
		LogOp: false, BILogFlags: rgwcls.BILogFlagVersionedOp | rgwcls.BILogNullVersion,
	}, cephlink.Release())
	schedMust("a radosgw's unlink", e.write(schedIndex, schedShard(e.rec), w))
	r := &request{Actor: &cephsched.Actor{Name: "removal"}, removes: true}
	if taken := e.Taken(); len(taken) > 0 {
		r.logged = taken[len(taken)-1].At
	}
	e.requests = append(e.requests, r)
}

// radosgwLink is a radosgw's link of the null version that w stored, under the
// modification of tag. The class makes it by whatever entry of the version there
// is, which a radosgw does not compare. The modification ends with it.
func (e lateRemoval) radosgwLink(w *request, tag string) {
	o := radosclient.NewWriteOp()
	rgwcls.LinkOLH(o, rgwcls.LinkOLHOp{
		Key: rgwcls.ObjKey{Name: "k"}, OpTag: tag, OLHTag: string(e.state().olhAttrs[meta.AttrOLHIDTag]),
		Meta:  rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain, Mtime: time.Now(), ETag: "tag-" + w.Name},
		LogOp: false, BILogFlags: rgwcls.BILogFlagVersionedOp | rgwcls.BILogNullVersion,
	}, cephlink.Release())
	schedMust("a radosgw's link", e.write(schedIndex, schedShard(e.rec), o))
	h := radosclient.NewWriteOp()
	h.RmXattr(meta.AttrOLHPendingPrefix + tag)
	schedMust("the end of a radosgw's modification", e.write(schedData, e.headOID(""), h))
}

// overRemovals each bring a write of the null version, W, answered 200, beside a
// removal of older null data that is in the key's OLH log. No DELETE begins after
// W does.
type overRemoval struct {
	name string
	// only says that the null version is the key's only one, never that the
	// order works alike.
	only []bool
	run  func(e lateRemoval, write lateWrite) *request
}

func secondState(before cephtap.Match, slow func(e lateRemoval) *request) func(e lateRemoval, write lateWrite) *request {
	return func(e lateRemoval, write lateWrite) *request {
		begin := write(e)
		e.settled()
		first := slow(e)
		e.until(first, "head op", e.headOp())
		e.whole(e.deletes(0, "N", meta.NullInstance))
		w := begin()
		e.until(w, "step", before)
		e.whole(e.gets(0, "G1"))
		e.whole(w)
		if first.Dies == nil {
			e.whole(first)
		}
		return w
	}
}

func slowMarker(e lateRemoval) *request { return e.deletes(0, "D", "") }

func slowDelete(e lateRemoval) *request { return e.deletes(0, "D", meta.NullInstance) }

func slowGet(e lateRemoval) *request {
	e.logged()
	return e.gets(0, "G0")
}

func radosgwLogged(e lateRemoval) *request {
	e.radosgwUnlink(e.radosgwInit())
	return e.gets(0, "G0")
}

var (
	beforeCompletion = cephtap.Calls("bucket_complete_op")
	beforeLink       = cephtap.Calls("bucket_link_olh")
)

func overRemovals() []overRemoval {
	both := []bool{false, true}
	onlyNull := []bool{true}
	// The second DELETE clears the OLH of a key without another version, over which
	// the write links nothing.
	older := []bool{false}
	return []overRemoval{
		{"second: a slow DELETE's, a GET before the write's completion", both, secondState(beforeCompletion, slowDelete)},
		{"second: a slow DELETE's, a GET before the write's link", older, secondState(beforeLink, slowDelete)},
		{"second: a slow plain DELETE's, a GET before the write's link", older, secondState(beforeLink, slowMarker)},
		{"second: a slow GET's, a GET before the write's completion", both, secondState(beforeCompletion, slowGet)},
		{"second: a slow GET's, a GET before the write's link", older, secondState(beforeLink, slowGet)},
		{"second: a radosgw's removal and a slow GET, a GET before the write's link", older, secondState(beforeLink, radosgwLogged)},
		{"second: a DELETE that stops before its head op", both, func(e lateRemoval, write lateWrite) *request {
			begin := write(e)
			d := slowDelete(e)
			e.until(d, "head op", e.headOp())
			d.Dies = new(0)
			w := begin()
			e.until(w, "link", beforeLink)
			e.whole(e.gets(0, "G1"))
			e.whole(w)
			return w
		}},
		{"second: a DELETE whose head op is refused", both, func(e lateRemoval, write lateWrite) *request {
			begin := write(e)
			refused := e.lane.site.On(e.headOp()).Every().MayTakeNone().Refuse(cephtap.EIO)
			d := slowDelete(e)
			e.whole(d)
			refused.Disarm()
			d.may = append(d.may, d.Err)
			if refused.Hits() == 0 {
				panic(errors.New("no head op was refused"))
			}
			w := begin()
			e.until(w, "link", beforeLink)
			e.whole(e.gets(0, "G1"))
			e.whole(w)
			return w
		}},
		{"first: a lost head, then a PUT of a version", []bool{false}, lostHead(func(e lateRemoval) { e.whole(e.versionPut("V")) })},
		{"first: a lost head, then a DELETE by id of the listed version and a PUT", []bool{false}, lostHead(func(e lateRemoval) {
			e.whole(e.joins(&request{}, "R", func(ctx context.Context) error { return e.remove(ctx, 0, "v1") }))
			e.keeps = false
			e.whole(e.versionPut("V"))
		})},
		{"first: a clear of the index that never comes, the versioned PUT's own replay", onlyNull, neverCleared(func(e lateRemoval, v *request) { e.whole(v) })},
		{"first: a clear of the index that never comes, a GET's replay", onlyNull, neverCleared(func(e lateRemoval, v *request) {
			e.whole(e.gets(0, "G"))
			e.whole(v)
		})},
		{"third: a long stall, then a PUT of a version", both, thirdState(2*time.Hour, slowDelete, func(e lateRemoval) { e.whole(e.versionPut("V")) })},
		{"third: a long stall with If-Match, then a PUT of a version", both, thirdState(2*time.Hour, matchDelete, func(e lateRemoval) { e.whole(e.versionPut("V")) })},
		{"third: a short stall, then a GET", []bool{false}, thirdState(0, slowDelete, func(e lateRemoval) { e.whole(e.gets(0, "G")) })},
		{"third: a short stall with If-Match, then a GET", []bool{false}, thirdState(0, matchDelete, func(e lateRemoval) { e.whole(e.gets(0, "G")) })},
	}
}

func matchDelete(e lateRemoval) *request {
	return e.deletesIfMatch("D", string(e.state("v1").versions[""].attrs[meta.AttrETag]))
}

// lostHead is a removal that was carried out and never trimmed, whose head is
// lost after it, and a write over the missing head, before then.
func lostHead(then func(e lateRemoval)) func(e lateRemoval, write lateWrite) *request {
	return func(e lateRemoval, write lateWrite) *request {
		begin := write(e)
		d := slowDelete(e)
		e.until(d, "trim", cephtap.Calls("bucket_trim_olh_log"))
		d.Dies = new(0)
		e.headLost()
		w := begin()
		e.whole(w)
		then(e)
		return w
	}
}

func neverCleared(then func(e lateRemoval, v *request)) func(e lateRemoval, write lateWrite) *request {
	return func(e lateRemoval, write lateWrite) *request {
		begin := write(e)
		d := slowDelete(e)
		e.until(d, "clear of the index", cephtap.Calls("bucket_clear_olh"))
		d.Dies = new(0)
		v := e.versionPut("V")
		e.past(v, "link", beforeLink)
		w := begin()
		e.until(w, "link", beforeLink)
		then(e, v)
		e.whole(w)
		return w
	}
}

func thirdState(stall time.Duration, del func(e lateRemoval) *request, then func(e lateRemoval)) func(e lateRemoval, write lateWrite) *request {
	return func(e lateRemoval, write lateWrite) *request {
		begin := write(e)
		d := del(e)
		unlink := cephtap.Calls("bucket_unlink_instance")
		e.until(d, "unlink", unlink)
		if stall > 0 {
			time.Sleep(stall)
			e.whole(e.gets(0, "G0"))
		}
		e.whole(e.deletes(0, "Y", meta.NullInstance))
		w := begin()
		e.whole(w)
		e.past(d, "unlink", unlink)
		d.Dies = new(0)
		then(e)
		return w
	}
}

// owedRemovals each leave a removal of the null version in the key's OLH log that
// nobody has carried out, which looks in part like one that is over. The next
// requests carry it out.
var owedRemovals = map[string]func(e lateRemoval){
	"whose pending attr has expired": func(e lateRemoval) {
		e.logged()
		time.Sleep(2 * time.Hour)
	},
	// The head has neither an olh.ver nor a pending attr then.
	"over a head that no replay has written": func(e lateRemoval) {
		e.rec.Info.Flags |= meta.BucketVersioned | meta.BucketVersionsSuspended
		d := e.deletes(0, "D", meta.NullInstance)
		e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
		d.Dies = new(0)
		time.Sleep(2 * time.Hour)
	},
	"of a radosgw's whose pending attr is gone": func(e lateRemoval) {
		tag := e.radosgwInit()
		e.radosgwUnlink(tag)
		w := radosclient.NewWriteOp()
		w.RmXattr(meta.AttrOLHPendingPrefix + tag)
		schedMust("taking a radosgw's pending attr", e.write(schedData, e.headOID(""), w))
	},
	// Each keeps one of the names that the op tag has for the data.
	"of data whose tags were written since": func(e lateRemoval) {
		e.logsUnder(e.tagsKey(0, "T").request)
	},
	"of data that a transition has moved since": func(e lateRemoval) {
		e.logsUnder(e.transitions(0, "T"))
	},
	// Its entry was never linked, and says when it was written. The head's own time
	// is that of a radosgw's last removal of an expired pending attr.
	"of a radosgw's, of data that no link has listed, on a head touched since": func(e lateRemoval) {
		e.whole(e.deletes(0, "X", meta.NullInstance))
		e.requests = nil
		w := e.writes(0, "old2", op.PutParams{})
		e.until(w, "link", beforeLink)
		w.Dies = new(0)
		time.Sleep(2 * time.Second)
		e.radosgwUnlink(e.radosgwInit())
		time.Sleep(2 * time.Second)
		o := radosclient.NewWriteOp()
		o.RmXattr(meta.AttrOLHPendingPrefix + "expired")
		o.SetMtime(time.Now())
		schedMust("touching the head", e.write(schedData, e.headOID(""), o))
	},
	// Its entry was never linked.
	"of data that no link has listed": func(e lateRemoval) {
		e.whole(e.deletes(0, "X", meta.NullInstance))
		e.requests = nil
		w := e.writes(0, "old2", op.PutParams{})
		e.until(w, "link", beforeLink)
		w.Dies = new(0)
		time.Sleep(2 * time.Second)
		e.logged()
	},
}

// logsUnder has a DELETE of the null version log its removal and stop, between
// w's read of the head and its write of it.
func (e lateRemoval) logsUnder(w *request) {
	e.until(w, "write of the head", e.onHead(cephtap.Writes))
	d := e.deletes(0, "D", meta.NullInstance)
	e.past(d, "unlink", cephtap.Calls("bucket_unlink_instance"))
	d.Dies = new(0)
	e.whole(w)
	if !errors.Is(w.Err, op.ErrNoSuchKey) { // which a transition that gave way answers
		schedMust("the write under the DELETE", w.Err)
	}
}

func listsNull(st *keyState) bool {
	return slices.ContainsFunc(st.listed, func(en rgwcls.DirEntry) bool {
		return en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker == 0
	})
}

// runOrder gives the state that order leaves once the key has come to rest, and
// whose data the null version has. Where judged is set, faults are the kinds of
// what is wrong with that.
func runOrder(judged bool, order func(e lateRemoval)) (st *keyState, holds string, faults []string) {
	GinkgoHelper()
	report := runSchedules("held order", 0, 1, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
		e := lateRemoval{l.open(s, 1)}
		order(e)
		s.Rest()
		e.settled()
		e.rest(3)
		st = e.state("v1", "v2")
		holds = e.holder(st).name()
		if !judged {
			return cephsched.Outcome{Line: holds + " holds the null version"}
		}
		return e.judge(st, nil)
	})
	AddReportEntry("schedule", report.Last.String(), ReportEntryVisibilityFailureOrVerbose)
	Expect(report.Err()).NotTo(HaveOccurred())
	if len(report.Found) > 0 {
		for _, f := range report.Found[0].Faults {
			faults = append(faults, f.Kind)
		}
	}
	return st, holds, faults
}

var _ = Describe("a removal of the null version that is in the key's OLH log", cephtest.CheckCluster, func() {
	ran := func(plain, only, judged bool, order func(e lateRemoval)) (*keyState, string, []string) {
		GinkgoHelper()
		return runOrder(judged, func(e lateRemoval) {
			switch {
			case plain:
				e.old()
			case only:
				e.suspended()
				e.onlyNull()
			default:
				e.suspended()
			}
			order(e)
		})
	}

	for _, o := range overRemovals() {
		for _, only := range o.only {
			for i, w := range lateWrites {
				if i > 0 && !strings.HasPrefix(o.name, "second") || only && w.name == lateWrites[2].name && !strings.Contains(o.name, "completion") {
					continue // a completion clears the name's OLH before it writes, and links nothing
				}
				It(fmt.Sprintf("keeps %s, served and listed, %s (the only version: %t)", w.name, o.name, only), func() {
					var r *request
					st, holds, faults := ran(false, only, true, func(e lateRemoval) { r = o.run(e, w.write) })
					Expect(r.Err).NotTo(HaveOccurred())
					Expect(holds).To(Equal(r.Name), "who has the null version")
					if strings.HasPrefix(o.name, "first: a lost head") {
						// What was written over the missing head was never linked.
						Expect(faults).To(HaveEach(storedNotListed))
						return
					}
					Expect(faults).To(BeEmpty())
					Expect(listsNull(st)).To(BeTrue(), "the null version is listed")
				})
			}
		}
	}

	// The marker was listed over the write as soon as it landed.
	It("leaves the marker of a plain DELETE that stalled before a write, and stopped after its link", func() {
		st, holds, faults := ran(false, false, true, func(e lateRemoval) {
			begin := latePut(e)
			d := slowMarker(e)
			e.until(d, "link", beforeLink)
			e.whole(begin())
			e.past(d, "link", beforeLink)
			d.Dies = new(0)
			e.whole(e.gets(0, "G"))
		})
		Expect(faults).To(BeEmpty())
		Expect(holds).To(Equal("nobody"))
		Expect(slices.ContainsFunc(st.listed, func(en rgwcls.DirEntry) bool {
			return en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker != 0 && en.Flags&rgwcls.FlagCurrent != 0
		})).To(BeTrue(), "the marker is current")
	})

	// Only the op tag is left to say when the removal began, to the second.
	It("keeps a PutObject of the second in which a radosgw's removal began whose pending attr is gone", func() {
		var w *request
		_, holds, faults := ran(false, false, true, func(e lateRemoval) {
			e.whole(e.deletes(0, "X", meta.NullInstance)) // W's entry is then one that no link has listed
			tag := e.radosgwInit()
			o := radosclient.NewWriteOp()
			o.RmXattr(meta.AttrOLHPendingPrefix + tag)
			schedMust("the end of a pending attr", e.write(schedData, e.headOID(""), o))
			w = e.writes(0, "W", op.PutParams{})
			e.past(w, "completion", beforeCompletion)
			e.radosgwUnlink(tag)
			e.whole(e.gets(0, "G"))
			e.whole(w)
		})
		Expect(w.Err).NotTo(HaveOccurred())
		Expect(faults).To(BeEmpty())
		Expect(holds).To(Equal("W"))
	})

	// The class takes W's list entry with a removal logged for older data, so the
	// replay that keeps W lists it again.
	lists := func(stops bool) (listed, unlisted bool, current string) {
		st, _, _ := ran(false, false, false, func(e lateRemoval) {
			d := slowDelete(e)
			unlink := cephtap.Calls("bucket_unlink_instance")
			e.until(d, "unlink", unlink)
			e.whole(e.deletes(0, "Y", meta.NullInstance))
			e.whole(e.writes(0, "W", op.PutParams{}))
			e.past(d, "unlink", unlink)
			d.Dies = new(0)
			g := e.gets(0, "G")
			if stops {
				e.past(g, "trim", cephtap.Calls("bucket_trim_olh_log"))
				g.Dies = new(0)
			} else {
				e.whole(g)
			}
			unlisted = !listsNull(e.state())
			r := e.joins(&request{}, "R", func(ctx context.Context) error {
				st, err := existing(e.gateways[0].StatObject(ctx, e.rec, schedKey("")))
				if err == nil {
					current = st.Key.Instance
				}
				return err
			})
			e.whole(r)
			schedMust("reading the key", r.Err)
		})
		return listsNull(st), unlisted, current
	}
	It("lists the write that it keeps again itself, with the write current", func() {
		listed, unlisted, current := lists(false)
		Expect(unlisted).To(BeFalse(), "before a lifecycle pass")
		Expect(current).To(BeEmpty())
		Expect(listed).To(BeTrue())
	})
	// docs/differences.md says what is left until then.
	It("leaves the write that it keeps to a lifecycle pass where the replay stops after the trim", func() {
		listed, unlisted, current := lists(true)
		Expect(unlisted).To(BeTrue(), "before a lifecycle pass")
		Expect(current).To(Equal("v1"))
		Expect(listed).To(BeTrue(), "after it")
	})

	for name, order := range owedRemovals {
		It("carries out one "+name, func() {
			_, holds, _ := ran(name == "over a head that no replay has written", false, false, func(e lateRemoval) {
				order(e)
				e.whole(e.gets(0, "G")) // takes an expired pending attr off the head
				e.whole(e.versionPut("V"))
			})
			Expect(holds).To(Equal("nobody"), "who has the null version")
		})
	}
})
