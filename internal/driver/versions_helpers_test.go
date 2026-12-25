package driver_test

import (
	"context"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/driver"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/fakerados"
)

// The helpers here are for the specs of versions on a real cluster and for
// files whose specs still run on the in-memory one, which a file behind the
// integration tag cannot serve. Each goes with its last user of the second
// kind.

// aliasedKey is the version a request names, whose instance holds an
// underscore, and aliasedOwner the version whose head its name spells: OID
// joins the instance and the name with "_" and escapes neither, so both name
// "_:x_y_k", which parse_raw_oid reads back as aliasedOwner.
var (
	aliasedKey   = meta.ObjKey{Name: "k", Instance: "x_y"}
	aliasedOwner = meta.ObjKey{Name: "y_k", Instance: "x"}
)

// condFunc is a link's condition as the specs write it.
type condFunc = func(context.Context, *op.ObjectState) (driver.OLHPass, error)

// ifMatch is If-Match on etag: it holds on a current version with that ETag,
// and rests on that version.
func ifMatch(etag string) condFunc {
	return func(_ context.Context, cur *op.ObjectState) (driver.OLHPass, error) {
		if !cur.Exists || cur.ETag != etag {
			return driver.OLHPass{}, op.ErrPreconditionFailed
		}
		return driver.OLHPass{Current: true}, nil
	}
}

// ifNoneMatchAny is If-None-Match: *, which holds when no version is current
// and rests on none.
func ifNoneMatchAny(_ context.Context, cur *op.ObjectState) (driver.OLHPass, error) {
	if cur.Exists {
		return driver.OLHPass{}, op.ErrPreconditionFailed
	}
	return driver.OLHPass{}, nil
}

// beforeReplayHeadOp arms fn to run once, before the first later write op on
// the OLH head oid that meets the head holding n pending attrs: once n
// modifications have inited and none has been applied, the replay's head op
// of the writer that inited last.
func beforeReplayHeadOp(c cluster, oid string, n int, fn func()) {
	beforeWriteOn(c, testDataPool, "", oid, func(o *stored) {
		if o == nil {
			return
		}
		held := 0
		for name := range o.Xattrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
				held++
			}
		}
		if held == n {
			beforeWriteOn(c, testDataPool, "", oid, nil)
			fn()
		}
	})
}

// afterOLHInit runs fn once, after the first write to the OLH head oid that
// leaves it holding a pending attr: a writer's init. A write of the null
// version's data over the head carries its init in its head write, before its
// index completion; any other writer inits in the op before its link.
func afterOLHInit(c cluster, oid string, fn func()) {
	c.AfterWrite(testDataPool, "", oid, func() {
		o := storedOn(c, testDataPool, "", oid)
		if o == nil {
			return
		}
		for name := range o.Xattrs {
			if strings.HasPrefix(name, meta.AttrOLHPendingPrefix) {
				c.AfterWrite(testDataPool, "", oid, nil)
				fn()
				return
			}
		}
	})
}

// writesManifest reports whether op sets an object's manifest, as a head
// write does and a tail write or an OLH step does not.
func writesManifest(op *radosclient.WriteOp) bool {
	return slices.ContainsFunc(op.Steps(), func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.SetXattrStep)
		return ok && x.Name == meta.AttrManifest
	})
}

// cancelAfter is an around fn that sends the op and then ends the request's
// context, as a client that leaves once the op is sent does.
func cancelAfter(cancel context.CancelFunc) func(sendFunc) (uint64, error) {
	return func(send sendFunc) (uint64, error) {
		v, err := send()
		cancel()
		return v, err
	}
}

// writeHook runs fn once, around the n-th write op match takes, counted
// across every write the cluster sees, those fn itself sends included: after
// the op lands, or before it when before is set. With late set it sends
// nothing: the op answers success at once and late keeps its send, to land
// it later. With abandoned set the op lands and its sender is answered
// abandoned's error in place of the op's success.
type writeHook struct {
	match     func(*radosclient.WriteOp) bool
	n         int
	before    bool
	fn        func()
	late      func(send sendFunc)
	abandoned func() error
	seen      int
}

// writeHooks is the aroundCluster hook list a spec arms, each run once.
type writeHooks struct {
	mu    sync.Mutex
	hooks []*writeHook
}

func (h *writeHooks) add(w *writeHook) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.hooks = append(h.hooks, w)
}

// take counts op against every hook it matches and returns the first whose
// count it completes, removing it.
func (h *writeHooks) take(op *radosclient.WriteOp) *writeHook {
	h.mu.Lock()
	defer h.mu.Unlock()
	var done *writeHook
	for _, w := range h.hooks {
		if !w.match(op) {
			continue
		}
		if w.seen++; w.seen == w.n && done == nil {
			done = w
		}
	}
	h.hooks = slices.DeleteFunc(h.hooks, func(w *writeHook) bool { return w == done })
	return done
}

func (h *writeHooks) around(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
	w := h.take(op)
	switch {
	case w == nil:
		return send()
	case w.late != nil:
		w.late(send)
		return 0, nil
	case w.abandoned != nil:
		if ver, err := send(); err != nil {
			return ver, err
		}
		return 0, w.abandoned()
	case w.before:
		w.fn()
		return send()
	}
	ver, err := send()
	w.fn()
	return ver, err
}

// removalPrepareKey is the instance whose removal w prepares, when w is a
// replay's prepare of a version's removal, the one prepare DEL that compares
// index entries; a relist's reset compares the OLH entry in a prepare ADD.
func removalPrepareKey(w *radosclient.WriteOp) (string, bool) {
	steps := w.Steps()
	if !slices.ContainsFunc(steps, func(st radosclient.Step) bool {
		return comparesEntry(st)
	}) {
		return "", false
	}
	for _, st := range steps {
		if e, ok := st.(*radosclient.ExecStep); ok && e.Method == "bucket_prepare_op" {
			p := rgwcls.DecodePrepareOp(denc.NewDecoder(e.In))
			return p.Key.Instance, p.Op == rgwcls.OpDel
		}
	}
	return "", false
}

// prepares is a writeHook match of a bucket index prepare of mod for k's
// version instance.
func prepares(instance string, mod rgwcls.ModifyOp) func(*radosclient.WriteOp) bool {
	return func(w *radosclient.WriteOp) bool {
		for _, st := range w.Steps() {
			if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_prepare_op" {
				p := rgwcls.DecodePrepareOp(denc.NewDecoder(x.In))
				return p.Op == mod && p.Key == rgwcls.ObjKey{Name: "k", Instance: instance}
			}
		}
		return false
	}
}

// manifestOIDs is the oids of the stripes st's manifest names, its head left
// out.
func manifestOIDs(st *op.ObjectState) []string {
	GinkgoHelper()
	if st.Manifest == nil {
		return nil
	}
	var out []string
	it, err := st.Manifest.Seek(0)
	Expect(err).NotTo(HaveOccurred())
	for !it.Done() {
		if obj, _, inHead := it.Location(); !inHead {
			out = append(out, meta.Stripe{Obj: obj}.OID())
		}
		Expect(it.Next()).To(Succeed())
	}
	return out
}

// completionOf is the index completion o carries, if it carries one.
func completionOf(o *radosclient.WriteOp) (rgwcls.CompleteOp, bool) {
	for _, st := range o.Steps() {
		if x, ok := st.(*radosclient.ExecStep); ok && x.Method == "bucket_complete_op" {
			return rgwcls.DecodeCompleteOp(denc.NewDecoder(x.In)), true
		}
	}
	return rgwcls.CompleteOp{}, false
}

// gatedRead reports whether o reads a head.
func gatedRead(o *radosclient.ReadOp) bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		_, ok := st.(*radosclient.GetXattrsStep)
		return ok
	})
}

// statHook is an object store whose StatObject and StatForRemoval run fn
// once, after the first read either answers: a write landing between a
// delete's object-lock check and its removal.
type statHook struct {
	op.ObjectStore
	once sync.Once
	fn   func()
}

func (h *statHook) StatObject(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	st, err := h.ObjectStore.StatObject(ctx, rec, key)
	h.once.Do(h.fn)
	return st, err
}

func (h *statHook) StatForRemoval(ctx context.Context, rec *op.BucketRecord, key meta.ObjKey) (*op.ObjectState, error) {
	st, err := h.ObjectStore.StatForRemoval(ctx, rec, key)
	h.once.Do(h.fn)
	return st, err
}

// encodeAt renders a class request as release r encodes it.
func encodeAt(v encoder, r denc.Release) []byte {
	e := denc.NewEncoder()
	v.Encode(e, r)
	return e.Bytes()
}

// versionIDs is the listed entries as name@instance, "null" for an empty
// instance, in listing order.
func versionIDs(entries []op.ObjectEntry) []string {
	out := make([]string, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.Key.Name+"@"+orNull(e.Key.Instance))
	}
	return out
}

// orNull is instance, or "null" for the null version's empty one, as S3
// names it.
func orNull(instance string) string {
	if instance == "" {
		return "null"
	}
	return instance
}

// sendFunc sends a write op as its pool would.
type sendFunc = func() (uint64, error)

// aroundCluster is a fakerados cluster whose pools hand each write op to
// around, when it is set, with the call that sends the op, and each read op
// to beforeRead, when it is set, before it is sent. A read that readCtx,
// when it is set, answers an error for answers that error, unsent. Each write
// goes to writeCtx, when it is set, with its call's context and the call
// that sends it through around.
type aroundCluster struct {
	*fakerados.Cluster
	mu         sync.Mutex
	around     func(op *radosclient.WriteOp, send sendFunc) (uint64, error)
	beforeRead func(op *radosclient.ReadOp)
	readCtx    func(ctx context.Context, op *radosclient.ReadOp) error
	readOID    func(oid string) error
	writeCtx   func(ctx context.Context, op *radosclient.WriteOp, send sendFunc) (uint64, error)
}

func (c *aroundCluster) set(around func(op *radosclient.WriteOp, send sendFunc) (uint64, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.around = around
}

func (c *aroundCluster) setBeforeRead(fn func(op *radosclient.ReadOp)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.beforeRead = fn
}

func (c *aroundCluster) setReadCtx(fn func(ctx context.Context, op *radosclient.ReadOp) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readCtx = fn
}

// setReadOID has fn answer for each read of an object, by its name.
func (c *aroundCluster) setReadOID(fn func(oid string) error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.readOID = fn
}

func (c *aroundCluster) setWriteCtx(fn func(ctx context.Context, op *radosclient.WriteOp, send sendFunc) (uint64, error)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.writeCtx = fn
}

func (c *aroundCluster) Pool(ctx context.Context, pool, namespace string) (radosclient.Pool, error) {
	p, err := c.Cluster.Pool(ctx, pool, namespace)
	if err != nil {
		return nil, err
	}
	return &aroundPool{Pool: p, c: c}, nil
}

type aroundPool struct {
	radosclient.Pool
	c *aroundCluster
}

func (p *aroundPool) Write(ctx context.Context, oid string, op *radosclient.WriteOp, flags radosclient.OpFlags) (uint64, error) {
	p.c.mu.Lock()
	around, withCtx := p.c.around, p.c.writeCtx
	p.c.mu.Unlock()
	send := func() (uint64, error) { return p.Pool.Write(ctx, oid, op, flags) }
	if around != nil {
		direct := send
		send = func() (uint64, error) { return around(op, direct) }
	}
	if withCtx != nil {
		return withCtx(ctx, op, send)
	}
	return send()
}

func (p *aroundPool) Read(ctx context.Context, oid string, op *radosclient.ReadOp, flags radosclient.OpFlags) (uint64, error) {
	p.c.mu.Lock()
	before, withCtx, byOID := p.c.beforeRead, p.c.readCtx, p.c.readOID
	p.c.mu.Unlock()
	if before != nil {
		before(op)
	}
	if withCtx != nil {
		if err := withCtx(ctx, op); err != nil {
			return 0, err
		}
	}
	if byOID != nil {
		if err := byOID(oid); err != nil {
			return 0, err
		}
	}
	return p.Pool.Read(ctx, oid, op, flags)
}

// comparesEntry reports whether st compares an index entry with one read
// before, which every link and unlink's look for the OLH entry (requireOLH)
// does not.
func comparesEntry(st radosclient.Step) bool {
	cmp, ok := st.(*radosclient.OmapCmpStep)
	return ok && cmp.Op != radosclient.CmpGT
}

// callsMethod reports whether steps hold an exec of the cls method.
func callsMethod(steps []radosclient.Step, method string) bool {
	return slices.ContainsFunc(steps, func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.ExecStep)
		return ok && x.Method == method
	})
}

// onFirstMatching is an around that hands the first write op match takes
// to fn, and sends every other op as it is.
func onFirstMatching(match func(*radosclient.WriteOp) bool, fn func(send sendFunc) (uint64, error)) func(*radosclient.WriteOp, sendFunc) (uint64, error) {
	var taken atomic.Bool
	return func(op *radosclient.WriteOp, send sendFunc) (uint64, error) {
		if !match(op) || !taken.CompareAndSwap(false, true) {
			return send()
		}
		return fn(send)
	}
}

// onFirst is onFirstMatching of the first write op calling method.
func onFirst(method string, fn func(send sendFunc) (uint64, error)) func(*radosclient.WriteOp, sendFunc) (uint64, error) {
	return onFirstMatching(func(op *radosclient.WriteOp) bool { return callsMethod(op.Steps(), method) }, fn)
}

// writesData reports whether op writes an object's data, as a head write
// does and no OLH step does.
func writesData(op *radosclient.WriteOp) bool { return writesDataSteps(op.Steps()) }

// writesDataSteps is writesData of a write's steps.
func writesDataSteps(steps []radosclient.Step) bool {
	return slices.ContainsFunc(steps, func(st radosclient.Step) bool {
		_, ok := st.(*radosclient.WriteFullStep)
		return ok
	})
}

// initsOLHSteps reports whether a write's steps record a pending
// modification on an OLH head, as an OLH init does.
func initsOLHSteps(steps []radosclient.Step) bool {
	return slices.ContainsFunc(steps, func(st radosclient.Step) bool {
		x, ok := st.(*radosclient.SetXattrStep)
		return ok && strings.HasPrefix(x.Name, meta.AttrOLHPendingPrefix)
	})
}

// failWith is an onFirst fn that answers errno without sending the op.
func failWith(errno syscall.Errno) func(sendFunc) (uint64, error) {
	return func(sendFunc) (uint64, error) { return 0, &radosclient.Error{Errno: int32(errno), Op: "write"} }
}
