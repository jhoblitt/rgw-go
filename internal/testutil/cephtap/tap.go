package cephtap

import (
	"bytes"
	"context"
	"slices"
	"sync"
	"time"

	. "github.com/onsi/ginkgo/v2" //nolint:revive // Ginkgo's DSL is meant to be dot-imported

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Tap is a client whose operations a spec can pick. Give it to a store in the
// client's place, one Tap to a gateway. It is made in a spec or its setup.
//
// Operations are the calls of the pools it opens. The calls of the connection
// itself pass it by: the opening of a pool, monitor commands, configuration
// and what the client knows of the cluster. So do a pool's own
// RequiredAlignment, which reads the client's map, and the Close of a watch.
type Tap struct {
	// Direct is the client underneath. What a spec sends through it meets no
	// pick and no log.
	Direct radosclient.Cluster

	cleanup func(fn func())
	// rescue is deferred where a function of the spec's runs on a goroutine
	// that may not be the spec's, so that what it panics with fails the spec.
	rescue func()
	// limit is how long the spec's end waits for what is under way.
	limit time.Duration

	joined *Tap // set before the first operation

	mu    sync.Mutex
	picks []*armed
	arms  []*Arm
	logs  []*Log
	hooks []*hook // replaced, never changed in place
}

// New wraps c, the real client.
func New(c radosclient.Cluster) *Tap {
	return Until(c, func(fn func()) {
		GinkgoHelper()
		DeferCleanup(fn)
	})
}

// Until is New for a Tap whose life is not a spec's: cleanup takes what the
// spec's end would run, to be run at the end of that life, the last taken
// first.
func Until(c radosclient.Cluster, cleanup func(fn func())) *Tap {
	return &Tap{Direct: c, rescue: GinkgoRecover, limit: endLimit, cleanup: cleanup}
}

// Join has the logs and the standing functions of site take the Tap's
// operations too, as if both were one gateway's. The picks of each stay its
// own. It comes before the Tap's first operation.
func (t *Tap) Join(site *Tap) { t.joined = site }

// heard are the Taps whose logs and standing functions take the operations.
func (t *Tap) heard() []*Tap {
	if t.joined == nil {
		return []*Tap{t}
	}
	return []*Tap{t.joined, t}
}

// Pool opens an I/O context whose operations the Tap's picks and logs meet.
func (t *Tap) Pool(ctx context.Context, name, namespace string) (radosclient.Pool, error) {
	p, err := t.Direct.Pool(ctx, name, namespace)
	if err != nil {
		return nil, err
	}
	return &pool{real: p, tap: t}, nil
}

// MonCommand is the client's.
func (t *Tap) MonCommand(ctx context.Context, cmd []byte) (out []byte, status string, err error) {
	return t.Direct.MonCommand(ctx, cmd)
}

// ConfigGet is the client's.
func (t *Tap) ConfigGet(name string) (string, error) { return t.Direct.ConfigGet(name) }

// RequiredOSDRelease is the client's.
func (t *Tap) RequiredOSDRelease(ctx context.Context) (string, error) {
	return t.Direct.RequiredOSDRelease(ctx)
}

// InstanceID is the client's.
func (t *Tap) InstanceID() uint64 { return t.Direct.InstanceID() }

// FSID is the client's.
func (t *Tap) FSID() (string, error) { return t.Direct.FSID() }

// Close closes the client.
func (t *Tap) Close() error { return t.Direct.Close() }

// Record writes down every operation that all of match take, or without a
// match every operation Tap says it sees, from now to the spec's end.
func (t *Tap) Record(match ...Match) *Log {
	l := &Log{match: match}
	t.mu.Lock()
	defer t.mu.Unlock()
	t.logs = append(t.logs, l)
	return l
}

// Log is the operations a Tap recorded.
type Log struct {
	match []Match
	mu    sync.Mutex
	kept  []*kept
}

// Ops returns the operations in the order the gateway asked for them,
// refused and held ones included, each as it stands now.
func (l *Log) Ops() []Op {
	l.mu.Lock()
	defer l.mu.Unlock()
	return opsOf(l.kept)
}

// Clear forgets the operations recorded so far.
func (l *Log) Clear() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.kept = nil
}

// kept is a copy of an operation, with what has become of it.
type kept struct {
	mu sync.Mutex
	op Op
}

func (k *kept) get() Op {
	k.mu.Lock()
	defer k.mu.Unlock()
	return k.op
}

func opsOf(kept []*kept) []Op {
	ops := make([]Op, len(kept))
	for i, k := range kept {
		ops[i] = k.get()
	}
	return ops
}

// sender sends an operation and returns Ceph's answer.
type sender func(ctx context.Context) (version uint64, err error)

// request is an operation on its way from a gateway to Ceph.
type request struct {
	op Op
	// send sends the gateway's own operation and leaves the answer in it.
	send sender
	// again makes a sender of a copy, whose results the gateway does not
	// see. It is nil for a listing and a watch, which hand their answer to
	// the gateway as they run.
	again func() sender
	// kept is the copy that the spec's functions, the logs and the arm share,
	// nil when there are none of them.
	kept *kept
	// landed runs the Tap's hooks that wait for the operation to land, and
	// waited says whether there are any.
	landed func()
	waited func() bool
	// withdrawn says that the function a write is handed over by refused it
	// (radosclient.WriteOp.OnSubmit), so that Ceph has nothing of it.
	withdrawn bool
}

// through sends the request with send and writes the answer down.
func (r *request) through(ctx context.Context, send sender) (uint64, error) {
	if r.waited() {
		ctx = context.WithoutCancel(ctx)
	}
	ver, err := send(ctx)
	if !unsent(ctx, err) && !r.withdrawn {
		r.kept.mu.Lock()
		r.kept.op.Sent++
		r.kept.op.Version, r.kept.op.Err = ver, ownError(err)
		r.kept.mu.Unlock()
		r.landed()
	}
	return ver, err
}

// ownError is err with nothing in it that the gateway's has.
func ownError(err error) error {
	if e, ok := err.(*radosclient.Error); ok { //nolint:errorlint // the client wraps none, and a copy of one inside another would lose the rest
		return new(*e)
	}
	return err
}

// meet takes a request through the hooks, the logs and the first arm that
// wants it.
func (t *Tap) meet(ctx context.Context, r *request) (uint64, error) {
	if ctx.Err() != nil {
		// The client sends nothing for a context that has ended.
		return r.send(ctx)
	}
	if !slices.ContainsFunc(t.heard(), (*Tap).busy) {
		return r.send(ctx)
	}
	r.kept = &kept{op: r.op.clone()}
	r.landed = func() { t.runHooks(ctx, r.kept, afterOf) }
	r.waited = func() bool { return len(t.hooksAt(r.kept, afterOf)) > 0 }
	t.runHooks(ctx, r.kept, beforeOf)
	var logs []*Log
	for _, on := range t.heard() {
		on.mu.Lock()
		logs = append(logs, on.logs...)
		on.mu.Unlock()
	}
	t.mu.Lock()
	arms := slices.Clone(t.arms)
	t.mu.Unlock()
	for _, l := range logs {
		if t.matches(l.match, r.kept.get()) {
			l.mu.Lock()
			l.kept = append(l.kept, r.kept)
			l.mu.Unlock()
		}
	}
	for _, a := range arms {
		if a.take(r) {
			return a.carry(ctx, r)
		}
	}
	return r.through(ctx, r.send)
}

func (t *Tap) busy() bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.logs)+len(t.arms)+len(t.hooks) > 0
}

func (t *Tap) matches(match []Match, op Op) (ok bool) {
	defer t.rescue()
	for _, m := range match {
		if !m(op) {
			return false
		}
	}
	return true
}

// pool is a Pool of the real client's whose operations go through a Tap. Like
// the Tap, it embeds nothing, so that a call added to the interface cannot pass
// by unseen.
type pool struct {
	real    radosclient.Pool
	tap     *Tap
	locator string
}

var (
	_ radosclient.Cluster = (*Tap)(nil)
	_ radosclient.Pool    = (*pool)(nil)
)

func (p *pool) op(kind Kind, oid string) Op {
	return Op{Kind: kind, Pool: meta.Pool{Name: p.real.Name(), NS: p.real.Namespace()}, Locator: p.locator, OID: oid}
}

// Name returns the pool name.
func (p *pool) Name() string { return p.real.Name() }

// Namespace returns the namespace.
func (p *pool) Namespace() string { return p.real.Namespace() }

// ID returns the pool's id.
func (p *pool) ID() int64 { return p.real.ID() }

// RequiredAlignment reads the client's pool map, so it is no operation.
func (p *pool) RequiredAlignment(ctx context.Context) (uint64, error) {
	return p.real.RequiredAlignment(ctx)
}

// WithLocator returns a Pool of the same Tap whose operations set loc.
func (p *pool) WithLocator(loc string) radosclient.Pool {
	return &pool{real: p.real.WithLocator(loc), tap: p.tap, locator: loc}
}

// Close closes the real client's pool.
func (p *pool) Close() error { return p.real.Close() }

// Read implements radosclient.Pool.
func (p *pool) Read(ctx context.Context, oid string, op *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	send := func(op *radosclient.ReadOp) sender {
		return func(ctx context.Context) (uint64, error) { return p.real.Read(ctx, oid, op, flags) }
	}
	o := p.op(KindRead, oid)
	o.Flags, o.Read = flags, op
	return p.tap.meet(ctx, &request{op: o, send: send(op), again: func() sender { return send(cloneRead(op)) }})
}

// Write implements radosclient.Pool.
func (p *pool) Write(ctx context.Context, oid string, op *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	send := func(op *radosclient.WriteOp) sender {
		return func(ctx context.Context) (uint64, error) { return p.real.Write(ctx, oid, op, flags) }
	}
	o := p.op(KindWrite, oid)
	o.Flags, o.Write = flags, op
	r := &request{op: o, send: send(op), again: func() sender { return send(cloneWrite(op)) }}
	asked := *op
	op.OnSubmit(func(send func()) error {
		err := asked.Submit(func() {
			if r.kept != nil {
				p.tap.runHooks(ctx, r.kept, handedOf)
			}
			send()
		})
		r.withdrawn = err != nil
		return err
	})
	return p.tap.meet(ctx, r)
}

// ListObjects implements radosclient.Pool.
func (p *pool) ListObjects(ctx context.Context, fn func(oid, locator string) error) error {
	return p.only(ctx, KindList, "", func(ctx context.Context) error { return p.real.ListObjects(ctx, fn) })
}

// ListObjectsFrom implements radosclient.Pool.
func (p *pool) ListObjectsFrom(ctx context.Context, token string, limit int, fn func(oid, locator string) error) (next string, more bool, err error) {
	err = p.only(ctx, KindList, "", func(ctx context.Context) error {
		var lerr error
		next, more, lerr = p.real.ListObjectsFrom(ctx, token, limit, fn)
		return lerr
	})
	return next, more, err
}

// Watch implements radosclient.Pool.
func (p *pool) Watch(ctx context.Context, oid string, fn func(notifyID, notifierID uint64, payload []byte)) (w radosclient.Watch, err error) {
	err = p.only(ctx, KindWatch, oid, func(ctx context.Context) error {
		var werr error
		w, werr = p.real.Watch(ctx, oid, fn)
		return werr
	})
	return w, err
}

// only is meet for a call whose answer only its caller can take.
func (p *pool) only(ctx context.Context, kind Kind, oid string, send func(ctx context.Context) error) error {
	_, err := p.tap.meet(ctx, &request{op: p.op(kind, oid), send: func(ctx context.Context) (uint64, error) { return 0, send(ctx) }})
	return err
}

// Notify implements radosclient.Pool.
func (p *pool) Notify(ctx context.Context, oid string, payload []byte, timeout time.Duration) (acks []radosclient.NotifyAck, err error) {
	o := p.op(KindNotify, oid)
	o.Payload = payload
	_, err = p.tap.meet(ctx, &request{
		op: o,
		send: func(ctx context.Context) (uint64, error) {
			var nerr error
			acks, nerr = p.real.Notify(ctx, oid, payload, timeout)
			return 0, nerr
		},
		again: func() sender {
			own := bytes.Clone(payload)
			return func(ctx context.Context) (uint64, error) {
				_, nerr := p.real.Notify(ctx, oid, own, timeout)
				return 0, nerr
			}
		},
	})
	return acks, err
}

// lock is meet for a lock call, which has no answer but its error.
func (p *pool) lock(ctx context.Context, kind Kind, oid string, send func(ctx context.Context) error) error {
	s := func(ctx context.Context) (uint64, error) { return 0, send(ctx) }
	_, err := p.tap.meet(ctx, &request{op: p.op(kind, oid), send: s, again: func() sender { return s }})
	return err
}

// LockExclusive implements radosclient.Pool.
func (p *pool) LockExclusive(ctx context.Context, oid, name, cookie, desc string, duration time.Duration, flags radosclient.LockFlags) error {
	return p.lock(ctx, KindLockExclusive, oid, func(ctx context.Context) error {
		return p.real.LockExclusive(ctx, oid, name, cookie, desc, duration, flags)
	})
}

// LockShared implements radosclient.Pool.
func (p *pool) LockShared(ctx context.Context, oid, name, cookie, tag, desc string, duration time.Duration, flags radosclient.LockFlags) error {
	return p.lock(ctx, KindLockShared, oid, func(ctx context.Context) error {
		return p.real.LockShared(ctx, oid, name, cookie, tag, desc, duration, flags)
	})
}

// Unlock implements radosclient.Pool.
func (p *pool) Unlock(ctx context.Context, oid, name, cookie string) error {
	return p.lock(ctx, KindUnlock, oid, func(ctx context.Context) error { return p.real.Unlock(ctx, oid, name, cookie) })
}

// BreakLock implements radosclient.Pool.
func (p *pool) BreakLock(ctx context.Context, oid, name, client, cookie string) error {
	return p.lock(ctx, KindBreakLock, oid, func(ctx context.Context) error {
		return p.real.BreakLock(ctx, oid, name, client, cookie)
	})
}

// ListLockers implements radosclient.Pool.
func (p *pool) ListLockers(ctx context.Context, oid, name string) (lockers []radosclient.Locker, err error) {
	err = p.only(ctx, KindListLockers, oid, func(ctx context.Context) error {
		var lerr error
		lockers, lerr = p.real.ListLockers(ctx, oid, name)
		return lerr
	})
	return lockers, err
}
