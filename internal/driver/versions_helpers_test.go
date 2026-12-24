package driver_test

import (
	"context"
	"slices"
	"strings"
	"sync"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	rgwcls "github.com/jhoblitt/rgw-go/internal/cls/rgw"
	"github.com/jhoblitt/rgw-go/internal/denc"
	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/op"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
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
