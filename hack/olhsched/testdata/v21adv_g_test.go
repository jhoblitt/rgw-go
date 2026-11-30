package driver_test

// V21 adversarial harness, part I, written for re-run 3 against 15bd232: the
// relist's bound, the request's cancellation and deadline, the relist that
// outlives its request, and the null relist's second read of the listing.
// Copied beside the driver's specs by hack/olhsched/run.sh, which its README
// documents.

import (
	"context"
	"fmt"
	"maps"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// advOlderNull is k with the null version written first and v1..vn after it,
// vn current, on a bucket then suspended.
func advOlderNull(ctx context.Context, n int) *advEnv {
	GinkgoHelper()
	e := newAdvEnv(ctx, denc.Squid)
	e.write(ctx, "")
	e.known = slices.DeleteFunc(e.known, func(x string) bool { return x == "" })
	for i := range n {
		e.put(ctx, fmt.Sprintf("v%d", i+1))
	}
	e.rec.Info.Flags |= meta.BucketVersionsSuspended
	return e
}

// spawnCancellable spawns fn on a context the returned func cancels, as a
// client's disconnect cancels its request's.
func (e *advEnv) spawnCancellable(name string, fn func(ctx context.Context) error) (*advActor, func()) {
	var mu sync.Mutex
	var cancel context.CancelFunc
	ended := false
	a := e.sc.spawn(name, func(ctx context.Context) error {
		c, cf := context.WithCancel(ctx)
		mu.Lock()
		cancel = cf
		if ended {
			cf()
		}
		mu.Unlock()
		return fn(c)
	})
	return a, func() {
		mu.Lock()
		defer mu.Unlock()
		ended = true
		if cancel != nil {
			cancel()
		}
	}
}

// refused is version inst's state for a delete that was refused: "listed"
// when it is stored and listed, or what it is instead.
func (e *advEnv) refused(inst string) string {
	s := e.state("v2")
	if inst == "" {
		s = e.classifyNull()
	}
	if s == "KEPT" {
		return "listed"
	}
	return s
}

func advCounts(counts map[string]int) string {
	var cs []string
	for _, k := range slices.Sorted(maps.Keys(counts)) {
		cs = append(cs, fmt.Sprintf("%s=%d", k, counts[k]))
	}
	return strings.Join(cs, " ")
}

var _ = Describe("V21ADV I: the relist's bound, the request's end, and the relist that outlives it", func() {
	unlinkOp := gCalls("bucket_unlink_instance")
	linkOp := gCalls("bucket_link_olh")
	trimOp := gCalls("bucket_trim_olh_log")

	It("I1: a writer's link ahead of every link of the relist, up to and past its bound", func(ctx SpecContext) {
		for _, n := range []int{99, 100, 101, 102, 105, 300} {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
			e.sc.finish(aw)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue())
			links, lost := 0, 0
			for e.sc.until(d1, linkOp) {
				links++
				if lost < n {
					lost++
					e.put(ctx, fmt.Sprintf("w%d", lost))
				}
				e.sc.step(d1)
			}
			before := e.refused("v2")
			get := e.rest(ctx)
			advOut("I", fmt.Sprintf("I1/named/foreign-links-offered=%d\tD1=%s\trelist-links-sent=%d,lost=%d\tv2:%s\tafter-a-read:v2:%s\t%s\t%s",
				n, advAck(d1.err), links, lost, before, e.refused("v2"), e.invariants(), get))
		}
		for _, n := range []int{99, 100, 101, 300} {
			e := nullCurrent(ctx, denc.Squid)
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "the null delete marker links")
			e.sc.finish(aw)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue())
			links, lost := 0, 0
			for e.sc.until(d1, linkOp) {
				links++
				if lost < n {
					lost++
					e.put(ctx, fmt.Sprintf("w%d", lost))
				}
				e.sc.step(d1)
			}
			before := e.refused("")
			get := e.rest(ctx)
			advOut("I", fmt.Sprintf("I1/null/foreign-links-offered=%d\tD1=%s\trelist-links-sent=%d,lost=%d\tnull:%s\tafter-a-read:null:%s\t%s",
				n, advAck(d1.err), links, lost, before, e.refused(""), get))
		}
	})

	// The client ends its request with the refused delete parked before each
	// of its ops from the unlink's return on. Whatever the op, the refused
	// version must come to rest listed.
	It("I2: the request cancelled at each op of a refused delete, alone and with writers' links ahead of the relist's", func(ctx SpecContext) {
		for _, kind := range []string{"v2-current", "v2-noncurrent", "null"} {
			for _, foreign := range []int{0, 2, 7} {
				counts := map[string]int{}
				var faulty []string
				n := 0
				for i := 0; ; i++ {
					var e *advEnv
					inst, first := "v2", unlinkOp
					if kind == "null" {
						e, inst, first = nullCurrent(ctx, denc.Squid), "", linkOp
					} else {
						e = newAdvEnv(ctx, denc.Squid)
						e.put(ctx, "v1")
						e.put(ctx, "v2")
						if kind == "v2-noncurrent" {
							e.put(ctx, "v3")
						}
					}
					d1, cancel := e.spawnCancellable("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, inst, 0, false) })
					aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, inst, false) })
					Expect(e.sc.past(d1, first)).To(BeTrue())
					e.sc.finish(aw)
					Expect(aw.err).NotTo(HaveOccurred())
					for k := 0; k < i && !d1.done; k++ {
						e.sc.step(d1)
					}
					if d1.done {
						break
					}
					n++
					at := d1.gate.String()
					cancel()
					lost := 0
					for !d1.done {
						if lost < foreign && linkOp(d1.gate) {
							lost++
							e.put(ctx, fmt.Sprintf("w%d", lost))
						}
						e.sc.step(d1)
					}
					before, log := e.refused(inst), e.logString()
					get := e.rest(ctx)
					after := e.refused(inst)
					outcome := "listed"
					switch {
					case before != "listed":
						outcome = "at-its-end:" + before
					case after != "listed":
						outcome = "after-a-read:" + after
					}
					counts[outcome]++
					if outcome != "listed" {
						faulty = append(faulty, fmt.Sprint(i))
					}
					advOut("I2", strings.Join([]string{
						kind, fmt.Sprintf("foreign=%d", foreign), fmt.Sprintf("step=%d", i), "cancelled-before=" + at, "D1=" + advAck(d1.err),
						fmt.Sprintf("lost=%d", lost), "at-its-end:" + before, "log=" + log, "after-a-read:" + after, get, outcome,
					}, "\t"))
				}
				advOut("I", fmt.Sprintf("I2/%s/foreign=%d\ttree=%s\tpositions=%d\t%s\tfaulty=%s", kind, foreign, advTree(), n, advCounts(counts), strings.Join(faulty, ",")))
			}
		}
	})

	It("I2a: the request cancelled before each op up to the delete's first index write", func(ctx SpecContext) {
		for _, kind := range []string{"v2-current", "null"} {
			counts := map[string]int{}
			n := 0
			for i := 0; ; i++ {
				var e *advEnv
				inst, first := "v2", unlinkOp
				if kind == "null" {
					e, inst, first = nullCurrent(ctx, denc.Squid), "", linkOp
				} else {
					e = newAdvEnv(ctx, denc.Squid)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
				}
				d1, cancel := e.spawnCancellable("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, inst, 0, false) })
				e.sc.step(d1)
				past := false
				for k := 0; k < i && !d1.done; k++ {
					if first(d1.gate) {
						past = true
						break
					}
					e.sc.step(d1)
				}
				if past || d1.done {
					break
				}
				n++
				cancel()
				e.sc.finish(d1)
				before := e.refused(inst)
				e.rest(ctx)
				counts[fmt.Sprintf("D1-error=%t,at-its-end:%s,after-a-read:%s", d1.err != nil, before, e.refused(inst))]++
			}
			advOut("I", fmt.Sprintf("I2a/%s\ttree=%s\tpositions=%d\t%s", kind, advTree(), n, advCounts(counts)))
		}
	})

	// refusedRemoval keeps the deadline of the context it is given, and
	// lifecycle hands it its pass's stop time the same way. The harness has
	// no way to set that value, so this sets the deadline.
	It("I3: the relist under a deadline that has passed, as a lifecycle pass past its stop time", func(ctx SpecContext) {
		for _, c := range []struct {
			name    string
			passed  bool
			foreign int
		}{
			{"deadline-passed,no-contention", true, 0},
			{"deadline-passed,1-foreign-link", true, 1},
			{"deadline-ahead,7-foreign-links", false, 7},
		} {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			var deadline time.Time
			d1 := e.sc.spawn("D1", func(ctx context.Context) error {
				deadline = time.Now().Add(time.Hour)
				if c.passed {
					deadline = time.Now().Add(500 * time.Millisecond)
				}
				dctx, cancel := context.WithDeadline(ctx, deadline)
				defer cancel()
				return e.guardedDelete(dctx, "v2", 0, false)
			})
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
			e.sc.finish(aw)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue())
			if c.passed {
				time.Sleep(time.Until(deadline) + 50*time.Millisecond)
			}
			links, lost := 0, 0
			for e.sc.until(d1, linkOp) {
				links++
				if lost < c.foreign {
					lost++
					e.put(ctx, fmt.Sprintf("w%d", lost))
				}
				e.sc.step(d1)
			}
			before := e.refused("v2")
			get := e.rest(ctx)
			advOut("I", fmt.Sprintf("I3/%s\tD1=%s\trelist-links-sent=%d,lost=%d\tv2:%s\tafter-a-read:v2:%s\t%s", c.name, advAck(d1.err), links, lost, before, e.refused("v2"), get))
		}
	})

	// H8 runs the marker's delete whole at each op of the relist. This also
	// stops it at each of its own ops.
	It("I4: a delete of the marker a null marker demoted, stopped at each of its ops, at each op of the relist", func(ctx SpecContext) {
		counts := map[string]int{}
		var undone []string
		n := 0
		for i := 0; ; i++ {
			ended := false
			for j := 0; ; j++ {
				e := newAdvEnv(ctx, denc.Squid)
				e.write(ctx, "")
				e.known = slices.DeleteFunc(e.known, func(x string) bool { return x == "" })
				e.put(ctx, "v1")
				Expect(e.del(ctx, "", op.DeleteParams{})).To(Succeed(), "a delete marker while versioning is enabled")
				e.settle()
				dm := ""
				for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
					if en.Key.Instance != "" && en.Flags&rgwcls.FlagDeleteMarker != 0 {
						dm = en.Key.Instance
					}
				}
				Expect(dm).NotTo(BeEmpty(), "the named delete marker")
				e.rec.Info.Flags |= meta.BucketVersionsSuspended
				d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
				aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
				Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
				e.sc.finish(aw)
				Expect(aw.err).NotTo(HaveOccurred())
				Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
				for k := 0; k < i && !d1.done; k++ {
					e.sc.step(d1)
				}
				if d1.done {
					ended = true
					break
				}
				d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, dm, op.DeleteParams{}) })
				for k := 0; k < j && !d2.done; k++ {
					e.sc.step(d2)
				}
				whole := d2.done
				n++
				e.sc.finish(d1, d2)
				get := e.rest(ctx)
				back := false
				for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
					if en.Key.Instance == dm && en.Flags&rgwcls.FlagDeleteMarker != 0 {
						back = true
					}
				}
				outcome := "marker-gone," + get + ",null:" + e.refused("")
				switch {
				case d2.err == nil && back:
					outcome = "ACKNOWLEDGED-MARKER-DELETE-UNDONE"
					undone = append(undone, fmt.Sprintf("%d/%d", i, j))
				case d2.err != nil:
					outcome = "marker-delete-refused(" + advAck(d2.err) + ")"
				}
				counts[outcome]++
				if whole {
					break
				}
			}
			if ended {
				break
			}
		}
		advOut("I", fmt.Sprintf("I4\ttree=%s\tpositions=%d\t%s\tundone-at=%s", advTree(), n, advCounts(counts), strings.Join(undone, ",")))
	})

	// The null marker sits over v2, v1 and the older null data. A delete of
	// v2 during the refused null-marker delete's relist must leave v1
	// current, not the null data.
	It("I5: a delete of the newest of two versions a null marker demoted, stopped at each of its ops, at each op of the relist", func(ctx SpecContext) {
		counts := map[string]int{}
		var faulty []string
		n := 0
		for i := 0; ; i++ {
			ended := false
			for j := 0; ; j++ {
				e := advOlderNull(ctx, 2)
				d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
				aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
				Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
				e.sc.finish(aw)
				Expect(aw.err).NotTo(HaveOccurred())
				Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
				for k := 0; k < i && !d1.done; k++ {
					e.sc.step(d1)
				}
				if d1.done {
					ended = true
					break
				}
				d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
				for k := 0; k < j && !d2.done; k++ {
					e.sc.step(d2)
				}
				whole := d2.done
				n++
				e.sc.finish(d1, d2)
				get := e.rest(ctx)
				v2, v1, null := e.classify("v2"), e.classify("v1"), e.refused("")
				outcome := "v1-current"
				switch {
				case d2.err != nil:
					outcome = "D2=" + advAck(d2.err)
				case v2 != "GONE":
					outcome = "v2:" + v2
				case v1 != "KEPT":
					outcome = "v1:" + v1
				case null != "listed":
					outcome = "null:" + null
				case get != "GET=v1":
					outcome = get
				}
				counts[outcome]++
				if outcome != "v1-current" {
					faulty = append(faulty, fmt.Sprintf("%d/%d", i, j))
				}
				if whole {
					break
				}
			}
			if ended {
				break
			}
		}
		advOut("I", fmt.Sprintf("I5\ttree=%s\tpositions=%d\t%s\tfaulty=%s", advTree(), n, advCounts(counts), strings.Join(faulty, ",")))
	})

	// The same, with the delete of v2 a DeleteObjects entry that answers
	// before any replay: its removal is still pending when the relist reads
	// the OLH entry.
	It("I5s: a delete of the newest of two demoted versions that leaves its replay to a later one, at each op of the relist", func(ctx SpecContext) {
		counts := map[string]int{}
		var faulty []string
		n := 0
		for i := 0; ; i++ {
			e := advOlderNull(ctx, 2)
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
			Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
			e.sc.finish(aw)
			Expect(aw.err).NotTo(HaveOccurred())
			Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
			for k := 0; k < i && !d1.done; k++ {
				e.sc.step(d1)
			}
			if d1.done {
				break
			}
			n++
			d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true}) })
			e.sc.finish(d2, d1)
			get := e.rest(ctx)
			v2, v1, null := e.classify("v2"), e.classify("v1"), e.refused("")
			outcome := "v1-current"
			switch {
			case d2.err != nil:
				outcome = "D2=" + advAck(d2.err)
			case v2 != "GONE":
				outcome = "v2:" + v2
			case v1 != "KEPT":
				outcome = "v1:" + v1
			case null != "listed":
				outcome = "null:" + null
			case get != "GET=v1":
				outcome = get
			}
			counts[outcome]++
			if outcome != "v1-current" {
				faulty = append(faulty, fmt.Sprint(i))
			}
		}
		advOut("I", fmt.Sprintf("I5s\ttree=%s\tpositions=%d\t%s\tfaulty=%s", advTree(), n, advCounts(counts), strings.Join(faulty, ",")))
	})

	// N5's own interleaving, which neither sweep above reaches: the delete
	// of v2 has inited, so the relist's round waits its pending attr out and
	// no longer lets pending attrs refuse; its unlink then lands in the one
	// read between the round's listing and its OLH entry, and it answers
	// with its removal pending.
	It("I5n: the unlink of the newest of two demoted versions landing between the relist's listing and its OLH entry", func(ctx SpecContext) {
		listOp := gCalls("bucket_list")
		e := advOlderNull(ctx, 2)
		d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "", 0, false) })
		aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "", false) })
		Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "D1's null delete marker links")
		e.sc.finish(aw)
		Expect(aw.err).NotTo(HaveOccurred())
		Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
		d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true}) })
		Expect(e.sc.until(d2, unlinkOp)).To(BeTrue(), "D2 parked before its unlink, its pending attr on the head")
		Expect(e.sc.past(d1, listOp)).To(BeTrue(), "the relist has read the listing")
		at := d1.gate.String()
		e.sc.step(d2)
		e.sc.finish(d1, d2)
		get := e.rest(ctx)
		advOut("I", fmt.Sprintf("I5n\ttree=%s\tD1=%s,D2=%s\trelist-parked-before=%s\tv2:%s\tv1:%s\tnull:%s\t%s",
			advTree(), advAck(d1.err), advAck(d2.err), at, e.classify("v2"), e.classify("v1"), e.refused(""), get))
	})

	// A client whose delete hangs in a relist gives up and sends it again:
	// the first request's relist is still running, detached from it.
	It("I6: the delete sent again after its client gave up, stopped at each of its ops, at each op of the first", func(ctx SpecContext) {
		for _, third := range []bool{false, true} {
			counts := map[string]int{}
			var faulty []string
			n := 0
			for i := 0; ; i++ {
				ended := false
				for j := 0; ; j++ {
					e := newAdvEnv(ctx, denc.Squid)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					if third {
						e.put(ctx, "v3")
					}
					d1, cancel := e.spawnCancellable("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
					aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
					Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
					e.sc.finish(aw)
					for k := 0; k < i && !d1.done; k++ {
						e.sc.step(d1)
					}
					if d1.done {
						ended = true
						break
					}
					cancel()
					d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, false) })
					for k := 0; k < j && !d2.done; k++ {
						e.sc.step(d2)
					}
					whole := d2.done
					n++
					e.sc.finish(d1, d2)
					e.rest(ctx)
					class, inv := e.state("v2"), e.invariants()
					outcome := "ok,D2=" + advAck(d2.err)
					switch {
					case d2.err == nil && class != "GONE":
						outcome = "D2=OK,v2:" + class
					case d2.err != nil && class != "KEPT":
						outcome = "D2=" + advAck(d2.err) + ",v2:" + class
					case inv != "-":
						outcome = inv
					}
					counts[outcome]++
					if !strings.HasPrefix(outcome, "ok,") {
						faulty = append(faulty, fmt.Sprintf("%d/%d", i, j))
					}
					if whole {
						break
					}
				}
				if ended {
					break
				}
			}
			advOut("I", fmt.Sprintf("I6/v2-%s\ttree=%s\tpositions=%d\t%s\tfaulty=%s", map[bool]string{false: "current", true: "noncurrent"}[third],
				advTree(), n, advCounts(counts), strings.Join(faulty, ",")))
		}
	})

	// The same client writes the key after giving up on its delete. The
	// write is acknowledged, so it must end current, with the refused
	// version listed below it.
	It("I7: a write of the key after the delete's client gave up, stopped at each of its ops, at each op of the delete", func(ctx SpecContext) {
		for _, third := range []bool{false, true} {
			counts := map[string]int{}
			var faulty []string
			n := 0
			for i := 0; ; i++ {
				ended := false
				for j := 0; ; j++ {
					e := newAdvEnv(ctx, denc.Squid)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					if third {
						e.put(ctx, "v3")
					}
					d1, cancel := e.spawnCancellable("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
					aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
					Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
					e.sc.finish(aw)
					for k := 0; k < i && !d1.done; k++ {
						e.sc.step(d1)
					}
					if d1.done {
						ended = true
						break
					}
					cancel()
					w := e.sc.spawn("W", func(ctx context.Context) error { return e.putErr(ctx, "w") })
					for k := 0; k < j && !w.done; k++ {
						e.sc.step(w)
					}
					whole := w.done
					n++
					e.sc.finish(d1, w)
					get := e.rest(ctx)
					class, inv := e.state("v2"), e.invariants()
					outcome := "ok"
					switch {
					case w.err != nil:
						outcome = "W=" + advAck(w.err)
					case get != "GET=w":
						outcome = "W=OK," + get
					case class != "KEPT":
						outcome = "v2:" + class
					case inv != "-":
						outcome = inv
					}
					counts[outcome]++
					if outcome != "ok" {
						faulty = append(faulty, fmt.Sprintf("%d/%d", i, j))
					}
					if whole {
						break
					}
				}
				if ended {
					break
				}
			}
			advOut("I", fmt.Sprintf("I7/v2-%s\ttree=%s\tpositions=%d\t%s\tfaulty=%s", map[bool]string{false: "current", true: "noncurrent"}[third],
				advTree(), n, advCounts(counts), strings.Join(faulty, ",")))
		}
	})

	// The registry records one window in which a writer's version ends below
	// the version a relist restores: its link lands between the round's read
	// of the listing and the relist's link, before its replay. The relist's
	// link now compares the OLH entry, which leaves the one read between the
	// listing and that entry. relistNull reads the listing again after it;
	// relistVersion does not.
	It("I9: a writer's link between the relist's read of the listing and its read of the OLH entry", func(ctx SpecContext) {
		listOp := gCalls("bucket_list")
		for _, kind := range []string{"v2-current", "null"} {
			var e *advEnv
			inst, first := "v2", unlinkOp
			if kind == "null" {
				e, inst, first = nullCurrent(ctx, denc.Squid), "", linkOp
			} else {
				e = newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
			}
			d1, cancel := e.spawnCancellable("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, inst, 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, inst, false) })
			Expect(e.sc.past(d1, first)).To(BeTrue())
			e.sc.finish(aw)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue())
			cancel()
			w := e.sc.spawn("W", func(ctx context.Context) error { return e.putErr(ctx, "w") })
			Expect(e.sc.until(w, linkOp)).To(BeTrue(), "W parked before its link, its pending attr on the head")
			// relistVersion waits on W's pending attr after it has read the
			// listing, and reads it again once the wait has passed.
			for {
				Expect(e.sc.past(d1, listOp)).To(BeTrue(), "the relist has read the listing")
				if d1.gate == nil || d1.gate.kind != "sleep" {
					break
				}
			}
			at := d1.gate.String()
			e.sc.step(w)
			wAt := w.gate.String()
			e.sc.finish(d1, w)
			get := e.rest(ctx)
			advOut("I", fmt.Sprintf("I9/%s\ttree=%s\tD1=%s,W=%s\trelist-parked-before=%s\tW-then-parked-before=%s\t%s:%s\t%s\t%s",
				kind, advTree(), advAck(d1.err), advAck(w.err), at, wAt, map[string]string{"v2": "v2", "": "null"}[inst], e.refused(inst), get, e.invariants()))
		}
	})

	// What the registry says of a version the bound left unlisted: readable
	// and deletable by its id, and listed again by a later delete of it that
	// is itself refused.
	It("I10: a version the bound left unlisted, then deleted by its id, or deleted and refused again", func(ctx SpecContext) {
		for _, then := range []string{"plain-delete-by-id", "guarded-delete-refused-again", "attr-write-alone"} {
			e := newAdvEnv(ctx, denc.Squid)
			e.put(ctx, "v1")
			e.put(ctx, "v2")
			d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
			aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
			Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
			e.sc.finish(aw)
			Expect(e.sc.past(d1, trimOp)).To(BeTrue())
			// 150 is past the bound; a tree without one lists the version there.
			lost := 0
			for e.sc.until(d1, linkOp) {
				if lost < 150 {
					lost++
					e.put(ctx, fmt.Sprintf("w%d", lost))
				}
				e.sc.step(d1)
			}
			e.rest(ctx)
			e.ac.sc.Store(e.sc)
			start := e.refused("v2")
			st, herr := e.head(ctx, "v2")
			readable := herr == nil && st.Exists
			var err error
			switch then {
			case "plain-delete-by-id":
				d := e.sc.spawn("D3", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
				e.sc.finish(d)
				err = d.err
			case "guarded-delete-refused-again":
				d := e.sc.spawn("D3", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				aw2 := e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				Expect(e.sc.past(d, unlinkOp)).To(BeTrue())
				e.sc.finish(aw2, d)
				err = d.err
			default:
				a := e.sc.spawn("AW2", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				e.sc.finish(a)
				err = a.err
			}
			get := e.rest(ctx)
			advOut("I", fmt.Sprintf("I10/%s\ttree=%s\tlost-links=%d\tat-the-bound:v2:%s,readable-by-id=%t\tthen=%s\tv2:%s\t%s\t%s",
				then, advTree(), lost, start, readable, advAck(err), e.state("v2"), get, e.invariants()))
		}
	})

	It("I8: goroutines left by relists whose requests were cancelled", func(ctx SpecContext) {
		run := func(cancelled bool) int {
			runtime.GC()
			time.Sleep(50 * time.Millisecond)
			before := runtime.NumGoroutine()
			for range 60 {
				e := newAdvEnv(ctx, denc.Squid)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				d1, cancel := e.spawnCancellable("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
				aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
				Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
				e.sc.finish(aw)
				Expect(e.sc.past(d1, trimOp)).To(BeTrue())
				if cancelled {
					cancel()
				}
				lost := 0
				for !d1.done {
					if cancelled && lost < 5 && linkOp(d1.gate) {
						lost++
						e.put(ctx, fmt.Sprintf("w%d", lost))
					}
					e.sc.step(d1)
				}
				e.rest(ctx)
				cancel()
			}
			runtime.GC()
			time.Sleep(200 * time.Millisecond)
			return runtime.NumGoroutine() - before
		}
		plain := run(false)
		cancelled := run(true)
		advOut("I", fmt.Sprintf("I8\ttree=%s\tgoroutines-added-by-60-refused-deletes=%d\tby-60-cancelled-and-contended=%d", advTree(), plain, cancelled))
	})
})
