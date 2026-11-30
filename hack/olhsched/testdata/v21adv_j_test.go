//go:build v21cap

package driver_test

// V21 adversarial harness, part K's K3, written for re-run 5: fix round 5's
// J2c (one lost link, then each later write of the relist that the cap
// abandons, landing later) with the abandoned write landing in librados's
// order: no later than the next write the same Store sends to the same
// object. J2c lands it only when the spec says, after the relist's next
// write to that object, which reverses the prepare and the cancel that
// follows it on the same shard. Needs SetRelistCapForTest (v21cap).

import (
	"context"
	"fmt"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"
)

// capEnvLost is capEnv with one other writer's link refusing the relist's
// first link: d1 is parked just after that link was refused, its cap's
// clock started.
func capEnvLost(ctx context.Context, kind string) (e *advEnv, d1 *advActor, inst string) {
	GinkgoHelper()
	e, d1, inst = capEnv(ctx, kind)
	Expect(e.sc.until(d1, gCalls("bucket_link_olh"))).To(BeTrue(), "the relist's first link")
	e.put(ctx, "w1")
	e.sc.step(d1)
	return e, d1, inst
}

var _ = Describe("V21ADV K3: the pairs, abandoned writes landing in order", func() {
	It("K3: one lost link, then each later write the cap abandons, landing in submission order", func(ctx SpecContext) {
		for _, kind := range advCapKinds {
			counts := map[string]int{}
			var faulty, detached, pendAttr, pendTag, tombs []string
			n := 0
			for wi := 0; ; wi++ {
				ended := false
				for _, when := range []string{"at-once", "after-a-read", "after-a-delete-by-id", "after-a-write"} {
					e, d1, inst := capEnvLost(ctx, kind)
					e.ac.ordered = true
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
					armed, capped := true, false
					e.ac.abandon = func(ctx context.Context, _ *advGate) bool {
						if !armed || !isActorJ(ctx, d1) {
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
					// Whether the relist's own later writes already landed it.
					landedEarly := e.record(inst) + fmt.Sprintf(",head-pending-attrs=%d", e.headPending())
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
					if hp > 0 {
						pendAttr = append(pendAttr, fmt.Sprintf("%d/%s", wi, when))
					}
					if strings.Contains(rec, "pending-tags=") && !strings.Contains(rec, "pending-tags=0") {
						pendTag = append(pendTag, fmt.Sprintf("%d/%s", wi, when))
					}
					if when == "after-a-delete-by-id" && rec != "record=none" {
						tombs = append(tombs, fmt.Sprintf("%d:%s", wi, rec))
					}
					advOut("K3", strings.Join([]string{
						kind, fmt.Sprintf("write=%d", wi), "abandoned=" + at, "lands=" + when, "D1=" + advAck(d1.err),
						"at-D1's-end:" + atEnd, "landed-by-D1's-later-writes:" + landedEarly,
						"between=" + advAck(between), "landing=" + advAck(lerr), "then:" + state, fmt.Sprintf("head-pending-attrs=%d", hp), rec, "log=" + log,
						"after-a-read:" + after, get, ls, e.invariants(), outcome,
					}, "\t"))
				}
				if ended {
					break
				}
			}
			advOut("K", fmt.Sprintf("K3/%s\ttree=%s\tpositions=%d\t%s\tfaulty=%s\tpending-attr-at=%s\tpending-tag-at=%s\trecord-after-a-delete-by-id=%s\twrites-not-under-the-cap=%s",
				kind, advTree(), n, advCounts(counts), strings.Join(faulty, ","), strings.Join(pendAttr, ","), strings.Join(pendTag, ","),
				strings.Join(tombs, ";"), strings.Join(detached, ";")))
		}
	})
})

// isActorJ reports whether ctx is a's.
func isActorJ(ctx context.Context, a *advActor) bool {
	x, _ := ctx.Value(advActorKey{}).(*advActor)
	return x == a
}
