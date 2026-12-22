package driver_test

// V43 schedule family: a reader of the bucket's unlisted-version record against
// the removal a stopped delete left logged. A delete naming the null version is
// frozen after its removal's prepare, a null write under it gives way and is
// answered 503, and the record is then settled by a lifecycle pass whose ops
// the scheduler interleaves with other requests of the key. Copied beside the
// driver's specs by hack/olhsched/run.sh, which its README documents. The
// environment is V33's.
//
// The arms are what runs beside the pass P: D, the frozen delete resuming; W,
// a second null write, begun seconds after the delete; G, a second gateway's
// GET of the key, whose follow replays the log; R, radosgw's update_olh; Q, a
// second pass; U, a purge's reader, which asks no removal's age; N, a delete
// naming the null version; M, the same delete as radosgw makes it, its unlink
// and then its replay; and X, a null write from a gateway whose clock is five
// hours behind. S is no actor: W's write, done before the schedule, so that N
// or M deletes it. After the schedule the key gets two more passes, each past
// the settle age, and one read, and the line says what is left.
//
// Nothing here asserts, beyond the harness's own liveness. LATER-WRITE-TAKEN-BY
// names the actor whose op found W's data on the head and left none: by P, Q or
// U, or by a pass after the schedule (LATER-PASS), it is the fault this family
// is for, except by U in an S arm, where the purge carries out the removal N or
// M logged for that very write; by D, G or R it is a replay's unguarded removal,
// which the pass cannot stop, and by N or M their own delete.
// ACKED-DELETE-UNDONE is an N or M that answered success with the write S made
// still stored. ACKED-WRITE-NEVER-LANDED is a W answered 200 whose data never
// reached the head: the pass's fence moved the write tag between W's read and
// its head write, whose refused compare answers success as a lost race
// (cancelWrite).

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// v43First is what the write that gave way sent; the second write sends
// v33NullBody.
const v43First = "first"

// v43Put is a null write of body on the driver's own path.
func (e *v33Env) v43Put(ctx context.Context, tag, body string) error {
	_, err := e.s.PutObject(ctx, e.rec, e.v(""), strings.NewReader(body),
		op.PutParams{Attrs: e.attrs, Size: int64(len(body)), Tag: tag})
	return err
}

// v43Behind is how far the clock of X's gateway runs behind the others'.
const v43Behind = 5 * time.Hour

// v43Skewed is a second gateway, its clock v43Behind the first's, whose quota
// cache a write of another key has filled.
func (e *v33Env) v43Skewed(ctx context.Context, rel denc.Release) *driver.Store {
	GinkgoHelper()
	s, err := driver.Open(ctx, e.ac, conf(nil), driver.Options{Release: &rel})
	Expect(err).NotTo(HaveOccurred())
	driver.SetClock(s, func() time.Time { return e.now().Add(-v43Behind) })
	s.SetReshardWaitForTest(0)
	driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
		if sc := e.ac.sc.Load(); sc != nil {
			sc.announce(ctx, &advGate{kind: "sleep"})
		}
		return ctx.Err()
	})
	_, err = s.PutObject(ctx, e.rec, meta.ObjKey{Name: "warm"}, strings.NewReader("w"), op.PutParams{Attrs: e.attrs, Size: 1, Tag: "tag-warm-x"})
	Expect(err).NotTo(HaveOccurred())
	settle(s)
	return s
}

// v43RadosgwDelete is radosgw's delete of the null version: an unlink, then
// update_olh, whose ECANCELED it takes for success.
func (e *v33Env) v43RadosgwDelete(ctx context.Context) error {
	if err := e.s.UnlinkObjInstanceForTest(ctx, e.rec, e.v(""), driver.OLHUnlink{NullVersion: true, SkipUpdate: true}); err != nil {
		return err
	}
	head, err := e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(""))
	if err != nil {
		return err
	}
	if err = e.s.UpdateOLHForTest(ctx, e.rec, head); errors.Is(err, radosclient.ErrCanceled) {
		return nil
	}
	return err
}

// v43Logged is the removals of the null version the key's OLH log holds.
func (e *v33Env) v43Logged() int {
	n := 0
	if o, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k"); ok {
		for _, entries := range o.PendingLog {
			for _, le := range entries {
				if le.Op == rgwcls.OLHOpRemoveInstance && le.Key.Instance == "" {
					n++
				}
			}
		}
	}
	return n
}

func v43Run(ctx context.Context, arm string, rel denc.Release, seed uint64) (string, []string) {
	e := newV33Env(ctx, rel, 0, 0)
	rng := rand.New(rand.NewPCG(seed, 4301))
	e.ac.ungated = func(oid string) bool {
		return oid != e.shard && (strings.HasPrefix(oid, ".dir.") || strings.HasPrefix(oid, ".bucket.meta."))
	}
	first := e.sc.spawn("W1", func(ctx context.Context) error { return e.v43Put(ctx, "tag-first", v43First) })
	Expect(e.sc.past(first, v33CompletesOf(rgwcls.OpAdd))).To(BeTrue(), "the first write's index completion")
	del := e.spawnDelete()
	Expect(e.sc.past(del, v33PrepareOf(rgwcls.OpDel))).To(BeTrue(), "the delete's prepare")
	e.sc.finish(first)
	Expect(first.err).To(MatchError(op.ErrSlowDown))
	parts := strings.Split(arm, "+")
	before := slices.Contains(parts, "S")
	if before {
		e.gclock.Add(int64(5 * time.Second))
		w := e.sc.spawn("S", func(ctx context.Context) error { return e.v43Put(ctx, "tag-second", v33NullBody) })
		e.sc.finish(w)
		Expect(w.err).To(MatchError(op.ErrSlowDown))
	}
	aged := func() { e.gclock.Add(int64(130*time.Second) + int64(driver.UnlistedSettle)) }
	aged()
	// A write of another key with no scheduler in the way refreshes the
	// quota cache the clock outran: a write under it would refresh that from
	// a goroutine of its own, which reads the key's shard beside the write.
	e.ac.sc.Store(nil)
	_, err := e.s.PutObject(ctx, e.rec, meta.ObjKey{Name: "warm"}, strings.NewReader("w"), op.PutParams{Attrs: e.attrs, Size: 1, Tag: "tag-warm"})
	Expect(err).NotTo(HaveOccurred())
	settle(e.s)
	behind := e.s
	if slices.Contains(parts, "X") {
		behind = e.v43Skewed(ctx, rel)
	}
	e.ac.sc.Store(e.sc)

	pass := func(ctx context.Context) error {
		_, err := e.s.RelistUnlistedForTest(ctx, e.rec)
		return err
	}
	e.sc.spawn("P", pass)
	var second, deletes *advActor
	for _, what := range parts {
		switch what {
		case "W":
			second = e.sc.spawn("W2", func(ctx context.Context) error { return e.v43Put(ctx, "tag-second", v33NullBody) })
		case "G":
			e.sc.spawn("G", func(ctx context.Context) error {
				_, err := e.s.StatObject(ctx, e.rec, e.v(""))
				return err
			})
		case "R":
			rg := &advEnv{c: e.c, ac: e.ac, s: e.s, rec: e.rec, shard: e.shard, olhOID: e.olhOID, rel: rel, sc: e.sc}
			rg.clock.Store(e.gclock.Load())
			e.sc.spawn("R", rg.rgwUpdateOLH)
		case "Q":
			e.sc.spawn("Q", pass)
		case "U":
			e.sc.spawn("U", func(ctx context.Context) error {
				_, err := e.s.RelistUnlisted(ctx, e.rec)
				return err
			})
		case "N":
			deletes = e.sc.spawn("N", func(ctx context.Context) error {
				_, err := e.s.DeleteObject(ctx, e.rec, e.v(meta.NullInstance), op.DeleteParams{})
				return err
			})
		case "M":
			deletes = e.sc.spawn("M", e.v43RadosgwDelete)
		case "X":
			second = e.sc.spawn("X", func(ctx context.Context) error {
				_, err := behind.PutObject(ctx, e.rec, e.v(""), strings.NewReader(v33NullBody),
					op.PutParams{Attrs: e.attrs, Size: int64(len(v33NullBody)), Tag: "tag-second"})
				return err
			})
		}
	}
	// Without D the delete never resumes.
	resumes := strings.Contains(arm, "D")
	takenBy, landed := "", false
	prev := e.nullData()
	e.sc.onStep = func(a *advActor, _ *advGate) {
		now := e.nullData()
		landed = landed || now == v33NullBody
		if prev == v33NullBody && now != v33NullBody {
			takenBy = a.name
		}
		prev = now
	}
	for {
		var live []*advActor
		for _, a := range e.sc.actors {
			if !a.done && (a != del || resumes) {
				live = append(live, a)
			}
		}
		if len(live) == 0 {
			break
		}
		e.sc.step(live[rng.IntN(len(live))])
	}
	steps := len(e.sc.trace)
	e.ac.sc.Store(nil)
	settle(e.s)
	settle(behind)
	mid, _ := e.nullListed()
	midData := e.nullData()
	for range 2 {
		aged()
		Expect(pass(ctx)).To(Succeed())
		settle(e.s)
	}
	listed, current := e.nullListed()
	there, exists, dels := e.nullEntry()
	logged := e.v43Logged()
	data := e.nullData()
	if midData == v33NullBody && data != v33NullBody {
		takenBy = "LATER-PASS"
	}
	get := e.rest(ctx)
	_, recorded := e.s.UnlistedRemovalsForTest(ctx, e.rec, e.v(""))

	var out []string
	add := func(on bool, name string) {
		if on {
			out = append(out, name)
		}
	}
	add(mid > 0 && midData == "", "LISTED-NO-DATA-MID")
	add(listed > 0 && data == "", "LISTED-NO-DATA")
	add(listed == 0 && data != "", "STORED-NOT-LISTED")
	add(takenBy != "", "LATER-WRITE-TAKEN-BY-"+takenBy)
	add(second != nil && !landed && second.err == nil, "ACKED-WRITE-NEVER-LANDED")
	add(before && deletes != nil && deletes.err == nil && data != "", "ACKED-DELETE-UNDONE")
	add(there && data == "", "ENTRY-STUCK")
	add(len(dels) > 0, "DEL-LEFT")
	add(logged > 0, "REMOVAL-LOGGED")
	add(recorded, "RECORD-LEFT")
	add(listed > 0 && current > 1, "CURRENTS")
	add(strings.HasPrefix(get, "GET=ERR"), "GET-ERROR")
	if len(out) == 0 {
		out = []string{"-"}
	}
	answers := fmt.Sprintf("del=%s", map[bool]string{true: v33Ack(del.err), false: "frozen"}[del.done])
	if second != nil {
		answers += " put=" + v33Ack(second.err)
	}
	if deletes != nil {
		answers += " " + deletes.name + "=" + v33Ack(deletes.err)
	}
	line := fmt.Sprintf("%s\t%s\tseed=%d\tsteps=%d\t%s\tdata=%q\tlisted=%d\tentry[there=%t,exists=%t,dels=%v]\tolh=%s\tgc=%d\t%s\t%s",
		arm, rel, seed, steps, answers, data, listed, there, exists, dels, e.olh(), e.v33GC(), get, strings.Join(out, ","))
	return line, out
}

var _ = Describe("V43ADV a pass over the removal a stopped delete left logged", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, arm := range []string{"alone", "D", "W", "G", "R", "Q", "W+D", "W+G", "W+R", "W+Q", "D+G", "W+D+G", "W+D+R", "W+D+Q+G",
			"U", "W+U", "N", "W+N", "S+N", "S+M", "S+N+Q", "S+M+Q", "S+N+G", "S+N+U", "S+M+U", "X", "X+Q", "X+U", "X+N", "X+D+Q+G"} {
			It(fmt.Sprintf("%s on %s", arm, rel), func(ctx SpecContext) {
				tally := map[string]int{}
				for seed := range v33Seeds() {
					line, verdicts := v43Run(ctx, arm, rel, seed)
					advOut("V43P", line)
					for _, v := range verdicts {
						if v != "-" {
							tally[v]++
						}
					}
				}
				advOut("V43P", fmt.Sprintf("%s-total\t%s\ttree=%s\tseeds=%d\tverdicts=%v", arm, rel, advTree(), v33Seeds(), tally))
			})
		}
	}
})
