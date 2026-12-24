package driver_test

import (
	"context"
	"slices"
	"strings"
	"sync"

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
