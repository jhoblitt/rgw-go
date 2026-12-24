package cephtap

import (
	"bytes"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Kind is a call of radosclient.Pool, by the name the client's errors give it.
type Kind string

// The calls that reach the cluster. ListObjects and ListObjectsFrom are both
// KindList.
const (
	KindRead          Kind = "read"
	KindWrite         Kind = "write"
	KindList          Kind = "list objects"
	KindWatch         Kind = "watch"
	KindNotify        Kind = "notify"
	KindLockExclusive Kind = "lock exclusive"
	KindLockShared    Kind = "lock shared"
	KindUnlock        Kind = "unlock"
	KindBreakLock     Kind = "break lock"
	KindListLockers   Kind = "list lockers"
)

// Op is one operation a gateway asked the client for.
type Op struct {
	Kind    Kind
	Pool    meta.Pool
	Locator string
	OID     string // "" for a listing
	Flags   radosclient.OpFlags
	// Read is a KindRead's operation and Write a KindWrite's, each nil for
	// every other kind. Each is a copy of the gateway's, without results.
	Read  *radosclient.ReadOp
	Write *radosclient.WriteOp
	// Payload is a KindNotify's.
	Payload []byte

	// Sent is how many times the operation has gone to Ceph and been answered:
	// 0 for one that was refused, is still held, or whose caller gave up on it.
	// Version and Err are the last answer, whatever the gateway was told.
	Sent    int
	Version uint64
	Err     error
}

// Steps returns the steps of a read or a write in call order.
func (o Op) Steps() []radosclient.Step {
	switch {
	case o.Read != nil:
		return o.Read.Steps()
	case o.Write != nil:
		return o.Write.Steps()
	}
	return nil
}

// name is what the client calls the operation in its errors.
func (o Op) name() string {
	if o.Kind == KindList {
		return string(o.Kind)
	}
	if kind := radosclient.HiddenIDKind(o.Pool.NS); kind != "" {
		return string(o.Kind) + " (" + kind + ")"
	}
	return string(o.Kind) + " " + strconv.Quote(o.OID)
}

// heeds is the context that can end the client's wait for the operation once
// it has been sent: the caller's for a read and a write. A listing, a watch, a
// notify and the lock calls look at theirs only as they start.
func (o Op) heeds(ctx context.Context) context.Context {
	if o.Kind == KindRead || o.Kind == KindWrite {
		return ctx
	}
	return context.WithoutCancel(ctx)
}

// adds reports whether the operation is a write with a step that can add data
// or an object.
func (o Op) adds() bool {
	return slices.ContainsFunc(o.Steps(), func(st radosclient.Step) bool {
		switch st := st.(type) {
		case *radosclient.CreateStep:
			return true
		case *radosclient.WriteFullStep:
			return len(st.Data) > 0
		case *radosclient.WriteStep:
			return len(st.Data) > 0
		case *radosclient.AppendStep:
			return len(st.Data) > 0
		}
		return false
	})
}

// clone is o with an operation and a payload of its own.
func (o Op) clone() Op {
	if o.Read != nil {
		o.Read = cloneRead(o.Read)
	}
	if o.Write != nil {
		o.Write = cloneWrite(o.Write)
	}
	o.Payload = bytes.Clone(o.Payload)
	return o
}

// cloneRead is op as its caller built it, with results of its own.
func cloneRead(op *radosclient.ReadOp) *radosclient.ReadOp {
	c := radosclient.NewReadOp()
	for _, st := range op.Steps() {
		switch st := st.(type) {
		case *radosclient.AssertExistsStep:
			c.AssertExists()
		case *radosclient.AssertVersionStep:
			c.AssertVersion(st.Version)
		case *radosclient.CmpXattrStep:
			c.CmpXattr(st.Name, st.Op, bytes.Clone(st.Value))
		case *radosclient.ReadStep:
			if st.Buf != nil {
				c.ReadInto(st.Offset, make([]byte, len(st.Buf)))
			} else {
				c.Read(st.Offset, st.Length)
			}
		case *radosclient.StatStep:
			c.Stat()
		case *radosclient.GetXattrsStep:
			c.GetXattrs()
		case *radosclient.OmapGetValsStep:
			c.OmapGetVals(st.StartAfter, st.FilterPrefix, st.Max)
		case *radosclient.OmapGetValsByKeysStep:
			c.OmapGetValsByKeys(slices.Clone(st.Keys))
		case *radosclient.OmapGetKeysStep:
			c.OmapGetKeys(st.StartAfter, st.Max)
		case *radosclient.ExecStep:
			c.Exec(st.Class, st.Method, bytes.Clone(st.In))
		default:
			panic(fmt.Sprintf("cephtap: a read op holds a %T, which cloneRead does not know", st))
		}
	}
	return c
}

// cloneWrite is op as its caller built it, with results of its own.
func cloneWrite(op *radosclient.WriteOp) *radosclient.WriteOp {
	c := radosclient.NewWriteOp()
	if t, ok := op.Mtime(); ok {
		c.SetMtime(t)
	}
	for _, st := range op.Steps() {
		switch st := st.(type) {
		case *radosclient.AssertExistsStep:
			c.AssertExists()
		case *radosclient.AssertVersionStep:
			c.AssertVersion(st.Version)
		case *radosclient.CmpXattrStep:
			c.CmpXattr(st.Name, st.Op, bytes.Clone(st.Value))
		case *radosclient.CreateStep:
			c.Create(st.Exclusive)
		case *radosclient.RemoveStep:
			c.Remove()
		case *radosclient.StepFlagsStep:
			c.SetStepFlags(st.Flags)
		case *radosclient.WriteFullStep:
			c.WriteFull(bytes.Clone(st.Data))
		case *radosclient.WriteStep:
			c.Write(bytes.Clone(st.Data), st.Offset)
		case *radosclient.AppendStep:
			c.Append(bytes.Clone(st.Data))
		case *radosclient.ZeroStep:
			c.Zero(st.Offset, st.Length)
		case *radosclient.TruncateStep:
			c.Truncate(st.Offset)
		case *radosclient.SetXattrStep:
			c.SetXattr(st.Name, bytes.Clone(st.Value))
		case *radosclient.RmXattrStep:
			c.RmXattr(st.Name)
		case *radosclient.OmapSetStep:
			kv := maps.Clone(st.Values)
			for k, v := range kv {
				kv[k] = bytes.Clone(v)
			}
			c.OmapSet(kv)
		case *radosclient.OmapRmKeysStep:
			c.OmapRmKeys(slices.Clone(st.Keys))
		case *radosclient.OmapClearStep:
			c.OmapClear()
		case *radosclient.OmapCmpStep:
			c.OmapCmp(st.Key, st.Op, bytes.Clone(st.Value))
		case *radosclient.SetAllocHintStep:
			c.SetAllocHint(st.ExpectedObjectSize, st.ExpectedWriteSize, st.Flags)
		case *radosclient.ExecStep:
			c.Exec(st.Class, st.Method, bytes.Clone(st.In))
		default:
			panic(fmt.Sprintf("cephtap: a write op holds a %T, which cloneWrite does not know", st))
		}
	}
	return c
}

// failResults leaves err in every result of steps, as the client does in
// those of an operation that failed with it.
func failResults(steps []radosclient.Step, err *radosclient.Error) {
	for _, st := range steps {
		switch st := st.(type) {
		case *radosclient.ExecStep:
			st.Result.Set(nil, -err.Errno)
		case *radosclient.ReadStep:
			st.Result.Err = err
		case *radosclient.StatStep:
			st.Result.Err = err
		case *radosclient.GetXattrsStep:
			st.Result.Err = err
		case *radosclient.OmapGetValsStep:
			st.Result.Err = err
		case *radosclient.OmapGetValsByKeysStep:
			st.Result.Err = err
		case *radosclient.OmapGetKeysStep:
			st.Result.Err = err
		}
	}
}
