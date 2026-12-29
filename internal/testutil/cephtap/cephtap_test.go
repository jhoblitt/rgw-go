package cephtap_test

import (
	"context"
	"fmt"
	"reflect"
	"strings"
	"syscall"
	"time"

	. "github.com/onsi/ginkgo/v2"
	. "github.com/onsi/gomega"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
	"github.com/jhoblitt/rgw-go/internal/testutil/cephtap"
)

// just is a hook that looks at nothing.
func just(fn func()) cephtap.Hook { return func(context.Context, cephtap.Op) { fn() } }

// build calls every method of op that adds to it, each with arguments no other
// has, and returns how many steps they make.
func build(op any) (steps int) {
	GinkgoHelper()
	n := 0
	for m, call := range reflect.ValueOf(op).Methods() {
		switch m.Name {
		case "Steps", "Mtime", "OnSubmit", "Submit": // OnSubmit's function is how the op goes, not what it does
			continue
		}
		var args []reflect.Value
		for t := range call.Type().Ins() {
			n++
			args = append(args, argument(t, n))
		}
		call.Call(args)
		if m.Name != "SetMtime" {
			steps++
		}
	}
	return steps
}

// argument is a value of type t for n.
func argument(t reflect.Type, n int) reflect.Value {
	GinkgoHelper()
	v := reflect.New(t).Elem()
	switch v.Interface().(type) {
	case time.Time:
		return reflect.ValueOf(time.Unix(int64(n), 0))
	case []byte:
		return reflect.ValueOf(fmt.Appendf(nil, "bytes %d", n))
	case []string:
		return reflect.ValueOf([]string{fmt.Sprint("key ", n)})
	case map[string][]byte:
		return reflect.ValueOf(map[string][]byte{fmt.Sprint("key ", n): fmt.Appendf(nil, "value %d", n)})
	}
	switch {
	case v.Kind() == reflect.String:
		v.SetString(fmt.Sprint("string ", n))
	case v.Kind() == reflect.Bool:
		v.SetBool(true)
	case v.CanUint():
		v.SetUint(uint64(n)) //nolint:gosec // a small counter
	default:
		Fail(fmt.Sprintf("no argument of type %v", t))
	}
	return v
}

// stepOf is the i-th of steps, an S.
func stepOf[S radosclient.Step](steps []radosclient.Step, i int) S {
	GinkgoHelper()
	st, ok := steps[i].(S)
	Expect(ok).To(BeTrue(), "step %d is a %T", i, steps[i])
	return st
}

// contents are the fields of a step but its result, whose bytes scribble, when
// it is set, overwrites after they were read.
func contents(st radosclient.Step, scribble bool) string {
	var b strings.Builder
	v := reflect.ValueOf(st).Elem()
	fmt.Fprint(&b, v.Type())
	for f, val := range v.Fields() {
		if f.Name == "Result" {
			continue
		}
		fmt.Fprintf(&b, " %s=%q", f.Name, val.Interface())
		if !scribble {
			continue
		}
		switch x := val.Interface().(type) {
		case []byte:
			clear(x)
		case []string:
			clear(x)
		case map[string][]byte:
			for k := range x {
				clear(x[k])
			}
			clear(x)
		}
	}
	return b.String()
}

func allContents(steps []radosclient.Step, scribble bool) []string {
	out := make([]string, len(steps))
	for i, st := range steps {
		out[i] = contents(st, scribble)
	}
	return out
}

// These need no cluster: none of them sends an operation.
var _ = Describe("the copy a pick or a log keeps of an operation", func() {
	It("holds every step a read can have, and none of the gateway's memory", func() {
		op := radosclient.NewReadOp()
		steps := build(op)
		kept := cephtap.Op{Kind: cephtap.KindRead, Read: op}.Clone()
		want := allContents(op.Steps(), true)
		Expect(want).To(HaveLen(steps))
		// ReadInto's buffer is the caller's, for the answer.
		got := allContents(kept.Steps(), false)
		for i, st := range kept.Steps() {
			if r, ok := st.(*radosclient.ReadStep); ok && r.Buf != nil {
				Expect(r.Buf).To(HaveLen(int(r.Length))) //nolint:gosec // a short buffer
				r.Buf = stepOf[*radosclient.ReadStep](op.Steps(), i).Buf
				want[i], got[i] = contents(op.Steps()[i], false), contents(r, false)
			}
		}
		Expect(got).To(Equal(want))
	})

	It("holds every step a write can have and its mtime, and none of the gateway's memory", func() {
		op := radosclient.NewWriteOp()
		steps := build(op)
		kept := cephtap.Op{Kind: cephtap.KindWrite, Write: op, Payload: []byte("p")}.Clone()
		want := allContents(op.Steps(), true)
		Expect(want).To(HaveLen(steps))
		Expect(allContents(kept.Steps(), false)).To(Equal(want))
		at, ok := kept.Write.Mtime()
		wantAt, _ := op.Mtime()
		Expect([]any{at, ok}).To(Equal([]any{wantAt, true}))
	})
})

var _ = Describe("a match", func() {
	var op cephtap.Op
	BeforeEach(func() {
		inc := radosclient.NewWriteOp()
		inc.Exec("version", "inc", nil)
		inc.Append(nil)
		op = cephtap.Op{Kind: cephtap.KindWrite, Pool: meta.Pool{Name: "p", NS: "ns"}, OID: "o", Write: inc}
	})

	DescribeTable("takes what it names and nothing else",
		func(m cephtap.Match, taken bool) { Expect(m(op)).To(Equal(taken)) },
		Entry("a write", cephtap.Match(cephtap.Writes), true),
		Entry("a read", cephtap.Match(cephtap.Reads), false),
		Entry("one of two kinds", cephtap.Is(cephtap.KindRead, cephtap.KindWrite), true),
		Entry("another kind", cephtap.Is(cephtap.KindUnlock), false),
		Entry("its pool", cephtap.In(meta.Pool{Name: "p", NS: "ns"}), true),
		Entry("another namespace of its pool", cephtap.In(meta.Pool{Name: "p", NS: "other"}), false),
		Entry("its namespace in another pool", cephtap.In(meta.Pool{Name: "q", NS: "ns"}), false),
		Entry("its object", cephtap.Object("o"), true),
		Entry("another object", cephtap.Object("other"), false),
		Entry("its class method", cephtap.Calls("inc"), true),
		Entry("another method", cephtap.Calls("set"), false),
		Entry("a step it has", cephtap.Match(cephtap.Has[*radosclient.AppendStep]), true),
		Entry("a step it has not", cephtap.Match(cephtap.Has[*radosclient.RemoveStep]), false),
	)
})

var _ = Describe("a pick", func() {
	var (
		tap *cephtap.Tap
		end func()
	)
	BeforeEach(func() {
		tap = cephtap.New(nil)
		end = tap.SpecEnd()
	})

	DescribeTable("fails the spec that ends before it took an operation",
		func(arm func(p cephtap.Pick), power string) {
			arm(tap.On(cephtap.Writes))
			failures := InterceptGomegaFailures(end)
			Expect(failures).To(ConsistOf(And(ContainSubstring("cephtap_test.go:"), ContainSubstring("was armed to "+power+" 1 operations and took 0"))))
		},
		Entry("to refuse", func(p cephtap.Pick) { p.Refuse(cephtap.EIO) }, "refuse"),
		Entry("to lose the reply", func(p cephtap.Pick) { p.LoseReply() }, "lose the reply of"),
		Entry("to send twice", func(p cephtap.Pick) { p.SendTwice() }, "send twice"),
		Entry("to send late", func(p cephtap.Pick) { p.SendLate() }, "send late"),
		Entry("to hold", func(p cephtap.Pick) { p.Hold() }, "hold"),
		Entry("to run a function", func(p cephtap.Pick) { p.Before(just(func() {})).Send() }, "send"),
		Entry("for every operation", func(p cephtap.Pick) { p.Every().Refuse(cephtap.EIO) }, "refuse"),
		Entry("disarmed by the spec", func(p cephtap.Pick) { p.Refuse(cephtap.EIO).Disarm() }, "refuse"),
	)

	It("fails the spec that gave it no power", func() {
		tap.On(cephtap.Writes).Before(just(func() {}))
		tap.On(cephtap.Writes).MayTakeNone()
		Expect(InterceptGomegaFailures(end)).To(ConsistOf(And(ContainSubstring("was given no power"), ContainSubstring("len:2,"))))
	})

	It("passes the spec that said it may take nothing", func() {
		arm := tap.On(cephtap.Writes).Times(3).MayTakeNone().Refuse(cephtap.EIO)
		Expect(arm.Hits()).To(BeZero())
		Expect(InterceptGomegaFailures(end)).To(BeEmpty())
	})

	It("fails the spec that may take nothing and never asks whether it did", func() {
		tap.On(cephtap.Writes).MayTakeNone().Refuse(cephtap.EIO)
		Expect(InterceptGomegaFailures(end)).To(ConsistOf(ContainSubstring("never asked for its Hits")))
	})

	DescribeTable("knows no refusal whose error Ceph alone can give, or that is none",
		func(errno syscall.Errno) {
			Expect(func() { cephtap.NewRefusal("X", errno) }).To(PanicWith(ContainSubstring("X is not an error an operation can be refused with")))
		},
		Entry("a success", syscall.Errno(0)),
		Entry("past MAX_ERRNO", syscall.Errno(4096)),
		Entry(nil, syscall.ENOENT),
		Entry(nil, syscall.EEXIST),
		Entry(nil, syscall.ECANCELED),
		Entry(nil, syscall.ERANGE),
		Entry(nil, syscall.EOVERFLOW),
	)

	It("takes no orders it could not carry out", func() {
		Expect(InterceptGomegaFailures(func() { tap.On().After(just(func() {})).Refuse(cephtap.EIO) })).
			To(ConsistOf(ContainSubstring("never lands")))
		Expect(InterceptGomegaFailures(func() { tap.On().Refuse(cephtap.Refusal{}) })).
			To(ConsistOf(ContainSubstring("take one of this package's")))
		Expect(InterceptGomegaFailures(func() { tap.On().Times(0) })).To(HaveLen(1))
		Expect(InterceptGomegaFailures(func() { tap.On().Send() })).To(ConsistOf(ContainSubstring("use Record")))
	})
})
