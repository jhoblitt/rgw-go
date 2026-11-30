//go:build v21cap

package driver_test

// V21 adversarial harness, part J's specs on the relist's wall-clock cap,
// written for re-run 4 against 5f921a7. They need SetRelistCapForTest, which
// the older trees do not have, so runall.sh adds the v21cap tag only where
// the tree has it. Copied beside the driver's specs by hack/olhsched/run.sh,
// which its README documents.

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
)

// advCap is the cap these specs give a relist in place of relistCap. A
// context's timeout reads the wall clock, so each schedule waits it out for
// real, once.
const advCap = 400 * time.Millisecond

// advCapKinds are the relist's four paths: a named version linked current
// again at epoch 0, a named version listed below a newer one at its own
// epoch, the null version at epoch 0, and the null version below a newer
// one.
var advCapKinds = []string{"v2-current", "v2-noncurrent", "null", "null-fallback"}

// capEnv is kind's key with a refused delete parked at the start of its
// relist, under advCap: its refused replay has trimmed and refusedRemoval
// has started the relist's clock. inst is the version the delete names.
func capEnv(ctx context.Context, kind string) (e *advEnv, d1 *advActor, inst string) {
	GinkgoHelper()
	first := gCalls("bucket_unlink_instance")
	inst = "v2"
	if strings.HasPrefix(kind, "null") {
		e, inst, first = nullCurrent(ctx, denc.Squid), "", gCalls("bucket_link_olh")
	} else {
		e = newAdvEnv(ctx, denc.Squid)
		e.put(ctx, "v1")
		e.put(ctx, "v2")
		if kind == "v2-noncurrent" {
			e.put(ctx, "v3")
		}
	}
	driver.SetRelistCapForTest(e.s, advCap)
	d1 = e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, inst, 0, false) })
	aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, inst, false) })
	Expect(e.sc.past(d1, first)).To(BeTrue())
	e.sc.finish(aw)
	Expect(aw.err).NotTo(HaveOccurred())
	Expect(e.sc.past(d1, gCalls("bucket_trim_olh_log"))).To(BeTrue(), "the refused replay trims")
	if kind == "null-fallback" {
		e.put(ctx, "v3")
	}
	return e, d1, inst
}

// delByID is a plain delete naming inst. For the null version it names
// "null" until the null data is gone, at most three times: while the null
// delete marker a refused delete wrote stands, "null" names that marker, and
// the first delete takes it.
func (e *advEnv) delByID(ctx context.Context, inst string) error {
	if inst != "" {
		err := e.del(ctx, inst, op.DeleteParams{})
		e.settle()
		return err
	}
	var err error
	for range 3 {
		err = e.del(ctx, meta.NullInstance, op.DeleteParams{})
		e.settle()
		if err != nil || e.nullData() == "(none)" {
			break
		}
	}
	return err
}

var _ = Describe("V21ADV J: the relist's wall-clock cap", func() {
	// No other writer touches the key. The cap passes with the relist parked
	// before each of its ops, as it does when its calls so far were slow or
	// waited for admission; every call it then begins fails with the
	// context's error, as in the client's synchronous mode and for any call
	// begun past the cap.
	It("J1: the cap passing before each op of an uncontended relist", func(ctx SpecContext) {
		for _, kind := range advCapKinds {
			counts := map[string]int{}
			var pendAttr, pendTag, tomb []string
			n := 0
			for i := 0; ; i++ {
				e, d1, inst := capEnv(ctx, kind)
				for k := 0; k < i && !d1.done; k++ {
					e.sc.step(d1)
				}
				if d1.done {
					break
				}
				n++
				at := d1.gate.String()
				time.Sleep(advCap + 80*time.Millisecond)
				e.sc.finish(d1)
				atEnd, hp, rec, log := e.refused(inst), e.headPending(), e.record(inst), e.logString()
				get := e.rest(ctx)
				after, ls := e.refused(inst), e.listings(ctx)
				outcome := "listed"
				if after != "listed" {
					outcome = "unlisted-with-no-contention"
					if after != "STORED-NOT-LISTED" && !strings.Contains(after, "data=true,inst=true,list=false") {
						outcome = after
					}
				}
				counts[outcome]++
				if hp > 0 {
					pendAttr = append(pendAttr, fmt.Sprint(i))
				}
				extra := ""
				if strings.Contains(rec, "pending-tags=") && !strings.Contains(rec, "pending-tags=0") {
					pendTag = append(pendTag, fmt.Sprint(i))
					// What the tag the reset's prepare left does to a later
					// delete of the version by its id.
					derr := e.delByID(ctx, inst)
					e.rest(ctx)
					left := e.record(inst)
					extra = "\tthen-a-delete-by-id=" + advAck(derr) + "," + left + "," + e.refused(inst)
					if left != "record=none" {
						tomb = append(tomb, fmt.Sprint(i))
					}
				}
				advOut("J1", strings.Join([]string{
					kind, fmt.Sprintf("step=%d", i), "cap-passed-before=" + at, "D1=" + advAck(d1.err), "at-its-end:" + atEnd,
					fmt.Sprintf("head-pending-attrs=%d", hp), rec, "log=" + log, "after-a-read:" + after, get, ls, outcome,
				}, "\t")+extra)
			}
			advOut("J", fmt.Sprintf("J1/%s\ttree=%s\tpositions=%d\t%s\tpending-attr-left-on-the-head-at=%s\tpending-tag-left-on-the-record-at=%s\trecord-left-after-a-delete-by-id-at=%s",
				kind, advTree(), n, advCounts(counts), strings.Join(pendAttr, ","), strings.Join(pendTag, ","), strings.Join(tomb, ",")))
		}
	})

	// The cap passes with one of the relist's writes in flight. The caller
	// gets the context's error and gives up; the write lands later, as
	// goceph's asynchronous modes leave it to librados: at once, after a
	// read of the key, after a delete of the version by its id has answered,
	// or after a write of the key has.
	It("J2: a write of the relist that the cap abandons, landing later", func(ctx SpecContext) {
		for _, kind := range advCapKinds {
			counts := map[string]int{}
			var faulty, detached []string
			n := 0
			for wi := 0; ; wi++ {
				ended := false
				for _, when := range []string{"at-once", "after-a-read", "after-a-delete-by-id", "after-a-write"} {
					e, d1, inst := capEnv(ctx, kind)
					seen := 0
					for !d1.done {
						if d1.gate != nil && d1.gate.kind == "w" {
							if seen == wi {
								break
							}
							seen++
						}
						e.sc.step(d1)
					}
					if d1.done {
						ended = true
						break
					}
					n++
					at := d1.gate.String()
					time.Sleep(advCap + 80*time.Millisecond)
					// Only a write on the relist's capped context is the cap's to
					// abandon: the replay that follows a landed link runs detached.
					// Only the first write after the park is asked (re-run 5's fix:
					// a later write, the pair's second among them, overwrote the
					// answer).
					armed, capped := true, false
					e.ac.abandon = func(ctx context.Context, _ *advGate) bool {
						if !armed {
							return false
						}
						armed = false
						capped = ctx.Err() != nil
						return capped
					}
					e.sc.finish(d1)
					e.ac.abandon = nil
					if !capped {
						n--
						detached = append(detached, fmt.Sprintf("%d:%s", wi, at))
						break
					}
					Expect(e.ac.late).To(HaveLen(1), "the write the cap abandoned")
					atEnd := e.refused(inst)
					e.ac.sc.Store(nil)
					var between error
					switch when {
					case "after-a-read":
						e.rest(ctx)
					case "after-a-delete-by-id":
						between = e.delByID(ctx, inst)
					case "after-a-write":
						if inst == "" {
							between = e.nullPut(ctx, "NEW-null", "nulltag-2")
						} else {
							between = e.putErr(ctx, "w")
							e.settle()
						}
					}
					lerr := e.ac.late[0]()
					e.settle()
					state, hp, rec, log := e.refused(inst), e.headPending(), e.record(inst), e.logString()
					get := e.rest(ctx)
					after, ls := e.refused(inst), e.listings(ctx)
					outcome := "ok:" + after
					switch {
					case when == "after-a-delete-by-id" && between == nil && after != "GONE":
						outcome = "DELETED-BY-ID-THEN:" + after
					case when == "after-a-write" && between == nil && inst != "" && get != "GET=w":
						outcome = "WRITE-NOT-CURRENT:" + get
					case when == "after-a-write" && between == nil && inst == "" && (e.nullData() != "NEW-null" || get != "GET=null"):
						outcome = "NULL-WRITE-NOT-CURRENT:" + get + "," + e.nullData()
					case strings.Contains(after, "BROKEN") && !strings.Contains(after, "list=false"):
						outcome = "DANGLING:" + after
					}
					counts[when+":"+outcome]++
					if !strings.HasPrefix(outcome, "ok:") {
						faulty = append(faulty, fmt.Sprintf("%d/%s", wi, when))
					}
					advOut("J2", strings.Join([]string{
						kind, fmt.Sprintf("write=%d", wi), "abandoned=" + at, "lands=" + when, "D1=" + advAck(d1.err), "at-D1's-end:" + atEnd,
						"between=" + advAck(between), "landing=" + advAck(lerr), "then:" + state, fmt.Sprintf("head-pending-attrs=%d", hp), rec, "log=" + log,
						"after-a-read:" + after, get, ls, e.invariants(), outcome,
					}, "\t"))
				}
				if ended {
					break
				}
			}
			advOut("J", fmt.Sprintf("J2/%s\ttree=%s\tpositions=%d\t%s\tfaulty=%s\twrites-not-under-the-cap=%s", kind, advTree(), n, advCounts(counts), strings.Join(faulty, ","), strings.Join(detached, ";")))
		}
	})
})
