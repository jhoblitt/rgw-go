package driver_test

// V33 schedule family: the first link of a write of the null version against a
// delete that names the null version, over the interleavings the scheduler
// draws. This is the window linkNull exists for -- a suspended bucket's null
// write lands its data on the key's OLH head, so a delete that read that head
// can prepare its removal before the write's link -- and it is the schedule
// V25's review probe P2 drove from that review's scratch. Copied beside the
// driver's specs by hack/olhsched/run.sh, which its README documents.
//
// Three shapes. N1 draws the whole interleaving at random, so its tallies say
// how often the free schedule reaches the window at all. N2 holds the delete
// at its removal's prepare before the write starts, so every schedule enters
// the window with a DEL the write's own head write refuses. N3 is the other
// order: the write's head write and index completion land first and the DEL is
// prepared after them, so its remover read the write's own write tag.
//
// Each runs in five arms, over the two terms the cancel in that link compares
// (the OSD's stamp against the write's mtime, and the gateway's clock against
// that stamp): no stall and no skew, a stall alone, a skew alone, and both.
// The stall is the clock moving on at each of the link's backoffs, which is
// what ages a pending DEL past the shard's tag timeout without an OSD outage.
//
// It runs on a tree with linkNull and on one without, and the two trees'
// tallies are the result: nothing here asserts, beyond the harness's own
// liveness. What a schedule produced is a line in out/<tag>/<tree>-V33N.tsv.

import (
	"context"
	"errors"
	"fmt"
	"math/rand/v2"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

func v33Seeds() uint64 {
	if n, err := strconv.ParseUint(os.Getenv("V33ADV_SEEDS"), 10, 64); err == nil {
		return n
	}
	return 200
}

// v33NullBody is what the racing write sends, v33OldBody what the key already
// holds: the two tell a head that kept the write from one that kept what was
// there, which the null version's own id cannot.
const (
	v33NullBody = "new"
	v33OldBody  = "old"
)

// v33NullKey is the null data's index key.
var v33NullKey = rgwcls.ObjKey{Name: "k"}

// v33PrepareOf takes the index prepare of op mod on the null data entry.
func v33PrepareOf(mod rgwcls.ModifyOp) func(*advGate) bool {
	return func(g *advGate) bool {
		if g == nil || g.kind != "w" {
			return false
		}
		for _, st := range g.steps {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_prepare_op" {
				p := rgwcls.DecodePrepareOp(denc.NewDecoder(x.In))
				return p.Op == mod && p.Key == v33NullKey
			}
		}
		return false
	}
}

// v33CompletesOf takes the index completion of op mod on the null data entry.
// A cancel there is the cancel of a stale removal, since nothing else in these
// schedules cancels on this entry; an add is the write's own completion, which
// lands just after its head write.
func v33CompletesOf(mod rgwcls.ModifyOp) func(*advGate) bool {
	return func(g *advGate) bool {
		if g == nil || g.kind != "w" {
			return false
		}
		for _, st := range g.steps {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_complete_op" {
				c := rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In))
				return c.Op == mod && c.Key == v33NullKey
			}
		}
		return false
	}
}

// v33Env is a suspended bucket whose key holds a named version and null data,
// with every RADOS op of its Store parked by a scheduler.
type v33Env struct {
	c      *fakerados.Cluster
	ac     *advCluster
	s      *driver.Store
	rec    *op.BucketRecord
	sc     *advSched
	gclock atomic.Int64 // the gateway's clock
	skew   atomic.Int64 // how far the cluster's clock runs behind it
	stall  atomic.Int64 // what each of the link's backoffs costs
	shard  string
	olhOID string
	attrs  map[string][]byte
}

func (e *v33Env) now() time.Time    { return time.Unix(0, e.gclock.Load()).UTC() }
func (e *v33Env) osdNow() time.Time { return time.Unix(0, e.gclock.Load()-e.skew.Load()).UTC() }

func (e *v33Env) v(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }

// newV33Env opens the store and writes the fixture with no scheduler in the
// way: a named v1, the bucket suspended, then null data under tag-old.
func newV33Env(ctx context.Context, rel denc.Release, skew, stall time.Duration) *v33Env {
	GinkgoHelper()
	e := &v33Env{}
	e.gclock.Store(time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC).UnixNano())
	e.skew.Store(int64(skew))
	e.stall.Store(int64(stall))
	e.c = newPutCluster()
	e.c.SetClock(e.osdNow)
	e.ac = &advCluster{Cluster: e.c}
	s, err := driver.Open(ctx, e.ac, conf(nil), driver.Options{Release: &rel})
	Expect(err).NotTo(HaveOccurred())
	e.s = s
	driver.SetClock(s, e.now)
	s.SetReshardWaitForTest(0)
	driver.SetCondSleepForTest(s, func(ctx context.Context, _ time.Duration) error {
		if sc := e.ac.sc.Load(); sc != nil {
			sc.announce(ctx, &advGate{kind: "sleep"})
		}
		// The wait's wall-clock: without it no DEL ever reaches the tag
		// timeout and the cancel in the link is unreachable.
		e.gclock.Add(e.stall.Load())
		return ctx.Err()
	})
	e.rec = testBucket(putBucketID, 11)
	e.rec.Info.Flags |= meta.BucketVersioned
	seedShards(e.c, e.rec)
	seedRecordInstance(e.c, e.rec)
	e.shard = indexShardOID(e.rec, "k")
	e.olhOID = olhHeadOID(e.v(""))
	e.attrs = map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(alice, "Alice"))}
	e.put(ctx, "v1", "data-v1")
	e.rec.Info.Flags |= meta.BucketVersionsSuspended
	e.put(ctx, "", v33OldBody)
	e.sc = newAdvSched()
	e.ac.sc.Store(e.sc)
	return e
}

// release lets the actors a recorded schedule left parked run to their ends,
// with no scheduler in the way: one that stayed parked would hold the
// schedule's store and cluster until the run ends.
func (e *v33Env) release() {
	e.ac.sc.Store(nil)
	e.sc.onStep = nil
	e.sc.finish(e.sc.actors...)
}

// put writes version instance through PutObject, as a client does, and fails
// the spec when it does not land: it is the fixture, not the schedule.
func (e *v33Env) put(ctx context.Context, instance, body string) {
	GinkgoHelper()
	_, err := e.s.PutObject(ctx, e.rec, e.v(instance), strings.NewReader(body),
		op.PutParams{Attrs: e.attrs, Size: int64(len(body)), Tag: "tag-" + instance + body})
	Expect(err).NotTo(HaveOccurred(), "the fixture's put of %q", instance)
	settle(e.s)
}

// spawnWrite is the racing null write, whose first link is the subject.
func (e *v33Env) spawnWrite() *advActor {
	return e.sc.spawn("W", func(ctx context.Context) error {
		_, err := e.s.PutObject(ctx, e.rec, e.v(""), strings.NewReader(v33NullBody),
			op.PutParams{Attrs: e.attrs, Size: int64(len(v33NullBody)), Tag: "tag-new"})
		return err
	})
}

// spawnDelete is a delete naming the null version, whose replay removes the
// null data.
func (e *v33Env) spawnDelete() *advActor {
	return e.sc.spawn("D", func(ctx context.Context) error {
		_, err := e.s.DeleteObject(ctx, e.rec, e.v(meta.NullInstance), op.DeleteParams{})
		return err
	})
}

// head is the key's OLH head object as the cluster holds it.
func (e *v33Env) head() *fakerados.Object { return e.c.Object(testDataPool, "", e.olhOID) }

// nullData is the data the OLH head holds for the null version, and "" when it
// holds none: a head with no manifest is an OLH with no data of its own.
func (e *v33Env) nullData() string {
	o := e.head()
	if o == nil {
		return "<no-head>"
	}
	if _, ok := o.Xattrs[meta.AttrManifest]; !ok {
		return ""
	}
	return string(o.Data)
}

// nullListed counts the key's list entries for the null version, and how many
// of them are current.
func (e *v33Env) nullListed() (listed, current int) {
	for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
		if en.Key.Instance == "" && en.Flags&rgwcls.FlagDeleteMarker == 0 {
			listed++
			if en.Flags&rgwcls.FlagCurrent != 0 {
				current++
			}
		}
	}
	return listed, current
}

// nullEntry is the state of the null data's instance entry: whether it is
// there, whether it exists, and the tags of the removals pending on it.
func (e *v33Env) nullEntry() (there, exists bool, dels []string) {
	en, ok := e.c.InstanceEntry(rookIndexPool, "", e.shard, v33NullKey)
	if !ok {
		return false, false, nil
	}
	for _, p := range en.PendingMap {
		if rgwcls.ModifyOp(p.Info.Op) == rgwcls.OpDel {
			dels = append(dels, p.Tag)
		}
	}
	return true, en.Exists, dels
}

// olh is what the OLH head names, and whether it names it removed.
func (e *v33Env) olh() string {
	o := e.head()
	if o == nil {
		return "<no-head>"
	}
	b, ok := o.Xattrs[meta.AttrOLHInfo]
	if !ok {
		return "<no-olh-info>"
	}
	i := meta.DecodeOLHInfo(denc.NewDecoder(b))
	return fmt.Sprintf("%s/removed=%t", advInst(i.Target.Key.Instance), i.Removed)
}

// v33GC counts the entries queued on the 32 gc shards newPutCluster seeds. It
// does not say whose tails they are: matching a queued tail against the
// manifest the OLH head still holds needs the manifest decoded, which this
// family does not do, so "a head in place with its parts retired" is read here
// only as a count one tree reaches and the other does not.
func (e *v33Env) v33GC() int {
	n := 0
	for i := range 32 {
		n += len(e.c.GCEntries(gcPoolName, gcNS, fmt.Sprintf("gc.%d", i)))
	}
	return n
}

// rest brings the key to rest as the next reader does, with the scheduler out
// of the way, and answers what a GET of the key reads.
func (e *v33Env) rest(ctx context.Context) string {
	e.ac.sc.Store(nil)
	e.sc.onStep = nil
	settle(e.s)
	st, err := e.s.StatObject(ctx, e.rec, e.v(""))
	settle(e.s)
	switch {
	case err != nil:
		return "GET=" + advAck(err)
	case !st.Exists:
		return "GET=404"
	case st.DeleteMarker:
		return "GET=marker"
	}
	return fmt.Sprintf("GET=%s/size=%d", advInst(st.Key.Instance), st.Size)
}

// v33Verdicts names what the state the schedule left is, and "-" for a state
// with no fault and nothing to look at. put and del are the two answers.
//
// The faults are V25's invariants read for the null version: a version listed
// over no data, an acknowledged write stored and unlisted, an acknowledged
// delete whose own data stayed, an acknowledged write that no delete removed
// and that is gone, more or fewer than one current entry, and the entry a
// canceled removal can leave with no head and no list entry.
//
// Two are observations, not faults. REFUSED-HEAD-HOLDS-WRITE is the state a
// give-way leaves by design -- the write's bytes in the head, the listing
// still describing the previous write -- and REFUSED-BYTES-LEFT is that state
// once the removal has taken the list entry, where no reader can reach the
// bytes because the OLH names another version.
func (e *v33Env) v33Verdicts(put, del error, get string) string {
	var out []string
	data := e.nullData()
	listed, current := e.nullListed()
	there, _, _ := e.nullEntry()
	switch {
	case listed > 0 && data == "":
		out = append(out, "LISTED-NO-DATA")
	case listed == 0 && data == v33NullBody && put == nil:
		out = append(out, "STORED-NOT-LISTED")
	case listed == 0 && data == v33NullBody:
		out = append(out, "REFUSED-BYTES-LEFT")
	case listed > 0 && data == v33NullBody && put != nil:
		out = append(out, "REFUSED-HEAD-HOLDS-WRITE")
	}
	if del == nil && data == v33OldBody {
		out = append(out, "ACKED-DELETE-KEPT")
	}
	if put == nil && del != nil && data != v33NullBody {
		out = append(out, "ACKED-PUT-LOST")
	}
	if there && data == "" && listed == 0 {
		out = append(out, "ENTRY-STUCK")
	}
	if listed > 0 && current != 1 {
		out = append(out, fmt.Sprintf("CURRENTS=%d", current))
	}
	if data != "" && data != v33OldBody && data != v33NullBody && data != "<no-head>" {
		out = append(out, "DATA-UNKNOWN")
	}
	if strings.HasPrefix(get, "GET=ERR") {
		out = append(out, "GET-ERROR")
	}
	if len(out) == 0 {
		return "-"
	}
	return strings.Join(out, ",")
}

// v33Watch counts what the write did inside its link: the backoffs it waited,
// how many of them it waited with a removal pending, and the cancels it sent.
type v33Watch struct {
	waits, waitsWithDel, cancels int
}

// watch has the scheduler report the write's own ops to w.
func (e *v33Env) watch(write *advActor, w *v33Watch) {
	e.sc.onStep = func(a *advActor, ran *advGate) {
		if a != write || ran == nil {
			return
		}
		if ran.kind == "sleep" {
			w.waits++
			if _, _, dels := e.nullEntry(); len(dels) > 0 {
				w.waitsWithDel++
			}
		}
		if v33CompletesOf(rgwcls.OpCancel)(ran) {
			w.cancels++
		}
	}
}

// v33Entered names where the schedule got to: what it was asked to reach, or
// that the actor ended before it.
func v33Entered(reached bool, what string) string {
	if reached {
		return what
	}
	return "never-reached-" + what
}

// v33Hold runs the write on, with the removal held where it is, until the
// write's link has waited k times or the write has ended: k is how long a
// remover that stopped holds the link up, and k past the link's bound is one
// that never resumes.
func v33Hold(e *v33Env, write *advActor, w *v33Watch, rng *rand.Rand) int {
	k := rng.IntN(10)
	for !write.done {
		if write.gate != nil && write.gate.kind == "sleep" && w.waits > k {
			break
		}
		e.sc.step(write)
	}
	return k
}

// v33Arm is one setting of the two terms the link's cancel compares.
type v33Arm struct {
	name  string
	skew  time.Duration
	stall time.Duration
}

// v33Arms: the stall is 30 s at each of the link's backoffs, which carries a
// pending DEL past the 120 s tag timeout; the skew alone carries it there with
// no stall at all, and also makes a DEL prepared after the write's head write
// look older than it, since the OSD stamps the DEL and the write's mtime is
// the gateway's.
var v33Arms = []v33Arm{
	{"plain", 0, 0},
	{"stalled", 0, 30 * time.Second},
	{"skewed", 130 * time.Second, 0},
	{"stalled-and-skewed", 130 * time.Second, 30 * time.Second},
	{"tiny-skew-stalled", time.Nanosecond, 30 * time.Second},
}

// v33Gap is the time between a remover's prepare and the write's head write,
// which a clock that only moves when the family moves it would otherwise make
// zero -- and the cancel's pick is `Before`, so a zero gap decides it the
// other way than any real gap would.
const v33Gap = time.Millisecond

// v33Run is one schedule's result, as a line and as the verdicts it carries.
//
// N1 draws the whole interleaving. N2 holds the delete at its removal's
// prepare, which is the DEL this link exists to meet: it is stamped before the
// write's head write, so its remover read the head before the write replaced
// its write tag. N3 is the other order, the DEL prepared after that head
// write, whose remover read the write's own tag and is not refused by it.
//
// Both hold the removal there and let it go on again only once the write's
// link has waited k times -- k drawn from 0 to 9, so k past the link's bound
// of 8 is a remover that stopped for good -- and then draw the rest. Without
// that hold the free draw almost never reaches the window: the write has an
// order of magnitude more ops left to send than the delete does, so the
// delete's removal has long completed by the time the link runs.
func v33Run(ctx context.Context, fam string, arm v33Arm, rel denc.Release, seed uint64) (string, []string) {
	e := newV33Env(ctx, rel, arm.skew, arm.stall)
	rng := rand.New(rand.NewPCG(seed, 3301))
	var w v33Watch
	var write, del *advActor
	entered, k := "free", -1
	switch fam {
	case "N1":
		write = e.spawnWrite()
		del = e.spawnDelete()
		e.watch(write, &w)
	case "N2":
		del = e.spawnDelete()
		entered = v33Entered(e.sc.past(del, v33PrepareOf(rgwcls.OpDel)), "del-prepared")
		e.gclock.Add(int64(v33Gap))
		write = e.spawnWrite()
		e.watch(write, &w)
		k = v33Hold(e, write, &w, rng)
	case "N3":
		write = e.spawnWrite()
		e.watch(write, &w)
		entered = v33Entered(e.sc.past(write, v33CompletesOf(rgwcls.OpAdd)), "write-completed")
		e.gclock.Add(int64(v33Gap))
		del = e.spawnDelete()
		if !e.sc.past(del, v33PrepareOf(rgwcls.OpDel)) {
			entered += ",del-ended-before-its-prepare"
		}
		k = v33Hold(e, write, &w, rng)
	}
	e.sc.random(rng)
	steps := len(e.sc.trace)
	get := e.rest(ctx)
	listed, _ := e.nullListed()
	there, exists, dels := e.nullEntry()
	verdicts := e.v33Verdicts(write.err, del.err, get)
	line := fmt.Sprintf("%s\t%s\t%s\tseed=%d\tk=%d\tsteps=%d\tentered=%s\tput=%s del=%s\twaits=%d/%d\tcancels=%d\tdata=%q\tlisted=%d\tentry[there=%t,exists=%t,dels=%v]\tolh=%s\tgc=%d\t%s\t%s",
		fam, arm.name, rel, seed, k, steps, entered, v33Ack(write.err), v33Ack(del.err),
		w.waitsWithDel, w.waits, w.cancels, e.nullData(), listed, there, exists, dels, e.olh(), e.v33GC(), get, verdicts)
	return line, strings.Split(verdicts, ",")
}

var _ = Describe("V33ADV the first link of a write of the null version", func() {
	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		for _, arm := range v33Arms {
			for _, fam := range []string{"N1", "N2", "N3"} {
				It(fmt.Sprintf("%s %s on %s", fam, arm.name, rel), func(ctx SpecContext) {
					tally := map[string]int{}
					for seed := range v33Seeds() {
						line, verdicts := v33Run(ctx, fam, arm, rel, seed)
						advOut("V33N", line)
						for _, v := range verdicts {
							if v != "-" {
								tally[v]++
							}
						}
					}
					advOut("V33N", fmt.Sprintf("%s-total\t%s\t%s\ttree=%s\tseeds=%d\tverdicts=%v",
						fam, arm.name, rel, advTree(), v33Seeds(), tally))
				})
			}
		}
	}
})

// v33Ack is advAck with the answers this family turns on named: the link's
// give-way (SlowDown), and a delete that found nothing.
func v33Ack(err error) string {
	switch {
	case err == nil:
		return "OK"
	case errors.Is(err, op.ErrSlowDown):
		return "SLOWDOWN"
	case errors.Is(err, op.ErrNoSuchKey):
		return "NOSUCHKEY"
	}
	return advAck(err)
}
