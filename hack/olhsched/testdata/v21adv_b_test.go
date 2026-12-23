package driver_test

// V21 adversarial harness, part B: a step scheduler over the fakerados
// emulator, an emulator-level model of radosgw's update_olh, and the
// scripted and random interleavings of deletes, attr writes, relists and
// replays. Copied beside the driver's specs by hack/olhsched/run.sh, which
// its README documents.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math/rand/v2"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/acl"
	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/objectlock"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// ---- the scheduler ----

type advActorKey struct{}

// advGate is where an actor is parked: before a RADOS op, or a backoff.
type advGate struct {
	kind  string // "r", "w", "sleep"
	pool  string
	oid   string
	steps []radosclient.Step
}

func (g *advGate) String() string {
	if g == nil {
		return "start"
	}
	var m []string
	for _, st := range g.steps {
		if x, ok := st.(*radosclient.ExecStep); ok {
			m = append(m, x.Method)
		}
	}
	return fmt.Sprintf("%s %s %v", g.kind, g.oid, m)
}

type advActor struct {
	name    string
	grant   chan struct{}
	gate    *advGate
	started bool
	done    bool
	err     error
	n       int
}

type advEvent struct {
	a    *advActor
	g    *advGate
	done bool
}

// advSched runs actors one RADOS op at a time: each actor parks before every
// op its goroutine sends, and step lets one actor run to its next op.
type advSched struct {
	events chan advEvent
	actors []*advActor
	trace  []string
	// onStep, when set, runs after each step with the op the step ran.
	onStep func(a *advActor, ran *advGate)
}

func newAdvSched() *advSched { return &advSched{events: make(chan advEvent)} }

func (sc *advSched) announce(ctx context.Context, g *advGate) {
	a, _ := ctx.Value(advActorKey{}).(*advActor)
	if a == nil {
		return
	}
	sc.events <- advEvent{a: a, g: g}
	<-a.grant
}

func (sc *advSched) spawn(name string, fn func(ctx context.Context) error) *advActor {
	a := &advActor{name: name, grant: make(chan struct{})}
	sc.actors = append(sc.actors, a)
	ctx := context.WithValue(context.Background(), advActorKey{}, a)
	go func() {
		defer GinkgoRecover()
		<-a.grant
		a.err = fn(ctx)
		sc.events <- advEvent{a: a, done: true}
	}()
	return a
}

// step lets a run its parked op and on to its next gate, or its end.
func (sc *advSched) step(a *advActor) {
	if a.done {
		return
	}
	ran, first := a.gate, !a.started
	a.started = true
	a.grant <- struct{}{}
	select {
	case ev := <-sc.events:
		if ev.a != a {
			panic(fmt.Sprintf("actor %s moved while %s was stepped", ev.a.name, a.name))
		}
		a.n++
		if ev.done {
			a.done, a.gate = true, nil
		} else {
			a.gate = ev.g
		}
	case <-time.After(30 * time.Second):
		panic(fmt.Sprintf("actor %s stuck after %s; trace %v", a.name, a.gate, sc.trace))
	}
	sc.trace = append(sc.trace, a.name)
	if sc.onStep != nil && !first {
		sc.onStep(a, ran)
	}
}

// until runs a until it is parked before an op pred takes, and reports
// whether it is; false when a ended first.
func (sc *advSched) until(a *advActor, pred func(*advGate) bool) bool {
	for {
		if a.done {
			return false
		}
		if a.started && pred(a.gate) {
			return true
		}
		sc.step(a)
	}
}

// past runs a until the op pred takes has run.
func (sc *advSched) past(a *advActor, pred func(*advGate) bool) bool {
	if !sc.until(a, pred) {
		return false
	}
	sc.step(a)
	return true
}

func (sc *advSched) finish(as ...*advActor) {
	for _, a := range as {
		for !a.done {
			sc.step(a)
		}
	}
}

// random steps a random live actor until every one has ended.
func (sc *advSched) random(r *rand.Rand) {
	for {
		// A schedule that never ends is a livelock: none of these families
		// needs a hundredth of this.
		if len(sc.trace) > 2000000 {
			panic(fmt.Sprintf("no end after %d steps; last actors %v", len(sc.trace), sc.trace[len(sc.trace)-40:]))
		}
		var live []*advActor
		for _, a := range sc.actors {
			if !a.done {
				live = append(live, a)
			}
		}
		if len(live) == 0 {
			return
		}
		sc.step(live[r.IntN(len(live))])
	}
}

func gCalls(method string) func(*advGate) bool {
	return func(g *advGate) bool { return g != nil && callsMethod(g.steps, method) }
}

// gInit takes an OLH init's op.
func gInit(g *advGate) bool {
	return g != nil && g.kind == "w" && initsOLHSteps(g.steps) && !writesDataSteps(g.steps)
}

// gRemoves takes the removal of the object oid.
func gRemoves(oid string) func(*advGate) bool {
	return func(g *advGate) bool {
		return g != nil && g.kind == "w" && g.oid == oid && (callsMethod(g.steps, "obj_remove") || slices.ContainsFunc(g.steps, func(st radosclient.Step) bool {
			_, ok := st.(*radosclient.RemoveStep)
			return ok
		}))
	}
}

// gApply takes a replay's head op, which sets olh.ver.
func gApply(g *advGate) bool {
	return g != nil && g.kind == "w" && slices.ContainsFunc(g.steps, func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.SetXattrStep)
		return ok && x.Name == meta.AttrOLHVer
	})
}

// ---- the gated cluster ----

type advCluster struct {
	*fakerados.Cluster
	sc atomic.Pointer[advSched]
	// abandon, when set, is asked of each gated write once its actor has
	// been let through: true leaves the write unsent, hands it to late, and
	// answers its caller as goceph's asynchronous modes answer a call whose
	// context ended in flight, with the context's error and the operation
	// left to librados (re-run 4). Set and read only while the scheduler
	// has the actor parked.
	abandon func(ctx context.Context, g *advGate) bool
	// late holds the abandoned writes, each to be landed by its func, once:
	// a second call answers the first landing's error.
	late []func() error
	// ordered (re-run 5) lands each abandoned write that has not landed yet
	// before any later write the same Store sends to the same object, as
	// librados applies one client's operations on one object in submission
	// order. Off, an abandoned write lands only when its func is called.
	ordered bool
	lateMu  sync.Mutex
	lateOID []string
	// stall (re-run 5), when set, is asked of each gated read and write
	// once its actor has been let through: true holds the call until its
	// context ends, as goceph's asynchronous modes answer a call that never
	// returns, and then answers the context's error, a write being left to
	// land later (late). A call whose context has not ended after
	// advStallMax goes on as sent, and is counted in stallUnended.
	stall        func(ctx context.Context, g *advGate) bool
	stallUnended int
	stallEnded   int
	// ungated, when set, is asked of each read before its actor parks: true
	// sends it at once. A request reads some objects from several goroutines
	// together, a quota check's index headers among them, where the scheduler
	// takes one op of an actor at a time (V43).
	ungated func(oid string) bool
}

// advStallMax is how long a stalled call waits for its context to end
// before the harness lets it through and counts it unended.
const advStallMax = 2 * time.Second

// queueLate hands an abandoned write to late, landing at most once.
func (c *advCluster) queueLate(pool radosclient.Pool, oid string, o *radosclient.WriteOp, flags radosclient.OpFlags) {
	var once sync.Once
	var lerr error
	c.lateMu.Lock()
	c.late = append(c.late, func() error {
		once.Do(func() { _, lerr = pool.Write(context.Background(), oid, o, flags) })
		return lerr
	})
	c.lateOID = append(c.lateOID, oid)
	c.lateMu.Unlock()
}

// landBefore lands, in order, the abandoned writes to oid, when ordered.
func (c *advCluster) landBefore(oid string) {
	if !c.ordered {
		return
	}
	c.lateMu.Lock()
	var due []func() error
	for i, o := range c.lateOID {
		if o == oid {
			due = append(due, c.late[i])
		}
	}
	c.lateMu.Unlock()
	for _, f := range due {
		_ = f()
	}
}

// stalled holds a call c.stall took until ctx ends, or advStallMax.
func (c *advCluster) stalled(ctx context.Context) error {
	select {
	case <-ctx.Done():
		c.stallEnded++
		return ctx.Err()
	case <-time.After(advStallMax):
		c.stallUnended++
		return nil
	}
}

func (c *advCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &advPool{Pool: p, c: c, name: pool}, nil
}

type advPool struct {
	radosclient.Pool
	c    *advCluster
	name string
}

func (p *advPool) WithLocator(l string) radosclient.Pool {
	return &advPool{Pool: p.Pool.WithLocator(l), c: p.c, name: p.name}
}

// advReadsBeside reports whether the read under way is the one a removal of the
// null version sends beside its head op (indexOp.readBack): an actor has one
// gate at a time, and the head op's is the one scheduled.
func advReadsBeside() bool {
	var pcs [32]uintptr
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs[:])])
	for {
		f, more := frames.Next()
		if strings.HasSuffix(f.Function, ".(*indexOp).readBack") {
			return true
		}
		if !more {
			return false
		}
	}
}

func (p *advPool) Read(ctx context.Context, oid string, o *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	if sc := p.c.sc.Load(); sc != nil && (p.c.ungated == nil || !p.c.ungated(oid)) && !advReadsBeside() {
		g := &advGate{kind: "r", pool: p.name, oid: oid, steps: o.Steps()}
		sc.announce(ctx, g)
		if st := p.c.stall; st != nil && st(ctx, g) {
			if err := p.c.stalled(ctx); err != nil {
				return 0, err
			}
		}
	}
	return p.Pool.Read(ctx, oid, o, flags)
}

func (p *advPool) Write(ctx context.Context, oid string, o *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	if sc := p.c.sc.Load(); sc != nil {
		g := &advGate{kind: "w", pool: p.name, oid: oid, steps: o.Steps()}
		sc.announce(ctx, g)
		if ab := p.c.abandon; ab != nil && ab(ctx, g) {
			p.c.queueLate(p.Pool, oid, o, flags)
			return 0, context.DeadlineExceeded
		}
		if st := p.c.stall; st != nil && st(ctx, g) {
			if err := p.c.stalled(ctx); err != nil {
				p.c.queueLate(p.Pool, oid, o, flags)
				return 0, err
			}
		}
	}
	p.c.landBefore(oid)
	ver, err := p.Pool.Write(ctx, oid, o, flags)
	if v22LibradosVersions.Load() {
		// V22 re-run: librados reports the OSD's last_user_version on a failed
		// write too; the go-ceph wrapper reports 0. Approximate the former by
		// the last version this pool answered for oid.
		key := p.name + "/" + oid
		v22LastVer.mu.Lock()
		if err == nil {
			if ver > v22LastVer.m[key] {
				v22LastVer.m[key] = ver
			}
		} else if ver == 0 {
			ver = v22LastVer.m[key]
		}
		v22LastVer.mu.Unlock()
	}
	return ver, err
}

// v22RgwENOENTCompletes makes the radosgw model complete an ENOENT removal
// as delete_obj does, where the V21 model cancels it.
var v22RgwENOENTCompletes atomic.Bool

// v22LibradosVersions makes advPool answer a failed write with the last
// version it answered for the object, as librados answers last_user_version.
var v22LibradosVersions atomic.Bool

var v22LastVer = struct {
	mu sync.Mutex
	m  map[string]uint64
}{m: map[string]uint64{}}

// ---- the environment ----

type advEnv struct {
	c      *fakerados.Cluster
	ac     *advCluster
	s      *driver.Store
	rec    *op.BucketRecord
	clock  atomic.Int64
	shard  string
	olhOID string
	rel    denc.Release
	sc     *advSched
	known  []string
	delSeq atomic.Int64
}

func (e *advEnv) now() time.Time { return time.Unix(0, e.clock.Load()).UTC() }

func newAdvEnv(ctx context.Context, rel denc.Release) *advEnv {
	GinkgoHelper()
	e := &advEnv{rel: rel}
	e.clock.Store(time.Date(2026, 10, 23, 12, 0, 0, 0, time.UTC).UnixNano())
	e.c = newPutCluster()
	e.c.SetClock(e.now)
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
		// As sleepCtx answers a context that ended during the wait.
		return ctx.Err()
	})
	e.rec = testBucket(putBucketID, 11)
	e.rec.Info.Flags |= meta.BucketVersioned
	seedShards(e.c, e.rec)
	seedRecordInstance(e.c, e.rec)
	e.shard = indexShardOID(e.rec, "k")
	e.olhOID = olhHeadOID(meta.ObjKey{Name: "k"})
	e.sc = newAdvSched()
	e.ac.sc.Store(e.sc)
	return e
}

func (e *advEnv) v(instance string) meta.ObjKey { return meta.ObjKey{Name: "k", Instance: instance} }

// write is a versioned write of version instance up to its link.
func (e *advEnv) write(ctx context.Context, instance string) meta.ObjKey {
	GinkgoHelper()
	v := e.v(instance)
	x := e.s.NewIndexOpForTest(e.rec, v, "go-tag-"+instance)
	x.SetBILogFlagsForTest(rgwcls.BILogFlagVersionedOp)
	Expect(x.Prepare(ctx, rgwcls.OpAdd)).To(Succeed())
	ver := writeInstanceHead(ctx, e.c, v)
	Expect(x.CompleteSync(ctx, rgwcls.EntryVer{Pool: e.c.PoolID(testDataPool), Epoch: ver}, versionMeta(v))).To(Succeed())
	if !slices.Contains(e.known, instance) {
		e.known = append(e.known, instance)
	}
	return v
}

func (e *advEnv) put(ctx context.Context, instance string) {
	GinkgoHelper()
	Expect(e.s.SetOLHForTest(ctx, e.rec, e.write(ctx, instance), driver.OLHLink{})).To(Succeed())
}

func (e *advEnv) settle() {
	for i := 0; i < 5000 && e.s.PendingCompletionsForTest() != 0; i++ {
		time.Sleep(time.Millisecond)
	}
}

// release lets the actors a recorded schedule left parked run to their ends,
// as v33Env.release does.
func (e *advEnv) release() {
	e.ac.sc.Store(nil)
	e.sc.onStep = nil
	e.sc.finish(e.sc.actors...)
}

func (e *advEnv) head(ctx context.Context, instance string) (*op.ObjectState, error) {
	return e.s.ReadOLHHeadForTest(ctx, e.rec, e.v(instance))
}

// attrWrite is an attr-only write of version instance, which gives its head
// a fresh write tag: an ACL, or with hold a legal hold ON.
func (e *advEnv) attrWrite(ctx context.Context, instance string, hold bool) error {
	st, err := e.head(ctx, instance)
	if err != nil {
		return err
	}
	if !st.Exists {
		return op.ErrNoSuchKey
	}
	set := map[string][]byte{meta.AttrACL: encode(acl.DefaultPolicy(meta.UserOwner(meta.UserID{ID: "carol"}), "Carol"))}
	if hold {
		set = map[string][]byte{meta.AttrObjectLegalHold: objectlock.EncodeLegalHold(meta.ObjectLegalHold{Status: "ON"})}
	}
	if err := e.s.SetObjectAttrs(ctx, st, set, nil); err != nil {
		return err
	}
	e.settle()
	return nil
}

func (e *advEnv) del(ctx context.Context, instance string, p op.DeleteParams) error {
	_, err := e.s.DeleteObject(ctx, e.rec, e.v(instance), p)
	return err
}

var errAdvLocked = errors.New("AccessDenied: forbidden by object lock")

// guardedDelete is a delete held to the version as read, as a delete on an
// object-lock bucket and lifecycle send it: the version read, its lock
// checked when lock is set, then DeleteObject with Expect, tried again up to
// retries times on ConcurrentModification, as deleteUnderLock does.
func (e *advEnv) guardedDelete(ctx context.Context, instance string, retries int, lock bool) error {
	var lost error
	for range retries + 1 {
		at := instance
		if at == meta.NullInstance {
			at = ""
		}
		st, err := e.head(ctx, at)
		if err != nil {
			return err
		}
		if lock && st.Exists && objectlock.VerifyDelete(st.Attrs, e.now(), false, false) != nil {
			return errAdvLocked
		}
		err = e.del(ctx, instance, op.DeleteParams{Expect: st})
		if !errors.Is(err, op.ErrConcurrentModification) {
			return err
		}
		lost = err
	}
	return lost
}

func advAck(err error) string {
	switch {
	case err == nil:
		return "OK"
	case errors.Is(err, errAdvLocked):
		return "LOCKED"
	case errors.Is(err, op.ErrConcurrentModification):
		return "CONFLICT"
	case errors.Is(err, op.ErrNoSuchKey):
		return "NOSUCHKEY"
	case errors.Is(err, op.ErrPreconditionFailed):
		return "PRECOND"
	}
	msg := strings.ReplaceAll(err.Error(), "\t", " ")
	if errors.Is(err, radosclient.ErrNotFound) {
		msg = "ENOENT: " + msg
	}
	if len(msg) > 160 {
		msg = msg[:160] + "..."
	}
	return "ERR(" + msg + ")"
}

type advVer struct {
	head, inst, list, cur bool
	data                  string
	hold                  bool
}

func (e *advEnv) ver(instance string) advVer {
	var v advVer
	if o := e.c.Object(testDataPool, "", instanceHeadOID(e.v(instance))); o != nil {
		v.head, v.data = true, string(o.Data)
		_, v.hold = o.Xattrs[meta.AttrObjectLegalHold]
	}
	_, v.inst = e.c.InstanceEntry(rookIndexPool, "", e.shard, rgwcls.ObjKey{Name: "k", Instance: instance})
	for _, en := range e.c.ListEntries(rookIndexPool, "", e.shard, "k") {
		if en.Key.Instance == instance && en.Flags&rgwcls.FlagDeleteMarker == 0 {
			v.list, v.cur = true, en.Flags&rgwcls.FlagCurrent != 0
		}
	}
	return v
}

// olh is the OLH head's target: its instance, whether it is a delete marker,
// and "ok", or what the head lacks.
func (e *advEnv) olh() (target string, removed bool, state string) {
	o := e.c.Object(testDataPool, "", e.olhOID)
	if o == nil {
		return "", false, "no-olh-head"
	}
	b, ok := o.Xattrs[meta.AttrOLHInfo]
	if !ok {
		return "", false, "no-olh-info"
	}
	info := meta.DecodeOLHInfo(denc.NewDecoder(b))
	return info.Target.Key.Instance, info.Removed, "ok"
}

// classify is what is left of named version x: KEPT, whole and listed; GONE,
// nothing left and the OLH not naming it; or BROKEN, with what is left.
func (e *advEnv) classify(x string) string {
	v := e.ver(x)
	target, removed, st := e.olh()
	named := st == "ok" && !removed && target == x
	switch {
	case v.head && v.inst && v.list:
		return "KEPT"
	case !v.head && !v.inst && !v.list && !named:
		return "GONE"
	}
	return fmt.Sprintf("BROKEN[head=%t,inst=%t,list=%t,olh-names-it=%t]", v.head, v.inst, v.list, named)
}

// invariants are the faults of k's state at rest, over the named versions
// the environment wrote: "-" for none.
func (e *advEnv) invariants() string {
	var out []string
	target, removed, st := e.olh()
	list := e.c.ListEntries(rookIndexPool, "", e.shard, "k")
	currents, entries := 0, 0
	for _, en := range list {
		if en.Flags&rgwcls.FlagCurrent != 0 {
			currents++
		}
	}
	for _, x := range e.known {
		v := e.ver(x)
		if v.inst {
			entries++
		}
		switch {
		case v.list && (!v.head || !v.inst):
			out = append(out, "LISTED-NOT-STORED("+x+")")
		case !v.list && (v.head || v.inst):
			out = append(out, "STORED-NOT-LISTED("+x+")")
		}
	}
	if len(list) > 0 && st != "ok" {
		out = append(out, "VERSIONS-WITHOUT-OLH("+st+")")
	}
	if st == "ok" && !removed && target != "" {
		if v := e.ver(target); !v.head || !v.inst || !v.list {
			out = append(out, "OLH-NAMES-MISSING("+target+")")
		}
	}
	if len(list) > 0 && currents != 1 {
		out = append(out, fmt.Sprintf("CURRENT-FLAGS=%d", currents))
	}
	if o := e.c.Object(testDataPool, "", e.olhOID); o != nil {
		for name := range o.Xattrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
				out = append(out, "PENDING-ATTR")
				break
			}
		}
	}
	if oe, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k"); ok && len(oe.PendingLog) > 0 {
		out = append(out, "PENDING-LOG")
	}
	hdr := e.c.Header(rookIndexPool, "", e.shard)
	if n := hdr.Stats[rgwcls.CategoryMain].NumEntries; n != uint64(entries) {
		out = append(out, fmt.Sprintf("STATS(header=%d,instance-entries=%d)", n, entries))
	}
	if len(out) == 0 {
		return "-"
	}
	slices.Sort(out)
	return strings.Join(out, ";")
}

// rest brings k to rest as the next reader would: the completions land, and
// a GET of k follows its OLH, replaying what is pending. It answers the
// instance the GET read, or its error.
func (e *advEnv) rest(ctx context.Context) string {
	e.ac.sc.Store(nil)
	e.settle()
	_ = e.s.UpdateOLH(ctx, e.rec, e.v(""))
	st, err := e.s.StatObject(ctx, e.rec, e.v(""))
	e.settle()
	switch {
	case err != nil:
		return "GET=" + advAck(err)
	case !st.Exists:
		return "GET=404"
	}
	return "GET=" + advInst(st.Key.Instance)
}

// probePut is a new versioned write of k after the state came to rest, as the
// next PutObject of the key links it: OK, or the link's error, and what a GET
// of k then reads.
func (e *advEnv) probePut(ctx context.Context) string {
	GinkgoHelper()
	v := e.write(ctx, "v9")
	err := e.s.SetOLHForTest(ctx, e.rec, v, driver.OLHLink{})
	e.settle()
	if err != nil {
		e.known = slices.DeleteFunc(e.known, func(x string) bool { return x == "v9" })
		return "next-PUT=" + advAck(err)
	}
	st, gerr := e.s.StatObject(ctx, e.rec, e.v(""))
	switch {
	case gerr != nil:
		return "next-PUT=OK,then-GET=" + advAck(gerr)
	case !st.Exists:
		return "next-PUT=OK,then-GET=404"
	}
	return "next-PUT=OK,then-GET=" + advInst(st.Key.Instance)
}

func (e *advEnv) logString() string {
	oe, ok := e.c.OLHEntry(rookIndexPool, "", e.shard, "k")
	if !ok {
		return "(no olh entry)"
	}
	return advLogString(oe.PendingLog)
}

// ---- radosgw's update_olh, on the emulator ----

func advErrno(n syscall.Errno, what string) error {
	return &radosclient.Error{Errno: int32(n), Op: what}
}

// gate parks the actor of ctx before a model op on oid.
func (e *advEnv) gate(ctx context.Context, kind, pool, oid string, steps []radosclient.Step) {
	if sc := e.ac.sc.Load(); sc != nil {
		sc.announce(ctx, &advGate{kind: kind, pool: pool, oid: oid, steps: steps})
	}
}

func (e *advEnv) rgwShardWrite(ctx context.Context, call func(w *radosclient.WriteOp)) error {
	p, err := e.c.Pool(ctx, rookIndexPool, "")
	if err != nil {
		return err
	}
	w := radosclient.NewWriteOp()
	w.AssertExists()
	rgwcls.GuardBucketResharding(w, e.rel)
	call(w)
	e.gate(ctx, "w", rookIndexPool, e.shard, w.Steps())
	_, err = p.Write(ctx, e.shard, w, radosclient.OpFlagNone)
	return err
}

// rgwDeleteObj is apply_olh_log's delete_obj of a version: the DEL prepare,
// the head's removal under the write tag as read, and the DEL completion;
// ENOENT for a version with no head. The null version's data is on the key's
// OLH head, whose removal keeps the OLH attrs and compares nothing, as
// delete_obj's compares nothing at v19.2.7 and v20.2.4
// (https://github.com/ceph/ceph/blob/v19.2.7/src/rgw/driver/rados/rgw_rados.cc#L6049-L6057).
func (e *advEnv) rgwDeleteObj(ctx context.Context, key rgwcls.ObjKey) error {
	null := key.Instance == "" || key.Instance == meta.NullInstance
	oid := e.olhOID
	if !null {
		oid = instanceHeadOID(meta.ObjKey{Name: key.Name, Instance: key.Instance})
	}
	data, err := e.c.Pool(ctx, testDataPool, "")
	if err != nil {
		return err
	}
	e.gate(ctx, "r", testDataPool, oid, nil)
	o := e.c.Object(testDataPool, "", oid)
	if o == nil {
		return advErrno(syscall.ENOENT, "stat "+oid)
	}
	tagAsRead, hadTag := o.Xattrs[meta.AttrIDTag]
	tagAsRead = slices.Clone(tagAsRead)
	tag := fmt.Sprintf("rgw-del-%d", e.delSeq.Add(1))
	p := rgwcls.PrepareOp{Op: rgwcls.OpDel, Key: key, Tag: tag}
	if err := e.rgwShardWrite(ctx, func(w *radosclient.WriteOp) { rgwcls.BucketPrepareOp(w, p, e.rel) }); err != nil {
		return err
	}
	w := radosclient.NewWriteOp()
	switch {
	case null:
		rgwcls.ObjRemove(w, []string{meta.AttrOLHPrefix}, e.rel)
	case hadTag:
		w.CmpXattr(meta.AttrIDTag, radosclient.CmpEQ, tagAsRead)
		w.Remove()
	default:
		w.Remove()
	}
	e.gate(ctx, "w", testDataPool, oid, w.Steps())
	ver, err := data.Write(ctx, oid, w, radosclient.OpFlagNone)
	if err != nil && errors.Is(err, radosclient.ErrNotFound) && v22RgwENOENTCompletes.Load() {
		// delete_obj completes an ENOENT removal at the version
		// rgw_rados_operate reports, librados's last_user_version, which is at
		// least the removal that took the head (rgw_rados.cc v19.2.7 6094-6099).
		err, ver = nil, o.Version+1
	}
	if err != nil {
		c := rgwcls.CompleteOp{Op: rgwcls.OpCancel, Key: key, Tag: tag}
		_ = e.rgwShardWrite(ctx, func(w *radosclient.WriteOp) { rgwcls.BucketCompleteOp(w, c, e.rel) })
		return err
	}
	c := rgwcls.CompleteOp{
		Op: rgwcls.OpDel, Key: key, Ver: rgwcls.EntryVer{Pool: e.c.PoolID(testDataPool), Epoch: ver},
		Meta: rgwcls.DirEntryMeta{Category: rgwcls.CategoryMain}, Tag: tag, BILogFlags: rgwcls.BILogFlagVersionedOp,
	}
	return e.rgwShardWrite(ctx, func(w *radosclient.WriteOp) { rgwcls.BucketCompleteOp(w, c, e.rel) })
}

// rgwApply is apply_olh_log at v19.2.7 and v20.2.4
// (rgw_rados.cc 8409-8566, 9155-9312): every REMOVE_INSTANCE removed, then
// the head op, taken when the log's last epoch is at or above the stored
// olh.ver, then the clear or the trim.
func (e *advEnv) rgwApply(ctx context.Context, head *op.ObjectState, log map[uint64][]rgwcls.OLHLogEntry) (uint64, error) {
	if len(log) == 0 {
		return 0, nil
	}
	epochs := slices.Sorted(maps.Keys(log))
	last := epochs[len(epochs)-1]
	linkEpoch := parseVer(head.Attrs[meta.AttrOLHVer])
	var cur rgwcls.ObjKey
	var dm, link, remove bool
	if b, ok := head.Attrs[meta.AttrOLHInfo]; ok {
		info := meta.DecodeOLHInfo(denc.NewDecoder(b))
		cur, dm = rgwcls.ObjKey{Name: info.Target.Key.Name, Instance: info.Target.Key.Instance}, info.Removed
	}
	var removals []rgwcls.ObjKey
	var pending []string
	for _, epoch := range epochs {
		for _, en := range log[epoch] {
			switch en.Op {
			case rgwcls.OLHOpRemoveInstance:
				removals = append(removals, en.Key)
			case rgwcls.OLHOpLinkOLH:
				if linkEpoch < epoch || cur.Instance == "" || cur.Instance > en.Key.Instance {
					link, remove = true, false
					cur, dm = en.Key, en.DeleteMarker
				}
			case rgwcls.OLHOpUnlinkOLH:
				remove, link = true, false
			}
			pending = append(pending, meta.AttrOLHPendingPrefix+en.OpTag)
		}
	}
	for _, k := range removals {
		if err := e.rgwDeleteObj(ctx, k); err != nil && !errors.Is(err, radosclient.ErrNotFound) {
			return 0, err
		}
	}
	data, err := e.c.Pool(ctx, testDataPool, "")
	if err != nil {
		return 0, err
	}
	w := radosclient.NewWriteOp()
	w.SetXattr(meta.AttrOLHVer, []byte(strconv.FormatUint(last, 10)))
	e.gate(ctx, "w", testDataPool, e.olhOID, w.Steps())
	o := e.c.Object(testDataPool, "", e.olhOID)
	if o == nil {
		return 0, advErrno(syscall.ENOENT, "write "+e.olhOID)
	}
	stored := slices.Clone(o.Xattrs[meta.AttrOLHVer])
	if last < parseVer(stored) {
		return 0, advErrno(syscall.ECANCELED, "write "+e.olhOID)
	}
	w = radosclient.NewWriteOp()
	w.CmpXattr(meta.AttrOLHIDTag, radosclient.CmpEQ, head.Attrs[meta.AttrOLHIDTag])
	w.CmpXattr(meta.AttrOLHVer, radosclient.CmpEQ, stored)
	w.SetXattr(meta.AttrOLHVer, []byte(strconv.FormatUint(last, 10)))
	w.SetMtime(head.Mtime)
	for _, name := range pending {
		w.RmXattr(name)
	}
	if link {
		info := meta.OLHInfo{Target: meta.Obj{Bucket: e.rec.Info.Bucket, Key: meta.ObjKey{Name: cur.Name, Instance: cur.Instance}}, Removed: dm}
		w.SetXattr(meta.AttrOLHInfo, encodeAt(info, e.rel))
	}
	if _, err := data.Write(ctx, e.olhOID, w, radosclient.OpFlagNone); err != nil {
		return 0, err
	}
	tag := string(head.Attrs[meta.AttrOLHIDTag])
	if remove {
		// clear_olh (rgw_rados.cc 8583-8634): no pending attr here is past
		// its timeout, the clock standing still.
		rm := radosclient.NewWriteOp()
		rm.CmpXattr(meta.AttrOLHIDTag, radosclient.CmpEQ, head.Attrs[meta.AttrOLHIDTag])
		rm.CmpXattr(meta.AttrOLHVer, radosclient.CmpEQ, []byte(strconv.FormatUint(last, 10)))
		rgwcls.ObjCheckAttrsPrefix(rm, meta.AttrOLHPendingPrefix, true, e.rel)
		rm.Remove()
		e.gate(ctx, "w", testDataPool, e.olhOID, rm.Steps())
		if _, err := data.Write(ctx, e.olhOID, rm, radosclient.OpFlagNone); errors.Is(err, radosclient.ErrCanceled) {
			return last, nil
		}
		c := rgwcls.ClearOLHOp{Key: rgwcls.ObjKey{Name: "k"}, OLHTag: tag}
		if err := e.rgwShardWrite(ctx, func(w *radosclient.WriteOp) { rgwcls.ClearOLH(w, c, e.rel) }); err != nil && !errors.Is(err, radosclient.ErrCanceled) {
			return last, err
		}
		return last, nil
	}
	t := rgwcls.TrimOLHLogOp{OLH: rgwcls.ObjKey{Name: "k"}, Ver: last, OLHTag: tag}
	if err := e.rgwShardWrite(ctx, func(w *radosclient.WriteOp) { rgwcls.TrimOLHLog(w, t, e.rel) }); err != nil && !errors.Is(err, radosclient.ErrCanceled) {
		return last, err
	}
	return last, nil
}

// rgwUpdateOLH is update_olh (rgw_rados.cc 8639-8667, 9385-9413): the head
// read without following, then each page of the log applied from marker 0.
func (e *advEnv) rgwUpdateOLH(ctx context.Context) error {
	e.gate(ctx, "r", testDataPool, e.olhOID, nil)
	head, err := e.s.ReadOLHHeadForTest(context.WithoutCancel(context.Background()), e.rec, meta.ObjKey{Name: "k"})
	if err != nil {
		return err
	}
	if !head.Exists {
		return nil
	}
	idx, err := e.c.Pool(ctx, rookIndexPool, "")
	if err != nil {
		return err
	}
	var marker uint64
	for {
		rop := radosclient.NewReadOp()
		q := rgwcls.ReadOLHLogOp{OLH: rgwcls.ObjKey{Name: "k"}, VerMarker: marker, OLHTag: string(head.Attrs[meta.AttrOLHIDTag])}
		res := rgwcls.ReadOLHLog(rop, q, e.rel)
		e.gate(ctx, "r", rookIndexPool, e.shard, rop.Steps())
		if _, err := idx.Read(ctx, e.shard, rop, radosclient.OpFlagNone); err != nil {
			return err
		}
		ret, err := res.Result()
		if err != nil {
			return err
		}
		last, err := e.rgwApply(ctx, head, ret.Log)
		if err != nil {
			return err
		}
		if !ret.IsTruncated || len(ret.Log) == 0 {
			return nil
		}
		marker = last
	}
}

// ---- the scripted interleavings ----

// advRun is one scripted run's record.
type advRun struct {
	name  string
	acks  []string
	class string
	inv   string
	get   string
	log   string
	note  string
}

func (r advRun) line() string {
	return strings.Join([]string{r.name, strings.Join(r.acks, ","), r.class, r.inv, r.get, "log-before-replay=" + r.log, r.note}, "\t")
}

var _ = Describe("V21ADV B: scripted interleavings on the emulator", func() {
	unlinkOp := gCalls("bucket_unlink_instance")
	linkOp := gCalls("bucket_link_olh")
	trimOp := gCalls("bucket_trim_olh_log")
	readLogOp := gCalls("bucket_read_olh_log")

	// refusedThenRelist runs D1, a guarded delete of x with no retry, to the
	// point where its own replay has refused x's removal, an attr write having
	// given x a fresh write tag after D1's unlink: D1 is parked after its
	// refused replay's trim, before its relist reads anything.
	refusedThenRelist := func(e *advEnv, x string, hold bool) (d1, aw *advActor) {
		GinkgoHelper()
		d1 = e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, x, 0, false) })
		aw = e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, x, hold) })
		Expect(e.sc.past(d1, unlinkOp)).To(BeTrue(), "D1's unlink")
		e.sc.finish(aw)
		Expect(aw.err).NotTo(HaveOccurred())
		Expect(e.sc.past(d1, trimOp)).To(BeTrue(), "D1's refused replay trims")
		return d1, aw
	}

	record := func(ctx context.Context, e *advEnv, name, x, log, note string, actors ...*advActor) advRun {
		r := advRun{name: name, log: log, note: note}
		for _, a := range actors {
			r.acks = append(r.acks, a.name+"="+advAck(a.err))
		}
		r.get = e.rest(ctx)
		r.class = x + ":" + e.classify(x)
		r.inv = e.invariants()
		r.note = strings.TrimPrefix(r.note+" "+e.probePut(ctx), " ")
		advOut("B", r.line())
		return r
	}

	for _, rel := range []denc.Release{denc.Squid, denc.Tentacle} {
		Describe(fmt.Sprintf("on %s", rel), func() {
			sfx := "@" + rel.String()

			It("B1: a DeleteObjects entry (skip-update) unlinks the version between the relist's init and its link", func(ctx SpecContext) {
				e := newAdvEnv(ctx, rel)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				d1, _ := refusedThenRelist(e, "v2", false)
				Expect(e.sc.past(d1, gInit)).To(BeTrue(), "the relist's init")
				d2 := e.sc.spawn("D2skip", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{SkipOLHUpdate: true}) })
				e.sc.finish(d2)
				// Re-run 1: at 1531d9e the relist's link compares the OLH entry
				// and is refused, so the relist may never replay; the run is
				// recorded either way.
				relinked := e.sc.until(d1, readLogOp)
				log := e.logString()
				e.sc.finish(d1)
				record(ctx, e, "B1"+sfx, "v2", log, fmt.Sprintf("relist-replayed=%t", relinked), d1, d2)
			})

			It("B2: a plain delete unlinks the version between the relist's init and its link, and replays after the link", func(ctx SpecContext) {
				for _, first := range []string{"D2-replays-first", "D1-replays-first"} {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					d1, _ := refusedThenRelist(e, "v2", false)
					Expect(e.sc.past(d1, gInit)).To(BeTrue())
					d2 := e.sc.spawn("D2", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
					Expect(e.sc.past(d2, unlinkOp)).To(BeTrue())
					Expect(e.sc.past(d1, linkOp)).To(BeTrue(), "the relist's link")
					log := e.logString()
					if first == "D2-replays-first" {
						e.sc.finish(d2, d1)
					} else {
						e.sc.finish(d1, d2)
					}
					record(ctx, e, "B2/"+first+sfx, "v2", log, "", d1, d2)
				}
			})

			It("B2g: the second delete is guarded too, as on an object-lock bucket", func(ctx SpecContext) {
				for _, retries := range []int{0, 3} {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", retries, true) })
					aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
					Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
					e.sc.finish(aw)
					Expect(e.sc.past(d1, trimOp)).To(BeTrue())
					Expect(e.sc.past(d1, gInit)).To(BeTrue())
					d2 := e.sc.spawn("D2g", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", retries, true) })
					Expect(e.sc.past(d2, unlinkOp)).To(BeTrue())
					Expect(e.sc.past(d1, linkOp)).To(BeTrue())
					log := e.logString()
					e.sc.finish(d2, d1)
					record(ctx, e, fmt.Sprintf("B2g/retries=%d%s", retries, sfx), "v2", log, "", d1, d2)
				}
			})

			It("B2h: the attr write is a legal hold, and the second delete checked the lock before it", func(ctx SpecContext) {
				e := newAdvEnv(ctx, rel)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				d1 := e.sc.spawn("D1", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, true) })
				d2 := e.sc.spawn("D2g", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 3, true) })
				aw := e.sc.spawn("HOLD", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", true) })
				Expect(e.sc.past(d1, unlinkOp)).To(BeTrue())
				// D2 reads the version, passes its lock check and its
				// expectRemoval, and parks before its init.
				Expect(e.sc.until(d2, gInit)).To(BeTrue())
				e.sc.finish(aw)
				Expect(e.sc.past(d1, trimOp)).To(BeTrue())
				Expect(e.sc.past(d1, gInit)).To(BeTrue())
				Expect(e.sc.past(d2, unlinkOp)).To(BeTrue())
				Expect(e.sc.past(d1, linkOp)).To(BeTrue())
				log := e.logString()
				e.sc.finish(d2, d1)
				r := record(ctx, e, "B2h"+sfx, "v2", log, fmt.Sprintf("hold-on-head=%t", e.ver("v2").hold), d1, d2, aw)
				Expect(r.class).To(Equal("v2:KEPT"), "a version under a legal hold is never removed")
			})

			It("B3: the second delete's unlink lands before the relist reads the head, and its replay is late", func(ctx SpecContext) {
				for _, kind := range []string{"skip", "plain"} {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					d1, _ := refusedThenRelist(e, "v2", false)
					p := op.DeleteParams{SkipOLHUpdate: kind == "skip"}
					d2 := e.sc.spawn("D2"+kind, func(ctx context.Context) error { return e.del(ctx, "v2", p) })
					Expect(e.sc.past(d2, unlinkOp)).To(BeTrue())
					sleeps := 0
					for !d1.done {
						if d1.gate != nil && d1.gate.kind == "sleep" {
							sleeps++
						}
						if d1.started && linkOp(d1.gate) {
							break
						}
						e.sc.step(d1)
					}
					linked := !d1.done
					log := ""
					if linked {
						e.sc.step(d1)
						log = e.logString()
					}
					e.sc.finish(d1, d2)
					record(ctx, e, "B3/"+kind+sfx, "v2", log, fmt.Sprintf("relist-backoffs=%d,relinked=%t", sleeps, linked), d1, d2)
				}
			})

			It("B4: the refused version is noncurrent, relisted below (no guard), with the second delete's removal pending", func(ctx SpecContext) {
				for _, kind := range []string{"skip", "plain"} {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					e.put(ctx, "v3")
					d1, _ := refusedThenRelist(e, "v2", false)
					p := op.DeleteParams{SkipOLHUpdate: kind == "skip"}
					d2 := e.sc.spawn("D2"+kind, func(ctx context.Context) error { return e.del(ctx, "v2", p) })
					Expect(e.sc.past(d2, unlinkOp)).To(BeTrue())
					linked := e.sc.past(d1, linkOp)
					log := e.logString()
					e.sc.finish(d1, d2)
					record(ctx, e, "B4/"+kind+sfx, "v2", log, fmt.Sprintf("relisted-below=%t", linked), d1, d2)
				}
			})

			It("B5: a guarded delete's own removal, a link of the version logged after it (a completion's retry)", func(ctx SpecContext) {
				for _, changed := range []bool{false, true} {
					e := newAdvEnv(ctx, rel)
					e.put(ctx, "v1")
					e.put(ctx, "v2")
					d := e.sc.spawn("Dg", func(ctx context.Context) error { return e.guardedDelete(ctx, "v2", 0, false) })
					Expect(e.sc.past(d, unlinkOp)).To(BeTrue())
					if changed {
						aw := e.sc.spawn("AW", func(ctx context.Context) error { return e.attrWrite(ctx, "v2", false) })
						e.sc.finish(aw)
					}
					l := e.sc.spawn("LINK", func(ctx context.Context) error {
						return e.s.SetOLHForTest(ctx, e.rec, e.v("v2"), driver.OLHLink{KeepVersion: true, SkipUpdate: true})
					})
					e.sc.finish(l)
					log := e.logString()
					e.sc.finish(d)
					record(ctx, e, fmt.Sprintf("B5/tag-changed=%t%s", changed, sfx), "v2", log, "", d, l)
				}
			})

			It("B6: the link lands after a replay read the log and before its removal", func(ctx SpecContext) {
				e := newAdvEnv(ctx, rel)
				e.put(ctx, "v1")
				e.put(ctx, "v2")
				d := e.sc.spawn("D", func(ctx context.Context) error { return e.del(ctx, "v2", op.DeleteParams{}) })
				Expect(e.sc.until(d, gRemoves(instanceHeadOID(e.v("v2"))))).To(BeTrue(), "D's replay is about to remove the head")
				l := e.sc.spawn("LINK", func(ctx context.Context) error {
					return e.s.SetOLHForTest(ctx, e.rec, e.v("v2"), driver.OLHLink{KeepVersion: true})
				})
				e.sc.finish(l)
				log := e.logString()
				e.sc.finish(d)
				record(ctx, e, "B6"+sfx, "v2", log, "", d, l)
			})

			It("B7: two deletes of one version and nothing else, every order of their steps sampled", func(ctx SpecContext) {
				tally := map[string]int{}
				for seed := range uint64(300) {
					for _, kind := range []string{"guarded+guarded", "guarded+plain", "plain+plain"} {
						e := newAdvEnv(ctx, rel)
						e.put(ctx, "v1")
						e.put(ctx, "v2")
						a := e.sc.spawn("Da", func(ctx context.Context) error {
							if kind == "plain+plain" {
								return e.del(ctx, "v2", op.DeleteParams{})
							}
							return e.guardedDelete(ctx, "v2", 0, false)
						})
						b := e.sc.spawn("Db", func(ctx context.Context) error {
							if kind == "guarded+guarded" {
								return e.guardedDelete(ctx, "v2", 0, false)
							}
							return e.del(ctx, "v2", op.DeleteParams{})
						})
						e.sc.random(rand.New(rand.NewPCG(seed, 7)))
						get := e.rest(ctx)
						tally[fmt.Sprintf("%s\tDa=%s,Db=%s\tv2:%s\t%s\t%s", kind, advAck(a.err), advAck(b.err), e.classify("v2"), e.invariants(), get)]++
					}
				}
				for _, k := range slices.Sorted(maps.Keys(tally)) {
					advOut("B", fmt.Sprintf("B7%s\t%s\truns=%d", sfx, k, tally[k]))
				}
			})
		})
	}
})
