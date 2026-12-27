//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/tags"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// The faults of a key whose deletes may be refused.
const (
	olderCurrent   = "OLDER-CURRENT"
	noneCurrent    = "NO-CURRENT-OVER-STORED"
	heldGone       = "HELD-DATA-GONE"
	refusedRemoved = "REFUSED-DELETE-REMOVED"
)

// An arm is the versions that the key has, oldest first, and the requests for
// them. A digit is a version, 0 the null one of a bucket whose versioning is
// then suspended. A request is a letter and the version it is for:
//
//	E  a delete held to the version it read, once, as the lifecycle sends it
//	L  a delete on a bucket with object lock, which looks at the version's
//	   lock and is held to what it read, and tries again when it is refused
//	P  a delete of whatever the version is
//	M  a DeleteObjects of the version, its replay left to that of the next, v1
//	K  E's delete of the key, whose null marker takes the null version's place
//	J  the same as L
//	A  a write of the version's tags
//	H  a legal hold on the version
//	T  a lifecycle's transition of the version
//	W  a writer of two new versions
//	R  a reader of the key, four times
//
// After an x the request's gateway dies at a random step, and after a c its
// client gives up there.
var _ = Describe("a schedule of the requests for one key's versions", cephtest.CheckCluster, func() {
	for _, group := range []struct {
		name string
		arms []string
	}{
		{"a refused delete beside deletes of its version", []string{
			"12:E2 A2 P2", "123:E2 A2 P2", "12:L2 L2 A2", "123:L2 L2 A2", "12:E2 A2 M2", "123:E2 A2 M2", "12:E2 A2 A2 P2 P2", "123:E2 A2 A2 P2 P2", "12:P2 P2",
		}},
		{"deletes under a legal hold", []string{"12:L2 L2 H2", "123:L2 L2 H2", "123:L2 L3 H2 H3 R", "123:L2 L3 H2 H3"}},
		{"refused deletes of several versions", []string{
			"123:E2 E3 A2 A3", "123:E2 E3 A2 A3 W W", "1234:E2 E3 E4 A2 A3 A4", "123:E2 E3 A2 A3 P3 R",
		}},
		{"a refused delete beside writers and readers", []string{"12:E2 A2 W", "12:E2 A2 W W W", "12:E2 A2 P2 W W", "12:E2 A2 R R"}},
		{"a transition beside deletes", []string{"12:T2 P2 R R", "12:T2 E2 R R", "12:T2 P2 E2 R R", "123:T2 P2 E2 R", "12:T2 L2 H2 R", "12:T2 L2c R"}},
		{"a request that dies or whose client gives up", []string{
			"12:E2 A2 Rx", "12:E2 A2 P2x", "123:E2 E3x A2 A3", "12:E2c A2 W", "12:E2c A2 P2", "123:E2c E3 A2 A3", "12:T2x P2 R",
		}},
		{"deletes of a null version", []string{"10:E0 A0 P0", "10:J0 J0 H0", "10:K0 K0 A0", "01:K0 A0 P0"}},
		{"deletes of a null version and of named ones", []string{
			"01:K0 A0 E1 A1", "01:K0 A0 E1 A1 P1 R", "012:K0 A0 E1 A1 E2 A2 R", "012:K0 A0 E1 A1 E2 A2 P1 P2", "0123:K0 A0 E1 A1 E2 A2 E3 A3", "012:K0 A0 P1 P2", "01:K0 A0 P1x R", "10:K0c A0 E1 A1",
		}},
	} {
		It("removes what a delete was told is gone, and lists the rest in order: "+group.name, func() {
			report := schedules("refused "+group.name, 120, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				return contend(l, s, group.arms[s.Rand.IntN(len(group.arms))])
			})
			Expect(report.Kinds()).To(BeEmpty())
		})
	}

	It("carries out a log of several pages by several replays", func() {
		Expect(schedules("pages", 100, longLog).Kinds()).To(BeEmpty())
	})
})

// deletion is one version's part of a request that deletes.
type deletion struct {
	*cephsched.Actor
	instance string
	// ran says that the request came to it, and err is what it was answered.
	ran bool
	err error
}

// gone reports whether a client was told that the version is, and unknown
// whether nobody knows what the deletion came to.
func (d *deletion) gone() bool {
	return d.Done && d.ran && (d.err == nil || errors.Is(d.err, op.ErrNoSuchKey))
}
func (d *deletion) unknown() bool { return !d.Done || errors.Is(d.err, context.Canceled) }

// contested is a schedule with deletes that may be refused.
type contested struct {
	*schedEnv
	// order are the versions the key has, the oldest first.
	order     []string
	deletions []*deletion
	// holds and writes are the requests that hold a version, by its instance,
	// and those that write new ones.
	holds  map[string][]*request
	writes map[string]*request
	// markers are the requests that put a null marker in the null version's place.
	markers []*deletion
	// newer are the versions of the writers.
	newer []string
	// all are the gateways in the order they were opened in.
	all []*driver.Store
}

func versionOf(digit byte) string {
	if digit == '0' {
		return ""
	}
	return "v" + string(digit)
}

// named is the version as a request names it.
func (e *contested) named(instance string) meta.ObjKey {
	if instance == "" {
		instance = meta.NullInstance
	}
	return schedKey(instance)
}

func dataOfVersion(instance string) string {
	if instance == "" {
		return "null"
	}
	return instance
}

// has stores the versions.
func (e *contested) has(digits string) {
	e.rec.Info.Flags |= meta.BucketVersioned
	for i := range len(digits) {
		in := versionOf(digits[i])
		flags := e.rec.Info.Flags
		switch {
		case in == "" && i == 0:
			e.rec.Info.Flags &^= meta.BucketVersioned
		case in == "":
			e.rec.Info.Flags |= meta.BucketVersionsSuspended
		}
		schedMust("putting "+shown(in), e.put(context.Background(), 0, in, e.body(dataOfVersion(in)), op.PutParams{}))
		e.rec.Info.Flags = flags
		e.order = append(e.order, in)
	}
	if strings.Contains(digits, "0") {
		e.rec.Info.Flags |= meta.BucketVersionsSuspended
	}
	e.storeRecord()
	e.settled()
}

// removes is a delete of the key's version, held to the version read when
// guarded says so.
func (e *contested) removes(ctx context.Context, g int, d *deletion, key meta.ObjKey, guarded, lock, skip bool) error {
	d.ran = true
	d.err = func() error {
		s, tries := e.gateways[g], 1
		if !guarded {
			_, err := s.DeleteObject(ctx, e.rec, key, op.DeleteParams{SkipOLHUpdate: skip, LockDecided: skip, Again: permitted})
			return err
		}
		if lock {
			tries = 4
		}
		var err error
		for range tries {
			read, target := s.StatForRemoval, key
			if key.Instance == "" {
				read, target = s.StatObject, e.named("")
			}
			st, rerr := read(ctx, e.rec, target)
			if rerr != nil {
				return rerr
			}
			if lock && st.Exists && objectlock.VerifyDelete(st.Attrs, time.Now(), false, false) != nil {
				return op.ErrAccessDenied
			}
			if _, err = s.DeleteObject(ctx, e.rec, key, op.DeleteParams{Expect: st, LockDecided: lock}); !errors.Is(err, op.ErrConcurrentModification) {
				return err
			}
		}
		return err
	}()
	return d.err
}

// sends has the request of an arm's token in the schedule.
func (e *contested) sends(i int, token string) *request {
	what, end := token, ""
	if n := len(token); strings.ContainsAny(token[1:], "xc") {
		what, end = token[:n-1], token[n-1:]
	}
	instance, gateway := "", 0
	if len(what) > 1 {
		instance = versionOf(what[1])
	}
	if end == "x" {
		gateway = 1
	}
	name, g := fmt.Sprintf("%s-%d", what, i), e.gateways[gateway]
	deletes := func(in string) *deletion {
		d := &deletion{instance: in}
		e.deletions = append(e.deletions, d)
		return d
	}
	var ds []*deletion
	var do func(ctx context.Context) error
	r := &request{may: []error{op.ErrNoSuchKey, op.ErrConcurrentModification}}
	switch what[0] {
	case 'E', 'L', 'P':
		d := deletes(instance)
		ds = append(ds, d)
		if what[0] == 'L' {
			r.may = append(r.may, op.ErrAccessDenied)
		}
		do = func(ctx context.Context) error {
			return e.removes(ctx, gateway, d, e.named(instance), what[0] != 'P', what[0] == 'L', false)
		}
	case 'M':
		d, then := deletes(instance), deletes("v1")
		ds = append(ds, d, then)
		do = func(ctx context.Context) error {
			return errors.Join(e.removes(ctx, gateway, d, e.named(instance), false, false, true),
				e.removes(ctx, gateway, then, e.named("v1"), false, false, false))
		}
	case 'K', 'J':
		d := deletes("")
		ds = append(ds, d)
		e.markers = append(e.markers, d)
		r.may = append(r.may, op.ErrAccessDenied)
		do = func(ctx context.Context) error {
			return e.removes(ctx, gateway, d, schedKey(""), true, what[0] == 'J', false)
		}
	case 'A', 'H':
		set := map[string][]byte{tags.Attr: []byte("of " + name)}
		if what[0] == 'H' {
			set = map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}
			e.holds[instance] = append(e.holds[instance], r)
		}
		do = func(ctx context.Context) error {
			st, err := existing(g.StatObject(ctx, e.rec, e.named(instance)))
			if err != nil {
				return err
			}
			return g.SetObjectAttrs(ctx, st, set, nil)
		}
	case 'T':
		r.transitions = true
		do = func(ctx context.Context) error {
			return g.TransitionVersionForTest(ctx, e.rec, schedKey(instance), coldClass)
		}
	case 'W':
		var ins []string
		for n := range 2 {
			in := fmt.Sprintf("w%d%d", i, n)
			ins, e.newer = append(ins, in), append(e.newer, in)
			e.writes[in] = r
		}
		do = func(ctx context.Context) error {
			for _, in := range ins {
				if err := e.put(ctx, gateway, in, e.body(in), op.PutParams{}); err != nil {
					return err
				}
			}
			return nil
		}
	case 'R':
		do = func(ctx context.Context) error {
			for range 4 {
				if _, err := g.StatObject(ctx, e.rec, schedKey("")); err != nil && !errors.Is(err, op.ErrNoSuchKey) {
					return err
				}
			}
			return nil
		}
	default:
		panic("no request " + token)
	}
	if end == "c" {
		r.may = append(r.may, context.Canceled)
		do = e.givesUp(name, do)
	}
	e.joins(r, name, do)
	for _, d := range ds {
		d.Actor = r.Actor
	}
	if end == "x" {
		r.Dies = new(e.Rand.IntN(50))
	}
	return r
}

// givesUp has the client of the request of that name give up at a random step.
func (e *contested) givesUp(name string, do func(ctx context.Context) error) func(ctx context.Context) error {
	left := 1 + e.Rand.IntN(60)
	var cancel context.CancelFunc
	e.AfterStep(func(st cephsched.Step) {
		if st.Who != name {
			return
		}
		if left--; left == 0 && cancel != nil {
			cancel()
		}
	})
	return func(ctx context.Context) error {
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		return do(ctx)
	}
}

func contend(l *schedLane, s *cephsched.Sched, arm string) cephsched.Outcome {
	digits, tokens, _ := strings.Cut(arm, ":")
	e := &contested{schedEnv: l.open(s, 2), holds: map[string][]*request{}, writes: map[string]*request{}}
	// A gateway that dies in a removal leaves the tails, as radosgw's does.
	e.small = strings.ContainsRune(tokens, 'x')
	if strings.Contains(tokens, "T") && e.small {
		e.unjudged = append(e.unjudged, tailsLeft) // those of the transition that died
	}
	e.has(digits)
	for i, token := range strings.Fields(tokens) {
		e.sends(i, token)
	}
	return e.ends(arm)
}

// ends draws the rest, brings the key to rest and judges it.
func (e *contested) ends(arm string) cephsched.Outcome {
	e.Rest()
	e.rest(3)
	// Only now is a reader to remove what a request that stopped has pending on
	// the head: one that comes that late replays nothing for it.
	time.Sleep(time.Hour)
	e.rest(0)
	st := e.state(slices.Concat(e.order, e.newer)...)
	var now []string
	for i := range st.listed {
		en := &st.listed[i]
		what := shown(en.Key.Instance)
		if en.Flags&rgwcls.FlagDeleteMarker != 0 {
			what = "a marker"
		}
		if isCurrent(en) {
			what += ", current"
		}
		now = append(now, what)
	}
	return e.outcome(slices.Concat(st.faults(), e.versionFaults(st), e.serveFaults(st)), e.known,
		"%s: %s; listed %s", arm, e.answers(), strings.Join(now, "; "))
}

// longLog has two readers, and at times a writer, replay a log of more epochs
// than one read of it gives, whose removals and links lie anywhere in it. It is
// the class's own log of deletes and links that stopped before their replay,
// with links between them that change nothing, as many requests that stopped
// would leave.
func longLog(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
	e := &contested{schedEnv: l.open(s, 1), holds: map[string][]*request{}, writes: map[string]*request{}}
	e.small = true
	e.has("1234")
	ctx, g := context.Background(), e.gateways[0]
	var logged []string
	for _, in := range []string{"v2", "v3", "v4"} {
		what := s.Rand.IntN(3)
		if what == 0 {
			continue
		}
		logged = append(logged, in+" removed")
		schedMust("unlinking "+in, g.UnlinkObjInstanceForTest(ctx, e.rec, schedKey(in), driver.OLHUnlink{SkipUpdate: true}))
		if what == 1 {
			e.deletions = append(e.deletions, &deletion{Actor: &cephsched.Actor{Done: true}, instance: in, ran: true})
			continue
		}
		logged[len(logged)-1] += " and linked again"
		schedMust("linking "+in, g.SetOLHForTest(ctx, e.rec, schedKey(in), driver.OLHLink{KeepVersion: true, SkipUpdate: true}))
		e.order = append(slices.DeleteFunc(e.order, func(o string) bool { return o == in }), in)
	}
	e.settled()
	e.spreads("v4")
	e.sends(0, "R")
	e.sends(1, "R")
	if s.Rand.IntN(2) == 0 {
		e.sends(2, "W")
	}
	return e.ends(strings.Join(logged, ", "))
}

// spreads puts the epochs of the key's log apart at random, with a link of
// whatever version is current then, at first the one given, at each between.
func (e *contested) spreads(current string) {
	olh := e.state().olh
	if olh == nil || len(olh.PendingLog) == 0 {
		return
	}
	at, log := olh.Epoch, map[uint64][]rgwcls.OLHLogEntry{}
	for _, epoch := range slices.Sorted(maps.Keys(olh.PendingLog)) {
		at++
		for range e.Rand.IntN(900) {
			log[at] = []rgwcls.OLHLogEntry{{Epoch: at, Op: rgwcls.OLHOpLinkOLH, OpTag: fmt.Sprint("between", at), Key: rgwcls.ObjKey{Name: "k", Instance: current}}}
			at++
		}
		for _, en := range olh.PendingLog[epoch] {
			en.Epoch = at
			log[at] = append(log[at], en)
			if en.Op == rgwcls.OLHOpLinkOLH {
				current = en.Key.Instance
			}
		}
	}
	olh.PendingLog, olh.Epoch = log, at
	e.setEntry(rgwcls.OLHDataKey("k"), olh)
}

// versionFaults compares the versions there are with what the requests were
// answered.
func (e *contested) versionFaults(st *keyState) (out verdict) {
	for _, r := range e.requests {
		out.add(!r.Done && r.Dies == nil, unanswered, r.Name, "%s was never answered", r.Name)
		out.add(r.Done && r.Err != nil && !slices.ContainsFunc(r.may, func(err error) bool { return errors.Is(r.Err, err) }), wrongAnswer, r.Name, "%s was answered %v", r.Name, r.Err)
	}
	newest := ""
	for _, in := range e.order {
		v := st.versions[in]
		of := func(is func(*deletion) bool) bool {
			return slices.ContainsFunc(e.deletions, func(d *deletion) bool { return d.instance == in && is(d) })
		}
		held := slices.ContainsFunc(e.holds[in], func(r *request) bool { return r.Done && r.Err == nil })
		if v == nil {
			out.add(held, heldGone, in, "%s was held, and is gone", shown(in))
			out.add(!of((*deletion).gone) && !of((*deletion).unknown) && !e.logged(in), refusedRemoved, in, "%s is gone, and every delete of it was refused before it logged a removal", shown(in))
			continue
		}
		newest = in
		out.add(of(func(d *deletion) bool { return d.gone() && !e.tookMarker(d) }), deleteKept, in, "a delete of %s was answered 204, and it is there", shown(in))
		out.add(len(v.gone) == 0 && v.data != e.body(dataOfVersion(in)), otherVersion, in, "%s has other data than it was given", shown(in))
	}
	for _, in := range e.newer {
		w := e.writes[in]
		out.add(w.Done && w.Err == nil && st.versions[in] == nil, writeLost, in, "%s was written, and is gone", shown(in))
	}
	e.currentFaults(st, newest, &out)
	return out
}

// logged reports whether a delete logged the version's removal. The log says
// nothing of what the delete is held to, so whoever replays it first takes the
// version, though the delete then finds itself refused (docs/rados-format-opportunities.md,
// "An OLH log entry carries no guard on its removal: only the delete's own
// replay can honor its condition").
func (e *contested) logged(in string) bool {
	return slices.ContainsFunc(e.deletions, func(d *deletion) bool { return d.instance == in && e.unlinked(d)+e.marked(d) > 0 })
}

// unlinked is the step at which the deletion took its version's entries, 0 for
// none, and marked the one at which it put a null marker there.
func (e *contested) unlinked(d *deletion) int { return e.lastOf(d, "bucket_unlink_instance") }
func (e *contested) marked(d *deletion) int   { return e.lastOf(d, "bucket_link_olh") }

func (e *contested) lastOf(d *deletion, method string) (at int) {
	for _, st := range e.calls(method) {
		if st.Who == d.Name {
			at = st.At
		}
	}
	return at
}

// tookMarker reports whether the null version that d deleted was the marker of a
// delete that was refused, and so has its data back (docs/differences.md, "A
// refused versioned removal re-links the version, unless a newer null write owns
// the null key").
func (e *contested) tookMarker(d *deletion) bool {
	return d.instance == "" && !slices.Contains(e.markers, d) && slices.ContainsFunc(e.markers, func(m *deletion) bool {
		return !m.gone() && slices.ContainsFunc(e.calls("bucket_link_olh"), func(st cephsched.Step) bool { return st.Who == m.Name && st.At < e.unlinked(d) })
	})
}

// unmarked reports whether a delete of the null version came after the marker
// that m left, and so took it.
func (e *contested) unmarked(m *deletion) bool {
	return slices.ContainsFunc(e.deletions, func(d *deletion) bool {
		return d.instance == "" && !slices.Contains(e.markers, d) && e.unlinked(d) > e.marked(m)
	})
}

// currentFaults is about which version the listing calls current: the null
// marker that a delete was told it left, or else one of the writers', or else
// the newest there is.
func (e *contested) currentFaults(st *keyState, newest string, out *verdict) {
	i := slices.IndexFunc(st.listed, func(en rgwcls.DirEntry) bool { return isCurrent(&en) })
	if i < 0 {
		return // its own fault, or a key without a version
	}
	in, marker := st.listed[i].Key.Instance, st.listed[i].Flags&rgwcls.FlagDeleteMarker != 0
	if marker {
		// Of the null data the marker may have taken the place, though its delete
		// was refused (logged).
		out.add(st.versions[""] != nil && !slices.ContainsFunc(e.markers, func(d *deletion) bool { return d.gone() || d.unknown() }), noneCurrent, newest,
			"a delete marker is current over %s, and every delete of the key was refused", shown(newest))
		return
	}
	out.add(slices.ContainsFunc(e.markers, func(d *deletion) bool { return d.Done && d.ran && d.err == nil && !e.unmarked(d) }), noMarker, in,
		"a delete of the key was answered 204, and %s is current", shown(in))
	if slices.Contains(e.newer, in) {
		return
	}
	above := newest
	for _, w := range e.newer {
		if st.versions[w] != nil {
			above = w
		}
	}
	out.add(in != above, olderCurrent, above, "%s is current over %s, which is newer", shown(in), shown(above))
}
