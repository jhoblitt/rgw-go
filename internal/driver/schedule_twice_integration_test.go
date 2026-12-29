//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// sentAgain is where a head's write waits between its two landings.
const sentAgain = "sent again"

// The client sends an operation again when a connection breaks, and an OSD that
// lost its record of the first carries it out twice. The head that the first
// landing left refuses the second, unless another request has changed it by
// then.
var _ = Describe("a schedule of the requests for one key", cephtest.CheckCluster, func() {
	for _, writer := range []string{"a PUT", "a copy that streams", "a copy that shares its tails", "a completion", "a transition"} {
		It("keeps the tails of every head in place when the OSD carries out a head's write twice: "+writer, func() {
			report := schedules("sent twice, "+writer, 200, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome { return sentTwice(l, s, writer) })
			Expect(report.Kinds()).To(BeEmpty())
		})
	}
})

// sentTwice leaves out what a write whose answer was lost leaves behind in any
// case: it does not learn that its first landing replaced the old data, whose
// tails stay, and answers 408 where it finds its own head there, its index
// operation pending until a listing or a later request settles it.
func sentTwice(l *schedLane, s *cephsched.Sched, writer string) cephsched.Outcome {
	kind := []string{"unversioned", "suspended plain", "suspended"}[s.Rand.IntN(3)]
	between := []string{"copied away and overwritten", "deleted", "deleted and written"}[s.Rand.IntN(3)]
	e := l.open(s, 2)
	e.keyOf(kind)
	ctx, g := context.Background(), e.gateways[0]
	var write func() *request
	stores := &request{stores: e.body("twice"), may: []error{op.ErrSlowDown, op.ErrConcurrentModification}}
	switch writer {
	case "a PUT":
		write = func() *request { return e.writes(0, "twice", op.PutParams{}) }
	case "a completion":
		up, err := g.CreateUpload(ctx, e.rec, schedKey(""), op.UploadParams{
			Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
		})
		schedMust("starting an upload", err)
		e.uploadIDs = append(e.uploadIDs, up.ID)
		part, err := g.PutPart(ctx, up, 1, strings.NewReader(stores.stores), op.PutParams{Attrs: e.attrs, Size: int64(len(stores.stores))})
		schedMust("putting a part", err)
		write = func() *request {
			return e.joins(stores, "twice", func(ctx context.Context) error {
				_, err := g.Complete(ctx, up, []op.CompletePart{{Number: 1, ETag: `"` + part.ETag + `"`}})
				return err
			})
		}
	case "a transition":
		write = func() *request { return e.transitions(0, "twice") }
	default:
		from := meta.ObjKey{Name: "source"}
		_, err := g.PutObject(ctx, schedSources(), from, strings.NewReader(stores.stores), op.PutParams{Attrs: e.attrs, Size: int64(len(stores.stores)), Tag: "tag-source"})
		schedMust("putting a copy's source", err)
		src, err := g.PrefetchObject(ctx, schedSources(), from)
		schedMust("reading a copy's source", err)
		e.kept = append(e.kept, from.Name)
		p := op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: e.tagOf(0, "tag-twice")}
		if writer == "a copy that streams" {
			p.StorageClass = coldClass
		}
		write = func() *request {
			return e.joins(stores, "twice", func(ctx context.Context) error {
				_, err := g.CopyObject(ctx, src, e.rec, schedKey(""), p)
				return err
			})
		}
	}
	e.settled()
	twice := l.site.On(cephtap.Writes, e.on(schedData, e.headOID("")), overwrites).MayTakeNone().
		After(func(ctx context.Context, _ cephtap.Op) { schedMust("holding the second", s.Wait(ctx, sentAgain)) }).SendTwice()
	defer twice.Disarm()
	w := write()
	schedReached(s.Until(w.Actor, func(st cephsched.Step) bool { return st.Wait == sentAgain }), "the second sending")
	switch between {
	case "copied away and overwritten":
		copied := e.copiesAway(1, "away")
		over := e.writes(1, "over", op.PutParams{})
		over.When = func() bool { return copied.Done }
	case "deleted":
		e.deletesNull(1, "D")
	default:
		d := e.deletesNull(1, "D")
		over := e.writes(1, "over", op.PutParams{})
		over.When = func() bool { return d.Done }
	}
	w.may = append(w.may, op.ErrRequestTimedOut)
	s.Rest()
	if twice.Hits() != 1 {
		panic(errors.New("the head's write did not go twice"))
	}
	e.rest(3)
	e.unjudged = []string{tailsLeft, pendingLeft, logLeft, entryStuck, listedNoData}
	out := e.judge(e.state("v1"), nil)
	out.Line = fmt.Sprintf("%s, %s: %s", kind, between, out.Line)
	return out
}

// copiesAway has a copy of k to a key of the other bucket in the schedule.
func (e *schedEnv) copiesAway(gateway int, name string) *request {
	e.kept = append(e.kept, name)
	return e.joins(&request{may: []error{op.ErrNoSuchKey}}, name, func(ctx context.Context) error { return e.copyOut(ctx, gateway, name) })
}

func (e *schedEnv) copyOut(ctx context.Context, gateway int, name string) error {
	g := e.gateways[gateway]
	st, err := existing(g.PrefetchObject(ctx, e.rec, schedKey("")))
	if err != nil {
		return err
	}
	_, err = g.CopyObject(ctx, st, schedSources(), meta.ObjKey{Name: name}, op.CopyParams{Attrs: e.attrs, ReplaceAttrs: true, Tag: "tag-" + name})
	return err
}

// copiesOut copies k to a key of the other bucket at once.
func (e *schedEnv) copiesOut(name string) {
	e.kept = append(e.kept, name)
	schedMust("copying the key", e.copyOut(context.Background(), 0, name))
	e.settled()
}

// landedTwice: the OSD carried out a request's head write twice, and another
// request changed the head before the first looked at it again. The data the
// fault is of is that write's.
func (e *schedEnv) landedTwice(f *found) bool {
	head, steps := e.headSteps(), e.Taken()
	reads := cephsched.Sends(cephtap.Reads, e.on(schedData, e.headOID("")))
	return slices.ContainsFunc(e.did(func(st cephsched.Step) bool { return st.Wait == sentAgain }), func(again cephsched.Step) bool {
		looked := slices.IndexFunc(steps, func(st cephsched.Step) bool { return st.Who == again.Who && st.At > again.At && reads(st) })
		first := -1
		for i := range head {
			if head[i].stores && head[i].Who == again.Who && head[i].At < again.At {
				first = i
			}
		}
		if first < 0 || looked < 0 || !slices.ContainsFunc(head[first+1:], func(h headStep) bool {
			return h.Who != again.Who && (h.stores || h.takes) && h.At < steps[looked].At
		}) {
			return false
		}
		return slices.ContainsFunc(e.tailsOf(f.about), func(t string) bool { return slices.Contains(head[first].tails, t) })
	})
}

// tailsOf are the tails of the last head stored of the key's version about, or
// of the copy of that name.
func (e *schedEnv) tailsOf(about string) []string {
	oid := e.headOID(about)
	if slices.Contains(e.kept, about) {
		oid = keptOID(about)
	}
	var tails []string
	for _, st := range e.did(cephsched.Sends(cephtap.Writes, e.on(schedData, oid))) {
		if h := newHeadStep(st); h.stores {
			tails = h.tails
		}
	}
	return tails
}

// keptOID is the head of the other bucket's object name.
func keptOID(name string) string { return schedSources().Info.Bucket.Marker + "_" + name }
