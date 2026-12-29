package cephsched

import (
	"context"
	"errors"
	"sync/atomic"
	"time"

	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// outside is a client that has goroutines outside every bubble call the real
// one. A goroutine that waits for them does not count as waiting to synctest,
// since their channels are not the bubble's: so the scheduler waits for Ceph's
// answer, and the bubble's clock with it, and the client's own goroutines
// never touch what belongs to a bubble.
//
// A call is not ended by its context once it is made, as the context's channel
// is the bubble's.
type outside struct {
	real radosclient.Cluster
	*crew
	// answered is told, on the goroutine that called with ctx, what Ceph gave
	// a call on a pool. A Tap's After would have a call sent though its
	// context ended while it was held.
	answered func(ctx context.Context, err error)
}

// crew is the goroutines.
type crew struct {
	idle chan *worker
	over atomic.Bool
}

type worker struct {
	work chan func()
	done chan struct{}
}

func newOutside(c radosclient.Cluster, workers int) *outside {
	o := &outside{real: c, crew: &crew{idle: make(chan *worker, workers)}, answered: func(context.Context, error) {}}
	for range workers {
		w := &worker{work: make(chan func()), done: make(chan struct{})}
		go func() {
			for fn := range w.work {
				fn()
				w.done <- struct{}{}
			}
		}()
		o.idle <- w
	}
	return o
}

// telling is the same client with answered as its own.
func (o *outside) telling(answered func(ctx context.Context, err error)) *outside {
	return &outside{real: o.real, crew: o.crew, answered: answered}
}

// do runs fn on one of the goroutines and waits for it. Once they have ended
// it is run where it was called: what a lane opened is closed as the spec ends.
func (o *crew) do(fn func()) {
	if o.over.Load() {
		fn()
		return
	}
	w := <-o.idle
	w.work <- fn
	<-w.done
	o.idle <- w
}

// stop ends the goroutines. No call may be under way.
func (o *crew) stop() {
	for range cap(o.idle) {
		close((<-o.idle).work)
	}
	o.over.Store(true)
}

// now is the host's time.
func (o *outside) now() (t time.Time) {
	o.do(func() { t = time.Now() })
	return t
}

func (o *outside) Pool(ctx context.Context, name, namespace string) (radosclient.Pool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var (
		p   radosclient.Pool
		err error
	)
	o.do(func() { p, err = o.real.Pool(context.WithoutCancel(ctx), name, namespace) })
	if err != nil {
		return nil, err
	}
	return &outsidePool{real: p, o: o}, nil
}

func (o *outside) MonCommand(ctx context.Context, cmd []byte) (out []byte, status string, err error) {
	o.do(func() { out, status, err = o.real.MonCommand(context.WithoutCancel(ctx), cmd) })
	return out, status, err
}

func (o *outside) ConfigGet(name string) (v string, err error) {
	o.do(func() { v, err = o.real.ConfigGet(name) })
	return v, err
}

func (o *outside) RequiredOSDRelease(ctx context.Context) (r string, err error) {
	o.do(func() { r, err = o.real.RequiredOSDRelease(context.WithoutCancel(ctx)) })
	return r, err
}

func (o *outside) InstanceID() (id uint64) {
	o.do(func() { id = o.real.InstanceID() })
	return id
}

func (o *outside) FSID() (id string, err error) {
	o.do(func() { id, err = o.real.FSID() })
	return id, err
}

// Close closes nothing: the connection is the process's.
func (o *outside) Close() error {
	return errors.New("cephsched: the connection is the process's, so no schedule closes it")
}

type outsidePool struct {
	real radosclient.Pool
	o    *outside
}

var (
	_ radosclient.Cluster = (*outside)(nil)
	_ radosclient.Pool    = (*outsidePool)(nil)
)

// call is do for a call with a context, which the client looks at as it starts.
func (p *outsidePool) call(ctx context.Context, fn func(ctx context.Context) error) error {
	err := ctx.Err()
	if err == nil {
		p.o.do(func() { err = fn(context.WithoutCancel(ctx)) })
		p.o.answered(ctx, err)
	}
	return err
}

func (p *outsidePool) Name() string      { return p.real.Name() }
func (p *outsidePool) Namespace() string { return p.real.Namespace() }
func (p *outsidePool) ID() int64         { return p.real.ID() }

func (p *outsidePool) RequiredAlignment(ctx context.Context) (n uint64, err error) {
	err = p.call(ctx, func(ctx context.Context) (err error) {
		n, err = p.real.RequiredAlignment(ctx)
		return err
	})
	return n, err
}

func (p *outsidePool) WithLocator(loc string) radosclient.Pool {
	return &outsidePool{real: p.real.WithLocator(loc), o: p.o}
}

func (p *outsidePool) Read(ctx context.Context, oid string, op *radosclient.ReadOp, flags radosclient.OpFlags) (ver uint64, err error) {
	err = p.call(ctx, func(ctx context.Context) (err error) {
		ver, err = p.real.Read(ctx, oid, op, flags)
		return err
	})
	return ver, err
}

func (p *outsidePool) Write(ctx context.Context, oid string, op *radosclient.WriteOp, flags radosclient.OpFlags) (ver uint64, err error) {
	// The function the op is handed over by belongs to the bubble. It counts a
	// send as over once Ceph has answered, and no other is under way.
	bare := *op
	bare.OnSubmit(nil)
	if refused := op.Submit(func() {
		err = p.call(ctx, func(ctx context.Context) (err error) {
			ver, err = p.real.Write(ctx, oid, &bare, flags)
			return err
		})
	}); refused != nil {
		p.o.answered(ctx, refused)
		return 0, refused
	}
	return ver, err
}

// ListObjects calls fn where it was called, once the whole listing is there.
func (p *outsidePool) ListObjects(ctx context.Context, fn func(oid, locator string) error) error {
	_, _, err := p.list(ctx, fn, func(ctx context.Context, take func(oid, locator string) error) (string, bool, error) {
		return "", false, p.real.ListObjects(ctx, take)
	})
	return err
}

func (p *outsidePool) ListObjectsFrom(ctx context.Context, token string, limit int, fn func(oid, locator string) error) (next string, more bool, err error) {
	return p.list(ctx, fn, func(ctx context.Context, take func(oid, locator string) error) (string, bool, error) {
		return p.real.ListObjectsFrom(ctx, token, limit, take)
	})
}

func (p *outsidePool) list(ctx context.Context, fn func(oid, locator string) error,
	list func(ctx context.Context, take func(oid, locator string) error) (string, bool, error),
) (next string, more bool, err error) {
	var found [][2]string
	err = p.call(ctx, func(ctx context.Context) (err error) {
		next, more, err = list(ctx, func(oid, locator string) error {
			found = append(found, [2]string{oid, locator})
			return nil
		})
		return err
	})
	for _, f := range found {
		if ferr := fn(f[0], f[1]); ferr != nil {
			return "", false, ferr
		}
	}
	return next, more, err
}

// Watch refuses: a notification comes when Ceph sends it, at no step of the
// schedule's. A store watches only while it runs its workers (driver.Store.Run).
func (p *outsidePool) Watch(context.Context, string, func(notifyID, notifierID uint64, payload []byte)) (radosclient.Watch, error) {
	return nil, errors.New("cephsched: no goroutine of a schedule may watch an object")
}

func (p *outsidePool) Notify(ctx context.Context, oid string, payload []byte, timeout time.Duration) (acks []radosclient.NotifyAck, err error) {
	err = p.call(ctx, func(ctx context.Context) (err error) {
		acks, err = p.real.Notify(ctx, oid, payload, timeout)
		return err
	})
	return acks, err
}

func (p *outsidePool) LockExclusive(ctx context.Context, oid, name, cookie, desc string, duration time.Duration, flags radosclient.LockFlags) error {
	return p.call(ctx, func(ctx context.Context) error {
		return p.real.LockExclusive(ctx, oid, name, cookie, desc, duration, flags)
	})
}

func (p *outsidePool) LockShared(ctx context.Context, oid, name, cookie, tag, desc string, duration time.Duration, flags radosclient.LockFlags) error {
	return p.call(ctx, func(ctx context.Context) error {
		return p.real.LockShared(ctx, oid, name, cookie, tag, desc, duration, flags)
	})
}

func (p *outsidePool) Unlock(ctx context.Context, oid, name, cookie string) error {
	return p.call(ctx, func(ctx context.Context) error { return p.real.Unlock(ctx, oid, name, cookie) })
}

func (p *outsidePool) BreakLock(ctx context.Context, oid, name, client, cookie string) error {
	return p.call(ctx, func(ctx context.Context) error { return p.real.BreakLock(ctx, oid, name, client, cookie) })
}

func (p *outsidePool) ListLockers(ctx context.Context, oid, name string) (lockers []radosclient.Locker, err error) {
	err = p.call(ctx, func(ctx context.Context) (err error) {
		lockers, err = p.real.ListLockers(ctx, oid, name)
		return err
	})
	return lockers, err
}

func (p *outsidePool) Close() (err error) {
	p.o.do(func() { err = p.real.Close() })
	return err
}
