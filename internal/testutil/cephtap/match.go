package cephtap

import (
	"slices"

	"github.com/jhoblitt/rgw-go/internal/meta"
	"github.com/jhoblitt/rgw-go/internal/radosclient"
)

// Match reports whether a pick takes an operation. It runs on the goroutine
// that asked for the operation, several at once.
//
// It gets a copy, as a Hook does, so nothing done to it changes what the
// gateway asks of Ceph or what the gateway is told. A spec that lowered an omap
// read's limit, to see the gateway go on from a listing cut short, stores more
// entries than an OSD gives at once, osd_max_omap_entries_per_request, 1024 by
// default
// (https://github.com/ceph/ceph/blob/v19.2.7/src/common/options/global.yaml.in#L3756-L3759 at v19.2.7,
// https://github.com/ceph/ceph/blob/v20.2.4/src/common/options/global.yaml.in#L3813-L3816 at v20.2.4).
type Match func(op Op) bool

// Reads matches every KindRead.
func Reads(op Op) bool { return op.Kind == KindRead }

// Writes matches every KindWrite.
func Writes(op Op) bool { return op.Kind == KindWrite }

// Is matches the operations of any of kinds.
func Is(kinds ...Kind) Match {
	return func(op Op) bool { return slices.Contains(kinds, op.Kind) }
}

// In matches the operations in pool's namespace of the pool.
func In(pool meta.Pool) Match {
	return func(op Op) bool { return op.Pool == pool }
}

// Object matches the operations on the object oid of any pool.
func Object(oid string) Match {
	return func(op Op) bool { return op.OID == oid }
}

// Calls matches the reads and writes that call the object-class method.
func Calls(method string) Match {
	return Step(func(st *radosclient.ExecStep) bool { return st.Method == method })
}

// Has matches the reads and writes with a step of type S.
func Has[S radosclient.Step](op Op) bool {
	return Step(func(S) bool { return true })(op)
}

// Step matches the reads and writes with a step of type S that is takes.
func Step[S radosclient.Step](is func(st S) bool) Match {
	return func(op Op) bool {
		return slices.ContainsFunc(op.Steps(), func(st radosclient.Step) bool {
			s, ok := st.(S)
			return ok && is(s)
		})
	}
}
