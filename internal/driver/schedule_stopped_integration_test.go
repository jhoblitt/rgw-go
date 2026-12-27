//go:build integration

package driver_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/cls/lock"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephlink"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephsched"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtest"
)

// What the passes over a bucket's record of canceled removals can leave wrong,
// beside what keyState finds.
const (
	removalLeft = "REMOVAL-LEFT"
	recordLeft  = "RECORD-LEFT"
	laterTaken  = "LATER-WRITE-TAKEN"
	neverLanded = "ACKED-WRITE-NEVER-LANDED"
	uploadStuck = "UPLOAD-STUCK"
	notRepaired = "NOT-REPAIRED"
	heldMoved   = "HELD-HEAD-MOVED"
)

// A DELETE of the null version stops, its gateway dead or stalled, once it has
// prepared its removal, and a write of the null version gives way to it, is
// answered 503 and leaves a record. Past the record's age a pass takes it up.
//
// A letter is what runs beside the pass P: D the DELETE, which goes on, W a null
// write, X one from a gateway whose clock is hours behind, G a GET, N a DELETE
// of the null version, Q a second pass, U a purge's, which asks for no age, C a
// completion of an upload of the key, E one of another upload, R a second
// completion of the first upload and A its abort. A leading s has a second write
// answered 503 before the pass, and a leading c has the write that gives way be
// the completion. A leading o has the null version be the key's only one, whose
// removal takes the key's OLH too, and the gateway of the completion C die.
var _ = Describe("a schedule of the requests for one key", cephtest.CheckCluster, func() {
	for _, group := range []struct {
		name string
		arms []string
	}{
		{name: "alone or beside other requests", arms: []string{"P", "PD", "PW", "PG", "PQ", "PWD", "PWG", "PWQ", "PDG", "PWQW", "PWDG", "PWDQG"}},
		{name: "beside a later DELETE", arms: []string{"PN", "PWN", "sPN", "sPNQ", "sPNG", "PDN", "PDNW"}},
		{name: "beside a purge's", arms: []string{"PU", "PWU", "PDU", "sPNU"}},
		{name: "beside a write whose gateway's clock is behind", arms: []string{"PX", "PXQ", "PXU", "PXN", "PXDQG"}},
		{name: "beside a completion that gave way to it", arms: []string{"cP", "cPR", "cPA", "cPW", "cPD", "cPE", "cPRD", "cPAD", "cPQ"}},
		{name: "beside a completion that lands meanwhile", arms: []string{"PC", "PCR", "PCA", "PCD", "PCW", "PCQ", "PCRD", "PCAD"}},
		{name: "beside a completion that dies over the key's last removal", arms: []string{"oPC", "oPCQ", "oPCW", "oPCD", "oPCG"}},
	} {
		It("settles a removal that stopped after its prepare by a pass "+group.name, func() {
			report := schedules("stopped, "+group.name, 150, func(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
				return stoppedRemoval(l, s, group.arms)
			})
			Expect(report.Kinds()).To(BeEmpty())
		})
	}

	// The pass judges the head it read, and changes its write tag under a compare
	// with that head's. Whoever changes the head between the two has the pass read
	// it again: it cancels the removal, unless that is what took the data.
	It("settles a removal that stopped after its prepare by a pass whose head is changed before its fence", func() {
		Expect(schedules("stopped, changed before the fence", 150, changedHead).Kinds()).To(BeEmpty())
	})
})

// clockBehind is how far the second gateway's clock is behind in an X arm.
const clockBehind = 5 * time.Hour

// schedUpload is an upload of k, with its first completion.
type schedUpload struct {
	*op.Upload
	parts []op.CompletePart
	body  string
	done  *request
}

// aside is a request that says nothing of what the key holds: a pass, an abort
// or a completion sent again.
type aside struct {
	*cephsched.Actor
	may  []error
	pass bool
	// again is the upload it completes again.
	again *schedUpload
}

// stopped is a schedule with a removal that stopped.
type stopped struct {
	*schedEnv
	asides  []*aside
	uploads []*schedUpload
	// behind is a write from the gateway whose clock is behind.
	behind string
}

func (e *stopped) beside(name string, may []error, do func(ctx context.Context) error) *aside {
	a := &aside{Actor: e.Go(name, do), may: may}
	e.asides = append(e.asides, a)
	return a
}

// passes has a pass over the bucket's record in the schedule, or a purge's.
func (e *stopped) passes(name string, purge bool) *aside {
	a := e.beside(name, nil, func(ctx context.Context) error {
		relist := e.gateways[0].RelistUnlistedForTest
		if purge {
			relist = e.gateways[0].RelistUnlisted
		}
		_, err := relist(ctx, e.rec)
		return err
	})
	a.pass = true
	return a
}

// starts stores an upload of k. A part that is sent again has another prefix
// than the upload's own, and with two parts the object then has two.
func (e *stopped) starts(name string, shape int) *schedUpload {
	ctx, g := context.Background(), e.gateways[0]
	up, err := g.CreateUpload(ctx, e.rec, schedKey(""), op.UploadParams{
		Owner: initiator, OwnerName: "Alice", Placement: meta.PlacementRule{Name: "default-placement"}, Attrs: attrsWithACL(initiator),
	})
	schedMust("starting an upload", err)
	u := &schedUpload{Upload: up, body: e.body(name)}
	put := func(n int, data string) {
		part, err := g.PutPart(ctx, up, n, strings.NewReader(data), op.PutParams{Attrs: e.attrs, Size: int64(len(data))})
		schedMust("putting a part", err)
		u.parts = append(slices.DeleteFunc(u.parts, func(p op.CompletePart) bool { return p.Number == n }), op.CompletePart{Number: n, ETag: `"` + part.ETag + `"`})
	}
	switch shape {
	case 0:
		put(1, u.body)
	case 1:
		put(1, "sent before")
		put(1, u.body)
	default:
		half := len(u.body) / 2
		put(1, u.body[:half])
		put(2, "sent before")
		put(2, u.body[half:])
	}
	e.uploads = append(e.uploads, u)
	e.uploadIDs = append(e.uploadIDs, up.ID)
	return u
}

// completes has the first completion of the upload in the schedule.
func (e *stopped) completes(gateway int, name string, u *schedUpload) *request {
	u.done = e.joins(&request{stores: u.body, may: []error{op.ErrSlowDown, op.ErrNoSuchUpload, op.ErrNoSuchKey, op.ErrInternalError}}, name, func(ctx context.Context) error {
		_, err := e.gateways[gateway].Complete(ctx, u.Upload, u.parts)
		return err
	})
	return u.done
}

func (e *stopped) completesAgain(name string, u *schedUpload) *aside {
	a := e.beside(name, []error{op.ErrSlowDown, op.ErrNoSuchUpload, op.ErrNoSuchKey, op.ErrInternalError}, func(ctx context.Context) error {
		_, err := e.gateways[0].Complete(ctx, u.Upload, u.parts)
		return err
	})
	a.again = u
	a.When = func() bool { return u.done.Done || u.done.Dies != nil }
	return a
}

func (e *stopped) aborts(name string, u *schedUpload) *aside {
	return e.beside(name, []error{op.ErrNoSuchUpload, op.ErrServiceUnavailable, op.ErrInternalError}, func(ctx context.Context) error {
		return e.gateways[0].Abort(ctx, u.Upload)
	})
}

// ended draws what is left, and has a completion that was sent again and
// answered 200 be the answer to the first.
func (e *stopped) ended() {
	e.Rest()
	for _, a := range e.asides {
		u := a.again
		if u == nil || !a.Done || a.Err != nil {
			continue
		}
		if u.done.Err != nil || !u.done.Done {
			u.done.Err, u.done.Ended = nil, a.Ended
		}
	}
	e.settled()
}

// lapses has the lock of a completion that died run out: the OSD tells that by
// its own clock and not by the schedule's.
func (e *stopped) lapses(u *schedUpload) {
	const name = "lock.RGWCompleteMultipart"
	time.Sleep(20 * time.Minute)
	free := denc.NewEncoder()
	lock.Info{Type: lock.TypeExclusive}.Encode(free, cephlink.Release())
	w := radosclient.NewWriteOp()
	w.CmpXattr(name, radosclient.CmpNE, nil)
	w.SetXattr(name, free.Bytes())
	if err := e.write(schedExtra, e.metaOID(u.ID), w); err != nil && !errors.Is(err, radosclient.ErrCanceled) {
		schedMust("having the lock run out", err)
	}
}

// aged is past the age at which a pass takes a record up.
func aged() { time.Sleep(130*time.Second + driver.UnlistedSettle) }

// listed reports whether a listing names the upload.
func (e *stopped) listed(u *schedUpload) bool {
	res, err := e.gateways[0].ListUploads(context.Background(), e.rec, op.ListUploadsParams{MaxUploads: 1000})
	schedMust("listing the uploads", err)
	return slices.ContainsFunc(res.Uploads, func(l op.Upload) bool { return l.ID == u.ID })
}

// stops has the removal D stop after its prepare, w's write having given way to
// it.
func (e *stopped) stops(write func() *request) *request {
	return e.stopsAs(write, op.DeleteParams{Again: permitted})
}

// stopsAs is stops with the delete's own params.
func (e *stopped) stopsAs(write func() *request, p op.DeleteParams) *request {
	w := write()
	schedReached(e.Past(w.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op"))), w.Name+"'s index completion")
	d := e.deletesAs(0, "D", meta.NullInstance, p)
	schedReached(e.Past(d.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))), "the removal's prepare")
	e.Until(w.Actor, never)
	// A pass tells a later write by the second it was made in.
	time.Sleep(2 * time.Second)
	return d
}

func stoppedRemoval(l *schedLane, s *cephsched.Sched, arms []string) cephsched.Outcome {
	arm := arms[s.Rand.IntN(len(arms))]
	e := &stopped{schedEnv: l.open(s, 2)}
	e.suspended()
	letters, only := strings.CutPrefix(arm, "o")
	if only {
		e.onlyNull()
	}
	letters, gaveWay := strings.CutPrefix(letters, "c")
	letters, second := strings.CutPrefix(letters, "s")
	var first *schedUpload
	if gaveWay || strings.Contains(arm, "C") {
		first = e.starts("first", s.Rand.IntN(3))
	}
	var other *schedUpload
	if strings.Contains(arm, "E") {
		other = e.starts("other", s.Rand.IntN(3))
	}
	if strings.Contains(arm, "X") {
		driver.SetClock(e.gateways[1], func() time.Time { return time.Now().Add(-clockBehind) })
	}
	e.settled()

	d := e.stops(func() *request {
		if gaveWay {
			return e.completes(0, "C0", first)
		}
		return e.writes(0, "W0", op.PutParams{})
	})
	if second {
		e.Until(e.writes(0, "S", op.PutParams{}).Actor, never)
	}
	if !strings.Contains(arm, "D") {
		d.Dies = new(0)
	}
	aged()
	pass := e.passes("P1", false)
	// Of the others, some can take steps before the pass goes on.
	var others []*cephsched.Actor
	if d.Dies == nil {
		others = append(others, d.Actor)
	}
	for i, c := range letters[1:] {
		name := fmt.Sprintf("%c%d", c, i+2)
		switch c {
		case 'Q', 'U':
			others = append(others, e.passes(name, c == 'U').Actor)
		case 'W':
			others = append(others, e.writes(0, name, op.PutParams{}).Actor)
		case 'X':
			e.behind = name
			others = append(others, e.writes(1, name, op.PutParams{}).Actor)
		case 'G':
			others = append(others, e.gets(0, name).Actor)
		case 'N':
			others = append(others, e.deletes(0, name, meta.NullInstance).Actor)
		case 'C':
			if only {
				r := e.completes(1, name, first)
				r.Dies = new(8 + s.Rand.IntN(60))
				others = append(others, r.Actor)
				continue
			}
			others = append(others, e.completes(0, name, first).Actor)
		case 'E':
			others = append(others, e.completes(0, name, other).Actor)
		case 'R':
			e.completesAgain(name, first)
		case 'A':
			others = append(others, e.aborts(name, first).Actor)
		}
	}
	// A draw of every step alone seldom has one request take many while another
	// stands between two of its own.
	if len(others) > 0 && s.Rand.IntN(2) == 0 {
		e.Until(pass.Actor, more(s.Rand.IntN(20)))
		e.Until(others[s.Rand.IntN(len(others))], more(s.Rand.IntN(40)))
		if s.Rand.IntN(2) == 0 {
			e.Until(pass.Actor, never)
		}
	}
	e.ended()
	return e.settles(arm)
}

// more is the step that follows n more.
func more(n int) func(cephsched.Step) bool {
	return func(cephsched.Step) bool {
		n--
		return n < 0
	}
}

// changedHead has another request change the head between a pass's read of it
// and its fence: D the removal that stopped, which then waits before its index
// completion until the pass is over, W a null write, N a second removal and C a
// completion, which then gives way to the removal. The N before a W has taken the
// data and waits as D does, behind the back of a pass that read the entry before
// it: the cancel puts the entry's epoch back, and N's late completion then takes
// the entry away from under W's data, until a later pass lists it again. The N
// after a W has prepared.
func changedHead(l *schedLane, s *cephsched.Sched) cephsched.Outcome {
	arms := []string{"D", "DW", "W", "WN", "NW", "C", "CD"}
	arm := arms[s.Rand.IntN(len(arms))]
	e := &stopped{schedEnv: l.open(s, 1)}
	e.suspended()
	var up *schedUpload
	if strings.Contains(arm, "C") {
		up = e.starts("first", s.Rand.IntN(3))
	}
	e.settled()
	d := e.stops(func() *request { return e.writes(0, "W0", op.PutParams{}) })
	if !strings.Contains(arm, "D") {
		d.Dies = new(0)
	}
	aged()
	pass := e.passes("P", false)
	schedReached(e.Until(pass.Actor, cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))), "the pass's fence")
	for _, c := range arm {
		switch c {
		case 'D':
			// Refused where a completion's data is not what the removal read.
			e.Until(d.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op")))
		case 'W':
			w := e.writes(0, "W", op.PutParams{})
			e.Until(w.Actor, more(12+s.Rand.IntN(40)))
		case 'N':
			n := e.deletes(0, "N", meta.NullInstance)
			schedReached(e.Past(n.Actor, cephsched.Sends(cephtap.Calls("bucket_prepare_op"))), "the second removal's prepare")
			if arm == "NW" {
				e.Until(n.Actor, cephsched.Sends(cephtap.Calls("bucket_complete_op")))
			}
		case 'C':
			c := e.completes(0, "C", up)
			schedReached(e.Past(c.Actor, func(st cephsched.Step) bool {
				if !cephsched.Sends(cephtap.Writes, e.on(schedData, e.headOID("")))(st) {
					return false
				}
				h := newHeadStep(st)
				return h.stores && len(h.compares) > 0 // the first try makes a new head
			}), "the completion's head")
			e.Until(c.Actor, more(s.Rand.IntN(40)))
		}
	}
	whole := s.Rand.IntN(4) > 0
	if whole {
		e.Until(pass.Actor, never)
	}
	e.ended()
	var left verdict
	if up == nil && whole {
		// That one pass is enough: the next write finds nothing to give way to.
		next := e.writes(0, "next", op.PutParams{})
		e.ended()
		left.add(errors.Is(next.Err, op.ErrSlowDown), notRepaired, next.Name, "a write after the pass was answered %v", next.Err)
	}
	return e.settles(arm, left...)
}

// settles has two more passes, what the clients of the uploads still there can
// do, and two passes again, and judges the key.
func (e *stopped) settles(arm string, found ...found) cephsched.Outcome {
	for i := range 2 {
		aged()
		e.passes(fmt.Sprint("later", i), false)
		e.ended()
	}
	for i, u := range e.uploads {
		if !e.listed(u) {
			continue
		}
		if !u.done.Done {
			e.lapses(u)
		}
		if e.Rand.IntN(2) == 0 {
			e.completesAgain(fmt.Sprint("retry", i), u)
			e.ended()
		}
		// An abort that itself carries out the removal finds the head it read
		// changed, and answers 500.
		for n := 0; n < 3 && e.listed(u); n++ {
			e.aborts(fmt.Sprint("abort", i, ".", n), u)
			e.ended()
		}
	}
	found = append(found, e.stuck()...)
	for i := range 2 {
		aged()
		e.passes(fmt.Sprint("last", i), false)
		e.ended()
	}
	e.rest(0)
	st := e.state("v1")
	// Where another request carried the removal out, no pass finds what the dead
	// one has pending. The next write does, and has a pass settle it.
	if took := tookLast(e.headSteps(), math.MaxInt); took != nil && !e.passed(took.Who) && len(st.pendingOfDead()) > 0 {
		e.writes(0, "another", op.PutParams{})
		e.ended()
		aged()
		e.passes("after", false)
		e.ended()
		e.rest(0)
		st = e.state("v1")
	}
	if strings.HasPrefix(arm, "o") {
		// A completion that died half way leaves its operation pending in the
		// entry, data that is not listed, or a link not carried out. What mends
		// those asks how old the operation is by the OSD's clock, which the
		// schedule cannot move.
		e.unjudged = []string{removalLeft, recordLeft, entryOther, listedNoData, storedNotListed, logLeft, keyServes}
	}
	out := e.judge(st, append(found, e.passFaults(st)...))
	out.Line = arm + ": " + out.Line
	return out
}

// stuck are the uploads there still are once their clients have done what they
// can.
func (e *stopped) stuck() (out verdict) {
	for _, u := range e.uploads {
		// The entry alone stays where the dead one has an operation pending in it
		// (docs/differences.md, "A pending multipart upload's index entry").
		gone := !u.done.Done && e.lane.site.Object(schedExtra, "", e.metaOID(u.ID)) == nil
		out.add(e.listed(u) && !gone, uploadStuck, u.done.Name, "the upload of %s can be neither completed nor aborted", u.done.Name)
	}
	return out
}

// passFaults are what the passes left or did that they may not. A pass carries
// out a removal on the data it was logged over, and never on a later write's.
func (e *stopped) passFaults(st *keyState) (out verdict) {
	for _, tag := range st.pendingOfDead() {
		out.add(true, removalLeft, nullData, "every pass left the operation of tag %q that its gateway stopped in", tag)
	}
	_, recorded := e.gateways[0].UnlistedRemovalsForTest(context.Background(), e.rec, schedKey(""))
	out.add(recorded, recordLeft, nullData, "the null version's record is left")
	for _, a := range e.asides {
		out.add(a.Done && a.Err != nil && !slices.ContainsFunc(a.may, func(err error) bool { return errors.Is(a.Err, err) }), wrongAnswer, a.Name, "%s was answered %v", a.Name, a.Err)
	}

	head := e.headSteps()
	logged := slices.DeleteFunc(slices.Concat(e.calls("bucket_unlink_instance"), e.calls("bucket_link_olh")), func(st cephsched.Step) bool { return !e.request(st.Who).removes })
	// A completion that recorded its head needs it as it is until the upload is
	// gone. A purge does not wait for that.
	holds := func(h *headStep, at int) bool {
		return h != nil && slices.ContainsFunc(e.uploads, func(u *schedUpload) bool {
			by := h.Who == u.done.Name || slices.ContainsFunc(e.asides, func(a *aside) bool { return a.Name == h.Who && a.again == u })
			return by && !slices.ContainsFunc(e.did(cephsched.Sends(cephtap.Writes, cephtap.Calls("obj_remove"))), func(st cephsched.Step) bool {
				return st.At < at && strings.HasSuffix(st.Op.OID, u.ID+".meta")
			})
		})
	}
	var held *headStep
	for i := range head {
		h := &head[i]
		purge := strings.HasPrefix(h.Who, "U")
		out.add(e.passed(h.Who) && !purge && slices.Contains(h.sets, meta.AttrIDTag) && holds(held, h.At), heldMoved, h.Who, "%s gave the head of %s another write tag, which its upload has recorded", h.Who, held.who())
		switch {
		case h.stores:
			held = h
		case h.takes:
			since := held != nil && slices.ContainsFunc(logged, func(st cephsched.Step) bool { return st.At > held.At && st.At < h.At })
			// Of a clock that is behind, a pass cannot tell that the write is later:
			// it is answered 503, and may be gone. So it may be, whatever its answer,
			// once a link of it was refused and the next has not begun
			// (docs/differences.md, "a write in flight on such a gateway").
			old := held != nil && held.Who == e.behind && (e.request(held.Who).Err != nil || e.betweenLinks(held.Who, h.At))
			out.add(e.passed(h.Who) && held != nil && !since && !old, laterTaken, h.Who, "%s took the data of %s, over which no removal was logged", h.Who, held.who())
			held = nil
		}
	}
	for _, r := range e.requests {
		if r.stores == "" || r.Began == 0 || !r.Done || r.Err != nil {
			continue
		}
		landed := slices.ContainsFunc(head, func(h headStep) bool { return h.stores && h.Who == r.Name })
		moved := slices.ContainsFunc(head, func(h headStep) bool { return (h.stores || h.takes) && h.At > r.Began && h.At <= r.Ended })
		out.add(!landed && !moved, neverLanded, r.Name, "%s was answered 200, and neither its data nor another's change came to the head", r.Name)
	}
	return out
}

// betweenLinks reports whether the last thing that came of who's links before the
// step before is that one was refused: who has put no pending attribute on the
// head for another.
func (e *stopped) betweenLinks(who string, before int) bool {
	refused := 0
	for _, st := range e.Taken() {
		if st.Who == who && st.At < before && st.Refused != "" && cephsched.Sends(cephtap.Calls("bucket_link_olh"))(st) {
			refused = st.At
		}
	}
	return refused > 0 && !slices.ContainsFunc(e.headSteps(), func(h headStep) bool {
		return h.Who == who && h.At > refused && h.At < before &&
			slices.ContainsFunc(h.sets, func(name string) bool { return strings.HasPrefix(name, meta.AttrOLHPendingPrefix) })
	})
}

// passed reports whether who is a pass over the bucket's record.
func (e *stopped) passed(who string) bool {
	return slices.ContainsFunc(e.asides, func(a *aside) bool { return a.Name == who && a.pass })
}

// pendingOfDead are the operations pending on the key's entries that a request
// which died sent.
func (st *keyState) pendingOfDead() (out []string) {
	for _, en := range st.entries {
		for _, p := range en.PendingMap {
			if st.died[p.Tag] {
				out = append(out, p.Tag)
			}
		}
	}
	return out
}

func (h *headStep) who() string {
	if h == nil {
		return "nobody"
	}
	return h.Who
}
