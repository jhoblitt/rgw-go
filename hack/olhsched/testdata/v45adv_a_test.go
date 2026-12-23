package driver_test

// V45 schedule family: several replays of one logged removal of the null
// version against null writes and deletes of the key. An unlink has logged the
// removal and replayed nothing, so every request that follows the key's OLH
// replays it. Copied beside the driver's specs by hack/olhsched/run.sh, which
// its README documents. The environment is V33's.
//
// The arms are the requests, each run from its start: G, a GET of the key,
// whose follow replays the log; W, a null write; w, a null write that starts
// once every delete of the arm has answered; N, a delete naming the null
// version; n, one that starts once every write of the arm has answered; K, a
// delete of the key; and R, radosgw's update_olh. A letter may be repeated.
// With "x" one of the G stops for good at a random op, as a gateway that dies
// there. A leading "o" makes the null version the key's only one, so that the
// replays clear the key's OLH: there a write can end unlisted by the clear,
// which rgw-go's own no longer lets happen and radosgw's, R, still does (plan
// task V49). A "u" before it runs the arm on a bucket never versioned, where
// only a radosgw's write naming a version gives a key an OLH, and where a tree
// without V42 answers N and n NotImplemented. After the schedule the bucket's
// record gets three passes, each past the settle age, and the line says what is
// left.
//
// Nothing here asserts, beyond the harness's own liveness. STORED-NO-ENTRY is
// null data on the head with no index entry, which nothing finds again, and
// STORED-NOT-LISTED null data in no listing. PUT-NOSUCHKEY is a write answered
// so. ACKED-WRITE-GONE is a write answered 200, no other write and no delete in
// the arm, whose data is gone: a replay took it for the removal's before its
// link. LATER-WRITE-LOST is a w answered 200 whose data is gone, which no order
// of the requests explains. DELETE-UNDONE is an n answered 204 or 404 whose key
// still holds data or is listed. REMOVED-TWICE is one logged removal carried out
// over the data it named and again over a later write's. STATS is a header that
// counts other than the entries that exist. The arms with "o" are not judged by
// STORED-NO-ENTRY and STATS, whose entries a cleared OLH takes along.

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
)

// v45Counted is the objects the key's shard header counts, and the data
// entries of k that exist.
func (e *v33Env) v45Counted() (header uint64, entries uint64) {
	for _, k := range []rgwcls.ObjKey{{Name: "k", Instance: "v1"}, {Name: "k"}} {
		if en, ok := e.c.InstanceEntry(rookIndexPool, "", e.shard, k); ok && en.Exists {
			entries++
		}
	}
	return e.c.Header(rookIndexPool, "", e.shard).Stats[rgwcls.CategoryMain].NumEntries, entries
}

// v45Entry is nullEntry, or the same of the plain entry, where a key whose OLH
// was cleared has the null version's, when nothing is behind the version marker.
func (e *v33Env) v45Entry() (there, exists bool, dels []string) {
	if there, exists, dels = e.nullEntry(); there {
		return there, exists, dels
	}
	en, ok := e.c.Entry(rookIndexPool, "", e.shard, "k")
	if !ok || en.Flags&rgwcls.FlagVerMarker != 0 {
		return false, false, nil
	}
	for _, p := range en.PendingMap {
		if rgwcls.ModifyOp(p.Info.Op) == rgwcls.OpDel {
			dels = append(dels, p.Tag)
		}
	}
	return true, en.Exists, dels
}

// isDelete reports whether a is a delete that has not answered yet.
func isDelete(a *advActor) bool { return !a.done && (a.name[0] == 'N' || a.name[0] == 'K') }

// isWrite reports whether a is a null write that has not answered yet.
func isWrite(a *advActor) bool { return !a.done && (a.name[0] == 'W' || a.name[0] == 'w') }

// v45Data is the null data on the head, none where the head is gone.
func (e *v33Env) v45Data() string {
	if e.head() == nil {
		return ""
	}
	return e.nullData()
}

// v45Null is the null data on the head, and how many times the listing shows
// the null version, and how many of those current. A key whose OLH was cleared
// is listed as a plain object, which the entries of versions alone do not show.
func (e *v33Env) v45Null(ctx context.Context) (data string, listed, current int) {
	GinkgoHelper()
	res, err := e.s.ListObjects(ctx, e.rec, op.ListObjectsParams{MaxKeys: 100, ListVersions: true})
	Expect(err).NotTo(HaveOccurred())
	for _, en := range res.Entries {
		if en.Key.Name == "k" && en.Key.Instance == "" && !en.DeleteMarker {
			listed++
			if en.IsLatest {
				current++
			}
		}
	}
	return e.v45Data(), listed, current
}

func v45Run(ctx context.Context, arm string, rel denc.Release, seed uint64) (string, []string) {
	e := newV33Env(ctx, rel, 0, 0)
	defer e.release()
	rng := rand.New(rand.NewPCG(seed, 4501))
	e.ac.ungated = func(oid string) bool {
		return oid != e.shard && (strings.HasPrefix(oid, ".dir.") || strings.HasPrefix(oid, ".bucket.meta."))
	}
	e.ac.sc.Store(nil)
	letters, never := strings.CutPrefix(arm, "u")
	letters, only := strings.CutPrefix(letters, "o")
	if only {
		_, err := e.s.DeleteObject(ctx, e.rec, e.v("v1"), op.DeleteParams{})
		Expect(err).NotTo(HaveOccurred())
		settle(e.s)
	}
	if never {
		e.rec.Info.Flags &^= meta.BucketVersioned | meta.BucketVersionsSuspended
		Expect(e.s.PutBucketInfo(ctx, e.rec)).To(Succeed())
	}
	Expect(e.s.UnlinkObjInstanceForTest(ctx, e.rec, e.v(""), driver.OLHUnlink{NullVersion: true, SkipUpdate: true})).To(Succeed())
	settle(e.s)
	e.ac.sc.Store(e.sc)

	var dies *advActor
	left := -1
	bodies := map[string]*advActor{}
	letters, stops := strings.CutSuffix(letters, "x")
	deletes := strings.ContainsAny(letters, "NnK")
	for i, c := range letters {
		name := fmt.Sprintf("%c%d", c, i)
		switch c {
		case 'G':
			a := e.sc.spawn(name, func(ctx context.Context) error {
				_, err := e.s.StatObject(ctx, e.rec, e.v(""))
				return err
			})
			if stops && dies == nil {
				dies, left = a, rng.IntN(14)
			}
		case 'W', 'w':
			body := "data-" + name
			bodies[body] = e.sc.spawn(name, func(ctx context.Context) error {
				_, err := e.s.PutObject(ctx, e.rec, e.v(""), strings.NewReader(body),
					op.PutParams{Attrs: e.attrs, Size: int64(len(body)), Tag: "tag-" + name})
				return err
			})
		case 'N', 'n', 'K':
			instance := ""
			if c != 'K' {
				instance = meta.NullInstance
			}
			e.sc.spawn(name, func(ctx context.Context) error {
				_, err := e.s.DeleteObject(ctx, e.rec, e.v(instance), op.DeleteParams{})
				return err
			})
		case 'R':
			rg := &advEnv{c: e.c, ac: e.ac, s: e.s, rec: e.rec, shard: e.shard, olhOID: e.olhOID, rel: rel, sc: e.sc}
			rg.clock.Store(e.gclock.Load())
			e.sc.spawn(name, rg.rgwUpdateOLH)
		}
	}
	// takes is the actors whose op took null data off the head, in order, with
	// the data each took.
	var takes []string
	held := e.v45Data()
	e.sc.onStep = func(a *advActor, _ *advGate) {
		if now := e.v45Data(); now != held {
			if now == "" {
				takes = append(takes, a.name+":"+held)
			}
			held = now
		}
	}
	for {
		var live []*advActor
		for _, a := range e.sc.actors {
			if !a.done && (a != dies || left > 0) {
				live = append(live, a)
			}
		}
		if slices.ContainsFunc(live, isDelete) {
			live = slices.DeleteFunc(live, func(a *advActor) bool { return a.name[0] == 'w' })
		}
		if slices.ContainsFunc(live, isWrite) {
			live = slices.DeleteFunc(live, func(a *advActor) bool { return a.name[0] == 'n' })
		}
		if len(live) == 0 {
			break
		}
		a := live[rng.IntN(len(live))]
		if a == dies {
			left--
		}
		e.sc.step(a)
	}
	steps := len(e.sc.trace)
	e.ac.sc.Store(nil)
	settle(e.s)
	mid := e.v45Data()
	for range 3 {
		e.gclock.Add(int64(130*time.Second) + int64(driver.UnlistedSettle))
		_, err := e.s.RelistUnlistedForTest(ctx, e.rec)
		Expect(err).NotTo(HaveOccurred())
		settle(e.s)
	}
	data, listed, current := e.v45Null(ctx)
	there, exists, dels := e.v45Entry()
	header, entries := e.v45Counted()

	var out []string
	add := func(on bool, name string) {
		if on {
			out = append(out, name)
		}
	}
	add(!only && data != "" && !there, "STORED-NO-ENTRY")
	add(data != "" && listed == 0, "STORED-NOT-LISTED")
	add(listed > 0 && data == "", "LISTED-NO-DATA")
	add(there && data == "", "ENTRY-STUCK")
	add(len(dels) > 0, "DEL-LEFT")
	add(listed > 0 && current > 1, "CURRENTS")
	add(!only && header != entries, "STATS")
	add(mid != "" && data == "", "TAKEN-BY-A-PASS")
	add(!deletes && len(takes) > 1, "REMOVED-TWICE")
	answers := ""
	for _, a := range e.sc.actors {
		if a == dies && !a.done {
			answers += " " + a.name + "=died"
			continue
		}
		answers += " " + a.name + "=" + v33Ack(a.err)
		if a.name[0] == 'w' {
			add(a.err == nil && data == "", "LATER-WRITE-LOST")
			add(errors.Is(a.err, op.ErrNoSuchKey), "PUT-NOSUCHKEY")
		}
		if a.name[0] == 'n' {
			add((a.err == nil || errors.Is(a.err, op.ErrNoSuchKey)) && (data != "" || listed > 0), "DELETE-UNDONE")
		}
		if strings.HasPrefix(a.name, "W") {
			add(errors.Is(a.err, op.ErrNoSuchKey), "PUT-NOSUCHKEY")
			add(a.err == nil && len(bodies) == 1 && !deletes && data == "", "ACKED-WRITE-GONE")
		}
	}
	if len(out) == 0 {
		out = []string{"-"}
	}
	return fmt.Sprintf("%s\t%s\tseed=%d\tsteps=%d\t%s\tdata=%q\tlisted=%d\tentry[there=%t,exists=%t,dels=%v]\tstats=%d/%d\tolh=%s\ttakes=%v\t%s",
		arm, rel, seed, steps, strings.TrimSpace(answers), data, listed, there, exists, dels, header, entries, e.olh(), takes, strings.Join(out, ",")), out
}

var _ = Describe("V45ADV replays of one logged removal of the null version", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, arm := range []string{"GG", "GGx", "GGW", "GGWx", "GGGW", "GGGWx", "GGWW", "GGWN", "GGWNx", "GNW", "GNNW", "GGKW", "GGWWN", "GRW", "GGRW", "GNw", "GGNw", "GGKw", "GNNw", "RNw", "GRNw", "oGGW", "oGGGW", "oGNW", "oGGNw", "oGWn", "oGGWn", "oRW", "oRGW", "oRNW", "uoGW", "uoGw", "uoGGW", "uoGNW", "uoGNw", "uoGWn", "uoGGWn", "uoRW", "uoRNW"} {
			It(fmt.Sprintf("%s on %s", arm, rel), func(ctx SpecContext) {
				tally := map[string]int{}
				for seed := range v33Seeds() {
					line, verdicts := v45Run(ctx, arm, rel, seed)
					advOut("V45R", line)
					for _, v := range verdicts {
						if v != "-" {
							tally[v]++
						}
					}
				}
				advOut("V45R", fmt.Sprintf("%s-total\t%s\ttree=%s\tseeds=%d\tverdicts=%v", arm, rel, advTree(), v33Seeds(), tally))
			})
		}
	}
})
